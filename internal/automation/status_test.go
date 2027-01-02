package automation

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/monyskow/metis/internal/metisrun"
)

// describeTask returns the state of a task as one line, with times of the day.
func describeTask(task TaskState) string {
	text := fmt.Sprintf("%s: %s", task.Name, task.Phase)
	if !task.RunningSince.IsZero() {
		text += " since " + task.RunningSince.Format(time.TimeOnly)
	}
	if task.LastResult != "" {
		text += fmt.Sprintf(", last %s %s %s", task.LastStart.UTC().Format(time.TimeOnly), task.LastDuration, task.LastResult)
	}
	text += ", next " + task.Next.Format(time.TimeOnly)
	if task.Skipped > 0 {
		text += fmt.Sprintf(", %d skipped", task.Skipped)
	}
	if task.Missed {
		text += ", missed"
	}
	if task.Disabled {
		text += ", disabled"
	}
	return text
}

// checkTasks compares the published tasks of the only workspace with want.
func (s *schedulerTest) checkTasks(want ...string) {
	s.t.Helper()
	synctest.Wait()
	workspace := s.status.Workspaces()[0]
	if !workspace.Started {
		s.t.Error("the workspace is not started")
	}
	var got []string
	for _, task := range workspace.Tasks {
		got = append(got, describeTask(task))
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		s.t.Errorf("tasks are:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestStatusPhases(t *testing.T) {
	runs := map[string][]fakeRun{
		"load":   {{takes: 25 * time.Second, state: metisrun.StateOK}, {takes: 2 * time.Second, state: metisrun.StateFailed}},
		"report": {{takes: 2 * time.Second, state: metisrun.StateTimedOut}},
	}
	tasks := []Task{
		everyTask("load", 10*time.Second, "db", &Retry{Count: 1, Delay: 3 * time.Second, MaxDelay: 3 * time.Second}),
		everyTask("report", 11*time.Second, "db", &Retry{Count: 1, Delay: time.Minute, MaxDelay: time.Minute}),
	}
	// The clock of the fake runs is not that of the server, so the times of the last
	// runs are those of synctest, which begins at midnight UTC.
	testScheduler(t, "2026-01-10 12:00:00", tasks, runs, func(s *schedulerTest) {
		s.wait(500 * time.Millisecond)
		s.checkTasks("load: waiting, next 12:00:10", "report: waiting, next 12:00:11")
		s.wait(11 * time.Second)
		s.checkTasks("load: running since 12:00:10, next 12:00:20", "report: queued, next 12:00:22")
		s.wait(9 * time.Second)
		s.checkTasks("load: running since 12:00:10, next 12:00:30, 1 skipped", "report: queued, next 12:00:22")
		s.wait(15 * time.Second)
		// The place went to report at 35 s. load is due again at 40 s.
		s.checkTasks("load: waiting, last 00:00:10 25s ok, next 12:00:40, 2 skipped", "report: running since 12:00:35, next 12:00:44, 2 skipped")
		s.wait(2 * time.Second)
		// The retry of report would come after its next planned run.
		s.checkTasks("load: waiting, last 00:00:10 25s ok, next 12:00:40, 2 skipped", "report: waiting, last 00:00:35 2s timed out, next 12:00:44, 2 skipped")
		s.wait(5 * time.Second)
		s.checkTasks("load: waiting for a retry, last 00:00:40 2s failed, next 12:00:50, 2 skipped", "report: waiting, last 00:00:35 2s timed out, next 12:00:44, 2 skipped")
	})
}

// The result of a run that ends during a stop is published too.
func TestStatusAtStop(t *testing.T) {
	runs := map[string][]fakeRun{"load": {{takes: time.Hour, state: metisrun.StateOK}}}
	testScheduler(t, "2026-01-10 12:00:00", []Task{everyTask("load", 10*time.Second, "", nil)}, runs, func(s *schedulerTest) {
		s.wait(12 * time.Second)
		s.stop()
		s.wait(time.Second)
		s.checkTasks("load: running since 12:00:10, next 12:00:20")
		<-s.done
		s.checkTasks("load: waiting, last 00:00:10 5s stopped, next 12:00:20")
	})
}

// What the history says about the time before the start comes late when the disk
// is slow. It does not hide what happened in the meantime.
func TestStatusEarlierRuns(t *testing.T) {
	earlierStart := time.Date(2026, 1, 10, 3, 0, 0, 0, time.UTC)
	entry := HistoryEntry{Planned: earlierStart, Start: earlierStart, End: earlierStart.Add(time.Minute), Attempt: 1, Result: metisrun.StateOK}
	earlier := earlierRuns{last: map[string]HistoryEntry{"fast": entry, "long": entry, "slow": entry}}
	runs := map[string][]fakeRun{"long": {{takes: time.Hour, state: metisrun.StateOK}}}
	tasks := []Task{everyTask("fast", 10*time.Second, "", nil), everyTask("long", 10*time.Second, "", nil), everyTask("new", time.Hour, "", nil), everyTask("slow", 20*time.Second, "", nil)}
	testScheduler(t, "2026-01-10 12:00:00", tasks, runs, func(s *schedulerTest) {
		s.wait(12 * time.Second)
		s.checkTasks("fast: waiting, last 00:00:10 1s ok, next 12:00:20", "long: running since 12:00:10, next 12:00:20", "new: waiting, next 13:00:00", "slow: waiting, next 12:00:20")
		s.earlier <- earlier
		s.checkTasks("fast: waiting, last 00:00:10 1s ok, next 12:00:20", "long: running since 12:00:10, last 03:00:00 1m0s ok, next 12:00:20", "new: waiting, next 13:00:00", "slow: waiting, last 03:00:00 1m0s ok, next 12:00:20, missed")
		s.wait(8500 * time.Millisecond)
		s.checkTasks("fast: running since 12:00:20, last 00:00:10 1s ok, next 12:00:30", "long: running since 12:00:10, last 03:00:00 1m0s ok, next 12:00:30, 1 skipped", "new: waiting, next 13:00:00", "slow: running since 12:00:20, last 03:00:00 1m0s ok, next 12:00:40")
	})
}

func TestMissedSince(t *testing.T) {
	zone := loadZone(t, "Europe/Warsaw")
	at := func(clock string) time.Time {
		moment, err := time.ParseInLocation(timeLayout, clock, zone)
		if err != nil {
			t.Fatal(err)
		}
		return moment
	}
	daily := Task{Name: "load", DailyAt: &TimeOfDay{Hour: 4}}
	hourly := everyTask("load", time.Hour, "", nil)
	tests := map[string]struct {
		task                      Task
		planned, runStart, runEnd string
		result                    metisrun.State
		start                     string
		want                      bool
	}{
		"daily, back on the same day":  {daily, "2026-01-10 04:00:00", "2026-01-10 04:00:00", "2026-01-10 04:10:00", metisrun.StateOK, "2026-01-11 03:59:59", false},
		"daily, down at its time":      {daily, "2026-01-10 04:00:00", "2026-01-10 04:00:00", "2026-01-10 04:10:00", metisrun.StateOK, "2026-01-11 04:00:01", true},
		"daily, over the clock change": {daily, "2026-03-28 04:00:00", "2026-03-28 04:00:00", "2026-03-28 04:10:00", metisrun.StateOK, "2026-03-29 03:30:00", false},
		"every, back in time":          {hourly, "2026-01-10 10:00:00", "2026-01-10 10:00:00", "2026-01-10 10:05:00", metisrun.StateOK, "2026-01-10 10:59:59", false},
		"every, down at its time":      {hourly, "2026-01-10 10:00:00", "2026-01-10 10:00:00", "2026-01-10 10:05:00", metisrun.StateFailed, "2026-01-10 11:00:01", true},
		// 11:00 and 12:00 passed during the run.
		"skipped during a long run": {hourly, "2026-01-10 10:00:00", "2026-01-10 10:00:00", "2026-01-10 12:30:00", metisrun.StateOK, "2026-01-10 12:45:00", false},
		// The end is the time of the cleanup, just before the start.
		"cut off, down at its time": {daily, "2026-01-10 04:00:00", "2026-01-10 04:00:00", "2026-01-12 09:00:00", ResultCutOff, "2026-01-12 09:00:01", true},
		"cut off, back at once":     {daily, "2026-01-10 04:00:00", "2026-01-10 04:00:00", "2026-01-10 04:10:00", ResultCutOff, "2026-01-10 04:10:01", false},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			last := HistoryEntry{Planned: at(test.planned), Start: at(test.runStart), End: at(test.runEnd), Result: test.result}
			if got := test.task.missedSince(last, at(test.start), zone); got != test.want {
				t.Errorf("missed is %t, want %t", got, test.want)
			}
		})
	}
}

