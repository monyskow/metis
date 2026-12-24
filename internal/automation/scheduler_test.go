package automation

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/monyskow/metis/internal/metisrun"
)

// stopTakes is how long a fake run needs to end after it was asked to.
const stopTakes = 3 * time.Second

// fakeRun is how one run of a task goes.
type fakeRun struct {
	takes time.Duration
	state metisrun.State
	err   error // with an empty state: metis run did not start
}

// safeBuffer collects the output of the scheduler, which runs in a goroutine
// of its own.
type safeBuffer struct {
	mu      sync.Mutex
	buffer  bytes.Buffer
	blocked chan struct{} // when set, Write waits until it is closed
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	blocked := b.blocked
	b.mu.Unlock()
	if blocked != nil {
		<-blocked
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(p)
}

// block makes the output wait, like a terminal in which text is selected,
// until release is called.
func (b *safeBuffer) block() (release func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	blocked := make(chan struct{})
	b.blocked = blocked
	return func() { close(blocked) }
}

// take returns what was written since the last call.
func (b *safeBuffer) take() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	defer b.buffer.Reset()
	return b.buffer.String()
}

// schedulerTest is a scheduler that runs in the fake time of testing/synctest,
// with fake runs instead of metis run.
type schedulerTest struct {
	t         *testing.T
	out       safeBuffer
	stop      context.CancelFunc
	done      chan struct{} // closed when the scheduler has returned
	clockMove atomic.Int64  // how far the clock of the server was set, in nanoseconds

	mu          sync.Mutex
	recorded    []recordedRun
	diskError   error         // when set, no run gets into the history
	diskBlocked chan struct{} // when set, the disk hangs until it is closed
	notesIn     string        // when set, the notes are real ones in this workspace
	noteError   error         // when set, no run gets a note

	runs   map[string][]fakeRun // the next runs of each task; when used up, a run is ok after 1 second
	active []Task
}

// testScheduler runs test next to a scheduler with the tasks. The clock of the
// server shows the time clock at the start, in Europe/Warsaw.
func testScheduler(t *testing.T, clock string, tasks []Task, runs map[string][]fakeRun, test func(s *schedulerTest)) {
	t.Helper()
	zone := loadZone(t, "Europe/Warsaw")
	clockStart, err := time.ParseInLocation(timeLayout, clock, zone)
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		begin := time.Now()
		ctx, stop := context.WithCancel(t.Context())
		s := &schedulerTest{t: t, stop: stop, done: make(chan struct{}), runs: runs}
		now := func() time.Time {
			return clockStart.Add(time.Since(begin) + time.Duration(s.clockMove.Load()))
		}
		go func() {
			defer close(s.done)
			lines := newLineWriter(&s.out, now, zone)
			defer lines.close()
			scheduler := &scheduler{run: s.run, now: now, zone: zone, lines: lines, notes: newNoteKeeper(s.createNote), history: newHistoryWriter(s.record), ended: make(chan endedRun)}
			scheduler.runTasks(ctx, tasks)
		}()
		test(s)
		stop()
		<-s.done
	})
}

func (s *schedulerTest) run(ctx context.Context, task Task, _ *runNote, output io.Writer) (metisrun.Result, error) {
	run := s.begin(task)
	defer s.end(task)
	if run.state == "" {
		return metisrun.Result{}, run.err
	}
	result := metisrun.Result{State: run.state, Start: time.Now()}
	if run.state == metisrun.StateFailed {
		result.ExitCode = 1
	}
	select {
	case <-time.After(run.takes):
	case <-ctx.Done():
		time.Sleep(stopTakes)
		result.State = metisrun.StateStopped
	}
	result.End = time.Now()
	fmt.Fprintf(output, "some output\nreport of %s\n", task.Name)
	return result, run.err
}

// waitForDisk returns when the disk does not hang.
func (s *schedulerTest) waitForDisk() {
	s.mu.Lock()
	blocked := s.diskBlocked
	s.mu.Unlock()
	if blocked != nil {
		<-blocked
	}
}

// record plays the disk of the history.
func (s *schedulerTest) record(run recordedRun) error {
	s.waitForDisk()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.diskError != nil {
		return s.diskError
	}
	s.recorded = append(s.recorded, run)
	return run.note.remove()
}

// createNote plays the disk of the notes. Without a workspace for them it makes
// none, which is no error.
func (s *schedulerTest) createNote(run runningRun, warn func(err error)) (*runNote, error) {
	s.waitForDisk()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.noteError != nil || s.notesIn == "" {
		return nil, s.noteError
	}
	return createNote(s.notesIn, run, warn)
}

