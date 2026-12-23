package uiserver

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/monyskow/metis/internal/engine"
	"github.com/monyskow/metis/internal/server"
	"github.com/monyskow/metis/internal/ui"
	"github.com/monyskow/metis/internal/workspace"
)

// These tests run the real DuckDB with httpserver. They need METIS_HOME to
// point at a distribution folder built by scripts/build.sh.
func realServer(t *testing.T) *server.Server {
	t.Helper()
	return realServerWith(t, server.Options{})
}

// realServerWith is realServer with opt; StopTimeout is set here.
func realServerWith(t *testing.T, opt server.Options) *server.Server {
	t.Helper()
	home := os.Getenv(engine.HomeEnv)
	if home == "" {
		t.Skipf("%s not set", engine.HomeEnv)
	}
	eng, err := engine.New(home)
	if err != nil {
		t.Skipf("no usable engine: %v", err)
	}
	root := t.TempDir()
	sources := "CREATE OR REPLACE TABLE from_sources AS SELECT 42 AS answer;\n"
	if err := os.WriteFile(filepath.Join(root, "sources.sql"), []byte(sources), 0o644); err != nil {
		t.Fatal(err)
	}
	ws, err := workspace.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	opt.StopTimeout = 2 * time.Second
	s, err := server.Start(context.Background(), eng, ws, opt)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)
	return s
}

func TestRealProxy(t *testing.T) {
	s := realServer(t)
	h, err := New(fstest.MapFS{"index.html": {Data: []byte("<html>")}}, s, Options{MaxResponseBytes: 64 << 10})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(h)
	defer ts.Close()
	query := func(key, sql string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/", strings.NewReader(sql))
		req.Header.Set(server.APIKeyHeader, key)
		req.Header.Set("format", "JSONCompact")
		addToken(h, req)
		resp, err := http.DefaultClient.Do(req) // keeps alive towards the proxy, like a browser
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	begin := time.Now()
	for range 3 {
		if code, body := query(h.Key(), "SELECT answer FROM from_sources"); code != 200 || !strings.Contains(body, "42") {
			t.Fatalf("%d %s", code, body)
		}
	}
	if d := time.Since(begin); d > 3*time.Second {
		t.Errorf("three queries took %s: the proxy keeps engine connections alive", d)
	}
	if code, _ := query(s.Token(), "SELECT 1"); code != http.StatusForbidden {
		t.Errorf("engine token accepted by the proxy: %d", code)
	}
	code, body := query(h.Key(), "SELEC nope")
	if code != http.StatusInternalServerError || !strings.Contains(body, "syntax error") {
		t.Errorf("DuckDB error: %d %s", code, body)
	}
	code, body = query(h.Key(), "SELECT range FROM range(100000)")
	if code != http.StatusInternalServerError || !strings.Contains(body, "LIMIT") || !strings.Contains(body, "64 KB") {
		t.Errorf("over the cap: %d %s", code, body)
	}
	if code, body := query(h.Key(), "SELECT 'still alive' AS s"); code != 200 || !strings.Contains(body, "still alive") {
		t.Errorf("after the cap: %d %s", code, body)
	}

	if err := s.Restart(context.Background()); err != nil {
		t.Fatal(err)
	}
	if code, body := query(h.Key(), "SELECT answer FROM from_sources"); code != 200 || !strings.Contains(body, "42") {
		t.Errorf("after restart: %d %s", code, body)
	}

	s.Stop()
	code, body = query(h.Key(), "SELECT 1")
	if code != http.StatusBadGateway || !strings.Contains(body, "engine") {
		t.Errorf("engine stopped: %d %s", code, body)
	}
}

// TestRealHoldUI serves the real UI against the real engine for manual or
// headless-browser checks:
//
//	METIS_UI_HOLD=127.0.0.1:5522 go test ./internal/uiserver -run HoldUI -v -timeout 0
func TestRealHoldUI(t *testing.T) {
	addr := os.Getenv("METIS_UI_HOLD")
	if addr == "" {
		t.Skip("METIS_UI_HOLD not set")
	}
	if !ui.Available() {
		t.Skip("Duck-UI bundle not embedded; run scripts/build.sh")
	}
	s := realServer(t)
	maxBytes, _ := strconv.ParseInt(os.Getenv("METIS_UI_MAX_BYTES"), 10, 64)
	// METIS_UI_KEY keeps the UI key stable across runs; "" = a random one.
	h, err := New(ui.FS(), s, Options{Log: os.Stderr, MaxResponseBytes: maxBytes, Key: os.Getenv("METIS_UI_KEY")})
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	secs, _ := strconv.Atoi(os.Getenv("METIS_UI_HOLD_SECONDS"))
	if secs <= 0 {
		secs = 300
	}
	if csp := os.Getenv("METIS_UI_CSP"); csp != "" {
		h.headers["Content-Security-Policy"] = csp // to try out directives
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Logf("%s %s", r.Method, r.URL.Path)
		h.ServeHTTP(w, r)
	})}
	go func() { _ = srv.Serve(l) }()
	t.Logf("UI on %s for %d s, engine %s", h.Link(l.Addr().String()), secs, s.URL())
	time.Sleep(time.Duration(secs) * time.Second)
	_ = srv.Close()
}
