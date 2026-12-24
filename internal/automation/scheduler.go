package automation

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/monyskow/metis/internal/metisrun"
)

const (
	// clockCheck is the longest sleep of the scheduler. A timer does not
	// notice that the clock of the server was set, so the scheduler wakes up
	// and compares the planned times with the clock itself.
	clockCheck = time.Second

	// outputTailSize is enough for the last line of metis run and bounds the
	// memory when a script prints a very long line.
	outputTailSize = 4096

	timeLayout = "2006-01-02 15:04:05"
)

// RunWorkspace runs the tasks of a workspace at their planned times with the
// given metis program until ctx is cancelled. It then stops the running tasks
// and returns after they have ended. Every start and every result is one line
// on out.
func RunWorkspace(ctx context.Context, metis string, ws Workspace, tasks []Task, out io.Writer) {
	s := &scheduler{
		run: func(ctx context.Context, task Task, output io.Writer) (metisrun.Result, error) {
			return metisrun.Run(ctx, metisrun.Options{
				Metis: metis, Workspace: ws.Path, Scripts: task.Scripts, Env: ws.Env,
				Timeout: task.Timeout, Output: output,
			})
		},
		now:   time.Now,
		zone:  time.Local,
		out:   out,
		ended: make(chan endedRun),
	}
	s.runTasks(ctx, tasks)
}

// scheduler decides when the tasks of one workspace start. All its state
// belongs to the goroutine of runTasks; the runs only send to ended.
type scheduler struct {
	run func(ctx context.Context, task Task, output io.Writer) (metisrun.Result, error)
	// now is the clock of the server, which can be set at any moment. Waits
	// that do not depend on it use time.Now, which also has a monotonic clock.
	now  func() time.Time
	zone *time.Location
	out  io.Writer

	tasks   []*scheduledTask
	queue   []*scheduledTask // first in, first out
	running int
	ended   chan endedRun
}

// phase is what a task is doing between two planned times.
type phase int

const (
	phaseIdle phase = iota
	phaseWaitingForRetry
	phaseQueued
	phaseRunning
)

// scheduledTask is a task with its place in the plan.
type scheduledTask struct {
	Task
	phase phase
	// plannedFrom is the time next was counted from: the last planned time, or
	// the time at which the task was planned from scratch.
	plannedFrom time.Time
	next        time.Time
	// retry is the number of the current or waiting retry, 0 for a planned run.
	retry   int
	retryAt time.Time
	// skipped counts the planned times without a run since the last result.
	skipped int
}

// endedRun is what a run reports when it has ended.
type endedRun struct {
	task     *scheduledTask
	result   metisrun.Result
	err      error
	lastLine string
}

func (s *scheduler) runTasks(ctx context.Context, tasks []Task) {
	start := s.now().Round(0)
	for _, task := range tasks {
		planned := &scheduledTask{Task: task}
		planned.planFrom(start, s.zone)
		s.tasks = append(s.tasks, planned)
		s.print(planned, "first run at "+planned.next.Format(timeLayout))
	}

	for ctx.Err() == nil {
		s.queueDue()
		s.startQueued(ctx)
		timer := time.NewTimer(s.untilNextCheck())
		select {
		case <-ctx.Done():
		case <-timer.C:
		case run := <-s.ended:
			// A planned time that comes at the same moment is skipped, because
			// the task was still running at it.
			s.queueDue()
			s.finish(run, ctx.Err() != nil)
		}
		timer.Stop()
	}
	if s.running > 0 {
		fmt.Fprintf(s.out, "%s stopping %d running task(s)\n", s.now().In(s.zone).Format(timeLayout), s.running)
	}
	for s.running > 0 {
		s.finish(<-s.ended, true)
	}
}

// queueDue puts every task whose planned time or retry has come into the queue.
func (s *scheduler) queueDue() {
	// Without the monotonic reading, times are compared by the clock alone.
	now := s.now().Round(0)
	for _, task := range s.tasks {
		if task.clockMoved(now) {
			task.planFrom(now, s.zone)
			s.print(task, "planned again because the clock moved, next run at "+task.next.Format(timeLayout))
		}
		if !now.Before(task.next) {
			s.queuePlanned(task, now)
		}
		if task.phase == phaseWaitingForRetry && !time.Now().Before(task.retryAt) {
			s.enqueue(task)
		}
	}
}

// queuePlanned handles a planned time that has come. The planned run replaces a
// retry that has not started yet, also one in the queue.
func (s *scheduler) queuePlanned(task *scheduledTask, now time.Time) {
	var passed int
	task.plannedFrom = task.next
	task.next, passed = task.NextRun(task.plannedFrom, now, s.zone)
	task.skipped += passed

	switch task.phase {
	case phaseRunning:
		task.skipped++
	case phaseQueued:
		if task.retry == 0 {
			task.skipped++
		}
		task.retry = 0
	default:
		task.retry = 0
		s.enqueue(task)
	}
}

func (s *scheduler) enqueue(task *scheduledTask) {
	task.phase = phaseQueued
	s.queue = append(s.queue, task)
}

