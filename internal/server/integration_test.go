package server_test

import (
	"context"
	"io"
	"net"
	"net/http"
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

// These tests run the real DuckDB with httpserver. They need METIS_HOME to
// point at a distribution folder built by scripts/build.sh.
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

func realWS(t *testing.T, sources string) *workspace.Workspace {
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

// client keeps no idle connections: httpserver serves one connection at a
// time, and an idle keep-alive connection stalls every other client for 5 s.
var client = &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}

// post runs sql through the API and returns status and body.
func post(ctx context.Context, s *server.Server, key, sql string) (int, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.URL()+"/", strings.NewReader(sql))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set(server.APIKeyHeader, key)
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), err
}

func mustPost(t *testing.T, s *server.Server, sql string) string {
	t.Helper()
	code, body, err := post(context.Background(), s, s.Token(), sql)
	if err != nil || code != http.StatusOK {
		t.Fatalf("%s: %d %v %s", sql, code, err, body)
	}
	return body
}

// Stop limits for TestRealServe: an idle engine must end on its own, on the
// closed stdin, well before Stop would kill it.
const (
	realStopTimeout = 10 * time.Second
	realCleanExit   = 5 * time.Second
)

func TestRealServe(t *testing.T) {
	eng := realEngine(t)
	ws := realWS(t, "CREATE OR REPLACE TABLE from_sources AS SELECT 42 AS answer;\n")
	ctx := context.Background()
	s, err := server.Start(ctx, eng, ws, server.Options{StopTimeout: realStopTimeout})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)

	// httpserver serves one connection at a time: an idle keep-alive
	// connection left by the readiness probe would stall this for 5 s.
	begin := time.Now()
	if body := mustPost(t, s, "SELECT answer FROM from_sources"); !strings.Contains(body, "42") {
		t.Errorf("body %q", body)
	}
	if d := time.Since(begin); d > 2*time.Second {
		t.Errorf("first query took %s", d)
	}
	if code, _, _ := post(ctx, s, "wrong", "SELECT 1"); code != http.StatusUnauthorized {
		t.Errorf("wrong token: %d", code)
	}
	if body := mustPost(t, s, "SELECT current_database() AS db"); !strings.Contains(body, "metis") {
		t.Errorf("database %q, want metis", body)
	}
	if _, err := os.Stat(filepath.Join(ws.Root, server.Database)); err == nil {
		t.Errorf("%s created without -db", server.Database)
	}
	// Spilling goes to the serve temp folder, relative paths to the
	// workspace.
	if body := mustPost(t, s, "SELECT current_setting('temp_directory') AS t"); !strings.Contains(body, filepath.ToSlash(s.TempDir())) {
		t.Errorf("temp_directory %q, want %s", body, s.TempDir())
	}
	mustPost(t, s, "CREATE TEMP TABLE session_state AS SELECT 1 AS x")

	t.Run("restart cancels a running query", func(t *testing.T) {
		port, token := s.Port(), s.Token()
		qctx, cancel := context.WithCancel(ctx)
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _, _ = post(qctx, s, token, "SELECT sum(i) FROM range(1000000000000) t(i)")
		}()
		time.Sleep(500 * time.Millisecond) // let the query start

		begin := time.Now()
		if err := s.Restart(ctx); err != nil {
			t.Fatal(err)
		}
		t.Logf("restart took %s", time.Since(begin))
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("long query still running after restart")
		}
		if s.Port() != port || s.Token() != token {
			t.Error("port or token changed")
		}
		if body := mustPost(t, s, "SELECT answer FROM from_sources"); !strings.Contains(body, "42") {
			t.Errorf("body %q", body)
		}
		if code, body, _ := post(ctx, s, token, "SELECT * FROM session_state"); code == http.StatusOK {
			t.Errorf("temp table survived the restart: %s", body)
		}
	})

	t.Run("stop", func(t *testing.T) {
		// An idle engine ends on its own when stdin closes. If it only ends
		// at StopTimeout, it was killed, and on every platform that has to
		// be noticed.
		begin := time.Now()
		s.Stop()
		if d := time.Since(begin); d >= realCleanExit {
			t.Errorf("Stop took %s, want under %s: the engine ignored the closed stdin (killed after %s)", d, realCleanExit, realStopTimeout)
		}
		if s.Running() {
			t.Error("running after Stop")
		}
		if c, err := net.DialTimeout("tcp", s.Addr(), time.Second); err == nil {
			_ = c.Close()
			t.Error("API still answers after Stop")
		}
	})
}

func TestRealSourcesError(t *testing.T) {
	eng := realEngine(t)
	ws := realWS(t, "SELECT 1;\nSELECT * FROM no_such_table;\n")
	_, err := server.Start(context.Background(), eng, ws, server.Options{})
	if err == nil {
		t.Fatal("no error")
	}
	t.Logf("error: %v", err)
	for _, w := range []string{"sources.sql failed", "no_such_table", "Catalog Error"} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("error lacks %q", w)
		}
	}
}

func TestRealSourcesErrorAfterLongOutput(t *testing.T) {
	eng := realEngine(t)
	// About 50 KB of results scroll the step markers out of any output tail.
	ws := realWS(t, ".mode list\nSELECT range FROM range(10000);\nSELECT * FROM no_such_table;\n")
	_, err := server.Start(context.Background(), eng, ws, server.Options{})
	if err == nil || !strings.Contains(err.Error(), "sources.sql failed") || !strings.Contains(err.Error(), "no_such_table") {
		t.Errorf("err = %v", err)
	}
}

func TestRealMissingHTTPServer(t *testing.T) {
	real := realEngine(t)
	// A distribution without extensions: LOAD httpserver must fail offline.
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real.Bin, filepath.Join(home, "bin", filepath.Base(real.Bin))); err != nil {
		t.Skipf("symlink: %v", err)
	}
	eng, err := engine.New(home)
	if err != nil {
		t.Fatal(err)
	}
	_, err = server.Start(context.Background(), eng, realWS(t, "SELECT 1;\n"), server.Options{})
	if err == nil {
		t.Fatal("no error")
	}
	t.Logf("error: %v", err)
	if !strings.Contains(err.Error(), "httpserver") || strings.Contains(err.Error(), "sources.sql") {
		t.Errorf("error does not blame httpserver: %v", err)
	}
}

func TestRealDatabaseLocked(t *testing.T) {
	eng := realEngine(t)
	ws := realWS(t, "")
	db := filepath.Join(t.TempDir(), "shared.duckdb")
	s, err := server.Start(context.Background(), eng, ws, server.Options{Database: db})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	// Two in-memory engines on one workspace are fine.
	other, err := server.Start(context.Background(), eng, ws, server.Options{})
	if err != nil {
		t.Fatalf("second in-memory engine: %v", err)
	}
	other.Stop()
	_, err = server.Start(context.Background(), eng, ws, server.Options{Database: db})
	if err == nil {
		t.Fatal("second engine on the same -db file started")
	}
	t.Logf("error: %v", err)
	if !strings.HasPrefix(err.Error(), "duckdb failed to open "+db) {
		t.Errorf("error does not blame %s: %v", db, err)
	}
	// Unix names the holder; Windows has its own text (see doctor's inUseTexts).
	if runtime.GOOS != "windows" && !strings.Contains(err.Error(), "Conflicting lock is held in") {
		t.Errorf("error lacks DuckDB's lock message: %v", err)
	}
}
