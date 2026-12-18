package uiserver

import (
	"encoding/json"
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

// TestBundleDuckBrain checks that the embedded Duck-UI still has what the
// metis manifest.json, static/ui.css and env.js rely on to turn off Duck
// Brain: the manifest URL and its hideBrain flag, the flag on every entry
// point, the Settings > AI route, sidebar item, page and palette row. A
// Duck-UI bump that adds an entry point without the flag, or renames these,
// would bring Duck Brain back without any other test noticing. The CSP
// blocks the providers whatever the UI shows (TestCSPBlocksAIProviders).
func TestBundleDuckBrain(t *testing.T) {
	files, all := bundleScripts(t)
	for _, tc := range []struct{ want, why string }{
		// Kiosk mode: the manifest's ui block, read once at start.
		{"fetch(`" + ManifestPath + "`)", "Duck-UI reads the manifest metis serves"},
		{"U=Ot(e.ui)", "the manifest's ui block sets the kiosk flags"},
		{"hideBrain:n(e?.hideBrain)", "the hideBrain flag"},
		// Entry points behind the flag.
		{"...r.hideBrain?[]:[{title:`Duck Brain`", "the home tab card"},
		{"title:`Ask Duck Brain`", "the editor's Duck Brain button"},
		{"K(Ce,e=>{p.hideBrain||e(we)})", "the editor's Duck Brain button is behind the flag"},
		{"`Fix with Duck Brain`}`)),V(e,n)},$$slots:{default:!0}})};K(n,e=>{p.hideBrain||e(r)})", "Fix with Duck Brain is behind the flag"},
		{"A=L(()=>!tr().hideBrain)", "the result actions (explain, optimize, chart) are behind the flag"},
		{"e.duckBrain.isPanelOpen)&&!ue().hideBrain", "the Duck Brain panel is behind the flag"},
		// Settings > AI.
		{"settings:[{id:`profile`,label:`Profile`},{id:`general`,label:`General`},{id:`" + aiSettingsSection + "`,label:`AI`},",
			"AI is the third Settings section, the item ui.css hides"},
		{"{id:`" + settingsRoute + "`,label:`Settings`,", "the Settings sidebar is nav[aria-label=Settings]"},
		{"<div class=\"relative my-1 ml-[17px] ", "the sidebar's section list"},
		{"a(p,`aria-label`,Y(s).label)", "the sidebar nav's aria-label is the group label"},
		{"H(n)===`" + aiSettingsSection + "`?e(o,1)", "section ai renders the AI page"},
		{"aria-label=\"Command menu\"", "the command palette dialog env.js looks in"},
		{"label:`${r.label}: ${i.label}`", "palette rows for sections are labelled <page>: <section>"},
		{"<button><!> <span class=\"min-w-0 flex-1\"><span class=\"block truncate text-sm font-medium\"> </span>", "a palette row's label is the first span > span"},
	} {
		if !strings.Contains(all, tc.want) {
			t.Errorf("bundle has no %q (%s); update internal/uiserver for this Duck-UI version", tc.want, tc.why)
		}
	}
	// The store defines the Duck Brain actions. Every other use must be one
	// of the places above: the home card, the editor button, Fix with Duck
	// Brain and the result actions in the index chunk, the panel's own
	// chunk, and the AI settings page.
	uses := map[string]map[string]int{
		"toggleBrainPanel":    {"store": 1, "index": 2, "DuckBrainSheet": 2},
		"runBrainTask":        {"store": 1, "index": 3},
		"generateSQL":         {"store": 1, "index": 1, "DuckBrainSheet": 1},
		"initializeDuckBrain": {"store": 1, "DuckBrainSheet": 1, "SettingsPage": 1},
	}
	for name, src := range files {
		for action, want := range uses {
			if n := strings.Count(src, action); n != want[chunkName(name)] {
				t.Errorf("%s uses %s %d times, want %d: a Duck Brain entry point was added or moved; check that hideBrain or ui.css hides it", name, action, n, want[chunkName(name)])
			}
		}
	}
	// The AI page's body, which ui.css hides, has the in-browser models
	// toggle, a button in a section.
	page := regexp.MustCompile(`<div class="flex flex-col gap-4"><!> <section [^>]*><button [^>]*aria-controls="webllm-models"`)
	found := false
	for name, src := range files {
		found = found || (chunkName(name) == "SettingsPage" && page.MatchString(src))
	}
	if !found {
		t.Error("the AI settings page has no section > button[aria-controls=webllm-models]; update ui.css for this Duck-UI version")
	}
}

// TestBundleProfileStore checks that the embedded Duck-UI still keeps and
// opens profiles the way static/first-run.js relies on: the IndexedDB
// database, its version and stores, the profile row and default avatar, the
// key Duck-UI creates when it loads a profile without one, the start that
// opens the only passwordless profile without a screen, and the old state
// it migrates only from its own profile screen. A Duck-UI bump that changes
// these would bring the profile screen back, or break the UI in a fresh
// browser, without any other test noticing.
func TestBundleProfileStore(t *testing.T) {
	_, all := bundleScripts(t)
	stores := []string{"profiles", "settings", "connections", "query_history", "workspace_state",
		"ai_provider_configs", "ai_conversations", "saved_queries", "dashboards"}
	for _, tc := range []struct{ want, why string }{
		// Storage: IndexedDB, not the system DuckDB.
		{"l=`duck-ui-persistence`,u=2,d=[`" + strings.Join(stores, "`,`") + "`]",
			"the database name, version and stores"},
		{"e===`settings`?t.createObjectStore(e,{keyPath:[`profile_id`,`category`,`key`]}):" +
			"e===`ai_provider_configs`?t.createObjectStore(e,{keyPath:[`profile_id`,`provider`]}):" +
			"e===`workspace_state`?t.createObjectStore(e,{keyPath:`profile_id`}):" +
			"t.createObjectStore(e,{keyPath:`id`})", "the stores' key paths"},
		{"function s(){return!1}", "the system DuckDB flag is off"},
		{"s as c", "the flag is exported as c"},
		{"c as we", "the store imports the flag as we"},
		// The profile row, as createProfile writes it.
		{"async function pr(e,t=`logo`,n=!1,r=null)", "a new profile's default avatar is logo"},
		{"await Te(`profiles`,{id:i,name:e,avatar_emoji:t,has_password:n,password_verify_token:r,created_at:a,last_active:a})",
			"the profile row"},
		// Loading a passwordless profile creates its key when it has none.
		{"if(r?.key)return{profile:n,cryptoKey:r.key};let i=await ze();return await Le(e,i)",
			"a profile without a stored key gets one on load"},
		// Start: the only passwordless profile opens without the picker.
		{"e.length===1&&!e[0].has_password?(await Cn.getState().loadProfile(e[0].id),Bn(),{kind:`ready`})",
			"the only passwordless profile opens at start"},
		// Old state that only the profile screen migrates.
		{"localStorage.getItem(`duck-ui-migrated`)===`true`", "the migration flag"},
		{"localStorage.getItem(`duck-ui-storage`)", "the old state's key"},
	} {
		if !strings.Contains(all, tc.want) {
			t.Errorf("bundle has no %q (%s); update internal/uiserver/static/first-run.js for this Duck-UI version", tc.want, tc.why)
		}
	}
	// The script must create the same stores, or Duck-UI fails in a fresh
	// browser: it opens the same version and so does not add them itself.
	script, err := staticFiles.ReadFile("static/first-run.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range append([]string{`var DATABASE_NAME = "duck-ui-persistence";`, "var DATABASE_VERSION = 2;"}, storeLines(stores)...) {
		if !strings.Contains(string(script), want) {
			t.Errorf("static/first-run.js has no %q; it must create Duck-UI's database as Duck-UI does", want)
		}
	}
}

// TestBundleSavedQueryStore checks that the embedded Duck-UI still keeps
// saved queries the way static/first-run.js writes its example query: one
// row per query in the IndexedDB store saved_queries (key path id, see
// TestBundleProfileStore), with the fields Duck-UI's create writes, read
// back with getAll and filtered by profile_id. A Duck-UI bump that changes
// these would drop the example query or break the saved query list in a
// fresh browser without any other test noticing.
func TestBundleSavedQueryStore(t *testing.T) {
	_, all := bundleScripts(t)
	const row = "{id:n,profile_id:e,name:t.name,sql_text:t.sqlText,description:t.description??null,tags:i," +
		"folder:t.folder??`default`,created_at:r,updated_at:r}"
	for _, tc := range []struct{ want, why string }{
		// The index chunk's names for the IndexedDB helpers and the system
		// DuckDB flag (c, exported by the fallback chunk, is pinned off in
		// TestBundleProfileStore).
		{"{a as ar,c as or,i as sr,l as cr,n as lr,o as ur,r as dr,t as fr}from\"./fallback-",
			"the index chunk imports the storage helpers"},
		{"function h(e,t){let n=await m();return new Promise((r,i)=>{let a=n.transaction(e,`readwrite`).objectStore(e).put(t);",
			"h puts one row"},
		{"function _(e){let t=await m();return new Promise((n,r)=>{let i=t.transaction(e,`readonly`).objectStore(e).getAll();",
			"_ reads all rows"},
		{"h as i,", "the put helper is exported as i"},
		{"_ as r,", "the getAll helper is exported as r"},
		// Create: the row first-run.js copies, stored as it is.
		{"i=t.tags?JSON.stringify(t.tags):null,a=" + row, "the saved query row"},
		{"await sr(`saved_queries`,{...a}),a}", "the row is put into saved_queries"},
		// Read: every row of the profile, any folder unless one is asked for.
		{"return(await dr(`saved_queries`)).filter(n=>n.profile_id===e&&(!t||n.folder===t))",
			"saved queries are read by profile_id"},
	} {
		if !strings.Contains(all, tc.want) {
			t.Errorf("bundle has no %q (%s); update internal/uiserver/static/first-run.js for this Duck-UI version", tc.want, tc.why)
		}
	}
	script, err := staticFiles.ReadFile("static/first-run.js")
	if err != nil {
		t.Fatal(err)
	}
	// The script's row must have the same fields as Duck-UI's.
	want := regexp.MustCompile(`(\w+):`).FindAllStringSubmatch(row, -1)
	body := regexp.MustCompile(`(?s)function newSavedQuery\(profileId\) \{.*?return \{(.*?)\};`).FindSubmatch(script)
	if body == nil {
		t.Fatal("static/first-run.js has no newSavedQuery returning an object literal")
	}
	got := regexp.MustCompile(`(?m)^\s*(\w+):`).FindAllSubmatch(body[1], -1)
	var wantNames, gotNames []string
	for _, m := range want {
		wantNames = append(wantNames, m[1])
	}
	for _, m := range got {
		gotNames = append(gotNames, string(m[1]))
	}
	if strings.Join(gotNames, ",") != strings.Join(wantNames, ",") {
		t.Errorf("newSavedQuery in static/first-run.js writes fields %q, Duck-UI writes %q", gotNames, wantNames)
	}
	for _, want := range []string{
		`var SAVED_QUERY_FOLDER = "default";`,
		`transaction.objectStore("saved_queries").add(newSavedQuery(created.id));`,
	} {
		if !strings.Contains(string(script), want) {
			t.Errorf("static/first-run.js has no %q", want)
		}
	}
}

// TestBundleStartPage checks that the embedded Duck-UI still has what the
// start page rules in static/ui.css and the theme default in
// static/first-run.js rely on: the home tab's template (a header, then four
// sections in a known order), its version label, the icons of the cards
// that are hidden, and the theme store's key, values and copy from the
// profile's settings. A Duck-UI bump that changes these would bring the
// trimmed parts back, or make the light default override a user's choice,
// without any other test noticing.
func TestBundleStartPage(t *testing.T) {
	files, all := bundleScripts(t)
	checkHomeTemplate(t, all)
	for _, tc := range []struct{ want, why string }{
		// The version label stays: the one font-mono child of the header.
		{`<span class="ml-auto shrink-0 font-mono text-[11px] text-fg-4">`, "the version label is the header's font-mono span"},
		{"`Released ", "the version label's title"},
		// Theme: a missing value means "system"; a stored one is kept.
		{"i=`vite-ui-theme`", "the theme's localStorage key"},
		{"e===`dark`||e===`light`||e===`system`?e:`system`", "a missing theme value means system"},
		{"localStorage.setItem(i,e)", "the toggle saves the choice in localStorage"},
		// Loading a profile copies its saved theme into localStorage.
		{"let d=await Ae(n,`theme`);if(d.mode)try{let e=JSON.parse(d.mode);localStorage.setItem(`vite-ui-theme`,e)}",
			"a profile's saved theme is copied into localStorage"},
		// The toggle saves the choice per profile.
		{"await Ee(t,`theme`,`mode`,JSON.stringify(e))", "the toggle saves the choice in the profile"},
	} {
		if !strings.Contains(all, tc.want) {
			t.Errorf("bundle has no %q (%s); update internal/uiserver/static for this Duck-UI version", tc.want, tc.why)
		}
	}
	// ui.css hides these cards by icon.
	for title, want := range map[string]string{
		"Explore with examples": "flask-conical",
		"Connect local DuckDB":  "server",
		"SQL query":             "square-terminal",
		"Notebook":              "notebook-pen",
		"Dashboards":            "layout-dashboard",
	} {
		got, err := iconOf(files, regexp.MustCompile("title:`"+regexp.QuoteMeta(title)+"`,description:`[^`]*`,icon:([\\w$]+)"))
		if err != nil {
			t.Errorf("start page card %q: %v; update internal/uiserver/static for this Duck-UI version", title, err)
		} else if got != want {
			t.Errorf("start page card %q has icon %q, ui.css expects %q", title, got, want)
		}
	}
	// The default theme script must use the same key.
	script, err := staticFiles.ReadFile("static/first-run.js")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(script), `var THEME_KEY = "vite-ui-theme";`) {
		t.Error(`static/first-run.js has no THEME_KEY "vite-ui-theme"; it must use Duck-UI's theme key`)
	}
}

