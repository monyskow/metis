package server

import (
	"fmt"
	"os/exec"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// processRSS asks ps for the resident memory of pid. proc_pidinfo would
// need cgo, which the release builds do not use. /bin/ps, not a ps from
// PATH: the workspace may put anything there.
func processRSS(pid int) (uint64, error) {
	out, err := exec.Command("/bin/ps", "-o", "rss=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return 0, fmt.Errorf("ps -p %d: %w", pid, err)
	}
	kb, err := strconv.ParseUint(strings.TrimSpace(string(out)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("ps -p %d: unexpected output %q", pid, out)
	}
	return kb * 1024, nil
}

// PhysicalMemory returns the machine's RAM in bytes.
func PhysicalMemory() (uint64, error) {
	n, err := unix.SysctlUint64("hw.memsize")
	if err != nil {
		return 0, fmt.Errorf("sysctl hw.memsize: %w", err)
	}
	return n, nil
}
