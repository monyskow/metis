//go:build !unix && !windows

package secret

import "os"

// tryLock does nothing on systems without file locks metis knows.
func tryLock(*os.File) error { return nil }