// TestBundleLogo checks that the embedded Duck-UI still shows its logo
// where metis puts its own: the icon files metis answers in their place
// (linked from index.html, listed in manifest.webmanifest), the one img
// component ui.css paints over and its size classes, the start page header
// that holds it, and the dark class the colour follows. A Duck-UI bump that
// renames or moves these would bring Duck-UI's logo back without any other
// test noticing.
func TestBundleLogo(t *testing.T) {
	_, all := bundleScripts(t)
	bundle := ui.FS()
	icons, err := appIcons()
	if err != nil {
		t.Fatal(err)
	}
	for iconURL := range icons {
		if _, err := fs.Stat(bundle, strings.TrimPrefix(iconURL, "/")); err != nil {
			t.Errorf("bundle has no %s, which metis answers with its icon: %v; update internal/uiserver/icon.go for this Duck-UI version", iconURL, err)
		}
	}
	index, err := fs.ReadFile(bundle, "index.html")
	if err != nil {
		t.Fatal(err)
	}
	if want := `<link rel="icon" type="image/png" href="` + iconPath + `" />`; !strings.Contains(string(index), want) {
		t.Errorf("index.html has no %q; update internal/uiserver/icon.go for this Duck-UI version", want)
	}
	checkManifestIcons(t, bundle, icons)
	theme, err := fs.ReadFile(bundle, "theme.js")
	if err != nil {
		t.Fatal(err)
	}
	if want := "document.documentElement.classList.add('dark')"; !strings.Contains(string(theme), want) {
		t.Errorf("theme.js has no %q: ui.css colours the logo by the dark class on <html>", want)
	}
	for _, tc := range []struct{ want, why string }{
		{"=J(`<img alt=\"Duck-UI\"/>`)", "the logo is an img with alt Duck-UI, the element ui.css paints over"},
		{"sm:{img:`h-4`", "the rail's profile button gets h-4 (mark)"},
		{"md:{img:`h-6`", "the avatar picker gets h-6 (mark)"},
		{"lg:{img:`h-10`", "the loading and error screens get h-10 (full logo)"},
		{"xl:{img:`h-14`", "the start page header and profile picker get h-14 (full logo)"},
		{"`${s[n()].img??``} w-auto ${o()??``}`", "the size class is on the img"},
		{`<header class="flex items-center gap-4"><!> <div class="min-w-0">`, "the logo is the start page header's first child"},
		{"D=F(C);ta(D,{avatarEmoji:`logo`,size:`xl`})", "the start page header's logo is the xl logo"},
		{"document.documentElement.classList.toggle(`dark`,", "the theme store sets the dark class on <html>"},
	} {
		if !strings.Contains(all, tc.want) {
			t.Errorf("bundle has no %q (%s); update internal/uiserver/static/ui.css for this Duck-UI version", tc.want, tc.why)
		}
	}
}

