//go:build windows

package automation

import "os"

// lockFile does nothing: no process of a run outlives metis-automation, so a
// note that is left never belongs to a run that goes on.
func lockFile(*os.File) error { return nil }

// addGroup does nothing, for the same reason.
func (n *runningRun) addGroup(int) error { return nil }
