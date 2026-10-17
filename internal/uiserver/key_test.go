package uiserver

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestLoadOrCreateKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tmp", "ui.key")
	k1, err := LoadOrCreateKey(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(k1) < 32 {
		t.Errorf("key %q", k1)
	}
	if runtime.GOOS != "windows" {
		if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o600 {
			t.Errorf("mode %v %v", st.Mode(), err)
		}
	}
	k2, err := LoadOrCreateKey(path)
	if err != nil || k2 != k1 {
		t.Errorf("second call: %q %v, want %q", k2, err, k1)
	}

	// A broken file is replaced, with the right mode.
	if err := os.WriteFile(path, []byte("short\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	k3, err := LoadOrCreateKey(path)
	if err != nil || k3 == k1 || len(k3) < 32 {
		t.Errorf("after a broken file: %q %v", k3, err)
	}
	b, _ := os.ReadFile(path)
	if strings.TrimSpace(string(b)) != k3 {
		t.Errorf("file holds %q", b)
	}
	if runtime.GOOS != "windows" {
		if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
			t.Errorf("mode %v after rewrite", st.Mode())
		}
	}
}
