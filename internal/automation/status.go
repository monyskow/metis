package automation

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/monyskow/metis/internal/metisrun"
	"github.com/monyskow/metis/internal/workspace"
)

// Status is the state of all tasks of RunWorkspaces, for other goroutines to
// read. The scheduler of each workspace publishes a copy of its state whenever
// something has changed, and a reader takes the last copy. Neither ever waits for
// the other, so a slow reader cannot delay a task, and a disk that hangs cannot
// delay a reader. The functions of WorkspaceState are the only ways from a reader to
// a scheduler.
type Status struct {
	workspaces []*publishedState // in the order of automation.toml
}

// WorkspaceState is the state of a workspace at one moment.
//
// A workspace that is still being opened, or whose runs of an earlier
// metis-automation are still being ended, is not Started and has no Err. It stays
// like that while its disk hangs.
type WorkspaceState struct {
	Name string // the name in automation.toml
	Path string // the absolute path of its folder
	// Started is true once the tasks are planned, also during and after a stop.
	Started bool
	// Err is the reason why the tasks did not start.
	Err error
	// HistoryErr says why the history could not be read at the start. What ran
	// before the start is not known then.
	HistoryErr error
	// Tasks are sorted by name. There are none until Started.
	Tasks []TaskState
	// RunNow starts a task at once, or queues it when it has to wait for a place,
	// with all its retries. It replaces a waiting retry, and the planned times stay.
	// A task that is running or queued is an error and is not started again, and so
	// is any task during a stop. When RunNow returns, Status has the new state. It
	// can be called from any goroutine, and is nil until Started.
	RunNow func(task string) error
	// Stop ends the run of a task as its timeout would, takes the task out of the
	// queue, or ends its wait for a retry. There are no more retries then and no
	// failure command, and the planned times stay. Stop does not wait for the end of
	// the run: the task is Stopping until then, and a second Stop changes nothing. A
	// task that does none of this is an error, and so is any task during a stop of
	// metis-automation. The rest is as for RunNow.
	Stop func(task string) error
	// Disable keeps a task from starting at its planned times, also after a restart.
	// A queued run and a waiting retry are dropped without the failure command. A run
	// that is going on ends by itself, without retries, and so does one that RunNow
	// starts later.
	//
	// The change counts once it is stored, so Disable waits for the disk, also for one
	// that hangs. When it cannot be stored, that is an error and nothing changes, except
	// for ErrStoredUnknown. To disable a disabled task is no error. The rest is as for
	// RunNow.
	Disable func(task string) error
	// Enable ends what Disable did, in the same way. The task waits for its next
	// planned time.
	Enable func(task string) error
}

// TaskState is the state of a task at one moment.
type TaskState struct {
	Name  string
	Phase Phase
	// RunningSince is the start of the run that is going on, or zero.
	RunningSince time.Time
	// RunningLog is the log of that run, relative to the workspace, with forward
	// slashes. It is empty until metis run has named it.
	RunningLog string
	// Stopping is true from the moment a person has stopped that run until it ends.
	Stopping bool
	// LastStart, LastDuration and LastResult are those of the last run that has
	// ended, also before a restart. All three are zero when the history knows none,
	// and until it has been read. LastDuration is also zero when LastResult is
	// ResultCutOff, because nobody knows when such a run ended.
	LastStart    time.Time
	LastDuration time.Duration
	LastResult   metisrun.State
	// Next is the next planned start. A retry can come before it. After a stop
	// it is the one that will not happen any more. For a disabled task it is the one
	// that comes if the task is enabled before.
	Next time.Time
	// Skipped counts the planned runs since the start of metis-automation that
	// were skipped because the task was still running or queued.
	Skipped int
	// Missed is true when a planned time passed while metis-automation was down,
	// until the next run starts. It stays false for a task that was disabled at the
	// start.
	Missed bool
	// Disabled is true while the task does not start at its planned times, because a
	// person has disabled it. It can still run, see WorkspaceState.Disable.
	Disabled bool
}

// publishedState holds the last published state of one workspace, and takes the
// requests to its scheduler. What state points to is never changed, only replaced.
type publishedState struct {
	state    atomic.Pointer[WorkspaceState]
	requests chan taskRequest
	stopped  chan struct{} // closed when nobody reads requests any more
}

// NewStatus returns the status for RunWorkspaces with the same config. No
// workspace in it has started.
func NewStatus(config *Config) *Status {
	status := &Status{}
	for _, ws := range config.Workspaces {
		published := newPublishedState(ws.Name)
		published.state.Store(&WorkspaceState{Name: ws.Name, Path: ws.Path})
		status.workspaces = append(status.workspaces, published)
	}
	return status
}

// Workspaces returns the state of every workspace in the order of automation.toml.
// The states of the tasks of one workspace are all from the same moment. The
// caller can change the result.
func (s *Status) Workspaces() []WorkspaceState {
	states := make([]WorkspaceState, 0, len(s.workspaces))
	for _, published := range s.workspaces {
		state := *published.state.Load()
		state.Tasks = slices.Clone(state.Tasks)
		states = append(states, state)
	}
	return states
}

