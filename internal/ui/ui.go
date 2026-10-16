// Package ui holds the embedded Duck-UI web bundle.
//
// scripts/build.sh extracts the pinned Duck-UI release into dist/ before
// go build. A plain go build of a fresh clone embeds only the placeholder
// dist/.gitkeep; Available then reports false.
package ui

import (
	"embed"
	"io/fs"
)

//go:embed all:dist
var embedded embed.FS

// Version is the Duck-UI release tag, set at build time with
// -ldflags "-X github.com/marcin-onyskow/metis/internal/ui.Version=...".
var Version = ""

// FS returns the Duck-UI bundle with index.html at its root.
func FS() fs.FS {
	sub, err := fs.Sub(embedded, "dist")
	if err != nil {
		panic(err) // "dist" is a valid path, so this cannot happen
	}
	return sub
}

// Available reports whether the binary was built with the Duck-UI bundle.
func Available() bool {
	return available(FS())
}

func available(fsys fs.FS) bool {
	st, err := fs.Stat(fsys, "index.html")
	return err == nil && !st.IsDir()
}
