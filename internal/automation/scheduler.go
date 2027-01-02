package automation

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/monyskow/metis/internal/metisrun"
	"github.com/monyskow/metis/internal/workspace"
)

const (
	// clockCheck is the longest sleep of the scheduler. A timer does not
	// notice that the clock of the server was set, so the scheduler wakes up
	// and compares the planned times with the clock itself.
	clockCheck = time.Second

	// outputTailSize is enough for the last line of metis run and bounds the
	// memory when a script prints a very long line.
	outputTailSize = 4096

	// outputHeadSize is enough for the first line of metis run up to the id of
	// the run, and for warnings before it.
	outputHeadSize = 4096

	// outputBacklog is how many lines wait for an output that is blocked. More
	// are dropped and counted.
	outputBacklog = 1000

	// flushLimit bounds the wait for a blocked output at a stop.
	flushLimit = 2 * time.Second

	timeLayout = "2006-01-02 15:04:05"
)

// runLine is the first line of a run that has a log, see "Stable interface" in
// docs/architecture.md. Lines of a script start with its name instead.
var runLine = regexp.MustCompile(`(?m)^\d\d:\d\d:\d\d metis: run (run-\d{8}-\d{6}(?:-\d+)?) in `)

var (
	errBusy     = errors.New("the task is already running or queued")
	errIdle     = errors.New("the task is not running, queued or waiting for a retry")
	errStopping = errors.New("metis-automation is stopping and starts nothing any more")
)

// RunWorkspace runs the tasks of a workspace at their planned times with the
// given metis program until ctx is cancelled. It then stops the running tasks
// and returns after they have ended. Every start and every result is one line
// on out, and every ended run is an entry in the history of the workspace. Each
// line begins with the time and the name of the workspace and is a single write.
// The tasks do not wait for out: when it is blocked for long, lines are dropped
// and a later line says how many. They do not wait for the history either: when
// it cannot be written, a line warns. While a run goes on, a note in the
// workspace says so, also after a kill of this process. A run waits for its note,
// but only for noteLimit, and then starts without one and with a warning. Old
// runs are deleted in the background, as the keep times of the workspace say.
//
// A task starts only with a place in limit, which other workspaces can share.
//
// When a task has failed and no retry is left, the failure command of the
// workspace runs in the background, and then not again for that task until a run
// of it was ok. A stop ends the command like a task, but does not wait longer than
// failureStopLimit for it. What goes wrong with it is a warning.
//
// The caller holds the WorkspaceLock. Before the first task starts, the runs that
// an earlier metis-automation left are ended and recorded in the history. One that
// cannot be ended is a warning, and the tasks start all the same, as they do when
// the disk does not answer within cleanupLimit.
//
// No task is disabled: only RunWorkspaces reads which ones are.
func RunWorkspace(ctx context.Context, metis string, ws Workspace, tasks []Task, limit *RunLimit, out io.Writer) {
	runWorkspace(ctx, metis, openedWorkspace{ws: ws, tasks: tasks}, limit, newPublishedState(ws.Name), out)
}

