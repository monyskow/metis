package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"
)

// fakeEngine is a restarter whose Restart blocks until release.
type fakeEngine struct {
	running  atomic.Bool
	restarts atomic.Int32
	started  chan struct{} // one value per Restart call
	release  chan error    // the result of the pending Restart
}

func newFakeEngine() *fakeEngine {
	e := &fakeEngine{started: make(chan struct{}, 10), release: make(chan error)}
	e.running.Store(true)
	return e
}

func (e *fakeEngine) Restart(ctx context.Context) error {
	e.restarts.Add(1)
	e.running.Store(false)
	e.started <- struct{}{}
	select {
	case err := <-e.release:
		e.running.Store(err == nil)
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (e *fakeEngine) Running() bool { return e.running.Load() }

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
		out:    &syncBuffer{},
		cancel: cancel,
		code:   make(chan int, 1),
	}
	keys := r.keys
	if !withKeys {
		keys = nil
	}
	go func() { r.code <- supervise(ctx, r.eng, r.served, r.died, keys, r.out) }()
	t.Cleanup(cancel)
	return r
}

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