// workspace returns the place for the state of the workspace with the given name.
func (s *Status) workspace(name string) *publishedState {
	for _, published := range s.workspaces {
		if published.state.Load().Name == name {
			return published
		}
	}
	// Only for a status that was made from another config: nobody reads this one.
	return newPublishedState(name)
}

func newPublishedState(name string) *publishedState {
	published := &publishedState{requests: make(chan taskRequest), stopped: make(chan struct{})}
	published.state.Store(&WorkspaceState{Name: name})
	return published
}

// notStarted publishes why the tasks of the workspace did not start.
func (p *publishedState) notStarted(err error) {
	before := p.state.Load()
	p.state.Store(&WorkspaceState{Name: before.Name, Path: before.Path, Err: err})
}

// started publishes the tasks of the workspace, which the caller must not change
// any more.
func (p *publishedState) started(tasks []TaskState, historyErr error) {
	before := p.state.Load()
	p.state.Store(&WorkspaceState{Name: before.Name, Path: before.Path, Started: true, HistoryErr: historyErr, Tasks: tasks, RunNow: p.runNow, Stop: p.stop, Disable: p.disable, Enable: p.enable})
}

// runNow is WorkspaceState.RunNow.
func (p *publishedState) runNow(task string) error {
	return p.request(taskRequest{task: task, action: actionRunNow})
}

// stop is WorkspaceState.Stop.
func (p *publishedState) stop(task string) error {
	return p.request(taskRequest{task: task, action: actionStop})
}

// disable is WorkspaceState.Disable.
func (p *publishedState) disable(task string) error {
	return p.request(taskRequest{task: task, action: actionDisable})
}

// enable is WorkspaceState.Enable.
func (p *publishedState) enable(task string) error {
	return p.request(taskRequest{task: task, action: actionEnable})
}

// request returns the answer of the scheduler. It comes at once, except for a change
// that has to be stored first.
func (p *publishedState) request(request taskRequest) error {
	request.answer = make(chan error, 1)
	select {
	case p.requests <- request:
		return <-request.answer
	case <-p.stopped:
		return errStopping
	}
}

// earlierRuns is what the history says about the time before the start.
type earlierRuns struct {
	last map[string]HistoryEntry // the last run of each task, by its name
	err  error
}

// readEarlierRuns reads the last run of each task before start, the start of
// metis-automation, from the history.
func readEarlierRuns(workspaceDir string, start time.Time) earlierRuns {
	history, err := ReadHistory(workspaceDir)
	if err != nil {
		return earlierRuns{err: err}
	}
	last := map[string]HistoryEntry{}
	for _, entry := range history {
		if entry.Planned.IsZero() || entry.Start.IsZero() || entry.End.IsZero() {
			continue // damaged
		}
		// Written while the clock of the server was ahead. It would hide every later
		// run until the clock gets there.
		if entry.Start.After(start) {
			continue
		}
		// Not simply the last line: a run that could not be recorded when it ended
		// is added as cut off at a later start.
		if known, ok := last[entry.Task]; !ok || !entry.Start.Before(known.Start) {
			last[entry.Task] = entry
		}
	}
	return earlierRuns{last: last}
}

// missedSince reports whether a run of the task was planned after its last run and
// not later than start, the start of metis-automation. Times that passed while the
// last run was going on do not count: they were skipped, not missed.
//
// The plan of an earlier process is not stored. For a task with Every the times are
// counted on from the last run, although each start plans again from its own time.
// So after a start without a run of the task, the next start can report a run as
// missed that was planned for later.
func (t Task) missedSince(last HistoryEntry, start time.Time, zone *time.Location) bool {
	alive := last.End
	if last.Result == ResultCutOff {
		// The end is the time at which the run was found, after the time without
		// metis-automation.
		alive = last.Start
	}
	next, _ := t.NextRun(last.Planned, alive, zone)
	return !next.After(start)
}

// Duration returns how long the run took, or 0 when that is not known.
func (e HistoryEntry) Duration() time.Duration {
	if e.Result == ResultCutOff {
		return 0
	}
	// Negative when the clock was set back during a run of an earlier process.
	return max(0, e.End.Sub(e.Start))
}

// OpenRunLog opens a log that HistoryEntry.Log or TaskState.RunningLog names, also
// while metis run still writes it. Anybody may have changed the history file, so
// any name that metis run does not give to a log is refused, and so is a link.
// The error is fs.ErrNotExist when the log is gone.
func OpenRunLog(workspaceDir, file string) (*os.File, error) {
	name, inLogs := strings.CutPrefix(file, workspace.LogsDir+"/")
	if !inLogs || !runFile.MatchString(name) || path.Ext(name) != ".log" {
		return nil, fmt.Errorf("%q is not a log of metis run", file)
	}
	logs, err := os.OpenRoot(filepath.Join(workspaceDir, workspace.LogsDir))
	if err != nil {
		// Not wrapped: logs/ can be a link to a disk that is not mounted, and then
		// the log is not gone.
		return nil, fmt.Errorf("the folder of the logs cannot be opened: %v", err)
	}
	defer func() { _ = logs.Close() }()
	info, err := logs.Lstat(name)
	if err != nil {
		return nil, err
	}
	// Checked before the file is opened, because opening a named pipe would wait.
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", file)
	}
	return logs.Open(name)
}