// runWorkspace is RunWorkspace with the disabled tasks and with a place where it
// publishes the state of the tasks.
func runWorkspace(ctx context.Context, metis string, open openedWorkspace, limit *RunLimit, published *publishedState, out io.Writer) {
	ws, tasks := open.ws, open.tasks
	lines := newLineWriter(out, time.Now, time.Local)
	lines.prefix = ws.Name + ": "
	defer lines.close()
	lines.print(fmt.Sprintf("%d task(s), run with %s", len(tasks), metis))
	notes := newNoteKeeper(func(run runningRun, warn func(err error)) (*runNote, error) {
		return createNote(ws.Path, run, warn)
	})
	deletion := newLogDeletion(ws, time.Now)
	record := func(run recordedRun) error {
		deletion.historyLock.Lock()
		defer deletion.historyLock.Unlock()
		return notes.recordRun(ws.Path, run)
	}
	cleanUpLeftovers(ctx, ws.Path, record, cleanupLimit, lines.print)
	earlier := make(chan earlierRuns, 1)
	start := time.Now()
	go func() {
		earlier <- readEarlierRuns(ws.Path, start)
		// Not before: it can delete the entry of the last run of a task.
		deletion.start(ctx)
	}()
	defer deletion.wait()
	var failures *failureReporter
	if len(ws.OnFailure) > 0 {
		failures = newFailureReporter(func(failed recordedRun) error {
			return runFailureCommand(ctx, ws, failureCommandLimit, failed)
		})
	}
	s := &scheduler{
		run: func(ctx context.Context, task Task, note *runNote, output io.Writer) (metisrun.Result, error) {
			return metisrun.Run(ctx, metisrun.Options{
				Metis: metis, Workspace: ws.Path, Scripts: task.Scripts, Env: ws.Env,
				Timeout: task.Timeout, Output: output,
				Inherit: note.inherited(), Started: note.started,
			})
		},
		now:              time.Now,
		zone:             time.Local,
		lines:            lines,
		notes:            notes,
		history:          newHistoryWriter(record),
		deletionWarnings: deletion.warnings,
		failures:         failures,
		disabled:         open.disabled,
		storeDisabled:    func(names []string) error { return writeDisabled(ws.Path, names) },
		queue:            limit.join(),
		ended:            make(chan endedRun),
		published:        published,
		earlier:          earlier,
	}
	s.runTasks(ctx, tasks)
}

// scheduler decides when the tasks of one workspace are due, and starts them when
// its queue gives them a place. All its state belongs to the goroutine of
// runTasks; the runs only send to named and ended, and others read what is in
// published and send requests to it.
type scheduler struct {
	run func(ctx context.Context, task Task, note *runNote, output io.Writer) (metisrun.Result, error)
	// now is the clock of the server, which can be set at any moment. Waits
	// that do not depend on it use time.Now, which also has a monotonic clock.
	now     func() time.Time
	zone    *time.Location
	lines   *lineWriter
	notes   *noteKeeper
	history *historyWriter
	// deletionWarnings is nil when no old runs are deleted.
	deletionWarnings <-chan string
	// failures is nil without a failure command.
	failures *failureReporter

	tasks   []*scheduledTask
	queue   *workspaceQueue
	running int
	named   chan namedRun
	ended   chan endedRun

	// disabled are the names of the disabled tasks as they are stored, also of
	// tasks that are not in tasks.toml any more.
	disabled []string
	// storeDisabled replaces the stored names. It can take as long as the disk does.
	storeDisabled func(names []string) error
	// changes are the requests to disable or enable a task that are not answered
	// yet. The first one is being stored.
	changes []disabledChange
	stored  chan storedDisabled // with room for one, so that a late write never waits

	published *publishedState
	// earlier gets one value when the history has been read.
	earlier    <-chan earlierRuns
	historyErr error // from earlier
	startedAt  time.Time
}

// Phase is what a task is doing at the moment.
type Phase string

const (
	// PhaseWaiting is the time until the next planned run.
	PhaseWaiting Phase = "waiting"
	// PhaseWaitingForRetry is the time between a failed run and its retry.
	PhaseWaitingForRetry Phase = "waiting for a retry"
	// PhaseQueued is the time without a place in the RunLimit.
	PhaseQueued Phase = "queued"
	// PhaseRunning is the time from the start of a run to its end.
	PhaseRunning Phase = "running"
)

