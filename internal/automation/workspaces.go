package automation

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/monyskow/metis/internal/workspace"
)

// openWarningDelay is how long a workspace may take to open before a line says
// that its disk does not answer.
const openWarningDelay = 5 * time.Second

// unlockLimit bounds the wait for a disk that hangs at a stop.
const unlockLimit = 2 * time.Second

// StartFailure says why the tasks of a workspace could not start.
type StartFailure struct {
	Workspace string // the name in automation.toml
	Err       error
}

// RunWorkspaces runs the tasks of all workspaces of config with the given metis
// program until ctx is cancelled, and returns when they have ended. Each
// workspace runs for itself, see RunWorkspace: one whose disk hangs does not
// delay the others, also while it is being opened. They share only the output and
// the config.MaxRunning places for running tasks.
//
// A workspace that cannot start is a warning on out, and the others run. Only
// when none can start, RunWorkspaces returns at once with all the reasons, in
// the order of workspaces.
//
// Other goroutines can read the state of all tasks from status, which comes from
// NewStatus with the same config.
func RunWorkspaces(ctx context.Context, metis string, config *Config, status *Status, out io.Writer) []StartFailure {
	workspaces := config.Workspaces
	limit := NewRunLimit(config.MaxRunning)
	out = &lockedWriter{target: out}
	// With room for all, so that one opened after a stop does not block.
	opened := make(chan openedWorkspace, len(workspaces))
	firstIn := map[string]string{} // folderKey to the name of its first workspace
	for _, ws := range workspaces {
		folder := folderKey(ws.Path)
		if first, repeated := firstIn[folder]; repeated {
			// The lock would let a random one of them run, each with its own env.
			// It still does for a folder reached through a link or a mapped drive:
			// to see that needs the disk, and a disk that hangs must not hold the
			// other workspaces.
			opened <- openedWorkspace{ws: ws, err: fmt.Errorf("workspace %q has the same folder %s", first, ws.Path)}
			continue
		}
		firstIn[folder] = ws.Name
		go func() { opened <- openWorkspace(ws) }()
	}

	var running sync.WaitGroup
	var locks []*WorkspaceLock
	failures := startOpened(ctx, workspaces, opened, status, out, func(open openedWorkspace) {
		locks = append(locks, open.lock)
		running.Go(func() { runWorkspace(ctx, metis, open, limit, status.workspace(open.ws.Name), out) })
	})
	running.Wait()
	// Not earlier for a workspace that ends first: when its disk is slow, a change
	// of its history can still be going on, and the next metis-automation would get
	// only some of the workspaces.
	unlockAll(locks)
	return failures
}

// folderKey returns the same text for paths that differ only in how they are
// written. Letter case does not count where the file system normally ignores it.
func folderKey(path string) string {
	path = filepath.Clean(path)
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.ToLower(path)
	}
	return path
}

// unlockAll frees the locks side by side, so that a disk that hangs holds only
// its own. It returns after unlockLimit at the latest: the end of this process
// frees the rest.
func unlockAll(locks []*WorkspaceLock) {
	var unlocking sync.WaitGroup
	for _, lock := range locks {
		unlocking.Go(func() { _ = lock.Unlock() })
	}
	done := make(chan struct{})
	go func() {
		unlocking.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(unlockLimit):
	}
}

