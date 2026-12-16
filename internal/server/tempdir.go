package server

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// lockName is the file in each temp folder that its serve holds locked for
// as long as it runs. The OS drops the lock when the process ends, however
// it ends (kill -9, a crash, taskkill /F, a closed console), so a folder
// whose lock can be taken belongs to a serve that is gone.
const lockName = "metis.lock"

// startGrace is how long a folder whose lock file is still empty counts as
// a serve that is starting: it has created the file but not yet locked it
// and written its pid. Only a serve that died in that moment leaves an
// empty lock file, and it is removed after this.
const startGrace = time.Minute

// Lock attempts while a sweep of another serve holds the new lock file for
// a moment (see sweepTempDirs).
const (
	lockAttempts = 50
	lockRetry    = 10 * time.Millisecond
)

// tempDir is a serve's temp folder and the held lock file in it.
type tempDir struct {
	path string
	lock *os.File
}

// tempRoot returns the folder that holds the serves' temp folders. It is a
// variable so tests can use a folder of their own: on Windows a process
// running as SYSTEM gets C:\Windows\SystemTemp whatever TMP and TEMP say.
var tempRoot = os.TempDir

// newTempDir sweeps the temp folders of serves that are gone, then creates
// one for this serve under the OS temp folder, readable by the user only
// (MkdirTemp), and locks it.
func newTempDir() (*tempDir, error) {
	root := tempRoot()
	sweepTempDirs(root, time.Now())
	dir, err := os.MkdirTemp(root, tempDirPrefix)
	if err != nil {
		return nil, fmt.Errorf("create the engine's temp folder: %w", err)
	}
	t := &tempDir{path: dir}
	if t.lock, err = os.OpenFile(filepath.Join(dir, lockName), os.O_CREATE|os.O_RDWR, 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("create the engine's temp folder: %w", err)
	}
	for i := 1; ; i++ {
		err = tryLock(t.lock)
		if err == nil || !errors.Is(err, errLocked) || i == lockAttempts {
			break
		}
		time.Sleep(lockRetry)
	}
	if err == nil {
		// The pid marks the lock as taken: a sweep removes a lockable
		// folder at once only when its lock file is not empty.
		_, err = t.lock.WriteString(strconv.Itoa(os.Getpid()) + "\n")
	}
	if err != nil {
		t.remove()
		return nil, fmt.Errorf("lock the engine's temp folder: %w", err)
	}
	return t, nil
}

// remove releases the lock and deletes the folder. Closing first matters on
// Windows, where an open file cannot be deleted.
func (t *tempDir) remove() {
	if t.lock != nil {
		_ = t.lock.Close()
	}
	_ = os.RemoveAll(t.path)
}

// sweepTempDirs removes the temp folders under root that a serve left
// behind when it did not stop cleanly. It only looks at folders named
// tempDirPrefix* that the current user owns, and removes one only when its
// lock can be taken: a live serve, however long it has run, holds its lock.
// A folder without a lock file, or with an empty one, may be a serve that
// is starting right now and is left alone for startGrace. Errors are
// ignored: the next start tries again.
func sweepTempDirs(root string, now time.Time) {
	dirs, _ := filepath.Glob(filepath.Join(root, tempDirPrefix+"*"))
	for _, d := range dirs {
		fi, err := os.Lstat(d) // a symlink is not a folder here
		if err != nil || !fi.IsDir() || !ownedByUser(d, fi) {
			continue
		}
		if deadTempDir(d, fi, now) {
			_ = os.RemoveAll(d)
		}
	}
}

// deadTempDir reports whether the serve that made d is gone.
func deadTempDir(d string, fi fs.FileInfo, now time.Time) bool {
	f, err := os.OpenFile(filepath.Join(d, lockName), os.O_RDWR, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return now.Sub(fi.ModTime()) > startGrace
	}
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }() // releases the lock taken below
	if tryLock(f) != nil {
		return false // held: the serve runs
	}
	st, err := f.Stat()
	if err != nil {
		return false
	}
	return st.Size() > 0 || now.Sub(st.ModTime()) > startGrace
}

// errLocked is what tryLock returns when another process holds the lock.
var errLocked = errors.New("locked by another process")
