//go:build unix

package main

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/monyskow/metis/internal/engine"
	"github.com/monyskow/metis/internal/server"
	"github.com/monyskow/metis/internal/ui"
)

var urlRE = regexp.MustCompile(`http://127\.0\.0\.1:(\d+)/\?token=[0-9a-f]{64}`)

// e2eBinary builds metis for the end-to-end tests and returns it and the
// tool folder. It skips without METIS_HOME pointing at a folder from
// scripts/build.sh, which also extracts the UI bundle this test binary
// embeds.
func e2eBinary(t *testing.T) (bin, home string) {
	t.Helper()
	home = os.Getenv(engine.HomeEnv)
	if home == "" {
		t.Skipf("%s not set", engine.HomeEnv)
	}
	if _, err := engine.New(home); err != nil {
		t.Skipf("no usable engine: %v", err)
	}
	if !ui.Available() {
		t.Skip("UI bundle not extracted; run scripts/build.sh")
	}
	bin = filepath.Join(t.TempDir(), "metis")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin, home
}

// e2eServe is metis serve running as a subprocess.
type e2eServe struct {
	cmd    *exec.Cmd
	link   string       // as printed, with the token
	url    string       // without the token
	client *http.Client // has the cookie from the link
	banner string
	stderr *strings.Builder
	done   chan error
}

// startE2E runs bin with args in dir, with TMPDIR set to tmp, and waits
// for the UI URL in the banner.
func startE2E(t *testing.T, bin, home, dir, tmp string, args ...string) *e2eServe {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), engine.HomeEnv+"="+home, "TMPDIR="+tmp)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	s := &e2eServe{cmd: cmd, stderr: &strings.Builder{}, done: make(chan error, 1)}
	cmd.Stderr = s.stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	found := make(chan string, 1)
	var banner strings.Builder
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			banner.WriteString(sc.Text() + "\n")
			if m := urlRE.FindString(sc.Text()); m != "" {
				found <- banner.String()
				break
			}
		}
		_, _ = io.Copy(io.Discard, stdout)
		s.done <- cmd.Wait()
	}()
	select {
	case s.banner = <-found:
		s.link = urlRE.FindString(s.banner)
		s.client, s.url = openLink(t, s.link)
	case err := <-s.done:
		t.Fatalf("metis serve exited: %v\n%s", err, s.stderr)
	case <-time.After(time.Minute):
		t.Fatalf("no URL in output\n%s", s.stderr)
	}
	return s
}

func (s *e2eServe) get(t *testing.T, path string) (int, string) {
	t.Helper()
	resp, err := s.client.Get(s.url + path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// query runs sql through /api/ with the UI key from env.js, as the
// browser does.
func (s *e2eServe) query(t *testing.T, sql string) string {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, s.url+"api/", strings.NewReader(sql))
	req.Header.Set(server.APIKeyHeader, uiKey(t, s.client, s.url))
	req.Header.Set("format", "JSONCompact")
	resp, err := s.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("%s: %d %s", sql, resp.StatusCode, b)
	}
	return string(b)
}

