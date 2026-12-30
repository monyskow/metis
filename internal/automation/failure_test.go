package automation

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/monyskow/metis/internal/metisrun"
)

const (
	// notifiedFile is where standInNotify writes, in the folder it runs in.
	notifiedFile = "notified.txt"

	// notifyHangs is how long a hanging standInNotify runs when nothing ends it.
	notifyHangs = 5 * time.Minute
)

// standInNotify plays the failure command: it adds a line with what it learned to
// notifiedFile and then does what mode says.
func standInNotify(mode string) int {
	var values []string
	for _, name := range []string{"WORKSPACE", "TASK", "RESULT", "PLANNED", "ATTEMPT", "LOG"} {
		values = append(values, os.Getenv("METIS_"+name))
	}
	file, err := os.OpenFile(notifiedFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		fmt.Println(err)
		return 1
	}
	if err := errors.Join(writeLine(file, strings.Join(values, "|")), file.Close()); err != nil {
		fmt.Println(err)
		return 1
	}
	switch mode {
	case "fail":
		fmt.Println("no connection")
		return 4
	case "hang":
		time.Sleep(notifyHangs)
	}
	return 0
}

func writeLine(file *os.File, text string) error {
	_, err := file.WriteString(text + "\n")
	return err
}

// fakeCommand plays the failure command in the fake time of the scheduler tests.
type fakeCommand struct {
	mu       sync.Mutex
	reported []string // the failed runs, each as "planned task attempt result"
	takes    time.Duration
	err      error
}

func (c *fakeCommand) run(ctx context.Context, failed recordedRun) error {
	c.mu.Lock()
	entry := failed.entry
	c.reported = append(c.reported, fmt.Sprintf("%s %s %d %s", entry.Planned.Format(time.TimeOnly), entry.Task, entry.Attempt, entry.Result))
	c.mu.Unlock()
	select {
	case <-time.After(c.takes):
		return c.err
	case <-ctx.Done():
		time.Sleep(stopTakes)
		return errors.New("stopped")
	}
}

// check compares the runs that were reported since the last call with want.
func (c *fakeCommand) check(t *testing.T, want ...string) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if !slices.Equal(c.reported, want) {
		t.Errorf("reported:\n%s\nwant:\n%s", strings.Join(c.reported, "\n"), strings.Join(want, "\n"))
	}
	c.reported = nil
}

// takeAfterStart drops the lines printed at the start.
func takeAfterStart(s *schedulerTest) {
	s.wait(500 * time.Millisecond)
	s.out.take()
}

// The command runs when the last attempt has failed. It stays silent through the
// next failures and speaks again after an ok run.
func TestFailureReportedOnceUntilOK(t *testing.T) {
	failed := fakeRun{takes: time.Second, state: metisrun.StateFailed}
	timedOut := fakeRun{takes: time.Second, state: metisrun.StateTimedOut}
	ok := fakeRun{takes: time.Second, state: metisrun.StateOK}
	runs := map[string][]fakeRun{"load": {
		failed, ok, // 12:01, the retry helps
		failed, timedOut, // 12:02
		failed, failed, // 12:03
		failed, ok, // 12:04
		{err: errors.New("no metis")}, {err: errors.New("no metis")}, // 12:05
	}}
	command := &fakeCommand{}
	task := everyTask("load", time.Minute, "", &Retry{Count: 1, Delay: 10 * time.Second, MaxDelay: 10 * time.Second})
	testWorkspaces(t, "2026-01-10 12:00:00", 1, []testWorkspace{{tasks: []Task{task}, onFailure: command.run}}, runs, func(s *schedulerTest) {
		s.wait(125 * time.Second) // 12:02:05, a retry waits
		command.check(t)
		s.wait(10 * time.Second)
		command.check(t, "12:02:00 load 2 timed out")
		s.wait(150 * time.Second) // 12:04:45
		command.check(t)
		s.wait(time.Minute)
		command.check(t, "12:05:00 load 2 failed")
	})
}

