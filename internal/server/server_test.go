package server

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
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
	os.Exit(m.Run())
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
		"RESET VARIABLE metis_api_key;\n"
	if !strings.HasSuffix(string(got), want) {
		t.Errorf("stdin after sources:\n%s\nwant suffix:\n%s", got, want)
	}
	if _, err := os.Stat(filepath.Join(ws.Root, workspace.TempDir)); err != nil {
		t.Errorf("tmp/ not created: %v", err)
	}

	s.Stop()
	if s.Running() {
		t.Error("running after Stop")
	}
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

func TestStartErrors(t *testing.T) {
	tests := []struct {
		name, sources, db string
		want              []string
	}{
		{"sources", "SELECT 1;\n-- fake: fail 1\n", "", []string{"sources.sql failed", "exit status 1", "Catalog Error: boom"}},
		{"load", "SELECT 1;\n", "", []string{"duckdb failed to load httpserver", "Extension httpserver not found"}},
		{"forbid", "SELECT 1;\n", "", []string{"duckdb failed to forbid new extension repositories", "cannot forbid"}},
		{"database", "SELECT 1;\n", "fake: locked", []string{"duckdb failed to open " + Database, "exit status 1", "Conflicting lock"}},
		{"default", "SELECT 1;\n", "fake: nouse", []string{"duckdb failed to make " + Database + " the default database", "cannot use"}},
		{"boot", "SELECT 1;\n", "fake: nodetach", []string{"duckdb failed to switch from its boot database to " + Database, "cannot detach"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			switch tt.name {
			case "load":
				t.Setenv(fakeNoLoadEnv, "1")
			case "forbid":
				t.Setenv(fakeNoForbidEnv, "1")
			}
			ws := testWS(t, tt.sources)
			if tt.db != "" {
				if err := os.WriteFile(filepath.Join(ws.Root, Database), []byte(tt.db), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			_, err := Start(context.Background(), fakeEngine{}, ws, Options{})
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
			assertNoBootDirs(t, ws)
		})
	}
}

// assertNoBootDirs fails if an engine's boot folder is left in tmp/.
func assertNoBootDirs(t *testing.T, ws *workspace.Workspace) {
	t.Helper()
	left, err := filepath.Glob(filepath.Join(ws.Root, workspace.TempDir, "engine-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(left) > 0 {
		t.Errorf("boot folders left: %v", left)
	}
}

// The database is attached after the preamble, never named on the command
// line (#65), and every engine gets its own boot folder, removed when it ends.
func TestStartAttachesDatabaseAfterPreamble(t *testing.T) {
	ws := testWS(t, "SELECT 1;\n")
	s := start(t, ws, Options{})
	boots, _ := filepath.Glob(filepath.Join(ws.Root, workspace.TempDir, "engine-*"))
	if len(boots) != 1 {
		t.Errorf("boot folders while running: %v, want one", boots)
	}
	if err := s.Restart(context.Background()); err != nil {
		t.Fatal(err)
	}
	boots2, _ := filepath.Glob(filepath.Join(ws.Root, workspace.TempDir, "engine-*"))
	if len(boots2) != 1 || slices.Equal(boots, boots2) {
		t.Errorf("boot folders after restart: %v, before: %v; want one new one", boots2, boots)
	}
	// tmp/ deleted while serve runs (git clean -fdX): Restart still works.
	if err := os.RemoveAll(filepath.Join(ws.Root, workspace.TempDir)); err != nil {
		t.Fatal(err)
	}
	if err := s.Restart(context.Background()); err != nil {
		t.Fatalf("restart without tmp/: %v", err)
	}
	s.Stop()
	assertNoBootDirs(t, ws)

	in := s.input(1234)
	preamble := strings.Index(in, markerPreamble)
	attach := strings.Index(in, "ATTACH '"+Database+"' AS "+DatabaseName+";")
	use := strings.Index(in, "USE "+DatabaseName+";")
	sources := strings.Index(in, ".read ")
	if preamble < 0 || attach < preamble || use < attach || sources < use {
		t.Errorf("want preamble, ATTACH, USE, .read in that order:\n%s", in)
	}
}

// The serve engine's stdin (#58): the Repositories lines first, then the
// preamble, LOAD httpserver from its repository, repositories forbidden,
// and only then the database, sources.sql and the API.
func TestInputOrder(t *testing.T) {
	ws := testWS(t, "SELECT 1;\n")
	s := &Server{eng: fakeEngine{}, root: ws.Root, sources: "sources.sql", token: "tok"}
	in := s.input(1234)
	steps := []string{
		fakeFirst,
		"SET temp_directory = ", // the fake preamble
		".print " + markerPreamble,
		"LOAD httpserver FROM query_farm;",
		".print " + markerLoaded,
		"SET allow_extension_repositories = 'forbidden';",
		".print " + markerLocked,
		"DETACH " + DatabaseName + ";",
		"ATTACH '" + Database + "' AS " + DatabaseName + ";",
		".read ",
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
		case <-exited:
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

func TestRemoveStaleBootDirs(t *testing.T) {
	tmp := t.TempDir()
	now := time.Now()
	mk := func(name string, age time.Duration) string {
		d := filepath.Join(tmp, name)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, DatabaseName), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(d, now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
		return d
	}
	stale := mk(bootDirPrefix+"1", staleBootAge+time.Minute)
	young := mk(bootDirPrefix+"2", time.Second) // a serve starting right now
	other := mk("keep", staleBootAge+time.Minute)
	removeStaleBootDirs(tmp, now)
	for d, want := range map[string]bool{stale: false, young: true, other: true} {
		if _, err := os.Stat(d); (err == nil) != want {
			t.Errorf("%s: exists %v, want %v", filepath.Base(d), err == nil, want)
		}
	}
}

func TestStepWriter(t *testing.T) {
	var w stepWriter
	_, _ = w.Write([]byte(strings.Repeat("y", 1000) + "\nmetis: pre"))
	_, _ = w.Write([]byte("amble done\r\n" + strings.Repeat("z", 100000)))
	_, _ = w.Write([]byte("metis: sources done\n")) // tail of a long line, not a marker
	if !w.seen(markerPreamble) {
		t.Error("preamble marker split across writes not seen")
	}
	if w.seen(markerSources) {
		t.Error("marker at the end of a long line taken as a marker")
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
