package ui

import (
	"io/fs"
	"testing"
	"testing/fstest"
)

func TestAvailable(t *testing.T) {
	tests := []struct {
		name string
		fsys fs.FS
		want bool
	}{
		{"placeholder only", fstest.MapFS{".gitkeep": {}}, false},
		{"bundle", fstest.MapFS{"index.html": {Data: []byte("<html>")}, "assets/a.js": {}}, true},
		{"index is a dir", fstest.MapFS{"index.html/x": {}}, false},
	}
	for _, tt := range tests {
		if got := available(tt.fsys); got != tt.want {
			t.Errorf("%s: available = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestFS(t *testing.T) {
	fsys := FS()
	// The placeholder is always there, so the root is readable on a fresh
	// clone too.
	if _, err := fs.ReadDir(fsys, "."); err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if !Available() {
		return
	}
	if _, err := fs.ReadFile(fsys, "index.html"); err != nil {
		t.Errorf("index.html: %v", err)
	}
}