func TestFailureWithoutRetry(t *testing.T) {
	runs := map[string][]fakeRun{"load": {{takes: time.Second, state: metisrun.StateFailed}}}
	command := &fakeCommand{}
	workspaces := []testWorkspace{{tasks: []Task{everyTask("load", time.Minute, "", nil)}, onFailure: command.run}}
	testWorkspaces(t, "2026-01-10 12:00:00", 1, workspaces, runs, func(s *schedulerTest) {
		s.wait(61500 * time.Millisecond)
		command.check(t, "12:01:00 load 1 failed")
	})
}

// With retries that are always replaced, the task would otherwise never be
// reported. The report is about the run that failed, not the one that comes.
func TestFailureOfReplacedRetry(t *testing.T) {
	failed := fakeRun{takes: time.Second, state: metisrun.StateFailed}
	t.Run("waiting", func(t *testing.T) {
		runs := map[string][]fakeRun{"load": {failed, failed}}
		command := &fakeCommand{}
		task := everyTask("load", 20*time.Second, "", &Retry{Count: 3, Delay: time.Minute, MaxDelay: time.Minute})
		testWorkspaces(t, "2026-01-10 12:00:00", 1, []testWorkspace{{tasks: []Task{task}, onFailure: command.run}}, runs, func(s *schedulerTest) {
			s.wait(39500 * time.Millisecond)
			command.check(t)
			s.wait(time.Second)
			command.check(t, "12:00:20 load 1 failed")
			s.wait(20 * time.Second) // the second failure is replaced too
			command.check(t)
		})
	})
	t.Run("queued", func(t *testing.T) {
		runs := map[string][]fakeRun{"load": {failed}, "other": {{takes: 30 * time.Second, state: metisrun.StateOK}}}
		command := &fakeCommand{}
		tasks := []Task{
			everyTask("load", 20*time.Second, "work.duckdb", &Retry{Count: 1, Delay: 5 * time.Second, MaxDelay: 5 * time.Second}),
			everyTask("other", 22*time.Second, "work.duckdb", nil),
		}
		testWorkspaces(t, "2026-01-10 12:00:00", 2, []testWorkspace{{tasks: tasks, onFailure: command.run}}, runs, func(s *schedulerTest) {
			s.wait(39500 * time.Millisecond)
			command.check(t)
			s.wait(time.Second)
			command.check(t, "12:00:20 load 1 failed")
		})
	})
}

// Neither a run that is stopped nor one that fails while the others are being
// stopped is reported.
func TestFailureNotReportedAtStop(t *testing.T) {
	runs := map[string][]fakeRun{"load": {{takes: time.Hour, state: metisrun.StateOK}}}
	command := &fakeCommand{}
	workspaces := []testWorkspace{{tasks: []Task{everyTask("load", time.Minute, "", nil)}, onFailure: command.run}}
	testWorkspaces(t, "2026-01-10 12:00:00", 1, workspaces, runs, func(s *schedulerTest) {
		s.wait(65 * time.Second)
		s.stop()
		<-s.done
		if got, want := s.history(), []string{"12:01:00 load 1 stopped"}; !slices.Equal(got, want) {
			t.Errorf("history %q, want %q", got, want)
		}
		command.check(t)
	})

	s := &scheduler{now: time.Now, zone: time.UTC, lines: newLineWriter(&safeBuffer{}, time.Now, time.UTC),
		history: newHistoryWriter(func(recordedRun) error { return nil }), queue: NewRunLimit(1).join(), running: 1,
		failures: newFailureReporter(func(failed recordedRun) error { return command.run(t.Context(), failed) })}
	s.finish(endedRun{task: &scheduledTask{Task: everyTask("load", time.Minute, "", nil)}, result: metisrun.Result{State: metisrun.StateFailed}}, true)
	s.failures.close(s.lines.print)
	s.history.close(s.lines.print)
	s.lines.close()
	command.check(t)
}

