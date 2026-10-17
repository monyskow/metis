package ui

import (
	"io/fs"
	"path"
	"testing"
)

// TestBundleDuckDBWASM checks that scripts/build.sh kept the DuckDB-WASM eh
// build and dropped the mvp one. CI does not run build.sh, so there the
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
	eh := 0
	for _, e := range entries {
		name := e.Name()
		switch {
		case match("duckdb-eh-*.wasm", name):
			eh++
		case match("duckdb-mvp-*.wasm", name):
			t.Errorf("mvp wasm is embedded: assets/%s", name)
		case match("duckdb-browser-mvp.worker-*.js", name):
			// The tiny stubs that export the asset URL stay; the real
			// worker must not.
			info, err := e.Info()
			if err != nil {
				t.Fatal(err)
			}
			if info.Size() >= 1024 {
				t.Errorf("mvp worker is embedded: assets/%s (%d bytes)", name, info.Size())
			}
		}
	}
	if eh != 1 {
		t.Errorf("found %d duckdb-eh-*.wasm files under assets/, want 1", eh)
	}
}
