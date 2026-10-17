//go:build windows

package engine

import (
	"context"
	"os/exec"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestCommandHiddenConsole(t *testing.T) {
	e := &Engine{Bin: `C:\metis\bin\duckdb.exe`}
	cmd := e.Command(context.Background(), "")
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.CreationFlags&windows.CREATE_NO_WINDOW == 0 {
		t.Errorf("SysProcAttr = %+v, want CREATE_NO_WINDOW", cmd.SysProcAttr)
	}
}

var isProcessInJob = windows.NewLazySystemDLL("kernel32.dll").NewProc("IsProcessInJob")

func TestStartJoinsJob(t *testing.T) {
	// Any long-lived console program does; ping waits about 1 s per count.
	cmd := exec.Command("ping", "-n", "30", "127.0.0.1")
	prepare(cmd)
	if err := Start(cmd); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	if jobHandle() == 0 {
		t.Fatal("no job object")
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(cmd.Process.Pid))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = windows.CloseHandle(h) }()
	var in int32
	if r, _, err := isProcessInJob.Call(uintptr(h), uintptr(jobHandle()), uintptr(unsafe.Pointer(&in))); r == 0 {
		t.Fatalf("IsProcessInJob: %v", err)
	}
	if in == 0 {
		t.Error("engine process is not in metis's job object")
	}
}
