package server

import (
	"fmt"
	"unsafe"

	"golang.org/x/sys/unix"
)

// procInfoCallPIDRusage is PROC_INFO_CALL_PIDRUSAGE of the proc_info system
// call, which libSystem's proc_pid_rusage wraps.
const procInfoCallPIDRusage = 9

// rusageInfoV0 is struct rusage_info_v0 of <sys/resource.h>.
type rusageInfoV0 struct {
	uuid                                     [16]byte
	userTime, systemTime                     uint64
	pkgIdleWakeups, interruptWakeups         uint64
	pageins, wiredSize, residentSize         uint64
	physFootprint, procStartAbs, procExitAbs uint64
}

// processMemory returns the phys_footprint of pid: its dirty memory,
// including what macOS compressed or swapped out. That is what Activity
// Monitor shows as Memory and what the OS acts on when memory runs out.
// The resident size (ps rss) falls behind it under memory pressure, which is
// when the watchdog matters most. proc_pid_rusage is a libSystem function
// that would need cgo, so this makes its system call directly
// (unix.Syscall6 goes through libSystem's syscall()).
func processMemory(pid int) (uint64, error) {
	var ri rusageInfoV0
	// x/sys marks the constant deprecated because Apple does not promise
	// a stable system call interface. proc_info 336 has kept its number
	// and its PIDRUSAGE call since macOS 10.9, and the libSystem wrapper
	// needs cgo; TestRealMemoryWatchdog would catch a change.
	_, _, errno := unix.Syscall6(unix.SYS_PROC_INFO, procInfoCallPIDRusage, uintptr(pid), 0, 0, uintptr(unsafe.Pointer(&ri)), 0) //nolint:staticcheck // see above
	if errno != 0 {
		return 0, fmt.Errorf("proc_pid_rusage %d: %w", pid, errno)
	}
	return ri.physFootprint, nil
}

// PhysicalMemory returns the machine's RAM in bytes.
func PhysicalMemory() (uint64, error) {
	n, err := unix.SysctlUint64("hw.memsize")
	if err != nil {
		return 0, fmt.Errorf("sysctl hw.memsize: %w", err)
	}
	return n, nil
}
