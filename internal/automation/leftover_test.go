package automation

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/monyskow/metis/internal/metisrun"
)

// leftNote writes the note of a run that has ended without metis-automation, and
// returns its path and the run.
func leftNote(t *testing.T, workspaceDir string, attempt int) (string, runningRun) {
	t.Helper()
	planned := time.Now().Add(-time.Hour)
	note, err := createNote(workspaceDir, runningRun{
		Task: "load", Planned: planned, Start: planned.Add(time.Second), Attempt: attempt, Log: "logs/" + standInRunID + ".log",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := note.close(); err != nil {
		t.Fatal(err)
	}
	return note.file.Name(), readNote(t, note.file.Name())
}

// cleanUp runs the cleanup alone and returns the lines it printed.
func cleanUp(t *testing.T, workspaceDir string) string {
	t.Helper()
	var lines strings.Builder
	keeper := newNoteKeeper(nil)
	record := func(run recordedRun) error { return keeper.recordRun(workspaceDir, run) }
	cleanUpLeftovers(t.Context(), workspaceDir, record, cleanupLimit, func(text string) { fmt.Fprintln(&lines, text) })
	select {
	case warning := <-keeper.warnings:
		t.Errorf("unexpected warning %q", warning)
	default:
	}
	return lines.String()
}

// checkResults compares the attempts and results in the history with want, each
// as "attempt result", and returns the entries.
func checkResults(t *testing.T, workspaceDir string, want ...string) []HistoryEntry {
	t.Helper()
	entries, err := ReadHistory(workspaceDir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, entry := range entries {
		got = append(got, fmt.Sprintf("%d %s", entry.Attempt, entry.Result))
	}
	if strings.Join(got, ", ") != strings.Join(want, ", ") {
		t.Fatalf("history %q, want %q", got, want)
	}
	return entries
}

// startLeftRun starts a stand-in for metis run and then lets change falsify what
// its note says. Only the stand-in has the note open, as
// after a kill of metis-automation. alive reports whether it is still running.
func startLeftRun(t *testing.T, workspaceDir string, change func(run *runningRun)) (notePath string, alive func() bool) {
	t.Helper()
	planned := time.Now()
	note, err := createNote(workspaceDir, runningRun{Task: "load", Planned: planned, Start: planned, Attempt: 7}, func(err error) { t.Error(err) })
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		output := &runOutput{named: note.named}
		_, _ = metisrun.Run(ctx, metisrun.Options{
			Metis: os.Args[0], Workspace: workspaceDir, Scripts: []string{"scripts/10_load.sql"},
			Output: output, Inherit: note.inherited(), Started: note.started,
		})
	}()
	t.Cleanup(func() {
		stop()
		<-ended
	})
	path, run := waitForFullNote(t, workspaceDir)
	if err := note.close(); err != nil {
		t.Fatal(err)
	}
	change(&run)
	changed := &runNote{run: run}
	if changed.file, err = os.OpenFile(path, os.O_RDWR|os.O_APPEND, 0); err != nil {
		t.Fatal(err)
	}
	if err := changed.write(); err != nil {
		t.Fatal(err)
	}
	if err := changed.close(); err != nil {
		t.Fatal(err)
	}
	return path, func() bool {
		select {
		case <-ended:
			return false
		default:
			return true
		}
	}
}

func skipWithoutLeftRuns(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("on Windows no run outlives metis-automation")
	}
}

// A restart after a kill of metis-automation ends the run that goes on, before
// its own first task, and records it. On Windows it is only recorded.
func TestRestartAfterKill(t *testing.T) {
	dir := t.TempDir()
	log := "logs/" + standInRunID + ".log"
	writeFile(t, filepath.Join(dir, filepath.FromSlash(log)), "log")
	killed := exec.Command(os.Args[0], "stand-in-automation", dir)
	if err := killed.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = killed.Process.Kill() })
	notePath, left := waitForFullNote(t, dir)
	goesOn := watchLeftRun(t, notePath)
	t.Cleanup(func() {
		// Once the run has ended its number can belong to another process.
		if left.Group != 0 && goesOn() {
			_ = killProcess(left.Group)
		}
	})
	if err := killed.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = killed.Wait()
	if runtime.GOOS != "windows" && !goesOn() {
		t.Fatal("the run ended with metis-automation, so the test shows nothing")
	}

	var out safeBuffer
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		runStandIns(ctx, dir, &out)
	}()
	next, _ := waitForFullNote(t, dir, notePath)
	if _, err := os.Stat(notePath); !os.IsNotExist(err) {
		t.Errorf("the note is still there while the next task runs: %v", err)
	}
	if goesOn() {
		t.Error("the run is still going on while the next task runs")
	}
	stop()
	<-ended
	if _, err := os.Stat(next); !os.IsNotExist(err) {
		t.Errorf("the note of the next run is still there: %v", err)
	}

	want := "was still going on and is ended now"
	if runtime.GOOS == "windows" {
		want = "had already ended"
	}
	output := out.take()
	line, start := strings.Index(output, want), strings.Index(output, "load: started")
	if line < 0 || start < line || strings.Count(output, "left by an earlier") != 1 {
		t.Errorf("output, want one line with %q before the first start:\n%s", want, output)
	}
	entry := checkResults(t, dir, "1 cut off", "1 stopped")[0]
	if entry.Task != "load" || !entry.Planned.Equal(left.Planned) || !entry.Start.Equal(left.Start) || !entry.End.After(entry.Start) || entry.Log != log || entry.Report != "" {
		t.Errorf("entry %+v does not fit the note %+v", entry, left)
	}
}

