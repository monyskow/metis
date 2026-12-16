package server_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/monyskow/metis/internal/server"
)

// spillQuery sorts more than lockMemory holds, so DuckDB must spill.
const (
	lockMemory = "300MB"
	spillQuery = "SELECT max(rn) AS n FROM (SELECT row_number() OVER (ORDER BY h) AS rn FROM (SELECT hash(i) AS h FROM range(40000000) t(i)))"
)

// An SQLAfter file can lock file access, which a SQL file cannot (#91):
// httpserve_start needs enable_external_access. The API still answers,
// reads outside allowed_paths fail, the lock cannot be undone, and big
// queries still spill into TempDir. A restart locks again.
func TestRealSQLAfterLocksFileAccess(t *testing.T) {
	eng := realEngine(t)
	ws := realWS(t, "")
	data := t.TempDir()
	allowed := filepath.ToSlash(filepath.Join(data, "allowed.csv"))
	other := filepath.ToSlash(filepath.Join(data, "other.csv"))
	for _, f := range []string{allowed, other} {
		if err := os.WriteFile(f, []byte("x\n1\n2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	lock := filepath.Join(t.TempDir(), "lock.sql")
	sql := "SET memory_limit = '" + lockMemory + "';\n" +
		"SET threads = 2;\n" +
		"SET preserve_insertion_order = false;\n" +
		"SET allowed_paths = ['" + allowed + "'];\n" +
		"SET enable_external_access = false;\n" +
		"SET lock_configuration = true;\n"
	if err := os.WriteFile(lock, []byte(sql), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := server.Start(context.Background(), eng, ws, server.Options{StopTimeout: realStopTimeout, SQLAfter: []string{lock}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)

	check := func(t *testing.T) {
		t.Helper()
		if body := mustPost(t, s, "SELECT count(*) AS n FROM read_csv('"+allowed+"')"); !strings.Contains(body, `"n":2`) {
			t.Errorf("allowed file: %s", body)
		}
		mustFail(t, s, "SELECT * FROM read_csv('"+other+"')")
		mustFail(t, s, "COPY (SELECT 1) TO '"+filepath.ToSlash(filepath.Join(data, "out.csv"))+"'")
		mustFail(t, s, "SET enable_external_access = true")
		mustFail(t, s, "SET lock_configuration = false")
		if body := mustPost(t, s, "SELECT current_setting('lock_configuration') AS l"); !strings.Contains(body, `"l":true`) {
			t.Errorf("lock_configuration: %s", body)
		}
	}
	check(t)

	peak := spillPeak(t, s)
	if peak == 0 {
		t.Errorf("nothing spilled into %s under the lock", s.TempDir())
	}
	t.Logf("peak spill under the lock: %d MB", peak>>20)

	if err := s.Restart(context.Background()); err != nil {
		t.Fatal(err)
	}
	check(t)
}

// spillPeak runs spillQuery and returns the largest size TempDir reached
// meanwhile.
func spillPeak(t *testing.T, s *server.Server) int64 {
	t.Helper()
	var peak atomic.Int64
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-done:
				return
			case <-time.After(20 * time.Millisecond):
			}
			if n := dirSize(s.TempDir()); n > peak.Load() {
				peak.Store(n)
			}
		}
	}()
	body := mustPost(t, s, spillQuery)
	close(done)
	if !strings.Contains(body, `"n":40000000`) {
		t.Errorf("spill query: %s", body)
	}
	return peak.Load()
}

func dirSize(dir string) int64 {
	var n int64
	_ = filepath.Walk(dir, func(_ string, fi os.FileInfo, err error) error {
		if err == nil && !fi.IsDir() {
			n += fi.Size()
		}
		return nil
	})
	return n
}
