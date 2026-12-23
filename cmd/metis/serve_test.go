package main

import (
	"bytes"
	"context"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/monyskow/metis/internal/engine"
	"github.com/monyskow/metis/internal/server"
	"github.com/monyskow/metis/internal/workspace"
)

// withUI replaces the embedded bundle for one test.
func withUI(t *testing.T, fsys fs.FS) {
	t.Helper()
	old := uiFS
	uiFS = func() fs.FS { return fsys }
	t.Cleanup(func() { uiFS = old })
}

var fakeUI = fstest.MapFS{"index.html": {Data: []byte("<html>")}}

func newWorkspace(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if _, err := workspace.Init(dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

// freePort returns a loopback port that was free a moment ago.
func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().(*net.TCPAddr).Port
}

func TestServeArgs(t *testing.T) {
	withUI(t, fakeUI)
	ws := newWorkspace(t)
	file := filepath.Join(t.TempDir(), "file.txt")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	envOnly := t.TempDir()
	if err := os.WriteFile(filepath.Join(envOnly, "sources.prod.sql"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	sqlFile := filepath.Join(t.TempDir(), "setup.sql")
	if err := os.WriteFile(sqlFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(t.TempDir(), "nope")
	tests := []struct {
		name       string
		args       []string
		wantCode   int
		wantStderr string
	}{
		{name: "help", args: []string{"-h"}, wantCode: exitOK, wantStderr: "-no-open"},
		{name: "bad flag", args: []string{"-nope"}, wantCode: exitUsage},
		{name: "host flag is absent", args: []string{"-host", "0.0.0.0"}, wantCode: exitUsage, wantStderr: "-host"},
		{name: "positional", args: []string{"-w", ws, "extra"}, wantCode: exitUsage, wantStderr: `takes no arguments, got "extra"`},
		{name: "port not a number", args: []string{"-port", "x"}, wantCode: exitUsage, wantStderr: "-port"},
		{name: "port negative", args: []string{"-w", ws, "-port", "-1"}, wantCode: exitUsage, wantStderr: "bad -port -1"},
		{name: "port too big", args: []string{"-w", ws, "-port", "70000"}, wantCode: exitUsage, wantStderr: "bad -port 70000"},
		{name: "max rows negative", args: []string{"-w", ws, "-max-rows", "-5"}, wantCode: exitUsage, wantStderr: "bad -max-rows -5"},
		{name: "max rows too big", args: []string{"-w", ws, "-max-rows", "9223372036854775807"}, wantCode: exitUsage, wantStderr: "bad -max-rows 9223372036854775807"},
		{name: "max rows not a number", args: []string{"-w", ws, "-max-rows", "lots"}, wantCode: exitUsage, wantStderr: "-max-rows"},
		{name: "workspace missing", args: []string{"-w", missing}, wantCode: exitUsage, wantStderr: "does not exist"},
		{name: "workspace is a file", args: []string{"-w", file}, wantCode: exitUsage, wantStderr: "is not a folder"},
		{name: "missing env", args: []string{"-w", ws, "-env", "prod"}, wantCode: exitUsage, wantStderr: "sources.prod.sql"},
		{name: "only env files", args: []string{"-w", envOnly}, wantCode: exitUsage, wantStderr: "only sources.prod.sql: pick one with -env"},
		{name: "db folder missing", args: []string{"-w", ws, "-db", filepath.Join(missing, "x.duckdb")}, wantCode: exitUsage, wantStderr: "folder " + missing + " does not exist"},
		{name: "db is a folder", args: []string{"-w", ws, "-db", ws}, wantCode: exitUsage, wantStderr: "is a folder, want a database file"},
		{name: "db parent is a file", args: []string{"-w", ws, "-db", filepath.Join(file, "x.duckdb")}, wantCode: exitUsage, wantStderr: file + " is not a folder"},
		{name: "db below a file", args: []string{"-w", ws, "-db", filepath.Join(file, "sub", "x.duckdb")}, wantCode: exitUsage, wantStderr: ": " + file + " is not a folder"},
		{name: "db with a line break", args: []string{"-w", ws, "-db", "a\nb.duckdb"}, wantCode: exitUsage, wantStderr: "must not contain a line break"},
		{name: "sql with a quote", args: []string{"-w", ws, "-sql", "it's.sql"}, wantCode: exitUsage, wantStderr: "must not contain a quote"},
		{name: "sql missing", args: []string{"-w", ws, "-sql", sqlFile, "-sql", missing}, wantCode: exitUsage, wantStderr: "-sql " + missing + " not found"},
		{name: "sql is a folder", args: []string{"-w", ws, "-sql", ws}, wantCode: exitUsage, wantStderr: "is a folder, want a SQL file"},
		{name: "sql with a line break", args: []string{"-w", ws, "-sql", "a\nb.sql"}, wantCode: exitUsage, wantStderr: "line break"},
		{name: "sql-after missing", args: []string{"-w", ws, "-sql-after", missing}, wantCode: exitUsage, wantStderr: "-sql-after " + missing + " not found"},
		{name: "sql-after with a quote", args: []string{"-w", ws, "-sql-after", "it's.sql"}, wantCode: exitUsage, wantStderr: "-sql-after \"it's.sql\": the path must not contain a quote"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(context.Background(), append([]string{"serve"}, tt.args...), &stdout, &stderr)
			if code != tt.wantCode {
				t.Errorf("code = %d, want %d (stderr: %s)", code, tt.wantCode, &stderr)
			}
			if !strings.Contains(stderr.String(), tt.wantStderr) {
				t.Errorf("stderr = %q, want containing %q", &stderr, tt.wantStderr)
			}
		})
	}
}

// What passes the argument checks gets as far as the engine: with no
// engine in METIS_HOME, exit 1 with "duckdb not found" proves serve
// accepted it.
func TestServeAcceptedArgs(t *testing.T) {
	withUI(t, fakeUI)
	t.Setenv(engine.HomeEnv, t.TempDir())
	empty := t.TempDir()
	parent := t.TempDir()
	withDB := filepath.Join(parent, "my ws")
	if err := os.Mkdir(withDB, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(withDB, server.Database), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	sqlFile := filepath.Join(t.TempDir(), "setup.sql")
	if err := os.WriteFile(sqlFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	newDB := filepath.Join(t.TempDir(), "new.duckdb")
	hint := func(p string) string { return "found " + p + ", not opened; use -db " + p + "\n" }
	inWS := shellQuote(filepath.Join("my ws", server.Database), runtime.GOOS)
	tests := []struct {
		name     string
		dir      string // current folder
		args     []string
		wantHint string // "" = no hint
	}{
		{name: "no args", dir: empty},
		{name: "flag first", dir: empty, args: []string{"-no-open", "-port", "0"}},
		{name: "serve without sources.sql", dir: empty, args: []string{"serve"}},
		{name: "initialized workspace", dir: empty, args: []string{"serve", "-w", newWorkspace(t)}},
		{name: "new -db file and -sql", dir: empty, args: []string{"-db", newDB, "-sql", sqlFile, "-sql", sqlFile}},
		{name: "relative -db", dir: withDB, args: []string{"-db", server.Database}},
		{name: "metis.duckdb without -db", dir: withDB, wantHint: hint(server.Database)},
		// -db is relative to the current folder, so the hint must be too.
		{name: "metis.duckdb in -w below", dir: parent, args: []string{"-w", "my ws"}, wantHint: hint(inWS)},
		{name: "metis.duckdb in -w elsewhere", dir: empty, args: []string{"-w", withDB},
			wantHint: hint(shellQuote(filepath.Join(withDB, server.Database), runtime.GOOS))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Chdir(tt.dir)
			var stdout, stderr bytes.Buffer
			code := run(context.Background(), tt.args, &stdout, &stderr)
			if code != exitFailed || !strings.Contains(stderr.String(), "duckdb not found") {
				t.Errorf("code = %d, want %d and no engine (stderr: %s)", code, exitFailed, &stderr)
			}
			got := strings.Contains(stderr.String(), "metis: found ")
			if got != (tt.wantHint != "") || !strings.Contains(stderr.String(), tt.wantHint) {
				t.Errorf("stderr = %q, want hint %q", &stderr, tt.wantHint)
			}
		})
	}
	if _, err := os.Stat(newDB); err == nil {
		t.Errorf("%s created before the engine started", newDB)
	}
	if names, _ := os.ReadDir(empty); len(names) > 0 {
		t.Errorf("serve wrote into the current folder: %v", names)
	}
}

func TestShellQuote(t *testing.T) {
	tests := []struct{ in, goos, want string }{
		{"metis.duckdb", "linux", "metis.duckdb"},
		{"ws/metis.duckdb", "darwin", "ws/metis.duckdb"},
		{`D:\data\metis.duckdb`, "windows", `D:\data\metis.duckdb`},
		{"my ws/metis.duckdb", "linux", "'my ws/metis.duckdb'"},
		{"it's/metis.duckdb", "linux", `'it'\''s/metis.duckdb'`},
		{"$HOME/metis.duckdb", "darwin", "'$HOME/metis.duckdb'"},
		{`C:\Users\Jan Kowalski\metis.duckdb`, "windows", `"C:\Users\Jan Kowalski\metis.duckdb"`},
		{`C:\Users\Łukasz\metis.duckdb`, "windows", `"C:\Users\Łukasz\metis.duckdb"`},
	}
	for _, tt := range tests {
		if got := shellQuote(tt.in, tt.goos); got != tt.want {
			t.Errorf("shellQuote(%q, %s) = %s, want %s", tt.in, tt.goos, got, tt.want)
		}
	}
}

func TestWarnToolFolder(t *testing.T) {
	tool, other := t.TempDir(), t.TempDir()
	var out bytes.Buffer
	warnToolFolder(other, tool, &out)
	if out.Len() > 0 {
		t.Errorf("warning for another folder: %s", &out)
	}
	// The same folder through another path still counts.
	warnToolFolder(filepath.Join(tool, "."), tool+string(filepath.Separator), &out)
	if !strings.Contains(out.String(), "is the metis tool folder") {
		t.Errorf("no warning for the tool folder: %q", &out)
	}
}

func TestBanner(t *testing.T) {
	got := banner("/ws", "", "", nil, nil, "/tmp/metis-serve-1", memoryBanner(40e9), "http://127.0.0.1:1/?token=ab12")
	want := "workspace  /ws\nsources    none\ndatabase   in memory\ntemp       /tmp/metis-serve-1\n" +
		"memory     restart above 40.0 GB, DuckDB memory_limit 30.0 GB\nui         http://127.0.0.1:1/?token=ab12\n"
	if got != want {
		t.Errorf("banner:\n%s\nwant:\n%s", got, want)
	}
	abs, _ := filepath.Abs("x.duckdb")
	got = banner("/ws", "sources.sql", "x.duckdb", []string{"a.sql", "b.sql"}, []string{"lock.sql"}, "/t", memoryBanner(0), "u")
	for _, w := range []string{"sources    sources.sql\n", "sql        a.sql\nsql        b.sql\nsql-after  lock.sql\n", "database   " + abs + "\n", "memory     no limit (-max-memory 0)"} {
		if !strings.Contains(got, w) {
			t.Errorf("banner lacks %q:\n%s", w, got)
		}
	}
}

func TestServeMissingUI(t *testing.T) {
	withUI(t, fstest.MapFS{})
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"serve", "-w", newWorkspace(t)}, &stdout, &stderr)
	if code != exitFailed {
		t.Errorf("code = %d, want %d", code, exitFailed)
	}
	if !strings.Contains(stderr.String(), "build it with scripts/build.sh") {
		t.Errorf("stderr = %q", &stderr)
	}
}

func TestServeBusyPort(t *testing.T) {
	withUI(t, fakeUI)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"serve", "-w", newWorkspace(t), "-port", port}, &stdout, &stderr)
	if code != exitUsage {
		t.Errorf("code = %d, want %d", code, exitUsage)
	}
	for _, want := range []string{"127.0.0.1:" + port, "pick another -port"} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("stderr = %q, want containing %q", &stderr, want)
		}
	}
}