func TestReadEarlierRuns(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 1, 10, 4, 0, 0, 0, time.UTC)
	for _, entry := range []HistoryEntry{
		{Task: "load", Planned: start, Start: start, End: start.Add(time.Minute), Result: metisrun.StateFailed},
		{Task: "load", Planned: start, Start: start.Add(time.Hour), End: start.Add(2 * time.Hour), Result: metisrun.StateOK},
		// A run from before, recorded later.
		{Task: "load", Planned: start, Start: start.Add(time.Minute), End: start.Add(3 * time.Hour), Result: ResultCutOff},
		{Task: "load"},
		// The clock was a year ahead.
		{Task: "load", Planned: start.AddDate(1, 0, 0), Start: start.AddDate(1, 0, 0), End: start.AddDate(1, 0, 1), Result: metisrun.StateFailed},
	} {
		if err := appendHistory(dir, entry); err != nil {
			t.Fatal(err)
		}
	}
	earlier := readEarlierRuns(dir, start.Add(4*time.Hour))
	if earlier.err != nil {
		t.Fatal(earlier.err)
	}
	if last := earlier.last["load"]; last.Result != metisrun.StateOK || last.Duration() != time.Hour {
		t.Errorf("last run %+v, want the one that started last before the start", last)
	}
	if took := (HistoryEntry{Start: start, End: start.Add(time.Hour), Result: ResultCutOff}).Duration(); took != 0 {
		t.Errorf("a run that was cut off took %s, want 0 for unknown", took)
	}
}