// startQueued starts every queued task whose exclusive name is free.
func (s *scheduler) startQueued(ctx context.Context) {
	var waiting []*scheduledTask
	for _, task := range s.queue {
		if s.exclusiveInUse(task.Exclusive) {
			waiting = append(waiting, task)
			continue
		}
		s.start(ctx, task)
	}
	s.queue = waiting
}

func (s *scheduler) exclusiveInUse(name string) bool {
	if name == "" {
		return false
	}
	for _, task := range s.tasks {
		if task.phase == phaseRunning && task.Exclusive == name {
			return true
		}
	}
	return false
}

func (s *scheduler) start(ctx context.Context, task *scheduledTask) {
	text := "started"
	if task.retry > 0 {
		text += fmt.Sprintf(", retry %d of %d", task.retry, task.Retry.Count)
	}
	s.print(task, text)
	task.phase = phaseRunning
	s.running++
	go func() {
		output := &outputTail{}
		result, err := s.run(ctx, task.Task, output)
		s.ended <- endedRun{task: task, result: result, err: err, lastLine: output.lastLine()}
	}()
}

// finish prints the result of a run and plans its retry. When stopping is
// true, nothing starts any more, so there is no retry.
func (s *scheduler) finish(run endedRun, stopping bool) {
	task := run.task
	task.phase = phaseIdle
	s.running--

	text := run.describe()
	if task.skipped > 0 {
		text += fmt.Sprintf(", %d planned run(s) skipped", task.skipped)
		task.skipped = 0
	}
	if run.failed() && !stopping {
		text += ", " + s.planRetry(task)
	}
	if run.err != nil {
		text += ", error: " + run.err.Error()
	}
	if run.result.State != metisrun.StateOK && run.lastLine != "" {
		text += ", last line: " + run.lastLine
	}
	s.print(task, text)
}

// planRetry starts the wait for the next retry of a failed task, if there is
// one, and says what comes next.
func (s *scheduler) planRetry(task *scheduledTask) string {
	nextRun := "next run at " + task.next.Format(timeLayout)
	wait, ok := task.RetryWait(task.retry + 1)
	if !ok {
		return nextRun
	}
	task.retry++
	task.retryAt = time.Now().Add(wait)
	task.phase = phaseWaitingForRetry
	if !s.now().Add(wait).Before(task.next) {
		// The planned run will come first and replace the retry.
		return nextRun
	}
	return fmt.Sprintf("retry %d of %d in %s", task.retry, task.Retry.Count, wait)
}

// untilNextCheck returns how long there is nothing to do, unless a run ends.
func (s *scheduler) untilNextCheck() time.Duration {
	now := s.now().Round(0)
	wait := clockCheck
	for _, task := range s.tasks {
		wait = min(wait, task.next.Sub(now))
		if task.phase == phaseWaitingForRetry {
			wait = min(wait, time.Until(task.retryAt))
		}
	}
	return wait
}

// print writes one line about a task. An error can have several lines.
func (s *scheduler) print(task *scheduledTask, text string) {
	text = strings.ReplaceAll(text, "\n", "; ")
	fmt.Fprintf(s.out, "%s %s: %s\n", s.now().In(s.zone).Format(timeLayout), task.Name, text)
}

// planFrom plans the task as after a start of the program at the time now.
func (t *scheduledTask) planFrom(now time.Time, zone *time.Location) {
	t.plannedFrom = now
	t.next = t.FirstRun(now, zone)
}

// clockMoved reports whether the clock was set so far, back or forward, that
// the plan no longer fits it. Forward is also what a computer sees that was
// asleep. A run missed that way is not caught up.
func (t *scheduledTask) clockMoved(now time.Time) bool {
	limit := t.clockCorrection()
	return t.plannedFrom.Sub(now) > limit || now.Sub(t.next) > limit
}

// failed reports whether the run is to be tried again. One that could not be
// started has no state.
func (r endedRun) failed() bool {
	return r.result.State != metisrun.StateOK && r.result.State != metisrun.StateStopped
}

func (r endedRun) describe() string {
	took := r.result.End.Sub(r.result.Start).Round(time.Millisecond)
	switch r.result.State {
	case "":
		return "failed, metis run did not start"
	case metisrun.StateFailed:
		return fmt.Sprintf("failed after %s (exit code %d)", took, r.result.ExitCode)
	default:
		return fmt.Sprintf("%s after %s", r.result.State, took)
	}
}

// outputTail keeps the end of the output of a run. The last line of metis run
// names its report, or the reason why it did not start any script.
type outputTail struct {
	tail []byte
}

func (o *outputTail) Write(p []byte) (int, error) {
	o.tail = append(o.tail, p...)
	if extra := len(o.tail) - outputTailSize; extra > 0 {
		o.tail = append([]byte(nil), o.tail[extra:]...)
	}
	return len(p), nil
}

func (o *outputTail) lastLine() string {
	text := strings.TrimSpace(strings.ToValidUTF8(string(o.tail), ""))
	return strings.TrimSpace(text[strings.LastIndexByte(text, '\n')+1:])
}
