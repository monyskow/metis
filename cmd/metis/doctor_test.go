package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/monyskow/metis/internal/engine"
	"github.com/monyskow/metis/internal/server"
)

// realEngine returns the engine METIS_HOME points at, or skips the test.
func realEngine(t *testing.T) *engine.Engine {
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

// doctorDB runs doctorDatabase on root and returns its result and output.
func doctorDB(t *testing.T, eng *engine.Engine, root string) (bool, string) {
	t.Helper()
	var out strings.Builder
	sub := func(k, v string) { fmt.Fprintf(&out, "  %-18s %s\n", k, v) }
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	ok := doctorDatabase(ctx, eng, root, sub)
	return ok, out.String()
}

func wantLine(t *testing.T, out, want string) {
	t.Helper()
	if !strings.Contains(out, want) {
		t.Errorf("output has no %q:\n%s", want, out)
	}
}

func TestDoctorDatabaseMissing(t *testing.T) {
	root := t.TempDir()
	// No engine is needed: a missing file is never opened.
	ok, out := doctorDB(t, nil, root)
	if !ok {
		t.Errorf("missing %s reported as a problem:\n%s", server.Database, out)
	}
	wantLine(t, out, "none yet")
	if _, err := os.Stat(filepath.Join(root, server.Database)); err == nil {
		t.Errorf("doctor created %s", server.Database)
	}
}

func TestDoctorDatabaseOK(t *testing.T) {
	eng := realEngine(t)
	root := t.TempDir()
	cmd := eng.Command(context.Background(), root, server.Database)
	cmd.Stdin = strings.NewReader("CREATE TABLE kept AS SELECT 1 AS x;\n" +
		"CREATE MACRO plus_one(x) AS x + 1;\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create %s: %v\n%s", server.Database, err, out)
	}
	before, err := os.Stat(filepath.Join(root, server.Database))
	if err != nil {
		t.Fatal(err)
	}

	ok, out := doctorDB(t, eng, root)
	if !ok {
		t.Fatalf("readable file reported as a problem:\n%s", out)
	}
	wantLine(t, out, server.Database+" ok, 2 objects")

	after, err := os.Stat(filepath.Join(root, server.Database))
	if err != nil {
		t.Fatal(err)
	}
	if !after.ModTime().Equal(before.ModTime()) || after.Size() != before.Size() {
		t.Errorf("doctor changed %s", server.Database)
	}
	if _, err := os.Stat(filepath.Join(root, server.Database+".wal")); err == nil {
		t.Errorf("doctor left a %s.wal", server.Database)
	}
}

func TestDoctorDatabaseFolder(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, server.Database), 0o755); err != nil {
		t.Fatal(err)
	}
	ok, out := doctorDB(t, nil, root)
	if ok {
		t.Fatalf("a folder named %s not reported:\n%s", server.Database, out)
	}
	wantLine(t, out, "CANNOT OPEN: it is a folder")
}

func TestDoctorDatabaseNotDuckDB(t *testing.T) {
	eng := realEngine(t)
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, server.Database), []byte("not a database\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ok, out := doctorDB(t, eng, root)
	if ok {
		t.Fatalf("broken file not reported:\n%s", out)
	}
	wantLine(t, out, server.Database+" CANNOT OPEN: ")
	wantLine(t, out, "see "+upgradeHint)
}

// testdata/duckdb-2.0.1-empty.db is an empty database file written by
// DuckDB v2.0.1 (storage version 69). An engine before 2.0 cannot read it;
// 2.x opens it.
func TestDoctorDatabaseNewerStorage(t *testing.T) {
	eng := realEngine(t)
	ver, err := eng.Version(context.Background())
	if err != nil {
		t.Skipf("no usable engine: %v", err)
	}
	root := t.TempDir()
	data, err := os.ReadFile(filepath.Join("testdata", "duckdb-2.0.1-empty.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, server.Database), data, 0o644); err != nil {
		t.Fatal(err)
	}

	ok, out := doctorDB(t, eng, root)
	if strings.HasPrefix(ver, "v1.") {
		if ok {
			t.Fatalf("%s from DuckDB 2 not reported by %s:\n%s", server.Database, ver, out)
		}
		wantLine(t, out, server.Database+" CANNOT OPEN: written by a newer DuckDB")
		wantLine(t, out, "see "+upgradeHint)
		return
	}
	if !ok {
		t.Fatalf("%s from DuckDB 2.0.1 not readable by %s:\n%s", server.Database, ver, out)
	}
	wantLine(t, out, server.Database+" ok, empty")
}

func TestDoctorDatabaseInUse(t *testing.T) {
	eng := realEngine(t)
	root := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// A duckdb holding metis.duckdb open for writing, as metis serve does.
	holder := eng.Command(ctx, root, server.Database)
	stdin, err := holder.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	holder.Stdout, holder.Stderr = io.Discard, io.Discard
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stdin.Close()
		_ = holder.Wait()
	}()

	var out string
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		var ok bool
		ok, out = doctorDB(t, eng, root)
		if strings.Contains(out, "in use by another process, not checked") {
			if !ok {
				t.Errorf("a file in use reported as a problem:\n%s", out)
			}
			return
		}
	}
	t.Fatalf("file held by another duckdb not reported as in use:\n%s", out)
}
