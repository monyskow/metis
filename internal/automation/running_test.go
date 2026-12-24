package automation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/monyskow/metis/internal/metisrun"
)

const standInRunID = "run-20260110-120001"

// TestMain lets the test binary also play metis ("run ...", as metisrun starts
// it) and metis-automation.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "run":
			fmt.Printf("12:00:01 metis: run %s in /srv/etl/shop\n", standInRunID)
			time.Sleep(time.Minute)
			os.Exit(0)
		case "stand-in-automation":
			runStandIns(context.Background(), os.Args[2])
			os.Exit(0)
		}
	}
	os.Exit(m.Run())
}

// runStandIns runs one task of the workspace with the stand-in for metis.
func runStandIns(ctx context.Context, workspaceDir string) {
	task := Task{Name: "load", Scripts: []string{"scripts/10_load.sql"}, Every: time.Second, Timeout: time.Minute}
	RunWorkspace(ctx, os.Args[0], Workspace{Name: "shop", Path: workspaceDir}, []Task{task}, os.Stdout)
}

// checkNotes checks how many notes there are and returns their paths.
func checkNotes(t *testing.T, workspaceDir string, want int) []string {
	t.Helper()
	notes := listNotes(t, workspaceDir)
	if len(notes) != want {
		t.Fatalf("notes %q, want %d", notes, want)
	}
	return notes
}

func listNotes(t *testing.T, workspaceDir string) []string {
	t.Helper()
	notes, err := filepath.Glob(filepath.Join(workspaceDir, StateDir, runningDir, "*"))
	if err != nil {
		t.Fatal(err)
	}
	return notes
}

// readNote returns the last line of a note that can be read, or an empty run.
func readNote(t *testing.T, path string) runningRun {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var last runningRun
	for line := range bytes.Lines(content) {
		var run runningRun
		if json.Unmarshal(line, &run) == nil {
			last = run
		}
	}
	return last
}

func waitUntil(t *testing.T, what string, reached func() bool) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if reached() {
			return
		}
	}
	t.Fatalf("no %s within 30 seconds", what)
}

// waitForFullNote waits until the only note besides those in others has all
// that is known about a running run, and returns its path and content.
func waitForFullNote(t *testing.T, workspaceDir string, others ...string) (path string, run runningRun) {
	t.Helper()
	waitUntil(t, "note with a log", func() bool {
		for _, note := range listNotes(t, workspaceDir) {
			if len(others) == 0 || note != others[0] {
				path, run = note, readNote(t, note)
			}
		}
		return run.Log != "" && (run.LeaderStart != "" || runtime.GOOS == "windows")
	})
	return path, run
}

func isLocked(t *testing.T, path string) bool {
	t.Helper()
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	return lockFile(file) != nil
}

func killProcess(pid int) error {
	process, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return process.Kill()
}

// After a kill of metis-automation the note is still there. On macOS and Linux
// it tells that the run goes on, which processes it has, and when it is over.
func TestNoteAfterKill(t *testing.T) {
	dir := t.TempDir()
	automation := exec.Command(os.Args[0], "stand-in-automation", dir)
	if err := automation.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = automation.Process.Kill() })
	path, before := waitForFullNote(t, dir)
	if before.Group != 0 {
		t.Cleanup(func() { _ = killProcess(before.Group) })
	}
	if err := automation.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = automation.Wait()

	run := readNote(t, checkNotes(t, dir, 1)[0])
	if run != before {
		t.Errorf("note %+v, before the kill %+v", run, before)
	}
	if run.Task != "load" || run.Attempt != 1 || run.Log != "logs/"+standInRunID+".log" {
		t.Errorf("note %+v, want the first attempt of load with its log", run)
	}
	if run.Planned.IsZero() || run.Start.Before(run.Planned) {
		t.Errorf("planned %s and start %s do not fit", run.Planned, run.Start)
	}
	if runtime.GOOS == "windows" {
		if run.Group != 0 || run.LeaderStart != "" {
			t.Errorf("group %d, start %q, want none on Windows", run.Group, run.LeaderStart)
		}
		return
	}
	var now runningRun
	if err := now.addGroup(run.Group); err != nil || now.LeaderStart != run.LeaderStart {
		t.Errorf("the leader of group %d started at %q, %v; noted is %q", run.Group, now.LeaderStart, err, run.LeaderStart)
	}
	if !isLocked(t, path) {
		t.Error("the note is not locked while the run goes on")
	}
	if err := killProcess(run.Group); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "free note after the end of the run", func() bool { return !isLocked(t, path) })
}

