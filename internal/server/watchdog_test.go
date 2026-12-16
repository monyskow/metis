package server

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

// TestWatchMemory runs the decisions of watchMemory over a scripted series
// of readings, two ticks per reading: the state must hold across them.
func TestWatchMemory(t *testing.T) {
	w := memoryState{limit: 1000, warnAt: 600}
	steps := []struct {
		name string
		pid  int
		rss  uint64
		err  error
		want []MemoryKind
	}{
		{"low", 100, 100, nil, nil},
		{"60% warns", 100, 600, nil, []MemoryKind{MemoryWarning}},
		{"still above 60%: no repeat", 100, 900, nil, nil},
		{"back below 60%", 100, 500, nil, nil},
		{"crossing again warns again", 100, 700, nil, []MemoryKind{MemoryWarning}},
		{"limit itself is not over", 100, 1000, nil, nil},
		{"over", 100, 1001, nil, []MemoryKind{MemoryOver}},
		{"over once per engine", 100, 5000, nil, nil},
		{"no engine", 0, 5000, nil, nil},
		{"new engine over at once", 101, 2000, nil, []MemoryKind{MemoryOver}},
		{"read error", 102, 0, errors.New("ps failed"), []MemoryKind{MemoryUnreadable}},
		{"read error once per engine", 102, 0, errors.New("ps failed"), nil},
		{"reading works again", 102, 650, nil, []MemoryKind{MemoryWarning}},
	}
	for _, s := range steps {
		var got []MemoryKind
		report := func(ev MemoryEvent) { got = append(got, ev.Kind) }
		for range 2 {
			if s.pid == 0 {
				continue // watchMemory skips the tick
			}
			if s.err != nil {
				w.unreadable(s.pid, s.err, report)
			} else {
				w.check(s.pid, s.rss, report)
			}
		}
		if !reflect.DeepEqual(got, s.want) {
			t.Errorf("%s: events %v, want %v", s.name, got, s.want)
		}
	}
}

// A read that fails because the engine went away meanwhile is not news.
func TestWatchMemoryEngineGone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tick := make(chan time.Time)
	pids := []int{100, 0}
	pid := func() int {
		p := pids[0]
		if len(pids) > 1 {
			pids = pids[1:]
		}
		return p
	}
	read := func(int) (uint64, error) { return 0, errors.New("no such process") }
	var got []MemoryEvent
	done := make(chan struct{})
	go func() {
		defer close(done)
		watchMemory(ctx, tick, pid, read, 1000, func(ev MemoryEvent) { got = append(got, ev) })
	}()
	tick <- time.Time{}
	cancel()
	<-done
	if len(got) != 0 {
		t.Errorf("events %v, want none", got)
	}
}

// watchMemory reads the engine on each tick and reports with the values it
// read, until ctx ends.
func TestWatchMemoryLoop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	tick := make(chan time.Time)
	events := make(chan MemoryEvent, 1)
	read := func(pid int) (uint64, error) {
		if pid != 7 {
			t.Errorf("read pid %d, want 7", pid)
		}
		return 1500, nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		watchMemory(ctx, tick, func() int { return 7 }, read, 1000, func(ev MemoryEvent) { events <- ev })
	}()
	tick <- time.Time{}
	ev := <-events
	want := MemoryEvent{Kind: MemoryOver, PID: 7, Used: 1500, Limit: 1000}
	if ev != want {
		t.Errorf("event %+v, want %+v", ev, want)
	}
	cancel()
	<-done
}
