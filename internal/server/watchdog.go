package server

import (
	"context"
	"time"
)

// MemoryInterval is how often the watchdog reads the engine's memory. A
// result that httpserver builds grew by about 4 GB per second on an M-series
// Mac (TestRealMemoryWatchdog), so the interval is short; one reading costs
// a few milliseconds at most (on macOS one run of ps).
const MemoryInterval = 250 * time.Millisecond

// MemoryWarnPercent is the share of Options.MaxMemory at which the watchdog
// sends MemoryWarning, ahead of MemoryOver at the limit itself.
const MemoryWarnPercent = 60

// MemoryKind says what a MemoryEvent reports.
type MemoryKind int

// The kinds of MemoryEvent.
const (
	// MemoryWarning: the engine crossed MemoryWarnPercent of the limit. It
	// comes again only after the engine went below that share.
	MemoryWarning MemoryKind = iota + 1
	// MemoryOver: the engine is above the limit. It comes once per engine
	// process; the receiver is expected to restart the engine.
	MemoryOver
	// MemoryUnreadable: the engine's memory could not be read; Err says why.
	// It comes once per engine process. The watchdog keeps trying.
	MemoryUnreadable
)

// MemoryEvent is what the watchdog reports through Options.OnMemory.
type MemoryEvent struct {
	Kind  MemoryKind
	PID   int    // the engine process the event is about
	Used  uint64 // the engine's memory in bytes (see processMemory); 0 for MemoryUnreadable
	Limit uint64 // Options.MaxMemory
	Err   error  // MemoryUnreadable only
}

// readMemory returns the memory a process uses in bytes: what the OS counts
// against the machine's RAM, including memory it compressed or swapped out
// (see processMemory per platform). Tests replace it.
var readMemory = processMemory

// watchMemory reads the memory of the engine pid returns (0 = none running)
// on every tick until ctx ends, and calls report as MemoryEvent describes.
// The ticks and the reader are parameters so tests can drive it without a
// clock or real memory pressure.
func watchMemory(ctx context.Context, tick <-chan time.Time, pid func() int, read func(pid int) (uint64, error), limit uint64, report func(MemoryEvent)) {
	w := memoryState{limit: limit, warnAt: limit / 100 * MemoryWarnPercent}
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick:
		}
		p := pid()
		if p == 0 {
			continue
		}
		used, err := read(p)
		if err != nil {
			// An engine that exits or is restarted between pid and read is
			// not worth a message; one that keeps running is.
			if pid() == p {
				w.unreadable(p, err, report)
			}
			continue
		}
		w.check(p, used, report)
	}
}

// memoryState is what watchMemory remembers between ticks.
type memoryState struct {
	limit, warnAt uint64
	pid           int  // the engine the flags below are about
	warned        bool // a warning went out and the engine stayed above warnAt
	over          bool // MemoryOver went out for pid
	failed        bool // MemoryUnreadable went out for pid
}

// forPID resets the state when a new engine process runs.
func (w *memoryState) forPID(pid int) {
	if w.pid != pid {
		*w = memoryState{limit: w.limit, warnAt: w.warnAt, pid: pid}
	}
}

func (w *memoryState) unreadable(pid int, err error, report func(MemoryEvent)) {
	w.forPID(pid)
	if w.failed {
		return
	}
	w.failed = true
	report(MemoryEvent{Kind: MemoryUnreadable, PID: pid, Limit: w.limit, Err: err})
}

func (w *memoryState) check(pid int, used uint64, report func(MemoryEvent)) {
	w.forPID(pid)
	switch {
	case used > w.limit:
		if !w.over {
			w.over = true
			report(MemoryEvent{Kind: MemoryOver, PID: pid, Used: used, Limit: w.limit})
		}
	case used >= w.warnAt:
		if !w.warned {
			w.warned = true
			report(MemoryEvent{Kind: MemoryWarning, PID: pid, Used: used, Limit: w.limit})
		}
	default:
		w.warned = false
	}
}
