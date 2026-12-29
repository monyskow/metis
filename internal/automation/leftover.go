package automation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/monyskow/metis/internal/metisrun"
)

// ResultCutOff is the result in the history of a run that metis-automation could
// not finish, because it was killed or the server went down. How the run itself
// ended is not known. metisrun.Run never returns it.
const ResultCutOff metisrun.State = "cut off"

const (
	// noteFreeLimit bounds the wait for the lock of a note after the attempt to
	// end its run. A run that was ending by itself needs a moment, and a process
	// that left the group can hold the lock for good.
	noteFreeLimit = 2 * time.Second

	// cleanupLimit is how long the tasks wait for one note before the disk counts
	// as one that does not answer. A run that does not end takes up to 18 seconds
	// on a good disk: 10 of metisrun.EndLeftover, 6 more when its last look for
	// open files hangs, and noteFreeLimit.
	cleanupLimit = 20 * time.Second
)

// leftoverCleanup deals with the runs that an earlier metis-automation left. It
// works in a goroutine of its own, because the disk can hang.
type leftoverCleanup struct {
	workspaceDir string
	record       func(run recordedRun) error
	// lines are the lines to print. An empty one only tells that the disk answers.
	lines chan string

	// killLock is held for each signal, so that none comes after giveUp.
	killLock sync.Mutex
	givenUp  chan struct{} // closed when nobody waits for the cleanup any more

	// history is what was in the history before the cleanup.
	history    []HistoryEntry
	historyErr error
}

func newLeftoverCleanup(workspaceDir string, record func(run recordedRun) error) *leftoverCleanup {
	return &leftoverCleanup{workspaceDir: workspaceDir, record: record, lines: make(chan string), givenUp: make(chan struct{})}
}

// cleanUpLeftovers ends the runs that an earlier metis-automation left, records
// each of them in the history and removes its note. Whatever fails is a warning,
// and the note then stays for the next start. The caller holds the WorkspaceLock,
// so every note is of an earlier process.
//
// It returns when ctx is cancelled, or with a warning when the disk does not
// answer within limit. After that nothing is signalled. One entry can still get
// into the history then, so record must hold the lock of the history.
func cleanUpLeftovers(ctx context.Context, workspaceDir string, record func(run recordedRun) error, limit time.Duration, print func(text string)) {
	cleanup := newLeftoverCleanup(workspaceDir, record)
	done := make(chan struct{})
	go func() {
		defer close(done)
		cleanup.cleanUpAll()
	}()
	timer := time.NewTimer(limit)
	defer timer.Stop()
	for {
		select {
		case <-done:
			return
		case text := <-cleanup.lines:
			if text != "" {
				print(text)
			}
			timer.Reset(limit)
		case <-ctx.Done():
			cleanup.giveUp()
			return
		case <-timer.C:
			cleanup.giveUp()
			print(fmt.Sprintf("warning: runs of an earlier metis-automation may still go on, the disk did not answer within %s; next try at the next start", limit))
			return
		}
	}
}

// giveUp makes the cleanup stop as soon as the disk answers. When it returns, no
// signal is sent any more.
func (c *leftoverCleanup) giveUp() {
	c.killLock.Lock()
	defer c.killLock.Unlock()
	close(c.givenUp)
}

func (c *leftoverCleanup) isGivenUp() bool {
	select {
	case <-c.givenUp:
		return true
	default:
		return false
	}
}

// guardKill calls kill unless the cleanup was given up, see metisrun.EndLeftover.
func (c *leftoverCleanup) guardKill(kill func()) bool {
	c.killLock.Lock()
	defer c.killLock.Unlock()
	if c.isGivenUp() {
		return false
	}
	kill()
	return true
}

// print hands a line to the goroutine that waits, or drops it when none does.
func (c *leftoverCleanup) print(text string) {
	select {
	case c.lines <- text:
	case <-c.givenUp:
	}
}

// cleanUpAll deals with all notes.
func (c *leftoverCleanup) cleanUpAll() {
	paths, err := listLeftNotes(c.workspaceDir)
	if err != nil {
		c.print(fmt.Sprintf("warning: runs of an earlier metis-automation are not looked for: %v", err))
		return
	}
	if len(paths) == 0 {
		return
	}
	c.history, c.historyErr = ReadHistory(c.workspaceDir)
	for _, notePath := range paths {
		c.print("")
		if c.isGivenUp() {
			return
		}
		if err := c.cleanUp(notePath); err != nil {
			c.print(fmt.Sprintf("warning: note %s of an earlier metis-automation: %v", filepath.Base(notePath), err))
		}
	}
}

// listLeftNotes returns the paths of the notes, the oldest first.
func listLeftNotes(workspaceDir string) ([]string, error) {
	dir := filepath.Join(workspaceDir, StateDir, runningDir)
	entries, err := os.ReadDir(dir) // sorted by name, which begins with the start
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, entry := range entries {
		if entry.Type().IsRegular() && filepath.Ext(entry.Name()) == ".jsonl" {
			paths = append(paths, filepath.Join(dir, entry.Name()))
		}
	}
	return paths, nil
}