// statusTest is RunWorkspaces with real folders and the stand-in for metis.
type statusTest struct {
	t      *testing.T
	status *Status
	stop   func()
}

// startStatusTest starts one task "load" in the workspace "shop" in the folder
// dir, and a workspace "erp", whose folder is missing.
func startStatusTest(t *testing.T, dir, schedule string) *statusTest {
	t.Helper()
	writeFile(t, filepath.Join(dir, TasksFile), "version = 1\n[tasks.load]\nscripts = [\"scripts/10_load.sql\"]\ntimeout = \"1m\"\n"+schedule+"\n")
	writeFile(t, filepath.Join(dir, "scripts", "10_load.sql"), "SELECT 1;\n")
	config := &Config{MaxRunning: 1, Workspaces: []Workspace{
		{Name: "shop", Path: dir, KeepSuccessfulLogs: 24 * time.Hour, KeepOtherLogs: 24 * time.Hour},
		{Name: "erp", Path: filepath.Join(dir, "missing")},
	}}
	s := &statusTest{t: t, status: NewStatus(config)}
	for _, state := range s.status.Workspaces() {
		if state.Started || state.Err != nil {
			t.Errorf("before the start the state is %+v", state)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		RunWorkspaces(ctx, os.Args[0], config, s.status, &safeBuffer{})
	}()
	s.stop = sync.OnceFunc(func() {
		cancel()
		<-ended
	})
	t.Cleanup(s.stop)
	return s
}

// waitForTask waits until the state of the task fits.
func (s *statusTest) waitForTask(what string, fits func(task TaskState) bool) {
	s.t.Helper()
	waitUntil(s.t, what, func() bool {
		tasks := s.status.Workspaces()[0].Tasks
		return len(tasks) == 1 && fits(tasks[0])
	})
}

// A restart takes the last run from the history, also when the run is so old that
// its entry is deleted at the same start.
func TestStatusAfterRestart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	start := time.Now().Add(-72 * time.Hour).Round(time.Second)
	entry := HistoryEntry{Task: "load", Planned: start, Start: start, End: start.Add(time.Minute), Attempt: 1, Result: metisrun.StateOK}
	if err := appendHistory(dir, entry); err != nil {
		t.Fatal(err)
	}
	s := startStatusTest(t, dir, `every = "1h"`)
	s.waitForTask("last run from the history", func(task TaskState) bool {
		return task.LastStart.Equal(start) && task.LastDuration == time.Minute && task.LastResult == metisrun.StateOK && task.Missed
	})
	waitUntil(t, "deletion of the old entry", func() bool {
		history, err := ReadHistory(dir)
		return err == nil && len(history) == 0
	})
	waitUntil(t, "reason of the workspace that did not start", func() bool {
		erp := s.status.Workspaces()[1]
		return erp.Name == "erp" && !erp.Started && erp.Err != nil
	})
}

