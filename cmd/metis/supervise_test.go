package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/monyskow/metis/internal/server"
)

// fakeEngine is a restarter whose Restart blocks until release.
type fakeEngine struct {
	running  atomic.Bool
	pid      atomic.Int32 // 1 at first, one more after each good restart
	restarts atomic.Int32
	halts    atomic.Int32
	started  chan struct{} // one value per Restart call
	release  chan error    // the result of the pending Restart
}

func newFakeEngine() *fakeEngine {
	e := &fakeEngine{started: make(chan struct{}, 10), release: make(chan error)}
	e.running.Store(true)
	e.pid.Store(1)
	return e
}

func (e *fakeEngine) Restart(ctx context.Context) error {
	e.restarts.Add(1)
	e.running.Store(false)
	e.started <- struct{}{}
	select {
	case err := <-e.release:
		e.running.Store(err == nil)
		if err == nil {
			e.pid.Add(1)
		}
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (e *fakeEngine) Running() bool { return e.running.Load() }

func (e *fakeEngine) Halt() {
	e.halts.Add(1)
	e.running.Store(false)
}

func (e *fakeEngine) PID() int { return int(e.pid.Load()) }

// syncBuffer collects output written from several goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func (s *syncBuffer) waitFor(t *testing.T, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(s.String(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("output lacks %q:\n%s", want, s.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type superviseRun struct {
	eng    *fakeEngine
	served chan error
	died   chan error
	keys   chan struct{}
	memory chan server.MemoryEvent
	over   chan server.MemoryEvent
	later  atomic.Int64 // added to the clock, in nanoseconds
	out    *syncBuffer
	cancel context.CancelFunc
	code   chan int
}

func startSupervise(t *testing.T, withKeys bool) *superviseRun {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r := &superviseRun{
		eng:    newFakeEngine(),
		served: make(chan error, 1),
		died:   make(chan error, 1),
		keys:   make(chan struct{}),
		memory: make(chan server.MemoryEvent),
		over:   make(chan server.MemoryEvent),
		out:    &syncBuffer{},
		cancel: cancel,
		code:   make(chan int, 1),
	}
	keys := r.keys
	if !withKeys {
		keys = nil
	}
	go func() {
		r.code <- supervise(ctx, r.eng, r.served, r.died, keys, memoryAlerts{events: r.memory, over: r.over, running: r.running, now: r.now}, r.out)
	}()
	t.Cleanup(cancel)
	return r
}

// running is the query the fake UI runs.
func (r *superviseRun) running() []string { return []string{"SELECT big FROM wide"} }

// now is the clock, moved on by later.
func (r *superviseRun) now() time.Time { return time.Now().Add(time.Duration(r.later.Load())) }

func (r *superviseRun) exitCode(t *testing.T) int {
	t.Helper()
	select {
	case c := <-r.code:
		return c
	case <-time.After(5 * time.Second):
		t.Fatal("supervise did not return")
		return -1
	}
}

func TestSuperviseDoubleRestart(t *testing.T) {
	r := startSupervise(t, true)
	r.keys <- struct{}{}
	<-r.eng.started
	r.out.waitFor(t, "restarting the engine")

	// A slow restart must not block the loop: a second r is answered.
	r.keys <- struct{}{}
	r.out.waitFor(t, "restart already in progress")
	if n := r.eng.restarts.Load(); n != 1 {
		t.Errorf("%d restarts, want 1", n)
	}

	r.eng.release <- nil
	r.out.waitFor(t, "engine running again")
	r.cancel()
	if c := r.exitCode(t); c != exitOK {
		t.Errorf("code = %d", c)
	}
}

// The engine crashes, the user restarts it, and the crash report reaches
// the loop only during or after the restart: it must not claim that the
// healthy engine is down.
func TestSuperviseCrashDuringRestart(t *testing.T) {
	r := startSupervise(t, true)
	r.keys <- struct{}{}
	<-r.eng.started
	r.died <- errors.New("engine exited (signal: killed):\nlast output")
	r.eng.release <- nil
	r.out.waitFor(t, "engine running again")
	r.died <- errors.New("engine exited (late report)")
	r.keys <- struct{}{} // a second restart proves the loop has moved on
	<-r.eng.started
	r.eng.release <- nil
	r.cancel()
	r.exitCode(t)
	if strings.Contains(r.out.String(), "engine exited") {
		t.Errorf("stale crash reported:\n%s", r.out.String())
	}
}

func TestSuperviseCrash(t *testing.T) {
	t.Run("with a terminal", func(t *testing.T) {
		r := startSupervise(t, true)
		r.eng.running.Store(false)
		r.died <- errors.New("engine exited (signal: killed):\nlast output")
		r.out.waitFor(t, "type r and Enter to restart it")
		if strings.Contains(r.out.String(), "last output") {
			t.Errorf("engine output repeated:\n%s", r.out.String())
		}
		r.keys <- struct{}{}
		<-r.eng.started
		r.eng.release <- nil
		r.out.waitFor(t, "engine running again")
		r.cancel()
		if c := r.exitCode(t); c != exitOK {
			t.Errorf("code = %d", c)
		}
	})
	t.Run("without a terminal", func(t *testing.T) {
		r := startSupervise(t, false)
		r.eng.running.Store(false)
		r.died <- errors.New("engine exited (signal: killed)")
		if c := r.exitCode(t); c != exitFailed {
			t.Errorf("code = %d, want %d", c, exitFailed)
		}
	})
}

func TestSuperviseRestartFails(t *testing.T) {
	r := startSupervise(t, true)
	r.keys <- struct{}{}
	<-r.eng.started
	r.eng.release <- errors.New("sources.sql failed (exit status 1):\nCatalog Error")
	r.out.waitFor(t, "restart failed: sources.sql failed (exit status 1)\n")
	r.cancel()
	r.exitCode(t)
}

func TestSuperviseUIServerError(t *testing.T) {
	r := startSupervise(t, true)
	r.served <- errors.New("accept: too many open files")
	if c := r.exitCode(t); c != exitFailed {
		t.Errorf("code = %d, want %d", c, exitFailed)
	}
}

// Signals end the loop even while a restart hangs.
func TestSuperviseStopDuringRestart(t *testing.T) {
	r := startSupervise(t, true)
	r.keys <- struct{}{}
	<-r.eng.started
	r.cancel()
	if c := r.exitCode(t); c != exitOK {
		t.Errorf("code = %d", c)
	}
}

// Over the limit, supervise names the running query, says what is lost
// and restarts the engine like the restart key; a second event while the
// restart runs does not start another one.
func TestSuperviseMemoryOver(t *testing.T) {
	for _, withKeys := range []bool{true, false} {
		r := startSupervise(t, withKeys)
		r.over <- server.MemoryEvent{Kind: server.MemoryOver, PID: 1, Used: 9e9, Limit: 8e9}
		<-r.eng.started
		r.out.waitFor(t, "DuckDB uses 9.0 GB of memory, more than the -max-memory limit of 8.0 GB; restarting it\n")
		r.out.waitFor(t, "metis: running query: SELECT big FROM wide\n")
		r.out.waitFor(t, "COPY TO")
		r.over <- server.MemoryEvent{Kind: server.MemoryOver, PID: 1, Used: 9e9, Limit: 8e9}
		r.eng.release <- nil
		r.out.waitFor(t, "engine running again")
		if n := r.eng.restarts.Load(); n != 1 {
			t.Errorf("keys %v: %d restarts, want 1", withKeys, n)
		}
		r.cancel()
		if c := r.exitCode(t); c != exitOK {
			t.Errorf("keys %v: code = %d", withKeys, c)
		}
	}
}

// A warning is one line and no restart.
func TestSuperviseMemoryWarning(t *testing.T) {
	r := startSupervise(t, true)
	r.memory <- server.MemoryEvent{Kind: server.MemoryWarning, Used: 5e9, Limit: 8e9}
	r.out.waitFor(t, "metis: warning: DuckDB uses 5.0 GB of memory, over 60% of the -max-memory limit of 8.0 GB; at the limit metis restarts it\n")
	r.memory <- server.MemoryEvent{Kind: server.MemoryUnreadable, Limit: 8e9, Err: errors.New("ps failed")}
	r.out.waitFor(t, "cannot read DuckDB's memory use (ps failed)")
	r.cancel()
	r.exitCode(t)
	if n := r.eng.restarts.Load(); n != 0 {
		t.Errorf("%d restarts, want 0", n)
	}
	if strings.Contains(r.out.String(), "running query") {
		t.Errorf("warning names queries:\n%s", r.out.String())
	}
}

// Without a terminal, a failed watchdog restart ends metis serve, as a
// crash does: nobody could bring the engine back.
func TestSuperviseMemoryRestartFails(t *testing.T) {
	r := startSupervise(t, false)
	r.over <- server.MemoryEvent{Kind: server.MemoryOver, PID: 1, Used: 9e9, Limit: 8e9}
	<-r.eng.started
	r.eng.release <- errors.New("sources.sql failed (exit status 1)")
	if c := r.exitCode(t); c != exitFailed {
		t.Errorf("code = %d, want %d", c, exitFailed)
	}
	if !strings.Contains(r.out.String(), "restart failed: sources.sql failed") {
		t.Errorf("output:\n%s", r.out.String())
	}
}

// A MemoryOver that arrives during a restart restarts the new engine once
// the restart is done, but one about the old engine does not; nor does a
// late one about an engine that is gone.
func TestSuperviseMemoryOverDuringRestart(t *testing.T) {
	over := func(pid int) server.MemoryEvent {
		return server.MemoryEvent{Kind: server.MemoryOver, PID: pid, Used: 9e9, Limit: 8e9}
	}
	t.Run("old engine", func(t *testing.T) {
		r := startSupervise(t, true)
		r.keys <- struct{}{}
		<-r.eng.started
		r.over <- over(1)
		r.eng.release <- nil
		r.out.waitFor(t, "engine running again")
		r.over <- over(1)    // late, the engine is 2 now
		r.keys <- struct{}{} // a second restart proves the loop has moved on
		<-r.eng.started
		r.eng.release <- nil
		r.cancel()
		r.exitCode(t)
		if n := r.eng.restarts.Load(); n != 2 {
			t.Errorf("%d restarts, want 2 (the keys only)", n)
		}
		if strings.Contains(r.out.String(), "-max-memory") {
			t.Errorf("stale event reported:\n%s", r.out.String())
		}
	})
	t.Run("new engine", func(t *testing.T) {
		r := startSupervise(t, true)
		r.keys <- struct{}{}
		<-r.eng.started
		r.over <- over(2) // the new engine, up but not yet reported
		r.eng.release <- nil
		<-r.eng.started
		r.out.waitFor(t, "more than the -max-memory limit")
		r.eng.release <- nil
		r.cancel()
		r.exitCode(t)
		if n := r.eng.restarts.Load(); n != 2 {
			t.Errorf("%d restarts, want 2", n)
		}
	})
}

// overAndRestart sends a MemoryOver about the current engine and lets the
// restart it starts succeed.
func (r *superviseRun) overAndRestart(t *testing.T) {
	t.Helper()
	r.over <- server.MemoryEvent{Kind: server.MemoryOver, PID: r.eng.PID(), Used: 9e9, Limit: 8e9}
	r.release(t)
}

// release lets the pending restart succeed and waits until supervise has
// reported it.
func (r *superviseRun) release(t *testing.T) {
	t.Helper()
	<-r.eng.started
	done := strings.Count(r.out.String(), "engine running again")
	r.eng.release <- nil
	deadline := time.Now().Add(5 * time.Second)
	for strings.Count(r.out.String(), "engine running again") == done {
		if time.Now().After(deadline) {
			t.Fatalf("restart not reported:\n%s", r.out.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// After memoryRestartLimit restarts for memory within the window, the next
// MemoryOver stops the engine instead: it is not left running over the
// limit. With a terminal r starts it again and clears the count; without
// one metis exits 1.
func TestSuperviseMemoryRestartLimit(t *testing.T) {
	t.Run("with a terminal", func(t *testing.T) {
		r := startSupervise(t, true)
		for range memoryRestartLimit {
			r.overAndRestart(t)
		}
		r.over <- server.MemoryEvent{Kind: server.MemoryOver, PID: r.eng.PID(), Used: 9e9, Limit: 8e9}
		r.out.waitFor(t, "more than the -max-memory limit of 8.0 GB; stopped it, as it was restarted 3 times in 2m0s for going over -max-memory\n")
		r.out.waitFor(t, "type r and Enter to start it")
		if r.eng.Running() || r.eng.halts.Load() != 1 {
			t.Errorf("running %v, %d halts; want stopped once", r.eng.Running(), r.eng.halts.Load())
		}
		r.keys <- struct{}{}
		r.release(t)
		// The count starts again after r: this one restarts.
		r.overAndRestart(t)
		r.cancel()
		r.exitCode(t)
		if n := r.eng.restarts.Load(); n != memoryRestartLimit+2 {
			t.Errorf("%d restarts, want %d", n, memoryRestartLimit+2)
		}
	})
	t.Run("without a terminal", func(t *testing.T) {
		r := startSupervise(t, false)
		for range memoryRestartLimit {
			r.overAndRestart(t)
		}
		r.over <- server.MemoryEvent{Kind: server.MemoryOver, PID: r.eng.PID(), Used: 9e9, Limit: 8e9}
		if c := r.exitCode(t); c != exitFailed {
			t.Errorf("code = %d, want %d", c, exitFailed)
		}
		if r.eng.halts.Load() != 1 {
			t.Error("engine not stopped")
		}
		if !strings.Contains(r.out.String(), "raise -max-memory") {
			t.Errorf("no advice:\n%s", r.out.String())
		}
	})
	t.Run("restarts older than the window", func(t *testing.T) {
		r := startSupervise(t, false)
		for range memoryRestartLimit {
			r.overAndRestart(t)
		}
		r.later.Store(int64(memoryRestartWindow))
		r.overAndRestart(t)
		r.cancel()
		r.exitCode(t)
		if r.eng.halts.Load() != 0 {
			t.Error("engine stopped")
		}
	})
}

// A restart whose engine went over the limit while starting is the same
// loop: no retry on its own, exit 1 without a terminal.
func TestSuperviseRestartOverMemory(t *testing.T) {
	for _, withKeys := range []bool{true, false} {
		r := startSupervise(t, withKeys)
		r.over <- server.MemoryEvent{Kind: server.MemoryOver, PID: 1, Used: 9e9, Limit: 8e9}
		<-r.eng.started
		r.eng.release <- fmt.Errorf("%w: 9000 MB used, limit 8000 MB", server.ErrOverMemory)
		r.out.waitFor(t, "needs more memory than -max-memory allows\nmetis: raise -max-memory")
		if !withKeys {
			if c := r.exitCode(t); c != exitFailed {
				t.Errorf("code = %d, want %d", c, exitFailed)
			}
			continue
		}
		r.out.waitFor(t, "type r and Enter to start it")
		r.cancel()
		if c := r.exitCode(t); c != exitOK {
			t.Errorf("code = %d", c)
		}
	}
}

// sendOver never blocks and keeps the newest event.
func TestSendOver(t *testing.T) {
	ch := make(chan server.MemoryEvent, 1)
	for pid := 1; pid <= 3; pid++ {
		sendOver(ch, server.MemoryEvent{Kind: server.MemoryOver, PID: pid})
	}
	if ev := <-ch; ev.PID != 3 {
		t.Errorf("got the event of pid %d, want 3", ev.PID)
	}
}

func TestReadRestartKeyErrors(t *testing.T) {
	var out syncBuffer
	ch := readRestartKey(iotest.ErrReader(errors.New("boom")), &out)
	out.waitFor(t, "restart key disabled: boom")
	select {
	case <-ch:
		t.Error("restart without input")
	default:
	}

	var eof syncBuffer
	readRestartKey(strings.NewReader("r"), &eof)
	eof.waitFor(t, "restart key disabled: EOF")
}
