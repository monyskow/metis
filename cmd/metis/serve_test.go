package main

import (
	"bytes"
	"context"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/monyskow/metis/internal/engine"
	"github.com/monyskow/metis/internal/uiserver"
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
	notWS := t.TempDir()
	ws := newWorkspace(t)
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
		{name: "not a workspace", args: []string{"-w", notWS}, wantCode: exitUsage, wantStderr: "not a workspace"},
		{name: "missing env", args: []string{"-w", ws, "-env", "prod"}, wantCode: exitUsage, wantStderr: "sources.prod.sql"},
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

func TestServeMissingUI(t *testing.T) {
	withUI(t, fstest.MapFS{})
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"serve", "-w", newWorkspace(t)}, &stdout, &stderr)
	if code != exitUsage {
		t.Errorf("code = %d, want %d", code, exitUsage)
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

// Without an engine, serve fails after taking the UI port and must give it
// back.
func TestServeNoEngineFreesPort(t *testing.T) {
	withUI(t, fakeUI)
	t.Setenv(engine.HomeEnv, t.TempDir())
	port := freePort(t)

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"serve", "-w", newWorkspace(t), "-port", strconv.Itoa(port)}, &stdout, &stderr)
	if code != exitUsage {
		t.Errorf("code = %d, want %d (stderr: %s)", code, exitUsage, &stderr)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
	if err != nil {
		t.Fatalf("port still taken: %v", err)
	}
	_ = ln.Close()
}

func TestServeKeyFile(t *testing.T) {
	withUI(t, fakeUI)
	t.Setenv(engine.HomeEnv, t.TempDir())
	ws := newWorkspace(t)
	var stdout, stderr bytes.Buffer
	run(context.Background(), []string{"serve", "-w", ws}, &stdout, &stderr)
	if _, err := os.Stat(filepath.Join(ws, uiserver.KeyFile)); err != nil {
		t.Errorf("UI key not stored: %v", err)
	}
}

func TestBrowserCommand(t *testing.T) {
	const url = "http://127.0.0.1:1234/"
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

func TestReadRestartKey(t *testing.T) {
	if readRestartKey(nil) != nil {
		t.Error("nil reader gives a channel")
	}
	ch := readRestartKey(strings.NewReader("x\n  r  \n"))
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

func TestPrefixWriter(t *testing.T) {
	var buf bytes.Buffer
	w := &prefixWriter{w: &buf, prefix: "> "}
	for _, s := range []string{"one\ntw", "o\n", "", "\nthree"} {
		if n, err := w.Write([]byte(s)); n != len(s) || err != nil {
			t.Fatalf("Write(%q) = %d, %v", s, n, err)
		}
	}
	if want := "> one\n> two\n> \n> three"; buf.String() != want {
		t.Errorf("got %q, want %q", &buf, want)
	}
}

func TestEngineRefEmpty(t *testing.T) {
	var e engineRef
	if e.Running() || e.Addr() != "" || e.Token() != "" {
		t.Error("empty engineRef looks alive")
	}
}