// watchLeftRun returns a function that reports whether a process of the run still
// has the note open. It works after the note is removed too, and unlike a look at
// the process ids it is not misled by a zombie that nobody reaps in a container.
func watchLeftRun(t *testing.T, notePath string) (goesOn func() bool) {
	t.Helper()
	if runtime.GOOS == "windows" {
		// Windows does not remove a note that is open here.
		return func() bool { return false }
	}
	file, err := os.OpenFile(notePath, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = file.Close() })
	return func() bool { return lockFile(file) != nil }
}

// A crash between the entry and the removal of the note leaves both. The next
// start must not add a second entry, whoever wrote the first one.
func TestCutOffOnce(t *testing.T) {
	t.Run("entry of the cleanup", func(t *testing.T) {
		dir := t.TempDir()
		path, _ := leftNote(t, dir, 2)
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := cleanUp(t, dir); !strings.HasPrefix(got, "load: cut off, the run of ") || strings.Count(got, "\n") != 1 {
			t.Errorf("output %q, want one line about the run", got)
		}
		checkResults(t, dir, "2 cut off")
		checkNotes(t, dir, 0)

		writeFile(t, path, string(content))
		if got := cleanUp(t, dir); got != "" {
			t.Errorf("output %q, want nothing about a run that is recorded", got)
		}
		checkResults(t, dir, "2 cut off")
		checkNotes(t, dir, 0)
	})
	t.Run("entry of the finished run", func(t *testing.T) {
		dir := t.TempDir()
		_, run := leftNote(t, dir, 1)
		// Its other attempt is a run of its own.
		leftNote(t, dir, 2)
		entry := HistoryEntry{
			Task: run.Task, Planned: run.Planned.UTC(), Start: run.Start.Add(time.Millisecond), End: time.Now(),
			Attempt: run.Attempt, Result: metisrun.StateOK,
		}
		if err := appendHistory(dir, entry); err != nil {
			t.Fatal(err)
		}
		cleanUp(t, dir)
		checkResults(t, dir, "1 ok", "2 cut off")
		checkNotes(t, dir, 0)
	})
}