// startOpened calls start for each workspace as soon as it is open. One that
// cannot start gets its reason in status and a warning on out. It returns when there is nothing left to
// open or ctx is cancelled. The result is empty unless all workspaces failed.
func startOpened(ctx context.Context, workspaces []Workspace, opened <-chan openedWorkspace, status *Status, out io.Writer, start func(open openedWorkspace)) []StartFailure {
	lines := newLineWriter(out, time.Now, time.Local)
	defer lines.close()
	slow := time.NewTimer(openWarningDelay)
	defer slow.Stop()

	waitingFor := map[string]bool{}
	for _, ws := range workspaces {
		waitingFor[ws.Name] = true
	}
	var failures []StartFailure
	printed := 0
	// While it is possible that all workspaces fail, the failures are not printed:
	// the caller then gets them instead.
	holdBack := true
	for len(waitingFor) > 0 {
		select {
		case <-ctx.Done():
			printFailures(lines, failures[printed:])
			return nil
		case open := <-opened:
			delete(waitingFor, open.ws.Name)
			if open.err != nil {
				status.workspace(open.ws.Name).notStarted(open.err)
				failures = append(failures, StartFailure{Workspace: open.ws.Name, Err: open.err})
			} else {
				start(open)
				holdBack = false
			}
		case <-slow.C:
			for name := range waitingFor {
				lines.print(fmt.Sprintf("%s: warning: not started yet, the disk did not answer within %s; the tasks start when it does", name, openWarningDelay))
			}
			// It can take forever, and nobody would learn the reasons until then.
			holdBack = false
		}
		if !holdBack {
			printFailures(lines, failures[printed:])
			printed = len(failures)
		}
	}
	if len(failures) < len(workspaces) {
		return nil
	}
	return inOrderOf(workspaces, failures)
}

func printFailures(lines *lineWriter, failures []StartFailure) {
	for _, failure := range failures {
		lines.print(fmt.Sprintf("%s: warning: not started: %v", failure.Workspace, failure.Err))
	}
}

// inOrderOf sorts the failures, which come in a random order.
func inOrderOf(workspaces []Workspace, failures []StartFailure) []StartFailure {
	position := func(failure StartFailure) int {
		return slices.IndexFunc(workspaces, func(ws Workspace) bool { return ws.Name == failure.Workspace })
	}
	slices.SortFunc(failures, func(a, b StartFailure) int { return position(a) - position(b) })
	return failures
}

// openedWorkspace is a workspace that is ready to run, or the reason why not.
type openedWorkspace struct {
	ws    Workspace
	tasks []Task
	lock  *WorkspaceLock
	// disabled are the names of the disabled tasks.
	disabled []string
	err      error
}

// openWorkspace reads the tasks of a workspace, takes its lock and reads which tasks
// are disabled.
func openWorkspace(ws Workspace) openedWorkspace {
	tasks, err := ReadWorkspaceTasks(ws.Path)
	if err != nil {
		return openedWorkspace{ws: ws, err: err}
	}
	// Nothing would ever run: a changed file is not read again.
	if len(tasks) == 0 {
		return openedWorkspace{ws: ws, err: errors.New(TasksFile + " has no tasks")}
	}
	lock, err := LockWorkspace(ws)
	if err != nil {
		return openedWorkspace{ws: ws, err: err}
	}
	// Only with the lock, or another metis-automation could still change it.
	disabled, err := readDisabled(ws.Path)
	if err != nil {
		return openedWorkspace{ws: ws, err: errors.Join(err, lock.Unlock())}
	}
	return openedWorkspace{ws: ws, tasks: tasks, lock: lock, disabled: disabled}
}

// ReadWorkspaceTasks is ReadTasks for the workspace in the folder path.
func ReadWorkspaceTasks(path string) ([]Task, error) {
	ws, err := workspace.Open(path)
	if err != nil {
		return nil, err
	}
	return ReadTasks(ws)
}

// lockedWriter lets several workspaces write to one output. Each line is one
// write, so the lines do not mix.
type lockedWriter struct {
	mu     sync.Mutex
	target io.Writer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.target.Write(p)
}

// RunLimit limits the tasks running at once in all workspaces that share it. It
// is also their common queue: a free place goes to the task that has waited
// longest and whose exclusive name is not in use.
type RunLimit struct {
	mu        sync.Mutex
	free      int
	waiting   []waitingTask // the one that has waited longest is first
	exclusive map[exclusiveName]bool
}

// waitingTask is a task that is due and has no place yet.
type waitingTask struct {
	workspace *workspaceQueue
	task      *scheduledTask
}

// exclusiveName is a name in use. It counts only inside its workspace.
type exclusiveName struct {
	workspace *workspaceQueue
	name      string
}

