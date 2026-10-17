//go:build windows

package engine

import (
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// prepare gives the engine a console of its own, hidden. A console sends
// CTRL+C, CTRL+BREAK and CTRL_CLOSE_EVENT to every process attached to it,
// and duckdb.exe ends at once on CTRL+BREAK and on a closed window. It would
// then die at the same time as metis gets the signal, and metis serve could
// take that for a crash. With its own console only metis stops it: by
// closing stdin, by killing it, or through metis's job object when metis
// dies (cmd/metis, job_windows.go).
func prepare(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_NO_WINDOW
}
