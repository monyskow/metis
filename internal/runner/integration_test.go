package runner_test

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/marcin-onyskow/metis/internal/engine"
	"github.com/marcin-onyskow/metis/internal/runner"
	"github.com/marcin-onyskow/metis/internal/workspace"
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