// The note is the only trace of the run until its entry is written.
func TestCutOffNotWritten(t *testing.T) {
	dir := t.TempDir()
	leftNote(t, dir, 1)
	if err := os.Mkdir(historyPath(dir), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := cleanUp(t, dir); !strings.HasPrefix(got, "load: warning: run is missing in the history: ") {
		t.Errorf("output %q, want a warning", got)
	}
	checkNotes(t, dir, 1)

	if err := os.Remove(historyPath(dir)); err != nil {
		t.Fatal(err)
	}
	cleanUp(t, dir)
	checkResults(t, dir, "1 cut off")
	checkNotes(t, dir, 0)
}

// A run that may be another program, or that does not end, is a warning. Its
// processes and its note are left alone, and the tasks start.
func TestLeftRunNotEnded(t *testing.T) {
	skipWithoutLeftRuns(t)
	// A process that has ended, so its group is gone.
	gone := exec.Command(os.Args[0], "-test.run=^$")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	tests := map[string]struct {
		change func(run *runningRun)
		want   string
	}{
		"another leader":       {func(run *runningRun) { run.LeaderStart += "0" }, "not proven to be the noted run"},
		"no group noted":       {func(run *runningRun) { run.Group, run.LeaderStart = 0, "" }, "not proven to be the noted run"},
		"process left a group": {func(run *runningRun) { run.Group = gone.Process.Pid }, "one outside the group still has the note open"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			notePath, alive := startLeftRun(t, dir, test.change)
			before := readNote(t, notePath)

			var out safeBuffer
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			ended := make(chan struct{})
			go func() {
				defer close(ended)
				runStandIns(ctx, dir, &out)
			}()
			waitForFullNote(t, dir, notePath)
			stop()
			<-ended

			output := out.take()
			warning, start := strings.Index(output, "load: warning: the run of "), strings.Index(output, "load: started")
			if warning < 0 || start < warning || !strings.Contains(output, test.want) {
				t.Errorf("output, want a warning with %q before the first start:\n%s", test.want, output)
			}
			if !alive() {
				t.Error("the run was ended")
			}
			if note := checkNotes(t, dir, 1)[0]; note != notePath || readNote(t, note) != before {
				t.Errorf("note %s: %+v, want it unchanged: %+v", note, readNote(t, note), before)
			}
			checkResults(t, dir, "1 stopped")
		})
	}
}

// A note that names no run is removed, unless a run still has it open. Files
// that are no notes stay.
func TestLeftNoteWithoutRun(t *testing.T) {
	dir := t.TempDir()
	running := filepath.Join(dir, StateDir, runningDir)
	writeFile(t, filepath.Join(running, "20260110-120000-1.jsonl"), "")
	writeFile(t, filepath.Join(running, "20260110-120000-2.jsonl"), `{"task":"lo`)
	writeFile(t, filepath.Join(running, "other.txt"), "")
	got := cleanUp(t, dir)
	if strings.Count(got, "it named no run and was removed\n") != 2 || strings.Count(got, "\n") != 2 {
		t.Errorf("output %q, want a warning for each of the two notes", got)
	}
	if note := checkNotes(t, dir, 1)[0]; filepath.Base(note) != "other.txt" {
		t.Errorf("%s is left, want other.txt", note)
	}
	checkResults(t, dir)

	if runtime.GOOS == "windows" {
		return
	}
	held := filepath.Join(running, "20260110-120000-3.jsonl")
	writeFile(t, held, "")
	file, err := os.OpenFile(held, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	if err := lockFile(file); err != nil {
		t.Fatal(err)
	}
	if got := cleanUp(t, dir); !strings.Contains(got, "it is left alone") {
		t.Errorf("output %q, want a warning that the note is left alone", got)
	}
	checkNotes(t, dir, 2)
}

// A run can end by itself while it cannot be proven any more: DuckDB closes its
// files before it is gone. It is not left for the next start then.
func TestLeftRunEndsDuringCleanup(t *testing.T) {
	skipWithoutLeftRuns(t)
	dir := t.TempDir()
	path, _ := leftNote(t, dir, 1) // without a group, so it is never proven
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := lockFile(file); err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(noteFreeLimit/4, func() { _ = file.Close() })
	if got := cleanUp(t, dir); !strings.HasPrefix(got, "load: cut off, the run of ") || strings.Count(got, "\n") != 1 {
		t.Errorf("output %q, want one line about a run that ended by itself", got)
	}
	checkResults(t, dir, "1 cut off")
	checkNotes(t, dir, 0)
}

// After the clock was set back a daily task has the same planned time again. The
// log tells that the second run is another one.
func TestCutOffSamePlannedTime(t *testing.T) {
	dir := t.TempDir()
	path, run := leftNote(t, dir, 1)
	entry := HistoryEntry{
		Task: run.Task, Planned: run.Planned, Start: run.Start, End: time.Now(),
		Attempt: run.Attempt, Result: metisrun.StateOK, Log: run.Log,
	}
	if err := appendHistory(dir, entry); err != nil {
		t.Fatal(err)
	}
	second := run
	second.Log = "logs/" + standInRunID + "-2.log"
	writeFile(t, filepath.Join(dir, filepath.FromSlash(second.Log)), "log")
	line, err := json.Marshal(second)
	if err != nil {
		t.Fatal(err)
	}
	// The second time is the crash between the entry and the removal.
	for range 2 {
		writeFile(t, path, string(line)+"\n")
		cleanUp(t, dir)
		entries := checkResults(t, dir, "1 ok", "1 cut off")
		if entries[1].Log != second.Log {
			t.Errorf("log %q, want %q", entries[1].Log, second.Log)
		}
		checkNotes(t, dir, 0)
	}
}

// hangHistory makes every read of the history hang, as on a disk that does not
// answer, until release is called.
func hangHistory(t *testing.T, workspaceDir string) (release func()) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no named pipes in a folder")
	}
	// Opening a named pipe waits for the other side.
	if out, err := exec.Command("mkfifo", historyPath(workspaceDir)).CombinedOutput(); err != nil {
		t.Fatalf("mkfifo: %v: %s", err, out)
	}
	return func() {
		pipe, err := os.OpenFile(historyPath(workspaceDir), os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		// The reader has it open by then and sees the end of the file.
		time.Sleep(100 * time.Millisecond)
		_ = pipe.Close()
	}
}