// setNotes changes what happens to the notes from now on.
func (s *schedulerTest) setNotes(workspaceDir string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.notesIn, s.noteError = workspaceDir, err
}

// setDisk changes how the disk of the history behaves from now on.
func (s *schedulerTest) setDisk(err error, blocked chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.diskError, s.diskBlocked = err, blocked
}

// history returns the runs in the history, each as "planned task attempt result".
func (s *schedulerTest) history() []string {
	synctest.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	var lines []string
	for _, run := range s.recorded {
		entry := run.entry
		lines = append(lines, fmt.Sprintf("%s %s %d %s", entry.Planned.Format(time.TimeOnly), entry.Task, entry.Attempt, entry.Result))
	}
	return lines
}

// begin takes the next fake run of the task and checks that it may run now.
func (s *schedulerTest) begin(task Task) fakeRun {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, other := range s.active {
		if other.Name == task.Name {
			s.t.Errorf("task %s overlaps itself", task.Name)
		}
		if task.Exclusive != "" && other.Exclusive == task.Exclusive {
			s.t.Errorf("tasks %s and %s run at the same time with exclusive %s", other.Name, task.Name, task.Exclusive)
		}
	}
	s.active = append(s.active, task)
	if len(s.runs[task.Name]) == 0 {
		return fakeRun{takes: time.Second, state: metisrun.StateOK}
	}
	run := s.runs[task.Name][0]
	s.runs[task.Name] = s.runs[task.Name][1:]
	return run
}

func (s *schedulerTest) end(task Task) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, other := range s.active {
		if other.Name == task.Name {
			s.active = append(s.active[:i], s.active[i+1:]...)
			return
		}
	}
}

// wait lets the fake time pass. The tests wait until half a second after the
// last event, because the order of two events at the same moment is not fixed.
func (s *schedulerTest) wait(duration time.Duration) {
	time.Sleep(duration)
	synctest.Wait()
}

// setClock changes the clock of the server, but not the time that passes.
func (s *schedulerTest) setClock(by time.Duration) {
	s.clockMove.Add(int64(by))
}

// checkOutput compares all lines printed since the last call with want.
func (s *schedulerTest) checkOutput(want string) {
	s.t.Helper()
	synctest.Wait()
	got := s.out.take()
	if want = strings.TrimPrefix(want, "\n"); got != want {
		s.t.Errorf("output is:\n%s\nwant:\n%s", got, want)
	}
}

func everyTask(name string, every time.Duration, exclusive string, retry *Retry) Task {
	return Task{Name: name, Every: every, Exclusive: exclusive, Retry: retry}
}

func TestSchedulerNoOverlap(t *testing.T) {
	runs := map[string][]fakeRun{"load": {
		{takes: 40 * time.Second, state: metisrun.StateOK},
		// Ends exactly at the next planned time.
		{takes: 15 * time.Second, state: metisrun.StateOK},
	}}
	tasks := []Task{everyTask("load", 15*time.Second, "", nil)}
	testScheduler(t, "2026-01-10 12:00:00", tasks, runs, func(s *schedulerTest) {
		s.wait(92500 * time.Millisecond)
		s.checkOutput(`
2026-01-10 12:00:00 load: first run at 2026-01-10 12:00:15
2026-01-10 12:00:15 load: started
2026-01-10 12:00:55 load: ok after 40s, 2 planned run(s) skipped
2026-01-10 12:01:00 load: started
2026-01-10 12:01:15 load: ok after 15s, 1 planned run(s) skipped
2026-01-10 12:01:30 load: started
2026-01-10 12:01:31 load: ok after 1s
`)
	})
}

