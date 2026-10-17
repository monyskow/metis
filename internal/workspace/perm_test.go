package workspace

import (
	"errors"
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