// The note goes away when the run is in the history. One that an earlier
// process left stays as it is.
func TestNoteOfEndedRun(t *testing.T) {
	dir := t.TempDir()
	left, err := createNote(dir, runningRun{Task: "load", Attempt: 3}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := left.close(); err != nil {
		t.Fatal(err)
	}

	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		runStandIns(ctx, dir)
	}()
	waitForFullNote(t, dir, left.file.Name())
	stop()
	<-ended

	if note := checkNotes(t, dir, 1)[0]; note != left.file.Name() || readNote(t, note).Attempt != 3 {
		t.Errorf("note %s: %+v, want the one of the earlier process", note, readNote(t, note))
	}
	entries, err := ReadHistory(dir)
	if err != nil || len(entries) != 1 || entries[0].Result != metisrun.StateStopped {
		t.Errorf("history %+v, %v, want one stopped run", entries, err)
	}
}

// Whatever was cut off, the next line has all that is known. An update that
// comes after the end of the run changes nothing.
func TestNoteCutWrite(t *testing.T) {
	want := runningRun{Task: "load \"żółw\"\n", Planned: time.Now().UTC().Round(0), Attempt: 1}
	for name, cut := range map[string]string{"nothing": "", "a line": `{"task":"other"`, "zeros": "\x00\x00\x00"} {
		t.Run(name, func(t *testing.T) {
			note, err := createNote(t.TempDir(), want, func(err error) { t.Error(err) })
			if err != nil {
				t.Fatal(err)
			}
			if _, err := note.file.WriteString(cut); err != nil {
				t.Fatal(err)
			}
			if got := readNote(t, note.file.Name()); got != want {
				t.Errorf("after the cut write: %+v, want %+v", got, want)
			}
			note.named(standInRunID)
			withLog := want
			withLog.Log = "logs/" + standInRunID + ".log"
			waitUntil(t, "note with a log", func() bool { return readNote(t, note.file.Name()) == withLog })
			if err := note.remove(); err != nil {
				t.Fatal(err)
			}
			note.named("too-late")
			// Any error of the late update fails the test through warn.
			time.Sleep(50 * time.Millisecond)
			if _, err := os.Stat(note.file.Name()); !os.IsNotExist(err) {
				t.Errorf("the removed note is there: %v", err)
			}
		})
	}
}

// Without its entry in the history a run keeps its note, but not the lock.
func TestNoteWithoutHistoryEntry(t *testing.T) {
	dir := t.TempDir()
	note, err := createNote(dir, runningRun{Task: "load"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !isLocked(t, note.file.Name()) && runtime.GOOS != "windows" {
		t.Error("the note of a running run is not locked")
	}
	historyFile := historyPath(dir)
	if err := os.Mkdir(historyFile, 0o755); err != nil {
		t.Fatal(err)
	}
	keeper := newNoteKeeper(nil)
	run := recordedRun{entry: HistoryEntry{Task: "load"}, note: note}
	if err := keeper.recordRun(dir, run); err == nil {
		t.Error("no error for a history that is a folder")
	}
	if path := checkNotes(t, dir, 1)[0]; isLocked(t, path) {
		t.Error("the note of an ended run is locked")
	}
}

// A note that is locked but could not be filled is used all the same.
func TestNoteNotFilled(t *testing.T) {
	note := &runNote{}
	keeper := newNoteKeeper(func(runningRun, func(error)) (*runNote, error) { return note, errors.New("disk full") })
	if got := keeper.begin(runningRun{Task: "load"}); got != note || !note.warned {
		t.Errorf("begin returned %+v, want the note, with its one warning given", got)
	}
	if want, got := "load: warning: note of the running run: disk full", <-keeper.warnings; got != want {
		t.Errorf("warning %q, want %q", got, want)
	}
}
