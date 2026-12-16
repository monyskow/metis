package server_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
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

// emptyTemp points the OS temp folder at an empty folder for this test and
// returns it, so the serve temp folder can be checked and seen removed.
func emptyTemp(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	server.SetTempRoot(t, dir)
	t.Setenv("TMPDIR", dir)
	if runtime.GOOS == "windows" {
		t.Setenv("TMP", dir)
		t.Setenv("TEMP", dir)
	}
	return dir
}

func assertEmptyDir(t *testing.T, dir string) {
	t.Helper()
	assertDirHolds(t, dir)
}

// assertDirHolds fails unless dir holds exactly names.
func assertDirHolds(t *testing.T, dir string, names ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	slices.Sort(names)
	if !slices.Equal(got, names) {
		t.Errorf("%s holds %v, want %v", dir, got, names)
	}
}

// httpserver runs every request on a new connection. With no -db file,
// unqualified objects must land in the in-memory database named metis, and
// Duck-UI's catalog must see only it. Nothing is written into the
// workspace, the temp folder is under the OS temp folder and goes with
// Stop.
func TestRealDatabaseIsDefault(t *testing.T) {
	eng := realEngine(t)
	home := emptyHome(t)
	tmp := emptyTemp(t)
	ws := realWS(t, "CREATE OR REPLACE TABLE from_sources AS SELECT 42 AS answer;\n")

	ctx := context.Background()
	s, err := server.Start(ctx, eng, ws, server.Options{StopTimeout: realStopTimeout})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)

	// Every check is a request of its own, so a new connection.
	checks := []struct{ sql, want string }{
		{"SELECT current_database() AS db, current_schema() AS s", `{"db":"metis","s":"main"}`},
		{"CREATE TABLE made_here AS SELECT 1 AS x", `"Count":1`},
		{"SELECT database_name FROM duckdb_tables() WHERE table_name = 'made_here'", `{"database_name":"metis"}`},
		{"SELECT database_name FROM duckdb_tables() WHERE table_name = 'from_sources'", `{"database_name":"metis"}`},
		{"SELECT path IS NULL AS mem FROM duckdb_databases() WHERE database_name = 'metis'", `{"mem":true}`},
		{"SHOW DATABASES", `{"database_name":"metis"}`},
		{"SELECT count(*) AS n FROM (SHOW DATABASES)", `{"n":1}`},
		{"SELECT string_agg(table_name, ',' ORDER BY table_name) AS t FROM information_schema.tables WHERE table_catalog = 'metis'", `{"t":"from_sources,made_here"}`},
		{"SELECT current_setting('temp_directory') AS t", `{"t":"` + filepath.ToSlash(s.TempDir()) + `"}`},
	}
	for _, c := range checks {
		if body := mustPost(t, s, c.sql); !strings.Contains(body, c.want) {
			t.Errorf("%s: got %s, want %s", c.sql, body, c.want)
		}
	}
	if filepath.Dir(s.TempDir()) != filepath.Clean(tmp) {
		t.Errorf("temp folder %s is not in %s", s.TempDir(), tmp)
	}

	// The in-memory database is new on every start; sources.sql makes its
	// table again.
	if err := s.Restart(ctx); err != nil {
		t.Fatal(err)
	}
	if body := mustPost(t, s, "SELECT string_agg(table_name, ',') AS t FROM duckdb_tables()"); !strings.Contains(body, `{"t":"from_sources"}`) {
		t.Errorf("tables after restart: %s", body)
	}
	s.Stop()
	assertDirHolds(t, ws.Root, "sources.sql")
	assertEmptyDir(t, tmp)
	assertEmptyDir(t, home)
}

