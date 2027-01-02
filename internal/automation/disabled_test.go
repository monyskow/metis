package automation

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/monyskow/metis/internal/metisrun"
)

// fakeDisabledFile plays the stored names of the disabled tasks.
type fakeDisabledFile struct {
	mu      sync.Mutex
	names   []string
	err     error         // when set, nothing can be stored
	blocked chan struct{} // when set, the disk hangs until it is closed
}

func (f *fakeDisabledFile) store(names []string) error {
	f.mu.Lock()
	blocked := f.blocked
	f.mu.Unlock()
	if blocked != nil {
		<-blocked
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.names = names
	return nil
}

// set changes how the disk behaves from now on.
func (f *fakeDisabledFile) set(err error, blocked chan struct{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err, f.blocked = err, blocked
}

func (f *fakeDisabledFile) check(t *testing.T, want ...string) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	got := slices.Sorted(slices.Values(f.names))
	if !slices.Equal(got, want) {
		t.Errorf("stored as disabled: %q, want %q", got, want)
	}
}

// disable disables the task in the first workspace, as the screen will do, and checks
// the error.
func (s *schedulerTest) disable(task string, want error) {
	s.t.Helper()
	synctest.Wait()
	if err := s.status.Workspaces()[0].Disable(task); !errors.Is(err, want) {
		s.t.Errorf("disable %s: %v, want %v", task, err, want)
	}
}

// enable is the opposite of disable.
func (s *schedulerTest) enable(task string, want error) {
	s.t.Helper()
	synctest.Wait()
	if err := s.status.Workspaces()[0].Enable(task); !errors.Is(err, want) {
		s.t.Errorf("enable %s: %v, want %v", task, err, want)
	}
}

func (s *schedulerTest) checkHistory(want ...string) {
	s.t.Helper()
	if got := s.history(); !slices.Equal(got, want) {
		s.t.Errorf("history %q, want %q", got, want)
	}
}

// A disabled task passes its planned times and catches up with none of them. They do
// not count as skipped, and the other task does not notice.
func TestDisable(t *testing.T) {
	file := &fakeDisabledFile{}
	tasks := []Task{everyTask("load", 10*time.Second, "", nil), everyTask("other", 25*time.Second, "", nil)}
	testWorkspaces(t, "2026-01-10 12:00:00", 2, []testWorkspace{{tasks: tasks, storeDisabled: file.store}}, nil, func(s *schedulerTest) {
		takeAfterStart(s)
		s.disable("load", nil)
		s.checkTasks("load: waiting, next 12:00:10, disabled", "other: waiting, next 12:00:25")
		file.check(t, "load")
		s.disable("load", nil)
		if err := s.status.Workspaces()[0].Disable("gone"); err == nil {
			t.Error("no error for a task that does not exist")
		}
		s.wait(35 * time.Second) // 12:00:35.5
		s.checkTasks("load: waiting, next 12:00:40, disabled", "other: waiting, last 00:00:25 1s ok, next 12:00:50")
		s.enable("load", nil)
		s.enable("load", nil)
		file.check(t)
		s.wait(6 * time.Second)
		s.checkOutput(`
2026-01-10 12:00:00 load: disabled
2026-01-10 12:00:25 other: started
2026-01-10 12:00:26 other: ok after 1s
2026-01-10 12:00:35 load: enabled, next run at 2026-01-10 12:00:40
2026-01-10 12:00:40 load: started
2026-01-10 12:00:41 load: ok after 1s
`)
	})
}

// The run that is going on ends by itself. When it fails, there is no retry left, so
// the failure command runs.
func TestDisableRunning(t *testing.T) {
	retry := &Retry{Count: 2, Delay: time.Second, MaxDelay: time.Second}
	runs := map[string][]fakeRun{"load": {{takes: 15 * time.Second, state: metisrun.StateFailed}}}
	command := &fakeCommand{}
	workspaces := []testWorkspace{{tasks: []Task{everyTask("load", 10*time.Second, "", retry)}, onFailure: command.run}}
	testWorkspaces(t, "2026-01-10 12:00:00", 1, workspaces, runs, func(s *schedulerTest) {
		takeAfterStart(s)
		s.wait(12 * time.Second)
		s.disable("load", nil)
		s.checkTasks("load: running since 12:00:10, next 12:00:20, disabled")
		s.wait(30 * time.Second)
		s.checkOutput(`
2026-01-10 12:00:10 load: started
2026-01-10 12:00:12 load: disabled
2026-01-10 12:00:25 load: failed after 15s (exit code 1), the task is disabled, last line: report of load
`)
		command.check(t, "12:00:10 load 1 failed")
	})
}

// A run that a person has stopped stays without the failure command when its task is
// disabled while it ends.
func TestDisableStopping(t *testing.T) {
	runs := map[string][]fakeRun{"load": {{takes: time.Hour, state: metisrun.StateOK, stateAtStop: metisrun.StateFailed}}}
	command := &fakeCommand{}
	workspaces := []testWorkspace{{tasks: []Task{everyTask("load", 10*time.Second, "", nil)}, onFailure: command.run}}
	testWorkspaces(t, "2026-01-10 12:00:00", 1, workspaces, runs, func(s *schedulerTest) {
		s.wait(12 * time.Second)
		s.stopTask("load", nil)
		s.disable("load", nil)
		s.wait(20 * time.Second)
		s.checkHistory("12:00:10 load 1 failed")
		command.check(t)
	})
}

// A waiting retry is dropped without a message, also not at the next planned time or
// after the task is enabled again.
func TestDisableWaitingRetry(t *testing.T) {
	retry := &Retry{Count: 1, Delay: 5 * time.Second, MaxDelay: 5 * time.Second}
	runs := map[string][]fakeRun{"load": {{takes: time.Second, state: metisrun.StateFailed}}}
	command := &fakeCommand{}
	workspaces := []testWorkspace{{tasks: []Task{everyTask("load", 20*time.Second, "", retry)}, onFailure: command.run}}
	testWorkspaces(t, "2026-01-10 12:00:00", 1, workspaces, runs, func(s *schedulerTest) {
		s.wait(22500 * time.Millisecond)
		s.out.take()
		s.disable("load", nil)
		s.stopTask("load", errIdle)
		s.wait(20 * time.Second) // 12:00:42.5
		s.enable("load", nil)
		s.wait(20 * time.Second)
		s.checkOutput(`
2026-01-10 12:00:22 load: disabled, no more retries
2026-01-10 12:00:42 load: enabled, next run at 2026-01-10 12:01:00
2026-01-10 12:01:00 load: started
2026-01-10 12:01:01 load: ok after 1s
`)
		command.check(t)
	})
}

// A planned run and a retry leave the queue, and the task behind them gets the place.
func TestDisableQueued(t *testing.T) {
	retry := &Retry{Count: 1, Delay: 5 * time.Second, MaxDelay: 5 * time.Second}
	failed := fakeRun{takes: time.Second, state: metisrun.StateFailed}
	runs := map[string][]fakeRun{"retried": {failed}, "busy": {{takes: 20 * time.Second, state: metisrun.StateOK}}}
	command := &fakeCommand{}
	tasks := []Task{
		everyTask("behind", 32*time.Second, "", nil),
		everyTask("busy", 22*time.Second, "", nil),
		everyTask("planned", 23*time.Second, "", nil),
		everyTask("retried", 20*time.Second, "", retry),
	}
	testWorkspaces(t, "2026-01-10 12:00:00", 1, []testWorkspace{{tasks: tasks, onFailure: command.run}}, runs, func(s *schedulerTest) {
		s.wait(33500 * time.Millisecond)
		s.checkTasks("behind: queued, next 12:01:04", "busy: running since 12:00:22, next 12:00:44", "planned: queued, next 12:00:46", "retried: queued, last 00:00:20 1s failed, next 12:00:40")
		s.disable("planned", nil)
		s.disable("retried", nil)
		s.wait(10 * time.Second) // 12:00:43.5
		s.checkHistory("12:00:20 retried 1 failed", "12:00:22 busy 1 ok", "12:00:32 behind 1 ok")
		command.check(t)
	})
}

// A run by hand happens once. Its failure is reported, because nobody tries it again.
func TestRunNowDisabled(t *testing.T) {
	retry := &Retry{Count: 2, Delay: time.Second, MaxDelay: time.Second}
	runs := map[string][]fakeRun{"load": {{takes: 2 * time.Second, state: metisrun.StateFailed}}}
	command := &fakeCommand{}
	workspaces := []testWorkspace{{tasks: []Task{everyTask("load", 10*time.Second, "", retry)}, onFailure: command.run, disabled: []string{"load"}}}
	testWorkspaces(t, "2026-01-10 12:00:00", 1, workspaces, runs, func(s *schedulerTest) {
		s.wait(9500 * time.Millisecond)
		s.runNow("load", nil)
		s.runNow("load", errBusy)
		s.wait(25 * time.Second) // 12:00:34.5
		s.checkTasks("load: waiting, last 00:00:09 2s failed, next 12:00:40, disabled")
		s.checkOutput(`
2026-01-10 12:00:00 load: the task is disabled
2026-01-10 12:00:09 load: run now was requested
2026-01-10 12:00:09 load: started
2026-01-10 12:00:11 load: failed after 2s (exit code 1), the task is disabled, last line: report of load
`)
		command.check(t, "12:00:09 load 1 failed")
	})
}

// When the change cannot be stored, the task keeps its plan and its waiting retry,
// and a disabled one stays disabled.
func TestDisableNotStored(t *testing.T) {
	full := errors.New("disk full")
	file := &fakeDisabledFile{names: []string{"off"}, err: full}
	retry := &Retry{Count: 1, Delay: 5 * time.Second, MaxDelay: 5 * time.Second}
	runs := map[string][]fakeRun{"load": {{takes: time.Second, state: metisrun.StateFailed}}}
	tasks := []Task{everyTask("load", 20*time.Second, "", retry), everyTask("off", 20*time.Second, "", nil)}
	workspaces := []testWorkspace{{tasks: tasks, storeDisabled: file.store, disabled: []string{"off"}}}
	testWorkspaces(t, "2026-01-10 12:00:00", 2, workspaces, runs, func(s *schedulerTest) {
		s.wait(22500 * time.Millisecond)
		s.disable("load", full)
		s.enable("off", full)
		s.checkTasks("load: waiting for a retry, last 00:00:20 1s failed, next 12:00:40", "off: waiting, next 12:00:40, disabled")
		s.wait(20 * time.Second) // 12:00:42.5
		s.checkHistory("12:00:20 load 1 failed", "12:00:20 load 2 ok", "12:00:40 load 1 ok")
		file.set(nil, nil)
		s.disable("load", nil)
		file.check(t, "load", "off")
	})
}

// While the disk hangs, the tasks go on, and the change does not count yet. What
// happens to the task in the meantime does not get past the change.
func TestDisableHangingDisk(t *testing.T) {
	retry := &Retry{Count: 1, Delay: 5 * time.Second, MaxDelay: 5 * time.Second}
	runs := map[string][]fakeRun{"load": {{takes: time.Second, state: metisrun.StateFailed}}}
	file := &fakeDisabledFile{}
	tasks := []Task{everyTask("load", 10*time.Second, "", retry), everyTask("other", 10*time.Second, "", nil)}
	testWorkspaces(t, "2026-01-10 12:00:00", 2, []testWorkspace{{tasks: tasks, storeDisabled: file.store}}, runs, func(s *schedulerTest) {
		synctest.Wait()
		blocked := make(chan struct{})
		file.set(nil, blocked)
		var changes sync.WaitGroup
		for _, task := range []string{"load", "other"} {
			changes.Go(func() {
				if err := s.status.Workspaces()[0].Disable(task); err != nil {
					t.Error(err)
				}
			})
			s.wait(time.Second)
		}
		s.wait(10500 * time.Millisecond) // 12:00:12.5
		s.checkTasks("load: waiting for a retry, last 00:00:10 1s failed, next 12:00:20", "other: waiting, last 00:00:10 1s ok, next 12:00:20")
		close(blocked)
		changes.Wait()
		file.check(t, "load", "other")
		s.wait(20 * time.Second)
		if got := s.history(); len(got) != 2 {
			t.Errorf("history %q, want nothing after the change", got)
		}
	})
}

// A stop answers every change: one that is stored in time counts, one on a disk that
// hangs is given up, and the others are refused.
func TestDisableAtStop(t *testing.T) {
	for name, hangs := range map[string]time.Duration{"stored in time": time.Second, "given up": time.Minute} {
		t.Run(name, func(t *testing.T) {
			file := &fakeDisabledFile{}
			tasks := []Task{everyTask("load", time.Hour, "", nil), everyTask("other", time.Hour, "", nil)}
			testWorkspaces(t, "2026-01-10 12:00:00", 2, []testWorkspace{{tasks: tasks, storeDisabled: file.store}}, nil, func(s *schedulerTest) {
				synctest.Wait()
				blocked := make(chan struct{})
				file.set(nil, blocked)
				answers := map[string]chan error{}
				for _, task := range []string{"load", "other"} {
					answer := make(chan error, 1)
					answers[task] = answer
					go func() { answer <- s.status.Workspaces()[0].Disable(task) }()
					synctest.Wait()
				}
				s.stop()
				time.AfterFunc(hangs, func() { close(blocked) })
				if err := <-answers["other"]; !errors.Is(err, errStopping) {
					t.Errorf("waiting change: %v, want %v", err, errStopping)
				}
				begin := time.Now()
				<-s.done
				if took := time.Since(begin); took > disabledLimit {
					t.Errorf("the stop took %s", took)
				}
				stored := hangs < disabledLimit
				if err := <-answers["load"]; (err == nil) != stored {
					t.Errorf("change that was being stored: %v, want it stored: %t", err, stored)
				}
				s.disable("load", errStopping)
				<-blocked // the late write must not hang for ever
			})
		})
	}
}

// At the very moment of a planned time the run starts before the change or not at
// all. Nothing starts after the answer.
func TestDisableAtPlannedTime(t *testing.T) {
	retry := &Retry{Count: 1, Delay: time.Second, MaxDelay: time.Second}
	for range 50 {
		runs := map[string][]fakeRun{"load": {{takes: time.Second, state: metisrun.StateFailed}}}
		testScheduler(t, "2026-01-10 12:00:00", []Task{everyTask("load", 10*time.Second, "", retry)}, runs, func(s *schedulerTest) {
			time.Sleep(10 * time.Second)
			if err := s.status.Workspaces()[0].Disable("load"); err != nil {
				t.Error(err)
			}
			started := s.status.Workspaces()[0].Tasks[0].Phase == PhaseRunning
			s.wait(30 * time.Second)
			if got := s.history(); len(got) > 1 || (len(got) == 1) != started {
				t.Errorf("running at the answer: %t, history %q", started, got)
			}
		})
	}
}

// At the very moment at which a run fails, either its end or the change comes first.
// There is no retry in both cases, and the failure is reported only when the run
// ended as that of a disabled task.
func TestDisableAtEndOfRun(t *testing.T) {
	retry := &Retry{Count: 1, Delay: 5 * time.Second, MaxDelay: 5 * time.Second}
	for range 50 {
		runs := map[string][]fakeRun{"load": {{takes: time.Second, state: metisrun.StateFailed}}}
		command := &fakeCommand{}
		workspaces := []testWorkspace{{tasks: []Task{everyTask("load", time.Minute, "", retry)}, onFailure: command.run}}
		testWorkspaces(t, "2026-01-10 12:00:00", 1, workspaces, runs, func(s *schedulerTest) {
			time.Sleep(61 * time.Second)
			if err := s.status.Workspaces()[0].Disable("load"); err != nil {
				t.Error(err)
			}
			s.wait(20 * time.Second)
			s.checkHistory("12:01:00 load 1 failed")
			if strings.Contains(s.out.take(), "disabled, no more retries") {
				command.check(t)
			} else {
				command.check(t, "12:01:00 load 1 failed")
			}
		})
	}
}

// "Run now" and "stop" that come together with the change never leave a retry, a lost
// place or a task that starts later.
func TestDisableWithOtherRequests(t *testing.T) {
	retry := &Retry{Count: 3, Delay: time.Second, MaxDelay: time.Second}
	for range 50 {
		failed := fakeRun{takes: time.Second, state: metisrun.StateFailed}
		runs := map[string][]fakeRun{"load": {failed, failed, failed, failed}}
		testScheduler(t, "2026-01-10 12:00:00", []Task{everyTask("load", 10*time.Second, "", retry)}, runs, func(s *schedulerTest) {
			synctest.Wait()
			load := s.status.Workspaces()[0]
			var requests sync.WaitGroup
			requests.Go(func() { _ = load.RunNow("load") })
			requests.Go(func() { _ = load.Stop("load") })
			requests.Go(func() {
				if err := load.Disable("load"); err != nil {
					t.Error(err)
				}
			})
			requests.Wait()
			s.wait(30 * time.Second)
			if got := s.history(); len(got) > 1 {
				t.Errorf("history %q, want at most the run by hand", got)
			}
			s.checkPhaseDisabled()
		})
	}
}

// checkPhaseDisabled checks that the first task is disabled and does nothing.
func (s *schedulerTest) checkPhaseDisabled() {
	s.t.Helper()
	if task := s.status.Workspaces()[0].Tasks[0]; !task.Disabled || task.Phase != PhaseWaiting {
		s.t.Errorf("state %+v, want disabled and waiting", task)
	}
}

// The clock can pass a planned time while the change is being stored, before the
// scheduler looks at it. The task does not catch up with it.
func TestEnablePlannedTimeNotSeenYet(t *testing.T) {
	file := &fakeDisabledFile{}
	workspaces := []testWorkspace{{tasks: []Task{everyTask("load", 10*time.Second, "", nil)}, disabled: []string{"load"}, storeDisabled: file.store}}
	testWorkspaces(t, "2026-01-10 12:00:00", 1, workspaces, nil, func(s *schedulerTest) {
		s.wait(9300 * time.Millisecond)
		blocked := make(chan struct{})
		file.set(nil, blocked)
		answer := make(chan error, 1)
		go func() { answer <- s.status.Workspaces()[0].Enable("load") }()
		synctest.Wait()
		s.setClock(time.Second)
		close(blocked)
		if err := <-answer; err != nil {
			t.Error(err)
		}
		s.checkTasks("load: waiting, next 12:00:20")
		s.wait(5 * time.Second)
		s.checkHistory()
	})
}

// Changes that come together do not overwrite each other.
func TestDisableParallel(t *testing.T) {
	file := &fakeDisabledFile{}
	var tasks []Task
	var names []string
	for _, letter := range "abcdefghij" {
		names = append(names, string(letter))
		tasks = append(tasks, everyTask(string(letter), time.Hour, "", nil))
	}
	testWorkspaces(t, "2026-01-10 12:00:00", 1, []testWorkspace{{tasks: tasks, storeDisabled: file.store}}, nil, func(s *schedulerTest) {
		synctest.Wait()
		var changes sync.WaitGroup
		for _, name := range names {
			changes.Go(func() {
				if err := s.status.Workspaces()[0].Disable(name); err != nil {
					t.Error(err)
				}
			})
		}
		changes.Wait()
		file.check(t, names...)
		for _, task := range s.status.Workspaces()[0].Tasks {
			if !task.Disabled {
				t.Errorf("%s is not disabled", task.Name)
			}
		}
	})
}

// A planned time that passed while metis-automation was down is not missed by a task
// that would not have started at it.
func TestDisabledNotMissed(t *testing.T) {
	start := time.Date(2026, 1, 9, 3, 0, 0, 0, time.UTC)
	entry := HistoryEntry{Planned: start, Start: start, End: start.Add(time.Minute), Attempt: 1, Result: metisrun.StateOK}
	tasks := []Task{everyTask("load", time.Hour, "", nil), everyTask("other", time.Hour, "", nil)}
	testWorkspaces(t, "2026-01-10 12:00:00", 2, []testWorkspace{{tasks: tasks, disabled: []string{"load"}}}, nil, func(s *schedulerTest) {
		s.earlier <- earlierRuns{last: map[string]HistoryEntry{"load": entry, "other": entry}}
		s.checkTasks("load: waiting, last 03:00:00 1m0s ok, next 13:00:00, disabled", "other: waiting, last 03:00:00 1m0s ok, next 13:00:00, missed")
	})
}

// The real file keeps the task disabled over a restart, and enabled after the next.
// A failed write changes neither the file nor the state.
func TestDisableRestart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// A task that is not in tasks.toml at the moment stays disabled.
	writeFile(t, filepath.Join(dir, StateDir, disabledFile), `{"disabled":["removed"]}`)
	s := startStatusTest(t, dir, `every = "5s"`)
	s.waitForTask("enabled task", func(task TaskState) bool { return !task.Disabled })
	if err := s.status.Workspaces()[0].Disable("load"); err != nil {
		t.Fatal(err)
	}
	s.stop()

	// Left by a crash in the middle of a write.
	writeFile(t, filepath.Join(dir, StateDir, newDisabledFile), `{"disab`)
	s = startStatusTest(t, dir, `every = "5s"`)
	s.waitForTask("disabled task", func(task TaskState) bool { return task.Disabled })
	first := s.status.Workspaces()[0].Tasks[0].Next
	s.waitForTask("planned time without a run", func(task TaskState) bool {
		return task.Next.After(first) && task.Phase == PhaseWaiting && task.LastStart.IsZero()
	})

	newFile := filepath.Join(dir, StateDir, newDisabledFile)
	if err := os.Remove(newFile); err != nil {
		t.Fatal(err)
	}
	// Writing a folder as a file fails on every system.
	if err := os.Mkdir(newFile, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := s.status.Workspaces()[0].Enable("load"); err == nil || !s.status.Workspaces()[0].Tasks[0].Disabled {
		t.Errorf("enable without a writable file: %v, want an error and a disabled task", err)
	}
	if names, err := readDisabled(dir); err != nil || !slices.Equal(names, []string{"removed", "load"}) {
		t.Errorf("stored %q, %v, want the names from before", names, err)
	}
	if err := os.Remove(newFile); err != nil {
		t.Fatal(err)
	}
	if err := s.status.Workspaces()[0].Enable("load"); err != nil {
		t.Fatal(err)
	}
	s.stop()

	s = startStatusTest(t, dir, `every = "5s"`)
	s.waitForTask("run of the enabled task", func(task TaskState) bool { return !task.Disabled && task.Phase == PhaseRunning })
}

// The history can come late. Whether a time was missed depends on the start, not on what
// a person has changed since then.
func TestMissedAfterChange(t *testing.T) {
	start := time.Date(2026, 1, 9, 3, 0, 0, 0, time.UTC)
	entry := HistoryEntry{Planned: start, Start: start, End: start.Add(time.Minute), Attempt: 1, Result: metisrun.StateOK}
	tasks := []Task{everyTask("off", time.Hour, "", nil), everyTask("on", time.Hour, "", nil)}
	testWorkspaces(t, "2026-01-10 12:00:00", 2, []testWorkspace{{tasks: tasks, disabled: []string{"off"}}}, nil, func(s *schedulerTest) {
		s.enable("off", nil)
		s.disable("on", nil)
		s.earlier <- earlierRuns{last: map[string]HistoryEntry{"off": entry, "on": entry}}
		s.checkTasks("off: waiting, last 03:00:00 1m0s ok, next 13:00:00", "on: waiting, last 03:00:00 1m0s ok, next 13:00:00, missed, disabled")
	})
}

// A program that is just reading the file does not stop a change, and reads on.
// Without special care this fails on Windows only.
func TestWriteDisabledWhileReading(t *testing.T) {
	dir := t.TempDir()
	if err := writeDisabled(dir, []string{"load"}); err != nil {
		t.Fatal(err)
	}
	// os.Root opens with FILE_SHARE_DELETE, os.Open does not.
	stateDir, err := os.OpenRoot(filepath.Join(dir, StateDir))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stateDir.Close() }()
	old, err := stateDir.Open(disabledFile)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()

	if err := writeDisabled(dir, []string{"report"}); err != nil {
		t.Fatal(err)
	}
	if names, err := readDisabled(dir); err != nil || !slices.Equal(names, []string{"report"}) {
		t.Errorf("read %q, %v, want the new name", names, err)
	}
	if content, err := io.ReadAll(old); err != nil || string(content) != "{\"disabled\":[\"load\"]}\n" {
		t.Errorf("the open file has %q, %v, want the old content", content, err)
	}
}