// NewRunLimit returns a limit of maxRunning tasks, at least 1.
func NewRunLimit(maxRunning int) *RunLimit {
	return &RunLimit{free: maxRunning, exclusive: map[exclusiveName]bool{}}
}

// join returns the part of the queue for one more workspace.
func (l *RunLimit) join() *workspaceQueue {
	return &workspaceQueue{limit: l, wake: make(chan struct{}, 1)}
}

// handOut gives the free places to waiting tasks. A task gets its place and its
// exclusive name together, so that one waiting for the name holds no place. The
// caller holds the lock.
func (l *RunLimit) handOut() {
	var waiting []waitingTask
	for _, next := range l.waiting {
		name := exclusiveName{next.workspace, next.task.Exclusive}
		if l.free == 0 || l.exclusive[name] {
			waiting = append(waiting, next)
			continue
		}
		l.free--
		if name.name != "" {
			l.exclusive[name] = true
		}
		next.workspace.giveReady(next.task)
	}
	l.waiting = waiting
}

// takeBack frees the place and the exclusive name of a task. The caller holds
// the lock.
func (l *RunLimit) takeBack(workspace *workspaceQueue, task *scheduledTask) {
	l.free++
	delete(l.exclusive, exclusiveName{workspace, task.Exclusive})
}

// workspaceQueue is the part of one workspace in the queue of a RunLimit. It
// reads only the Task of a scheduledTask, which never changes: the rest belongs
// to the scheduler of the workspace.
type workspaceQueue struct {
	limit *RunLimit
	// ready are the tasks that have a place and are not started yet. The lock of
	// limit guards it.
	ready []*scheduledTask
	// wake gets a value when a task becomes ready, because the place can come from
	// another workspace.
	wake chan struct{}
}

// giveReady is called with the lock of the limit held.
func (q *workspaceQueue) giveReady(task *scheduledTask) {
	q.ready = append(q.ready, task)
	select {
	case q.wake <- struct{}{}:
	default: // a value that was not read yet is enough
	}
}

// enqueue makes the task wait for a place. It must not wait already.
func (q *workspaceQueue) enqueue(task *scheduledTask) {
	q.limit.mu.Lock()
	defer q.limit.mu.Unlock()
	q.limit.waiting = append(q.limit.waiting, waitingTask{q, task})
	q.limit.handOut()
}

// takeReady returns the tasks that have got a place since the last call. The
// caller starts each of them and calls release when its run has ended.
func (q *workspaceQueue) takeReady() []*scheduledTask {
	q.limit.mu.Lock()
	defer q.limit.mu.Unlock()
	ready := q.ready
	q.ready = nil
	return ready
}

// remove ends the waiting of a task that takeReady has not returned yet. A place
// that it has already got goes to the next task.
func (q *workspaceQueue) remove(task *scheduledTask) {
	q.limit.mu.Lock()
	defer q.limit.mu.Unlock()
	q.limit.waiting = slices.DeleteFunc(q.limit.waiting, func(waiting waitingTask) bool { return waiting.task == task })
	if i := slices.Index(q.ready, task); i >= 0 {
		q.ready = slices.Delete(q.ready, i, i+1)
		q.limit.takeBack(q, task)
		q.limit.handOut()
	}
}

// release gives back the place of a task from takeReady, also after leave.
func (q *workspaceQueue) release(task *scheduledTask) {
	q.limit.mu.Lock()
	defer q.limit.mu.Unlock()
	q.limit.takeBack(q, task)
	q.limit.handOut()
}

// leave ends the waiting of all tasks of the workspace, which starts nothing any
// more. Places that it got and did not use go to the other workspaces.
func (q *workspaceQueue) leave() {
	q.limit.mu.Lock()
	defer q.limit.mu.Unlock()
	q.limit.waiting = slices.DeleteFunc(q.limit.waiting, func(waiting waitingTask) bool { return waiting.workspace == q })
	for _, task := range q.ready {
		q.limit.takeBack(q, task)
	}
	q.ready = nil
	q.limit.handOut()
}
