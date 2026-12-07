// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// The Go build cache, read-only. Go trusts a cache entry by its id and size,
// so test code that could write the caller's GOCACHE could poison every later
// build on the host. Test runs get GOCACHEPROG=<oxred> __gocacheprog RO
// RW: hits are served from the caller's cache (RO, which the sandbox does not
// let them write), new entries go to a private dir in the run dir (RW) that
// is deleted with it. Protocol: `go doc cmd/go/internal/cacheprog`.

const goCacheProgCmd = "__gocacheprog"

type cacheReq struct {
	ID       int64
	Command  string
	ActionID []byte `json:",omitempty"`
	OutputID []byte `json:",omitempty"`
	BodySize int64  `json:",omitempty"`
}

type cacheResp struct {
	ID            int64
	Err           string     `json:",omitempty"`
	KnownCommands []string   `json:",omitempty"`
	Miss          bool       `json:",omitempty"`
	OutputID      []byte     `json:",omitempty"`
	Size          int64      `json:",omitempty"`
	Time          *time.Time `json:",omitempty"`
	DiskPath      string     `json:",omitempty"`
}

// goCacheProg serves the protocol on stdin/stdout; args are RO and RW dirs.
func goCacheProg(args []string, stdin io.Reader, stdout io.Writer) int {
	if len(args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: oxred "+goCacheProgCmd+" RO_GOCACHE RW_DIR")
		return 2
	}
	c := &overlayCache{ro: args[0], rw: args[1]}
	if err := os.MkdirAll(c.rw, 0o700); err != nil {
		fmt.Fprintln(os.Stderr, "gocacheprog:", err)
		return 1
	}
	bw := bufio.NewWriter(stdout)
	enc := json.NewEncoder(bw)
	send := func(r cacheResp) bool {
		return enc.Encode(r) == nil && bw.Flush() == nil
	}
	if !send(cacheResp{KnownCommands: []string{"get", "put", "close"}}) {
		return 1
	}
	dec := json.NewDecoder(bufio.NewReader(stdin))
	for {
		var req cacheReq
		if err := dec.Decode(&req); err != nil {
			if err == io.EOF {
				return 0
			}
			fmt.Fprintln(os.Stderr, "gocacheprog:", err)
			return 1
		}
		resp := cacheResp{ID: req.ID}
		switch req.Command {
		case "get":
			c.get(req, &resp)
		case "put":
			var body []byte
			if req.BodySize > 0 {
				if err := dec.Decode(&body); err != nil {
					fmt.Fprintln(os.Stderr, "gocacheprog: put body:", err)
					return 1
				}
			}
			c.put(req, body, &resp)
		case "close":
			send(resp)
			return 0
		default:
			resp.Err = "unknown command " + req.Command
		}
		if !send(resp) {
			return 1
		}
	}
}

type overlayCache struct{ ro, rw string }

func (c *overlayCache) get(req cacheReq, resp *cacheResp) {
	aid := hex.EncodeToString(req.ActionID)
	// private entries: "<outputID hex> <size> <unix nanos>"
	if b, err := os.ReadFile(filepath.Join(c.rw, aid+"-a")); err == nil {
		f := strings.Fields(string(b))
		if len(f) == 3 {
			size, _ := strconv.ParseInt(f[1], 10, 64)
			ns, _ := strconv.ParseInt(f[2], 10, 64)
			if oid, err := hex.DecodeString(f[0]); err == nil {
				if p := filepath.Join(c.rw, f[0]+"-d"); sizeIs(p, size) {
					t := time.Unix(0, ns)
					resp.OutputID, resp.Size, resp.Time, resp.DiskPath = oid, size, &t, p
					return
				}
			}
		}
	}
	// the caller's cache, in cmd/go's disk layout:
	// "v1 <actionID hex> <outputID hex> <size %20d> <time %20d>\n"
	if len(aid) >= 2 && c.ro != "" {
		if b, err := os.ReadFile(filepath.Join(c.ro, aid[:2], aid+"-a")); err == nil {
			f := strings.Fields(string(b))
			if len(f) == 5 && f[0] == "v1" && f[1] == aid {
				size, e1 := strconv.ParseInt(f[3], 10, 64)
				ns, e2 := strconv.ParseInt(f[4], 10, 64)
				oid, e3 := hex.DecodeString(f[2])
				if e1 == nil && e2 == nil && e3 == nil && len(f[2]) >= 2 {
					if p := filepath.Join(c.ro, f[2][:2], f[2]+"-d"); sizeIs(p, size) {
						t := time.Unix(0, ns)
						resp.OutputID, resp.Size, resp.Time, resp.DiskPath = oid, size, &t, p
						return
					}
				}
			}
		}
	}
	resp.Miss = true
}

func (c *overlayCache) put(req cacheReq, body []byte, resp *cacheResp) {
	if int64(len(body)) != req.BodySize {
		resp.Err = fmt.Sprintf("body is %d bytes, want %d", len(body), req.BodySize)
		return
	}
	aid, oid := hex.EncodeToString(req.ActionID), hex.EncodeToString(req.OutputID)
	p := filepath.Join(c.rw, oid+"-d")
	if !sizeIs(p, req.BodySize) {
		if err := writeAtomic(p, body); err != nil {
			resp.Err = err.Error()
			return
		}
	}
	meta := fmt.Sprintf("%s %d %d\n", oid, req.BodySize, time.Now().UnixNano())
	if err := writeAtomic(filepath.Join(c.rw, aid+"-a"), []byte(meta)); err != nil {
		resp.Err = err.Error()
		return
	}
	resp.DiskPath = p
}

func sizeIs(p string, size int64) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular() && fi.Size() == size
}

func writeAtomic(p string, b []byte) error {
	f, err := os.CreateTemp(filepath.Dir(p), ".tmp-")
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		os.Remove(f.Name())
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(f.Name())
		return err
	}
	return os.Rename(f.Name(), p)
}
