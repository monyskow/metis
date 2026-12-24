package automation

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/monyskow/metis/internal/workspace"
)

const (
	// runningDir is the folder in StateDir with one note per running run.
	runningDir = "running"

	// noteLimit is how long a run waits for its note before it starts without
	// one.
	noteLimit = time.Second

	// noteWarningBacklog is far more than the scheduler lets wait: it prints
	// them as they come, and each note gives at most one.
	noteWarningBacklog = 100
)

// runningRun is a run that has not ended yet. A line of a note is one of these
// as JSON, and the last line that can be read is the one that counts.
type runningRun struct {
	Task string `json:"task"`
	// Planned and Attempt are the same as in the HistoryEntry of the run.
	Planned time.Time `json:"planned"`
	// Start is just before the start of metis run.
	Start   time.Time `json:"start"`
	Attempt int       `json:"attempt"`
	// Group is the process group of the run, and LeaderStart is what
	// metisrun.LeaderStart says about the metis run that leads it. They are
	// missing on Windows, and when metis-automation was killed right after the
	// start.
	Group       int    `json:"group,omitempty"`
	LeaderStart string `json:"leader_start,omitempty"`
	// Log is relative to the workspace, with forward slashes. It is empty until
	// metis run has named the run.
	Log string `json:"log,omitempty"`
}

// runNote is the note of a running run: a file in runningDir that exists before
// metis run starts and goes away when the run is in the history. The run
// inherits the locked file. So after a kill of metis-automation the lock tells
// whether any process of the run is still there.
//
// A nil note is that of a run that could not be noted. Its methods do nothing.
type runNote struct {
	warn func(err error)

	mu     sync.Mutex // held while the disk works
	run    runningRun
	file   *os.File
	closed bool
	warned bool // one full disk is one warning, not one per update
}

// createNote makes and locks the note of a run that is about to start. With an
// error there can still be a note: one that is locked, but could not be filled.
func createNote(workspaceDir string, run runningRun, warn func(err error)) (*runNote, error) {
	stateDir := filepath.Join(workspaceDir, StateDir)
	if err := makeStateDir(stateDir); err != nil {
		return nil, err
	}
	dir := filepath.Join(stateDir, runningDir)
	if err := os.Mkdir(dir, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	// The name is new, so a note left by an earlier process stays as it is.
	file, err := os.CreateTemp(dir, run.Start.Format("20060102-150405")+"-*.jsonl")
	if err != nil {
		return nil, err
	}
	note := &runNote{warn: warn, run: run, file: file}
	if err := lockFile(file); err != nil {
		// Without the lock the note would say that the run is over.
		return nil, errors.Join(err, note.remove())
	}
	line, err := json.Marshal(run)
	if err != nil {
		return nil, errors.Join(err, note.remove())
	}
	// Not flushed to the disk, because the run waits. A kill of this process
	// does not need it, and the first update does it soon.
	_, err = file.Write(append(line, '\n'))
	return note, err
}

// inherited returns the file for metisrun.Options.Inherit.
func (n *runNote) inherited() *os.File {
	if n == nil {
		return nil
	}
	return n.file
}

// started adds what tells later which processes belong to the run. It is for
// metisrun.Options.Started, so it does not wait for the disk.
func (n *runNote) started(pid int) {
	if n == nil {
		return
	}
	// Read here and not in the background, where metis run could be gone.
	var group runningRun
	groupErr := group.addGroup(pid)
	n.update(groupErr, func(run *runningRun) {
		run.Group, run.LeaderStart = group.Group, group.LeaderStart
	})
}

// named adds the log of the run with the given id, without waiting for the disk.
func (n *runNote) named(runID string) {
	if n == nil {
		return
	}
	n.update(nil, func(run *runningRun) { run.Log = path.Join(workspace.LogsDir, runID+".log") })
}

// update changes the note in the background. A warning is given for err, which
// happened before, and for an error of its own.
func (n *runNote) update(err error, change func(run *runningRun)) {
	go func() {
		n.mu.Lock()
		defer n.mu.Unlock()
		if n.closed {
			return
		}
		change(&n.run)
		if err = errors.Join(err, n.write()); err != nil && !n.warned {
			n.warned = true
			n.warn(err)
		}
	}()
}

// write adds a line with all that is known. A file put in the place of the old
// one would not have the lock. A line that is cut off by a kill or a full disk
// costs only what it added, and the next one has that again.
func (n *runNote) write() error {
	line, err := json.Marshal(n.run)
	if err != nil {
		return err
	}
	return appendLine(n.file, line)
}

// close lets go of the note and leaves its file. It never unlocks the file,
// because that would unlock it for the processes of the run too.
func (n *runNote) close() error {
	if n == nil {
		return nil
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed {
		return nil
	}
	n.closed = true
	return n.file.Close()
}

// remove deletes the note.
func (n *runNote) remove() error {
	if n == nil {
		return nil
	}
	// Windows does not delete an open file.
	closeErr := n.close()
	if err := os.Remove(n.file.Name()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return errors.Join(closeErr, err)
	}
	return closeErr
}

// noteKeeper makes the notes of the runs of a workspace. Its methods can be
// called from any goroutine.
type noteKeeper struct {
	// create is createNote for the workspace.
	create   func(run runningRun, warn func(err error)) (*runNote, error)
	warnings chan string
	// late counts the notes that no run waits for any more, but the disk has
	// not made yet.
	late atomic.Int32
}

func newNoteKeeper(create func(run runningRun, warn func(err error)) (*runNote, error)) *noteKeeper {
	return &noteKeeper{create: create, warnings: make(chan string, noteWarningBacklog)}
}

// begin returns the note of a run that is about to start, or nil with a warning
// when there is none after noteLimit. While the disk still hangs on such a note
// it does not wait at all, which also bounds the number of goroutines that hang.
func (k *noteKeeper) begin(run runningRun) *runNote {
	warn := func(err error) { k.warn(run.Task, err) }
	if k.late.Load() > 0 {
		warn(errors.New("not written, the disk still does not answer"))
		return nil
	}
	type result struct {
		note *runNote
		err  error
	}
	created := make(chan result)
	givenUp := make(chan struct{})
	go func() {
		note, err := k.create(run, warn)
		select {
		case created <- result{note, err}:
		case <-givenUp:
			// The run does not hold its lock, so it would say that the run is over.
			if err := note.remove(); err != nil {
				warn(err)
			}
			k.late.Add(-1)
		}
	}()
	select {
	case result := <-created:
		if result.err != nil {
			if result.note != nil {
				result.note.warned = true
			}
			warn(result.err)
		}
		return result.note
	case <-time.After(noteLimit):
		k.late.Add(1)
		close(givenUp)
		warn(fmt.Errorf("not written, the disk did not answer within %s", noteLimit))
		return nil
	}
}

// warn hands a warning to the scheduler and never waits for it.
func (k *noteKeeper) warn(task string, err error) {
	select {
	case k.warnings <- fmt.Sprintf("%s: warning: note of the running run: %v", task, err):
	default:
	}
}

// recordRun writes an ended run into the history and then removes its note.
// Without the entry the note stays: it is the only trace of the run then.
func (k *noteKeeper) recordRun(workspaceDir string, run recordedRun) error {
	run.entry.addFiles(workspaceDir, run.runID)
	if err := appendHistory(workspaceDir, run.entry); err != nil {
		return errors.Join(err, run.note.close())
	}
	if err := run.note.remove(); err != nil {
		k.warn(run.entry.Task, err)
	}
	return nil
}