// Tasks with one exclusive name take turns, and a waiting task starts once,
// however many planned times it waited through. Other tasks do not wait.
func TestSchedulerExclusive(t *testing.T) {
	runs := map[string][]fakeRun{"a": {{takes: 25 * time.Second, state: metisrun.StateOK}}}
	tasks := []Task{
		everyTask("a", 10*time.Second, "work.duckdb", nil),
		everyTask("b", 10*time.Second, "work.duckdb", nil),
		everyTask("c", 10*time.Second, "other.duckdb", nil),
		everyTask("d", 30*time.Second, "", nil),
	}
	testScheduler(t, "2026-01-10 12:00:00", tasks, runs, func(s *schedulerTest) {
		s.wait(500 * time.Millisecond)
		s.out.take()
		s.wait(38 * time.Second)
		lines := strings.Split(strings.TrimSpace(s.out.take()), "\n")
		byTask := map[string][]string{}
		for _, line := range lines {
			line = strings.TrimPrefix(line, "2026-01-10 12:00:")
			second, text, _ := strings.Cut(line, " ")
			name, event, _ := strings.Cut(text, ": ")
			byTask[name] = append(byTask[name], second+" "+event)
		}
		want := map[string]string{
			"a": "10 started|35 ok after 25s, 2 planned run(s) skipped",
			"b": "35 started|36 ok after 1s, 2 planned run(s) skipped",
			"c": "10 started|11 ok after 1s|20 started|21 ok after 1s|30 started|31 ok after 1s",
			"d": "30 started|31 ok after 1s",
		}
		for name, events := range want {
			if got := strings.Join(byTask[name], "|"); got != events {
				t.Errorf("task %s: %s\nwant: %s", name, got, events)
			}
		}
	})
}

func TestSchedulerRetries(t *testing.T) {
	retry := &Retry{Count: 2, Delay: 10 * time.Second, MaxDelay: 15 * time.Second}
	runs := map[string][]fakeRun{"load": {
		{takes: time.Second, state: metisrun.StateFailed},
		{takes: 4 * time.Second, state: metisrun.StateTimedOut},
		{err: errors.New("no such file\nsecond line")},
	}}
	testScheduler(t, "2026-01-10 12:00:00", []Task{everyTask("load", time.Minute, "", retry)}, runs, func(s *schedulerTest) {
		s.wait(121500 * time.Millisecond)
		s.checkOutput(`
2026-01-10 12:00:00 load: first run at 2026-01-10 12:01:00
2026-01-10 12:01:00 load: started
2026-01-10 12:01:01 load: failed after 1s (exit code 1), retry 1 of 2 in 10s, last line: report of load
2026-01-10 12:01:11 load: started, retry 1 of 2
2026-01-10 12:01:15 load: timed out after 4s, retry 2 of 2 in 15s, last line: report of load
2026-01-10 12:01:30 load: started, retry 2 of 2
2026-01-10 12:01:30 load: failed, metis run did not start, next run at 2026-01-10 12:02:00, error: no such file; second line
2026-01-10 12:02:00 load: started
2026-01-10 12:02:01 load: ok after 1s
`)
	})
}

// Another task with the same exclusive name runs while a retry waits, and the
// retry then waits for that task.
func TestSchedulerWaitingRetryDoesNotHoldExclusive(t *testing.T) {
	retry := &Retry{Count: 1, Delay: 12 * time.Second, MaxDelay: time.Minute}
	runs := map[string][]fakeRun{
		"load":  {{takes: time.Second, state: metisrun.StateFailed}},
		"other": {{takes: 10 * time.Second, state: metisrun.StateOK}},
	}
	tasks := []Task{
		everyTask("load", 50*time.Second, "work.duckdb", retry),
		everyTask("other", time.Minute, "work.duckdb", nil),
	}
	testScheduler(t, "2026-01-10 12:00:00", tasks, runs, func(s *schedulerTest) {
		s.wait(72500 * time.Millisecond)
		s.checkOutput(`
2026-01-10 12:00:00 load: first run at 2026-01-10 12:00:50
2026-01-10 12:00:00 other: first run at 2026-01-10 12:01:00
2026-01-10 12:00:50 load: started
2026-01-10 12:00:51 load: failed after 1s (exit code 1), retry 1 of 1 in 12s, last line: report of load
2026-01-10 12:01:00 other: started
2026-01-10 12:01:10 other: ok after 10s
2026-01-10 12:01:10 load: started, retry 1 of 1
2026-01-10 12:01:11 load: ok after 1s
`)
	})
}

