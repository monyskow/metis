package main

import (
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"

	"github.com/monyskow/metis/internal/server"
)

// defaultMemoryPercent is the default -max-memory: this share of the
// machine's RAM.
const defaultMemoryPercent = 80

// spillPercent is DuckDB's memory_limit as a share of the watchdog limit:
// 60% of the RAM by default. DuckDB's own default, 80% of the RAM, equals
// the watchdog's, so a big join would get the engine restarted before
// DuckDB spilled it to disk.
const spillPercent = 75

// minMaxMemory is the lowest -max-memory other than 0. DuckDB with
// httpserver loaded uses tens of MB before any query; a lower limit would
// restart it over and over.
const minMaxMemory = 100 * 1000 * 1000

// sizeUnits are the units -max-memory takes, as DuckDB's memory_limit does:
// KB, MB, GB and TB count in 1000s, KiB, MiB, GiB and TiB in 1024s.
var sizeUnits = map[string]uint64{
	"kb": 1e3, "mb": 1e6, "gb": 1e9, "tb": 1e12,
	"kib": 1 << 10, "mib": 1 << 20, "gib": 1 << 30, "tib": 1 << 40,
}

// parseSize reads a -max-memory value: "0", or a number with a unit, such
// as "8GB", "1.5 GiB" or "512MB". A number without a unit is refused, so
// that "8" does not mean 8 bytes.
func parseSize(s string) (uint64, error) {
	s = strings.TrimSpace(s)
	if s == "0" {
		return 0, nil
	}
	num := strings.TrimRight(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ ")
	unit, ok := sizeUnits[strings.ToLower(strings.TrimSpace(s[len(num):]))]
	if !ok {
		return 0, errors.New("want a size such as 8GB or 512MB, or 0")
	}
	n, err := strconv.ParseFloat(num, 64)
	if err != nil || n < 0 || math.IsInf(n, 0) || math.IsNaN(n) {
		return 0, errors.New("want a size such as 8GB or 512MB, or 0")
	}
	bytes := n * float64(unit)
	if bytes >= math.MaxUint64 {
		return 0, errors.New("size too large")
	}
	return uint64(bytes), nil
}

// maxMemory returns the watchdog limit for the -max-memory value flag; ""
// means the default share of the RAM. A RAM that cannot be read turns the
// watchdog off with a warning on out, rather than stopping serve.
func maxMemory(flag string, out io.Writer) (uint64, error) {
	if flag != "" {
		n, err := parseSize(flag)
		if err != nil {
			return 0, fmt.Errorf("bad -max-memory %q: %w", flag, err)
		}
		if n != 0 && n < minMaxMemory {
			return 0, fmt.Errorf("bad -max-memory %q: want at least 100MB, or 0 to turn the watchdog off", flag)
		}
		return n, nil
	}
	ram, err := server.PhysicalMemory()
	if err != nil {
		fmt.Fprintf(out, "metis: warning: cannot read the machine's memory size (%v); the memory watchdog is off, set -max-memory to turn it on\n", err)
		return 0, nil
	}
	return ram / 100 * defaultMemoryPercent, nil
}

// duckDBMemoryLimit returns the memory_limit metis sets for the watchdog
// limit maxMem: 0, DuckDB's own default, when the watchdog is off.
func duckDBMemoryLimit(maxMem uint64) uint64 {
	return maxMem / 100 * spillPercent
}

// memoryBanner is the banner's memory line.
func memoryBanner(maxMem uint64) string {
	if maxMem == 0 {
		return "no limit (-max-memory 0), DuckDB's own memory_limit"
	}
	return fmt.Sprintf("restart above %s, DuckDB memory_limit %s", sizeText(maxMem), sizeText(duckDBMemoryLimit(maxMem)))
}

// sizeText prints n bytes for the terminal, in the units of parseSize:
// "12.3 GB", or "512 MB" below 1 GB.
func sizeText(n uint64) string {
	if n < 1e9 {
		return fmt.Sprintf("%d MB", n/1e6)
	}
	return fmt.Sprintf("%.1f GB", float64(n)/1e9)
}

// reportMemory prints what the watchdog event ev means. For MemoryOver it
// names the running queries, the longest running first, which the caller
// passes because it restarts the engine next.
func reportMemory(out io.Writer, ev server.MemoryEvent, running []string) {
	switch ev.Kind {
	case server.MemoryWarning:
		fmt.Fprintf(out, "metis: warning: DuckDB uses %s of memory, over %d%% of the -max-memory limit of %s; at the limit metis restarts it\n",
			sizeText(ev.Used), server.MemoryWarnPercent, sizeText(ev.Limit))
	case server.MemoryOver:
		fmt.Fprintf(out, "metis: DuckDB uses %s of memory, more than the -max-memory limit of %s; restarting it\n",
			sizeText(ev.Used), sizeText(ev.Limit))
		for _, q := range running {
			fmt.Fprintf(out, "metis: running query: %s\n", q)
		}
		fmt.Fprintln(out, "metis: in-memory tables, temp tables and SET settings are lost; write big results to a file with COPY TO instead of showing them in the UI")
	case server.MemoryUnreadable:
		fmt.Fprintf(out, "metis: warning: cannot read DuckDB's memory use (%v); the -max-memory watchdog does not work\n", ev.Err)
	}
}
