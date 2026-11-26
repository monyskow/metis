//go:build windows

package server

import (
	"errors"
	"io/fs"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// tryLock locks the first byte of f for this handle without waiting.
// Windows drops the lock when the handle closes or the process ends.
func tryLock(f *os.File) error {
	var ol windows.Overlapped
	err := windows.LockFileEx(windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &ol)
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return errLocked
	}
	return err
}

// ownedByUser reports whether the folder's owner is the user this process
// runs as, or the default owner of what it creates: an elevated
// administrator's new files belong to the Administrators group. A folder
// owned by anyone else is left alone.
func ownedByUser(path string, _ fs.FileInfo) bool {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return false
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil {
		return false
	}
	token := windows.GetCurrentProcessToken()
	if user, err := token.GetTokenUser(); err == nil && owner.Equals(user.User.Sid) {
		return true
	}
	def, err := defaultOwner(token)
	return err == nil && owner.Equals(def)
}

// tokenOwner is TOKEN_OWNER.
type tokenOwner struct{ Owner *windows.SID }

// defaultOwner returns the token's default owner for new objects.
func defaultOwner(token windows.Token) (*windows.SID, error) {
	n := uint32(128)
	for {
		buf := make([]byte, n)
		err := windows.GetTokenInformation(token, windows.TokenOwner, &buf[0], n, &n)
		if errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER) {
			continue
		}
		if err != nil {
			return nil, err
		}
		return (*tokenOwner)(unsafe.Pointer(&buf[0])).Owner.Copy()
	}
}
