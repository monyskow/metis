package runner_test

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
	"github.com/monyskow/metis/internal/runner"
	"github.com/monyskow/metis/internal/workspace"
)

// A script loads a signed core extension the user copied by hand into the
// workspace's extensions/ folder, with a plain LOAD (#109).
func TestRealRunLoadsUserExtension(t *testing.T) {
	home := os.Getenv(engine.HomeEnv)
	if home == "" {
		t.Skipf("%s not set", engine.HomeEnv)
	}
	eng, err := engine.New(home)
	if err != nil {
		t.Skipf("no usable engine: %v", err)
	}
	dir := t.TempDir()
	eng.UserExtDir = filepath.Join(dir, workspace.ExtensionsDir)
	enginetest.InstallByHand(t, eng, eng.UserExtDir, "fts")
	script := "LOAD fts;\nCOPY (SELECT stem('running', 'porter') AS s) TO 'data/raw/stem.csv';\n"
	if err := os.MkdirAll(filepath.Join(dir, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "scripts", "10_a.sql"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	ws, err := workspace.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := runner.Run(context.Background(), eng, ws, runner.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Status != runner.StatusOK {
		log, _ := os.ReadFile(filepath.Join(dir, rep.Log))
		t.Fatalf("status %s\n%s", rep.Status, log)
	}
	out, err := os.ReadFile(filepath.Join(dir, "data", "raw", "stem.csv"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Fields(string(out)); len(got) != 2 || got[1] != "run" {
		t.Errorf("stem.csv %q, want s and run", out)
	}
}

// A changed file in the workspace's extensions/ folder fails the script
// with a signature error, and a workspace without the folder is not given
// one by a run.
func TestRealRunRefusesChangedUserExtension(t *testing.T) {
	home := os.Getenv(engine.HomeEnv)
	if home == "" {
		t.Skipf("%s not set", engine.HomeEnv)
	}
	eng, err := engine.New(home)
	if err != nil {
		t.Skipf("no usable engine: %v", err)
	}
	run := func(dir string) *runner.Report {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(dir, "scripts"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "scripts", "10_a.sql"), []byte("LOAD fts;\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		ws, err := workspace.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		rep, err := runner.Run(context.Background(), eng, ws, runner.Options{})
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}

	bare := t.TempDir()
	eng.UserExtDir = filepath.Join(bare, workspace.ExtensionsDir)
	if rep := run(bare); rep.Status != runner.StatusFailed {
		t.Errorf("LOAD fts without the extension: status %s, want failed", rep.Status)
	}
	if _, err := os.Stat(eng.UserExtDir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("run created %s: %v", eng.UserExtDir, err)
	}

	dir := t.TempDir()
	eng.UserExtDir = filepath.Join(dir, workspace.ExtensionsDir)
	file := enginetest.InstallByHand(t, eng, eng.UserExtDir, "fts")
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	b[len(b)/2] ^= 0xff
	if err := os.WriteFile(file, b, 0o644); err != nil {
		t.Fatal(err)
	}
	rep := run(dir)
	log, _ := os.ReadFile(filepath.Join(dir, rep.Log))
	if rep.Status != runner.StatusFailed || !strings.Contains(string(log), "signature") {
		t.Errorf("status %s, want failed with a signature error\n%s", rep.Status, log)
	}
}
