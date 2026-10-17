//go:build !windows

package engine

import (
	"os"
	"os/exec"
)

// prepare is a no-op: the engine shares metis's terminal and process group.
func prepare(*exec.Cmd) {}

// tie is a no-op: the engine ends when its stdin closes, which happens when
// metis exits.
func tie(*os.Process) {}
