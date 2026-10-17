//go:build !windows

package engine

import "os/exec"

// prepare is a no-op: the engine shares metis's terminal and process group.
func prepare(*exec.Cmd) {}