// A command that hangs in one workspace holds neither the only place for a task
// nor the tasks of any workspace, and a stop does not wait for it longer than for
// a task. Each workspace reports its own tasks.
func TestFailureCommandHoldsNoTask(t *testing.T) {
	failed := fakeRun{takes: time.Second, state: metisrun.StateFailed}
	runs := map[string][]fakeRun{"load": {failed}, "report": {failed}}
	hanging := &fakeCommand{takes: time.Hour}
	failing := &fakeCommand{takes: 2 * time.Second, err: errors.New("no connection")}
	workspaces := []testWorkspace{
		{name: "shop", tasks: []Task{everyTask("load", 10*time.Second, "", nil)}, onFailure: hanging.run},
		{name: "erp", tasks: []Task{everyTask("report", 12*time.Second, "", nil)}, onFailure: failing.run},
	}
	testWorkspaces(t, "2026-01-10 12:00:00", 1, workspaces, runs, func(s *schedulerTest) {
		takeAfterStart(s)
		s.wait(25 * time.Second)
		stopped := time.Now()
		s.stop()
		<-s.done
		if took := time.Since(stopped); took != stopTakes {
			t.Errorf("returned %s after the stop, want %s", took, stopTakes)
		}
		hanging.check(t, "12:00:10 load 1 failed")
		failing.check(t, "12:00:12 report 1 failed")
		s.checkSortedOutput(`
2026-01-10 12:00:10 shop: load: started
2026-01-10 12:00:11 shop: load: failed after 1s (exit code 1), next run at 2026-01-10 12:00:20, last line: report of load
2026-01-10 12:00:12 erp: report: started
2026-01-10 12:00:13 erp: report: failed after 1s (exit code 1), next run at 2026-01-10 12:00:24, last line: report of report
2026-01-10 12:00:15 erp: report: warning: failure command: no connection
2026-01-10 12:00:20 shop: load: started
2026-01-10 12:00:21 shop: load: ok after 1s
2026-01-10 12:00:24 erp: report: started
2026-01-10 12:00:25 erp: report: ok after 1s
2026-01-10 12:00:28 shop: load: warning: failure command: stopped
`)
	})
}

// A command whose start never returns, as on a disk that hangs, does not hold the
// stop for good. When it comes back later, its warning blocks nothing: a goroutine
// that is left fails the test at its end.
func TestFailureCommandThatNeverStarts(t *testing.T) {
	runs := map[string][]fakeRun{"load": {{takes: time.Second, state: metisrun.StateFailed}}}
	hanging := func(context.Context, recordedRun) error {
		time.Sleep(time.Hour)
		return errors.New("too late")
	}
	workspaces := []testWorkspace{{tasks: []Task{everyTask("load", 10*time.Second, "", nil)}, onFailure: hanging}}
	testWorkspaces(t, "2026-01-10 12:00:00", 1, workspaces, runs, func(s *schedulerTest) {
		takeAfterStart(s)
		s.wait(12 * time.Second)
		stopped := time.Now()
		s.stop()
		<-s.done
		if took := time.Since(stopped); took != failureStopLimit {
			t.Errorf("returned %s after the stop, want %s", took, failureStopLimit)
		}
		s.checkOutput(`
2026-01-10 12:00:10 load: started
2026-01-10 12:00:11 load: failed after 1s (exit code 1), next run at 2026-01-10 12:00:20, last line: report of load
2026-01-10 12:00:32 warning: a failure command did not end within 20s and is left alone, it may still start or run
`)
		s.wait(time.Hour)
	})
}

// notifyingWorkspace is a workspace whose failure command is standInNotify. The
// folders of the workspace and of automation.toml are different.
func notifyingWorkspace(t *testing.T, mode string) Workspace {
	t.Helper()
	return Workspace{Name: "shop & more", Path: t.TempDir(), AutomationDir: t.TempDir(), OnFailure: []string{os.Args[0], "stand-in-notify", mode}}
}