// Without an engine, serve exits 1, as run does. It fails after taking the
// UI port and must give it back.
func TestServeNoEngineFreesPort(t *testing.T) {
	withUI(t, fakeUI)
	t.Setenv(engine.HomeEnv, t.TempDir())
	port := freePort(t)

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"serve", "-w", newWorkspace(t), "-port", strconv.Itoa(port)}, &stdout, &stderr)
	if code != exitFailed {
		t.Errorf("code = %d, want %d (stderr: %s)", code, exitFailed, &stderr)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
	if err != nil {
		t.Fatalf("port still taken: %v", err)
	}
	_ = ln.Close()
}

var keyRE = regexp.MustCompile(`"DUCK_UI_EXTERNAL_API_KEY":\s*"([^"]+)"`)

// openLink opens the link serve printed and returns a client that has the
// cookie, as the browser does, and the address of the UI without the token.
func openLink(t *testing.T, link string) (client *http.Client, url string) {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client = &http.Client{Jar: jar, Timeout: 30 * time.Second}
	resp, err := client.Get(link)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	url = resp.Request.URL.String()
	if resp.StatusCode != http.StatusOK || strings.Contains(url, "token") {
		t.Fatalf("the link gave %d at %s", resp.StatusCode, url)
	}
	return client, url
}

