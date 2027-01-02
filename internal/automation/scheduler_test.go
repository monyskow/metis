package automation

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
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
	// stateAtStop is the result when the run is asked to end, StateStopped when empty.
	stateAtStop metisrun.State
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

// schedulerTest is one scheduler per workspace, which run in the fake time of
// testing/synctest, with fake runs instead of metis run.
type schedulerTest struct {
	t         *testing.T
	out       safeBuffer
	stop      context.CancelFunc
	done      chan struct{} // closed when all schedulers have returned
	clockMove atomic.Int64  // how far the clock of the server was set, in nanoseconds
	status    *Status
	earlier   chan earlierRuns // gives the schedulers the history from before the start

	mu          sync.Mutex
	recorded    []recordedRun
	diskError   error         // when set, no run gets into the history
	diskBlocked chan struct{} // when set, the disk hangs until it is closed
	notesIn     string        // when set, the notes are real ones in this workspace
	noteError   error         // when set, no run gets a note

	runs       map[string][]fakeRun // the next runs of each task; when used up, a run is ok after 1 second
	active     []activeRun
	maxRunning int
}

type activeRun struct {
	workspace string
	task      Task
}

// testWorkspace is a workspace of schedulerTest. The names of the tasks must
// differ also between workspaces.
type testWorkspace struct {
	name  string // begins its lines, unless it is empty
	tasks []Task
	// onFailure plays the failure command, or is nil when there is none.
	onFailure func(ctx context.Context, failed recordedRun) error
	// disabled are the tasks that are disabled at the start.
	disabled []string
	// storeDisabled plays the disk for the disabled tasks. When nil, it is always ok.
	storeDisabled func(names []string) error
}

// testScheduler is testWorkspaces with one workspace and a place for every task.
func testScheduler(t *testing.T, clock string, tasks []Task, runs map[string][]fakeRun, test func(s *schedulerTest)) {
	t.Helper()
	testWorkspaces(t, clock, len(tasks), []testWorkspace{{tasks: tasks}}, runs, test)
}

// testWorkspaces runs test next to the schedulers of the workspaces, which share
// a limit of maxRunning. The clock of the server shows the time clock at the
// start, in Europe/Warsaw. At the end every place must be free again.
func testWorkspaces(t *testing.T, clock string, maxRunning int, workspaces []testWorkspace, runs map[string][]fakeRun, test func(s *schedulerTest)) {
	t.Helper()
	zone := loadZone(t, "Europe/Warsaw")
	clockStart, err := time.ParseInLocation(timeLayout, clock, zone)
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		begin := time.Now()
		ctx, stop := context.WithCancel(t.Context())
		s := &schedulerTest{t: t, stop: stop, done: make(chan struct{}), runs: runs, maxRunning: maxRunning, status: &Status{}, earlier: make(chan earlierRuns)}
		now := func() time.Time {
			return clockStart.Add(time.Since(begin) + time.Duration(s.clockMove.Load()))
		}
		limit := NewRunLimit(maxRunning)
		var running sync.WaitGroup
		for _, ws := range workspaces {
			published := newPublishedState(ws.name)
			s.status.workspaces = append(s.status.workspaces, published)
			run := func(ctx context.Context, task Task, _ *runNote, output io.Writer) (metisrun.Result, error) {
				return s.run(ctx, activeRun{ws.name, task}, output)
			}
			running.Go(func() {
				lines := newLineWriter(&s.out, now, zone)
				if ws.name != "" {
					lines.prefix = ws.name + ": "
				}
				defer lines.close()
				var failures *failureReporter
				if ws.onFailure != nil {
					failures = newFailureReporter(func(failed recordedRun) error { return ws.onFailure(ctx, failed) })
				}
				storeDisabled := ws.storeDisabled
				if storeDisabled == nil {
					storeDisabled = func([]string) error { return nil }
				}
				scheduler := &scheduler{disabled: ws.disabled, storeDisabled: storeDisabled, failures: failures, run: run, now: now, zone: zone, lines: lines, notes: newNoteKeeper(s.createNote), history: newHistoryWriter(s.record), queue: limit.join(), ended: make(chan endedRun), published: published, earlier: s.earlier}
				scheduler.runTasks(ctx, ws.tasks)
			})
		}
		go func() {
			running.Wait()
			close(s.done)
		}()
		test(s)
		stop()
		<-s.done
		if limit.free != maxRunning || len(limit.waiting) > 0 || len(limit.exclusive) > 0 {
			t.Errorf("after the stop %d of %d places are free, waiting %v, exclusive names in use %v", limit.free, maxRunning, limit.waiting, limit.exclusive)
		}
	})
}

func (s *schedulerTest) run(ctx context.Context, active activeRun, output io.Writer) (metisrun.Result, error) {
	run := s.begin(active)
	defer s.end(active.task)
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
		result.State = cmp.Or(run.stateAtStop, metisrun.StateStopped)
	}
	result.End = time.Now()
	fmt.Fprintf(output, "some output\nreport of %s\n", active.task.Name)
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
func (s *schedulerTest) begin(run activeRun) fakeRun {
	s.mu.Lock()
	defer s.mu.Unlock()
	task := run.task
	for _, other := range s.active {
		if other.task.Name == task.Name {
			s.t.Errorf("task %s overlaps itself", task.Name)
		}
		if task.Exclusive != "" && other.task.Exclusive == task.Exclusive && other.workspace == run.workspace {
			s.t.Errorf("tasks %s and %s run at the same time with exclusive %s", other.task.Name, task.Name, task.Exclusive)
		}
	}
	s.active = append(s.active, run)
	if len(s.active) > s.maxRunning {
		s.t.Errorf("%d tasks run at the same time, want at most %d", len(s.active), s.maxRunning)
	}
	if len(s.runs[task.Name]) == 0 {
		return fakeRun{takes: time.Second, state: metisrun.StateOK}
	}
	next := s.runs[task.Name][0]
	s.runs[task.Name] = s.runs[task.Name][1:]
	return next
}

