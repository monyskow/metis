package uiserver

import (
	"io/fs"
	"path"
	"strings"
	"testing"

	"github.com/monyskow/metis/internal/ui"
)

// TestBundleOverrides checks that the embedded Duck-UI still has what
// static/ui.css and the Pyodide base URL in env.js rely on. A Duck-UI bump
// that renames these would bring the Python cell entry points back, or send
// Python cells to the CDN again, without any other test noticing. CI does
// not run scripts/build.sh, so there the bundle is not embedded and the test
// skips.
func TestBundleOverrides(t *testing.T) {
	if !ui.Available() {
		t.Skip("Duck-UI bundle not embedded; run scripts/build.sh")
	}
	var js strings.Builder
	err := fs.WalkDir(ui.FS(), "assets", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || path.Ext(p) != ".js" {
			return err
		}
		b, err := fs.ReadFile(ui.FS(), p)
		js.Write(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	all := js.String()
	for _, tc := range []struct{ want, why string }{
		// Add-cell menu: items are role=menuitem buttons with a lucide icon.
		{"<button role=\"menuitem\">", "menu items are <button role=menuitem>"},
		{"role=\"menu\"", "the menu is role=menu"},
		{"lucide-${", "icons carry a lucide-<name> class"},
		{"label:`Python Cell`", "the add-cell menu has a Python item"},
		{"name:`square-terminal`", "the Python item's icon"},
		{"label:`SQL Cell`", "the add-cell menu has a SQL item"},
		{"name:`code`", "the SQL item's icon"},
		{"label:`Markdown Cell`", "the add-cell menu has a Markdown item"},
		{"name:`type`", "the Markdown item's icon"},
		// Cell type badge.
		{"title=\"Change cell type\"", "the cell type badge's title"},
		{"`Cell type ${", "the cell type badge's aria-label"},
		{". Click to change`", "the cell type badge's aria-label"},
		// Pyodide comes from DUCK_UI_PYODIDE_BASE_URL, as <base>pyodide.mjs.
		{"DUCK_UI_PYODIDE_BASE_URL", "the Pyodide base URL setting"},
		{"pyodide.mjs", "the module loaded from that base URL"},
	} {
		if !strings.Contains(all, tc.want) {
			t.Errorf("bundle has no %q (%s); update internal/uiserver/static for this Duck-UI version", tc.want, tc.why)
		}
	}
}
