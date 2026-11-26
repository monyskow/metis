package secret

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// lockName is the file a change of secrets.json holds locked, next to it.
// The OS drops the lock when the process ends, however it ends, so a lock
// file left on disk is never stale. The .gitignore line of metis init
// (secrets.json*) covers it.
const lockName = FileName + ".lock"

// lockWait bounds how long Lock waits for another metis secret.
var lockWait = 10 * time.Second

const lockRetry = 20 * time.Millisecond

// errLocked is what tryLock returns when another process holds the lock.
var errLocked = errors.New("locked by another process")

// Lock takes the lock for changing the secrets file in root, waiting a
// while for another metis secret that holds it. Load, change and Save
// between Lock and unlock, so two at the same time do not lose a value.
func Lock(root string) (unlock func(), err error) {
	f, err := os.OpenFile(filepath.Join(root, lockName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(lockWait)
	for {
		err = tryLock(f)
		if err == nil || !errors.Is(err, errLocked) || time.Now().After(deadline) {
			break
		}
		time.Sleep(lockRetry)
	}
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("lock %s: %w (another metis secret is running?)", lockName, err)
	}
	return func() { _ = f.Close() }, nil
}
