package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// realEngine returns the engine of the tool folder in HomeEnv, with its
// extension folder swapped for an empty scratch folder, so a broken block
// downloads there and not into the tool folder.
func realEngine(t *testing.T) *Engine {
	t.Helper()
	home := os.Getenv(HomeEnv)
	if home == "" {
		t.Skipf("%s not set", HomeEnv)
	}
	e, err := New(home)
	if err != nil {
		t.Skipf("no usable engine: %v", err)
	}
	e.ExtDir = t.TempDir()
	return e
}

// assertNoFiles fails the test if dir holds any file, in any subfolder.
func assertNoFiles(t *testing.T, dir string) {
	t.Helper()
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			t.Errorf("INSTALL wrote %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// metis run, doctor and serve all start with the preamble, so an explicit
// INSTALL must fail even with the network on (#103).
func TestRealPreambleBlocksInstall(t *testing.T) {
	e := realEngine(t)
	ctx := context.Background()

	// The control resets the proxy: when it fails too, there is no network
	// and the blocked INSTALL below would prove nothing.
	control := *e
	control.ExtDir = t.TempDir()
	if _, err := control.query(ctx, "RESET http_proxy;\nINSTALL fts;"); err != nil {
		t.Skipf("no network, INSTALL fails without the block too: %v", err)
	}

	for _, sql := range []string{
		"INSTALL fts;",
		"INSTALL fts FROM core;",
		"FORCE INSTALL fts;",
		"INSTALL fts FROM 'http://extensions.duckdb.org';",
		"INSTALL h3 FROM community;",
	} {
		_, err := e.query(ctx, sql)
		if err == nil {
			t.Errorf("%s: ran, want an error", sql)
			continue
		}
		if !strings.Contains(err.Error(), "Could not establish connection") {
			t.Errorf("%s: %v, want Could not establish connection", sql, err)
		}
	}
	assertNoFiles(t, e.ExtDir)
}

// The block must not get in the way of the shipped extensions: LOAD finds
// them in the extension folder offline, as metis doctor checks.
func TestRealShippedExtensionsLoadWithBlock(t *testing.T) {
	home := os.Getenv(HomeEnv)
	if home == "" {
		t.Skipf("%s not set", HomeEnv)
	}
	e, err := New(home)
	if err != nil {
		t.Skipf("no usable engine: %v", err)
	}
	for _, name := range Extensions {
		if err := e.LoadExtension(context.Background(), name); err != nil {
			t.Errorf("LOAD %s: %v", name, err)
		}
	}
}

// Autoload of a shipped scanner (ATTACH ... TYPE sqlite) still works while
// the preamble's http_proxy is in force.
func TestRealAttachSqliteWithBlock(t *testing.T) {
	home := os.Getenv(HomeEnv)
	if home == "" {
		t.Skipf("%s not set", HomeEnv)
	}
	e, err := New(home)
	if err != nil {
		t.Skipf("no usable engine: %v", err)
	}
	db := filepath.ToSlash(filepath.Join(t.TempDir(), "t.db"))
	out, err := e.query(context.Background(), "ATTACH "+Quote(db)+" AS s (TYPE sqlite);\n"+
		"CREATE TABLE s.t AS SELECT 7 AS n;\n"+
		"SELECT n FROM s.t;\n"+
		"SELECT current_setting('http_proxy');")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Fields(out); len(got) != 2 || got[0] != "7" || got[1] != blockedProxy {
		t.Errorf("output %q, want 7 and %s", out, blockedProxy)
	}
}
