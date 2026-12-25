package automation

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// lockName is the file in StateDir that is locked while metis-automation runs
// the workspace. It stays there afterwards: only the lock on it has a meaning.
const lockName = "lock"

// errLocked says that another open file holds the lock.
var errLocked = errors.New("locked by another process")

// WorkspaceLock is the right to run the tasks of a workspace and to change its
// state. The system takes it back when the process ends, however it ends.
type WorkspaceLock struct {
	file *os.File
}

// LockWorkspace takes the lock of a workspace. When another metis-automation
// holds it, the error names the workspace and nothing in StateDir has changed.
func LockWorkspace(ws Workspace) (*WorkspaceLock, error) {
	file, err := openLocked(filepath.Join(ws.Path, StateDir))
	if errors.Is(err, errLocked) {
		return nil, fmt.Errorf("workspace %q is taken: another metis-automation runs the tasks of %s", ws.Name, ws.Path)
	}
	if err != nil {
		return nil, fmt.Errorf("lock the workspace %q: %w", ws.Name, err)
	}
	return &WorkspaceLock{file: file}, nil
}

// openLocked makes the lock file when it is missing and locks it.
func openLocked(stateDir string) (*os.File, error) {
	// Not makeStateDir, which can also write the .gitignore: before the lock is
	// taken the folder can belong to another process.
	if err := os.Mkdir(stateDir, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	// Go opens files so that child processes do not inherit them. With this one
	// a run that outlives a killed metis-automation would keep the lock.
	file, err := os.OpenFile(filepath.Join(stateDir, lockName), os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	if err := lockExclusive(file); err != nil {
		return nil, errors.Join(err, file.Close())
	}
	// Keeps the lock file out of git before the first run does it. A full disk
	// does not stop the tasks: each run tries this again and warns.
	_ = makeStateDir(stateDir)
	return file, nil
}

// Unlock lets another process run the workspace.
func (l *WorkspaceLock) Unlock() error {
	return l.file.Close()
}
