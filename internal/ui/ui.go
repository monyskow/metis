// Package ui holds the embedded Duck-UI web bundle.
//
// scripts/build.sh extracts the pinned Duck-UI release into dist/ before
// go build. A plain go build of a fresh clone embeds only the placeholder
// dist/.gitkeep; Available then reports false.
package ui

import (
	"embed"
	"io"
	"io/fs"
	"slices"
	"strings"
)

// all: keeps files starting with "_", which bundlers may emit. Dotfiles,
// like the placeholder, are hidden by FS.
//
//go:embed all:dist
var embedded embed.FS

// Version is the Duck-UI release tag, set at build time with
// -ldflags "-X github.com/marcin-onyskow/metis/internal/ui.Version=...".
var Version = ""

// FS returns the Duck-UI bundle with index.html at its root. Dotfiles are
// not visible.
func FS() fs.FS {
	sub, err := fs.Sub(embedded, "dist")
	if err != nil {
		panic(err) // "dist" is a valid path, so this cannot happen
	}
	return noDotFS{sub}
}

// Available reports whether the binary was built with the Duck-UI bundle.
func Available() bool {
	return available(FS())
}

func available(fsys fs.FS) bool {
	st, err := fs.Stat(fsys, "index.html")
	return err == nil && !st.IsDir()
}

// noDotFS hides every path with an element starting with ".".
type noDotFS struct{ fsys fs.FS }

func hidden(name string) bool {
	return slices.ContainsFunc(strings.Split(name, "/"), func(e string) bool {
		return strings.HasPrefix(e, ".") && e != "."
	})
}

func (f noDotFS) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) || hidden(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	file, err := f.fsys.Open(name)
	if err != nil {
		return nil, err
	}
	if d, ok := file.(fs.ReadDirFile); ok {
		return &noDotDir{ReadDirFile: d}, nil
	}
	return file, nil
}

// noDotDir filters dotfiles out of a directory listing.
type noDotDir struct {
	fs.ReadDirFile
	entries []fs.DirEntry
	read    bool
}

func (d *noDotDir) ReadDir(n int) ([]fs.DirEntry, error) {
	if !d.read {
		all, err := d.ReadDirFile.ReadDir(-1)
		if err != nil {
			return nil, err
		}
		d.entries = slices.DeleteFunc(all, func(e fs.DirEntry) bool {
			return strings.HasPrefix(e.Name(), ".")
		})
		d.read = true
	}
	if n <= 0 {
		out := d.entries
		d.entries = nil
		return out, nil
	}
	if len(d.entries) == 0 {
		return nil, io.EOF
	}
	n = min(n, len(d.entries))
	out := d.entries[:n]
	d.entries = d.entries[n:]
	return out, nil
}