// The planned run at 12:01:00 replaces the retry of 12:01:11, and its own
// retries are counted from 1 again.
func TestSchedulerPlannedRunReplacesWaitingRetry(t *testing.T) {
	retry := &Retry{Count: 3, Delay: 10 * time.Second, MaxDelay: 40 * time.Second}
	failed := fakeRun{takes: time.Second, state: metisrun.StateFailed}
	runs := map[string][]fakeRun{"load": {failed, failed, failed, {takes: time.Second, state: metisrun.StateOK}, failed}}
	testScheduler(t, "2026-01-10 12:00:00", []Task{everyTask("load", time.Minute, "", retry)}, runs, func(s *schedulerTest) {
		s.wait(182500 * time.Millisecond)
		s.checkOutput(`
2026-01-10 12:00:00 load: first run at 2026-01-10 12:01:00
2026-01-10 12:01:00 load: started
2026-01-10 12:01:01 load: failed after 1s (exit code 1), retry 1 of 3 in 10s, last line: report of load
2026-01-10 12:01:11 load: started, retry 1 of 3
2026-01-10 12:01:12 load: failed after 1s (exit code 1), retry 2 of 3 in 20s, last line: report of load
2026-01-10 12:01:32 load: started, retry 2 of 3
2026-01-10 12:01:33 load: failed after 1s (exit code 1), next run at 2026-01-10 12:02:00, last line: report of load
2026-01-10 12:02:00 load: started
2026-01-10 12:02:01 load: ok after 1s
2026-01-10 12:03:00 load: started
2026-01-10 12:03:01 load: failed after 1s (exit code 1), retry 1 of 3 in 10s, last line: report of load
`)
	})
}

// A retry that waits for exclusive at the next planned time becomes that
// planned run: one start, and no planned run was skipped.
func TestSchedulerPlannedRunReplacesQueuedRetry(t *testing.T) {
	retry := &Retry{Count: 1, Delay: 5 * time.Second, MaxDelay: 5 * time.Second}
	runs := map[string][]fakeRun{
		"load":  {{takes: time.Second, state: metisrun.StateFailed}},
		"other": {{takes: 30 * time.Second, state: metisrun.StateOK}},
	}
	tasks := []Task{
		everyTask("load", 20*time.Second, "work.duckdb", retry),
		everyTask("other", 22*time.Second, "work.duckdb", nil),
	}
	testScheduler(t, "2026-01-10 12:00:00", tasks, runs, func(s *schedulerTest) {
		s.wait(53500 * time.Millisecond)
		s.checkOutput(`
2026-01-10 12:00:00 load: first run at 2026-01-10 12:00:20
2026-01-10 12:00:00 other: first run at 2026-01-10 12:00:22
2026-01-10 12:00:20 load: started
2026-01-10 12:00:21 load: failed after 1s (exit code 1), retry 1 of 1 in 5s, last line: report of load
2026-01-10 12:00:22 other: started
2026-01-10 12:00:52 other: ok after 30s, 1 planned run(s) skipped
2026-01-10 12:00:52 load: started
2026-01-10 12:00:53 load: ok after 1s
`)
	})
}

// The scheduler already waits for the next run when the clock is set.
func TestSchedulerClockSetWhileWaiting(t *testing.T) {
	daily := dailyTask(4, 0)
	daily.Name = "load"
	hourly := everyTask("load", time.Hour, "", nil)
	tests := []struct {
		name string
		task Task
		move time.Duration
		wait time.Duration
		want string
	}{
		{"daily, back by ten days", daily, -240 * time.Hour, 2 * time.Hour, `
2026-01-20 03:00:00 load: first run at 2026-01-20 04:00:00
2026-01-10 03:00:01 load: planned again because the clock moved, next run at 2026-01-10 04:00:00
2026-01-10 04:00:00 load: started
2026-01-10 04:00:01 load: ok after 1s
`},
		{"daily, forward by ten days", daily, 247 * time.Hour, 19 * time.Hour, `
2026-01-20 03:00:00 load: first run at 2026-01-20 04:00:00
2026-01-30 10:00:01 load: planned again because the clock moved, next run at 2026-01-31 04:00:00
2026-01-31 04:00:00 load: started
2026-01-31 04:00:01 load: ok after 1s
`},
		{"daily, forward over the planned time", daily, 2 * time.Hour, 2 * time.Hour, `
2026-01-20 03:00:00 load: first run at 2026-01-20 04:00:00
2026-01-20 05:00:01 load: started
2026-01-20 05:00:02 load: ok after 1s
`},
		{"daily, back a little", daily, -30 * time.Minute, 2 * time.Hour, `
2026-01-20 03:00:00 load: first run at 2026-01-20 04:00:00
2026-01-20 04:00:00 load: started
2026-01-20 04:00:01 load: ok after 1s
`},
		{"every, back by ten days", hourly, -240 * time.Hour, 90 * time.Minute, `
2026-01-20 03:00:00 load: first run at 2026-01-20 04:00:00
2026-01-10 03:00:01 load: planned again because the clock moved, next run at 2026-01-10 04:00:01
2026-01-10 04:00:01 load: started
2026-01-10 04:00:02 load: ok after 1s
`},
		{"every, forward by ten days", hourly, 240 * time.Hour, 90 * time.Minute, `
2026-01-20 03:00:00 load: first run at 2026-01-20 04:00:00
2026-01-30 03:00:01 load: planned again because the clock moved, next run at 2026-01-30 04:00:01
2026-01-30 04:00:01 load: started
2026-01-30 04:00:02 load: ok after 1s
`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			testScheduler(t, "2026-01-20 03:00:00", []Task{test.task}, nil, func(s *schedulerTest) {
				s.wait(500 * time.Millisecond)
				s.setClock(test.move)
				s.wait(test.wait)
				s.checkOutput(test.want)
			})
		})
	}
}

