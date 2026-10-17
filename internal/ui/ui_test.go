package ui

import (
	"errors"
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

func TestNoDotFS(t *testing.T) {
	fsys := noDotFS{fstest.MapFS{
		".gitkeep":        {},
		"index.html":      {Data: []byte("<html>")},
		"_chunk.js":       {},
		"assets/a.js":     {},
		"assets/.hidden":  {},
		".git/config":     {},
		"assets/.d/x.txt": {},
	}}
	// TestFS checks Open, ReadDir and Stat agree and that exactly these
	// files are visible.
	if err := fstest.TestFS(fsys, "index.html", "_chunk.js", "assets/a.js"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".gitkeep", "assets/.hidden", ".git/config", "assets/.d/x.txt"} {
		if _, err := fsys.Open(name); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Open(%q) err = %v, want ErrNotExist", name, err)
		}
	}
}

func TestFS(t *testing.T) {
	fsys := FS()
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, e := range entries {
		if e.Name() == ".gitkeep" {
			t.Error("placeholder .gitkeep is visible")
		}
	}
	if !Available() {
		return
	}
	if _, err := fs.ReadFile(fsys, "index.html"); err != nil {
		t.Errorf("index.html: %v", err)
	}
}