// scheduledTask is a task with its place in the plan.
type scheduledTask struct {
	Task
	phase Phase
	// plannedFrom is the time next was counted from: the last planned time, or
	// the time at which the task was planned from scratch.
	plannedFrom time.Time
	next        time.Time
	// planned is the planned time of the current or last run and its retries, or
	// the time at which a person asked for it.
	planned time.Time
	// retry is the number of the current or waiting retry, 0 for a planned run.
	retry   int
	retryAt time.Time
	// skipped counts the planned times without a run since the last result.
	skipped int
	// skippedBefore counts those before the last result.
	skippedBefore int
	// runningSince is the start of the current run, zero when there is none.
	runningSince time.Time
	// runningLog is TaskState.RunningLog.
	runningLog string
	// stopRun ends the current run. It is set while the phase is PhaseRunning.
	stopRun context.CancelFunc
	// stopping is TaskState.Stopping.
	stopping bool
	// last is the last ended run, also of an earlier process. Its Start is zero
	// when none is known.
	last HistoryEntry
	// missed is TaskState.Missed.
	missed bool
	// disabledAtStart is kept for missed, because the history can come after the task
	// was disabled or enabled.
	disabledAtStart bool
	// lastFailure is the last failed run, for the failure command.
	lastFailure recordedRun
	// failureReported is true from the start of the failure command until a run
	// is ok.
	failureReported bool
}

// requestAction is what a taskRequest asks for.
type requestAction int

const (
	actionRunNow requestAction = iota
	actionStop
	actionDisable
	actionEnable
)

// taskRequest asks the scheduler to do something with a task.
type taskRequest struct {
	task   string
	action requestAction
	answer chan error // with room for one, so that the scheduler never waits
}

// namedRun is what a run reports when metis run has printed its id.
type namedRun struct {
	task  *scheduledTask
	runID string
}

// endedRun is what a run reports when it has ended.
type endedRun struct {
	task     *scheduledTask
	result   metisrun.Result
	err      error
	lastLine string
	runID    string // names the log and the report, "" when there are none
	note     *runNote
}

// runTasks runs the tasks until ctx is cancelled, and returns when they have
// ended and the history is written.
func (s *scheduler) runTasks(ctx context.Context, tasks []Task) {
	s.startedAt = s.now().Round(0)
	s.named = make(chan namedRun)
	s.stored = make(chan storedDisabled, 1)
	for _, task := range tasks {
		planned := &scheduledTask{Task: task, phase: PhaseWaiting}
		planned.planFrom(s.startedAt, s.zone)
		s.tasks = append(s.tasks, planned)
		if s.isDisabled(planned) {
			planned.disabledAtStart = true
			s.print(planned, s.nextRun(planned))
			continue
		}
		s.print(planned, "first run at "+planned.next.Format(timeLayout))
	}

	for ctx.Err() == nil {
		s.lines.reportDropped()
		s.queueDue()
		s.startReady(ctx)
		s.publish()
		timer := time.NewTimer(s.untilNextCheck())
		select {
		case <-ctx.Done():
		case <-timer.C:
		case <-s.queue.wake:
		case warning := <-s.history.warnings:
			s.lines.print(warning)
		case warning := <-s.notes.warnings:
			s.lines.print(warning)
		case warning := <-s.deletionWarnings:
			s.lines.print(warning)
		case warning := <-s.failures.nextWarning():
			s.lines.print(warning)
		case earlier := <-s.earlier:
			s.addEarlierRuns(earlier)
		case run := <-s.named:
			run.addLog()
		case request := <-s.published.requests:
			s.handleRequest(ctx, request)
		case stored := <-s.stored:
			s.finishChange(stored)
		case run := <-s.ended:
			// A planned time that comes at the same moment is skipped, because
			// the task was still running at it.
			s.queueDue()
			s.finish(run, ctx.Err() != nil)
		}
		timer.Stop()
	}
	s.shutDown()
}

// shutDown waits for the running tasks, which are being stopped, and for what is
// still to be written.
func (s *scheduler) shutDown() {
	close(s.published.stopped)
	s.refuseChanges()
	s.queue.leave()
	s.publish()
	if s.running > 0 {
		s.lines.print(fmt.Sprintf("stopping %d running task(s)", s.running))
	}
	for s.running > 0 {
		select {
		case run := <-s.named:
			run.addLog()
		case run := <-s.ended:
			s.finish(run, true)
		case stored := <-s.stored:
			s.finishChange(stored)
		}
		s.publish()
	}
	s.closeChanges()
	s.failures.close(s.lines.print)
	s.history.close(s.lines.print)
	s.printNoteWarnings()
}