func TestWriteDisabledRenameFails(t *testing.T) {
	dir := t.TempDir()
	// A file does not replace a folder on any system.
	writeFile(t, filepath.Join(dir, StateDir, disabledFile, "file"), "")
	if err := writeDisabled(dir, []string{"load"}); err == nil {
		t.Error("no error")
	}
	if _, err := os.Stat(filepath.Join(dir, StateDir, newDisabledFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the new file is left: %v", err)
	}
}

func TestReadDisabled(t *testing.T) {
	dir := t.TempDir()
	if names, err := readDisabled(dir); err != nil || len(names) > 0 {
		t.Errorf("without a file: %q, %v, want none", names, err)
	}
	for _, want := range [][]string{{"load", "żółw \"1\"\n"}, {}} {
		if err := writeDisabled(dir, want); err != nil {
			t.Fatal(err)
		}
		if names, err := readDisabled(dir); err != nil || !slices.Equal(names, want) {
			t.Errorf("read %q, %v, want %q", names, err, want)
		}
	}
	for _, content := range []string{"", "\x00\x00", "null", "{}", "[]", `{"disabled":null}`, `{"disabled":"load"}`, `{"disabled":["load"`, `{"disabled":[]}{`} {
		writeFile(t, filepath.Join(dir, StateDir, disabledFile), content)
		if names, err := readDisabled(dir); err == nil {
			t.Errorf("%q: read %q, want an error", content, names)
		}
	}
}

// A workspace whose disabled tasks are not known starts none, says why and lets go of
// its lock. The other workspace runs.
func TestDisabledNotReadable(t *testing.T) {
	t.Parallel()
	config := &Config{MaxRunning: 2}
	for _, name := range []string{"shop", "erp"} {
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, TasksFile), "version = 1\n[tasks.load]\nscripts = [\"scripts/10_load.sql\"]\ntimeout = \"1m\"\nevery = \"5s\"\n")
		writeFile(t, filepath.Join(dir, "scripts", "10_load.sql"), "SELECT 1;\n")
		config.Workspaces = append(config.Workspaces, Workspace{Name: name, Path: dir, KeepSuccessfulLogs: time.Hour, KeepOtherLogs: time.Hour})
	}
	shop := config.Workspaces[0]
	writeFile(t, filepath.Join(shop.Path, StateDir, disabledFile), "{")

	status := NewStatus(config)
	ctx, stop := context.WithCancel(context.Background())
	ended := make(chan struct{})
	out := &safeBuffer{}
	go func() {
		defer close(ended)
		RunWorkspaces(ctx, os.Args[0], config, status, out)
	}()
	defer func() {
		stop()
		<-ended
	}()
	waitUntil(t, "run in the other workspace", func() bool {
		tasks := status.Workspaces()[1].Tasks
		return len(tasks) == 1 && tasks[0].Phase == PhaseRunning
	})
	waitUntil(t, "error of the workspace", func() bool { return status.Workspaces()[0].Err != nil })
	state := status.Workspaces()[0]
	if state.Started || len(state.Tasks) > 0 || !strings.Contains(state.Err.Error(), disabledFile) {
		t.Errorf("state %+v, want an error that names the file and no tasks", state)
	}
	waitUntil(t, "warning", func() bool {
		return strings.Contains(out.take(), "shop: warning: not started: read the disabled tasks")
	})
	lock, err := LockWorkspace(shop)
	if err != nil {
		t.Fatalf("the workspace is still locked: %v", err)
	}
	if err := lock.Unlock(); err != nil {
		t.Error(err)
	}
}
