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
	"github.com/monyskow/metis/internal/uiserver"
)

var urlRE = regexp.MustCompile(`http://127\.0\.0\.1:(\d+)/`)

// TestServeEndToEnd runs metis serve as a subprocess against a real engine.
// It needs METIS_HOME pointing at a folder from scripts/build.sh, which also
// extracts the UI bundle this test binary embeds.
func TestServeEndToEnd(t *testing.T) {
	home := os.Getenv(engine.HomeEnv)
	if home == "" {
		t.Skipf("%s not set", engine.HomeEnv)
	}
	if _, err := engine.New(home); err != nil {
		t.Skipf("no usable engine: %v", err)
	}
	if !ui.Available() {
		t.Skip("UI bundle not extracted; run scripts/build.sh")
	}
	if _, err := exec.LookPath("pgrep"); err != nil {
		t.Skip("pgrep not found")
	}

	bin := filepath.Join(t.TempDir(), "metis")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	ws := newWorkspace(t)

	cmd := exec.Command(bin, "serve", "-w", ws, "-no-open")
	cmd.Env = append(os.Environ(), engine.HomeEnv+"="+home)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
	})

	// Wait for the banner.
	found := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			if m := urlRE.FindString(sc.Text()); m != "" {
				found <- m
				break
			}
		}
		_, _ = io.Copy(io.Discard, stdout)
		done <- cmd.Wait()
	}()
	var url string
	select {
	case url = <-found:
	case err := <-done:
		t.Fatalf("metis serve exited: %v\n%s", err, &stderr)
	case <-time.After(time.Minute):
		t.Fatalf("no URL in output\n%s", &stderr)
	}

	get := func(path string) (int, string) {
		t.Helper()
		resp, err := http.Get(url + path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, body := get(""); code != 200 || !strings.Contains(body, "<") {
		t.Errorf("GET /: %d %.100s", code, body)
	}
	key, err := os.ReadFile(filepath.Join(ws, uiserver.KeyFile))
	if err != nil {
		t.Fatal(err)
	}
	if code, body := get("env.js"); code != 200 || !strings.Contains(body, strings.TrimSpace(string(key))) {
		t.Errorf("GET /env.js: %d %.300s", code, body)
	}

	req, _ := http.NewRequest(http.MethodPost, url+"api/", strings.NewReader("SELECT 6 * 7 AS answer"))
	req.Header.Set(server.APIKeyHeader, strings.TrimSpace(string(key)))
	req.Header.Set("format", "JSONCompact")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(b), "42") {
		t.Errorf("query: %d %s", resp.StatusCode, b)
	}

	out, err := exec.Command("pgrep", "-P", strconv.Itoa(cmd.Process.Pid)).Output()
	if err != nil {
		t.Fatalf("no engine child: %v", err)
	}
	enginePID, err := strconv.Atoi(strings.Fields(string(out))[0])
	if err != nil {
		t.Fatal(err)
	}

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("exit: %v\n%s", err, &stderr)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("metis serve did not stop\n%s", &stderr)
	}
	if c, err := net.DialTimeout("tcp", strings.TrimSuffix(strings.TrimPrefix(url, "http://"), "/"), time.Second); err == nil {
		_ = c.Close()
		t.Error("UI port still open")
	}
	if err := syscall.Kill(enginePID, 0); !errors.Is(err, syscall.ESRCH) {
		t.Errorf("engine pid %d still there: %v", enginePID, err)
	}
}