// TestBundleTitle checks that the embedded Duck-UI still has the one
// <title> in index.html and the manifest name and short_name that metis
// replaces with its own name, and that metis's versions say metis. A
// Duck-UI bump that moves or renames them would bring the Duck-UI name back
// to the browser tab and to an installed app.
func TestBundleTitle(t *testing.T) {
	bundle := ui.FS()
	index, err := fs.ReadFile(bundle, "index.html")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := retitleIndex(index); err != nil {
		t.Errorf("%v; update internal/uiserver/title.go for this Duck-UI version", err)
	}
	manifest, err := fs.ReadFile(bundle, "manifest.webmanifest")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := renameManifest(manifest); err != nil {
		t.Errorf("manifest.webmanifest: %v; update internal/uiserver/title.go for this Duck-UI version", err)
	}
	pages := ownPages(func(name string) ([]byte, error) { return fs.ReadFile(bundle, name) })
	for _, p := range []string{indexPath, appManifestPath} {
		if pages[p].data == nil {
			t.Errorf("metis has no version of %s", p)
		}
	}
	if !strings.Contains(string(pages[indexPath].data), "<title>"+appName+"</title>") {
		t.Errorf("metis's index.html has no <title>%s</title>", appName)
	}
	var renamed struct {
		Name      string `json:"name"`
		ShortName string `json:"short_name"`
	}
	if err := json.Unmarshal(pages[appManifestPath].data, &renamed); err != nil || renamed.Name != appName || renamed.ShortName != appName {
		t.Errorf("metis's manifest has name %q and short_name %q (%v), want %q", renamed.Name, renamed.ShortName, err, appName)
	}
}

