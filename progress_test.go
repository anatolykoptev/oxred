// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

func privateProgressDir(t *testing.T) string {
	t.Helper()
	d := canonPath(t.TempDir())
	if err := os.Chmod(d, 0700); err != nil {
		t.Fatal(err)
	}
	return d
}
func newTestProgress(t *testing.T) (*progressSink, string) {
	t.Helper()
	path := filepath.Join(privateProgressDir(t), "events")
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
	dir := privateProgressDir(t)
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
			p.close()
			t.Errorf("accepted %s", path)
		}
	}
	if b, _ := os.ReadFile(name("existing")); string(b) != "original" {
		t.Fatal("existing file changed")
	}
	p, path := newTestProgress(t)
	p.close()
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
	p.close()
	// Production deliberately bounds shutdown. This regular-file test can
	// wait for actual flush without assuming 2K writes finish in 100ms.
	select {
	case <-p.done:
	case <-time.After(5 * time.Second):
		t.Fatal("fixture writer did not finish")
	}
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
			res, err = runProc(ctx, "", []string{"PATH=/usr/bin:/bin", "TEST_MARK=PRIVATE_SENTINEL"}, time.Minute, "sh", "-c", `for fd in /dev/fd/*; do if test "$fd" -ef "$2"; then exit 81; fi; done
printf %s "$TEST_MARK"; printf %s "$1" >&2; : > "$3"; exec sleep 30`, "fixture", "PRIVATE_SENTINEL", path, ready)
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
			for time.Now().Before(deadline) {
				if fi, e := os.Stat(path); e == nil && fi.Size() > 0 {
					break
				}
				time.Sleep(time.Millisecond)
			}
			rows := readProgress(t, path)
			if len(rows) != 1 || rows[0].Unit != "command" || rows[0].Edge != "begin" {
				t.Fatal("live start missing")
			}
		}
		cancel()
		<-done
		p.close()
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