// The wait of a retry is a duration, so the clock does not change it.
func TestSchedulerClockDoesNotMoveRetry(t *testing.T) {
	task := dailyTask(4, 0)
	task.Name, task.Retry = "load", &Retry{Count: 1, Delay: time.Minute, MaxDelay: time.Minute}
	runs := map[string][]fakeRun{"load": {{takes: time.Second, state: metisrun.StateFailed}}}
	testScheduler(t, "2026-01-20 03:59:50", []Task{task}, runs, func(s *schedulerTest) {
		s.wait(11500 * time.Millisecond)
		s.setClock(-10 * time.Minute)
		s.wait(time.Minute)
		s.checkOutput(`
2026-01-20 03:59:50 load: first run at 2026-01-20 04:00:00
2026-01-20 04:00:00 load: started
2026-01-20 04:00:01 load: failed after 1s (exit code 1), retry 1 of 1 in 1m0s, last line: report of load
2026-01-20 03:51:01 load: started, retry 1 of 1
`)
	})
}

// A stop ends the running tasks and waits for them. Neither the queued task nor
// the waiting retry starts any more, and a run that fails while the others are
// being stopped is not promised a retry.
func TestSchedulerStop(t *testing.T) {
	retry := &Retry{Count: 1, Delay: 5 * time.Second, MaxDelay: 5 * time.Second}
	runs := map[string][]fakeRun{
		"busy":     {{takes: time.Hour, state: metisrun.StateOK}},
		"retrying": {{takes: time.Second, state: metisrun.StateFailed}},
	}
	tasks := []Task{
		everyTask("busy", 20*time.Second, "work.duckdb", retry),
		everyTask("queued", 20*time.Second, "work.duckdb", nil),
		everyTask("retrying", 18*time.Second, "", retry),
	}
	testScheduler(t, "2026-01-10 12:00:00", tasks, runs, func(s *schedulerTest) {
		s.wait(500 * time.Millisecond)
		s.out.take()
		s.wait(22 * time.Second)
		stopped := time.Now()
		s.stop()
		<-s.done
		if took := time.Since(stopped); took != stopTakes {
			t.Errorf("returned %s after the stop, want %s, when the run has ended", took, stopTakes)
		}
		s.checkOutput(`
2026-01-10 12:00:18 retrying: started
2026-01-10 12:00:19 retrying: failed after 1s (exit code 1), retry 1 of 1 in 5s, last line: report of retrying
2026-01-10 12:00:20 busy: started
2026-01-10 12:00:22 stopping 1 running task(s)
2026-01-10 12:00:25 busy: stopped after 5.5s, last line: report of busy
`)
	})
}

func TestSchedulerStopPromisesNoRetry(t *testing.T) {
	var out bytes.Buffer
	lines := newLineWriter(&out, time.Now, time.UTC)
	s := &scheduler{now: time.Now, zone: time.UTC, lines: lines, notes: newNoteKeeper(nil), history: newHistoryWriter(func(recordedRun) error { return nil }), running: 1}
	task := &scheduledTask{Task: everyTask("load", time.Minute, "", &Retry{Count: 1, Delay: time.Second, MaxDelay: time.Second})}
	s.finish(endedRun{task: task, result: metisrun.Result{State: metisrun.StateFailed}}, true)
	s.history.close(lines.print)
	lines.close()
	if strings.Contains(out.String(), "retry") || task.phase != phaseIdle {
		t.Errorf("phase %d, output %q, want no retry", task.phase, out.String())
	}
}

