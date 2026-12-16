package server

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// processMemory returns VmRSS plus VmSwap of pid from /proc/<pid>/status:
// its resident memory and what was swapped out of it, so that swapping
// does not hide growth from the watchdog.
func processMemory(pid int) (uint64, error) {
	path := "/proc/" + strconv.Itoa(pid) + "/status"
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	var total uint64
	found := false
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		name, value, ok := strings.Cut(sc.Text(), ":")
		if !ok || (name != "VmRSS" && name != "VmSwap") {
			continue
		}
		kb, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimSpace(value), " kB"), 10, 64)
		if err != nil {
			return 0, fmt.Errorf("%s: %s: %w", path, name, err)
		}
		total += kb * 1024
		found = found || name == "VmRSS"
	}
	if !found {
		return 0, fmt.Errorf("%s: no VmRSS line", path)
	}
	return total, nil
}

// PhysicalMemory returns the machine's RAM in bytes. A container's memory
// limit (cgroup) is not taken into account.
func PhysicalMemory() (uint64, error) {
	var info unix.Sysinfo_t
	if err := unix.Sysinfo(&info); err != nil {
		return 0, fmt.Errorf("sysinfo: %w", err)
	}
	return uint64(info.Totalram) * uint64(info.Unit), nil
}
