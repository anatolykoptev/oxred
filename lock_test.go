// SPDX-License-Identifier: Apache-2.0

package main

// Tests for the host lock: N slot files behind a project-aware ticket queue.

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestLockSlots(t *testing.T) {
	cases := []struct {
		env  string
		want int
	}{
		{"", defaultLockSlots},
		{"1", 1},
		{"4", 4},
		{"0", defaultLockSlots},
		{"-1", defaultLockSlots},
		{"x", defaultLockSlots},
	}
	for _, c := range cases {
		t.Setenv("OXRED_SLOTS", c.env)
		if got := lockSlots(); got != c.want {
			t.Errorf("OXRED_SLOTS=%q: lockSlots() = %d, want %d", c.env, got, c.want)
		}
	}
}

// lockTestEnv points OXRED_LOCK at a fresh path and shrinks the queue poll
// interval so the tests stay fast.
func lockTestEnv(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "lock")
	t.Setenv("OXRED_LOCK", p)
	old := lockPollInterval
	lockPollInterval = 10 * time.Millisecond
	t.Cleanup(func() { lockPollInterval = old })
	return p
}

// waitAcquire reads one acquisition from ch or fails the test.
func waitAcquire(t *testing.T, ch chan int, why string) int {
	t.Helper()
	select {
	case got := <-ch:
		return got
	case <-time.After(30 * time.Second):
		t.Fatalf("%s", why)
		return 0
	}
}

// spawnRun starts a lockHost holder that reports its index on acquired
// and releases when rel closes.
func spawnRun(t *testing.T, wg *sync.WaitGroup, acquired chan int, idx int, rel chan struct{}) {
	t.Helper()
	wg.Add(1)
	go func() {
		defer wg.Done()
		unlock, _, err := lockHost(io.Discard)
		if err != nil {
			t.Errorf("run %d: lockHost: %v", idx, err)
			return
		}
		acquired <- idx
		<-rel
		unlock()
	}()
}

// TestLockHostTwoSlotsThenThirdWaits: with OXRED_SLOTS=2 two runs hold
// slots at once and a third waits until a holder releases.
func TestLockHostTwoSlotsThenThirdWaits(t *testing.T) {
	lockTestEnv(t)
	t.Setenv("OXRED_SLOTS", "2")
	const runs = 3
	acquired := make(chan int, runs)
	release := make([]chan struct{}, runs)
	var wg sync.WaitGroup
	for i := range release {
		release[i] = make(chan struct{})
	}
	// Runs arrive one at a time: run 0 acquires, then run 1 acquires while
	// run 0 still holds (no release sent yet) — two runs hold at once.
	for i := 0; i < 2; i++ {
		spawnRun(t, &wg, acquired, i, release[i])
		if got := waitAcquire(t, acquired, fmt.Sprintf("run %d never acquired a slot", i)); got != i {
			t.Fatalf("expected run %d, got %d", i, got)
		}
	}
	// The third run must wait while both slots are held.
	spawnRun(t, &wg, acquired, 2, release[2])
	select {
	case got := <-acquired:
		t.Fatalf("run %d acquired a slot while 2 runs hold it", got)
	case <-time.After(500 * time.Millisecond):
	}
	close(release[0])
	if got := waitAcquire(t, acquired, "the third run did not acquire after a holder released"); got != 2 {
		t.Fatalf("expected the third run to acquire, got %d", got)
	}
	close(release[1])
	close(release[2])
	wg.Wait()
}

// TestLockHostOneSlotSerialises: with OXRED_SLOTS=1 the second run waits
// for the first, reproducing the old one-at-a-time behaviour.
func TestLockHostOneSlotSerialises(t *testing.T) {
	lockTestEnv(t)
	t.Setenv("OXRED_SLOTS", "1")
	const runs = 2
	acquired := make(chan int, runs)
	release := make([]chan struct{}, runs)
	var wg sync.WaitGroup
	for i := range release {
		release[i] = make(chan struct{})
	}
	spawnRun(t, &wg, acquired, 0, release[0])
	if got := waitAcquire(t, acquired, "the first run never acquired a slot"); got != 0 {
		t.Fatalf("expected the first run, got %d", got)
	}
	spawnRun(t, &wg, acquired, 1, release[1])
	select {
	case got := <-acquired:
		t.Fatalf("run %d acquired while the first run holds the only slot", got)
	case <-time.After(500 * time.Millisecond):
	}
	close(release[0])
	if got := waitAcquire(t, acquired, "the second run did not acquire after the first released"); got != 1 {
		t.Fatalf("expected the second run, got %d", got)
	}
	close(release[1])
	wg.Wait()
}

