package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/monyskow/metis/internal/workspace"
)

func TestMain(m *testing.M) {
	if os.Getenv(fakeEnv) == "1" {
		os.Exit(runFake())
	}
	if os.Getenv(holdTempEnv) == "1" {
		os.Exit(holdTempDir())
	}
	// One private temp root for the whole run, so no test sweeps or counts
	// what other processes left in the shared temp folder.
	root, err := os.MkdirTemp("", "metis-server-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	tempRoot = func() string { return root }
	code := m.Run()
	_ = os.RemoveAll(root)
	os.Exit(code)
}

func TestHelperProcess(t *testing.T) {
	// Entry point for the fake duckdb is TestMain; this exists so
	// -test.run=^TestHelperProcess$ selects no real tests in the child.
}

// testWS builds a workspace whose sources.sql is the given body.
func testWS(t *testing.T, sources string) *workspace.Workspace {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "sources.sql"), []byte(sources), 0o644); err != nil {
		t.Fatal(err)
	}
	ws, err := workspace.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	return ws
}

func start(t *testing.T, ws *workspace.Workspace, opt Options) *Server {
	t.Helper()
	if opt.StartTimeout == 0 {
		opt.StartTimeout = 20 * time.Second
	}
	s, err := Start(context.Background(), fakeEngine{}, ws, opt)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(s.Stop)
	return s
}

// testClient keeps no idle connections, like every client of httpserver must.
var testClient = &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}

// query posts sql with key and returns the status code.
func query(t *testing.T, s *Server, key string) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, s.URL()+"/", strings.NewReader("SELECT 1"))
	if key != "" {
		req.Header.Set(APIKeyHeader, key)
	}
	resp, err := testClient.Do(req)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode
}

func pids(t *testing.T, file string) []string {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(string(b))
}

// waitDown waits until nothing listens on the server's port.
func waitDown(t *testing.T, addr string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err != nil {
			return
		}
		_ = c.Close()
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("%s still answers", addr)
}

func TestStartServesAPI(t *testing.T) {
	dump := filepath.Join(t.TempDir(), "stdin.txt")
	ws := testWS(t, "-- fake: dumpstdin "+dump+"\n")
	s := start(t, ws, Options{})

	if s.Port() == 0 || s.Addr() != "127.0.0.1:"+strconv.Itoa(s.Port()) || s.URL() != "http://"+s.Addr() {
		t.Errorf("port %d addr %s url %s", s.Port(), s.Addr(), s.URL())
	}
	if len(s.Token()) != 64 {
		t.Errorf("token %q, want 64 hex chars", s.Token())
	}
	if !s.Running() {
		t.Error("not running")
	}
	if code := query(t, s, s.Token()); code != http.StatusOK {
		t.Errorf("with token: %d", code)
	}
	if code := query(t, s, ""); code != http.StatusUnauthorized {
		t.Errorf("without token: %d", code)
	}

	got, _ := os.ReadFile(dump)
	want := ".print " + markerSources + "\n" +
		"SET VARIABLE metis_api_key = '" + s.Token() + "';\n" +
		"SELECT httpserve_start('127.0.0.1', " + strconv.Itoa(s.Port()) + ", getvariable('metis_api_key')) AS httpserver;\n" +
		"RESET VARIABLE metis_api_key;\n" +
		".print " + markerServing + "\n"
	if !strings.HasSuffix(string(got), want) {
		t.Errorf("stdin after sources:\n%s\nwant suffix:\n%s", got, want)
	}
	assertTempDir(t, s, ws)

	s.Stop()
	if s.Running() {
		t.Error("running after Stop")
	}
	if _, err := os.Stat(s.TempDir()); err == nil {
		t.Errorf("temp folder %s left after Stop", s.TempDir())
	}
	assertOnly(t, ws.Root, "sources.sql")
	waitDown(t, s.Addr())
	s.Stop() // no-op
	if err := s.Restart(context.Background()); !errors.Is(err, ErrStopped) {
		t.Errorf("Restart after Stop = %v", err)
	}
}