// A disk that hangs holds neither the tasks nor a stop, and the cleanup does
// nothing more when the disk answers again.
func TestCleanupHangingDisk(t *testing.T) {
	tests := map[string]struct {
		stop  bool
		limit time.Duration
		want  string
	}{
		"limit": {false, 100 * time.Millisecond, "the disk did not answer within 100ms"},
		"stop":  {true, time.Hour, ""},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			leftNote(t, dir, 1)
			release := hangHistory(t, dir)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if test.stop {
				time.AfterFunc(100*time.Millisecond, cancel)
			}
			record := func(recordedRun) error {
				t.Error("a run was recorded after the end of the cleanup")
				return nil
			}
			var lines strings.Builder
			returned := make(chan struct{})
			go func() {
				defer close(returned)
				cleanUpLeftovers(ctx, dir, record, test.limit, func(text string) { lines.WriteString(text) })
			}()
			select {
			case <-returned:
			case <-time.After(10 * time.Second):
				t.Error("the cleanup still waits for the disk")
				release()
				<-returned
				return
			}
			if got := lines.String(); !strings.Contains(got, test.want) || (test.want == "") != (got == "") {
				t.Errorf("output %q, want %q", got, test.want)
			}
			release()
			// Long enough for the rest of the cleanup to show.
			time.Sleep(200 * time.Millisecond)
			checkNotes(t, dir, 1)
		})
	}
}

// A stop reaches RunWorkspace while the cleanup hangs on the disk.
func TestRunWorkspaceStopDuringCleanup(t *testing.T) {
	dir := t.TempDir()
	leftNote(t, dir, 1)
	release := hangHistory(t, dir)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	var out safeBuffer
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		runStandIns(ctx, dir, &out)
	}()
	time.Sleep(100 * time.Millisecond)
	stop()
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Error("the stop has no effect while the disk hangs")
	}
	release()
	<-ended
	if output := out.take(); strings.Contains(output, "load: started") {
		t.Errorf("a task started after the stop:\n%s", output)
	}
}

// A cleanup that nobody waits for any more must not signal a run, although it is
// proven, because the tasks have started.
func TestGivenUpCleanupKillsNothing(t *testing.T) {
	skipWithoutLeftRuns(t)
	dir := t.TempDir()
	notePath, alive := startLeftRun(t, dir, func(*runningRun) {})
	file, err := os.OpenFile(notePath, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	cleanup := newLeftoverCleanup(dir, nil)
	cleanup.giveUp()
	if ended, err := cleanup.endLeftRun(readNote(t, notePath), file); ended || err == nil {
		t.Errorf("ended %t, error %v, want an error", ended, err)
	}
	if !alive() {
		t.Error("the run was ended")
	}
}

// A cut off run and its log are kept as long as a failed one.
func TestDeleteOldCutOff(t *testing.T) {
	d := newDeletionTest(t)
	for _, result := range []metisrun.State{metisrun.StateFailed, ResultCutOff} {
		for age, days := range map[string]time.Duration{"1": 29, "2": 31} {
			d.addRun(fmt.Sprintf("run-20260110-12000%s-%d", age, len(result)), result, days*day)
		}
	}
	d.mustDelete()
	d.checkLogs("run-20260110-120001-6.json", "run-20260110-120001-6.log", "run-20260110-120001-7.json", "run-20260110-120001-7.log")
	checkResults(t, d.dir, "1 failed", "1 cut off")
}