func (s *schedulerTest) end(task Task) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, other := range s.active {
		if other.task.Name == task.Name {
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

// checkSortedOutput is checkOutput for several workspaces: the order of their
// lines at the same moment is not fixed, so all lines are sorted.
func (s *schedulerTest) checkSortedOutput(want string) {
	s.t.Helper()
	synctest.Wait()
	sorted := func(text string) string {
		lines := strings.Split(strings.TrimSpace(text), "\n")
		slices.Sort(lines)
		return strings.Join(lines, "\n")
	}
	if got, want := sorted(s.out.take()), sorted(want); got != want {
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

// The places are shared by all workspaces and go to the tasks in the order in
// which they began to wait, not first to the workspace that frees one. A task
// that waits is queued once, and its other planned times are counted.
func TestLimitAcrossWorkspaces(t *testing.T) {
	runs := map[string][]fakeRun{
		"a": {{takes: 30 * time.Second, state: metisrun.StateOK}},
		"b": {{takes: 30 * time.Second, state: metisrun.StateOK}},
		"c": {{takes: 5 * time.Second, state: metisrun.StateOK}},
	}
	workspaces := []testWorkspace{
		{name: "shop", tasks: []Task{everyTask("a", 10*time.Second, "", nil), everyTask("d", 13*time.Second, "", nil)}},
		{name: "erp", tasks: []Task{everyTask("b", 11*time.Second, "", nil)}},
		{name: "crm", tasks: []Task{everyTask("c", 12*time.Second, "", nil)}},
	}
	testWorkspaces(t, "2026-01-10 12:00:00", 2, workspaces, runs, func(s *schedulerTest) {
		s.wait(500 * time.Millisecond)
		s.out.take()
		s.wait(46 * time.Second)
		s.checkSortedOutput(`
2026-01-10 12:00:10 shop: a: started
2026-01-10 12:00:11 erp: b: started
2026-01-10 12:00:40 shop: a: ok after 30s, 3 planned run(s) skipped
2026-01-10 12:00:40 crm: c: started
2026-01-10 12:00:41 erp: b: ok after 30s, 2 planned run(s) skipped
2026-01-10 12:00:41 shop: d: started
2026-01-10 12:00:42 shop: d: ok after 1s, 2 planned run(s) skipped
2026-01-10 12:00:44 erp: b: started
2026-01-10 12:00:45 crm: c: ok after 5s, 2 planned run(s) skipped
2026-01-10 12:00:45 erp: b: ok after 1s
`)
	})
}

// Task b waits for exclusive. It holds no place, so the tasks behind it start,
// also one with the same exclusive name in another workspace. It keeps its turn:
// it starts before e, which began to wait later, when both can start.
func TestLimitPassesOverExclusive(t *testing.T) {
	runs := map[string][]fakeRun{
		"a": {{takes: 21 * time.Second, state: metisrun.StateOK}},
		"d": {{takes: 20 * time.Second, state: metisrun.StateOK}},
	}
	workspaces := []testWorkspace{
		{name: "shop", tasks: []Task{everyTask("a", 10*time.Second, "work.duckdb", nil), everyTask("b", 11*time.Second, "work.duckdb", nil)}},
		{name: "erp", tasks: []Task{everyTask("c", 12*time.Second, "work.duckdb", nil), everyTask("d", 14*time.Second, "", nil), everyTask("e", 16*time.Second, "", nil)}},
	}
	testWorkspaces(t, "2026-01-10 12:00:00", 2, workspaces, runs, func(s *schedulerTest) {
		s.wait(500 * time.Millisecond)
		s.out.take()
		s.wait(32 * time.Second)
		s.checkSortedOutput(`
2026-01-10 12:00:10 shop: a: started
2026-01-10 12:00:12 erp: c: started
2026-01-10 12:00:13 erp: c: ok after 1s
2026-01-10 12:00:14 erp: d: started
2026-01-10 12:00:31 shop: a: ok after 21s, 2 planned run(s) skipped
2026-01-10 12:00:31 shop: b: started
2026-01-10 12:00:32 shop: b: ok after 1s, 1 planned run(s) skipped
2026-01-10 12:00:32 erp: e: started
`)
	})
}

// Another task gets the only place while a retry waits. The retry then waits for
// a place in the queue, before a task that began to wait after it.
func TestLimitWaitingRetryHoldsNoPlace(t *testing.T) {
	retry := &Retry{Count: 1, Delay: 12 * time.Second, MaxDelay: time.Minute}
	runs := map[string][]fakeRun{
		"load":  {{takes: time.Second, state: metisrun.StateFailed}},
		"other": {{takes: 10 * time.Second, state: metisrun.StateOK}},
	}
	workspaces := []testWorkspace{
		{name: "shop", tasks: []Task{everyTask("load", 50*time.Second, "", retry)}},
		{name: "erp", tasks: []Task{everyTask("other", time.Minute, "", nil), everyTask("later", 65*time.Second, "", nil)}},
	}
	testWorkspaces(t, "2026-01-10 12:00:00", 1, workspaces, runs, func(s *schedulerTest) {
		s.wait(500 * time.Millisecond)
		s.out.take()
		s.wait(72 * time.Second)
		s.checkSortedOutput(`
2026-01-10 12:00:50 shop: load: started
2026-01-10 12:00:51 shop: load: failed after 1s (exit code 1), retry 1 of 1 in 12s, last line: report of load
2026-01-10 12:01:00 erp: other: started
2026-01-10 12:01:10 erp: other: ok after 10s
2026-01-10 12:01:10 shop: load: started, retry 1 of 1
2026-01-10 12:01:11 shop: load: ok after 1s
2026-01-10 12:01:11 erp: later: started
2026-01-10 12:01:12 erp: later: ok after 1s
`)
	})
}

// A task that waits for a place does not start when the stop frees one.
func TestLimitStopWhileQueued(t *testing.T) {
	runs := map[string][]fakeRun{"busy": {{takes: time.Hour, state: metisrun.StateOK}}}
	workspaces := []testWorkspace{
		{name: "shop", tasks: []Task{everyTask("busy", 10*time.Second, "", nil), everyTask("queued", 11*time.Second, "", nil)}},
		{name: "erp", tasks: []Task{everyTask("waiting", 12*time.Second, "", nil)}},
	}
	testWorkspaces(t, "2026-01-10 12:00:00", 1, workspaces, runs, func(s *schedulerTest) {
		s.wait(500 * time.Millisecond)
		s.out.take()
		s.wait(15 * time.Second)
		stopped := time.Now()
		s.stop()
		<-s.done
		if took := time.Since(stopped); took != stopTakes {
			t.Errorf("returned %s after the stop, want %s, when the run has ended", took, stopTakes)
		}
		s.checkSortedOutput(`
2026-01-10 12:00:10 shop: busy: started
2026-01-10 12:00:15 shop: stopping 1 running task(s)
2026-01-10 12:00:18 shop: busy: stopped after 8.5s, last line: report of busy
`)
	})
}

// A workspace that leaves passes on the place it got but did not use, and still
// gives back the place of its running task.
func TestLimitLeave(t *testing.T) {
	limit := NewRunLimit(2)
	leaving, staying := limit.join(), limit.join()
	newTask := func(name string) *scheduledTask {
		return &scheduledTask{Task: everyTask(name, time.Minute, "", nil)}
	}
	checkReady := func(when string, want ...string) {
		t.Helper()
		var got []string
		for _, task := range staying.takeReady() {
			got = append(got, task.Name)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s the other workspace may start %q, want %q", when, got, want)
		}
	}

	running := newTask("running")
	leaving.enqueue(running)
	leaving.takeReady()
	leaving.enqueue(newTask("not started"))
	leaving.enqueue(newTask("waiting"))
	for _, name := range []string{"first", "second", "third"} {
		staying.enqueue(newTask(name))
	}
	checkReady("before")
	leaving.leave()
	checkReady("after leave", "first")
	leaving.release(running)
	checkReady("after release", "second")
}

// RunWorkspaces applies max_running of automation.toml to the processes of all
// workspaces together.
func TestRunWorkspacesLimit(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const tasks = "version = 1\n[tasks.load]\nscripts = [\"scripts/10_load.sql\"]\nevery = \"5s\"\ntimeout = \"1s\"\n"
	config := "version = 1\nmax_running = 1\n"
	names := []string{"shop", "erp", "crm"}
	files := map[string]string{}
	for _, name := range names {
		config += fmt.Sprintf("[[workspace]]\nname = %q\npath = %q\n", name, name)
		files[name+"/tasks.toml"] = tasks
		files[name+"/scripts/10_load.sql"] = "SELECT 1;\n"
	}
	files[ConfigFile] = config
	for name, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	read, err := ReadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}

	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	var out safeBuffer
	ended := make(chan []StartFailure, 1)
	go func() { ended <- RunWorkspaces(ctx, os.Args[0], read, NewStatus(read), &out) }()
	var entries []HistoryEntry
	waitUntil(t, "run of every workspace in the history", func() bool {
		entries = nil
		for _, name := range names {
			history, err := ReadHistory(filepath.Join(dir, name))
			if err != nil || len(history) == 0 {
				return false
			}
			entries = append(entries, history...)
		}
		return true
	})
	stop()
	if failures := <-ended; len(failures) > 0 {
		t.Errorf("failures %v, want none", failures)
	}

	slices.SortFunc(entries, func(a, b HistoryEntry) int { return a.Start.Compare(b.Start) })
	for i, entry := range entries[1:] {
		if previous := entries[i]; entry.Start.Before(previous.End) {
			t.Errorf("a run started at %s, before the end of the last one at %s\noutput:\n%s", entry.Start, previous.End, out.take())
		}
	}
}

// runNow asks for a run of the task in the first workspace, as the screen does, and
// checks the error, where nil means that the task is started or queued.
func (s *schedulerTest) runNow(task string, want error) {
	s.t.Helper()
	synctest.Wait()
	if err := s.status.Workspaces()[0].RunNow(task); !errors.Is(err, want) {
		s.t.Errorf("run now of %s: %v, want %v", task, err, want)
	}
}

// A run by hand starts at once and gets the retries of the task. It moves no planned
// time: one that comes during the run is skipped, and the next one is kept.
func TestRunNow(t *testing.T) {
	retry := &Retry{Count: 1, Delay: 3 * time.Second, MaxDelay: 3 * time.Second}
	runs := map[string][]fakeRun{"load": {
		{takes: time.Second, state: metisrun.StateFailed},
		{takes: 6 * time.Second, state: metisrun.StateOK}, // 12:00:08 to 12:00:14
	}}
	daily := dailyTask(4, 0)
	daily.Name = "report"
	tasks := []Task{everyTask("load", 10*time.Second, "", retry), daily}
	testScheduler(t, "2026-01-10 12:00:00", tasks, runs, func(s *schedulerTest) {
		s.wait(4 * time.Second)
		s.runNow("load", nil)
		s.runNow("load", errBusy)
		s.runNow("report", nil)
		if err := s.status.Workspaces()[0].RunNow("gone"); err == nil {
			t.Error("no error for a task that does not exist")
		}
		s.checkTasks("load: running since 12:00:04, next 12:00:10", "report: running since 12:00:04, next 04:00:00")
		s.wait(17500 * time.Millisecond)
		s.checkSortedOutput(`
2026-01-10 12:00:00 load: first run at 2026-01-10 12:00:10
2026-01-10 12:00:00 report: first run at 2026-01-11 04:00:00
2026-01-10 12:00:04 load: run now was requested
2026-01-10 12:00:04 load: started
2026-01-10 12:00:04 report: run now was requested
2026-01-10 12:00:04 report: started
2026-01-10 12:00:05 load: failed after 1s (exit code 1), retry 1 of 1 in 3s, last line: report of load
2026-01-10 12:00:05 report: ok after 1s
2026-01-10 12:00:08 load: started, retry 1 of 1
2026-01-10 12:00:14 load: ok after 6s, 1 planned run(s) skipped
2026-01-10 12:00:20 load: started
2026-01-10 12:00:21 load: ok after 1s
`)
		want := []string{"12:00:04 load 1 failed", "12:00:04 report 1 ok", "12:00:04 load 2 ok", "12:00:20 load 1 ok"}
		got := s.history()
		slices.Sort(got[:2]) // they ended at the same moment
		if !slices.Equal(got, want) {
			t.Errorf("history %q, want %q", got, want)
		}
	})
}

// Without a free place, or with its exclusive name in use, a run by hand waits for
// its turn. It is in the queue once, whatever comes meanwhile.
func TestRunNowQueued(t *testing.T) {
	for name, test := range map[string]struct {
		places    int
		exclusive string
	}{"max_running": {1, ""}, "exclusive": {3, "work.duckdb"}} {
		t.Run(name, func(t *testing.T) {
			runs := map[string][]fakeRun{"busy": {{takes: 30 * time.Second, state: metisrun.StateOK}}}
			tasks := []Task{
				everyTask("busy", time.Hour, test.exclusive, nil),
				everyTask("later", 15*time.Second, test.exclusive, nil),
				everyTask("load", 20*time.Second, test.exclusive, nil),
			}
			testWorkspaces(t, "2026-01-10 12:00:00", test.places, []testWorkspace{{tasks: tasks}}, runs, func(s *schedulerTest) {
				s.wait(5500 * time.Millisecond)
				s.out.take()
				s.runNow("busy", nil)
				s.wait(time.Second)
				s.runNow("load", nil)
				s.runNow("load", errBusy)
				s.checkTasks("busy: running since 12:00:05, next 13:00:00", "later: waiting, next 12:00:15", "load: queued, next 12:00:20")
				s.wait(31 * time.Second) // 12:00:37.5
				s.checkOutput(`
2026-01-10 12:00:05 busy: run now was requested
2026-01-10 12:00:05 busy: started
2026-01-10 12:00:06 load: run now was requested
2026-01-10 12:00:35 busy: ok after 30s
2026-01-10 12:00:35 load: started
2026-01-10 12:00:36 load: ok after 1s, 1 planned run(s) skipped
2026-01-10 12:00:36 later: started
2026-01-10 12:00:37 later: ok after 1s, 1 planned run(s) skipped
`)
			})
		})
	}
}

// A run by hand takes the place of a waiting retry: it has all retries again, and
// nothing starts when the old wait would have ended. The replaced run is not
// reported as a failure, but the run by hand is when its last retry has failed.
func TestRunNowReplacesWaitingRetry(t *testing.T) {
	retry := &Retry{Count: 2, Delay: 20 * time.Second, MaxDelay: 20 * time.Second}
	failed := fakeRun{takes: time.Second, state: metisrun.StateFailed}
	runs := map[string][]fakeRun{"load": {failed, failed, failed, failed, failed}}
	command := &fakeCommand{}
	workspaces := []testWorkspace{{tasks: []Task{everyTask("load", 10*time.Minute, "", retry)}, onFailure: command.run}}
	testWorkspaces(t, "2026-01-10 12:00:00", 1, workspaces, runs, func(s *schedulerTest) {
		s.wait(631500 * time.Millisecond) // the second retry would start at 12:10:42
		s.out.take()
		s.runNow("load", nil)
		s.wait(35 * time.Second) // 12:11:06.5
		s.checkOutput(`
2026-01-10 12:10:31 load: run now was requested
2026-01-10 12:10:31 load: started
2026-01-10 12:10:32 load: failed after 1s (exit code 1), retry 1 of 2 in 20s, last line: report of load
2026-01-10 12:10:52 load: started, retry 1 of 2
2026-01-10 12:10:53 load: failed after 1s (exit code 1), retry 2 of 2 in 20s, last line: report of load
`)
		command.check(t)
		s.wait(10 * time.Second)
		s.checkOutput(`
2026-01-10 12:11:13 load: started, retry 2 of 2
2026-01-10 12:11:14 load: failed after 1s (exit code 1), next run at 2026-01-10 12:20:00, last line: report of load
`)
		command.check(t, "12:10:31 load 3 failed")
	})
}

// A retry whose wait has just ended can already be in the queue. It becomes the run
// by hand and is not a second one beside it.
func TestRunNowReplacesQueuedRetry(t *testing.T) {
	retry := &Retry{Count: 1, Delay: 5 * time.Second, MaxDelay: 5 * time.Second}
	runs := map[string][]fakeRun{
		"load":  {{takes: time.Second, state: metisrun.StateFailed}},
		"other": {{takes: 30 * time.Second, state: metisrun.StateOK}},
	}
	tasks := []Task{everyTask("load", time.Minute, "work.duckdb", retry), everyTask("other", 62*time.Second, "work.duckdb", nil)}
	testScheduler(t, "2026-01-10 12:00:00", tasks, runs, func(s *schedulerTest) {
		s.wait(70500 * time.Millisecond)
		s.out.take()
		s.runNow("load", nil)
		s.runNow("load", errBusy)
		s.wait(25 * time.Second)
		s.checkOutput(`
2026-01-10 12:01:10 load: run now was requested
2026-01-10 12:01:32 other: ok after 30s
2026-01-10 12:01:32 load: started
2026-01-10 12:01:33 load: ok after 1s
`)
	})
}

// At the very moment of a planned time the planned run starts, and only that one.
func TestRunNowAtPlannedTime(t *testing.T) {
	const times = 50
	testScheduler(t, "2026-01-10 12:00:00", []Task{everyTask("load", 10*time.Second, "", nil)}, nil, func(s *schedulerTest) {
		for range times {
			time.Sleep(10 * time.Second)
			// Without synctest.Wait, so that the scheduler may not have seen the time yet.
			if err := s.status.Workspaces()[0].RunNow("load"); !errors.Is(err, errBusy) {
				t.Errorf("run now: %v, want %v", err, errBusy)
			}
		}
		s.wait(1500 * time.Millisecond)
		output := s.out.take()
		if started := strings.Count(output, "load: started"); started != times || strings.Contains(output, "skipped") {
			t.Errorf("%d starts, want %d and nothing skipped:\n%s", started, times, output)
		}
	})
}

// The clock of the server can reach a planned time before the scheduler looks at it.
// That planned run is not skipped in favor of the one by hand.
func TestRunNowPlannedTimeNotSeenYet(t *testing.T) {
	testScheduler(t, "2026-01-10 12:00:00", []Task{everyTask("load", 10*time.Second, "", nil)}, nil, func(s *schedulerTest) {
		s.wait(9300 * time.Millisecond)
		s.setClock(time.Second)
		s.runNow("load", errBusy)
		s.wait(1500 * time.Millisecond)
		s.checkOutput(`
2026-01-10 12:00:00 load: first run at 2026-01-10 12:00:10
2026-01-10 12:00:10 load: started
2026-01-10 12:00:11 load: ok after 1s
`)
	})
}

// Whoever asked sees the effect in the status as soon as the answer is there.
func TestRunNowPublishedBeforeAnswer(t *testing.T) {
	var tasks []Task
	for i := range 200 {
		tasks = append(tasks, everyTask(fmt.Sprintf("load%d", i), time.Hour, "", nil))
	}
	testScheduler(t, "2026-01-10 12:00:00", tasks, nil, func(s *schedulerTest) {
		synctest.Wait()
		for i, task := range tasks {
			if err := s.status.Workspaces()[0].RunNow(task.Name); err != nil {
				t.Fatal(err)
			}
			if phase := s.status.Workspaces()[0].Tasks[i].Phase; phase != PhaseRunning {
				t.Fatalf("%s: phase %q after the answer, want %q", task.Name, phase, PhaseRunning)
			}
		}
	})
}

// At the very moment at which a wait ends, either the retry or the run by hand
// starts, and the other one does not follow.
func TestRunNowAtEndOfRetryWait(t *testing.T) {
	retry := &Retry{Count: 1, Delay: 9 * time.Second, MaxDelay: 9 * time.Second}
	for range 50 {
		runs := map[string][]fakeRun{"load": {{takes: time.Second, state: metisrun.StateFailed}}}
		testScheduler(t, "2026-01-10 12:00:00", []Task{everyTask("load", time.Minute, "", retry)}, runs, func(s *schedulerTest) {
			time.Sleep(70 * time.Second)
			err := s.status.Workspaces()[0].RunNow("load")
			s.wait(20 * time.Second)
			want := []string{"12:01:00 load 1 failed", "12:01:10 load 1 ok"}
			if errors.Is(err, errBusy) {
				want[1] = "12:01:00 load 2 ok"
			}
			if got := s.history(); !slices.Equal(got, want) {
				t.Errorf("run now: %v, history %q, want %q", err, got, want)
			}
		})
	}
}

// However many people press the button at once, the task starts once.
func TestRunNowParallel(t *testing.T) {
	testScheduler(t, "2026-01-10 12:00:00", []Task{everyTask("load", time.Hour, "", nil)}, nil, func(s *schedulerTest) {
		synctest.Wait()
		var accepted atomic.Int32
		var requests sync.WaitGroup
		for range 100 {
			requests.Go(func() {
				if err := s.status.Workspaces()[0].RunNow("load"); err == nil {
					accepted.Add(1)
				}
			})
		}
		requests.Wait()
		s.wait(1500 * time.Millisecond)
		if got := s.history(); accepted.Load() != 1 || len(got) != 1 {
			t.Errorf("%d requests accepted, history %q, want one each", accepted.Load(), got)
		}
	})
}

// From the stop on nothing starts, and every request gets an answer, also when it
// comes together with the stop or after the end.
func TestRunNowAtStop(t *testing.T) {
	runs := map[string][]fakeRun{"busy": {{takes: time.Hour, state: metisrun.StateOK}}}
	tasks := []Task{everyTask("busy", time.Hour, "", nil), everyTask("load", time.Hour, "", nil)}
	testScheduler(t, "2026-01-10 12:00:00", tasks, runs, func(s *schedulerTest) {
		s.runNow("busy", nil)
		var requests sync.WaitGroup
		for range 20 {
			requests.Go(func() { _ = s.status.Workspaces()[0].RunNow("load") })
		}
		s.stop()
		requests.Wait()
		synctest.Wait()
		s.out.take()
		s.runNow("load", errStopping) // busy is still ending
		<-s.done
		s.runNow("load", errStopping)
		if output := s.out.take(); strings.Contains(output, "load: started") || strings.Contains(output, "requested") {
			t.Errorf("something started after the stop:\n%s", output)
		}
	})
}

// The scheduler can take a request at the moment of the stop, before it sees the stop.
func TestRequestTakenAtStop(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	stop()
	for _, action := range []requestAction{actionRunNow, actionStop, actionDisable, actionEnable} {
		task := &scheduledTask{Task: everyTask("load", time.Hour, "", nil), phase: PhaseWaitingForRetry}
		s := &scheduler{tasks: []*scheduledTask{task}}
		request := taskRequest{task: "load", action: action, answer: make(chan error, 1)}
		s.handleRequest(ctx, request)
		if err := <-request.answer; !errors.Is(err, errStopping) || task.phase != PhaseWaitingForRetry {
			t.Errorf("action %d: %v, phase %q, want %v and an unchanged task", action, err, task.phase, errStopping)
		}
	}
}

// stopTask asks for the stop of the task in the first workspace, as the screen does,
// and checks the error, where nil means that there was something to stop.
func (s *schedulerTest) stopTask(task string, want error) {
	s.t.Helper()
	synctest.Wait()
	if err := s.status.Workspaces()[0].Stop(task); !errors.Is(err, want) {
		s.t.Errorf("stop of %s: %v, want %v", task, err, want)
	}
}

// Only the run of this task ends, without a retry or a message. It holds its place
// until it has ended, and the next planned run comes as if nothing had happened.
func TestStopRunning(t *testing.T) {
	retry := &Retry{Count: 2, Delay: time.Second, MaxDelay: time.Second}
	runs := map[string][]fakeRun{
		"load":  {{takes: time.Hour, state: metisrun.StateOK}},
		"other": {{takes: 15 * time.Second, state: metisrun.StateOK}},
	}
	command := &fakeCommand{}
	tasks := []Task{everyTask("load", 10*time.Second, "", retry), everyTask("other", 11*time.Second, "", nil)}
	testWorkspaces(t, "2026-01-10 12:00:00", 2, []testWorkspace{{tasks: tasks, onFailure: command.run}}, runs, func(s *schedulerTest) {
		takeAfterStart(s)
		s.wait(18 * time.Second) // 12:00:18.5
		s.stopTask("load", nil)
		if load := s.status.Workspaces()[0].Tasks[0]; load.Phase != PhaseRunning || !load.Stopping {
			t.Errorf("after the answer the state is %+v, want running and stopping", load)
		}
		s.stopTask("load", nil) // a second press
		s.runNow("load", errBusy)
		s.wait(4 * time.Second) // 12:00:22.5, the planned time 12:00:20 came while it was ending
		if load := s.status.Workspaces()[0].Tasks[0]; load.Phase != PhaseWaiting || load.Stopping {
			t.Errorf("after the end the state is %+v, want waiting", load)
		}
		s.stopTask("load", errIdle)
		s.wait(9 * time.Second) // 12:00:31.5
		s.checkOutput(`
2026-01-10 12:00:10 load: started
2026-01-10 12:00:11 other: started
2026-01-10 12:00:18 load: stop was requested
2026-01-10 12:00:21 load: stopped after 11.5s, 1 planned run(s) skipped, last line: report of load
2026-01-10 12:00:26 other: ok after 15s, 1 planned run(s) skipped
2026-01-10 12:00:30 load: started
2026-01-10 12:00:31 load: ok after 1s
`)
		command.check(t)
	})
}

// A run can end by itself although it was asked to end. The history has its real
// result, but there is still neither a retry nor a message. The next run has its
// retries and its message again.
func TestStopRunEndsByItself(t *testing.T) {
	retry := &Retry{Count: 1, Delay: 2 * time.Second, MaxDelay: 2 * time.Second}
	failed := fakeRun{takes: time.Second, state: metisrun.StateFailed}
	for _, state := range []metisrun.State{metisrun.StateOK, metisrun.StateFailed, metisrun.StateTimedOut} {
		t.Run(string(state), func(t *testing.T) {
			runs := map[string][]fakeRun{"load": {{takes: time.Hour, state: metisrun.StateOK, stateAtStop: state}, failed, failed}}
			command := &fakeCommand{}
			workspaces := []testWorkspace{{tasks: []Task{everyTask("load", 20*time.Second, "", retry)}, onFailure: command.run}}
			testWorkspaces(t, "2026-01-10 12:00:00", 1, workspaces, runs, func(s *schedulerTest) {
				s.wait(20500 * time.Millisecond)
				s.stopTask("load", nil)
				s.wait(15 * time.Second)
				want := []string{"12:00:20 load 1 " + string(state)}
				if got := s.history(); !slices.Equal(got, want) {
					t.Errorf("history %q, want %q", got, want)
				}
				command.check(t)
				s.wait(10 * time.Second)
				command.check(t, "12:00:40 load 2 failed")
			})
		})
	}
}

// A stopped retry does not start when its wait would have ended, and the failed run
// before it is not reported, also not when the next planned run comes.
func TestStopWaitingRetry(t *testing.T) {
	retry := &Retry{Count: 2, Delay: 5 * time.Second, MaxDelay: 5 * time.Second}
	runs := map[string][]fakeRun{"load": {{takes: time.Second, state: metisrun.StateFailed}}}
	command := &fakeCommand{}
	workspaces := []testWorkspace{{tasks: []Task{everyTask("load", 20*time.Second, "", retry)}, onFailure: command.run}}
	testWorkspaces(t, "2026-01-10 12:00:00", 1, workspaces, runs, func(s *schedulerTest) {
		s.stopTask("load", errIdle)
		if err := s.status.Workspaces()[0].Stop("gone"); err == nil {
			t.Error("no error for a task that does not exist")
		}
		s.wait(22500 * time.Millisecond)
		s.stopTask("load", nil)
		s.stopTask("load", errIdle)
		s.wait(19 * time.Second)
		s.checkOutput(`
2026-01-10 12:00:00 load: first run at 2026-01-10 12:00:20
2026-01-10 12:00:20 load: started
2026-01-10 12:00:21 load: failed after 1s (exit code 1), retry 1 of 2 in 5s, last line: report of load
2026-01-10 12:00:22 load: stop was requested, no more retries, next run at 2026-01-10 12:00:40
2026-01-10 12:00:40 load: started
2026-01-10 12:00:41 load: ok after 1s
`)
		command.check(t)
	})
}

// The clock can reach a planned time before the scheduler looks at it. The planned
// run then starts, but the retry that was stopped first is not reported as replaced.
func TestStopRetryPlannedTimeNotSeenYet(t *testing.T) {
	retry := &Retry{Count: 1, Delay: 8700 * time.Millisecond, MaxDelay: 8700 * time.Millisecond}
	runs := map[string][]fakeRun{"load": {{takes: time.Second, state: metisrun.StateFailed}}}
	command := &fakeCommand{}
	workspaces := []testWorkspace{{tasks: []Task{everyTask("load", 10*time.Second, "", retry)}, onFailure: command.run}}
	testWorkspaces(t, "2026-01-10 12:00:00", 1, workspaces, runs, func(s *schedulerTest) {
		s.wait(19300 * time.Millisecond)
		s.setClock(time.Second)
		s.stopTask("load", nil)
		s.wait(1500 * time.Millisecond)
		command.check(t)
		if got, want := s.history(), []string{"12:00:10 load 1 failed", "12:00:20 load 1 ok"}; !slices.Equal(got, want) {
			t.Errorf("history %q, want %q", got, want)
		}
	})
}

// A stopped task loses its turn, whatever it waits for, and the one behind it gets
// the place. Its next planned time puts it into the queue again.
func TestStopQueued(t *testing.T) {
	for name, test := range map[string]struct {
		places    int
		exclusive string
	}{"max_running": {1, ""}, "exclusive": {3, "work.duckdb"}} {
		t.Run(name, func(t *testing.T) {
			runs := map[string][]fakeRun{"busy": {{takes: 15 * time.Second, state: metisrun.StateOK}}}
			tasks := []Task{
				everyTask("behind", 22*time.Second, test.exclusive, nil),
				everyTask("busy", 20*time.Second, test.exclusive, nil),
				everyTask("load", 21*time.Second, test.exclusive, nil),
			}
			testWorkspaces(t, "2026-01-10 12:00:00", test.places, []testWorkspace{{tasks: tasks}}, runs, func(s *schedulerTest) {
				takeAfterStart(s)
				s.wait(23 * time.Second)
				s.stopTask("load", nil)
				s.stopTask("load", errIdle)
				s.checkTasks("behind: queued, next 12:00:44", "busy: running since 12:00:20, next 12:00:40", "load: waiting, next 12:00:42")
				s.wait(20 * time.Second) // 12:00:43.5
				s.checkOutput(`
2026-01-10 12:00:20 busy: started
2026-01-10 12:00:23 load: stop was requested, taken out of the queue, next run at 2026-01-10 12:00:42
2026-01-10 12:00:35 busy: ok after 15s
2026-01-10 12:00:35 behind: started
2026-01-10 12:00:36 behind: ok after 1s
2026-01-10 12:00:40 busy: started
2026-01-10 12:00:41 busy: ok after 1s
2026-01-10 12:00:42 load: started
2026-01-10 12:00:43 load: ok after 1s
`)
			})
		})
	}
}

// A retry in the queue is stopped like one that still waits: no message follows.
func TestStopQueuedRetry(t *testing.T) {
	retry := &Retry{Count: 1, Delay: 5 * time.Second, MaxDelay: 5 * time.Second}
	runs := map[string][]fakeRun{
		"load":  {{takes: time.Second, state: metisrun.StateFailed}},
		"other": {{takes: 20 * time.Second, state: metisrun.StateOK}},
	}
	command := &fakeCommand{}
	tasks := []Task{everyTask("load", 20*time.Second, "work.duckdb", retry), everyTask("other", 22*time.Second, "work.duckdb", nil)}
	testWorkspaces(t, "2026-01-10 12:00:00", 2, []testWorkspace{{tasks: tasks, onFailure: command.run}}, runs, func(s *schedulerTest) {
		s.wait(30500 * time.Millisecond)
		s.stopTask("load", nil)
		s.wait(13 * time.Second) // 12:00:43.5
		want := []string{"12:00:20 load 1 failed", "12:00:22 other 1 ok", "12:00:40 load 1 ok"}
		if got := s.history(); !slices.Equal(got, want) {
			t.Errorf("history %q, want %q", got, want)
		}
		command.check(t)
	})
}

// A task that has got a place, but was not started yet, passes the place on with its
// exclusive name.
func TestLimitRemove(t *testing.T) {
	limit := NewRunLimit(1)
	first, second := limit.join(), limit.join()
	stopped := &scheduledTask{Task: everyTask("stopped", time.Minute, "work.duckdb", nil)}
	next := &scheduledTask{Task: everyTask("next", time.Minute, "", nil)}
	first.enqueue(stopped)
	second.enqueue(next)
	first.remove(stopped)
	if ready := first.takeReady(); len(ready) > 0 {
		t.Errorf("%d removed task(s) may start", len(ready))
	}
	if ready := second.takeReady(); !slices.Equal(ready, []*scheduledTask{next}) {
		t.Errorf("%d task(s) of the other workspace may start, want the next one", len(ready))
	}
	second.release(next)
	if limit.free != 1 || len(limit.waiting) > 0 || len(limit.exclusive) > 0 {
		t.Errorf("%d places are free, waiting %v, exclusive names in use %v", limit.free, limit.waiting, limit.exclusive)
	}
}

// At the very moment at which a run fails, the stop ends the run or the wait for its
// retry. Without a retry it can also come too late, and says so.
func TestStopAtEndOfRun(t *testing.T) {
	for name, retry := range map[string]*Retry{"retry": {Count: 1, Delay: 5 * time.Second, MaxDelay: 5 * time.Second}, "no retry": nil} {
		t.Run(name, func(t *testing.T) {
			for range 50 {
				runs := map[string][]fakeRun{"load": {{takes: time.Second, state: metisrun.StateFailed}}}
				command := &fakeCommand{}
				workspaces := []testWorkspace{{tasks: []Task{everyTask("load", time.Minute, "", retry)}, onFailure: command.run}}
				testWorkspaces(t, "2026-01-10 12:00:00", 1, workspaces, runs, func(s *schedulerTest) {
					time.Sleep(61 * time.Second)
					err := s.status.Workspaces()[0].Stop("load")
					s.wait(20 * time.Second)
					if got := s.history(); len(got) != 1 {
						t.Errorf("stop: %v, history %q, want one run", err, got)
					}
					if retry == nil && errors.Is(err, errIdle) {
						command.check(t, "12:01:00 load 1 failed")
						return
					}
					if err != nil {
						t.Errorf("stop: %v", err)
					}
					command.check(t)
				})
			}
		})
	}
}

// At the very moment at which the wait for a retry ends, the retry does not start or
// is stopped at once.
func TestStopAtEndOfRetryWait(t *testing.T) {
	retry := &Retry{Count: 2, Delay: 9 * time.Second, MaxDelay: 9 * time.Second}
	for range 50 {
		runs := map[string][]fakeRun{"load": {{takes: time.Second, state: metisrun.StateFailed}, {takes: time.Hour, state: metisrun.StateOK}}}
		command := &fakeCommand{}
		workspaces := []testWorkspace{{tasks: []Task{everyTask("load", time.Minute, "", retry)}, onFailure: command.run}}
		testWorkspaces(t, "2026-01-10 12:00:00", 1, workspaces, runs, func(s *schedulerTest) {
			time.Sleep(70 * time.Second)
			if err := s.status.Workspaces()[0].Stop("load"); err != nil {
				t.Errorf("stop: %v", err)
			}
			s.wait(30 * time.Second)
			got := s.history()
			if !slices.Equal(got, []string{"12:01:00 load 1 failed"}) && !slices.Equal(got, []string{"12:01:00 load 1 failed", "12:01:00 load 2 stopped"}) {
				t.Errorf("history %q, want no retry or a stopped one", got)
			}
			command.check(t)
		})
	}
}

// At the very moment at which a queued task gets the place of another workspace, it
// does not start or is stopped at once. The place is never lost.
func TestStopAsPlaceBecomesFree(t *testing.T) {
	for range 50 {
		runs := map[string][]fakeRun{
			"busy": {{takes: 10 * time.Second, state: metisrun.StateOK}},
			"load": {{takes: time.Hour, state: metisrun.StateOK}},
		}
		workspaces := []testWorkspace{
			{name: "shop", tasks: []Task{everyTask("load", 61*time.Second, "", nil)}},
			{name: "erp", tasks: []Task{everyTask("busy", time.Minute, "", nil), everyTask("waiting", 62*time.Second, "", nil)}},
		}
		testWorkspaces(t, "2026-01-10 12:00:00", 1, workspaces, runs, func(s *schedulerTest) {
			time.Sleep(70 * time.Second)
			if err := s.status.Workspaces()[0].Stop("load"); err != nil {
				t.Errorf("stop: %v", err)
			}
			s.wait(10 * time.Second)
			got := slices.DeleteFunc(s.history(), func(run string) bool { return run == "12:01:01 load 1 stopped" })
			if want := []string{"12:01:00 busy 1 ok", "12:01:02 waiting 1 ok"}; !slices.Equal(got, want) {
				t.Errorf("history %q, want %q and at most a stopped load", got, want)
			}
		})
	}
}

// Every request gets an answer, also when it comes together with the stop of
// metis-automation or after its end.
func TestStopTaskAtStop(t *testing.T) {
	runs := map[string][]fakeRun{"load": {{takes: time.Hour, state: metisrun.StateOK}}}
	testScheduler(t, "2026-01-10 12:00:00", []Task{everyTask("load", time.Hour, "", nil)}, runs, func(s *schedulerTest) {
		s.runNow("load", nil)
		var requests sync.WaitGroup
		for range 20 {
			requests.Go(func() { _ = s.status.Workspaces()[0].Stop("load") })
		}
		s.stop()
		requests.Wait()
		s.stopTask("load", errStopping) // load is still ending
		<-s.done
		s.stopTask("load", errStopping)
		if got, want := s.history(), []string{"12:00:00 load 1 stopped"}; !slices.Equal(got, want) {
			t.Errorf("history %q, want %q", got, want)
		}
	})
}

// A stop ends the real process, and the tasks go on.
func TestStopProcess(t *testing.T) {
	t.Parallel()
	s := startStatusTest(t, t.TempDir(), `every = "5s"`)
	s.waitForTask("log of the running task", func(task TaskState) bool { return task.RunningLog != "" })
	if err := s.status.Workspaces()[0].Stop("load"); err != nil {
		t.Fatal(err)
	}
	s.waitForTask("stopped task", func(task TaskState) bool { return task.LastResult == metisrun.StateStopped && !task.Stopping })
	s.waitForTask("next planned run", func(task TaskState) bool { return task.Phase == PhaseRunning })
}

func TestSchedulerStopPromisesNoRetry(t *testing.T) {
	var out bytes.Buffer
	lines := newLineWriter(&out, time.Now, time.UTC)
	s := &scheduler{now: time.Now, zone: time.UTC, lines: lines, notes: newNoteKeeper(nil), history: newHistoryWriter(func(recordedRun) error { return nil }), queue: NewRunLimit(1).join(), running: 1}
	task := &scheduledTask{Task: everyTask("load", time.Minute, "", &Retry{Count: 1, Delay: time.Second, MaxDelay: time.Second})}
	s.finish(endedRun{task: task, result: metisrun.Result{State: metisrun.StateFailed}}, true)
	s.history.close(lines.print)
	lines.close()
	if strings.Contains(out.String(), "retry") || task.phase != PhaseWaiting {
		t.Errorf("phase %q, output %q, want no retry", task.phase, out.String())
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
