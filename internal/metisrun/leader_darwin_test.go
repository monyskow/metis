package metisrun

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Whatever goes wrong with lsof, the group must not count as the noted run.
func TestLsofProvesNothing(t *testing.T) {
	const group, member = 4321, 4322
	tests := map[string]string{
		"fails after an answer": "echo 4322; exit 1",
		"finds nothing":         "exit 1",
		"no output":             "exit 0",
		"another process":       "echo 43220",
		"unexpected output":     "echo lsof: 4322",
		"hangs":                 "echo 4322; exec sleep 60",
	}
	for name, script := range tests {
		t.Run(name, func(t *testing.T) {
			lsof := filepath.Join(t.TempDir(), "lsof")
			if err := os.WriteFile(lsof, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			checkLsofProvesNothing(t, lsof, group, member)
		})
	}
	t.Run("missing", func(t *testing.T) {
		checkLsofProvesNothing(t, filepath.Join(t.TempDir(), "lsof"), group, member)
	})
}

func checkLsofProvesNothing(t *testing.T, lsof string, group, member int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	begin := time.Now()
	found, err := lsofFindsMember(ctx, lsof, group, []int{member}, "note")
	if found {
		t.Errorf("proven, error %v", err)
	}
	if took := time.Since(begin); took > 10*time.Second {
		t.Errorf("took %s", took)
	}
}