// checkManifestIcons checks that every icon manifest.webmanifest lists is
// one metis answers, and that the 192 px one is there.
func checkManifestIcons(t *testing.T, bundle fs.FS, icons map[string]iconFile) {
	t.Helper()
	data, err := fs.ReadFile(bundle, "manifest.webmanifest")
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Icons []struct{ Src, Sizes string }
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatalf("manifest.webmanifest: %v", err)
	}
	has192 := false
	for _, icon := range manifest.Icons {
		if _, ok := icons["/"+icon.Src]; !ok {
			t.Errorf("manifest.webmanifest lists icon %q, which metis does not answer; update internal/uiserver/icon.go", icon.Src)
		}
		has192 = has192 || ("/"+icon.Src == appIconPath && icon.Sizes == "192x192")
	}
	if !has192 {
		t.Errorf("manifest.webmanifest lists no %s at 192x192", appIconPath)
	}
}

// checkHomeTemplate checks the start page's template: a root div with
// max-w-5xl and gap-8 that holds a header, then the sections Quick start,
// Try a dataset, Resources and More from the author, in that order. The
// ui.css rules match the sections by position, not by heading.
func checkHomeTemplate(t *testing.T, all string) {
	t.Helper()
	const root = `<div class="mx-auto flex max-w-5xl flex-col gap-8 px-6 py-8"><header `
	start := strings.Index(all, root)
	if start < 0 {
		t.Errorf("bundle has no start page root %q; update internal/uiserver/static/ui.css for this Duck-UI version", root)
		return
	}
	template := all[start:]
	end := strings.Index(template, "`")
	if end < 0 {
		t.Error("start page template is not closed")
		return
	}
	template = template[:end]
	if got := strings.Count(template, "<header "); got != 1 {
		t.Errorf("start page has %d headers, ui.css expects 1", got)
	}
	headings := regexp.MustCompile(`<section><h2 [^>]*>([^<]*)</h2>`).FindAllStringSubmatch(template, -1)
	var got []string
	for _, h := range headings {
		got = append(got, h[1])
	}
	want := []string{"Quick start", "Try a dataset", "Resources", "More from the author"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("start page sections = %q, ui.css expects %q by position", got, want)
	}
	if got := strings.Count(template, "<section>"); got != len(want) {
		t.Errorf("start page has %d sections, ui.css expects %d", got, len(want))
	}
}

// storeLines returns the entries of the STORES table in static/first-run.js
// for Duck-UI's stores: name and key path.
func storeLines(stores []string) []string {
	keyPaths := map[string]string{
		"settings":            `["profile_id", "category", "key"]`,
		"workspace_state":     `"profile_id"`,
		"ai_provider_configs": `["profile_id", "provider"]`,
	}
	lines := make([]string, 0, len(stores))
	for _, name := range stores {
		keyPath, ok := keyPaths[name]
		if !ok {
			keyPath = `"id"`
		}
		lines = append(lines, name+": "+keyPath+",")
	}
	return lines
}

// chunkName returns the name of a bundle chunk up to its first "-", which
// drops the folder and the content hash (which may itself contain "-"):
// assets/index-DMijOcBb.js is index. Names with a "-" of their own come out
// short, which is fine for the chunks the tests look up.
func chunkName(file string) string {
	name, _, _ := strings.Cut(path.Base(file), "-")
	return name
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
