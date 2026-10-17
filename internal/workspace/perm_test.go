package workspace

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Permission errors keep their real cause instead of turning into "not
// found", so callers can tell bad arguments from I/O problems.
func TestScriptPermissionError(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs Unix permissions and a non-root user")
	}
	ws := newWS(t, "locked/10_a.sql")
	locked := filepath.Join(ws.Root, "locked")
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(locked, 0o755) }()
	_, err := ws.Scripts([]string{"locked/10_a.sql"})
	if !errors.Is(err, fs.ErrPermission) || strings.Contains(err.Error(), "not found") {
		t.Errorf("err = %v, want a permission error", err)
	}
}

func skipUnlessUnixUser(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs Unix permissions and a non-root user")
	}
}

// chmod changes a mode for one test and restores 0o755 afterwards, so
// t.TempDir can clean up.
func chmod(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o755) })
}

// An unreadable workspace folder is an I/O problem, not "not a workspace".
func TestOpenPermissionError(t *testing.T) {
	skipUnlessUnixUser(t)
	root := t.TempDir()
	writeFiles(t, root, "sources.sql")
	chmod(t, root, 0o000)
	_, err := Open(root)
	if !errors.Is(err, fs.ErrPermission) || !IsIOError(err) || strings.Contains(err.Error(), "not a workspace") {
		t.Errorf("err = %v, want a permission error", err)
	}
}

// An unreadable scripts/ is an I/O problem, not "no scripts".
func TestScriptsDirPermissionError(t *testing.T) {
	skipUnlessUnixUser(t)
	ws := newWS(t, "scripts/10_a.sql")
	chmod(t, filepath.Join(ws.Root, ScriptsDir), 0o000)
	_, err := ws.Scripts(nil)
	if !errors.Is(err, fs.ErrPermission) || !IsIOError(err) || strings.Contains(err.Error(), "no scripts") {
		t.Errorf("err = %v, want a permission error", err)
	}
}

// A folder that can be listed but not entered: Open works, the sources file
// cannot be checked.
func TestSourcesFilePermissionError(t *testing.T) {
	skipUnlessUnixUser(t)
	ws := newWS(t)
	chmod(t, ws.Root, 0o444)
	if _, err := Open(ws.Root); err != nil {
		t.Fatalf("Open: %v", err)
	}
	_, err := ws.SourcesFile("")
	if !errors.Is(err, fs.ErrPermission) || !IsIOError(err) {
		t.Errorf("err = %v, want a permission error", err)
	}
}

func TestIsIOError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"plain error", errors.New("sources.prod.sql not found"), false},
		{"missing file", &fs.PathError{Op: "stat", Path: "x", Err: fs.ErrNotExist}, false},
		{"permission denied", &fs.PathError{Op: "stat", Path: "x", Err: fs.ErrPermission}, true},
		{"wrapped", fmt.Errorf("scripts: %w", &fs.PathError{Op: "open", Path: "x", Err: fs.ErrPermission}), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsIOError(tt.err); got != tt.want {
				t.Errorf("IsIOError = %v, want %v", got, tt.want)
			}
		})
	}
}
