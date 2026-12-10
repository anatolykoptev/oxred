// SPDX-License-Identifier: Apache-2.0

package main

// Tests for the host lock: N slot files behind a FIFO ticket queue.

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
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
		unlock, err := lockHost(io.Discard)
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
	lockTestEnv(t)
	t.Setenv("OXRED_SLOTS", "1")
	// Long enough that the late arrival lands inside the waiter's sleep.
	lockPollInterval = 400 * time.Millisecond
	for iter := 0; iter < 3; iter++ {
		acquired := make(chan int, 2)
		relHolder := make(chan struct{})
		rel := []chan struct{}{make(chan struct{}), make(chan struct{})}
		var wg sync.WaitGroup
		spawnRun(t, &wg, acquired, 0, relHolder)
		if got := waitAcquire(t, acquired, "the holder never acquired"); got != 0 {
			t.Fatalf("iteration %d: expected the holder, got %d", iter, got)
		}
		// The waiter arrives while the holder holds, and sleeps its poll.
		spawnRun(t, &wg, acquired, 1, rel[0])
		time.Sleep(100 * time.Millisecond)
		close(relHolder)
		// The late run arrives after the release, inside the waiter's sleep.
		time.Sleep(50 * time.Millisecond)
		spawnRun(t, &wg, acquired, 2, rel[1])
		first := waitAcquire(t, acquired, "no run acquired after the holder released")
		if first != 1 {
			t.Fatalf("iteration %d: run %d acquired first, want the earlier waiter (1)", iter, first)
		}
		close(rel[0])
		if second := waitAcquire(t, acquired, "the late run never acquired"); second != 2 {
			t.Fatalf("iteration %d: expected the late run second, got %d", iter, second)
		}
		close(rel[1])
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
		unlock, err := lockHost(io.Discard)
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