// publish lets other goroutines read the state as it is now.
func (s *scheduler) publish() {
	tasks := make([]TaskState, 0, len(s.tasks))
	for _, task := range s.tasks {
		state := TaskState{
			Name: task.Name, Phase: task.phase, RunningSince: task.runningSince, RunningLog: task.runningLog,
			LastStart: task.last.Start, LastDuration: task.last.Duration(), LastResult: task.last.Result,
			Next: task.next, Skipped: task.skippedBefore + task.skipped, Missed: task.missed, Stopping: task.stopping,
			Disabled: s.isDisabled(task),
		}
		if task.phase == PhaseWaitingForRetry && !s.retryComesFirst(task) {
			state.Phase = PhaseWaiting
		}
		tasks = append(tasks, state)
	}
	s.published.started(tasks, s.historyErr)
}

// addEarlierRuns takes the last runs of the tasks from the history. They can come
// late, when the disk is slow, so they replace nothing that happened since the
// start.
func (s *scheduler) addEarlierRuns(earlier earlierRuns) {
	s.historyErr = earlier.err
	for _, task := range s.tasks {
		last, found := earlier.last[task.Name]
		if !found || !task.last.Start.IsZero() {
			continue
		}
		task.last = last
		// A disabled task would not have started at those times.
		task.missed = task.phase != PhaseRunning && !task.disabledAtStart && task.missedSince(last, s.startedAt, s.zone)
	}
}

// printNoteWarnings prints the warnings that came during the stop.
func (s *scheduler) printNoteWarnings() {
	for {
		select {
		case warning := <-s.notes.warnings:
			s.lines.print(warning)
		default:
			return
		}
	}
}

// queueDue puts every task whose planned time or retry has come into the queue.
func (s *scheduler) queueDue() {
	// Without the monotonic reading, times are compared by the clock alone.
	now := s.now().Round(0)
	for _, task := range s.tasks {
		s.checkPlan(task, now)
		if task.phase == PhaseWaitingForRetry && !time.Now().Before(task.retryAt) {
			s.enqueue(task)
		}
	}
}

// checkPlan looks whether a planned time of the task has come, or whether the plan
// no longer fits the clock.
func (s *scheduler) checkPlan(task *scheduledTask, now time.Time) {
	if task.clockMoved(now) {
		task.planFrom(now, s.zone)
		s.print(task, "planned again because the clock moved, "+s.nextRun(task))
	}
	if !now.Before(task.next) {
		s.queuePlanned(task, now)
	}
}

// queuePlanned handles a planned time that has come. The planned run replaces a
// retry that has not started yet, also one in the queue. For a disabled task only
// the plan goes on, and the time does not count as skipped.
func (s *scheduler) queuePlanned(task *scheduledTask, now time.Time) {
	var passed int
	task.plannedFrom = task.next
	task.next, passed = task.NextRun(task.plannedFrom, now, s.zone)
	if s.isDisabled(task) {
		return
	}
	task.skipped += passed

	switch task.phase {
	case PhaseRunning:
		task.skipped++
	case PhaseQueued:
		if task.retry == 0 {
			task.skipped++
			return
		}
		s.reportFailure(task)
		task.planned, task.retry = task.plannedFrom, 0
	default:
		if task.phase == PhaseWaitingForRetry {
			s.reportFailure(task)
		}
		task.planned, task.retry = task.plannedFrom, 0
		s.enqueue(task)
	}
}

// handleRequest answers a request when the state with its effect is published, so
// that whoever asked sees it. To disable or enable a task takes the disk, so that
// answer comes later, see finishChange.
func (s *scheduler) handleRequest(ctx context.Context, request taskRequest) {
	if ctx.Err() != nil {
		request.answer <- errStopping
		return
	}
	var err error
	switch request.action {
	case actionDisable, actionEnable:
		s.changeDisabled(request)
		return
	case actionStop:
		// Without queueDue: a planned time that has come at the same moment would
		// replace the retry that is to be stopped, and report it as a failure.
		err = s.stopTask(request.task)
	case actionRunNow:
		// A planned time that has come at the same moment goes first. Otherwise it
		// would be counted as skipped.
		s.queueDue()
		err = s.runNow(request.task)
	}
	s.startReady(ctx)
	s.publish()
	request.answer <- err
}

