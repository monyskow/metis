//go:build windows

package engine

import (
	"context"
	"os/exec"
	"testing"

	"golang.org/x/sys/windows"
)

// Every engine process, duckdb -version included, gets a hidden console.
func TestCommandHiddenConsole(t *testing.T) {
	e := &Engine{Bin: `C:\metis\bin\duckdb.exe`}
	for name, cmd := range map[string]*exec.Cmd{
		"Command": e.Command(context.Background(), ""),
		"command": e.command(context.Background(), "-version"),
	} {
		if cmd.SysProcAttr == nil || cmd.SysProcAttr.CreationFlags&windows.CREATE_NO_WINDOW == 0 {
			t.Errorf("%s: SysProcAttr = %+v, want CREATE_NO_WINDOW", name, cmd.SysProcAttr)
		}
	}
}
