package server_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/monyskow/metis/internal/engine"
	"github.com/monyskow/metis/internal/engine/enginetest"
	"github.com/monyskow/metis/internal/extension"
	"github.com/monyskow/metis/internal/server"
	"github.com/monyskow/metis/internal/workspace"
)

// A signed core extension copied by hand into the workspace's extensions/
// folder loads with a plain LOAD from the API, under the serve lockdown,
// which stays as it is (#109).
func TestRealServeLoadsUserExtension(t *testing.T) {
	eng := realEngine(t)
	ws := realWS(t, "")
	eng.UserExtDir = filepath.Join(ws.Root, workspace.ExtensionsDir)
	enginetest.InstallByHand(t, eng, eng.UserExtDir, "fts")
	s, err := server.Start(context.Background(), eng, ws, server.Options{StopTimeout: realStopTimeout})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)

	mustPost(t, s, "LOAD fts")
	if body := mustPost(t, s, "SELECT stem('running', 'porter') AS s"); !strings.Contains(body, `"run"`) {
		t.Errorf("stem: %s", body)
	}
	for setting, want := range map[string]string{
		"allow_unsigned_extensions":    "false",
		"allow_extension_repositories": "forbidden",
		"http_proxy":                   "127.0.0.1:0",
	} {
		got := strings.Trim(mustPostValue(t, s, "SELECT current_setting('"+setting+"')::VARCHAR AS v"), `"`)
		if got != want {
			t.Errorf("%s = %q, want %q", setting, got, want)
		}
	}
}

// A changed file in the workspace's extensions/ folder is refused by LOAD
// through the API.
func TestRealServeRefusesChangedUserExtension(t *testing.T) {
	eng := realEngine(t)
	ws := realWS(t, "")
	eng.UserExtDir = filepath.Join(ws.Root, workspace.ExtensionsDir)
	file := enginetest.InstallByHand(t, eng, eng.UserExtDir, "fts")
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	b[len(b)/2] ^= 0xff
	if err := os.WriteFile(file, b, 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := server.Start(context.Background(), eng, ws, server.Options{StopTimeout: realStopTimeout})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)
	mustFail(t, s, "LOAD fts")
}

// Changed copies of httpserver in the workspace's folder, where a plain
// LOAD and LOAD ... FROM query_farm would find them, do not stop serve:
// it loads the shipped build from the tool folder, and a later plain LOAD
// httpserver from the API is a no-op on the loaded one.
func TestRealServeIgnoresUserCopyOfHTTPServer(t *testing.T) {
	eng := realEngine(t)
	ws := realWS(t, "")
	eng.UserExtDir = filepath.Join(ws.Root, workspace.ExtensionsDir)
	ctx := context.Background()
	ver, err := eng.Version(ctx)
	if err != nil {
		t.Fatal(err)
	}
	plat, err := eng.Platform(ctx)
	if err != nil {
		t.Fatal(err)
	}
	shipped := eng.ExtensionPath(ver, plat, "httpserver")
	enginetest.CopyChanged(t, shipped, filepath.Join(eng.UserExtDir, ver, plat, "httpserver.duckdb_extension"))
	enginetest.CopyChanged(t, shipped, filepath.Join(eng.UserExtDir, ver, plat, "repositories", engine.QueryFarm, "httpserver.duckdb_extension"))

	s, err := server.Start(ctx, eng, ws, server.Options{StopTimeout: realStopTimeout})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)
	mustPost(t, s, "LOAD httpserver")
	if body := mustPost(t, s, "SELECT 6 * 7 AS answer"); !strings.Contains(body, "42") {
		t.Errorf("body %q", body)
	}
}

// Extensions fetched by metis ext add, a core one (fts) and a community
// one built on the C API (h3), load with a plain LOAD from the API under
// the serve lockdown (#110).
func TestRealServeLoadsAddedExtensions(t *testing.T) {
	eng := realEngine(t)
	ws := realWS(t, "")
	eng.UserExtDir = filepath.Join(ws.Root, workspace.ExtensionsDir)
	ctx := context.Background()
	version, err := eng.Version(ctx)
	if err != nil {
		t.Fatal(err)
	}
	platform, err := eng.Platform(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"fts", "h3"} {
		req := extension.Request{Name: name, Version: version, Platform: platform, Dir: eng.UserExtDir}
		if _, err := extension.Add(ctx, req); err != nil {
			t.Skipf("ext add %s failed, no network? %v", name, err)
		}
	}
	s, err := server.Start(ctx, eng, ws, server.Options{StopTimeout: realStopTimeout})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)

	mustPost(t, s, "LOAD fts")
	mustPost(t, s, "LOAD h3")
	body := mustPost(t, s, "SELECT stem('running', 'porter') AS s, h3_latlng_to_cell(52.2, 21.0, 5)::VARCHAR AS c")
	if !strings.Contains(body, `"run"`) {
		t.Errorf("stem and h3: %s", body)
	}
	if got := strings.Trim(mustPostValue(t, s, "SELECT current_setting('allow_unsigned_extensions')::VARCHAR AS v"), `"`); got != "false" {
		t.Errorf("allow_unsigned_extensions = %q", got)
	}
}