// TestLockHostFIFOOrder: a run that arrives after a holder released, but
// before the waiter ahead of it has polled again, must not jump that waiter.
// Poll-and-grab (the pre-#70 lock) fails this: the newcomer's first attempt
// takes the free lock while the earlier waiter is still asleep.
func TestLockHostFIFOOrder(t *testing.T) {
	p := lockTestEnv(t)
	t.Setenv("OXRED_SLOTS", "1")
	// Long enough that the late arrival lands inside the waiter's sleep.
	lockPollInterval = 400 * time.Millisecond
	qd := queueDir(p)
	for iter := 0; iter < 3; iter++ {
		acquired := make(chan int, 2)
		var wg sync.WaitGroup
		rel := []chan struct{}{make(chan struct{}), make(chan struct{}), make(chan struct{})}
		closed := make([]sync.Once, len(rel))
		closeRel := func(i int) { closed[i].Do(func() { close(rel[i]) }) }
		// Never leave a worker blocked if an assertion below fails.
		defer func() {
			for i := range rel {
				closeRel(i)
			}
			wg.Wait()
		}()
		held := make(chan struct{})
		holderDone := make(chan struct{})
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer close(holderDone)
			unlock, _, err := lockHost(io.Discard)
			if err != nil {
				t.Errorf("holder: %v", err)
				close(held)
				return
			}
			close(held)
			<-rel[0]
			unlock()
		}()
		<-held
		// The waiter arrives while the holder holds, and sleeps its poll.
		spawnRun(t, &wg, acquired, 1, rel[1])
		// Wait for its ticket; with the pre-#70 lock there is no queue, so
		// fall through after a moment and let the order assertion decide.
		for end := time.Now().Add(2 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			if es, err := os.ReadDir(qd); err == nil && len(es) == 1 {
				break
			}
		}
		closeRel(0)
		<-holderDone
		// The late run arrives after the release, inside the waiter's sleep.
		spawnRun(t, &wg, acquired, 2, rel[2])
		first := waitAcquire(t, acquired, "no run acquired after the holder released")
		if first != 1 {
			t.Fatalf("iteration %d: run %d acquired first, want the earlier waiter (1)", iter, first)
		}
		closeRel(1)
		if second := waitAcquire(t, acquired, "the late run never acquired"); second != 2 {
			t.Fatalf("iteration %d: expected the late run second, got %d", iter, second)
		}
		closeRel(2)
		wg.Wait()
	}
}

// TestLockHostReapsStaleTickets: a ticket whose pid is gone (a crashed
// waiter) is reaped and must not wedge the queue behind it.
func TestLockHostReapsStaleTickets(t *testing.T) {
	p := lockTestEnv(t)
	t.Setenv("OXRED_SLOTS", "1")
	// A short bound so a wedged queue fails fast instead of waiting 30m.
	t.Setenv("OXRED_LOCK_WAIT", "2s")
	// A pid that is dead for sure: a reaped child process.
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatalf("spawn true: %v", err)
	}
	deadPid := cmd.Process.Pid
	qd := queueDir(p)
	if err := os.MkdirAll(qd, 0o700); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(qd, "00000001-"+strconv.Itoa(deadPid))
	if err := os.WriteFile(stale, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		unlock, _, err := lockHost(io.Discard)
		if err == nil {
			unlock()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("a stale ticket wedged the queue: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("lockHost hung behind a stale ticket")
	}
	entries, err := os.ReadDir(qd)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("queue not drained after acquisition: %d entries", len(entries))
	}
}

