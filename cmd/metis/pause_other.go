//go:build !windows

package main

// pauseIfOwnConsole does nothing: only Windows closes the window of a
// program started by a double click when it exits.
func pauseIfOwnConsole() {}
