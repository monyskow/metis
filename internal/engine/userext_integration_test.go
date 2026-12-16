package engine_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/monyskow/metis/internal/engine"
	"github.com/monyskow/metis/internal/engine/enginetest"
)

// realEngine returns the engine of the tool folder in HomeEnv, with
// UserExtDir pointing at extensions/ in a new workspace folder.
func realEngine(t *testing.T) *engine.Engine {
	t.Helper()
	home := os.Getenv(engine.HomeEnv)
	if home == "" {
		t.Skipf("%s not set", engine.HomeEnv)
	}
	e, err := engine.New(home)
	if err != nil {
		t.Skipf("no usable engine: %v", err)
	}
	e.UserExtDir = filepath.Join(t.TempDir(), "extensions")
	return e
}

// A signed core extension copied by hand, without the .info file, loads
// from the workspace's folder with signature checks on (#109).
func TestRealUserExtensionLoads(t *testing.T) {
	e := realEngine(t)
	enginetest.InstallByHand(t, e, e.UserExtDir, "fts")
	if err := e.LoadExtension(context.Background(), "fts"); err != nil {
		t.Fatalf("LOAD fts: %v", err)
	}
}

// A changed copy of a shipped extension in the workspace's folder is
// never loaded: the tool folder comes first. With the user folder first,
// DuckDB would refuse the changed file's signature.
func TestRealUserExtensionCannotReplaceShipped(t *testing.T) {
	e := realEngine(t)
	ver, err := e.Version(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	plat, err := e.Platform(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(e.ExtensionPath(ver, plat, "excel"))
	if err != nil {
		t.Skipf("no shipped excel: %v", err)
	}
	b[len(b)/2] ^= 0xff
	dir := filepath.Join(e.UserExtDir, ver, plat)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "excel.duckdb_extension"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := e.LoadExtension(context.Background(), "excel"); err != nil {
		t.Fatalf("LOAD excel: %v", err)
	}

	swapped := *e
	swapped.ExtDir, swapped.UserExtDir = e.UserExtDir, e.ExtDir
	err = swapped.LoadExtension(context.Background(), "excel")
	if err == nil || !strings.Contains(err.Error(), "signature") {
		t.Errorf("changed excel first: %v, want a signature error (the test file is not changed?)", err)
	}
}

// A workspace without extensions/ works, and the engine does not create
// the folder.
func TestRealUserExtensionFolderMissing(t *testing.T) {
	e := realEngine(t)
	if err := e.LoadExtension(context.Background(), "excel"); err != nil {
		t.Fatalf("LOAD excel: %v", err)
	}
	if _, err := os.Stat(e.UserExtDir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("%s: %v, want it not to exist", e.UserExtDir, err)
	}
}

// The workspace path goes into a SQL string literal: a space and a single
// quote in it must not break the preamble. A byte changed in the copy makes
// DuckDB refuse the file's signature, so a hand-edited file never loads.
func TestRealUserExtensionQuotedPathAndChangedFile(t *testing.T) {
	e := realEngine(t)
	e.UserExtDir = filepath.Join(t.TempDir(), "it's my workspace", "extensions")
	file := enginetest.InstallByHand(t, e, e.UserExtDir, "fts")
	if err := e.LoadExtension(context.Background(), "fts"); err != nil {
		t.Fatalf("LOAD fts from a path with a quote and a space: %v", err)
	}
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	b[len(b)/2] ^= 0xff
	if err := os.WriteFile(file, b, 0o644); err != nil {
		t.Fatal(err)
	}
	err = e.LoadExtension(context.Background(), "fts")
	if err == nil || !strings.Contains(err.Error(), "signature") {
		t.Errorf("LOAD of a changed fts: %v, want a signature error", err)
	}
}

// INSTALL stays blocked with the second folder set, and writes nothing
// into either folder (#103).
func TestRealUserExtensionInstallIsBlocked(t *testing.T) {
	e := realEngine(t)
	e.ExtDir = t.TempDir()
	cmd := e.Command(context.Background(), "", "-list", "-noheader")
	cmd.Stdin = strings.NewReader(e.Preamble(t.TempDir()) + "INSTALL fts;\n")
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "Could not establish connection") {
		t.Fatalf("INSTALL: %v, want the connection error\n%s", err, out)
	}
	for _, dir := range []string{e.ExtDir, e.UserExtDir} {
		err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				t.Errorf("INSTALL wrote %s", p)
			}
			return err
		})
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
	}
}
