package automation

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/monyskow/metis/internal/metisrun"
)

const day = 24 * time.Hour

// deletionTest is a workspace whose clock shows noon of 2026-03-10.
type deletionTest struct {
	*logDeletion
	t   *testing.T
	dir string
}

func newDeletionTest(t *testing.T) *deletionTest {
	t.Helper()
	dir := t.TempDir()
	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	ws := Workspace{Name: "shop", Path: dir, KeepSuccessfulLogs: day, KeepOtherLogs: 30 * day}
	return &deletionTest{newLogDeletion(ws, func() time.Time { return now }), t, dir}
}

// addRun adds a run that ended so long ago to the history, with both files.
func (d *deletionTest) addRun(runID string, result metisrun.State, age time.Duration) {
	d.t.Helper()
	writeFile(d.t, d.path("logs/"+runID+".log"), "log")
	writeFile(d.t, d.path("logs/"+runID+".json"), "{}")
	d.addEntry("logs/"+runID+".log", "logs/"+runID+".json", result, age)
}

func (d *deletionTest) addEntry(log, report string, result metisrun.State, age time.Duration) {
	d.t.Helper()
	end := d.now().Add(-age)
	entry := HistoryEntry{Task: "load", Planned: end, Start: end, End: end, Attempt: 1, Result: result, Log: log, Report: report}
	if err := appendHistory(d.dir, entry); err != nil {
		d.t.Fatal(err)
	}
}

func (d *deletionTest) path(name string) string {
	return filepath.Join(d.dir, filepath.FromSlash(name))
}

func (d *deletionTest) read(name string) string {
	d.t.Helper()
	content, err := os.ReadFile(d.path(name))
	if err != nil {
		d.t.Fatal(err)
	}
	return string(content)
}

func (d *deletionTest) mustDelete() {
	d.t.Helper()
	if err := d.deleteOld(d.t.Context()); err != nil {
		d.t.Fatal(err)
	}
}

// checkLogs compares the names in logs/ with want.
func (d *deletionTest) checkLogs(want ...string) {
	d.t.Helper()
	entries, err := os.ReadDir(d.path("logs"))
	if err != nil {
		d.t.Fatal(err)
	}
	var got []string
	for _, entry := range entries {
		got = append(got, entry.Name())
	}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		d.t.Errorf("logs/ has %q, want %q", got, want)
	}
}

// checkHistory compares the logs that the entries name with want.
func (d *deletionTest) checkHistory(want ...string) {
	d.t.Helper()
	entries, err := ReadHistory(d.dir)
	if err != nil {
		d.t.Fatal(err)
	}
	var got []string
	for _, entry := range entries {
		got = append(got, entry.Log)
	}
	if !slices.Equal(got, want) {
		d.t.Errorf("the history has the logs %q, want %q", got, want)
	}
}

func TestDeleteOld(t *testing.T) {
	d := newDeletionTest(t)
	d.mustDelete() // there is no history yet

	d.addRun("run-20260309-105959", metisrun.StateOK, day+time.Minute)
	d.addRun("run-20260309-120001", metisrun.StateOK, day-time.Minute)
	d.addRun("run-20260309-105959-2", metisrun.StateFailed, day+time.Minute)
	d.addRun("run-20260309-105959-3", metisrun.StateTimedOut, day+time.Minute)
	d.addRun("run-20260208-110000", metisrun.StateFailed, 30*day+time.Minute)
	d.addRun("run-20260208-110001", metisrun.StateTimedOut, 30*day+time.Minute)
	d.addRun("run-20260208-110002", metisrun.StateStopped, 30*day+time.Minute)
	d.addRun("run-20990101-000000", metisrun.StateOK, -365*day)
	d.addEntry("logs/run-20260101-000000.log", "", metisrun.StateOK, 60*day) // its log is gone
	d.addEntry("", "", metisrun.StateFailed, 60*day)                         // metis run did not start
	// Of a run started by a person, as old as the others.
	writeFile(t, d.path("logs/run-20260208-110003.log"), "log")
	d.mustDelete()

	d.checkLogs(
		"run-20260309-120001.log", "run-20260309-120001.json",
		"run-20260309-105959-2.log", "run-20260309-105959-2.json",
		"run-20260309-105959-3.log", "run-20260309-105959-3.json",
		"run-20990101-000000.log", "run-20990101-000000.json",
		"run-20260208-110003.log",
	)
	d.checkHistory("logs/run-20260309-120001.log", "logs/run-20260309-105959-2.log",
		"logs/run-20260309-105959-3.log", "logs/run-20990101-000000.log")
}

