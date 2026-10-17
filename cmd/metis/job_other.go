//go:build !windows

package main

import "os/exec"

// killChildrenOnExit is a no-op: an engine ends when its stdin closes,
// which happens when metis exits.
func killChildrenOnExit() error { return nil }

// startOutsideJob starts a program. There are no job objects here.
func startOutsideJob(name string, args ...string) (*exec.Cmd, bool, error) {
	cmd := exec.Command(name, args...)
	return cmd, true, cmd.Start()
}
