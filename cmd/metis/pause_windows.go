//go:build windows

package main

import (
	"bufio"
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/term"
)

var procGetConsoleProcessList = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetConsoleProcessList")

// ownsConsole reports whether metis is the only process on its console:
// Windows made the console for it, as when metis.exe is started from
// Explorer. Started from cmd, PowerShell or Windows Terminal, the shell is
// on the console too. A console-less start (Task Scheduler, a service) has
// no console and gets 0.
func ownsConsole() bool {
	var pids [2]uint32
	n, _, _ := procGetConsoleProcessList.Call(uintptr(unsafe.Pointer(&pids[0])), uintptr(len(pids)))
	return n == 1
}

// pauseIfOwnConsole waits for Enter when metis owns its console and stdin
// is that console, so the window that closes with metis stays open until
// its last message is read. It does nothing when the restart key already
// reads stdin.
func pauseIfOwnConsole() {
	if !ownsConsole() || !term.IsTerminal(int(os.Stdin.Fd())) || stdinTaken.Load() {
		return
	}
	fmt.Fprint(os.Stderr, "\nPress Enter to close this window.")
	_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
}