// -db: an existing file is the default database of every connection, under
// the name metis whatever the file is called, and its contents survive a
// kill (WAL replay on ATTACH) and a stop (checkpoint on exit).
func TestRealDatabaseFile(t *testing.T) {
	eng := realEngine(t)
	home := emptyHome(t)
	tmp := emptyTemp(t)
	ws := realWS(t, "CREATE OR REPLACE TABLE from_sources AS SELECT 42 AS answer;\n")
	dir := t.TempDir()
	// A space and a quote in the name: the path goes into ATTACH as a SQL
	// string.
	db := filepath.Join(dir, "it's my data.duckdb")
	// An existing database with a table, written by another engine.
	engineSQL(t, eng, dir, "ATTACH "+engine.Quote(filepath.ToSlash(db))+" AS m; CREATE TABLE m.existing AS SELECT 7 AS n;\n")

	ctx := context.Background()
	s, err := server.Start(ctx, eng, ws, server.Options{StopTimeout: realStopTimeout, Database: db})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)
	checks := []struct{ sql, want string }{
		{"SELECT current_database() AS db, current_schema() AS s", `{"db":"metis","s":"main"}`},
		{"SELECT n FROM existing", `{"n":7}`},
		{"CREATE TABLE made_here AS SELECT 1 AS x", `"Count":1`},
		{"SELECT database_name FROM duckdb_tables() WHERE table_name = 'made_here'", `{"database_name":"metis"}`},
		{"SHOW TABLES", `{"name":"made_here"}`},
		{"SELECT count(*) AS n FROM (SHOW DATABASES)", `{"n":1}`},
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
	if body := mustPost(t, s, "SELECT y FROM before_kill"); !strings.Contains(body, `"y":2`) {
		t.Errorf("table lost across a kill: %s", body)
	}
	mustPost(t, s, "CREATE TABLE before_stop AS SELECT 3 AS z")
	s.Stop()

	if _, err := os.Stat(db + ".wal"); err == nil {
		t.Errorf("%s.wal left after a clean stop: no checkpoint on exit", db)
	}
	got := engineSQL(t, eng, dir, "ATTACH "+engine.Quote(filepath.ToSlash(db))+" AS m (READ_ONLY);\n"+
		"SELECT string_agg(table_name, ',' ORDER BY table_name) FROM duckdb_tables() WHERE database_name = 'm';\n")
	if want := "before_kill,before_stop,existing,from_sources,made_here"; strings.TrimSpace(got) != want {
		t.Errorf("tables in %s after stop: %q, want %q", db, got, want)
	}
	assertDirHolds(t, ws.Root, "sources.sql")
	assertEmptyDir(t, tmp)
	assertEmptyDir(t, home)
}

// -db with a file that does not exist yet: DuckDB creates it, relative to
// the current folder, not the workspace.
func TestRealDatabaseNewFile(t *testing.T) {
	eng := realEngine(t)
	ws := realWS(t, "")
	cwd := t.TempDir()
	t.Chdir(cwd)
	s, err := server.Start(context.Background(), eng, ws, server.Options{StopTimeout: realStopTimeout, Database: "new.duckdb"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)
	mustPost(t, s, "CREATE TABLE kept AS SELECT 5 AS k")
	s.Stop()
	got := engineSQL(t, eng, cwd, "ATTACH 'new.duckdb' AS m (READ_ONLY); SELECT k FROM m.kept;\n")
	if strings.TrimSpace(got) != "5" {
		t.Errorf("new.duckdb after stop: %q", got)
	}
	assertDirHolds(t, ws.Root, "sources.sql")
}

// A -db file in SQLite format makes DuckDB load sqlite_scanner when it
// opens the file. That must come from the tool folder, never ~/.duckdb or
// the network (#65).
func TestRealSQLiteDatabase(t *testing.T) {
	eng := realEngine(t)
	home := emptyHome(t)
	ws := realWS(t, "SELECT 1;\n")
	db := filepath.Join(ws.Root, server.Database)
	engineSQL(t, eng, ws.Root, "ATTACH '"+server.Database+"' AS m (TYPE sqlite); CREATE TABLE m.s (a INTEGER); INSERT INTO m.s VALUES (7);\n")
	head := make([]byte, 16)
	if f, err := os.Open(db); err == nil {
		_, _ = f.Read(head)
		_ = f.Close()
	}
	if !bytes.HasPrefix(head, []byte("SQLite format 3")) {
		t.Fatalf("%s is not a SQLite file: %q", db, head)
	}

	s, err := server.Start(context.Background(), eng, ws, server.Options{StopTimeout: realStopTimeout, Database: db})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)
	if body := mustPost(t, s, "SELECT a FROM s"); !strings.Contains(body, `"a":7`) {
		t.Errorf("SELECT a FROM s: %s", body)
	}
	if body := mustPost(t, s, "SELECT current_database() AS db"); !strings.Contains(body, `"db":"metis"`) {
		t.Errorf("current_database: %s", body)
	}
	s.Stop()
	assertEmptyDir(t, home)
}