// The log of a run that is going on is named at once, and can be read while it
// grows. When the run has ended, only the history names it.
func TestStatusRunningLog(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const log = "logs/" + standInRunID + ".log"
	writeFile(t, filepath.Join(dir, log), "first\n")
	s := startStatusTest(t, dir, `every = "5s"`)
	if path := s.status.Workspaces()[0].Path; path != dir {
		t.Errorf("path %q, want %q", path, dir)
	}
	s.waitForTask("log of the running task", func(task TaskState) bool {
		if task.RunningLog != "" && task.Phase != PhaseRunning {
			t.Errorf("a task that does not run has a running log: %+v", task)
		}
		return task.RunningLog == log
	})
	writing, err := os.OpenFile(filepath.Join(dir, log), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writing.Close() }()
	if _, err := writing.WriteString("second\n"); err != nil {
		t.Fatal(err)
	}
	if content, err := readRunLog(dir, log); content != "first\nsecond\n" || err != nil {
		t.Errorf("log %q, %v, want both lines", content, err)
	}
	s.stop()
	s.waitForTask("stopped task without a running log", func(task TaskState) bool {
		return task.LastResult == metisrun.StateStopped && task.RunningLog == ""
	})
}

// readRunLog returns the content of a log opened with OpenRunLog.
func readRunLog(workspaceDir, file string) (string, error) {
	log, err := OpenRunLog(workspaceDir, file)
	if err != nil {
		return "", err
	}
	defer func() { _ = log.Close() }()
	content, err := io.ReadAll(log)
	return string(content), err
}

// Whatever the history says, only a log of metis run is opened.
func TestOpenRunLog(t *testing.T) {
	dir := t.TempDir()
	const log = "logs/run-20260110-120001-2.log"
	for _, file := range []string{log, "logs/run-20260110-120001.json", "logs/other.log", "logs/sub/run-20260110-120001.log", "secret.txt", "run-20260110-120001.log"} {
		writeFile(t, filepath.Join(dir, filepath.FromSlash(file)), "content of "+file)
	}
	if content, err := readRunLog(dir, log); content != "content of "+log || err != nil {
		t.Errorf("%s: %q, %v", log, content, err)
	}
	refused := []string{
		"", "logs", "logs/", "logs/..", "secret.txt", "logs/../secret.txt", "../secret.txt", filepath.Join(dir, "secret.txt"), filepath.Join(dir, log),
		"logs/run-20260110-120001.json", "logs/other.log", "run-20260110-120001.log", "logs/../run-20260110-120001.log", "./" + log, "/" + log,
		"logs/sub/run-20260110-120001.log", `logs\run-20260110-120001-2.log`, `logs/..\run-20260110-120001.log`, `logs/sub\run-20260110-120001.log`,
		log + "\n", log + "\x00", log + "/", log + ":stream", "logs/run-20260110-120001-2.LOG",
	}
	for _, file := range refused {
		if content, err := readRunLog(dir, file); err == nil || errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%q: %q, %v, want it refused", file, content, err)
		}
	}
	if _, err := readRunLog(dir, "logs/run-20260110-120002.log"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("deleted log: %v, want fs.ErrNotExist", err)
	}
}

