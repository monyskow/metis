package uiserver

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/monyskow/metis/internal/server"
)

// KeyFile is where metis serve keeps the UI key, relative to the workspace
// root. tmp/ is git-ignored.
const KeyFile = "tmp/ui.key"

var storedKeyRE = regexp.MustCompile(`^[A-Za-z0-9_-]{32,}$`)

// LoadOrCreateKey returns the UI key stored in path, or creates a random one
// there, readable by the user only. A stable key lets a browser tab opened
// before a restart of metis serve keep working: the tab holds the key from
// the env.js it loaded and does not fetch it again until reloaded. Whoever
// can read the file can also read sources.sql next to it.
func LoadOrCreateKey(path string) (string, error) {
	b, err := os.ReadFile(path)
	switch {
	case err == nil:
		if k := strings.TrimSpace(string(b)); storedKeyRE.MatchString(k) {
			return k, nil
		}
	case !errors.Is(err, fs.ErrNotExist):
		return "", err
	}
	k, err := server.NewToken()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	// Remove first: WriteFile keeps the mode of an existing file.
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if err := os.WriteFile(path, []byte(k+"\n"), 0o600); err != nil {
		return "", err
	}
	return k, nil
}
