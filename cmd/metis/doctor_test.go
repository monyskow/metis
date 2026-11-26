package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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

// doctorDB runs doctorDatabase on root/metis.duckdb, as -db would, and
// returns its result and output.
func doctorDB(t *testing.T, eng *engine.Engine, root string) (bool, string) {
	t.Helper()
	var out strings.Builder
	sub := func(k, v string) { fmt.Fprintf(&out, "  %-18s %s\n", k, v) }
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	ok := doctorDatabase(ctx, eng, filepath.Join(root, server.Database), sub)
	return ok, out.String()
}

// Without -db, doctor says serve starts in memory, with a hint when the
// workspace has a metis.duckdb. A -db whose folder is missing is a problem.
// Without sources.sql the workspace is still fine.
func TestDoctorWorkspaceWithoutSources(t *testing.T) {
	t.Setenv(engine.HomeEnv, t.TempDir()) // no engine: the rows still show
	dir := t.TempDir()
	var stdout, stderr strings.Builder
	run(context.Background(), []string{"doctor", "-w", dir}, &stdout, &stderr)
	wantLine(t, stdout.String(), "workspace    "+dir)
	wantLine(t, stdout.String(), "  sources            none\n")
	wantLine(t, stdout.String(), "  database           in memory (metis serve -db <file> opens a file)")
	if strings.Contains(stdout.String(), "workspace    NONE") || strings.Contains(stdout.String(), "sources            MISSING") {
		t.Errorf("a folder without sources.sql reported as a problem:\n%s", &stdout)
	}

	if err := os.WriteFile(filepath.Join(dir, server.Database), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	t.Chdir(dir)
	run(context.Background(), []string{"doctor"}, &stdout, &stderr)
	wantLine(t, stdout.String(), "in memory; found metis.duckdb, check it with -db metis.duckdb\n")
	// From the parent folder with -w, the -db hint is relative to it.
	t.Chdir(filepath.Dir(dir))
	stdout.Reset()
	run(context.Background(), []string{"doctor", "-w", filepath.Base(dir)}, &stdout, &stderr)
	in := filepath.Join(filepath.Base(dir), "metis.duckdb")
	wantLine(t, stdout.String(), "in memory; found "+in+", check it with -db "+in+"\n")

	if err := os.WriteFile(filepath.Join(dir, "sources.prod.sql"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, server.Database)); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	run(context.Background(), []string{"doctor", "-w", dir}, &stdout, &stderr)
	wantLine(t, stdout.String(), "sources            MISSING: no sources.sql in "+dir+", only sources.prod.sql: pick one with -env")
}

// doctor -db without a working engine still makes the checks that need no
// engine, and says when it could not open the file.
func TestDoctorDatabaseWithoutEngine(t *testing.T) {
	t.Setenv(engine.HomeEnv, t.TempDir())
	dir := t.TempDir()
	file := filepath.Join(dir, "data.duckdb")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ db, want string }{
		{file, file + " not checked: duckdb does not run"},
		{filepath.Join(dir, "new.duckdb"), "new.duckdb none yet"},
		{filepath.Join(dir, "nope", "x.duckdb"), "CANNOT OPEN: -db " + filepath.Join(dir, "nope", "x.duckdb") + ": folder "},
		{dir, "CANNOT OPEN: -db " + dir + " is a folder"},
	} {
		var stdout, stderr strings.Builder
		run(context.Background(), []string{"doctor", "-w", dir, "-db", c.db}, &stdout, &stderr)
		wantLine(t, stdout.String(), "  database           ")
		wantLine(t, stdout.String(), c.want)
	}
}

func TestDoctorDatabaseNoFolder(t *testing.T) {
	var out strings.Builder
	sub := func(k, v string) { fmt.Fprintf(&out, "  %-18s %s\n", k, v) }
	db := filepath.Join(t.TempDir(), "nope", "x.duckdb")
	if doctorDatabase(context.Background(), nil, db, sub) {
		t.Errorf("-db in a missing folder passed:\n%s", &out)
	}
	wantLine(t, out.String(), "CANNOT OPEN: -db "+db+": folder ")
}

func wantLine(t *testing.T, out, want string) {
	t.Helper()
	if !strings.Contains(out, want) {
		t.Errorf("output has no %q:\n%s", want, out)
	}
}