// A file with the name of a log can still be something else.
func TestOpenRunLogNotAFile(t *testing.T) {
	dir := t.TempDir()
	const folder, inside, outside = "logs/run-20260110-120001.log", "logs/run-20260110-120002.log", "logs/run-20260110-120003.log"
	if err := os.MkdirAll(filepath.Join(dir, folder), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := readRunLog(dir, folder); err == nil {
		t.Error("a folder was opened")
	}
	writeFile(t, filepath.Join(dir, "logs", "other.txt"), "secret")
	writeFile(t, filepath.Join(dir, "secret.txt"), "secret")
	for link, target := range map[string]string{inside: "other.txt", outside: filepath.Join(dir, "secret.txt")} {
		if err := os.Symlink(target, filepath.Join(dir, link)); err != nil {
			t.Skipf("no symbolic links: %v", err)
		}
		if content, err := readRunLog(dir, link); err == nil {
			t.Errorf("the link to %s was opened: %q", target, content)
		}
	}

	// The logs are on a disk that is not mounted, so they are not deleted.
	elsewhere := t.TempDir()
	if err := os.Symlink(filepath.Join(elsewhere, "unmounted"), filepath.Join(elsewhere, "logs")); err != nil {
		t.Fatal(err)
	}
	if _, err := readRunLog(elsewhere, folder); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Errorf("logs out of reach: %v, want an error that does not say they are gone", err)
	}
}

// Readers that change what they got disturb neither the tasks nor each other. The
// race detector checks the rest.
func TestStatusConcurrentReaders(t *testing.T) {
	t.Parallel()
	s := startStatusTest(t, t.TempDir(), `every = "5s"`)
	done := make(chan struct{})
	var readers sync.WaitGroup
	for range 4 {
		readers.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
				}
				for _, state := range s.status.Workspaces() {
					for i, task := range state.Tasks {
						if task.Name != "load" || (task.Phase == PhaseRunning) == task.RunningSince.IsZero() {
							t.Errorf("inconsistent state %+v", task)
						}
						state.Tasks[i] = TaskState{Name: "changed by a reader"}
					}
				}
			}
		})
	}
	s.waitForTask("running task", func(task TaskState) bool { return task.Phase == PhaseRunning })
	s.stop()
	s.waitForTask("stopped task", func(task TaskState) bool { return task.LastResult == metisrun.StateStopped })
	close(done)
	readers.Wait()
}

// While the disk of the history hangs, the tasks run and their state is readable.
func TestStatusHangingHistory(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, StateDir), 0o755); err != nil {
		t.Fatal(err)
	}
	release := hangHistory(t, dir)
	s := startStatusTest(t, dir, `every = "5s"`)
	s.waitForTask("running task", func(task TaskState) bool { return task.Phase == PhaseRunning })
	release()
}

func TestStatusHistoryNotReadable(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// Reading a folder as a file fails on every system.
	if err := os.MkdirAll(historyPath(dir), 0o755); err != nil {
		t.Fatal(err)
	}
	s := startStatusTest(t, dir, `every = "1h"`)
	waitUntil(t, "error of the history", func() bool { return s.status.Workspaces()[0].HistoryErr != nil })
}

func TestStatusNotStarted(t *testing.T) {
	status := NewStatus(&Config{Workspaces: []Workspace{{Name: "shop"}, {Name: "erp"}}})
	reason := errors.New("taken")
	status.workspace("erp").notStarted(reason)
	states := status.Workspaces()
	if states[0].Name != "shop" || states[0].Err != nil || states[1].Name != "erp" || !errors.Is(states[1].Err, reason) {
		t.Errorf("states %+v, want a reason for erp only", states)
	}
}
