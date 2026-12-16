package main

import (
	"io"
	"strings"
	"testing"
)

func TestParseSize(t *testing.T) {
	good := map[string]uint64{
		"0":       0,
		"8GB":     8e9,
		"8gb":     8e9,
		"1.5 GiB": 3 << 29,
		"512MB":   512e6,
		"512MiB":  512 << 20,
		"2TB":     2e12,
		"100KB":   1e5,
	}
	for in, want := range good {
		got, err := parseSize(in)
		if err != nil || got != want {
			t.Errorf("parseSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "8", "8 bytes", "GB", "-1GB", "8XB", "1e30TB", "NaNGB"} {
		if got, err := parseSize(in); err == nil {
			t.Errorf("parseSize(%q) = %d, want an error", in, got)
		}
	}
}

func TestMaxMemory(t *testing.T) {
	var out strings.Builder
	n, err := maxMemory("", &out)
	if err != nil || n == 0 {
		t.Errorf("default: %d, %v (%s)", n, err, out.String())
	}
	if n, err := maxMemory("0", io.Discard); err != nil || n != 0 {
		t.Errorf("0: %d, %v", n, err)
	}
	if n, err := maxMemory("2GB", io.Discard); err != nil || n != 2e9 {
		t.Errorf("2GB: %d, %v", n, err)
	}
	for _, in := range []string{"50MB", "8"} {
		if _, err := maxMemory(in, io.Discard); err == nil || !strings.Contains(err.Error(), "-max-memory") {
			t.Errorf("%s: err = %v, want a -max-memory error", in, err)
		}
	}
}

// DuckDB spills at 75% of the watchdog limit: 60% of the RAM by default.
func TestDuckDBMemoryLimit(t *testing.T) {
	if got := duckDBMemoryLimit(40e9); got != 30e9 {
		t.Errorf("40 GB: %d, want 30e9", got)
	}
	if got := duckDBMemoryLimit(0); got != 0 {
		t.Errorf("watchdog off: %d, want 0 (memory_limit untouched)", got)
	}
}

func TestSizeText(t *testing.T) {
	for n, want := range map[uint64]string{512e6: "512 MB", 8e9: "8.0 GB", 41_231_686_041: "41.2 GB"} {
		if got := sizeText(n); got != want {
			t.Errorf("sizeText(%d) = %q, want %q", n, got, want)
		}
	}
}
