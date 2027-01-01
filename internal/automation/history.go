package automation

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"time"

	"github.com/monyskow/metis/internal/metisrun"
	"github.com/monyskow/metis/internal/workspace"
)

const (
	// StateDir is the folder in a workspace with the state of its tasks.
	StateDir = ".automation"

	// HistoryFile is the name of the run history in StateDir.
	HistoryFile = "history.jsonl"

	// historyBacklog is how many entries wait for a disk that is slow or hangs.
	historyBacklog = 1000

	// historyLimit bounds the wait for such a disk at a stop.
	historyLimit = 2 * time.Second
)

// HistoryEntry is one ended run of a task, a line of the history file.
type HistoryEntry struct {
	Task string `json:"task"`
	// Planned is the planned time of the run. A retry has the one of the
	// planned run that failed.
	Planned time.Time `json:"planned"`
	Start   time.Time `json:"start"`
	End     time.Time `json:"end"`
	// Attempt is 1 for a planned run and one more for each retry.
	Attempt int            `json:"attempt"`
	Result  metisrun.State `json:"result"`
	// Log and Report are relative to the workspace, with forward slashes.
	// They are empty when the run left no such file.
	Log    string `json:"log,omitempty"`
	Report string `json:"report,omitempty"`
}

// ReadHistory returns the ended runs of a workspace in the order in which they
// were written. A line that cannot be read is left out: a crash in the middle
// of a write leaves one. A workspace without a history has no entries.
func ReadHistory(workspaceDir string) ([]HistoryEntry, error) {
	file, err := openHistory(workspaceDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the run history: %w", err)
	}
	defer func() { _ = file.Close() }()
	content, err := io.ReadAll(file)
	if err != nil {
		return nil, fmt.Errorf("read the run history: %w", err)
	}
	var entries []HistoryEntry
	for line := range bytes.Lines(content) {
		var entry HistoryEntry
		if err := json.Unmarshal(line, &entry); err != nil {
			continue
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

// openHistory opens the history file for reading. A reader takes no lock, because
// its disk can hang, so replaceHistory must be able to replace the open file. On
// Windows that needs a file opened with FILE_SHARE_DELETE, which os.Root does and
// os.Open does not.
func openHistory(workspaceDir string) (*os.File, error) {
	stateDir, err := os.OpenRoot(filepath.Join(workspaceDir, StateDir))
	if err != nil {
		return nil, err
	}
	defer func() { _ = stateDir.Close() }()
	return stateDir.Open(HistoryFile)
}

// appendHistory adds an entry to the history file and returns when it is on the
// disk, so that a crash of the server cannot take it back.
func appendHistory(workspaceDir string, entry HistoryEntry) error {
	line, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	dir := filepath.Join(workspaceDir, StateDir)
	if err := makeStateDir(dir); err != nil {
		return err
	}
	file, err := os.OpenFile(filepath.Join(dir, HistoryFile), os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	return errors.Join(appendLine(file, line), file.Close())
}

// appendLine writes line and a line end. When the last write into the file was
// cut off, it starts a new line first, so that only the cut line is lost.
func appendLine(file *os.File, line []byte) error {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	text := append(line, '\n')
	if size := info.Size(); size > 0 {
		last := make([]byte, 1)
		if _, err := file.ReadAt(last, size-1); err != nil {
			return err
		}
		if last[0] != '\n' {
			text = append([]byte{'\n'}, text...)
		}
	}
	if _, err := file.Write(text); err != nil {
		return err
	}
	return file.Sync()
}

// makeStateDir makes the state folder, but not the workspace when that is gone.
// The folder gets a .gitignore of its own, because the one of the workspace
// does not have to know metis-automation.
func makeStateDir(dir string) error {
	if err := os.Mkdir(dir, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	ignoreFile := filepath.Join(dir, ".gitignore")
	// An empty one is left by a full disk.
	if info, err := os.Stat(ignoreFile); err == nil && info.Size() > 0 {
		return nil
	}
	return os.WriteFile(ignoreFile, []byte("*\n"), 0o644)
}

// addFiles sets the log and the report of the run with the given id, as far as
// they exist. The id is empty when metis run did not get as far as its log.
func (e *HistoryEntry) addFiles(workspaceDir, runID string) {
	if runID == "" {
		return
	}
	existing := func(name string) string {
		file := path.Join(workspace.LogsDir, name)
		if _, err := os.Stat(filepath.Join(workspaceDir, filepath.FromSlash(file))); err != nil {
			return ""
		}
		return file
	}
	e.Log = existing(runID + ".log")
	e.Report = existing(runID + ".json")
}

// historyWriter writes the history from a goroutine of its own, so that a slow
// or full disk never holds the tasks. Its methods belong to one goroutine, the
// scheduler, which also has to print what comes from warnings.
type historyWriter struct {
	backlog  chan recordedRun
	warnings chan string // closed when the backlog is closed and written
}

// recordedRun is an ended run on its way into the history. The files of the run
// are not in the entry yet, because looking for them needs the disk.
type recordedRun struct {
	entry HistoryEntry
	runID string
	note  *runNote
}

// newHistoryWriter starts the goroutine, which calls write for each run.
func newHistoryWriter(write func(run recordedRun) error) *historyWriter {
	w := &historyWriter{backlog: make(chan recordedRun, historyBacklog), warnings: make(chan string)}
	go func() {
		defer close(w.warnings)
		for run := range w.backlog {
			if err := write(run); err != nil {
				w.warnings <- notInHistory(run.entry.Task, err)
			}
		}
	}()
	return w
}

// add hands over an ended run. It never waits: the error says that too many
// runs wait already.
func (w *historyWriter) add(run recordedRun) error {
	select {
	case w.backlog <- run:
		return nil
	default:
		return fmt.Errorf("%d runs wait for the disk", historyBacklog)
	}
}

// close waits until the backlog is written, but not longer than historyLimit,
// and passes the last warnings on to warn.
func (w *historyWriter) close(warn func(text string)) {
	close(w.backlog)
	limit := time.After(historyLimit)
	for {
		select {
		case text, open := <-w.warnings:
			if !open {
				return
			}
			warn(text)
		case <-limit:
			warn("warning: the last runs may be missing in the history, the disk does not answer")
			return
		}
	}
}

func notInHistory(task string, err error) string {
	return fmt.Sprintf("%s: warning: run is missing in the history: %v", task, err)
}