// stop sends SIGTERM and checks a clean exit, a closed UI port and no
// engine left.
func (s *e2eServe) stop(t *testing.T) {
	t.Helper()
	out, err := exec.Command("pgrep", "-P", strconv.Itoa(s.cmd.Process.Pid)).Output()
	if err != nil {
		t.Fatalf("no engine child: %v", err)
	}
	enginePID, err := strconv.Atoi(strings.Fields(string(out))[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := s.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-s.done:
		if err != nil {
			t.Errorf("exit: %v\n%s", err, s.stderr)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("metis serve did not stop\n%s", s.stderr)
	}
	if c, err := net.DialTimeout("tcp", strings.TrimSuffix(strings.TrimPrefix(s.url, "http://"), "/"), time.Second); err == nil {
		_ = c.Close()
		t.Error("UI port still open")
	}
	if err := syscall.Kill(enginePID, 0); !errors.Is(err, syscall.ESRCH) {
		t.Errorf("engine pid %d still there: %v", enginePID, err)
	}
}

// dirNames lists dir.
func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// TestServeEndToEnd runs metis serve as a subprocess against a real engine
// on an initialized workspace.
func TestServeEndToEnd(t *testing.T) {
	bin, home := e2eBinary(t)
	if _, err := exec.LookPath("pgrep"); err != nil {
		t.Skip("pgrep not found")
	}
	ws := newWorkspace(t)
	s := startE2E(t, bin, home, ws, t.TempDir(), "serve", "-w", ws, "-no-open")
	if code, body := s.get(t, ""); code != 200 || !strings.Contains(body, "<") {
		t.Errorf("GET /: %d %.100s", code, body)
	}
	if b := s.query(t, "SELECT 6 * 7 AS answer"); !strings.Contains(b, "42") {
		t.Errorf("query: %s", b)
	}
	// Another local program, without the link.
	key := uiKey(t, s.client, s.url)
	for _, path := range []string{"", "env.js", "api/", "?token=wrong"} {
		req, _ := http.NewRequest(http.MethodGet, s.url+path, nil)
		req.Header.Set(server.APIKeyHeader, key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden || strings.Contains(string(b), key) {
			t.Errorf("GET /%s without the token: %d %.200s", path, resp.StatusCode, b)
		}
	}
	// The link still works, for another browser.
	openLink(t, s.link)
	s.stop(t)
	if token := s.link[strings.Index(s.link, "=")+1:]; strings.Contains(s.stderr.String(), token) {
		t.Errorf("stderr shows the token:\n%s", s.stderr)
	}
}

// "metis" alone in an empty folder serves it: no sources.sql, an in-memory
// database, nothing written into the folder, and the temp folder under
// TMPDIR removed on exit.
func TestServeEmptyFolder(t *testing.T) {
	bin, home := e2eBinary(t)
	if _, err := exec.LookPath("pgrep"); err != nil {
		t.Skip("pgrep not found")
	}
	dir, tmp := t.TempDir(), t.TempDir()
	s := startE2E(t, bin, home, dir, tmp, "-no-open")
	for _, want := range []string{"sources    none\n", "database   in memory\n", "temp       " + tmp + "/metis-serve-"} {
		if !strings.Contains(s.banner, want) {
			t.Errorf("banner lacks %q:\n%s", want, s.banner)
		}
	}
	if b := s.query(t, "CREATE TABLE t AS SELECT 42 AS answer"); !strings.Contains(b, "1") {
		t.Errorf("create: %s", b)
	}
	if b := s.query(t, "SELECT current_database(), answer FROM t"); !strings.Contains(b, `"metis",42`) {
		t.Errorf("query: %s", b)
	}
	s.stop(t)
	if names := dirNames(t, dir); len(names) > 0 {
		t.Errorf("serve wrote into the folder: %v", names)
	}
	if names := dirNames(t, tmp); len(names) > 0 {
		t.Errorf("left in TMPDIR: %v", names)
	}
}

// -db creates the file relative to the current folder; -sql files run in
// order after sources.sql; an existing metis.duckdb without -db gets the
// hint and stays closed.
func TestServeDatabaseAndSQL(t *testing.T) {
	bin, home := e2eBinary(t)
	if _, err := exec.LookPath("pgrep"); err != nil {
		t.Skip("pgrep not found")
	}
	ws := t.TempDir()
	for name, body := range map[string]string{
		"sources.sql":   "CREATE OR REPLACE TABLE steps AS SELECT 'sources' AS step, 0 AS n;\n",
		server.Database: "",
	} {
		if err := os.WriteFile(filepath.Join(ws, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cwd := t.TempDir()
	if err := os.Mkdir(filepath.Join(cwd, "db"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"b.sql": "INSERT INTO steps VALUES ('b', 1);\n",
		"a.sql": "INSERT INTO steps VALUES ('a', 2);\nCREATE OR REPLACE TABLE kept AS SELECT 7 AS k;\n",
	} {
		if err := os.WriteFile(filepath.Join(cwd, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s := startE2E(t, bin, home, cwd, t.TempDir(), "serve", "-w", ws, "-no-open", "-db", "db/new.duckdb", "-sql", "b.sql", "-sql", "a.sql")
	resolved, err := filepath.EvalSymlinks(cwd) // the process sees /private/var on macOS
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(s.banner, "database   "+filepath.Join(resolved, "db", "new.duckdb")+"\n") {
		t.Errorf("banner lacks the database:\n%s", s.banner)
	}
	if b := s.query(t, "SELECT string_agg(step, ',' ORDER BY n) FROM steps"); !strings.Contains(b, `"sources,b,a"`) {
		t.Errorf("order: %s", b)
	}
	s.stop(t)
	if _, err := os.Stat(filepath.Join(cwd, "db", "new.duckdb")); err != nil {
		t.Errorf("-db file not created: %v", err)
	}
	if fi, err := os.Stat(filepath.Join(ws, server.Database)); err != nil || fi.Size() != 0 {
		t.Errorf("%s was opened without -db: %v", server.Database, err)
	}

	// Without -db: the hint, and a failing -sql file stops the start.
	if err := os.WriteFile(filepath.Join(cwd, "bad.sql"), []byte("SELECT 'TOPSECRET-1234' FROM nope;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "serve", "-w", ws, "-no-open", "-sql", "bad.sql")
	cmd.Dir = cwd
	cmd.Env = append(os.Environ(), engine.HomeEnv+"="+home)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != exitFailed {
		t.Errorf("failing -sql: %v, want exit %d\n%s", err, exitFailed, out)
	}
	// The workspace is not below the current folder: the hint is absolute.
	old := filepath.Join(ws, server.Database)
	for _, want := range []string{"found " + old + ", not opened; use -db " + old + "\n", "metis: bad.sql failed", "<bad.sql text hidden>"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(string(out), "TOPSECRET") {
		t.Errorf("output shows the text of bad.sql:\n%s", out)
	}
}
