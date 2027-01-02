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
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/monyskow/metis/internal/metisrun"
	"github.com/monyskow/metis/internal/workspace"
)

const (
	// deletionInterval is the time between two deletions. Each one reads the
	// whole history.
	deletionInterval = time.Hour

	// deletionLimit bounds the wait for a disk that hangs at a stop.
	deletionLimit = 2 * time.Second

	// newHistoryFile is the next history file until it is complete. One left by
	// a crash is overwritten.
	newHistoryFile = HistoryFile + ".new"
)

// runFile matches the names that metis run gives to a log and a report.
var runFile = regexp.MustCompile(`^run-\d{8}-\d{6}(-\d+)?\.(log|json)$`)

// logDeletion deletes the old runs of a workspace from a goroutine of its own:
// their logs, reports and history entries. It deletes only files that the
// history names, so those of a metis run started by a person stay.
type logDeletion struct {
	ws  Workspace
	now func() time.Time
	// historyLock is held for each change of the history file. An append without
	// it could go into the file that is just being replaced.
	historyLock sync.Mutex
	warnings    chan string
	done        chan struct{} // closed when the goroutine has ended
}

func newLogDeletion(ws Workspace, now func() time.Time) *logDeletion {
	return &logDeletion{ws: ws, now: now, warnings: make(chan string), done: make(chan struct{})}
}

// start deletes the old runs now and then every deletionInterval, until ctx is
// cancelled.
func (d *logDeletion) start(ctx context.Context) {
	go func() {
		defer close(d.done)
		for ctx.Err() == nil {
			if err := d.deleteOld(ctx); err != nil {
				select {
				case d.warnings <- fmt.Sprintf("warning: old logs not deleted, next try in %s: %v", deletionInterval, err):
				case <-ctx.Done():
				}
			}
			select {
			case <-time.After(deletionInterval):
			case <-ctx.Done():
			}
		}
	}()
}

// wait returns when the goroutine has ended after a stop, but not later than
// deletionLimit.
func (d *logDeletion) wait() {
	select {
	case <-d.done:
	case <-time.After(deletionLimit):
	}
}

