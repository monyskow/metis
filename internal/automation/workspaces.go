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

// RunWorkspaces runs the tasks of all workspaces with the given metis program
// until ctx is cancelled, and returns when they have ended. Each workspace runs
// for itself, see RunWorkspace: one whose disk hangs does not delay the others,
// also while it is being opened.
//
// A workspace that cannot start is a warning on out, and the others run. Only
// when none can start, RunWorkspaces returns at once with all the reasons, in
// the order of workspaces.
func RunWorkspaces(ctx context.Context, metis string, workspaces []Workspace, out io.Writer) []StartFailure {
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
	failures := startOpened(ctx, workspaces, opened, out, func(open openedWorkspace) {
		locks = append(locks, open.lock)
		running.Go(func() { RunWorkspace(ctx, metis, open.ws, open.tasks, out) })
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

// startOpened calls start for each workspace as soon as it is open, and prints
// a warning for each that cannot start. It returns when there is nothing left to
// open or ctx is cancelled. The result is empty unless all workspaces failed.
func startOpened(ctx context.Context, workspaces []Workspace, opened <-chan openedWorkspace, out io.Writer, start func(open openedWorkspace)) []StartFailure {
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
	err   error
}

// openWorkspace reads the tasks of a workspace and takes its lock.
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
	return openedWorkspace{ws: ws, tasks: tasks, lock: lock, err: err}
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
