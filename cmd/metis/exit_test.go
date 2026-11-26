package main

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/monyskow/metis/internal/engine"
)

// Exit paths of the frozen contract (docs/architecture.md, "Stable
// interface") that the other tests do not reach.

func runCode(t *testing.T, args ...string) (int, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), args, &stdout, &stderr)
	return code, stderr.String()
}

// Bad arguments give 2 even when the engine is missing: they are checked
// first.
func TestBadArgsBeforeEngine(t *testing.T) {
	withUI(t, fakeUI)
	t.Setenv(engine.HomeEnv, t.TempDir())
	ws := newWorkspace(t)
	if err := os.WriteFile(filepath.Join(ws, "scripts", "10_a.sql"), []byte("SELECT 1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name       string
		args       []string
		wantStderr string
	}{
		{"run unknown env", []string{"run", "-w", ws, "-env", "prdo"}, "sources.prdo.sql"},
		{"run unknown script", []string{"run", "-w", ws, "scripts/99_nope.sql"}, "not found"},
		{"run no stage match", []string{"run", "-w", ws, "-stage-filter", "50"}, "stage filter"},
		{"serve unknown env", []string{"serve", "-w", ws, "-env", "prdo"}, "sources.prdo.sql"},
		{"serve missing -sql", []string{"serve", "-w", ws, "-sql", filepath.Join(ws, "nope.sql")}, "nope.sql not found"},
		{"serve -db folder missing", []string{"-w", ws, "-db", filepath.Join(ws, "nope", "x.duckdb")}, "does not exist"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, stderr := runCode(t, tt.args...)
			if code != exitUsage {
				t.Errorf("code = %d, want %d (stderr: %s)", code, exitUsage, stderr)
			}
			if !strings.Contains(stderr, tt.wantStderr) || strings.Contains(stderr, "duckdb not found") {
				t.Errorf("stderr = %q, want containing %q and no engine error", stderr, tt.wantStderr)
			}
		})
	}
}

func skipUnlessUnixUser(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs Unix permissions and a non-root user")
	}
}

// Permission errors on the workspace are failures (1) with the real cause,
// not "not a workspace" (2).
func TestWorkspacePermissionExit(t *testing.T) {
	skipUnlessUnixUser(t)
	withUI(t, fakeUI)
	t.Setenv(engine.HomeEnv, t.TempDir())
	for _, c := range []struct {
		name string
		mode os.FileMode // of the workspace folder
	}{
		{"unreadable workspace", 0o000},    // Open fails
		{"unreadable sources file", 0o444}, // listing works, stat of sources.sql fails
	} {
		for _, cmd := range []string{"run", "serve"} {
			t.Run(c.name+"/"+cmd, func(t *testing.T) {
				ws := newWorkspace(t)
				if err := os.Chmod(ws, c.mode); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(ws, 0o755) })
				code, stderr := runCode(t, cmd, "-w", ws)
				if code != exitFailed {
					t.Errorf("code = %d, want %d (stderr: %s)", code, exitFailed, stderr)
				}
				if !strings.Contains(stderr, "permission denied") || strings.Contains(stderr, "not a workspace") {
					t.Errorf("stderr = %q, want the permission error", stderr)
				}
			})
		}
	}
}

// A -db whose folder cannot be looked at is a failure (1) that names the
// flag and keeps the real cause.
func TestServeDatabasePermissionExit(t *testing.T) {
	skipUnlessUnixUser(t)
	withUI(t, fakeUI)
	t.Setenv(engine.HomeEnv, t.TempDir())
	locked := filepath.Join(t.TempDir(), "locked")
	if err := os.MkdirAll(filepath.Join(locked, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	db := filepath.Join(locked, "sub", "x.duckdb")
	code, stderr := runCode(t, "serve", "-w", newWorkspace(t), "-db", db)
	if code != exitFailed || !strings.Contains(stderr, "-db "+db+": ") || !strings.Contains(stderr, "permission denied") {
		t.Errorf("code = %d, stderr = %q; want %d naming -db with the permission error", code, stderr, exitFailed)
	}
}

// Only a taken -port is a bad argument; every other listen error is a
// failure.
func TestServeListenErrors(t *testing.T) {
	withUI(t, fakeUI)
	inUse := &net.OpError{Op: "listen", Net: "tcp", Err: os.NewSyscallError("bind", syscall.EADDRINUSE)}
	tooMany := &net.OpError{Op: "listen", Net: "tcp", Err: os.NewSyscallError("socket", syscall.EMFILE)}
	tests := []struct {
		name     string
		port     string
		err      error
		wantCode int
		wantHint bool
	}{
		{"taken -port", "8080", inUse, exitUsage, true},
		{"other error on -port", "8080", tooMany, exitFailed, false},
		{"no free port", "0", inUse, exitFailed, false},
		{"other error on a free port", "0", tooMany, exitFailed, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			old := listen
			listen = func(string, string) (net.Listener, error) { return nil, tt.err }
			t.Cleanup(func() { listen = old })
			code, stderr := runCode(t, "serve", "-w", newWorkspace(t), "-port", tt.port)
			if code != tt.wantCode {
				t.Errorf("code = %d, want %d (stderr: %s)", code, tt.wantCode, stderr)
			}
			if !strings.Contains(stderr, tt.err.Error()) {
				t.Errorf("stderr = %q, want the real error", stderr)
			}
			if got := strings.Contains(stderr, "pick another -port"); got != tt.wantHint {
				t.Errorf("hint shown = %v, want %v (stderr: %s)", got, tt.wantHint, stderr)
			}
		})
	}
}

// addrInUse must recognise the error a real taken port gives on this OS
// (WSAEADDRINUSE on Windows).
func TestAddrInUseRealPort(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	_, err = net.Listen("tcp", ln.Addr().String())
	if err == nil {
		t.Skip("the OS let a second listener share the port")
	}
	if !addrInUse(err) {
		t.Errorf("addrInUse(%v) = false", err)
	}
	if addrInUse(errors.New("address already in use")) {
		t.Error("a plain error with the same text must not count")
	}
}
