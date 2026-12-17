package ui

import (
	"io/fs"
	"path"
	"strings"
	"testing"
)

// TestBundleDuckDBWASM checks that the embedded bundle holds the one
// DuckDB-WASM build Duck-UI loads (base: its wasm and worker) and none of
// the eh and mvp builds of earlier duckdb-wasm versions, which would mean
// an unreviewed bundle layout. CI does not run build.sh, so there the
// bundle is not embedded and the test skips; it only runs on local and
// release builds.
func TestBundleDuckDBWASM(t *testing.T) {
	if !Available() {
		t.Skip("Duck-UI bundle not embedded; run scripts/build.sh")
	}
	entries, err := fs.ReadDir(FS(), "assets")
	if err != nil {
		t.Fatal(err)
	}
	match := func(pattern, name string) bool {
		ok, err := path.Match(pattern, name)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	wasm, worker := 0, 0
	for _, e := range entries {
		name := e.Name()
		switch {
		case match("duckdb-base-*.wasm", name):
			wasm++
		case match("duckdb-browser-base.worker-*.js", name):
			// The tiny stub that exports the worker URL matches too.
			info, err := e.Info()
			if err != nil {
				t.Fatal(err)
			}
			if info.Size() >= 1024 {
				worker++
			}
		case match("duckdb-eh-*.wasm", name), match("duckdb-mvp-*.wasm", name):
			t.Errorf("wasm of an older duckdb-wasm layout is embedded: assets/%s", name)
		}
	}
	if wasm != 1 {
		t.Errorf("found %d duckdb-base-*.wasm files under assets/, want 1", wasm)
	}
	if worker != 1 {
		t.Errorf("found %d duckdb-browser-base worker files under assets/, want 1", worker)
	}
}

// TestBundleSkipsWASMExtensionInstalls checks that build.sh removed the
// boot-time installs of the excel and ducklake WASM extensions from the
// embedded bundle (duckui_skip_wasm_extension_installs in
// scripts/lib/duckui.sh). The CSP blocks those fetches, and the failed
// ducklake install shows a "Some extensions failed to load" toast on every
// page load.
func TestBundleSkipsWASMExtensionInstalls(t *testing.T) {
	if !Available() {
		t.Skip("Duck-UI bundle not embedded; run scripts/build.sh")
	}
	removed := []string{
		"INSTALL excel",
		"[`parquet`,`ducklake`]",
	}
	err := fs.WalkDir(FS(), "assets", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || path.Ext(name) != ".js" {
			return nil
		}
		content, err := fs.ReadFile(FS(), name)
		if err != nil {
			return err
		}
		for _, text := range removed {
			if strings.Contains(string(content), text) {
				t.Errorf("%s still holds %q: the in-browser engine would fetch the extension at start", name, text)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