// deleteOld deletes the files of all old runs and then their history entries. An
// entry stays when one of its files does, so that the next call tries it again.
// After ctx is cancelled the history stays as it is: a file that is already gone
// does not disturb the next call.
func (d *logDeletion) deleteOld(ctx context.Context) error {
	history, err := os.ReadFile(d.statePath(HistoryFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	// The last line can be a part of an entry that is just being written. It
	// cannot be read, so it stays, and replaceHistory copies the rest of it.
	kept, deleteErr := d.deleteFilesOfOld(ctx, history)
	if ctx.Err() != nil || len(kept) == len(history) {
		return deleteErr
	}
	if err := d.replaceHistory(kept, int64(len(history))); err != nil {
		return errors.Join(deleteErr, fmt.Errorf("remove the entries from the history: %w", err))
	}
	return deleteErr
}

// deleteFilesOfOld returns the lines of the history that stay. The error stands
// for all runs that could not be deleted, because there can be thousands.
func (d *logDeletion) deleteFilesOfOld(ctx context.Context, history []byte) (kept []byte, err error) {
	logs, err := openLogs(d.ws.Path)
	if err != nil {
		return history, err
	}
	defer func() { _ = logs.Close() }()

	now := d.now()
	failed := 0
	var firstErr error
	for line := range bytes.Lines(history) {
		if ctx.Err() != nil {
			break
		}
		if entry, ok := parseEnded(line); ok && d.isOld(entry, now) {
			err := deleteFiles(logs, entry)
			if err == nil {
				continue
			}
			failed++
			if firstErr == nil {
				firstErr = err
			}
		}
		kept = append(kept, line...)
	}
	if failed > 0 {
		return kept, fmt.Errorf("%d run(s), the first one: %w", failed, firstErr)
	}
	return kept, nil
}

// openLogs opens the folder in which metis run writes logs and reports. It makes
// the folder when it is missing, as metis run does. So an error remains only for
// one that is out of reach, for example a link to a disk that is not mounted:
// the files in it are not gone.
func openLogs(workspaceDir string) (*os.Root, error) {
	dir := filepath.Join(workspaceDir, workspace.LogsDir)
	if err := os.Mkdir(dir, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	return os.OpenRoot(dir)
}

// parseEnded reads a line of the history. ok is false when it does not say when
// a run ended: a line that was cut off or damaged. Nobody knows how old it is.
func parseEnded(line []byte) (entry HistoryEntry, ok bool) {
	err := json.Unmarshal(line, &entry)
	return entry, err == nil && !entry.End.IsZero()
}

// isOld reports whether the run ended longer ago than its logs are kept. An end
// in the future, from a time when the clock was wrong, is not old.
func (d *logDeletion) isOld(entry HistoryEntry, now time.Time) bool {
	keep := d.ws.KeepOtherLogs
	if entry.Result == metisrun.StateOK {
		keep = d.ws.KeepSuccessfulLogs
	}
	return keep > 0 && now.Sub(entry.End) > keep
}

// deleteFiles deletes the report and the log of a run. A file that is gone
// already is no error.
func deleteFiles(logs *os.Root, entry HistoryEntry) error {
	var names []string
	// The log goes last. As long as it exists, metis run gives its name to no
	// other run, so a later try cannot hit the files of another one.
	for _, file := range []string{entry.Report, entry.Log} {
		if file == "" {
			continue
		}
		name, inLogs := strings.CutPrefix(file, workspace.LogsDir+"/")
		if !inLogs || !runFile.MatchString(name) {
			return fmt.Errorf("%q in the history is not a log or report of metis run", file)
		}
		names = append(names, name)
	}
	for _, name := range names {
		if err := deleteFile(logs, name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%s/%s: %w", workspace.LogsDir, name, err)
		}
	}
	return nil
}

func deleteFile(logs *os.Root, name string) error {
	info, err := logs.Lstat(name)
	if err != nil {
		return err
	}
	// metis run makes neither links nor folders, and Remove would take both.
	if !info.Mode().IsRegular() {
		return errors.New("not a regular file")
	}
	return logs.Remove(name)
}

// replaceHistory puts kept in the place of the first size bytes of the history
// file. A crash leaves the old or the new file, both complete.
func (d *logDeletion) replaceHistory(kept []byte, size int64) error {
	newPath := d.statePath(newHistoryFile)
	file, err := os.OpenFile(newPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, err = file.Write(kept)
	if err == nil {
		// The large part is flushed before the lock, so that an ended run does
		// not wait for it.
		err = file.Sync()
	}
	if err == nil {
		d.historyLock.Lock()
		defer d.historyLock.Unlock()
		err = d.copyAppended(file, size)
	}
	// Windows does not rename an open file.
	if err = errors.Join(err, file.Close()); err == nil {
		err = renameStateFile(filepath.Join(d.ws.Path, StateDir), newHistoryFile, HistoryFile)
	}
	if err != nil {
		return errors.Join(err, os.Remove(newPath))
	}
	return nil
}

// renameStateFile puts the file newName in the place of the file name, both in
// stateDir. Somebody can just be reading the old one, see openHistory. On Windows only
// the rename of os.Root replaces an open file, os.Rename does not.
func renameStateFile(stateDir, newName, name string) error {
	dir, err := os.OpenRoot(stateDir)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.Rename(newName, name)
}

// copyAppended copies what was added to the history file after its first size
// bytes, and flushes it.
func (d *logDeletion) copyAppended(to *os.File, size int64) error {
	history, err := os.Open(d.statePath(HistoryFile))
	if err != nil {
		return err
	}
	defer func() { _ = history.Close() }()
	if _, err := history.Seek(size, io.SeekStart); err != nil {
		return err
	}
	if _, err := io.Copy(to, history); err != nil {
		return err
	}
	return to.Sync()
}

func (d *logDeletion) statePath(name string) string {
	return filepath.Join(d.ws.Path, StateDir, name)
}
