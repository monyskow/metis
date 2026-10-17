package main

import (
	"os"
	"syscall"
)

// isTerminal reports whether f is a console.
func isTerminal(f *os.File) bool {
	var mode uint32
	return syscall.GetConsoleMode(syscall.Handle(f.Fd()), &mode) == nil
}

// ignoreTTYInput is a no-op: Windows has no background jobs that stop on
// reading the console.
func ignoreTTYInput() {}
