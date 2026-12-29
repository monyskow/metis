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
	"time"

	"github.com/monyskow/metis/internal/metisrun"
)

// ResultCutOff is the result in the history of a run that metis-automation could
// not finish, because it was killed or the server went down. How the run itself
// ended is not known. metisrun.Run never returns it.
const ResultCutOff metisrun.State = "cut off"

// noteFreeLimit bounds the wait for the lock of a note after its process group
// is gone. Only a process that left the group can still hold it then.
const noteFreeLimit = 2 * time.Second

// leftoverCleanup deals with the runs that an earlier metis-automation left.
type leftoverCleanup struct {
	workspaceDir string
	notes        *noteKeeper
	print        func(text string)
	// history is what was in the history before the cleanup.
	history    []HistoryEntry
	historyErr error
}

// cleanUpLeftovers ends the runs that an earlier metis-automation left, records
// each of them in the history and removes its note. Whatever fails is a warning,
// and the note then stays for the next start. The caller holds the WorkspaceLock,
// so every note is of an earlier process, and nothing else writes the history.
func cleanUpLeftovers(ctx context.Context, workspaceDir string, notes *noteKeeper, print func(text string)) {
	paths, err := listLeftNotes(workspaceDir)
	if err != nil {
		print(fmt.Sprintf("warning: runs of an earlier metis-automation are not looked for: %v", err))
		return
	}
	if len(paths) == 0 {
		return
	}
	cleanup := &leftoverCleanup{workspaceDir: workspaceDir, notes: notes, print: print}
	cleanup.history, cleanup.historyErr = ReadHistory(workspaceDir)
	for _, notePath := range paths {
		if ctx.Err() != nil {
			return
		}
		if err := cleanup.cleanUp(notePath); err != nil {
			print(fmt.Sprintf("warning: note %s of an earlier metis-automation: %v", filepath.Base(notePath), err))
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
	if inUse {
		if err := endLeftRun(run, file); err != nil {
			c.print(fmt.Sprintf("%s: warning: %s may still go on and is left alone: %v", run.Task, label, err))
			return nil
		}
		c.print(fmt.Sprintf("%s: %s was still going on and is ended now", run.Task, label))
	}
	if c.record(run, note) && !inUse {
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

// endLeftRun ends a run whose note is in use, and returns nil when no process of
// it is left.
func endLeftRun(run runningRun, note *os.File) error {
	if err := run.end(note.Name()); err != nil {
		return err
	}
	for deadline := time.Now().Add(noteFreeLimit); ; time.Sleep(10 * time.Millisecond) {
		inUse, err := noteInUse(note)
		if err != nil || !inUse {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("no process is left in its group %d, but one outside the group still has the note open", run.Group)
		}
	}
}

// record writes a run that has ended into the history and then removes its note.
// It reports whether there is a new entry.
func (c *leftoverCleanup) record(run runningRun, note *runNote) bool {
	if c.historyErr != nil {
		// The run may be in there already.
		c.print(notInHistory(run.Task, c.historyErr))
		return false
	}
	if c.isRecorded(run) {
		if err := note.remove(); err != nil {
			c.notes.warn(run.Task, err)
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
	if err := c.notes.recordRun(c.workspaceDir, recordedRun{entry: entry, runID: run.runID(), note: note}); err != nil {
		c.print(notInHistory(run.Task, err))
		return false
	}
	return true
}

// isRecorded reports whether the run was in the history before the cleanup: the
// earlier process ended between the entry and the removal of the note. The start
// is not compared, because the entry of a finished run has a slightly later one.
func (c *leftoverCleanup) isRecorded(run runningRun) bool {
	return slices.ContainsFunc(c.history, func(entry HistoryEntry) bool {
		return entry.Task == run.Task && entry.Attempt == run.Attempt && entry.Planned.Equal(run.Planned)
	})
}

// runID returns the id in the name of the log, or "" when no log was noted.
func (r runningRun) runID() string {
	if r.Log == "" {
		return ""
	}
	return strings.TrimSuffix(path.Base(r.Log), ".log")
}
