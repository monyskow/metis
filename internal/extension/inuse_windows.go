package extension

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// inUse reports whether a process has the file at path loaded as a DLL.
// Windows lets such a file be renamed but not deleted or opened for
// writing; the open fails with a sharing violation, and it changes
// nothing, so it is the probe.
func inUse(path string) (bool, error) {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return false, f.Close()
}
