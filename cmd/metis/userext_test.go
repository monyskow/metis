package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/monyskow/metis/internal/engine"
	"github.com/monyskow/metis/internal/engine/enginetest"
	"github.com/monyskow/metis/internal/workspace"
)

// run, serve and doctor get the engine through locateEngine, which adds
// the workspace's extensions/ folder, also when the engine is missing.
func TestLocateEngineAddsUserExtensions(t *testing.T) {
	t.Setenv(engine.HomeEnv, t.TempDir())
	ws, err := workspace.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	eng, _ := locateEngine(ws)
	if want := filepath.Join(ws.Root, "extensions"); eng == nil || eng.UserExtDir != want {
		t.Fatalf("engine %+v, want UserExtDir %s", eng, want)
	}
	if eng, _ := locateEngine(nil); eng == nil || eng.UserExtDir != "" {
		t.Errorf("without a workspace: %+v, want no UserExtDir", eng)
	}
}

// Run from the tool folder, the workspace's extensions/ is the tool's own:
// no second entry, and doctor does not list the shipped files as the
// user's.
func TestToolFolderAsWorkspace(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "extensions"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(engine.HomeEnv, home)
	ws, err := workspace.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	eng, _ := locateEngine(ws)
	if eng == nil || eng.UserExtDir != "" {
		t.Fatalf("engine %+v, want no UserExtDir", eng)
	}
	var out strings.Builder
	sub := func(k, v string) { out.WriteString(k + " " + v + "\n") }
	if !doctorUserExtensions(context.Background(), eng, engineFacts{}, ws.Root, sub) {
		t.Errorf("reported a problem:\n%s", &out)
	}
	wantLine(t, out.String(), "extensions the tool folder's own")
}

// writeFile writes a small file at root/rel, creating its folders.
func writeFile(t *testing.T, root, rel string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("not an extension"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// doctor lists the user's extensions and flags files LOAD cannot use: an
// older build, one outside the layout, one that fails to load. A copy of a
// shipped extension is not used, but not a problem.
func TestDoctorUserExtensions(t *testing.T) {
	eng := realEngine(t)
	t.Setenv(engine.HomeEnv, eng.Home)
	ctx := context.Background()
	ver, err := eng.Version(ctx)
	if err != nil {
		t.Fatal(err)
	}
	plat, err := eng.Platform(ctx)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	var stdout, stderr strings.Builder
	run(ctx, []string{"doctor", "-w", dir}, &stdout, &stderr)
	wantLine(t, stdout.String(), "  extensions         none\n")

	ext := filepath.Join(dir, "extensions")
	cur := ver + "/" + plat
	writeFile(t, ext, "v1.5.6/"+plat+"/fts.duckdb_extension")
	writeFile(t, ext, "h3.duckdb_extension")
	writeFile(t, ext, cur+"/broken.duckdb_extension")
	writeFile(t, ext, cur+"/excel.duckdb_extension")
	writeFile(t, ext, cur+"/notes.txt")
	stdout.Reset()
	code := run(ctx, []string{"doctor", "-w", dir}, &stdout, &stderr)
	out := stdout.String()
	wantLine(t, out, "  extensions         "+ext+"\n")
	wantLine(t, out, "v1.5.6/"+plat+"/fts.duckdb_extension OTHER BUILD: for v1.5.6/"+plat+", this metis needs "+cur+"; fetch it again\n")
	wantLine(t, out, "h3.duckdb_extension NOT FOUND BY LOAD: move it to "+cur+"/\n")
	wantLine(t, out, cur+"/broken.duckdb_extension LOAD FAILED: ")
	wantLine(t, out, cur+"/excel.duckdb_extension not used: metis ships its own excel\n")
	if strings.Contains(out, "notes.txt") {
		t.Errorf("a file that is not an extension is listed:\n%s", out)
	}
	if code != exitFailed {
		t.Errorf("exit %d, want %d", code, exitFailed)
	}
}

// A signed core extension copied by hand is listed as ok.
func TestDoctorUserExtensionOK(t *testing.T) {
	eng := realEngine(t)
	t.Setenv(engine.HomeEnv, eng.Home)
	dir := t.TempDir()
	file := enginetest.InstallByHand(t, eng, filepath.Join(dir, "extensions"), "fts")
	rel, err := filepath.Rel(filepath.Join(dir, "extensions"), file)
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr strings.Builder
	run(context.Background(), []string{"doctor", "-w", dir}, &stdout, &stderr)
	wantLine(t, stdout.String(), "    "+filepath.ToSlash(rel)+" ok\n")
}

// Only a copy of a shipped extension is a note, not a problem: doctor
// still exits 0 for it.
func TestDoctorUserExtensionNotUsedIsNotAProblem(t *testing.T) {
	eng := realEngine(t)
	t.Setenv(engine.HomeEnv, eng.Home)
	ctx := context.Background()
	ver, err := eng.Version(ctx)
	if err != nil {
		t.Fatal(err)
	}
	plat, err := eng.Platform(ctx)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "extensions"), ver+"/"+plat+"/excel.duckdb_extension")
	var stdout, stderr strings.Builder
	code := run(ctx, []string{"doctor", "-w", dir}, &stdout, &stderr)
	wantLine(t, stdout.String(), "excel.duckdb_extension not used: metis ships its own excel\n")
	if code != exitOK {
		t.Errorf("exit %d, want %d\n%s", code, exitOK, &stdout)
	}
}

// A copy of httpserver is a problem: the shipped one sits under
// repositories/query_farm/, so a plain LOAD httpserver finds the copy.
func TestDoctorUserCopyOfRepositoryExtension(t *testing.T) {
	eng := realEngine(t)
	t.Setenv(engine.HomeEnv, eng.Home)
	ctx := context.Background()
	ver, err := eng.Version(ctx)
	if err != nil {
		t.Fatal(err)
	}
	plat, err := eng.Platform(ctx)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "extensions"), ver+"/"+plat+"/httpserver.duckdb_extension")
	var stdout, stderr strings.Builder
	code := run(ctx, []string{"doctor", "-w", dir}, &stdout, &stderr)
	wantLine(t, stdout.String(), "httpserver.duckdb_extension REPLACES SHIPPED: a plain LOAD httpserver loads this file,"+
		" metis loads its own with LOAD httpserver FROM query_farm; remove it\n")
	if code != exitFailed {
		t.Errorf("exit %d, want %d\n%s", code, exitFailed, &stdout)
	}
}