// uiKey returns the UI key the browser gets from env.js of the UI at url.
// The key is new on every start and stored nowhere.
func uiKey(t *testing.T, client *http.Client, url string) string {
	t.Helper()
	resp, err := client.Get(url + "env.js")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	m := keyRE.FindSubmatch(b)
	if resp.StatusCode != http.StatusOK || m == nil {
		t.Fatalf("GET /env.js: %d %.300s", resp.StatusCode, b)
	}
	return string(m[1])
}

func TestBrowserCommand(t *testing.T) {
	const url = "http://127.0.0.1:1234/?token=ab12"
	tests := map[string][]string{
		"darwin":  {"open", url},
		"linux":   {"xdg-open", url},
		"freebsd": {"xdg-open", url},
		"windows": {"rundll32", "url.dll,FileProtocolHandler", url},
	}
	for goos, want := range tests {
		if got := browserCommand(goos, url); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %v, want %v", goos, got, want)
		}
	}
}

// The message about a browser that does not open goes to stderr, which may be
// a log file: it must not carry the link's token.
func TestOpenBrowserFailureHidesLink(t *testing.T) {
	const link = "http://127.0.0.1:1234/?token=ab12"
	fail := func(t *testing.T, want string) {
		t.Helper()
		var out bytes.Buffer
		openBrowserOrAdvise(link, &out)
		if got := out.String(); !strings.Contains(got, "could not open a browser") || !strings.Contains(got, want) {
			t.Errorf("message %q, want containing %q", got, want)
		}
		if got := out.String(); strings.Contains(got, "ab12") || strings.Contains(got, "127.0.0.1") {
			t.Errorf("message shows the link: %q", got)
		}
	}
	opener := browserCommand(runtime.GOOS, link)[0]
	t.Run("no opener", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		fail(t, opener)
	})
	t.Run("opener fails", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("needs a shell script as the opener")
		}
		dir := t.TempDir()
		script := "#!/bin/sh\necho \"cannot open $1\" >&2\nexit 3\n"
		if err := os.WriteFile(filepath.Join(dir, opener), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", dir)
		fail(t, "exit status 3")
	})
}

func TestReadRestartKey(t *testing.T) {
	if readRestartKey(nil, io.Discard) != nil {
		t.Error("nil reader gives a channel")
	}
	ch := readRestartKey(strings.NewReader("x\n  r  \n"), io.Discard)
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("no restart for r")
	}
	select {
	case <-ch:
		t.Error("second restart without a second r")
	case <-time.After(50 * time.Millisecond):
	}
}

func TestEngineRefEmpty(t *testing.T) {
	var e engineRef
	if e.Running() || e.Addr() != "" || e.Token() != "" {
		t.Error("empty engineRef looks alive")
	}
}