// TestLockHostReapsTicketOfReusedPid: a ticket whose pid names a live
// process but which nobody holds (the waiter died and its pid was reused)
// must be reaped, not kept alive by a pid check.
func TestLockHostReapsTicketOfReusedPid(t *testing.T) {
	p := lockTestEnv(t)
	t.Setenv("OXRED_SLOTS", "1")
	t.Setenv("OXRED_LOCK_WAIT", "2s")
	qd := queueDir(p)
	if err := os.MkdirAll(qd, 0o700); err != nil {
		t.Fatal(err)
	}
	// This test process is certainly alive; no one holds the ticket.
	stale := filepath.Join(qd, "00000001-"+strconv.Itoa(os.Getpid()))
	if err := os.WriteFile(stale, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	unlock, _, err := lockHost(io.Discard)
	if err != nil {
		t.Fatalf("a ticket with a reused pid wedged the queue: %v", err)
	}
	unlock()
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("the unheld ticket was not reaped: %v", err)
	}
}

// TestLockHostIgnoresForeignQueueEntries: a stray file in the queue
// directory is neither a ticket nor a reason to block the head.
func TestLockHostIgnoresForeignQueueEntries(t *testing.T) {
	p := lockTestEnv(t)
	t.Setenv("OXRED_SLOTS", "1")
	t.Setenv("OXRED_LOCK_WAIT", "2s")
	qd := queueDir(p)
	if err := os.MkdirAll(qd, 0o700); err != nil {
		t.Fatal(err)
	}
	stray := filepath.Join(qd, ".DS_Store")
	if err := os.WriteFile(stray, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	unlock, _, err := lockHost(io.Discard)
	if err != nil {
		t.Fatalf("a stray queue entry wedged the queue: %v", err)
	}
	unlock()
	if _, err := os.Stat(stray); err != nil {
		t.Errorf("the stray entry was touched: %v", err)
	}
}

// TestLockHostWaitBoundsTheQueueMutex: the wait deadline covers the queue
// mutex too. An older binary holds the lock file for a whole run; a new run
// must give up at OXRED_LOCK_WAIT instead of blocking behind it.
func TestLockHostWaitBoundsTheQueueMutex(t *testing.T) {
	p := lockTestEnv(t)
	t.Setenv("OXRED_LOCK_WAIT", "300ms")
	f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		unlock, _, err := lockHost(io.Discard)
		if err == nil {
			unlock()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("lockHost acquired while the mutex file was held")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("lockHost blocked past OXRED_LOCK_WAIT on the queue mutex")
	}
}

// TestLockHostSkipsUnreadableDeadTicket: a dead run's ticket this process
// cannot open (mode 0200) is skipped, not counted as a waiter, so it does
// not stall the queue.
func TestLockHostSkipsUnreadableDeadTicket(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens any file")
	}
	p := lockTestEnv(t)
	t.Setenv("OXRED_SLOTS", "2")
	t.Setenv("OXRED_LOCK_WAIT", "3s")
	qd := queueDir(p)
	if err := os.MkdirAll(qd, 0o700); err != nil {
		t.Fatal(err)
	}
	dead := filepath.Join(qd, "00000001-999999")
	if err := os.WriteFile(dead, nil, 0o200); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dead, 0o200); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	unlock, _, err := lockHost(io.Discard)
	if err != nil {
		t.Fatalf("an unreadable dead ticket stalled the queue: %v", err)
	}
	unlock()
	if d := time.Since(start); d > time.Second {
		t.Fatalf("admission took %s behind an unreadable dead ticket", d)
	}
}

// TestLockHostTicketOpenUnderRestrictiveUmask: a run's ticket must stay
// openable by other runs whatever the creator's umask.
func TestLockHostTicketOpenUnderRestrictiveUmask(t *testing.T) {
	qd := t.TempDir()
	old := syscall.Umask(0o400)
	t.Cleanup(func() { syscall.Umask(old) })
	name, f, err := takeTicket(qd)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	r, err := os.OpenFile(filepath.Join(qd, name), os.O_RDONLY, 0)
	if err != nil {
		t.Fatalf("the ticket cannot be reopened: %v", err)
	}
	r.Close()
}

