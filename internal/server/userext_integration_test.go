package server_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/monyskow/metis/internal/engine/enginetest"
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