// findTask returns the task with the given name, or an error when there is none.
func (s *scheduler) findTask(name string) (*scheduledTask, error) {
	i := slices.IndexFunc(s.tasks, func(task *scheduledTask) bool { return task.Name == name })
	if i < 0 {
		return nil, fmt.Errorf("there is no task %q", name)
	}
	return s.tasks[i], nil
}

// runNow queues a task before its planned time, with all its retries. It replaces
// a retry that has not started yet, like queuePlanned, but that is no failure to
// report: a person takes care of the task, and its new retries are still to come.
// The plan of the task stays as it is. A disabled task runs once and stays disabled.
func (s *scheduler) runNow(name string) error {
	task, err := s.findTask(name)
	if err != nil {
		return err
	}
	retryQueued := task.phase == PhaseQueued && task.retry > 0
	if task.phase == PhaseRunning || task.phase == PhaseQueued && !retryQueued {
		return errBusy
	}
	// Not the last planned time: a run is known by its planned time and attempt,
	// see isRecorded.
	task.planned, task.retry = s.now().Round(0).In(s.zone), 0
	s.print(task, "run now was requested")
	if !retryQueued {
		s.enqueue(task)
	}
	return nil
}

// stopTask ends what a task is doing: its run, its place in the queue or its wait
// for a retry. It is no failure to report, because a person takes care of the task.
// The plan of the task stays as it is. A run ends only later, see finish.
func (s *scheduler) stopTask(name string) error {
	task, err := s.findTask(name)
	if err != nil {
		return err
	}
	text := "stop was requested"
	if task.phase == PhaseRunning {
		if task.stopping {
			return nil
		}
		task.stopping = true
		task.stopRun()
	} else {
		dropped := s.dropWaiting(task)
		if dropped == "" {
			return errIdle
		}
		text += dropped + ", " + s.nextRun(task)
	}
	s.print(task, text)
	return nil
}

// dropWaiting ends the wait of a task for a place or for a retry, and says so for a
// line. It returns "" when the task does not wait for either.
func (s *scheduler) dropWaiting(task *scheduledTask) string {
	switch task.phase {
	case PhaseQueued:
		s.queue.remove(task)
		task.phase = PhaseWaiting
		return ", taken out of the queue"
	case PhaseWaitingForRetry:
		task.phase = PhaseWaiting
		return ", no more retries"
	default:
		return ""
	}
}

func (s *scheduler) enqueue(task *scheduledTask) {
	task.phase = PhaseQueued
	s.queue.enqueue(task)
}

// startReady starts every queued task that has got its place.
func (s *scheduler) startReady(ctx context.Context) {
	for _, task := range s.queue.takeReady() {
		s.start(ctx, task)
	}
}

func (s *scheduler) start(ctx context.Context, task *scheduledTask) {
	text := "started"
	if task.retry > 0 {
		text += fmt.Sprintf(", retry %d of %d", task.retry, task.Retry.Count)
	}
	s.print(task, text)
	task.phase = PhaseRunning
	task.runningSince = s.now()
	task.missed = false
	s.running++
	runCtx, stopRun := context.WithCancel(ctx)
	task.stopRun = stopRun
	running := runningRun{Task: task.Name, Planned: task.planned, Start: task.runningSince, Attempt: task.retry + 1}
	go func() {
		defer stopRun()
		note := s.notes.begin(running)
		output := &runOutput{named: func(runID string) {
			note.named(runID)
			s.named <- namedRun{task: task, runID: runID}
		}}
		result, err := s.run(runCtx, task.Task, note, output)
		s.ended <- endedRun{task: task, result: result, err: err, lastLine: output.lastLine(), runID: output.runID(), note: note}
	}()
}

