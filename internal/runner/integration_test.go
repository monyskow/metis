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

// TestShopExample runs the real DuckDB over examples/shop. It needs METIS_HOME
// to point at a distribution folder with bin/duckdb.
func TestShopExample(t *testing.T) {
	home := os.Getenv(engine.HomeEnv)
	if home == "" {
		t.Skipf("%s not set", engine.HomeEnv)
	}
	eng, err := engine.New(home)
	if err != nil {
		t.Skipf("no usable engine: %v", err)
	}

	src := filepath.Join("..", "..", "examples", "shop")
	dst := t.TempDir()
	err = filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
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
	for _, f := range []string{
		"data/raw/customers.parquet",
		"data/raw/orders.parquet",
		"data/stage/orders.parquet",
		"data/mart/sales_by_segment_month.parquet",
	} {
		if st, err := os.Stat(filepath.Join(dst, filepath.FromSlash(f))); err != nil || st.Size() == 0 {
			t.Errorf("%s missing or empty: %v", f, err)
		}
	}
}

// A folder with only a script and no sources.sql runs on the real engine.
func TestRealRunWithoutSources(t *testing.T) {
	home := os.Getenv(engine.HomeEnv)
	if home == "" {
		t.Skipf("%s not set", engine.HomeEnv)
	}
	eng, err := engine.New(home)
	if err != nil {
		t.Skipf("no usable engine: %v", err)
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	script := "COPY (SELECT 42 AS answer) TO 'data/raw/answer.parquet' (FORMAT parquet);\n"
	if err := os.WriteFile(filepath.Join(dir, "scripts", "10_a.sql"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	ws, err := workspace.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := runner.Run(context.Background(), eng, ws, runner.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Status != runner.StatusOK || rep.Sources != "" {
		log, _ := os.ReadFile(filepath.Join(dir, rep.Log))
		t.Fatalf("status %s, sources %q\n%s", rep.Status, rep.Sources, log)
	}
	if _, err := os.Stat(filepath.Join(dir, "data", "raw", "answer.parquet")); err != nil {
		t.Error(err)
	}
}
