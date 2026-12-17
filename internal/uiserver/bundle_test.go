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
	files, all := bundleScripts(t)
	for _, tc := range []struct{ want, why string }{
		// Add-cell menu: items are role=menuitem buttons with a lucide icon.
		{"<button role=\"menuitem\">", "menu items are <button role=menuitem>"},
		{"role=\"menu\"", "the menu is role=menu"},
		{"lucide-${", "icons carry a lucide-<name> class"},
		// Cell type badge.
		{"title=\"Change cell type\"", "the cell type badge's title"},
		{"`Cell type ${", "the cell type badge's aria-label"},
		{". Click to change`", "the cell type badge's aria-label"},
		// Settings sidebar footer: the Docs and GitHub links, matched by href
		// inside the footer's mt-auto block.
		{"<div class=\"mt-auto space-y-px", "the Settings sidebar footer block"},
		{"href=\"https://docs.duckui.com/\"", "the Settings sidebar's Docs link"},
		{"href=\"https://github.com/caioricciuti/duck-ui\"", "the Settings sidebar's GitHub link"},
		// Pyodide comes from DUCK_UI_PYODIDE_BASE_URL, as <base>pyodide.mjs.
		{"DUCK_UI_PYODIDE_BASE_URL", "the Pyodide base URL setting"},
		{"pyodide.mjs", "the module loaded from that base URL"},
	} {
		if !strings.Contains(all, tc.want) {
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

// TestBundleLiveSession checks that the embedded Duck-UI still has what
// static/ui.css and env.js rely on to turn off the Live session: the
// entry points' labels and icon, the ?page=live route, the live=<code>
// invite fragment, and the RTCPeerConnection check that keeps the page and
// the invite banner from connecting. A Duck-UI bump that changes these
// would bring the Live session back without any other test noticing.
func TestBundleLiveSession(t *testing.T) {
	files, all := bundleScripts(t)
	for _, tc := range []struct{ want, why string }{
		// Sidebar rail item, hidden by its aria-label prefix.
		{`aria-label="Primary"`, "the sidebar rail is nav[aria-label=Primary]"},
		{"label:`Share live`", "the rail group's label"},
		{"`Share live: ${", "the rail item's label during a session"},
		// Route and page.
		{"routes:[`live`]", "the rail group opens the live route"},
		{"live:{label:`Live session`", "the live route"},
		{"./LiveSessionPage-", "the Live session page chunk"},
		// WebRTC check that env.js defeats by removing RTCPeerConnection.
		{"typeof RTCPeerConnection<`u`", "the WebRTC support check"},
		{"This browser can't make peer connections", "start and join refuse without WebRTC"},
		{"Start a live session", "the dashboard share dialog's button"},
	} {
		if !strings.Contains(all, tc.want) {
			t.Errorf("bundle has no %q (%s); update internal/uiserver for this Duck-UI version", tc.want, tc.why)
		}
	}
	// The route is ?page=<route>&section=<section>, the names env.js and
	// serveStatic use.
	if !regexp.MustCompile("[\\w$]+=`" + routeParam + "`,[\\w$]+=`" + routeSectionParam + "`").MatchString(all) {
		t.Errorf("bundle does not read the route from ?%s= and ?%s=; update internal/uiserver for this Duck-UI version", routeParam, routeSectionParam)
	}
	// The invite link is #<key>=<code>, with key = liveSessionRoute.
	invite := regexp.MustCompile("([\\w$]+)=`"+liveSessionRoute+"`,").FindAllStringSubmatch(all, -1)
	found := false
	for _, m := range invite {
		found = found || strings.Contains(all, "#${"+m[1]+"}=")
	}
	if !found {
		t.Errorf("bundle builds no #%s=<code> invite link; update env.js for this Duck-UI version", liveSessionRoute)
	}
	// The page shows its forms only when WebRTC is there.
	for name, src := range files {
		if strings.HasPrefix(name, "assets/LiveSessionPage-") && !strings.Contains(src, "isWebRtcSupported") {
			t.Errorf("%s does not check isWebRtcSupported: it may show its forms without WebRTC", name)
		}
	}
	// ui.css finds the home card and the dashboard dialog's Live block by
	// the radio icon.
	card := regexp.MustCompile("title:`Share live`,description:`[^`]*`,icon:([\\w$]+),run:")
	if got, err := iconOf(files, card); err != nil {
		t.Errorf("home card Share live: %v; update internal/uiserver/static for this Duck-UI version", err)
	} else if got != "radio" {
		t.Errorf("home card Share live has icon %q, ui.css expects radio", got)
	}
	if got, err := dashboardLiveIcon(files); err != nil {
		t.Errorf("dashboard share dialog Live block: %v; update internal/uiserver/static for this Duck-UI version", err)
	} else if got != "radio" {
		t.Errorf("dashboard share dialog Live block has icon %q, ui.css expects radio", got)
	}
}

// dashboardLiveIcon returns the icon of the Live block in a dashboard's
// share dialog: the last accent-coloured icon call before the "Start a
// live session" button in the same chunk.
func dashboardLiveIcon(files map[string]string) (string, error) {
	const button = "Start a live session"
	iconCall := regexp.MustCompile("([\\w$]+)\\([\\w$]+,\\{size:\\d+,class:`text-accent`\\}\\)")
	for _, src := range files {
		end := strings.Index(src, button)
		if end < 0 {
			continue
		}
		calls := iconCall.FindAllStringSubmatch(src[max(0, end-600):end], -1)
		if len(calls) == 0 {
			return "", errNotFound("icon call before " + button)
		}
		return iconName(files, src, calls[len(calls)-1][1])
	}
	return "", errNotFound(button)
}

// bundleScripts returns the embedded bundle's assets/*.js, by path and all
// in one string. It skips the test when the bundle is not embedded: CI does
// not run scripts/build.sh.
func bundleScripts(t *testing.T) (map[string]string, string) {
	t.Helper()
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
	return files, all.String()
}

// menuItemIcon follows a menu item's icon through the minified bundle:
// {label:`<label>`,icon:L} in a chunk, then iconName for L.
func menuItemIcon(files map[string]string, label string) (string, error) {
	return iconOf(files, regexp.MustCompile("label:`"+regexp.QuoteMeta(label)+"`,icon:([\\w$]+)"))
}

// iconOf finds the first chunk where item matches and returns the lucide
// name of the icon its first group names.
func iconOf(files map[string]string, item *regexp.Regexp) (string, error) {
	for _, src := range files {
		m := item.FindStringSubmatch(src)
		if m == nil {
			continue
		}
		return iconName(files, src, m[1])
	}
	return "", errNotFound("the item")
}

// iconName returns the lucide name of the icon that the chunk src calls
// local: local imported from the icons chunk as E, E exported there for
// function F, and F's lucide name:`<icon>`.
func iconName(files map[string]string, src, local string) (string, error) {
	importRe := regexp.MustCompile(`import\{([^}]*)\}from"\./(icons-[\w-]+\.js)"`)
	for _, im := range importRe.FindAllStringSubmatch(src, -1) {
		exported, ok := alias(im[1], local)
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
	return "", errNotFound("import of icon " + local)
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
