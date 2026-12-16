package runner_test

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

// TestRealRunWritesParquetMetadata runs the real DuckDB: a script writes
// Parquet, and parquet_kv_metadata() on the file shows the metis keys, with
// the sources.sql literal and the secret value hidden. It needs METIS_HOME.
func TestRealRunWritesParquetMetadata(t *testing.T) {
	home := os.Getenv(engine.HomeEnv)
	if home == "" {
		t.Skipf("%s not set", engine.HomeEnv)
	}
	eng, err := engine.New(home)
	if err != nil {
		t.Skipf("no usable engine: %v", err)
	}
	root := t.TempDir()
	files := map[string]string{
		"sources.sql": "SET VARIABLE conn = 'host=db password=PW_real_4242';\n",
		"scripts/10_a.sql": "-- was 'host=db password=PW_real_4242', token TOKEN_real_4242\n" +
			"COPY (SELECT range AS id FROM range(1000)) TO 'data/raw/a.parquet' (FORMAT parquet, KV_METADATA {owner: 'team-a'});\n",
	}
	for p, b := range files {
		full := filepath.Join(root, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(b), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ws, err := workspace.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := runner.Run(context.Background(), eng, ws, runner.Options{
		Hide: []string{"TOKEN_real_4242"}, ToolVersion: "1.2.3", DuckDBVersion: "v2.0.1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Status != runner.StatusOK {
		log, _ := os.ReadFile(filepath.Join(root, rep.Log))
		t.Fatalf("status = %s\n%s", rep.Status, log)
	}

	query := "SELECT (SELECT count(*) FROM 'data/raw/a.parquet') AS n, decode(key) AS k, decode(value) AS v " +
		"FROM parquet_kv_metadata('data/raw/a.parquet') ORDER BY k;"
	out, err := eng.Command(context.Background(), root, "-json", "-c", query).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	var rows []struct {
		N int64  `json:"n"`
		K string `json:"k"`
		V string `json:"v"`
	}
	if err := json.Unmarshal(out, &rows); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	got := map[string]string{}
	for _, r := range rows {
		if r.N != 1000 {
			t.Fatalf("%d rows read back, want 1000", r.N)
		}
		got[r.K] = r.V
	}
	wantQuery := "-- script: scripts/10_a.sql\n-- was '<hidden>', token <hidden>\n" + files["scripts/10_a.sql"][strings.Index(files["scripts/10_a.sql"], "COPY"):]
	if got[runner.KeyQuery] != wantQuery {
		t.Errorf("%s = %q, want %q", runner.KeyQuery, got[runner.KeyQuery], wantQuery)
	}
	if got["owner"] != "team-a" || got[runner.KeyVersion] != "1.2.3" || got[runner.KeyDuckDBVersion] != "v2.0.1" {
		t.Errorf("metadata = %v", got)
	}
	if _, err := time.Parse(time.RFC3339, got[runner.KeyWrittenAt]); err != nil || !strings.HasSuffix(got[runner.KeyWrittenAt], "Z") {
		t.Errorf("%s = %q, want UTC RFC 3339", runner.KeyWrittenAt, got[runner.KeyWrittenAt])
	}
	for _, secret := range []string{"PW_real_4242", "TOKEN_real_4242"} {
		if strings.Contains(string(out), secret) {
			t.Errorf("metadata holds %q", secret)
		}
	}
}

// A script that runs INSTALL fails the run, with DuckDB's connection error
// in the log, and downloads nothing into the extension folder (#103).
func TestRealRunInstallIsBlocked(t *testing.T) {
	home := os.Getenv(engine.HomeEnv)
	if home == "" {
		t.Skipf("%s not set", engine.HomeEnv)
	}
	eng, err := engine.New(home)
	if err != nil {
		t.Skipf("no usable engine: %v", err)
	}
	eng.ExtDir = t.TempDir()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "scripts", "10_a.sql"), []byte("INSTALL fts;\n"), 0o644); err != nil {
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
	if rep.Status != runner.StatusFailed {
		t.Fatalf("status %s, want failed", rep.Status)
	}
	log, _ := os.ReadFile(filepath.Join(dir, rep.Log))
	if !strings.Contains(string(log), "Could not establish connection") {
		t.Errorf("log lacks the connection error:\n%s", log)
	}
	err = filepath.WalkDir(eng.ExtDir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			t.Errorf("INSTALL wrote %s", p)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A script can ATTACH a SQLite file through the shipped scanner while the
// preamble's http_proxy is set.
func TestRealRunAttachSqliteWithBlock(t *testing.T) {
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
	script := "ATTACH 'x.db' AS s (TYPE sqlite);\n" +
		"CREATE TABLE s.t AS SELECT 42 AS answer;\n" +
		"COPY (SELECT answer FROM s.t) TO 'data/raw/a.parquet' (FORMAT parquet);\n"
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
	if rep.Status != runner.StatusOK {
		log, _ := os.ReadFile(filepath.Join(dir, rep.Log))
		t.Fatalf("status %s\n%s", rep.Status, log)
	}
	if _, err := os.Stat(filepath.Join(dir, "data", "raw", "a.parquet")); err != nil {
		t.Error(err)
	}
}
