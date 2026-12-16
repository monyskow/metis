package server

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
)

// cgroupNoLimit: a limit at or above this (8 EiB on 64-bit, v1's
// "unlimited" is 2⁶³ rounded down to a page) means no limit.
const cgroupNoLimit = 1 << 62

// cgroupMemoryLimit returns the memory limit of this process's cgroup in
// bytes, or 0 when there is none, reading the files below root ("/" except
// in tests). It takes the lowest limit of the cgroup and its parents, the
// one the kernel enforces. cgroup v2 is tried first, then v1.
func cgroupMemoryLimit(root string) (uint64, error) {
	membership, err := os.ReadFile(filepath.Join(root, "proc/self/cgroup"))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("cgroup memory limit: %w", err)
	}
	v2, v1 := cgroupPaths(membership)
	if v2 != "" {
		limit, found, err := lowestLimit(filepath.Join(root, "sys/fs/cgroup"), v2, "memory.max")
		if err != nil || found {
			return limit, err
		}
	}
	if v1 != "" {
		limit, _, err := lowestLimit(filepath.Join(root, "sys/fs/cgroup/memory"), v1, "memory.limit_in_bytes")
		return limit, err
	}
	return 0, nil
}

// cgroupPaths returns this process's cgroup v2 path ("0::/path") and its v1
// memory controller path ("N:memory:/path") from /proc/self/cgroup.
func cgroupPaths(membership []byte) (v2, v1 string) {
	sc := bufio.NewScanner(bytes.NewReader(membership))
	for sc.Scan() {
		fields := strings.SplitN(sc.Text(), ":", 3)
		if len(fields) != 3 {
			continue
		}
		if fields[0] == "0" && fields[1] == "" {
			v2 = fields[2]
			continue
		}
		for _, controller := range strings.Split(fields[1], ",") {
			if controller == "memory" {
				v1 = fields[2]
			}
		}
	}
	return v2, v1
}

// lowestLimit returns the lowest limit in the file name of the cgroup at
// cgroupPath and its parents, below mount; 0 if none sets one. found is
// false when no such file exists. A container without its own cgroup
// namespace sees the host's path for its cgroup, which does not exist under
// its mount; the walk then ends at the mount root, its own cgroup.
func lowestLimit(mount, cgroupPath, name string) (limit uint64, found bool, err error) {
	dir := path.Clean("/" + cgroupPath)
	for {
		file := filepath.Join(mount, dir, name)
		n, err := readLimit(file)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return 0, found, err
		default:
			found = true
			if n != 0 && (limit == 0 || n < limit) {
				limit = n
			}
		}
		if dir == "/" {
			return limit, found, nil
		}
		dir = path.Dir(dir)
	}
}

// readLimit reads one cgroup limit file: a number of bytes, or "max".
// It returns 0 for no limit.
func readLimit(file string) (uint64, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return 0, err
	}
	text := strings.TrimSpace(string(b))
	if text == "max" {
		return 0, nil
	}
	n, err := strconv.ParseUint(text, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("cgroup memory limit: %s: %w", file, err)
	}
	if n >= cgroupNoLimit {
		return 0, nil
	}
	return n, nil
}
