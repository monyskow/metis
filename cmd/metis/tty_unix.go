//go:build darwin || linux

package main

import (
	"os"
	"os/signal"
	"syscall"
	"unsafe"
)

// isTerminal reports whether f is a terminal, not a file, pipe or /dev/null.
func isTerminal(f *os.File) bool {
	var t syscall.Termios
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), ioctlGetTermios, uintptr(unsafe.Pointer(&t)))
	return errno == 0
}

// ignoreTTYInput keeps metis running when it reads the terminal as a
// background job ("metis serve &"): the read then fails instead of stopping
// the process.
func ignoreTTYInput() { signal.Ignore(syscall.SIGTTIN) }
