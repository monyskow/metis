package automation

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/monyskow/metis/internal/metisrun"
)

func historyPath(workspaceDir string) string {
	return filepath.Join(workspaceDir, StateDir, HistoryFile)
}

// testEntry is an entry with a text that JSON has to escape.
func testEntry(attempt int) HistoryEntry {
	planned := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	return HistoryEntry{
		Task: "load \"żółw\"\n", Planned: planned, Start: planned.Add(time.Second), End: planned.Add(time.Minute),
		Attempt: attempt, Result: metisrun.StateFailed, Log: "logs/run-20260110-120001.log",
	}
}

func checkAttempts(t *testing.T, workspaceDir string, want ...int) {
	t.Helper()
	entries, err := ReadHistory(workspaceDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != len(want) {
		t.Fatalf("%d entries, want %d: %+v", len(entries), len(want), entries)
	}
	for i, attempt := range want {
		if entries[i] != testEntry(attempt) {
			t.Errorf("entry %d is %+v, want %+v", i, entries[i], testEntry(attempt))
		}
	}
}

func appendEntry(t *testing.T, workspaceDir string, attempt int) {
	t.Helper()
	if err := appendHistory(workspaceDir, testEntry(attempt)); err != nil {
		t.Fatal(err)
	}
}

// Wherever a write is cut off, only its own entry is lost: not the ones before
// it, and not the ones that a restarted metis-automation adds.
func TestHistoryCutWrite(t *testing.T) {
	dir := t.TempDir()
	appendEntry(t, dir, 1)
	before, err := os.ReadFile(historyPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	appendEntry(t, dir, 2)
	whole, err := os.ReadFile(historyPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	// After a power cut a file can also have its new size, but zeros in it.
	zeros := append(bytes.Clone(before), make([]byte, 20)...)
	contents := [][]byte{zeros}
	for size := len(before) + 1; size < len(whole)-1; size++ {
		contents = append(contents, whole[:size])
	}
	for _, content := range contents {
		if err := os.WriteFile(historyPath(dir), content, 0o644); err != nil {
			t.Fatal(err)
		}
		checkAttempts(t, dir, 1)
		appendEntry(t, dir, 3)
		appendEntry(t, dir, 4)
		checkAttempts(t, dir, 1, 3, 4)
	}
}

func TestHistoryFolder(t *testing.T) {
	dir := t.TempDir()
	checkAttempts(t, dir)
	appendEntry(t, dir, 1)
	ignored, err := os.ReadFile(filepath.Join(dir, StateDir, ".gitignore"))
	if err != nil || string(ignored) != "*\n" {
		t.Errorf(".gitignore is %q, %v, want all files ignored", ignored, err)
	}

	gone := filepath.Join(dir, "gone")
	if err := appendHistory(gone, testEntry(1)); err == nil {
		t.Error("no error for a workspace that is gone")
	}
	if _, err := os.Stat(gone); !os.IsNotExist(err) {
		t.Errorf("the workspace that is gone was made again (%v)", err)
	}
}

func TestHistoryEntryAddFiles(t *testing.T) {
	const runID = "run-20260110-120001"
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "logs"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A run that was killed has a log and no report.
	if err := os.WriteFile(filepath.Join(dir, "logs", runID+".log"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for id, wantLog := range map[string]string{runID: "logs/" + runID + ".log", "": "", "run-20260110-120001-2": ""} {
		var entry HistoryEntry
		entry.addFiles(dir, id)
		if entry.Log != wantLog || entry.Report != "" {
			t.Errorf("run %q: log %q, report %q, want log %q and no report", id, entry.Log, entry.Report, wantLog)
		}
	}
}
