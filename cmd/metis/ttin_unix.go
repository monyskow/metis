//go:build unix

package main

import (
	"os/signal"
	"syscall"
)

// handleTTYInput keeps metis running when it reads the terminal as a
// background job ("metis serve &"). SIGTTIN would stop the process. With
// SIGTTIN ignored, the read fails with EIO and the restart key ends.
//
// Catching SIGTTIN instead does not work: the kernel signals and restarts
// the read in a loop, which burned 270% CPU on macOS. The ignore is
// inherited by the engine and the browser opener, which never read the
// terminal: their stdin is a pipe or /dev/null.
func handleTTYInput() { signal.Ignore(syscall.SIGTTIN) }
