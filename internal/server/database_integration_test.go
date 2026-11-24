package server_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/monyskow/metis/internal/engine"
	"github.com/monyskow/metis/internal/server"
	"github.com/monyskow/metis/internal/workspace"
)

// engineSQL runs sql in a scratch in-memory engine after the offline
// preamble, in dir, and returns its list output.
func engineSQL(t *testing.T, eng *engine.Engine, dir, sql string) string {
	t.Helper()
	cmd := eng.Command(context.Background(), dir, "-list", "-noheader")
	cmd.Stdin = strings.NewReader(eng.Preamble(t.TempDir()) + sql)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("%s: %v\n%s", sql, err, out.String())
	}
	return out.String()
}

// emptyHome points HOME (USERPROFILE on Windows) at an empty folder for the
// engines this test starts, and returns it.
func emptyHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", home)
	}
	return home
}

func assertEmptyDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) > 0 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("%s is not empty: %v", dir, names)
	}
}

func assertNoBootDirs(t *testing.T, ws *workspace.Workspace) {
	t.Helper()
	left, _ := filepath.Glob(filepath.Join(ws.Root, workspace.TempDir, "engine-*"))
	if len(left) > 0 {
		t.Errorf("boot folders left: %v", left)
	}
}

// httpserver runs every request on a new connection. Unqualified objects
// must still land in metis.duckdb, Duck-UI's catalog queries must see it,
// and its contents must survive a kill (WAL replay on ATTACH) and a stop
// (checkpoint on exit).
func TestRealDatabaseIsDefault(t *testing.T) {
	eng := realEngine(t)
	home := emptyHome(t)
	ws := realWS(t, "CREATE OR REPLACE TABLE from_sources AS SELECT 42 AS answer;\n")
	// An existing database with a table, written by another engine.
	engineSQL(t, eng, ws.Root, "ATTACH '"+server.Database+"' AS m; CREATE TABLE m.existing AS SELECT 7 AS n;\n")

	ctx := context.Background()
	s, err := server.Start(ctx, eng, ws, server.Options{StopTimeout: realStopTimeout})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)

	// Every check is a request of its own, so a new connection.
	checks := []struct{ sql, want string }{
		{"SELECT current_database() AS db, current_schema() AS s", `{"db":"metis","s":"main"}`},
		{"SELECT n FROM existing", `{"n":"7"}`},
		{"CREATE TABLE made_here AS SELECT 1 AS x", `"Count":"1"`},
		{"SELECT database_name FROM duckdb_tables() WHERE table_name = 'made_here'", `{"database_name":"metis"}`},
		{"SELECT database_name FROM duckdb_tables() WHERE table_name = 'from_sources'", `{"database_name":"metis"}`},
		{"SHOW TABLES", `{"name":"made_here"}`},
		// Duck-UI's catalog: SHOW DATABASES, then information_schema per database.
		{"SHOW DATABASES", `{"database_name":"metis"}`},
		{"SELECT count(*) AS n FROM (SHOW DATABASES)", `{"n":"1"}`},
		{"SELECT string_agg(table_name, ',' ORDER BY table_name) AS t FROM information_schema.tables WHERE table_catalog = 'metis'", `{"t":"existing,from_sources,made_here"}`},
	}
	for _, c := range checks {
		if body := mustPost(t, s, c.sql); !strings.Contains(body, c.want) {
			t.Errorf("%s: got %s, want %s", c.sql, body, c.want)
		}
	}

	mustPost(t, s, "CREATE TABLE before_kill AS SELECT 2 AS y")
	if err := s.Restart(ctx); err != nil { // kills the engine: no checkpoint
		t.Fatal(err)
	}
	if body := mustPost(t, s, "SELECT y FROM before_kill"); !strings.Contains(body, `"y":"2"`) {
		t.Errorf("table lost across a kill: %s", body)
	}
	mustPost(t, s, "CREATE TABLE before_stop AS SELECT 3 AS z")
	s.Stop()

	if _, err := os.Stat(filepath.Join(ws.Root, server.Database+".wal")); err == nil {
		t.Errorf("%s.wal left after a clean stop: no checkpoint on exit", server.Database)
	}
	got := engineSQL(t, eng, ws.Root, "ATTACH '"+server.Database+"' AS m (READ_ONLY);\n"+
		"SELECT string_agg(table_name, ',' ORDER BY table_name) FROM duckdb_tables() WHERE database_name = 'm';\n")
	if want := "before_kill,before_stop,existing,from_sources,made_here"; strings.TrimSpace(got) != want {
		t.Errorf("tables in %s after stop: %q, want %q", server.Database, got, want)
	}
	assertNoBootDirs(t, ws)
	assertEmptyDir(t, home)
}