// notified returns the lines that standInNotify has written.
func notified(t *testing.T, ws Workspace) []string {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(ws.AutomationDir, notifiedFile))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(content), "\n"), "\n")
}

// The whole way with real processes. The run of an earlier metis-automation is cut
// off at the start, which the command must not learn.
func TestRunWorkspaceFailureCommand(t *testing.T) {
	t.Parallel()
	ws := notifyingWorkspace(t, "ok")
	leftNote(t, ws.Path, 3)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	var out safeBuffer
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		// The stand-in for metis runs a minute, so every run times out.
		task := Task{Name: "load", Scripts: []string{"scripts/10_load.sql"}, Every: 2 * time.Second, Timeout: time.Second}
		RunWorkspace(ctx, os.Args[0], ws, []Task{task}, NewRunLimit(1), &out)
	}()
	var entries []HistoryEntry
	waitUntil(t, "cut off run and two runs in the history", func() bool {
		var err error
		if entries, err = ReadHistory(ws.Path); err != nil {
			t.Error(err)
		}
		return len(entries) >= 3
	})
	stop()
	<-ended

	if entries[0].Result != ResultCutOff || entries[1].Result != metisrun.StateTimedOut || entries[2].Result != metisrun.StateTimedOut {
		t.Fatalf("history %+v, want a cut off run and two that timed out", entries)
	}
	log := filepath.Join(ws.Path, "logs", standInRunID+".log")
	want := []string{"shop & more|load|timed out|" + entries[1].Planned.Local().Format(time.RFC3339) + "|1|" + log}
	if got := notified(t, ws); !slices.Equal(got, want) {
		t.Errorf("the command learned %q, want %q\noutput:\n%s", got, want, out.take())
	}
	if output := out.take(); strings.Contains(output, "failure command") {
		t.Errorf("warning about a command that worked:\n%s", output)
	}
}

func TestRunFailureCommand(t *testing.T) {
	t.Parallel()
	failed := recordedRun{entry: HistoryEntry{Task: "load", Planned: time.Date(2026, 1, 10, 4, 0, 0, 0, time.UTC), Attempt: 4, Result: metisrun.StateFailed}}
	const hangLimit = 3 * time.Second
	missing := filepath.Join(t.TempDir(), "missing")
	tests := []struct {
		mode    string
		command []string // instead of standInNotify
		limit   time.Duration
		want    []string // in the error
	}{
		{mode: "ok", limit: time.Minute},
		{mode: "fail", limit: time.Minute, want: []string{"failed after ", "(exit code 4), last line: no connection"}},
		{mode: "hang", limit: hangLimit, want: []string{"timed out after "}},
		// Only the name: on Windows the error quotes the path, which doubles its backslashes.
		{mode: "does not exist", command: []string{missing}, limit: time.Minute, want: []string{"start: ", filepath.Base(missing)}},
	}
	for _, tt := range tests {
		t.Run(tt.mode, func(t *testing.T) {
			t.Parallel()
			ws := notifyingWorkspace(t, tt.mode)
			if tt.command != nil {
				ws.OnFailure = tt.command
			}
			begin := time.Now()
			err := runFailureCommand(t.Context(), ws, tt.limit, failed)
			if took := time.Since(begin); took > notifyHangs/2 {
				t.Errorf("took %s", took)
			}
			if (err != nil) != (len(tt.want) > 0) {
				t.Fatalf("error %v, want %q", err, tt.want)
			}
			for _, text := range tt.want {
				if !strings.Contains(err.Error(), text) {
					t.Errorf("error %q does not contain %q", err, text)
				}
			}
			// This run has no log.
			if got, want := notified(t, ws), []string{"shop & more|load|failed|2026-01-10T04:00:00Z|4|"}; tt.command == nil && !slices.Equal(got, want) {
				t.Errorf("the command learned %q, want %q", got, want)
			}
		})
	}
}
