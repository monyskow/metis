package automation

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"
)

const (
	// disabledFile is the file in StateDir with the names of the disabled tasks.
	disabledFile = "disabled.json"

	// newDisabledFile is the next disabledFile while it is being written.
	newDisabledFile = disabledFile + ".new"

	// disabledLimit bounds the wait for a disk that hangs at a stop.
	disabledLimit = 2 * time.Second
)

// ErrStoredUnknown is in the error of WorkspaceState.Disable and Enable when they gave
// up waiting for the disk. With any other error nothing has changed.
var ErrStoredUnknown = errors.New("it is not known whether the change is stored")

// disabledTasks is the content of disabledFile.
type disabledTasks struct {
	Disabled []string `json:"disabled"`
}

// readDisabled returns the names of the disabled tasks of a workspace. Without a
// file there are none. Anything else that is not a list of names is an error,
// because a task that a person has disabled must not start.
func readDisabled(workspaceDir string) ([]string, error) {
	content, err := os.ReadFile(filepath.Join(workspaceDir, StateDir, disabledFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the disabled tasks: %w", err)
	}
	var tasks disabledTasks
	if err := json.Unmarshal(content, &tasks); err != nil {
		return nil, fmt.Errorf("read the disabled tasks: %s/%s: %w", StateDir, disabledFile, err)
	}
	if tasks.Disabled == nil {
		return nil, fmt.Errorf("read the disabled tasks: %s/%s has no list \"disabled\"", StateDir, disabledFile)
	}
	return tasks.Disabled, nil
}

// writeDisabled stores the names of the disabled tasks, which must not be nil. A
// crash or an error leaves the old or the new file, both complete.
func writeDisabled(workspaceDir string, names []string) error {
	content, err := json.Marshal(disabledTasks{Disabled: names})
	if err != nil {
		return err
	}
	stateDir := filepath.Join(workspaceDir, StateDir)
	if err := makeStateDir(stateDir); err != nil {
		return err
	}
	newPath := filepath.Join(stateDir, newDisabledFile)
	file, err := os.OpenFile(newPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, err = file.Write(append(content, '\n'))
	if err == nil {
		// Before the rename, or a crash of the server could leave an empty file
		// under the final name.
		err = file.Sync()
	}
	// Windows does not rename an open file.
	if err = errors.Join(err, file.Close()); err == nil {
		err = renameStateFile(stateDir, newDisabledFile, disabledFile)
	}
	if err != nil {
		return errors.Join(err, os.Remove(newPath))
	}
	return nil
}

// disabledChange is a request to disable or enable a task that is not answered yet.
type disabledChange struct {
	task    *scheduledTask
	disable bool
	answer  chan<- error
}

// storedDisabled is the end of a write: the names that were to be stored, and why
// they are not.
type storedDisabled struct {
	names []string
	err   error
}

func (s *scheduler) isDisabled(task *scheduledTask) bool {
	return slices.Contains(s.disabled, task.Name)
}

// changeDisabled takes a request to disable or enable a task. It is answered when
// the change is stored. Until then the task goes on as before, and so do all others,
// however slow the disk is.
func (s *scheduler) changeDisabled(request taskRequest) {
	task, err := s.findTask(request.task)
	if err != nil {
		request.answer <- err
		return
	}
	s.changes = append(s.changes, disabledChange{task: task, disable: request.action == actionDisable, answer: request.answer})
	// With more than one, the first is being stored. Each has to start from the
	// result of the one before it.
	if len(s.changes) == 1 {
		s.storeNextChange()
	}
}

// storeNextChange starts to store the first of the changes that changes anything.
// Those before it are answered.
func (s *scheduler) storeNextChange() {
	for len(s.changes) > 0 {
		change := s.changes[0]
		if s.isDisabled(change.task) != change.disable {
			names := s.disabledAfter(change)
			go func() { s.stored <- storedDisabled{names: names, err: s.storeDisabled(names)} }()
			return
		}
		s.changes = s.changes[1:]
		change.answer <- nil
	}
}

// disabledAfter returns a new list with the names of the disabled tasks after change.
func (s *scheduler) disabledAfter(change disabledChange) []string {
	names := []string{} // not nil, see writeDisabled
	for _, name := range s.disabled {
		if name != change.task.Name {
			names = append(names, name)
		}
	}
	if change.disable {
		names = append(names, change.task.Name)
	}
	return names
}

// finishChange makes the stored change count and answers it. When it could not be
// stored, nothing changes.
func (s *scheduler) finishChange(stored storedDisabled) {
	change := s.changes[0]
	s.changes = s.changes[1:]
	if stored.err != nil {
		change.answer <- fmt.Errorf("the change could not be stored: %w", stored.err)
	} else {
		s.applyChange(change, stored.names)
		s.publish()
		change.answer <- nil
	}
	s.storeNextChange()
}

// applyChange disables or enables a task. Disabling ends its wait for a place or a
// retry without a failure to report, like stopTask, and leaves its run alone.
func (s *scheduler) applyChange(change disabledChange, names []string) {
	if change.disable {
		s.disabled = names
		s.print(change.task, "disabled"+s.dropWaiting(change.task))
		return
	}
	// While the task is still disabled: a planned time that has come, but was not
	// seen yet, would start it now.
	s.checkPlan(change.task, s.now().Round(0))
	s.disabled = names
	s.print(change.task, "enabled, "+s.nextRun(change.task))
}

// refuseChanges answers the changes that are not being stored yet at a stop.
func (s *scheduler) refuseChanges() {
	if len(s.changes) == 0 {
		return
	}
	for _, change := range s.changes[1:] {
		change.answer <- errStopping
	}
	s.changes = s.changes[:1]
}

// closeChanges waits for the change that is being stored, but not longer than
// disabledLimit.
func (s *scheduler) closeChanges() {
	if len(s.changes) == 0 {
		return
	}
	select {
	case stored := <-s.stored:
		s.finishChange(stored)
	case <-time.After(disabledLimit):
		s.changes[0].answer <- fmt.Errorf("metis-automation is stopping and the disk did not answer within %s, so %w", disabledLimit, ErrStoredUnknown)
		s.changes = nil
	}
}