// Lines that do not say when a run ended stay byte for byte, and the next entry
// after a cut line can still be read.
func TestDeleteOldBrokenLines(t *testing.T) {
	d := newDeletionTest(t)
	d.addRun("run-20260101-000000", metisrun.StateOK, 60*day)
	const broken = "{\"task\":\"load\",\"log\":\"logs/run-2026\n" +
		"{\"task\":\"load\",\"result\":\"ok\",\"log\":\"logs/run-20260102-000000.log\"}\n" +
		"null\n\x00\x00\x00\n"
	const cut = `{"task":"load","planned":"2026-`
	writeFile(t, d.path("logs/run-20260102-000000.log"), "log")
	writeFile(t, d.path(".automation/history.jsonl"), broken+d.read(".automation/history.jsonl")+cut)
	d.mustDelete()

	if got := d.read(".automation/history.jsonl"); got != broken+cut {
		t.Errorf("the history is %q, want %q", got, broken+cut)
	}
	d.checkLogs("run-20260102-000000.log")
	d.addRun("run-20260310-110000", metisrun.StateOK, time.Hour)
	d.checkHistory("logs/run-20260102-000000.log", "", "logs/run-20260310-110000.log")
}

// The history can be damaged or edited. Only what metis run writes is deleted.
func TestDeleteOldForeignPaths(t *testing.T) {
	const runID = "run-20260101-000000"
	outside := filepath.Join(t.TempDir(), runID+".log")
	paths := []string{
		filepath.ToSlash(outside), "../" + runID + ".log", "logs/../" + runID + ".log", "logs/sub/" + runID + ".log",
		`logs\` + runID + ".log", runID + ".log", "logs", "logs/", "logs/notes.txt", "logs/" + runID + ".log\n",
		"logs/" + runID, "logs//" + runID + ".log", "scripts/10_load.sql", ".automation/history.jsonl",
	}
	for _, path := range paths {
		t.Run(path, func(t *testing.T) {
			d := newDeletionTest(t)
			files := []string{runID + ".log", "logs/sub/" + runID + ".log", "logs/notes.txt", "scripts/10_load.sql", "logs/" + runID + ".json"}
			for _, file := range files {
				writeFile(t, d.path(file), "content")
			}
			writeFile(t, outside, "content")
			d.addEntry(path, "logs/"+runID+".json", metisrun.StateOK, 60*day)
			if err := d.deleteOld(t.Context()); err == nil {
				t.Error("no error")
			}
			for _, file := range files {
				d.read(file)
			}
			if _, err := os.Stat(outside); err != nil {
				t.Error(err)
			}
			d.checkHistory(path)
		})
	}
}

// A link is not followed and not removed, whatever it points to.
func TestDeleteOldLinks(t *testing.T) {
	d := newDeletionTest(t)
	const target, link = "logs/target.txt", "logs/run-20260101-000000.log"
	writeFile(t, d.path(target), "content")
	if err := os.Symlink(d.path(target), d.path(link)); err != nil {
		t.Skipf("no symbolic links: %v", err)
	}
	d.addEntry(link, "", metisrun.StateOK, 60*day)
	if err := d.deleteOld(t.Context()); err == nil {
		t.Error("no error for a link")
	}
	d.checkLogs("run-20260101-000000.log", "target.txt")

	// The logs are on a disk that is not mounted, so they are not gone.
	if err := os.RemoveAll(d.path("logs")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(d.path("unmounted"), d.path("logs")); err != nil {
		t.Fatal(err)
	}
	if err := d.deleteOld(t.Context()); err == nil {
		t.Error("no error for logs/ that is out of reach")
	}
	d.checkHistory(link)
}

// A file that cannot be deleted keeps its entry and does not stop the others.
// Its log stays too: it keeps metis run from giving the same name again.
func TestDeleteOldTriesAgain(t *testing.T) {
	d := newDeletionTest(t)
	const stuck, other = "run-20260101-000000", "run-20260101-000001"
	d.addRun(stuck, metisrun.StateOK, 60*day)
	d.addRun(other, metisrun.StateOK, 60*day)
	// No system deletes a folder as if it were a file.
	if err := os.Remove(d.path("logs/" + stuck + ".json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(d.path("logs/"+stuck+".json"), 0o755); err != nil {
		t.Fatal(err)
	}
	err := d.deleteOld(t.Context())
	if err == nil || !strings.Contains(err.Error(), "1 run(s), the first one: logs/"+stuck+".json: ") {
		t.Errorf("error %v, want one that names the report", err)
	}
	d.checkLogs(stuck+".json", stuck+".log")
	d.checkHistory("logs/" + stuck + ".log")

	if err := os.Remove(d.path("logs/" + stuck + ".json")); err != nil {
		t.Fatal(err)
	}
	d.mustDelete()
	d.checkLogs()
	d.checkHistory()
}

// When the new history cannot be written, the old one stays as it is and the
// next try succeeds although the files are gone. A file left by a crash does not
// get into the new history.
func TestDeleteOldHistoryNotWritten(t *testing.T) {
	d := newDeletionTest(t)
	d.addRun("run-20260101-000000", metisrun.StateOK, 60*day)
	d.addRun("run-20260310-110000", metisrun.StateOK, time.Hour)
	before := d.read(".automation/history.jsonl")
	writeFile(t, d.path(".automation/history.jsonl.new/file"), "")
	if err := d.deleteOld(t.Context()); err == nil {
		t.Error("no error")
	}
	if got := d.read(".automation/history.jsonl"); got != before {
		t.Errorf("the history is %q, want %q", got, before)
	}

	if err := os.RemoveAll(d.path(".automation/history.jsonl.new")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, d.path(".automation/history.jsonl.new"), strings.Repeat("left by a crash\n", 1000))
	d.mustDelete()
	if got, want := d.read(".automation/history.jsonl"), before[strings.Index(before, "\n")+1:]; got != want {
		t.Errorf("the history is %q, want %q", got, want)
	}
	if _, err := os.Stat(d.path(".automation/history.jsonl.new")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the new history file is still there (%v)", err)
	}
}

// Entries that are appended while the history is replaced are not lost.
func TestDeleteOldWhileAppending(t *testing.T) {
	d := newDeletionTest(t)
	const runs = 150
	done := make(chan error, 1)
	go func() {
		var err error
		for attempt := range runs {
			for _, age := range []time.Duration{60 * day, time.Hour} { // one that goes, one that stays
				entry := HistoryEntry{Task: "load", End: d.now().Add(-age), Attempt: attempt, Result: metisrun.StateOK}
				d.historyLock.Lock()
				err = errors.Join(err, appendHistory(d.dir, entry))
				d.historyLock.Unlock()
			}
		}
		done <- err
	}()
	for appending := true; appending; {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			appending = false
		default:
		}
		d.mustDelete()
	}
	entries, err := ReadHistory(d.dir)
	if err != nil || len(entries) != runs {
		t.Fatalf("%d entries, %v, want %d", len(entries), err, runs)
	}
	for i, entry := range entries {
		if entry.Attempt != i {
			t.Fatalf("entry %d is of attempt %d", i, entry.Attempt)
		}
	}
}

// A page that is just reading the history or a log of an old run does not stop the
// deletion, and reads on. Without special care this fails on Windows only.
func TestDeleteOldWhileReading(t *testing.T) {
	d := newDeletionTest(t)
	d.addRun("run-20260101-000000", metisrun.StateOK, 60*day)
	d.addRun("run-20260310-110000", metisrun.StateOK, time.Hour)
	before := d.read(".automation/history.jsonl")
	history, err := openHistory(d.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = history.Close() }()
	log, err := OpenRunLog(d.dir, "logs/run-20260101-000000.log")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Close() }()

	d.mustDelete()
	d.checkLogs("run-20260310-110000.json", "run-20260310-110000.log")
	d.checkHistory("logs/run-20260310-110000.log")
	for file, want := range map[*os.File]string{history: before, log: "log"} {
		if content, err := io.ReadAll(file); string(content) != want || err != nil {
			t.Errorf("%s: %q, %v, want %q", file.Name(), content, err, want)
		}
	}
}

func TestDeleteOldStopped(t *testing.T) {
	d := newDeletionTest(t)
	d.addRun("run-20260101-000000", metisrun.StateOK, 60*day)
	ctx, stop := context.WithCancel(t.Context())
	stop()
	if err := d.deleteOld(ctx); err != nil {
		t.Error(err)
	}
	d.checkLogs("run-20260101-000000.json", "run-20260101-000000.log")
	d.checkHistory("logs/run-20260101-000000.log")
}

// Each try gives at most one warning, and a stop does not wait for somebody who
// reads it.
func TestLogDeletionRepeats(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := newDeletionTest(t)
		for _, runID := range []string{"run-20260101-000000", "run-20260101-000001"} {
			d.addEntry("logs/"+runID+".log", "", metisrun.StateOK, 60*day)
			writeFile(t, d.path("logs/"+runID+".log/file"), "")
		}
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		begin := time.Now()
		d.start(ctx)
		for try := range 3 {
			const want = "warning: old logs not deleted, next try in 1h0m0s: 2 run(s), the first one: logs/run-20260101-000000.log: not a regular file"
			if warning := <-d.warnings; warning != want {
				t.Errorf("warning %q, want %q", warning, want)
			}
			if passed := time.Since(begin); passed != time.Duration(try)*deletionInterval {
				t.Errorf("warning %d came after %s", try, passed)
			}
		}
		if err := os.RemoveAll(d.path("logs/run-20260101-000000.log")); err != nil {
			t.Fatal(err)
		}
		time.Sleep(deletionInterval)
		synctest.Wait()
		d.checkHistory("logs/run-20260101-000001.log")

		stopped := time.Now()
		stop()
		d.wait()
		<-d.done
		if took := time.Since(stopped); took != 0 {
			t.Errorf("the stop took %s", took)
		}
	})
}

// RunWorkspace deletes right after its start and prints the warning.
func TestRunWorkspaceDeletesOld(t *testing.T) {
	d := newDeletionTest(t)
	d.now = time.Now
	d.addRun("run-20260101-000000", metisrun.StateOK, 2*day)
	d.addRun("run-20260101-000001", metisrun.StateFailed, 2*day)
	d.addEntry("logs/notes.txt", "", metisrun.StateOK, 2*day)
	// Without the warning the output ends with the time limit.
	ctx, stop := context.WithTimeout(t.Context(), 30*time.Second)
	defer stop()
	output, stdout := io.Pipe()
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		task := Task{Name: "load", Scripts: []string{"scripts/10_load.sql"}, Every: time.Hour, Timeout: time.Minute}
		RunWorkspace(ctx, os.Args[0], d.ws, []Task{task}, NewRunLimit(1), stdout)
		_ = stdout.Close()
	}()
	var printed bytes.Buffer
	for buffer := make([]byte, 4096); !strings.Contains(printed.String(), "warning: old logs not deleted"); {
		n, err := output.Read(buffer)
		if err != nil {
			t.Fatalf("%v after the output:\n%s", err, printed.String())
		}
		printed.Write(buffer[:n])
	}
	stop()
	if _, err := io.Copy(io.Discard, output); err != nil {
		t.Error(err)
	}
	<-ended
	d.checkLogs("run-20260101-000001.json", "run-20260101-000001.log")
	d.checkHistory("logs/run-20260101-000001.log", "logs/notes.txt")
}