// finish prints the result of a run, records it in the history and plans its
// retry, or reports the failure when there is none. When stopping is true, nothing
// starts any more, neither a retry nor the failure command. The same holds for a
// task that a person has stopped, also when its run failed by itself just before.
func (s *scheduler) finish(run endedRun, stopping bool) {
	task := run.task
	stopping = stopping || task.stopping
	task.stopping = false
	task.phase = PhaseWaiting
	task.runningSince = time.Time{}
	task.runningLog = ""
	s.running--
	s.queue.release(task)
	recorded := recordedRun{entry: s.historyEntry(run), runID: run.runID, note: run.note}
	task.last = recorded.entry
	recordErr := s.history.add(recorded)

	text := run.describe()
	if task.skipped > 0 {
		text += fmt.Sprintf(", %d planned run(s) skipped", task.skipped)
		task.skippedBefore += task.skipped
		task.skipped = 0
	}
	if run.result.State == metisrun.StateOK {
		task.failureReported = false
	}
	if run.failed() && !stopping {
		task.lastFailure = recorded
		text += ", " + s.planRetry(task)
		// A retry that waits can still be replaced, see queuePlanned.
		if task.phase != PhaseWaitingForRetry {
			s.reportFailure(task)
		}
	}
	if run.err != nil {
		text += ", error: " + run.err.Error()
	}
	if run.result.State != metisrun.StateOK && run.lastLine != "" {
		text += ", last line: " + run.lastLine
	}
	s.print(task, text)
	if recordErr != nil {
		// The note stays, as after an entry that could not be written.
		go func() { _ = run.note.close() }()
		s.lines.print(notInHistory(task.Name, recordErr))
	}
}

// reportFailure runs the failure command for the last failed run of a task that
// has no retry left, unless the task was reported since its last ok run.
func (s *scheduler) reportFailure(task *scheduledTask) {
	if task.failureReported {
		return
	}
	task.failureReported = true
	s.failures.report(task.lastFailure)
}

// historyEntry must be called before the next retry is planned.
func (s *scheduler) historyEntry(run endedRun) HistoryEntry {
	entry := HistoryEntry{
		Task: run.task.Name, Planned: run.task.planned,
		Start: run.result.Start, End: run.result.End,
		Attempt: run.task.retry + 1, Result: run.result.State,
	}
	if entry.Result == "" {
		// metis run did not start, so there are no times of it.
		entry.Result = metisrun.StateFailed
		entry.Start = s.now()
		entry.End = entry.Start
	}
	return entry
}

// planRetry starts the wait for the next retry of a failed task, if there is
// one, and says what comes next. A disabled task has no retries.
func (s *scheduler) planRetry(task *scheduledTask) string {
	wait, ok := task.RetryWait(task.retry + 1)
	if !ok || s.isDisabled(task) {
		return s.nextRun(task)
	}
	task.retry++
	task.retryAt = time.Now().Add(wait)
	task.phase = PhaseWaitingForRetry
	if !s.retryComesFirst(task) {
		return s.nextRun(task)
	}
	return fmt.Sprintf("retry %d of %d in %s", task.retry, task.Retry.Count, wait)
}

// nextRun says for a line when the task runs next.
func (s *scheduler) nextRun(task *scheduledTask) string {
	if s.isDisabled(task) {
		return "the task is disabled"
	}
	return "next run at " + task.next.Format(timeLayout)
}

// retryComesFirst reports whether the waiting retry of a task comes before its
// next planned run, which otherwise replaces it.
func (s *scheduler) retryComesFirst(task *scheduledTask) bool {
	return s.now().Add(time.Until(task.retryAt)).Before(task.next)
}

// untilNextCheck returns how long there is nothing to do, unless a run ends.
func (s *scheduler) untilNextCheck() time.Duration {
	now := s.now().Round(0)
	wait := clockCheck
	for _, task := range s.tasks {
		wait = min(wait, task.next.Sub(now))
		if task.phase == PhaseWaitingForRetry {
			wait = min(wait, time.Until(task.retryAt))
		}
	}
	return wait
}

