package runner_test

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/monyskow/metis/internal/engine"
	"github.com/monyskow/metis/internal/runner"
	"github.com/monyskow/metis/internal/workspace"
)

// TestIncrementalExample runs examples/incremental twice over the real
// DuckDB. The second run must add a second batch, and the checks in
// 20_stage_orders.sql fail the run if a row is lost or loaded twice.
func TestIncrementalExample(t *testing.T) {
	eng := exampleEngine(t)
	dst := copyExample(t, "incremental")

	for i := 0; i < 2; i++ {
		runExample(t, eng, dst)
	}

	batches, err := filepath.Glob(filepath.Join(dst, "data", "raw", "orders", "*", "*.parquet"))
	if err != nil {
		t.Fatal(err)
	}
	if len(batches) != 2 {
		t.Errorf("batches = %d, want 2: %v", len(batches), batches)
	}
	requireFiles(t, dst, "data/stage/orders.parquet")
}

// TestSplitExample runs examples/split over the real DuckDB. The checks in
// 20_stage_events.sql fail the run if the two parts overlap or miss rows.
func TestSplitExample(t *testing.T) {
	eng := exampleEngine(t)
	dst := copyExample(t, "split")

	runExample(t, eng, dst)

	requireFiles(t, dst,
		"data/raw/events_part1.parquet",
		"data/raw/events_part2.parquet",
		"data/stage/events.parquet",
	)
}

func exampleEngine(t *testing.T) *engine.Engine {
	t.Helper()
	home := os.Getenv(engine.HomeEnv)
	if home == "" {
		t.Skipf("%s not set", engine.HomeEnv)
	}
	eng, err := engine.New(home)
	if err != nil {
		t.Skipf("no usable engine: %v", err)
	}
	return eng
}

func copyExample(t *testing.T, name string) string {
	t.Helper()
	src := filepath.Join("..", "..", "examples", name)
	dst := t.TempDir()
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	return dst
}

func runExample(t *testing.T, eng *engine.Engine, dst string) {
	t.Helper()
	ws, err := workspace.Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := runner.Run(context.Background(), eng, ws, runner.Options{Parallel: 2})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Status != runner.StatusOK {
		log, _ := os.ReadFile(filepath.Join(dst, rep.Log))
		t.Fatalf("status = %s\n%s", rep.Status, log)
	}
}

func requireFiles(t *testing.T, dst string, files ...string) {
	t.Helper()
	for _, f := range files {
		if st, err := os.Stat(filepath.Join(dst, filepath.FromSlash(f))); err != nil || st.Size() == 0 {
			t.Errorf("%s missing or empty: %v", f, err)
		}
	}
}
