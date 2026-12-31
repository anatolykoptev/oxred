// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

func newTestProgress(t *testing.T) (*progressSink, string) {
	t.Helper()
	path := filepath.Join(canonPath(t.TempDir()), "events")
	p, err := openProgress(path, "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	return p, path
}
func readProgress(t *testing.T, path string) []progressEvent {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) == 0 || b[len(b)-1] != '\n' {
		t.Fatalf("incomplete JSONL: %q", b)
	}
	var rows []progressEvent
	for _, line := range bytes.Split(bytes.TrimSuffix(b, []byte{'\n'}), []byte{'\n'}) {
		var ev progressEvent
		d := json.NewDecoder(bytes.NewReader(line))
		d.DisallowUnknownFields()
		if err := d.Decode(&ev); err != nil {
			t.Fatal(err)
		}
		if ev.Seq != len(rows)+1 || ev.Elapsed < 0 || (len(rows) > 0 && ev.Elapsed < rows[len(rows)-1].Elapsed) {
			t.Errorf("out-of-order record: %+v", ev)
		}
		rows = append(rows, ev)
	}
	return rows
}

func TestProgressRefusesReservedAndNonRegularPaths(t *testing.T) {
	dir := canonPath(t.TempDir())
	name := func(s string) string { return filepath.Join(dir, s) }
	t.Setenv("OXRED_LOCK", name("lock"))
	t.Setenv("OXRED_HISTORY", name("history"))
	if err := os.WriteFile(name("existing"), []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(name("absent"), name("dangling")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir, name("nested")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(name("fifo"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(name("lock.queue"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(name("shared"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(name("shared"), 0755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"relative", dir, name("existing"), name("dangling"), name("nested/new"), name("fifo"), name("shared/new"), name("json"), name("history"), name("post"), name("lock"), name("lock.0"), name("lock.queue/ticket")} {
		if p, err := openProgress(path, name("json"), "", []string{name("post")}); err == nil {
			p.close(io.Discard)
			t.Errorf("accepted %s", path)
		}
	}
	if b, _ := os.ReadFile(name("existing")); string(b) != "original" {
		t.Fatal("existing file changed")
	}
	p, path := newTestProgress(t)
	p.close(io.Discard)
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0600 {
		t.Fatalf("wrong permissions: %v %v", st, err)
	}
}

func TestProgressBoundedFixedMetadata(t *testing.T) {
	p, path := newTestProgress(t)
	secret := "PRIVATE_SENTINEL"
	for _, raw := range []string{secret, "mutant " + secret, "line_mutant " + secret, "head#confirm"} {
		s := progressScope{p: p, stage: stageClass(reasonText(secret)), variant: variantClass(raw)}
		s.emit("variant", "begin", nil)
	}
	s := progressScope{p: p, stage: "execute"}
	for i := 0; i < maxProgressEvents+10; i++ {
		s.emit("command", "begin", nil)
	}
	p.close(io.Discard)
	rows := readProgress(t, path)
	if n := len(rows); n == 0 || n > maxProgressEvents || rows[n-1].Stage != "limit" {
		t.Fatalf("missing terminal limit (%d)", n)
	}
	b, _ := os.ReadFile(path)
	if len(b) > maxProgressBytes || bytes.Contains(b, []byte(secret)) || bytes.Contains(b, []byte(path)) {
		t.Fatal("size or privacy bound broken")
	}
}

func TestProgressSubprocessCancellationAndDescriptor(t *testing.T) {
	var first procResult
	for _, enabled := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		p, path := newTestProgress(t)
		if enabled {
			ctx = context.WithValue(ctx, progressKey{}, progressScope{p: p, stage: "execute"})
		}
		done := make(chan struct{})
		var res procResult
		var err error
		ready := filepath.Join(t.TempDir(), "ready")
		go func() {
			// Only inspect the one test-owned descriptor; source text, arguments
			// and the toy environment below must not enter the progress file.
			res, err = runProc(ctx, "", []string{"PATH=/usr/bin:/bin", "TEST_MARK=PRIVATE_SENTINEL"}, time.Minute, "sh", "-c", `if test "/dev/fd/$3" -ef "$2"; then exit 81; fi
printf %s "$TEST_MARK"; printf %s "$1" >&2; : > "$4"; exec sleep 30`, "fixture", "PRIVATE_SENTINEL", path, fmt.Sprint(p.f.Fd()), ready)
			close(done)
		}()
		deadline := time.Now().Add(5 * time.Second)
		for !fileExists(ready) && time.Now().Before(deadline) {
			select {
			case <-done:
				t.Fatalf("command exited before ready: %d %v", res.Exit, err)
			default:
				time.Sleep(10 * time.Millisecond)
			}
		}
		if !fileExists(ready) {
			t.Fatal("child did not signal ready")
		}
		if enabled {
			rows := readProgress(t, path)
			if len(rows) != 1 || rows[0].Unit != "command" || rows[0].Edge != "begin" {
				t.Fatal("live start missing")
			}
		}
		cancel()
		<-done
		p.close(io.Discard)
		if !errors.Is(err, context.Canceled) || !res.TimedOut || string(res.Stdout) != "PRIVATE_SENTINEL" || string(res.Stderr) != "PRIVATE_SENTINEL" {
			t.Fatalf("unexpected result: %+v %v", res, err)
		}
		if !enabled {
			first = res
			continue
		}
		if !reflect.DeepEqual(first, res) {
			t.Fatal("telemetry changed canceled process result")
		}
		rows := readProgress(t, path)
		b, _ := os.ReadFile(path)
		if len(rows) != 2 || rows[1].Edge != "end" || bytes.Contains(b, []byte("PRIVATE_SENTINEL")) {
			t.Fatal("cancellation markers or privacy broken")
		}
	}
}

// Compare the CLI's complete normalized report, not only its exit code.
// The same fixture is checked twice; total elapsed time is not a verdict.
func TestProgressPreservesRunOutcomes(t *testing.T) {
	for _, c := range []struct{ want, body string }{
		{"RED", "if Value()!=2{t.Fatal(123)}"},
		{"NOT_RED", "if Value()<1{t.Fatal(123)}"},
		{"HEAD_FAILS", "if Value()!=3{t.Fatal(123)}"},
	} {
		t.Run(c.want, func(t *testing.T) {
			f := newFixture(t, map[string]string{"go.mod": goMod, "m.go": "package fx\nfunc Value()int{return 1}\n"}, map[string]string{"m.go": "package fx\nfunc Value()int{return 2}\n", "m_test.go": "package fx\nimport \"testing\"\nfunc TestValue(t *testing.T){" + c.body + "}\n"})
			plain := f.run()
			path := filepath.Join(canonPath(t.TempDir()), "stream")
			with := f.run("--progress-jsonl", path)
			if plain.Verdict != c.want || with.Verdict != c.want {
				t.Fatalf("verdicts %s/%s want %s", plain.Verdict, with.Verdict, c.want)
			}
			plain.DurationS, with.DurationS = 0, 0
			a, _ := json.Marshal(plain)
			b, _ := json.Marshal(with)
			if !bytes.Equal(a, b) {
				t.Fatalf("report mismatch after removing elapsed time:\n%s\n%s", a, b)
			}
			rows := readProgress(t, path)
			if rows[0].Stage != "lock" || rows[0].Edge != "begin" || rows[len(rows)-1].Exit == nil || *rows[len(rows)-1].Exit != with.ExitCode {
				t.Fatal("missing lock or terminal verdict")
			}
			units := map[string]bool{}
			for _, row := range rows {
				units[row.Unit] = true
			}
			if !units["variant"] || !units["command"] || !units["stage"] {
				t.Fatalf("missing run boundary: %v", units)
			}
		})
	}
}

// Test against the actual native profile. A platform with no sandbox must
// not claim protection; schema and descriptor tests still run there.
func TestProgressOutsideSandboxWriteRoot(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("native macOS sandbox")
	}
	p, path := newTestProgress(t)
	defer p.close(io.Discard)
	run := canonPath(t.TempDir())
	if err := os.Mkdir(filepath.Join(run, "out"), 0700); err != nil {
		t.Fatal(err)
	}
	iso := &isolation{run: run}
	if err := iso.writeProfile([]string{"/bin", "/usr/bin"}, nil); err != nil {
		t.Fatal(err)
	}
	profile, err := iso.profileNow()
	if err != nil {
		t.Fatal(err)
	}
	allowed := filepath.Join(run, "marker")
	res, err := runProc(t.Context(), "", []string{"PATH=/usr/bin:/bin"}, 10*time.Second, "/usr/bin/sandbox-exec", "-f", profile, "/bin/sh", "-c", `printf ok > "$1" || exit 77; printf no >> "$2"`, "fixture", allowed, path)
	if err != nil || res.Exit == 0 || !fileExists(allowed) {
		t.Fatalf("sandbox control failed (%d): %v %s", res.Exit, err, strings.TrimSpace(string(res.Stderr)))
	}
	if st, err := os.Stat(path); err != nil || st.Size() != 0 {
		t.Fatal("sandboxed write reached progress file")
	}
}