func (s *scheduler) print(task *scheduledTask, text string) {
	s.lines.print(task.Name + ": " + text)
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

// addLog notes the log of the run in its task.
func (r namedRun) addLog() {
	r.task.runningLog = path.Join(workspace.LogsDir, r.runID+".log")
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

// runOutput keeps the beginning and the end of the output of a run. The first
// line of metis run names the run, also when it is killed later. The last line
// names its report, or the reason why it did not start any script.
type runOutput struct {
	named func(runID string) // called once, when the run has named itself; may be nil
	head  []byte
	tail  []byte
}

func (o *runOutput) Write(p []byte) (int, error) {
	if room := outputHeadSize - len(o.head); room > 0 {
		o.head = append(o.head, p[:min(len(p), room)]...)
		if id := o.runID(); id != "" && o.named != nil {
			o.named(id)
			o.named = nil
		}
	}
	o.tail = append(o.tail, p...)
	if extra := len(o.tail) - outputTailSize; extra > 0 {
		o.tail = append([]byte(nil), o.tail[extra:]...)
	}
	return len(p), nil
}

// runID returns the id in the names of the log and the report, or "" when
// metis run ended before it made them.
func (o *runOutput) runID() string {
	match := runLine.FindSubmatch(o.head)
	if match == nil {
		return ""
	}
	return string(match[1])
}

func (o *runOutput) lastLine() string {
	text := strings.TrimSpace(strings.ToValidUTF8(string(o.tail), ""))
	return strings.TrimSpace(text[strings.LastIndexByte(text, '\n')+1:])
}

// lineWriter prints lines from a goroutine of its own, so that a blocked output
// never holds the tasks: a terminal in which a person selects text, or a pager
// that is not read on. Its methods belong to one goroutine, the scheduler.
type lineWriter struct {
	now     func() time.Time
	zone    *time.Location
	prefix  string // begins the text of every line
	backlog chan string
	written chan struct{} // closed when the backlog is closed and written
	dropped int
}

func newLineWriter(out io.Writer, now func() time.Time, zone *time.Location) *lineWriter {
	w := &lineWriter{now: now, zone: zone, backlog: make(chan string, outputBacklog), written: make(chan struct{})}
	go func() {
		defer close(w.written)
		for line := range w.backlog {
			fmt.Fprint(out, line)
		}
	}()
	return w
}

// print puts one line with the time into the backlog, or drops it when the
// backlog is full. An error in the text can have several lines.
func (w *lineWriter) print(text string) {
	// The count of dropped lines comes first, in the place of those lines.
	w.reportDropped()
	if w.dropped > 0 || !w.tryPrint(text) {
		w.dropped++
	}
}

// reportDropped prints how many lines were dropped, once there is room again.
func (w *lineWriter) reportDropped() {
	if w.dropped > 0 && w.tryPrint(w.droppedText()) {
		w.dropped = 0
	}
}

func (w *lineWriter) droppedText() string {
	return fmt.Sprintf("%d line(s) dropped because the output was blocked", w.dropped)
}

func (w *lineWriter) tryPrint(text string) bool {
	select {
	case w.backlog <- w.line(text):
		return true
	default:
		return false
	}
}

func (w *lineWriter) line(text string) string {
	return w.now().In(w.zone).Format(timeLayout) + " " + strings.ReplaceAll(w.prefix+text, "\n", "; ") + "\n"
}

// close waits until the backlog is written, but not longer than flushLimit.
func (w *lineWriter) close() {
	limit, cancel := context.WithTimeout(context.Background(), flushLimit)
	defer cancel()
	if w.dropped > 0 {
		select {
		case w.backlog <- w.line(w.droppedText()):
		case <-limit.Done():
		}
	}
	close(w.backlog)
	select {
	case <-w.written:
	case <-limit.Done():
	}
}