// A blocked output holds neither the tasks nor their plan. When it flows again,
// the lines come in order, with a count in the place of the dropped ones.
func TestSchedulerBlockedOutput(t *testing.T) {
	const runs = 1000
	testScheduler(t, "2026-01-10 12:00:00", []Task{everyTask("load", 5*time.Second, "", nil)}, nil, func(s *schedulerTest) {
		s.wait(500 * time.Millisecond)
		s.out.take()
		release := s.out.block()
		s.wait(runs*5*time.Second + time.Second)
		release()
		s.wait(5 * time.Second)

		lines := strings.Split(strings.TrimSpace(s.out.take()), "\n")
		dropped, event := 0, 0
		for _, line := range lines {
			text := line[len(timeLayout)+1:]
			if strings.HasSuffix(text, "line(s) dropped because the output was blocked") {
				if _, err := fmt.Sscanf(text, "%d", &dropped); err != nil {
					t.Fatal(err)
				}
				event += dropped
				continue
			}
			run := event/2 + 1
			at, want := 5*run, "load: started"
			if event%2 == 1 {
				at, want = 5*run+1, "load: ok after 1s"
			}
			clock := time.Date(2026, 1, 10, 12, 0, at, 0, time.UTC).Format(timeLayout)
			if want = clock + " " + want; line != want {
				t.Fatalf("line of event %d is %q, want %q", event, line, want)
			}
			event++
		}
		if dropped == 0 || event != 2*(runs+1) {
			t.Errorf("%d events, %d of them dropped, want %d events and some dropped", event, dropped, 2*(runs+1))
		}
	})
}

// A stop ends the program although nobody reads the output, with and without
// room for more lines.
func TestSchedulerStopWithBlockedOutput(t *testing.T) {
	for name, blockedFor := range map[string]time.Duration{"short": 7 * time.Second, "backlog full": 2*time.Hour + 2*time.Second} {
		t.Run(name, func(t *testing.T) {
			testScheduler(t, "2026-01-10 12:00:00", []Task{everyTask("load", 5*time.Second, "", nil)}, nil, func(s *schedulerTest) {
				s.wait(500 * time.Millisecond)
				release := s.out.block()
				defer release()
				s.wait(blockedFor)
				stopped := time.Now()
				s.stop()
				select {
				case <-s.done:
				case <-time.After(time.Minute):
					t.Fatal("did not end within a minute")
				}
				if took := time.Since(stopped); took != flushLimit {
					t.Errorf("ended %s after the stop, want %s", took, flushLimit)
				}
			})
		})
	}
}