func TestDoctorRepositories(t *testing.T) {
	repo := t.TempDir()
	eng := &engine.Engine{RepoDir: repo}
	run := func() (bool, string) {
		var out strings.Builder
		row := func(k, v string) { fmt.Fprintf(&out, "%-12s %s\n", k, v) }
		sub := func(k, v string) { fmt.Fprintf(&out, "  %-18s %s\n", k, v) }
		ok := doctorRepositories(eng, row, sub)
		return ok, out.String()
	}
	ok, out := run()
	if ok {
		t.Errorf("ok without the trust file:\n%s", out)
	}
	wantLine(t, out, "query_farm         MISSING")
	wantLine(t, out, "-unsigned")

	// The real trust file, as the build pins it.
	real, err := os.ReadFile(filepath.Join("..", "..", "trust", "query_farm.duckdb_extension.repo.json"))
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(repo, "query_farm.duckdb_extension.repo.json")
	if err := os.WriteFile(file, real, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(real)
	pinned := hex.EncodeToString(sum[:])
	t.Cleanup(func() { trustSHA256 = "" })
	trustSHA256 = pinned
	ok, out = run()
	if !ok {
		t.Errorf("not ok with the pinned trust file:\n%s", out)
	}
	wantLine(t, out, "trust        "+repo)
	wantLine(t, out, "query_farm         ok\n")

	// A dev build has no pin: the contents are still checked.
	trustSHA256 = ""
	if ok, out = run(); !ok {
		t.Errorf("not ok without a pin:\n%s", out)
	}
	wantLine(t, out, "query_farm         ok, 2 keys (SHA-256 not pinned in this build)")

	for name, body := range map[string]string{
		"changed": strings.Replace(string(real), "MIIB", "MIIC", 1),
		"no keys": `{"name": "query_farm", "public_keys": []}`,
		"other":   `{"name": "other", "public_keys": ["MIIB"]}`,
		"no json": "not json",
	} {
		if err := os.WriteFile(file, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, pin := range []string{pinned, ""} {
			trustSHA256 = pin
			ok, out = run()
			if name == "changed" && pin == "" {
				// Still valid JSON with two keys: only the pin catches it.
				continue
			}
			if ok {
				t.Errorf("%s, pin %q: ok:\n%s", name, pin, out)
			}
			if pin != "" {
				wantLine(t, out, "query_farm         CHANGED: SHA-256 ")
			} else {
				wantLine(t, out, "query_farm         BROKEN: ")
			}
		}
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
	wantLine(t, out, "CANNOT OPEN: -db "+filepath.Join(root, server.Database)+" is a folder")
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
	wantLine(t, out, server.Database+" CANNOT OPEN: IO Error: ")
	if strings.Contains(out, upgradeHint) {
		t.Errorf("upgrade hint for a file that is not a database:\n%s", out)
	}
}

func TestDoctorDatabaseStatError(t *testing.T) {
	skipUnlessUnixUser(t)
	root := t.TempDir()
	if err := os.Chmod(root, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(root, 0o755) })
	// No engine: a file that cannot be looked at is never opened.
	ok, out := doctorDB(t, nil, root)
	if ok {
		t.Fatalf("stat error not reported:\n%s", out)
	}
	wantLine(t, out, server.Database+" CANNOT OPEN: ")
	wantLine(t, out, "permission denied")
}

func TestOpenFailure(t *testing.T) {
	const warn = "\x1b[90mWARNING:\n\x1b[00m\x1b[90mThe 'extension_directory' setting is deprecated.\n\x1b[00m"
	for _, c := range []struct {
		name, msg, status string
		ok, hint          bool
	}{
		{
			name:   "newer storage",
			msg:    "IO Error: Trying to read a database file with version number 69, but we can only read versions between 64 and 68.\nThe database file was created with a newer version of DuckDB.\n",
			status: "CANNOT OPEN: written by a newer DuckDB",
			hint:   true,
		},
		{
			name:   "unix lock",
			msg:    `IO Error: Could not set lock on file "/w/metis.duckdb": Conflicting lock is held in /m/bin/duckdb (PID 12376) by user me. See also https://duckdb.org/docs/stable/connect/concurrency`,
			status: "in use by another process, not checked",
			ok:     true,
		},
		{
			name:   "windows lock",
			msg:    "IO Error: Cannot open file \"C:\\w\\metis.duckdb\": The process cannot access the file because it is being used by another process.\r\n\nFile is already open in \nC:\\m\\bin\\duckdb.exe (PID 4242)",
			status: "in use by another process, not checked",
			ok:     true,
		},
		{
			name:   "windows lock, localized, no process found",
			msg:    "IO Error: Cannot open file \"C:\\w\\metis.duckdb\": Der Prozess kann nicht auf die Datei zugreifen.\r\nFile is already open in \nduckdb.exe (PID 1)",
			status: "in use by another process, not checked",
			ok:     true,
		},
		{
			name:   "error after a colored warning",
			msg:    warn + "IO Error: The file \"metis.duckdb\" exists, but it is not a valid DuckDB database file!\n",
			status: `CANNOT OPEN: IO Error: The file "metis.duckdb" exists, but it is not a valid DuckDB database file!`,
		},
		{
			name:   "lock error without a holder",
			msg:    `IO Error: Could not set lock on file "/w/metis.duckdb": No locks available. See also https://duckdb.org/docs/stable/connect/concurrency`,
			status: `CANNOT OPEN: IO Error: Could not set lock on file "/w/metis.duckdb": No locks available. See also https://duckdb.org/docs/stable/connect/concurrency`,
		},
		{
			name:   "no error tag",
			msg:    "\n  exit status 1\n",
			status: "CANNOT OPEN: exit status 1",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			status, ok, hint := openFailure(c.msg)
			if status != c.status || ok != c.ok || hint != c.hint {
				t.Errorf("openFailure = %q, %v, %v; want %q, %v, %v", status, ok, hint, c.status, c.ok, c.hint)
			}
		})
	}
}

func TestContentSummary(t *testing.T) {
	for _, c := range []struct{ out, want string }{
		{"0\n", "ok, empty"},
		{"1\n", "ok, 1 object (table, view, macro, ...)"},
		{"7\n", "ok, 7 objects (tables, views, macros, ...)"},
		{"\x1b[90mWARNING:\n\x1b[00m\x1b[90mdeprecated.\n\n\x1b[00m0\n", "ok, empty"},
		{"", "ok, contents unknown"},
		{"something else\n", "ok, contents unknown"},
	} {
		if got := contentSummary(c.out); got != c.want {
			t.Errorf("contentSummary(%q) = %q, want %q", c.out, got, c.want)
		}
	}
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