// cleanUp deals with one note. The error is about a note that names no run; what
// fails for a run is printed with the name of its task.
func (c *leftoverCleanup) cleanUp(notePath string) error {
	file, err := os.OpenFile(notePath, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	note := &runNote{file: file}
	defer func() { _ = note.close() }()
	content, err := io.ReadAll(file)
	if err != nil {
		return err
	}
	run, named := parseNote(content)
	inUse, err := noteInUse(file)
	if err != nil {
		return err
	}
	if c.isGivenUp() {
		return nil
	}
	if !named {
		if inUse {
			return errors.New("a run still goes on, but the note does not say which one; it is left alone")
		}
		if err := note.remove(); err != nil {
			return fmt.Errorf("it names no run and cannot be removed: %w", err)
		}
		return errors.New("it named no run and was removed")
	}

	label := fmt.Sprintf("the run of %s, left by an earlier metis-automation,", run.Start.Local().Format(timeLayout))
	ended := false
	if inUse {
		if ended, err = c.endLeftRun(run, file); err != nil {
			c.print(fmt.Sprintf("%s: warning: %s may still go on and is left alone: %v", run.Task, label, err))
			return nil
		}
	}
	if ended {
		c.print(fmt.Sprintf("%s: %s was still going on and is ended now", run.Task, label))
	}
	if c.isGivenUp() {
		return nil
	}
	if c.recordCutOff(run, note) && !ended {
		c.print(fmt.Sprintf("%s: %s, %s had already ended", run.Task, ResultCutOff, label))
	}
	return nil
}

// parseNote returns the last line of a note that can be read. ok is false when
// none names a task.
func parseNote(content []byte) (last runningRun, ok bool) {
	for line := range bytes.Lines(content) {
		var run runningRun
		if json.Unmarshal(line, &run) == nil && run.Task != "" {
			last, ok = run, true
		}
	}
	return last, ok
}

// endLeftRun ends a run whose note is in use. Without an error no process of it is
// left, and ended is false when it ended by itself.
func (c *leftoverCleanup) endLeftRun(run runningRun, note *os.File) (ended bool, err error) {
	endErr := run.end(note.Name(), c.guardKill)
	for deadline := time.Now().Add(noteFreeLimit); ; time.Sleep(10 * time.Millisecond) {
		inUse, err := noteInUse(note)
		if err != nil {
			return false, errors.Join(endErr, err)
		}
		if !inUse {
			// Also after an error: DuckDB closes its files before it is gone, and
			// between the two nothing proves that it belongs to the run.
			return endErr == nil, nil
		}
		if time.Now().Before(deadline) {
			continue
		}
		if endErr != nil {
			return false, endErr
		}
		return false, fmt.Errorf("no process is left in its group %d, but one outside the group still has the note open", run.Group)
	}
}

// recordCutOff writes a run that has ended into the history and then removes its
// note. It reports whether there is a new entry.
func (c *leftoverCleanup) recordCutOff(run runningRun, note *runNote) bool {
	if c.historyErr != nil {
		// The run may be in there already.
		c.print(notInHistory(run.Task, c.historyErr))
		return false
	}
	if c.isRecorded(run) {
		if err := note.remove(); err != nil {
			c.print(fmt.Sprintf("%s: warning: note of a run that is in the history: %v", run.Task, err))
		}
		return false
	}
	entry := HistoryEntry{
		Task: run.Task, Planned: run.Planned, Start: run.Start,
		// The real end of a run that ended alone is not known. With the time at
		// which it was found, its log is kept long enough for somebody to see it.
		End:     time.Now(),
		Attempt: run.Attempt, Result: ResultCutOff,
	}
	if err := c.record(recordedRun{entry: entry, runID: run.runID(), note: note}); err != nil {
		c.print(notInHistory(run.Task, err))
		return false
	}
	return true
}

// isRecorded reports whether the run was in the history before the cleanup: the
// earlier process ended between the entry and the removal of the note.
func (c *leftoverCleanup) isRecorded(run runningRun) bool {
	return slices.ContainsFunc(c.history, func(entry HistoryEntry) bool {
		if entry.Task != run.Task || entry.Attempt != run.Attempt || !entry.Planned.Equal(run.Planned) {
			return false
		}
		// A daily task has the same planned time twice when the clock was set back
		// over it. The start is then about the same too, but not the log: metis run
		// gives no name twice while the first log exists. Without both logs nothing
		// tells the runs apart, and a missing entry is better than a second one.
		return entry.Log == "" || run.Log == "" || entry.Log == run.Log
	})
}

// runID returns the id in the name of the log, or "" when no log was noted.
func (r runningRun) runID() string {
	if r.Log == "" {
		return ""
	}
	return strings.TrimSuffix(path.Base(r.Log), ".log")
}