// TestLockHostLiveEarlierTicketDelaysAndOwnTicketLossDoesNot: a lower ticket
// that a live run holds keeps the waiter queued even with a free slot; and a
// waiter whose own ticket vanished is still admitted once the lower one goes.
func TestLockHostLiveEarlierTicketDelaysAndOwnTicketLossDoesNot(t *testing.T) {
	p := lockTestEnv(t)
	t.Setenv("OXRED_SLOTS", "1")
	t.Setenv("OXRED_LOCK_WAIT", "5s")
	qd := queueDir(p)
	if err := os.MkdirAll(qd, 0o700); err != nil {
		t.Fatal(err)
	}
	lowName := "00000001-" + strconv.Itoa(os.Getpid())
	low, err := os.OpenFile(filepath.Join(qd, lowName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer low.Close()
	if err := syscall.Flock(int(low.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		unlock, _, err := lockHost(io.Discard)
		if err == nil {
			unlock()
		}
		done <- err
	}()
	// Wait for the waiter's own ticket (the second entry), then delete it.
	var own string
	for end := time.Now().Add(5 * time.Second); own == "" && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		es, _ := os.ReadDir(qd)
		for _, e := range es {
			if e.Name() != lowName {
				own = e.Name()
			}
		}
	}
	if own == "" {
		t.Fatal("the waiter never took a ticket")
	}
	select {
	case err := <-done:
		t.Fatalf("the waiter was admitted behind a live earlier ticket (err %v)", err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := os.Remove(filepath.Join(qd, own)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	low.Close() // the earlier run ends: its flock goes
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("a waiter whose ticket vanished was never admitted: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("a waiter whose ticket vanished was never admitted")
	}
}

type queueWriter func()

func (w queueWriter) Write(p []byte) (int, error) { w(); return len(p), nil }

// A linked worktree waiting ahead of two other projects gets the spare
// only after both have had a turn. When they finish, A can use both slots.
func TestLockHostProjectFairness(t *testing.T) {
	lockTestEnv(t)
	t.Setenv("OXRED_SLOTS", "2")
	t.Setenv("OXRED_LOCK_WAIT", "0s")
	git := func(dir string, args ...string) {
		t.Helper()
		if b, err := exec.Command("git", append([]string{"-C", dir, "-c", "core.hooksPath=/dev/null"}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, b)
		}
	}
	a, b, c := t.TempDir(), t.TempDir(), t.TempDir()
	for _, dir := range []string{a, b, c} {
		git(dir, "init", "-q")
		git(dir, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "base", "--allow-empty")
	}
	linked := filepath.Join(t.TempDir(), "linked")
	git(a, "worktree", "add", "-q", "--detach", linked)
	var wg sync.WaitGroup
	acquired := make(chan int, 5)
	var releases []chan struct{}
	defer func() {
		for _, ch := range releases {
			if ch != nil {
				close(ch)
			}
		}
		wg.Wait()
	}()
	release := func(i int) { close(releases[i]); releases[i] = nil }
	for i, repo := range []string{a, a, linked, b, c} {
		if i == 1 {
			t.Setenv("OXRED_LOCK_WAIT", "10s")
		}
		rel := make(chan struct{})
		releases = append(releases, rel)
		notice := make(chan struct{})
		var notify sync.Once
		// The CLI publishes its report while still holding the slot. Block
		// there to control release order without guessing how long a run takes.
		out := queueWriter(func() { acquired <- i; <-rel })
		errOut := queueWriter(func() { notify.Do(func() { close(notice) }) })
		wg.Add(1)
		go func() {
			defer wg.Done()
			rc := realMain([]string{"--repo", repo, "--base", "HEAD", "--head", "HEAD", "--no-history"}, out, errOut)
			if rc == exitCodes["ERROR"] || rc == exitCodes["USAGE"] {
				t.Errorf("run %d failed with exit %d", i, rc)
			}
		}()
		if i < 2 {
			if got := waitAcquire(t, acquired, "same project could not fill idle capacity"); got != i {
				t.Fatalf("got %d want %d", got, i)
			}
		} else {
			select {
			case <-notice:
			case <-time.After(3 * time.Second):
				t.Fatalf("run %d did not queue", i)
			}
		}
	}
	for _, pair := range [][2]int{{1, 3}, {3, 4}, {4, 2}} {
		release(pair[0])
		if got := waitAcquire(t, acquired, "no next project"); got != pair[1] {
			t.Fatalf("admitted run %d, want %d", got, pair[1])
		}
	}
}