func TestStartFixedPortAndToken(t *testing.T) {
	t.Setenv(foregroundEnv, "1") // the fake refuses to start when it sees this
	port, err := FreePort()
	if err != nil {
		t.Fatal(err)
	}
	s := start(t, testWS(t, ""), Options{Port: port, Token: "secret"})
	if s.Port() != port || s.Token() != "secret" {
		t.Errorf("port %d token %q", s.Port(), s.Token())
	}
	if code := query(t, s, "secret"); code != http.StatusOK {
		t.Errorf("status %d", code)
	}
}

func TestStartEnvSources(t *testing.T) {
	ws := testWS(t, "")
	pidFile := filepath.Join(t.TempDir(), "pids")
	if err := os.WriteFile(filepath.Join(ws.Root, "sources.prod.sql"), []byte("-- fake: pids "+pidFile+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	start(t, ws, Options{Env: "prod"})
	if len(pids(t, pidFile)) != 1 {
		t.Error("sources.prod.sql not read")
	}
	if _, err := Start(context.Background(), fakeEngine{}, ws, Options{Env: "missing"}); err == nil {
		t.Error("missing env: no error")
	}
}

// assertTempDir checks the engine's temp folder: under the OS temp folder,
// outside the workspace, readable by the user only, and the spill folder in
// the preamble.
func assertTempDir(t *testing.T, s *Server, ws *workspace.Workspace) {
	t.Helper()
	tmp := s.TempDir()
	fi, err := os.Stat(tmp)
	if err != nil || !fi.IsDir() {
		t.Fatalf("temp folder %s: %v", tmp, err)
	}
	if !strings.HasPrefix(filepath.Base(tmp), tempDirPrefix) || filepath.Dir(tmp) != filepath.Clean(tempRoot()) {
		t.Errorf("temp folder %s is not %s* in %s", tmp, tempDirPrefix, tempRoot())
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o700 {
		t.Errorf("temp folder mode %v, want 0700", fi.Mode().Perm())
	}
	if !strings.Contains(s.input(1), "SET temp_directory = '"+filepath.ToSlash(tmp)+"';") {
		t.Errorf("preamble does not spill to %s:\n%s", tmp, s.input(1))
	}
	if rel, err := filepath.Rel(ws.Root, tmp); err == nil && !strings.HasPrefix(rel, "..") {
		t.Errorf("temp folder %s is inside the workspace", tmp)
	}
}

// assertOnly fails unless dir holds exactly names: serve writes nothing
// into the workspace.
func assertOnly(t *testing.T, dir string, names ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	if !slices.Equal(got, names) {
		t.Errorf("%s holds %v, want %v", dir, got, names)
	}
}

// tempDirs lists the serve temp folders under the OS temp folder.
func tempDirs(t *testing.T) []string {
	t.Helper()
	dirs, err := filepath.Glob(filepath.Join(tempRoot(), tempDirPrefix+"*"))
	if err != nil {
		t.Fatal(err)
	}
	return dirs
}

// withTempDir points the serve temp root at a fresh folder for this test, so
// leftover temp folders can be counted. The TMPDIR variables follow for the
// engine process, but tempRoot is what the serve uses.
func withTempDir(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	previous := tempRoot
	tempRoot = func() string { return dir }
	t.Cleanup(func() { tempRoot = previous })
	t.Setenv("TMPDIR", dir)
	if runtime.GOOS == "windows" {
		t.Setenv("TMP", dir)
		t.Setenv("TEMP", dir)
	}
}

func TestStartErrors(t *testing.T) {
	// The error messages quote the path with the OS separator, so build it the same way.
	dbPath := filepath.Join("db", "my.duckdb")
	tests := []struct {
		name, sources, db string
		sql               []string // bodies of Options.SQL files a.sql, b.sql, ...
		want              []string
	}{
		{"sources", "SELECT 1;\n-- fake: fail 1\n", "", nil, []string{"sources.sql failed", "exit status 1", "Catalog Error: boom"}},
		{"load", "SELECT 1;\n", "", nil, []string{"duckdb failed to load httpserver", "Extension httpserver not found"}},
		{"forbid", "SELECT 1;\n", "", nil, []string{"duckdb failed to forbid new extension repositories", "cannot forbid"}},
		{"database", "SELECT 1;\n", "fake: locked", nil, []string{"duckdb failed to open " + dbPath, "exit status 1", "Conflicting lock"}},
		{"use", "SELECT 1;\n", "fake: nouse", nil, []string{"duckdb failed to make " + dbPath + " the default database", "cannot use"}},
		{"detach", "SELECT 1;\n", "fake: nodetach", nil, []string{"duckdb failed to make " + dbPath + " the default database", "cannot detach"}},
		{"first sql", "SELECT 1;\n", "", []string{"-- fake: fail 2\n", "SELECT 1;\n"}, []string{"a.sql failed", "exit status 2", "Catalog Error: boom"}},
		{"second sql", "SELECT 1;\n", "", []string{"SELECT 1;\n", "-- fake: fail 2\n"}, []string{"b.sql failed", "exit status 2"}},
		{"sql after no sources", "", "", []string{"-- fake: fail 1\n"}, []string{"a.sql failed"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			switch tt.name {
			case "load":
				t.Setenv(fakeNoLoadEnv, "1")
			case "forbid":
				t.Setenv(fakeNoForbidEnv, "1")
			}
			withTempDir(t)
			ws := testWS(t, tt.sources)
			if tt.sources == "" {
				if err := os.Remove(filepath.Join(ws.Root, "sources.sql")); err != nil {
					t.Fatal(err)
				}
			}
			cwd := t.TempDir()
			t.Chdir(cwd)
			var opt Options
			if tt.db != "" {
				if err := os.Mkdir("db", 0o755); err != nil {
					t.Fatal(err)
				}
				opt.Database = dbPath
				if err := os.WriteFile(opt.Database, []byte(tt.db), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			for i, body := range tt.sql {
				name := string(rune('a'+i)) + ".sql"
				if err := os.WriteFile(name, []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
				opt.SQL = append(opt.SQL, name)
			}
			_, err := Start(context.Background(), fakeEngine{}, ws, opt)
			if err == nil {
				t.Fatal("no error")
			}
			for _, w := range tt.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q lacks %q", err, w)
				}
			}
			if strings.Contains(err.Error(), "metis:") {
				t.Errorf("error leaks markers: %q", err)
			}
			if left := tempDirs(t); len(left) > 0 {
				t.Errorf("temp folders left after a failed start: %v", left)
			}
		})
	}
}

// No database file is named on the command line (#65; the fake refuses
// one): the engine starts in memory and attaches the database after the
// preamble, in memory by default. A restart keeps the temp folder.
func TestStartAttachesDatabaseAfterPreamble(t *testing.T) {
	withTempDir(t)
	ws := testWS(t, "SELECT 1;\n")
	s := start(t, ws, Options{})
	if err := s.Restart(context.Background()); err != nil {
		t.Fatal(err)
	}
	if dirs := tempDirs(t); len(dirs) != 1 || dirs[0] != s.TempDir() {
		t.Errorf("temp folders after restart: %v, want only %s", dirs, s.TempDir())
	}
	s.Stop()
	if dirs := tempDirs(t); len(dirs) > 0 {
		t.Errorf("temp folders after Stop: %v", dirs)
	}
	assertOnly(t, ws.Root, "sources.sql")

	in := s.input(1234)
	preamble := strings.Index(in, markerPreamble)
	attach := strings.Index(in, "ATTACH ':memory:' AS "+DatabaseName+";")
	use := strings.Index(in, "USE "+DatabaseName+";")
	detach := strings.Index(in, "DETACH "+startupDBName+";")
	sources := strings.Index(in, ".read ")
	if preamble < 0 || attach < preamble || use < attach || detach < use || sources < detach {
		t.Errorf("want preamble, ATTACH, USE, DETACH, .read in that order:\n%s", in)
	}
}

// -db: a file relative to the current folder, attached by its absolute
// path, with forward slashes.
func TestStartDatabaseFile(t *testing.T) {
	ws := testWS(t, "SELECT 1;\n")
	t.Chdir(t.TempDir())
	s := start(t, ws, Options{Database: "my.duckdb"})
	abs, err := filepath.Abs("my.duckdb")
	if err != nil {
		t.Fatal(err)
	}
	want := "ATTACH '" + filepath.ToSlash(abs) + "' AS " + DatabaseName + ";"
	if !strings.Contains(s.input(1), want) {
		t.Errorf("stdin lacks %q:\n%s", want, s.input(1))
	}
	if strings.Contains(s.input(1), "ATTACH ':memory:'") {
		t.Errorf("stdin attaches memory too:\n%s", s.input(1))
	}
}

// Without sources.sql the engine starts with no sources .read and no hide
// markers.
func TestStartWithoutSources(t *testing.T) {
	ws := testWS(t, "")
	if err := os.Remove(filepath.Join(ws.Root, "sources.sql")); err != nil {
		t.Fatal(err)
	}
	s := start(t, ws, Options{})
	if code := query(t, s, s.Token()); code != http.StatusOK {
		t.Errorf("status %d", code)
	}
	in := s.input(1)
	if strings.Contains(in, ".read ") || strings.Contains(in, "metis: hide") {
		t.Errorf("stdin reads a sources file:\n%s", in)
	}
	s.Stop()
	assertOnly(t, ws.Root)
	if err := os.WriteFile(filepath.Join(ws.Root, "sources.prod.sql"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Start(context.Background(), fakeEngine{}, ws, Options{}); err == nil || !strings.Contains(err.Error(), "-env") {
		t.Errorf("only sources.prod.sql: %v", err)
	}
}

// The SQL files run after the sources file, in the order given, each
// between hide markers, and again on every restart.
func TestStartSQLFiles(t *testing.T) {
	dir := t.TempDir()
	order := filepath.Join(dir, "order")
	ws := testWS(t, "-- fake: pids "+order+"\n")
	t.Chdir(dir)
	for _, f := range []string{"b.sql", "a.sql"} {
		if err := os.WriteFile(f, []byte("-- fake: pids "+order+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s := start(t, ws, Options{SQL: []string{"b.sql", "a.sql", "b.sql"}})
	in := s.input(1)
	last := strings.Index(in, ".print "+markerSources)
	for i, f := range []string{"b.sql", "a.sql", "b.sql"} {
		abs := filepath.ToSlash(filepath.Join(dir, f))
		read := strings.Index(in[last:], "metis: hide begin "+f+"\n")
		if read < 0 {
			t.Fatalf("file %d (%s) missing or out of order:\n%s", i, f, in)
		}
		last += read
		if !strings.HasPrefix(in[last:], "metis: hide begin "+f+"\n.output stderr\n.print metis: hide begin "+f+"\n.output\n.read '"+abs+"'\n") {
			t.Errorf("file %d is not read by its absolute path between markers:\n%s", i, in[last:])
		}
	}
	if httpCall := strings.Index(in, "httpserve_start("); httpCall < last {
		t.Errorf("httpserve_start before the SQL files:\n%s", in)
	}
	if p := pids(t, order); len(p) != 4 {
		t.Errorf("sources and SQL files ran %d times, want 4", len(p))
	}
	if err := s.Restart(context.Background()); err != nil {
		t.Fatal(err)
	}
	if p := pids(t, order); len(p) != 8 {
		t.Errorf("after restart: %d runs, want 8", len(p))
	}
	// A file gone at restart fails the restart, naming the file.
	if err := os.Remove("a.sql"); err != nil {
		t.Fatal(err)
	}
	if err := s.Restart(context.Background()); err == nil || !strings.HasPrefix(err.Error(), "a.sql failed") {
		t.Errorf("restart without a.sql: %v", err)
	}
}

// The SQL-after files run after httpserve_start, in the order given, and
// again on every restart. Start, and Restart, return only once they ran,
// even though the API answers earlier: until then the /api/ proxy must not
// forward queries (Running is false).
func TestStartSQLAfterFiles(t *testing.T) {
	dir := t.TempDir()
	order := filepath.Join(dir, "order")
	ws := testWS(t, "")
	t.Chdir(dir)
	const slow = 600 * time.Millisecond
	if err := os.WriteFile("lock.sql", []byte("-- fake: pids "+order+"\n-- fake: sleep "+slow.String()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"more.sql", "late.sql"} {
		if err := os.WriteFile(f, []byte("-- fake: pids "+order+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var log syncBuffer
	began := time.Now()
	s := start(t, ws, Options{Log: &log, SQL: []string{"more.sql"}, SQLAfter: []string{"lock.sql", "late.sql"}})
	if took := time.Since(began); took < slow {
		t.Errorf("Start returned after %s, before lock.sql ran (%s)", took, slow)
	}
	if !s.Running() {
		t.Error("not running after Start")
	}
	in := s.input(1)
	served := strings.Index(in, ".print "+markerServing+"\n")
	if served < 0 || served < strings.Index(in, "httpserve_start(") {
		t.Fatalf("no %q after httpserve_start:\n%s", markerServing, in)
	}
	last := served
	for i, f := range []string{"lock.sql", "late.sql"} {
		abs := filepath.ToSlash(filepath.Join(dir, f))
		read := strings.Index(in[last:], "metis: hide begin "+f+"\n.output stderr\n.print metis: hide begin "+f+"\n.output\n.read '"+abs+"'\n")
		if read < 0 {
			t.Fatalf("after-file %d (%s) missing, out of order or not between markers:\n%s", i, f, in[served:])
		}
		last += read
		if done := strings.Index(in[last:], ".print "+sqlAfterMarker(i)+"\n"); done < 0 {
			t.Fatalf("no %q after %s", sqlAfterMarker(i), f)
		}
	}
	if p := pids(t, order); len(p) != 3 {
		t.Errorf("SQL files ran %d times, want 3", len(p))
	}

	restarted := make(chan error, 1)
	go func() { restarted <- s.Restart(context.Background()) }()
	time.Sleep(slow / 2)
	if s.Running() {
		t.Error("running while lock.sql still runs at restart")
	}
	if err := <-restarted; err != nil {
		t.Fatal(err)
	}
	if p := pids(t, order); len(p) != 6 {
		t.Errorf("after restart: %d runs, want 6", len(p))
	}

	// A failing after-file fails the start and names the file. It failed
	// after httpserve_start (a third "httpserver started" in the log), and
	// the engine, whose API already listened, is gone.
	if err := os.WriteFile("late.sql", []byte("-- fake: fail 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := s.Restart(context.Background())
	if err == nil || !strings.HasPrefix(err.Error(), "late.sql failed") || !strings.Contains(err.Error(), "boom") {
		t.Errorf("restart with a failing late.sql: %v", err)
	}
	if n := strings.Count(log.String(), markerServing+"\n"); n != 3 {
		t.Errorf("%q printed %d times, want 3 (the failed restart started the API too):\n%s", markerServing, n, log.String())
	}
	if s.Running() {
		t.Error("running after a failed after-file")
	}
}

// The serve engine's stdin (#58): the Repositories lines first, then the
// preamble, LOAD httpserver from its repository, repositories forbidden,
// and only then the database, sources.sql and the API.
func TestInputOrder(t *testing.T) {
	ws := testWS(t, "SELECT 1;\n")
	s := &Server{eng: fakeEngine{}, root: ws.Root, sources: "sources.sql", token: "tok", tmp: &tempDir{path: "/t"},
		sql: []sqlFile{{label: "setup.sql", path: "/x/setup.sql"}}}
	in := s.input(1234)
	steps := []string{
		fakeFirst,
		"SET temp_directory = ", // the fake preamble
		".print " + markerPreamble,
		"LOAD httpserver FROM query_farm;",
		".print " + markerLoaded,
		"SET allow_extension_repositories = 'forbidden';",
		".print " + markerLocked,
		"ATTACH ':memory:' AS " + DatabaseName + ";",
		"DETACH " + startupDBName + ";",
		".read 'sources.sql'",
		".read '/x/setup.sql'",
		".print metis: sql 1 done",
		"httpserve_start(",
	}
	if !strings.HasPrefix(in, fakeFirst+"\n") {
		t.Errorf("stdin does not start with the Repositories lines:\n%s", in)
	}
	last := -1
	for _, step := range steps {
		i := strings.Index(in, step)
		if i <= last {
			t.Fatalf("%q missing or out of order:\n%s", step, in)
		}
		last = i
	}
}

func TestStartRetriesTakenPort(t *testing.T) {
	flag := filepath.Join(t.TempDir(), "bindfail")
	s := start(t, testWS(t, "-- fake: bindfail "+flag+"\n"), Options{})
	if _, err := os.Stat(flag); err != nil {
		t.Fatal("bind failure was not simulated")
	}
	if code := query(t, s, s.Token()); code != http.StatusOK {
		t.Errorf("status %d", code)
	}
}

func TestStartGivesUpOnTakenFixedPort(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	port := l.Addr().(*net.TCPAddr).Port
	_, err = Start(context.Background(), fakeEngine{}, testWS(t, ""), Options{Port: port})
	if !errors.Is(err, errBind) {
		t.Errorf("err = %v, want errBind", err)
	}
}

func TestStartTimeout(t *testing.T) {
	ws := testWS(t, "-- fake: sleep 30s\n")
	begin := time.Now()
	_, err := Start(context.Background(), fakeEngine{}, ws, Options{StartTimeout: 300 * time.Millisecond})
	if err == nil || !strings.Contains(err.Error(), "did not answer within 300ms") {
		t.Errorf("err = %v", err)
	}
	if d := time.Since(begin); d > 5*time.Second {
		t.Errorf("took %s", d)
	}
}

func TestStartContextCancel(t *testing.T) {
	ws := testWS(t, "-- fake: sleep 30s\n")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, err := Start(ctx, fakeEngine{}, ws, Options{StartTimeout: time.Minute})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v", err)
	}
}

func TestRestart(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pids")
	ws := testWS(t, "-- fake: pids "+pidFile+"\n-- fake: hang\n")
	s := start(t, ws, Options{StopTimeout: 3 * time.Second})
	port, token := s.Port(), s.Token()

	// hang: the engine ignores the end of stdin, like one busy with a query.
	// Restart must not wait for it.
	begin := time.Now()
	if err := s.Restart(context.Background()); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(begin); d > 2*time.Second {
		t.Errorf("restart took %s, waited for the graceful stop", d)
	}
	if s.Port() != port || s.Token() != token {
		t.Errorf("port %d token %q changed", s.Port(), s.Token())
	}
	if p := pids(t, pidFile); len(p) != 2 || p[0] == p[1] {
		t.Errorf("pids %v, want two different", p)
	}
	if code := query(t, s, token); code != http.StatusOK {
		t.Errorf("status %d", code)
	}
}

func TestStopKillsStuckEngine(t *testing.T) {
	s := start(t, testWS(t, "-- fake: hang\n"), Options{StopTimeout: 200 * time.Millisecond})
	begin := time.Now()
	s.Stop()
	if d := time.Since(begin); d > 5*time.Second {
		t.Errorf("stop took %s", d)
	}
	if s.Running() {
		t.Error("still running")
	}
	waitDown(t, s.Addr())
}

func TestUnexpectedExit(t *testing.T) {
	ws := testWS(t, "-- fake: exitafter 300ms\n")

	var mu sync.Mutex
	var exitErr error
	exited := make(chan struct{}, 4)
	s := start(t, ws, Options{OnExit: func(err error) {
		mu.Lock()
		exitErr = err
		mu.Unlock()
		exited <- struct{}{}
	}})

	select {
	case <-exited:
	case <-time.After(10 * time.Second):
		t.Fatal("OnExit not called")
	}
	mu.Lock()
	if exitErr == nil || !strings.Contains(exitErr.Error(), "fake: crashed") {
		t.Errorf("exit error = %v", exitErr)
	}
	mu.Unlock()
	if s.Running() {
		t.Error("Running after crash")
	}

	// Restart brings it back; Stop must not report an exit.
	if err := os.WriteFile(filepath.Join(ws.Root, "sources.sql"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := s.Restart(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !s.Running() {
		t.Error("not running after restart")
	}
	s.Stop()
	select {
	case <-exited:
		t.Error("OnExit called for Stop")
	case <-time.After(200 * time.Millisecond):
	}
}

func TestRestartAfterFailedRestart(t *testing.T) {
	ws := testWS(t, "")
	s := start(t, ws, Options{})
	src := filepath.Join(ws.Root, "sources.sql")
	if err := os.WriteFile(src, []byte("-- fake: fail 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := s.Restart(context.Background()); err == nil || !strings.Contains(err.Error(), "sources.sql failed") {
		t.Fatalf("err = %v", err)
	}
	if s.Running() {
		t.Error("running after failed restart")
	}
	if err := os.WriteFile(src, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := s.Restart(context.Background()); err != nil {
		t.Fatal(err)
	}
	if code := query(t, s, s.Token()); code != http.StatusOK {
		t.Errorf("status %d", code)
	}
}

func TestStopAbortsRestart(t *testing.T) {
	ws := testWS(t, "")
	s := start(t, ws, Options{StartTimeout: time.Minute})
	if err := os.WriteFile(filepath.Join(ws.Root, "sources.sql"), []byte("-- fake: sleep 30s\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	errc := make(chan error, 1)
	go func() { errc <- s.Restart(context.Background()) }()
	time.Sleep(300 * time.Millisecond)
	begin := time.Now()
	s.Stop()
	if d := time.Since(begin); d > 5*time.Second {
		t.Errorf("stop took %s", d)
	}
	if err := <-errc; !errors.Is(err, ErrStopped) {
		t.Errorf("Restart = %v, want ErrStopped", err)
	}
}

func TestStartRejectsBadToken(t *testing.T) {
	ws := testWS(t, "")
	for _, tok := range []string{"a'b", "a b", "a\nb", "tok\x00", "zażółć", "a;b"} {
		begin := time.Now()
		_, err := Start(context.Background(), fakeEngine{}, ws, Options{Token: tok})
		if err == nil || !strings.Contains(err.Error(), "token") {
			t.Errorf("token %q: err = %v", tok, err)
		}
		if d := time.Since(begin); d > time.Second {
			t.Errorf("token %q: took %s", tok, d)
		}
	}
}

func TestStartBlamesSourcesAfterLongOutput(t *testing.T) {
	// More stdout than the tail keeps: the preamble marker scrolls out of it.
	_, err := Start(context.Background(), fakeEngine{}, testWS(t, "-- fake: print 500\n-- fake: fail 1\n"), Options{})
	if err == nil || !strings.Contains(err.Error(), "sources.sql failed") {
		t.Errorf("err = %v", err)
	}
}

func TestExitRightAfterReady(t *testing.T) {
	// The engine dies right after answering the readiness query. Either
	// Start fails, or it succeeds and OnExit reports the exit; never a
	// silent success with a dead engine.
	for range 5 {
		exited := make(chan error, 1)
		s, err := Start(context.Background(), fakeEngine{}, testWS(t, "-- fake: exitafterfirst\n"), Options{
			StartTimeout: 10 * time.Second,
			OnExit:       func(err error) { exited <- err },
		})
		if err != nil {
			continue
		}
		select {
		case <-exited: //nolint:errcheck // only the call matters, not the exit error
		case <-time.After(5 * time.Second):
			t.Fatal("engine died after Start succeeded, OnExit not called")
		}
		if s.Running() {
			t.Error("Running after exit")
		}
		s.Stop()
	}
}

func TestStartIgnoresForeignService(t *testing.T) {
	// Something else answers 200 to everything on the port. It must not be
	// taken for the engine, whose bind then fails.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "OK")
	})}
	go func() { _ = srv.Serve(l) }()
	defer func() { _ = srv.Close() }()
	port := l.Addr().(*net.TCPAddr).Port

	s, err := Start(context.Background(), fakeEngine{}, testWS(t, ""), Options{Port: port})
	if err == nil {
		s.Stop()
		t.Fatal("foreign service taken for the engine")
	}
	if !errors.Is(err, errBind) {
		t.Errorf("err = %v, want errBind", err)
	}
}

func TestRestartMovesAutoPickedPort(t *testing.T) {
	ws := testWS(t, "")
	s := start(t, ws, Options{})
	flag := filepath.Join(t.TempDir(), "bindfail")
	// The old port stays taken for every fixed-port attempt.
	body := "-- fake: bindfailtimes " + strconv.Itoa(bindAttempts) + " " + flag + "\n"
	if err := os.WriteFile(filepath.Join(ws.Root, "sources.sql"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := s.Restart(context.Background()); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(flag); len(b) != bindAttempts {
		t.Errorf("%d bind failures, want %d", len(b), bindAttempts)
	}
	if code := query(t, s, s.Token()); code != http.StatusOK {
		t.Errorf("status %d at the new port", code)
	}
}

func TestRestartKeepsFixedPort(t *testing.T) {
	port, err := FreePort()
	if err != nil {
		t.Fatal(err)
	}
	ws := testWS(t, "")
	s := start(t, ws, Options{Port: port})
	flag := filepath.Join(t.TempDir(), "bindfail")
	body := "-- fake: bindfailtimes " + strconv.Itoa(bindAttempts) + " " + flag + "\n"
	if err := os.WriteFile(filepath.Join(ws.Root, "sources.sql"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := s.Restart(context.Background()); !errors.Is(err, errBind) {
		t.Errorf("err = %v, want errBind", err)
	}
	if s.Port() != port {
		t.Errorf("port moved from %d to %d", port, s.Port())
	}
}

func TestStepWriter(t *testing.T) {
	w := stepWriter{known: []string{markerPreamble, markerSources, sqlMarker(0)}}
	_, _ = w.Write([]byte(strings.Repeat("y", 1000) + "\nmetis: pre"))
	_, _ = w.Write([]byte("amble done\r\n" + strings.Repeat("z", 100000)))
	_, _ = w.Write([]byte("metis: sources done\n")) // tail of a long line, not a marker
	if !w.seen(markerPreamble) {
		t.Error("preamble marker split across writes not seen")
	}
	if w.seen(markerSources) {
		t.Error("marker at the end of a long line taken as a marker")
	}
	_, _ = w.Write([]byte("\nmetis: sql 1 done\nmetis: sql 2 done\n"))
	if !w.seen(sqlMarker(0)) || w.seen(sqlMarker(1)) {
		t.Error("only known markers count")
	}
}

func TestNewToken(t *testing.T) {
	a, err := NewToken()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := NewToken()
	if a == b || len(a) != 64 {
		t.Errorf("tokens %q %q", a, b)
	}
}

func TestWithoutForeground(t *testing.T) {
	got := withoutForeground([]string{"A=1", foregroundEnv + "=1", "B=2", strings.ToLower(foregroundEnv) + "=1"})
	if strings.Join(got, ",") != "A=1,B=2" {
		t.Errorf("got %v", got)
	}
	t.Setenv(foregroundEnv, "1")
	for _, kv := range withoutForeground(nil) {
		if strings.HasPrefix(kv, foregroundEnv+"=") {
			t.Error("inherited foreground setting kept")
		}
	}
}

func TestTail(t *testing.T) {
	var tl tail
	_, _ = tl.Write([]byte(strings.Repeat("a", tailSize)))
	_, _ = tl.Write([]byte("end"))
	got := tl.String()
	if len(got) != tailSize || !strings.HasSuffix(got, "end") {
		t.Errorf("len %d", len(got))
	}
}

func TestNewTransport(t *testing.T) {
	tr := NewTransport()
	if !tr.DisableKeepAlives || tr.Proxy != nil || tr.DialContext == nil {
		t.Errorf("transport %+v", tr)
	}
	if tr.ResponseHeaderTimeout != 0 {
		t.Error("long queries must not time out")
	}
}
