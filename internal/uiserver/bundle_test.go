package uiserver

import (
	"io/fs"
	"path"
	"regexp"
	"strings"
	"testing"

	"github.com/monyskow/metis/internal/ui"
)

// TestBundleOverrides checks that the embedded Duck-UI still has what
// static/ui.css and the Pyodide base URL in env.js rely on. A Duck-UI bump
// that renames these would bring the Python cell entry points back, or send
// Python cells to the CDN again, without any other test noticing. CI does
// not run scripts/build.sh, so there the bundle is not embedded and the test
// skips. It reads minified code, so it can only be as exact as that allows;
// scripts/check-offline-ui.mjs checks the same in the real UI.
func TestBundleOverrides(t *testing.T) {
	if !ui.Available() {
		t.Skip("Duck-UI bundle not embedded; run scripts/build.sh")
	}
	files := map[string]string{} // assets/x.js -> source
	var all strings.Builder
	err := fs.WalkDir(ui.FS(), "assets", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || path.Ext(p) != ".js" {
			return err
		}
		b, err := fs.ReadFile(ui.FS(), p)
		files[p] = string(b)
		all.Write(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ want, why string }{
		// Add-cell menu: items are role=menuitem buttons with a lucide icon.
		{"<button role=\"menuitem\">", "menu items are <button role=menuitem>"},
		{"role=\"menu\"", "the menu is role=menu"},
		{"lucide-${", "icons carry a lucide-<name> class"},
		// Cell type badge.
		{"title=\"Change cell type\"", "the cell type badge's title"},
		{"`Cell type ${", "the cell type badge's aria-label"},
		{". Click to change`", "the cell type badge's aria-label"},
		// Pyodide comes from DUCK_UI_PYODIDE_BASE_URL, as <base>pyodide.mjs.
		{"DUCK_UI_PYODIDE_BASE_URL", "the Pyodide base URL setting"},
		{"pyodide.mjs", "the module loaded from that base URL"},
	} {
		if !strings.Contains(all.String(), tc.want) {
			t.Errorf("bundle has no %q (%s); update internal/uiserver/static for this Duck-UI version", tc.want, tc.why)
		}
	}
	// The CSS finds the add-cell menu items by their icons, so each item
	// must still use the icon ui.css names for it.
	for label, want := range map[string]string{
		"Python Cell":   "square-terminal",
		"SQL Cell":      "code",
		"Markdown Cell": "type",
	} {
		got, err := menuItemIcon(files, label)
		if err != nil {
			t.Errorf("add-cell menu item %q: %v; update internal/uiserver/static for this Duck-UI version", label, err)
		} else if got != want {
			t.Errorf("add-cell menu item %q has icon %q, ui.css expects %q", label, got, want)
		}
	}
}

// menuItemIcon follows a menu item's icon through the minified bundle:
// {label:`<label>`,icon:L} in a chunk, L imported from the icons chunk as
// E, E exported there for function F, and F's lucide name:`<icon>`.
func menuItemIcon(files map[string]string, label string) (string, error) {
	item := regexp.MustCompile("label:`" + regexp.QuoteMeta(label) + "`,icon:([\\w$]+)")
	importRe := regexp.MustCompile(`import\{([^}]*)\}from"\./(icons-[\w-]+\.js)"`)
	for _, src := range files {
		m := item.FindStringSubmatch(src)
		if m == nil {
			continue
		}
		for _, im := range importRe.FindAllStringSubmatch(src, -1) {
			exported, ok := alias(im[1], m[1])
			if !ok {
				continue
			}
			icons, ok := files["assets/"+im[2]]
			if !ok {
				return "", errNotFound("icons chunk " + im[2])
			}
			exp := regexp.MustCompile(`export\{([^}]*)\}`).FindAllStringSubmatch(icons, -1)
			if len(exp) == 0 {
				return "", errNotFound("export list in " + im[2])
			}
			fn, ok := alias(exp[len(exp)-1][1], exported)
			if !ok {
				return "", errNotFound("export " + exported + " in " + im[2])
			}
			i := strings.Index(icons, "function "+fn+"(")
			if i < 0 {
				return "", errNotFound("function " + fn + " in " + im[2])
			}
			body := icons[i+len("function "+fn+"("):]
			if j := strings.Index(body, "function "); j >= 0 {
				body = body[:j]
			}
			n := regexp.MustCompile("name:`([\\w-]+)`").FindStringSubmatch(body)
			if n == nil {
				return "", errNotFound("lucide name in function " + fn)
			}
			return n[1], nil
		}
		return "", errNotFound("import of icon " + m[1])
	}
	return "", errNotFound("the item")
}

// alias finds name in an import or export list "a as b,c", where the first
// name is the source and the second the new one: it matches the new name
// (b, or c) and returns the source (a, or c).
func alias(list, name string) (string, bool) {
	for _, part := range strings.Split(list, ",") {
		from, to, ok := strings.Cut(strings.TrimSpace(part), " as ")
		if !ok {
			to = from
		}
		if to == name {
			return from, true
		}
	}
	return "", false
}

type errNotFound string

func (e errNotFound) Error() string { return "no " + string(e) + " in the bundle" }