// A retry keeps the planned time of the run that failed, also when it starts
// late. A planned time that comes while the task runs changes nothing, and one
// that replaces a retry starts a new count.
func TestSchedulerHistory(t *testing.T) {
	retry := &Retry{Count: 2, Delay: 5 * time.Second, MaxDelay: 5 * time.Second}
	runs := map[string][]fakeRun{
		"load": {
			{takes: 25 * time.Second, state: metisrun.StateFailed}, // 20 to 45, over the planned time 40
			{err: errors.New("no such file")},                      // 50
			{takes: time.Second, state: metisrun.StateTimedOut},    // 55 to 56
			{takes: 17 * time.Second, state: metisrun.StateFailed}, // 60 to 77, its retry would come after 80
			{takes: time.Hour, state: metisrun.StateOK},            // 80
		},
		"other": {{takes: time.Second, state: metisrun.StateOK}}, // planned at 30, waits until 45
	}
	tasks := []Task{
		everyTask("load", 20*time.Second, "work.duckdb", retry),
		everyTask("other", 30*time.Second, "work.duckdb", nil),
	}
	testScheduler(t, "2026-01-10 12:00:00", tasks, runs, func(s *schedulerTest) {
		s.wait(82500 * time.Millisecond)
		s.stop()
		<-s.done
		want := []string{
			"12:00:20 load 1 failed",
			"12:00:30 other 1 ok",
			"12:00:20 load 2 failed",
			"12:00:20 load 3 timed out",
			"12:01:00 load 1 failed",
			"12:01:00 other 1 ok",
			"12:01:20 load 1 stopped",
		}
		if got := s.history(); !slices.Equal(got, want) {
			t.Errorf("history:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		for _, run := range s.recorded {
			if run.entry.Start.IsZero() || run.entry.End.Before(run.entry.Start) {
				t.Errorf("start and end do not fit: %+v", run.entry)
			}
		}
	})
}

// A run that waited for exclusive has the first planned time it waited from.
func TestSchedulerHistoryQueuedRun(t *testing.T) {
	runs := map[string][]fakeRun{"a": {{takes: 25 * time.Second, state: metisrun.StateOK}}}
	tasks := []Task{everyTask("a", 10*time.Second, "work.duckdb", nil), everyTask("b", 11*time.Second, "work.duckdb", nil)}
	testScheduler(t, "2026-01-10 12:00:00", tasks, runs, func(s *schedulerTest) {
		s.wait(36500 * time.Millisecond)
		if got, want := s.history(), []string{"12:00:10 a 1 ok", "12:00:11 b 1 ok"}; !slices.Equal(got, want) {
			t.Errorf("history %q, want %q", got, want)
		}
	})
}

// A full disk costs one warning per run and nothing else.
func TestSchedulerHistoryNotWritten(t *testing.T) {
	testScheduler(t, "2026-01-10 12:00:00", []Task{everyTask("load", 10*time.Second, "", nil)}, nil, func(s *schedulerTest) {
		s.setDisk(errors.New("disk full"), nil)
		s.wait(11500 * time.Millisecond)
		s.setDisk(nil, nil)
		s.wait(10 * time.Second)
		s.checkOutput(`
2026-01-10 12:00:00 load: first run at 2026-01-10 12:00:10
2026-01-10 12:00:10 load: started
2026-01-10 12:00:11 load: ok after 1s
2026-01-10 12:00:11 load: warning: run is missing in the history: disk full
2026-01-10 12:00:20 load: started
2026-01-10 12:00:21 load: ok after 1s
`)
		if got, want := s.history(), []string{"12:00:20 load 1 ok"}; !slices.Equal(got, want) {
			t.Errorf("history %q, want %q", got, want)
		}
	})
}

// A disk that hangs holds neither the tasks nor, for long, a stop. When it
// answers again, the runs that waited are written.
func TestSchedulerHistoryDiskHangs(t *testing.T) {
	const every, more = 5 * time.Second, 3
	testScheduler(t, "2026-01-10 12:00:00", []Task{everyTask("load", every, "", nil)}, nil, func(s *schedulerTest) {
		blocked := make(chan struct{})
		s.setDisk(nil, blocked)
		// One run is with the disk, the others wait.
		s.wait((historyBacklog+1+more)*every + 1500*time.Millisecond)
		output := s.out.take()
		if got := strings.Count(output, "load: ok after 1s"); got != historyBacklog+1+more {
			t.Errorf("%d runs ended, want %d", got, historyBacklog+1+more)
		}
		if got := strings.Count(output, "load: warning: run is missing in the history: 1000 runs wait for the disk"); got != more {
			t.Errorf("%d warnings, want %d", got, more)
		}
		stopped := time.Now()
		s.stop()
		<-s.done
		if took := time.Since(stopped); took != historyLimit {
			t.Errorf("ended %s after the stop, want %s", took, historyLimit)
		}
		if output := s.out.take(); !strings.Contains(output, "warning: the last runs may be missing in the history") {
			t.Errorf("no warning at the stop:\n%s", output)
		}
		close(blocked)
		if got := len(s.history()); got != historyBacklog+1 {
			t.Errorf("%d runs in the history, want %d", got, historyBacklog+1)
		}
	})
}

// A disk that hangs delays one run by noteLimit and the next ones not at all. The
// note that comes too late is removed, and later runs are noted again.
func TestSchedulerNoteDiskHangs(t *testing.T) {
	dir := t.TempDir()
	testScheduler(t, "2026-01-10 12:00:00", []Task{everyTask("load", 10*time.Second, "", nil)}, nil, func(s *schedulerTest) {
		blocked := make(chan struct{})
		s.setNotes(dir, nil)
		s.setDisk(nil, blocked)
		s.wait(25500 * time.Millisecond)
		s.checkOutput(`
2026-01-10 12:00:00 load: first run at 2026-01-10 12:00:10
2026-01-10 12:00:10 load: started
2026-01-10 12:00:11 load: warning: note of the running run: not written, the disk did not answer within 1s
2026-01-10 12:00:12 load: ok after 1s
2026-01-10 12:00:20 load: started
2026-01-10 12:00:20 load: warning: note of the running run: not written, the disk still does not answer
2026-01-10 12:00:21 load: ok after 1s
`)
		close(blocked)
		s.setDisk(nil, nil)
		s.wait(time.Second)
		checkNotes(t, dir, 0)
		s.wait(4 * time.Second) // 12:00:30.5
		checkNotes(t, dir, 1)
		s.wait(time.Second)
		checkNotes(t, dir, 0)
		s.checkOutput(`
2026-01-10 12:00:30 load: started
2026-01-10 12:00:31 load: ok after 1s
`)
	})
}

// A note that cannot be made costs one warning. Each attempt has a note of its
// own, with the planned time and the attempt that its history entry gets.
func TestSchedulerNotes(t *testing.T) {
	retry := &Retry{Count: 1, Delay: 5 * time.Second, MaxDelay: 5 * time.Second}
	runs := map[string][]fakeRun{"load": {{takes: time.Second, state: metisrun.StateFailed}}}
	dir := t.TempDir()
	testScheduler(t, "2026-01-10 12:00:00", []Task{everyTask("load", 20*time.Second, "", retry)}, runs, func(s *schedulerTest) {
		s.setNotes("", errors.New("disk full"))
		s.wait(21500 * time.Millisecond)
		s.checkOutput(`
2026-01-10 12:00:00 load: first run at 2026-01-10 12:00:20
2026-01-10 12:00:20 load: started
2026-01-10 12:00:20 load: warning: note of the running run: disk full
2026-01-10 12:00:21 load: failed after 1s (exit code 1), retry 1 of 1 in 5s, last line: report of load
`)
		s.setNotes(dir, nil)
		s.wait(5 * time.Second)
		note := readNote(t, checkNotes(t, dir, 1)[0])
		planned, start := note.Planned.Format(time.TimeOnly), note.Start.Format(time.TimeOnly)
		if note.Task != "load" || planned != "12:00:20" || start != "12:00:26" || note.Attempt != 2 {
			t.Errorf("note %+v, want attempt 2 of load, planned 12:00:20, started 12:00:26", note)
		}
	})
	checkNotes(t, dir, 0)
}

func TestRunOutputRunID(t *testing.T) {
	const first = "20:34:05 metis: run run-20261224-203405-2 in /srv/etl/shop, sources none, 1 stage(s), parallel 4\n"
	tests := map[string]struct {
		writes []string
		want   string
	}{
		"nothing":             {nil, ""},
		"bad arguments":       {[]string{"metis: sources.prod.sql does not exist\n"}, ""},
		"first line":          {[]string{first, "20:34:05 metis: stage 10: 1 script(s)\n"}, "run-20261224-203405-2"},
		"in pieces":           {[]string{first[:30], first[30:]}, "run-20261224-203405-2"},
		"cut in the id":       {[]string{first[:35]}, ""},
		"after a warning":     {[]string{"metis: warning: duckdb may keep running\n", first}, "run-20261224-203405-2"},
		"long output after":   {[]string{first, strings.Repeat("x", 3*outputHeadSize)}, "run-20261224-203405-2"},
		"printed by a script": {[]string{"[10_load] " + first}, ""},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			var named []string
			output := &runOutput{named: func(runID string) { named = append(named, runID) }}
			for _, text := range test.writes {
				if n, err := output.Write([]byte(text)); n != len(text) || err != nil {
					t.Fatalf("Write = %d, %v", n, err)
				}
			}
			if got := output.runID(); got != test.want {
				t.Errorf("run id %q, want %q", got, test.want)
			}
			if got := strings.Join(named, " "); got != test.want {
				t.Errorf("announced %q, want %q once", got, test.want)
			}
		})
	}
}

func TestRunOutputLastLine(t *testing.T) {
	long := strings.Repeat("x", 3*outputTailSize)
	tests := map[string]struct {
		writes []string
		want   string
	}{
		"nothing":              {nil, ""},
		"line end":             {[]string{"one\ntwo\n"}, "two"},
		"Windows line ends":    {[]string{"one\r\ntwo\r\n"}, "two"},
		"in pieces":            {[]string{"one\nt", "wo", "\n\n"}, "two"},
		"after a long line":    {[]string{long, "\ntwo\n"}, "two"},
		"longer than the tail": {[]string{"one\n", long}, long[:outputTailSize]},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			output := &runOutput{}
			for _, text := range test.writes {
				if n, err := output.Write([]byte(text)); n != len(text) || err != nil {
					t.Fatalf("Write = %d, %v", n, err)
				}
			}
			if got := output.lastLine(); got != test.want {
				t.Errorf("last line %.40q (%d bytes), want %.40q", got, len(got), test.want)
			}
		})
	}
}