// The two real coverage commands differ even for identical runs. Only
// normalize the mktemp nonces of exact flags under the actual run root,
// and preserve their identity relationships. Full argv, order, whitespace,
// other paths, profile indices, statuses and all other fields must match.
func comparableProgressReport(t *testing.T, r report) []byte {
	t.Helper()
	prefix := filepath.Join(canonPath(os.TempDir()), runPrefix)
	overlay := regexp.MustCompile("^(-overlay=" + regexp.QuoteMeta(prefix) + `)([0-9]+)(/tmp/oxredgochild)([0-9]+)(/overlay\.json)$`)
	profile := regexp.MustCompile("^(-coverprofile=" + regexp.QuoteMeta(prefix) + `)([0-9]+)(/tmp/oxred-cover-go-[0-9]+\.out)$`)
	runs, children := map[string]string{}, map[string]string{}
	rank := func(m map[string]string, key string) string {
		if m[key] == "" {
			m[key] = fmt.Sprintf("<nonce-%d>", len(m)+1)
		}
		return m[key]
	}
	r.Commands = append([]string(nil), r.Commands...)
	for i, c := range r.Commands {
		if !strings.HasPrefix(c, "[coverage] go test ") {
			continue
		}
		words := strings.Split(c, " ")
		for j, w := range words {
			if m := overlay.FindStringSubmatch(w); m != nil {
				words[j] = m[1] + rank(runs, m[2]) + m[3] + rank(children, m[2]+"/"+m[4]) + m[5]
			} else if m := profile.FindStringSubmatch(w); m != nil {
				words[j] = m[1] + rank(runs, m[2]) + m[3]
			}
		}
		r.Commands[i] = strings.Join(words, " ")
	}
	r.DurationS = 0
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestProgressComparisonRejectsRealChanges(t *testing.T) {
	root := filepath.Join(canonPath(os.TempDir()), runPrefix)
	makeReport := func(run, child string) report {
		base := root + run + "/tmp/"
		return report{Verdict: "RED", ExitCode: 0, Commands: []string{"[head] go test .", "[coverage] go test -overlay=" + base + "oxredgochild" + child + "/overlay.json -covermode=set -coverprofile=" + base + "oxred-cover-go-0.out ."}}
	}
	baseline := comparableProgressReport(t, makeReport("101", "202"))
	compare := func(mutate func(*report)) bool {
		candidate := makeReport("303", "404")
		mutate(&candidate)
		return bytes.Equal(baseline, comparableProgressReport(t, candidate))
	}
	if !compare(func(*report) {}) {
		t.Fatal("two fixture-only nonces should normalize")
	}
	for label, change := range map[string]func(*report){
		"argument": func(r *report) {
			r.Commands[1] = strings.Replace(r.Commands[1], "-covermode=set", "-covermode=count", 1)
		},
		"path": func(r *report) {
			r.Commands[1] = strings.Replace(r.Commands[1], "oxred-cover-go-0.out", "oxred-cover-go-1.out", 1)
		},
		"non-matching-run": func(r *report) {
			r.Commands[1] = strings.Replace(r.Commands[1], "-coverprofile="+root+"303", "-coverprofile="+root+"999", 1)
		},
		"order":   func(r *report) { r.Commands[0], r.Commands[1] = r.Commands[1], r.Commands[0] },
		"count":   func(r *report) { r.Commands = r.Commands[:1] },
		"exit":    func(r *report) { r.ExitCode = 1 },
		"verdict": func(r *report) { r.Verdict = "NOT_RED" },
	} {
		if compare(change) {
			t.Errorf("normalization concealed %s", label)
		}
	}
}
func TestProgressPreservesRunOutcomes(t *testing.T) {
	for _, c := range []struct{ want, body string }{
		{"RED", "if Value()!=2{t.Fatal(123)}"},
		{"NOT_RED", "if Value()<1{t.Fatal(123)}"},
		{"HEAD_FAILS", "if Value()!=3{t.Fatal(123)}"},
	} {
		t.Run(c.want, func(t *testing.T) {
			f := newFixture(t, map[string]string{"go.mod": goMod, "m.go": "package fx\nfunc Value()int{return 1}\n"}, map[string]string{"m.go": "package fx\nfunc Value()int{return 2}\n", "m_test.go": "package fx\nimport \"testing\"\nfunc TestValue(t *testing.T){" + c.body + "}\n"})
			plain := f.run()
			path := filepath.Join(privateProgressDir(t), "stream")
			with := f.run("--progress-jsonl", path)
			if plain.Verdict != c.want || with.Verdict != c.want {
				t.Fatalf("verdicts %s/%s want %s", plain.Verdict, with.Verdict, c.want)
			}
			a := comparableProgressReport(t, *plain)
			b := comparableProgressReport(t, *with)
			if !bytes.Equal(a, b) {
				t.Fatalf("report mismatch after normalizing duration and fixture-only nonces:\n%s\n%s", a, b)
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
	defer p.close()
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

type blockedProgressWriter struct {
	started chan struct{}
	unblock chan struct{}
}

func (b *blockedProgressWriter) Write(p []byte) (int, error) {
	select {
	case <-b.started:
	default:
		close(b.started)
	}
	<-b.unblock
	return len(p), nil
}
func (b *blockedProgressWriter) Close() error { return nil }

func TestProgressBlockedWriterNeverHoldsCommandOrShutdown(t *testing.T) {
	w := &blockedProgressWriter{make(chan struct{}), make(chan struct{})}
	defer close(w.unblock)
	p := startProgress(w)
	scope := progressScope{p: p, stage: "execute"}
	ctx := context.WithValue(t.Context(), progressKey{}, scope)
	scope.emit("stage", "begin", nil)
	select {
	case <-w.started:
	case <-time.After(3 * time.Second):
		t.Fatal("worker never started")
	}
	finished := make(chan error, 1)
	go func() {
		// Exercise a command while the stuck writer still has event budget.
		res, err := runProc(ctx, "", []string{"PATH=/usr/bin:/bin"}, time.Second, "true")
		if err == nil && res.Exit != 0 {
			err = errors.New("wrong process exit")
		}
		// Exhaust the budget too without releasing the worker.
		for i := 0; i < maxProgressEvents+10; i++ {
			scope.emit("command", "begin", nil)
		}
		p.close()
		finished <- err
	}()
	select {
	case err := <-finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("blocked progress writer held the run")
	}
}

type panicProgressOutput struct{}

func (panicProgressOutput) Write([]byte) (int, error) { panic("synthetic abort") }

type panicDoneContext struct{ context.Context }

func (panicDoneContext) Done() <-chan struct{} { panic("synthetic abort") }

func TestProgressPanicDoesNotReportSuccessfulReturn(t *testing.T) {
	expectPanic := func(fn func()) {
		t.Helper()
		defer func() {
			if r := recover(); r != "synthetic abort" {
				t.Fatalf("expected unchanged synthetic panic, got %v", r)
			}
		}()
		fn()
	}
	t.Run("run", func(t *testing.T) {
		f := newFixture(t, map[string]string{"README": "one"}, map[string]string{"README": "two"})
		file := filepath.Join(privateProgressDir(t), "events")
		expectPanic(func() {
			realMain([]string{"--repo", f.dir, "--base", f.base, "--head", "HEAD", "--progress-jsonl", file, "--no-history"}, panicProgressOutput{}, &bytes.Buffer{})
		})
		rows := readProgress(t, file)
		for _, r := range rows {
			if r.Unit == "run" && r.Edge == "end" {
				t.Fatal("panic reported a completed run")
			}
		}
	})
	t.Run("command", func(t *testing.T) {
		p, file := newTestProgress(t)
		scope := progressScope{p: p, stage: "execute"}
		ctx := context.WithValue(panicDoneContext{t.Context()}, progressKey{}, scope)
		expectPanic(func() { _, _ = runProc(ctx, "", []string{"PATH=/usr/bin:/bin"}, time.Second, "true") })
		p.close()
		rows := readProgress(t, file)
		if len(rows) != 1 || rows[0].Edge != "begin" || rows[0].Exit != nil {
			t.Fatal("panic reported a completed command")
		}
	})
}
