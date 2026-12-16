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

// TotalMemory returns the memory metis may use, in bytes: the machine's
// RAM, or the memory limit of its cgroup (a container's limit) when that is
// lower, as DuckDB's own default memory_limit does.
func TotalMemory() (uint64, error) {
	var info unix.Sysinfo_t
	if err := unix.Sysinfo(&info); err != nil {
		return 0, fmt.Errorf("sysinfo: %w", err)
	}
	ram := uint64(info.Totalram) * uint64(info.Unit)
	limit, err := cgroupMemoryLimit("/")
	if err != nil {
		return 0, err
	}
	if limit != 0 && limit < ram {
		return limit, nil
	}
	return ram, nil
}