// The stale-folder cleanup goes by age only, so a second serve removes a
// long-running engine's boot folder before it fails on the lock. The first
// engine must not care: it detached the boot file right after starting.
func TestRealLiveEngineSurvivesBootCleanup(t *testing.T) {
	eng := realEngine(t)
	ws := realWS(t, "")
	ctx := context.Background()
	s, err := server.Start(ctx, eng, ws, server.Options{StopTimeout: realStopTimeout})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)
	boots, _ := filepath.Glob(filepath.Join(ws.Root, workspace.TempDir, "engine-*"))
	if len(boots) != 1 {
		t.Fatalf("boot folders: %v, want one", boots)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(boots[0], old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := server.Start(ctx, eng, ws, server.Options{}); err == nil ||
		!strings.HasPrefix(err.Error(), "duckdb failed to open "+server.Database) {
		t.Fatalf("second serve: %v, want the lock error", err)
	}
	if _, err := os.Stat(boots[0]); err == nil {
		t.Fatalf("%s survived the cleanup; the test proves nothing", boots[0])
	}
	mustPost(t, s, "CREATE TABLE after_cleanup AS SELECT 1 AS x")
	if body := mustPost(t, s, "SELECT database_name FROM duckdb_tables() WHERE table_name = 'after_cleanup'"); !strings.Contains(body, `"metis"`) {
		t.Errorf("after cleanup: %s", body)
	}
	begin := time.Now()
	s.Stop()
	if d := time.Since(begin); d >= realCleanExit {
		t.Errorf("Stop took %s: the engine did not exit cleanly without its boot folder", d)
	}
	got := engineSQL(t, eng, ws.Root, "ATTACH '"+server.Database+"' AS m (READ_ONLY);\n"+
		"SELECT count(*) FROM duckdb_tables() WHERE database_name = 'm' AND table_name = 'after_cleanup';\n")
	if strings.TrimSpace(got) != "1" {
		t.Errorf("after_cleanup not in %s after stop: %q", server.Database, got)
	}
	assertNoBootDirs(t, ws)
}

// A metis.duckdb in SQLite format makes DuckDB load sqlite_scanner when it
// opens the file. That must come from the tool folder, never ~/.duckdb or
// the network (#65).
func TestRealSQLiteDatabase(t *testing.T) {
	eng := realEngine(t)
	home := emptyHome(t)
	ws := realWS(t, "SELECT 1;\n")
	engineSQL(t, eng, ws.Root, "ATTACH '"+server.Database+"' AS m (TYPE sqlite); CREATE TABLE m.s (a INTEGER); INSERT INTO m.s VALUES (7);\n")
	head := make([]byte, 16)
	if f, err := os.Open(filepath.Join(ws.Root, server.Database)); err == nil {
		_, _ = f.Read(head)
		_ = f.Close()
	}
	if !bytes.HasPrefix(head, []byte("SQLite format 3")) {
		t.Fatalf("%s is not a SQLite file: %q", server.Database, head)
	}

	s, err := server.Start(context.Background(), eng, ws, server.Options{StopTimeout: realStopTimeout})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)
	if body := mustPost(t, s, "SELECT a FROM s"); !strings.Contains(body, `"a":"7"`) {
		t.Errorf("SELECT a FROM s: %s", body)
	}
	if body := mustPost(t, s, "SELECT current_database() AS db"); !strings.Contains(body, `"db":"metis"`) {
		t.Errorf("current_database: %s", body)
	}
	s.Stop()
	assertEmptyDir(t, home)
	assertNoBootDirs(t, ws)
}

// A file DuckDB cannot open fails at the ATTACH, after the preamble, with
// the same message as before.
func TestRealDatabaseCannotOpen(t *testing.T) {
	eng := realEngine(t)
	home := emptyHome(t)
	ws := realWS(t, "SELECT 1;\n")
	if err := os.WriteFile(filepath.Join(ws.Root, server.Database), bytes.Repeat([]byte("not a database "), 1000), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := server.Start(context.Background(), eng, ws, server.Options{StartTimeout: 30 * time.Second})
	if err == nil {
		t.Fatal("started on a broken file")
	}
	t.Logf("error: %v", err)
	if !strings.HasPrefix(err.Error(), "duckdb failed to open "+server.Database) {
		t.Errorf("error does not blame %s: %v", server.Database, err)
	}
	assertEmptyDir(t, home)
	assertNoBootDirs(t, ws)
}