// A file DuckDB cannot open fails at the ATTACH, after the preamble, naming
// the -db file as given.
func TestRealDatabaseCannotOpen(t *testing.T) {
	eng := realEngine(t)
	home := emptyHome(t)
	tmp := emptyTemp(t)
	ws := realWS(t, "SELECT 1;\n")
	t.Chdir(t.TempDir())
	if err := os.WriteFile("broken.duckdb", bytes.Repeat([]byte("not a database "), 1000), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := server.Start(context.Background(), eng, ws, server.Options{StartTimeout: 30 * time.Second, Database: "broken.duckdb"})
	if err == nil {
		t.Fatal("started on a broken file")
	}
	t.Logf("error: %v", err)
	if !strings.HasPrefix(err.Error(), "duckdb failed to open broken.duckdb") {
		t.Errorf("error does not blame broken.duckdb: %v", err)
	}
	assertEmptyDir(t, home)
	assertEmptyDir(t, tmp)
}

// The -sql files run after sources.sql, in order, and again on restart. A
// failing one stops the start, named like a failing sources.sql, with its
// text hidden.
func TestRealSQLFiles(t *testing.T) {
	eng := realEngine(t)
	ws := realWS(t, "CREATE OR REPLACE TABLE steps AS SELECT 'sources' AS step, 0 AS n;\n")
	dir := t.TempDir()
	t.Chdir(dir)
	write := func(name, sql string) {
		t.Helper()
		if err := os.WriteFile(name, []byte(sql), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir("sub dir", 0o755); err != nil {
		t.Fatal(err)
	}
	write("sub dir/b.sql", "INSERT INTO steps VALUES ('b', 1);\n")
	write("a.sql", "INSERT INTO steps VALUES ('a', 2);\n")

	ctx := context.Background()
	s, err := server.Start(ctx, eng, ws, server.Options{StopTimeout: realStopTimeout, SQL: []string{"sub dir/b.sql", "a.sql"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)
	const order = "SELECT string_agg(step, ',' ORDER BY n) AS o, count(*) AS c FROM steps"
	if body := mustPost(t, s, order); !strings.Contains(body, `{"o":"sources,b,a","c":3}`) {
		t.Errorf("order: %s", body)
	}
	write("a.sql", "INSERT INTO steps VALUES ('a again', 2);\n")
	if err := s.Restart(ctx); err != nil {
		t.Fatal(err)
	}
	if body := mustPost(t, s, order); !strings.Contains(body, `{"o":"sources,b,a again","c":3}`) {
		t.Errorf("order after restart: %s", body)
	}
	s.Stop()

	write("c.sql", "SELECT 1;\nSELECT 'TOPSECRET-value' AS x FROM no_such_table;\n")
	_, err = server.Start(ctx, eng, ws, server.Options{SQL: []string{"a.sql", "c.sql"}})
	if err == nil {
		t.Fatal("started with a failing c.sql")
	}
	t.Logf("error: %v", err)
	for _, w := range []string{"c.sql failed", "no_such_table", "Catalog Error", "<c.sql text hidden>"} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("error lacks %q", w)
		}
	}
	if strings.Contains(err.Error(), "TOPSECRET") {
		t.Errorf("error shows the text of c.sql: %v", err)
	}
}

// With no -db file, serve works in a folder it cannot write to and leaves
// it as it was.
func TestRealReadOnlyWorkspace(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs Unix permissions and a non-root user")
	}
	eng := realEngine(t)
	ws := realWS(t, "CREATE TABLE t AS SELECT 1 AS x;\n")
	if err := os.Chmod(ws.Root, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ws.Root, 0o755) })
	ro, err := workspace.Open(ws.Root)
	if err != nil {
		t.Fatal(err)
	}
	s, err := server.Start(context.Background(), eng, ro, server.Options{StopTimeout: realStopTimeout})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)
	mustPost(t, s, "CREATE TABLE u AS SELECT x + 1 AS y FROM t")
	if body := mustPost(t, s, "SELECT y FROM u"); !strings.Contains(body, `"y":2`) {
		t.Errorf("SELECT y FROM u: %s", body)
	}
	s.Stop()
	assertDirHolds(t, ws.Root, "sources.sql")
}
