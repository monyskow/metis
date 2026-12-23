package uiserver

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/monyskow/metis/internal/server"
)

// fakeEngine is a server.Server stand-in whose address can move.
type fakeEngine struct {
	addr  atomic.Value // string, host:port
	down  atomic.Bool
	token string
}

func (f *fakeEngine) Addr() string  { return f.addr.Load().(string) }
func (f *fakeEngine) Token() string { return f.token }
func (f *fakeEngine) Running() bool { return !f.down.Load() }

func (f *fakeEngine) moveTo(ts *httptest.Server) { f.addr.Store(ts.Listener.Addr().String()) }

var bundle = fstest.MapFS{
	"index.html":           {Data: []byte("<html><title>Duck-UI</title>index</html>")},
	"manifest.webmanifest": {Data: []byte(`{"name":"Duck-UI","short_name":"Duck-UI"}`)},
	"env.js":               {Data: []byte("window.env = {};\n")},
	"theme.js":             {Data: []byte("theme")},
	"assets/app-123.js":    {Data: []byte("app")},
	"fonts/x.woff2":        {Data: []byte("font")},
	"favicon.ico":          {Data: []byte("duck favicon")},
	"logo-192.png":         {Data: []byte("duck 192")},
	"logo-padding.png":     {Data: []byte("duck 512")},
}

// upstream is a fake httpserver that records what it gets.
type upstream struct {
	*httptest.Server
	mu   sync.Mutex
	reqs []*http.Request
	body []string
}

func newUpstream(t *testing.T, h http.HandlerFunc) *upstream {
	u := &upstream{}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.reqs = append(u.reqs, r)
		u.body = append(u.body, string(b))
		u.mu.Unlock()
		if h != nil {
			h(w, r)
			return
		}
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"meta":[],"data":[],"rows":0}`)
	}))
	t.Cleanup(u.Close)
	return u
}

func (u *upstream) last(t *testing.T) (*http.Request, string) {
	t.Helper()
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.reqs) == 0 {
		t.Fatal("upstream got no request")
	}
	return u.reqs[len(u.reqs)-1], u.body[len(u.body)-1]
}

func (u *upstream) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.reqs)
}

type fixture struct {
	h   *Handler
	ts  *httptest.Server
	eng *fakeEngine
	up  *upstream
}

func setup(t *testing.T, opt Options, up http.HandlerFunc) *fixture {
	t.Helper()
	f := &fixture{eng: &fakeEngine{token: "engine-token"}, up: newUpstream(t, up)}
	f.eng.moveTo(f.up.Server)
	h, err := New(bundle, f.eng, opt)
	if err != nil {
		t.Fatal(err)
	}
	f.h = h
	f.ts = httptest.NewServer(h)
	t.Cleanup(f.ts.Close)
	return f
}

type reqOpt func(*http.Request)

func withKey(k string) reqOpt { return func(r *http.Request) { r.Header.Set(server.APIKeyHeader, k) } }
func withHost(h string) reqOpt {
	return func(r *http.Request) { r.Host = h }
}
func withHeader(k, v string) reqOpt { return func(r *http.Request) { r.Header.Set(k, v) } }

func (f *fixture) do(t *testing.T, method, path, body string, opts ...reqOpt) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, f.ts.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range opts {
		o(req)
	}
	addToken(f.h, req)
	resp, err := f.ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("%s %s: read body: %v", method, path, err)
	}
	return resp, string(b)
}

func TestNewWithoutBundle(t *testing.T) {
	_, err := New(fstest.MapFS{}, &fakeEngine{}, Options{})
	if err == nil || !strings.Contains(err.Error(), "scripts/build.sh") {
		t.Errorf("err = %v", err)
	}
}

func TestEnvJS(t *testing.T) {
	f := setup(t, Options{Key: "ui-key"}, nil)
	for _, tc := range []struct{ host, wantHost, wantPort string }{
		{"127.0.0.1:5522", "http://127.0.0.1:5522/api", "5522"},
		{"localhost:9000", "http://localhost:9000/api", "9000"}, // SSH tunnel on another port
		{"[::1]:5522", "http://[::1]:5522/api", "5522"},
	} {
		resp, body := f.do(t, "GET", "/env.js", "", withHost(tc.host))
		if resp.StatusCode != 200 {
			t.Fatalf("%s: %d %s", tc.host, resp.StatusCode, body)
		}
		if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/javascript") {
			t.Errorf("content type %q", ct)
		}
		if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
			t.Errorf("cache control %q", cc)
		}
		js, ok := strings.CutPrefix(body, "window.env = ")
		js, ok2 := strings.CutSuffix(js, ";\n"+envLoader)
		if !ok || !ok2 {
			t.Fatalf("env.js %q", body)
		}
		var env map[string]any
		if err := json.Unmarshal([]byte(js), &env); err != nil {
			t.Fatal(err)
		}
		want := map[string]any{
			"DUCK_UI_EXTERNAL_CONNECTION_NAME": "metis",
			"DUCK_UI_EXTERNAL_HOST":            tc.wantHost,
			"DUCK_UI_EXTERNAL_PORT":            tc.wantPort,
			"DUCK_UI_EXTERNAL_API_KEY":         "ui-key",
			"DUCK_UI_DUCKDB_WASM_USE_CDN":      false,
			"DUCK_UI_STUN_URLS":                "",
			"DUCK_UI_PYODIDE_BASE_URL":         "/metis/no-python/",
		}
		for k, v := range want {
			if env[k] != v {
				t.Errorf("%s: %s = %v, want %v", tc.host, k, env[k], v)
			}
		}
		if strings.Contains(body, "engine-token") || strings.Contains(body, f.eng.Addr()) {
			t.Error("env.js leaks the engine token or address")
		}
	}
}

func TestEnvJSLoadsStylesheet(t *testing.T) {
	f := setup(t, Options{}, nil)
	_, body := f.do(t, "GET", "/env.js", "")
	if !strings.Contains(body, `l.href = "/metis/ui.css";`) || !strings.Contains(body, "document.head.appendChild(l)") {
		t.Errorf("env.js does not load the metis stylesheet:\n%s", body)
	}
}

// TestEnvJSLoadsFirstRunScript checks that env.js writes the first-run
// script into the page while it is parsed. A script added to the DOM could
// run after Duck-UI has looked for profiles and shown its profile screen.
func TestEnvJSLoadsFirstRunScript(t *testing.T) {
	f := setup(t, Options{}, nil)
	_, body := f.do(t, "GET", "/env.js", "")
	if !strings.Contains(body, `document.write('<script src="/metis/first-run.js"></script>');`) {
		t.Errorf("env.js does not write the first-run script into the page:\n%s", body)
	}
}

// TestFirstRunSavedQuery checks that the served first-run script seeds
// the SQL Server example query with the agreed name and text (#151): the
// TrustServerCertificate comment, LOAD and a read-only ATTACH.
func TestFirstRunSavedQuery(t *testing.T) {
	f := setup(t, Options{}, nil)
	_, body := f.do(t, "GET", "/metis/first-run.js", "")
	lines := []string{
		"-- TrustServerCertificate=yes accepts a self-signed server certificate.",
		"LOAD mssql;",
		"ATTACH 'Server=host;Database=database;User Id=login;Password=password;TrustServerCertificate=yes' AS db (TYPE mssql, READ_ONLY);",
	}
	// The script holds the text as one JavaScript string concatenation, a
	// line per literal. Spacing is compared loosely, as a formatter may
	// wrap it.
	literals := make([]string, len(lines))
	for i, line := range lines {
		literals[i] = `"` + line + `\n"`
	}
	literals[len(lines)-1] = `"` + lines[len(lines)-1] + `"`
	for _, want := range []string{
		`var SAVED_QUERY_NAME = "SQL Server connection";`,
		"var SAVED_QUERY_SQL = " + strings.Join(literals, " + ") + ";",
	} {
		if !strings.Contains(strings.Join(strings.Fields(body), " "), want) {
			t.Errorf("first-run.js has no %q", want)
		}
	}
}

func TestEnvJSTurnsOffLiveSession(t *testing.T) {
	f := setup(t, Options{}, nil)
	_, body := f.do(t, "GET", "/env.js", "")
	for _, want := range []string{
		"delete window.RTCPeerConnection;",
		"delete window.webkitRTCPeerConnection;",
		`if (page === "live") {`,
		`url.searchParams.delete("section");`,
		`fragment.has("live")`,
		"history.replaceState(",
		`window.addEventListener("popstate", dropBlockedRoutes);`,
		`window.addEventListener("hashchange", dropBlockedRoutes);`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("env.js has no %q:\n%s", want, body)
		}
	}
}

func TestEnvJSHidesAISettings(t *testing.T) {
	f := setup(t, Options{}, nil)
	_, body := f.do(t, "GET", "/env.js", "")
	for _, want := range []string{
		`if (page === "settings" && url.searchParams.get("section") === "ai") {`,
		`document.querySelector('[role="dialog"][aria-label="Command menu"]')`,
		`label.textContent === "Settings: AI"`,
		`rows[i].style.display = "none"`,
		"new MutationObserver(hideAISettingsRow).observe(document.documentElement, { childList: true, subtree: true });",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("env.js has no %q:\n%s", want, body)
		}
	}
}

func TestManifest(t *testing.T) {
	f := setup(t, Options{}, nil)
	resp, body := f.do(t, "GET", ManifestPath, "")
	if resp.StatusCode != 200 {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("content type %q", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("cache control %q", cc)
	}
	if resp.Header.Get("Content-Security-Policy") != CSP {
		t.Error("no CSP")
	}
	var m struct {
		Databases []any          `json:"databases"`
		UI        map[string]any `json:"ui"`
	}
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	if m.Databases == nil || len(m.Databases) != 0 {
		t.Errorf("databases = %v, want []", m.Databases)
	}
	// Only hideBrain: kiosk or another flag would hide settings,
	// connections or import as well.
	if len(m.UI) != 1 || m.UI["hideBrain"] != true {
		t.Errorf("ui = %v, want only hideBrain: true", m.UI)
	}
	if resp, _ := f.do(t, "HEAD", ManifestPath, ""); resp.StatusCode != 200 {
		t.Errorf("HEAD: %d", resp.StatusCode)
	}
	if resp, _ := f.do(t, "POST", ManifestPath, ""); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST: %d", resp.StatusCode)
	}
}

func TestBlockedRouteRedirect(t *testing.T) {
	f := setup(t, Options{}, nil)
	client := http.Client{Transport: tokenTransport{f.h}}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	for _, tc := range []struct {
		method, path string
		code         int
		location     string
	}{
		{"GET", "/?page=live", http.StatusFound, "/"},
		{"HEAD", "/?page=live", http.StatusFound, "/"},
		{"GET", "/?page=live&section=x&keep=1", http.StatusFound, "/?keep=1"},
		{"GET", "/index.html?page=live", http.StatusFound, "/index.html"},
		{"GET", "/index.html?page=settings&section=ai", http.StatusFound, "/index.html?page=settings"},
		// File server behaviour kept: index.html is the same page as /.
		{"GET", "/index.html", http.StatusMovedPermanently, "./"},
		{"GET", "/notebook?page=live", http.StatusFound, "/notebook"},
		// Never a protocol-relative Location, which would leave for host "evil".
		{"GET", "//evil?page=live", http.StatusFound, "/evil"},
		{"GET", "/?page=dashboards", http.StatusOK, ""},
		{"GET", "/?section=live", http.StatusOK, ""},
		// Settings > AI opens the first Settings section instead.
		{"GET", "/?page=settings&section=ai", http.StatusFound, "/?page=settings"},
		{"GET", "/?page=settings&section=ai&keep=1", http.StatusFound, "/?keep=1&page=settings"},
		{"GET", "/?page=settings&section=general", http.StatusOK, ""},
		{"GET", "/?page=settings", http.StatusOK, ""},
		{"GET", "/?section=ai", http.StatusOK, ""},
		{"GET", "/assets/app-123.js?page=live", http.StatusOK, ""}, // a file, not a page
	} {
		req, err := http.NewRequest(tc.method, f.ts.URL+tc.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != tc.code {
			t.Errorf("%s %s: status %d, want %d", tc.method, tc.path, resp.StatusCode, tc.code)
		}
		if got := resp.Header.Get("Location"); got != tc.location {
			t.Errorf("%s %s: Location %q, want %q", tc.method, tc.path, got, tc.location)
		}
	}
}

func TestOwnFiles(t *testing.T) {
	f := setup(t, Options{}, nil)
	for _, tc := range []struct {
		path, ctype, want string
	}{
		{"/metis/ui.css", "text/css; charset=utf-8", `[role="menuitem"]:has(.lucide-square-terminal)`},
		{"/metis/no-python/pyodide.mjs", "text/javascript; charset=utf-8", "Python cells do not work in metis serve"},
		{"/metis/first-run.js", "text/javascript; charset=utf-8", `var PROFILE_NAME = "metis";`},
		{MarkURL, "image/svg+xml", `aria-label="metis"`},
		{LogoURL, "image/svg+xml", `viewBox="0 0 119 32"`},
	} {
		resp, body := f.do(t, "GET", tc.path, "")
		if resp.StatusCode != 200 {
			t.Errorf("%s: status %d", tc.path, resp.StatusCode)
			continue
		}
		if ct := resp.Header.Get("Content-Type"); ct != tc.ctype {
			t.Errorf("%s: Content-Type %q, want %q", tc.path, ct, tc.ctype)
		}
		if cc := resp.Header.Get("Cache-Control"); cc != "no-cache" {
			t.Errorf("%s: Cache-Control %q", tc.path, cc)
		}
		if resp.Header.Get("Content-Security-Policy") != CSP {
			t.Errorf("%s: no CSP", tc.path)
		}
		if !strings.Contains(body, tc.want) {
			t.Errorf("%s: body lacks %q", tc.path, tc.want)
		}
		etag := resp.Header.Get("ETag")
		if len(etag) < 10 || !strings.HasPrefix(etag, `"`) {
			t.Errorf("%s: ETag %q", tc.path, etag)
		}
		if resp, body := f.do(t, "GET", tc.path, "", withHeader("If-None-Match", etag)); resp.StatusCode != http.StatusNotModified || body != "" {
			t.Errorf("%s with If-None-Match: %d %q, want 304", tc.path, resp.StatusCode, body)
		}
		if resp, _ := f.do(t, "GET", tc.path, "", withHeader("If-None-Match", `"other"`)); resp.StatusCode != 200 {
			t.Errorf("%s with a stale ETag: %d, want 200", tc.path, resp.StatusCode)
		}
		if resp, _ := f.do(t, "HEAD", tc.path, ""); resp.StatusCode != 200 {
			t.Errorf("HEAD %s: %d", tc.path, resp.StatusCode)
		}
		if resp, _ := f.do(t, "POST", tc.path, ""); resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("POST %s: %d", tc.path, resp.StatusCode)
		}
	}
	// Only files, never index.html or a listing, and nothing outside static/.
	for _, p := range []string{"/metis/", "/metis/no-python/", "/metis/missing.css", "/metis/../uiserver.go", "/metis/no-python", "/metis/x.go"} {
		if resp, _ := f.do(t, "GET", p, ""); resp.StatusCode != 404 {
			t.Errorf("%s: status %d, want 404", p, resp.StatusCode)
		}
	}
}

// TestIcons checks that Duck-UI's favicon and app icons are answered with
// metis's, while the bundle keeps its own files.
func TestIcons(t *testing.T) {
	f := setup(t, Options{}, nil)
	icons, err := appIcons()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{faviconPath, appIconPath, iconPath} {
		resp, body := f.do(t, "GET", p, "")
		if resp.StatusCode != 200 {
			t.Errorf("%s: status %d", p, resp.StatusCode)
			continue
		}
		if body != string(icons[p].data) {
			t.Errorf("%s: body is not metis's icon (%d bytes, starts %q)", p, len(body), body[:min(len(body), 12)])
		}
		if ct := resp.Header.Get("Content-Type"); ct != icons[p].contentType {
			t.Errorf("%s: Content-Type %q, want %q", p, ct, icons[p].contentType)
		}
		if cc := resp.Header.Get("Cache-Control"); cc != "no-cache" {
			t.Errorf("%s: Cache-Control %q", p, cc)
		}
		if resp.Header.Get("Content-Security-Policy") != CSP {
			t.Errorf("%s: no CSP", p)
		}
		etag := resp.Header.Get("ETag")
		if resp, _ := f.do(t, "GET", p, "", withHeader("If-None-Match", etag)); etag == "" || resp.StatusCode != http.StatusNotModified {
			t.Errorf("%s with If-None-Match %q: %d, want 304", p, etag, resp.StatusCode)
		}
		if resp, _ := f.do(t, "POST", p, ""); resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("POST %s: %d", p, resp.StatusCode)
		}
		if data, err := bundle.ReadFile(strings.TrimPrefix(p, "/")); err != nil || !strings.HasPrefix(string(data), "duck") {
			t.Errorf("%s: the bundle's own file changed: %q, %v", p, data, err)
		}
	}
}

func TestRandomKey(t *testing.T) {
	a := setup(t, Options{}, nil).h.Key()
	b := setup(t, Options{}, nil).h.Key()
	if len(a) < 32 || a == b {
		t.Errorf("keys %q %q", a, b)
	}
}

func TestSecurityHeaders(t *testing.T) {
	f := setup(t, Options{Key: "k"}, nil)
	for _, path := range []string{"/", "/env.js", "/assets/app-123.js", "/no/such/route", "/missing.js", "/api/"} {
		resp, _ := f.do(t, "POST", path, "", withKey("k"))
		h := resp.Header
		if h.Get("Content-Security-Policy") != CSP {
			t.Errorf("%s: CSP %q", path, h.Get("Content-Security-Policy"))
		}
		for k, v := range map[string]string{
			"Cross-Origin-Opener-Policy":   "same-origin",
			"Cross-Origin-Embedder-Policy": "credentialless",
			"Cross-Origin-Resource-Policy": "same-origin",
			"X-Content-Type-Options":       "nosniff",
		} {
			if h.Get(k) != v {
				t.Errorf("%s: %s = %q, want %q", path, k, h.Get(k), v)
			}
		}
	}
}

func TestCSP(t *testing.T) {
	if strings.Contains(CSP, "https:") || strings.Contains(CSP, "http:") || strings.Contains(CSP, "*") {
		t.Errorf("CSP allows remote origins: %s", CSP)
	}
	for _, d := range []string{
		"default-src 'self'",
		"connect-src 'self' data: blob:",
		"script-src 'self' 'wasm-unsafe-eval'",
		"object-src 'none'",
		"frame-ancestors 'none'",
	} {
		if !strings.Contains(CSP, d) {
			t.Errorf("CSP lacks %q", d)
		}
	}
	if strings.Contains(CSP, "'unsafe-eval'") {
		t.Error("CSP allows eval")
	}
}

// TestCSPBlocksAIProviders pins what keeps Duck Brain from reaching an AI
// provider whatever the UI shows: no directive the page or its workers
// fetch with names a host, a scheme or a port. 'self' is the exact UI origin,
// so Ollama on localhost:11434, another port, is another origin and
// blocked as well.
func TestCSPBlocksAIProviders(t *testing.T) {
	directives := map[string][]string{}
	for _, d := range strings.Split(CSP, ";") {
		fields := strings.Fields(d)
		if len(fields) > 0 {
			directives[fields[0]] = fields[1:]
		}
	}
	if got := strings.Join(directives["connect-src"], " "); got != "'self' data: blob:" {
		t.Errorf("connect-src %q, want only 'self' data: blob:", got)
	}
	for name, sources := range directives {
		for _, src := range sources {
			keyword := strings.HasPrefix(src, "'") && strings.HasSuffix(src, "'")
			if !keyword && src != "data:" && src != "blob:" {
				t.Errorf("%s allows %q", name, src)
			}
		}
	}
}

func TestStatic(t *testing.T) {
	f := setup(t, Options{}, nil)
	for _, tc := range []struct {
		path, body string
		code       int
		cache      string
	}{
		{"/", "<html><title>metis</title>index</html>", 200, "no-cache"},
		{"/theme.js", "theme", 200, "no-cache"},
		{"/assets/app-123.js", "app", 200, "public, max-age=31536000, immutable"},
		{"/fonts/x.woff2", "font", 200, "no-cache"},
		{"/notebook", "<html><title>metis</title>index</html>", 200, "no-cache"}, // SPA route
		{"/a/b/c", "<html><title>metis</title>index</html>", 200, "no-cache"},
		{"/assets/gone-999.js", "", 404, ""}, // never index.html for a file
		{"/assets/", "", 404, ""},            // no directory listing
		{"/assets", "", 404, ""},
		{"/../../etc/passwd", "<html><title>metis</title>index</html>", 200, "no-cache"}, // cannot leave the bundle
	} {
		resp, body := f.do(t, "GET", tc.path, "")
		if resp.StatusCode != tc.code {
			t.Errorf("%s: status %d, want %d", tc.path, resp.StatusCode, tc.code)
			continue
		}
		if tc.code == 200 && body != tc.body {
			t.Errorf("%s: body %q, want %q", tc.path, body, tc.body)
		}
		if tc.cache != "" && resp.Header.Get("Cache-Control") != tc.cache {
			t.Errorf("%s: Cache-Control %q", tc.path, resp.Header.Get("Cache-Control"))
		}
	}
	if resp, _ := f.do(t, "DELETE", "/", ""); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("DELETE /: %d", resp.StatusCode)
	}
	if resp, _ := f.do(t, "HEAD", "/", ""); resp.StatusCode != 200 {
		t.Errorf("HEAD /: %d", resp.StatusCode)
	}
}

func TestHostCheck(t *testing.T) {
	f := setup(t, Options{Key: "k"}, nil)
	for host, code := range map[string]int{
		"127.0.0.1:5522":     200,
		"localhost:5522":     200,
		"LOCALHOST":          200,
		"[::1]:5522":         200,
		"evil.example:5522":  403, // DNS rebinding
		"127.0.0.1.nip.io":   403,
		"192.168.1.10:5522":  403,
		"localhost.evil.com": 403,
	} {
		for _, path := range []string{"/", "/env.js", "/api/"} {
			resp, _ := f.do(t, "GET", path, "", withHost(host), withKey("k"))
			if resp.StatusCode != code {
				t.Errorf("%s %s: %d, want %d", host, path, resp.StatusCode, code)
			}
		}
	}
	if n := f.up.count(); n != 4 {
		t.Errorf("upstream got %d requests, want 4", n)
	}
}

func TestCrossSite(t *testing.T) {
	f := setup(t, Options{Key: "k"}, nil)
	for _, site := range []string{"cross-site", "same-site"} {
		for _, path := range []string{"/env.js", "/api/"} {
			resp, _ := f.do(t, "POST", path, "SELECT 1", withKey("k"), withHeader("Sec-Fetch-Site", site))
			if resp.StatusCode != http.StatusForbidden {
				t.Errorf("%s %s: %d", site, path, resp.StatusCode)
			}
		}
	}
	if f.up.count() != 0 {
		t.Error("cross-site request reached the engine")
	}
	// A link from another site may still open the UI itself.
	if resp, _ := f.do(t, "GET", "/", "", withHeader("Sec-Fetch-Site", "cross-site")); resp.StatusCode != 200 {
		t.Errorf("cross-site navigation: %d", resp.StatusCode)
	}
	for _, site := range []string{"same-origin", "none"} {
		if resp, _ := f.do(t, "GET", "/env.js", "", withHeader("Sec-Fetch-Site", site)); resp.StatusCode != 200 {
			t.Errorf("%s env.js: %d", site, resp.StatusCode)
		}
	}
}

func TestProxyKey(t *testing.T) {
	f := setup(t, Options{Key: "ui-key"}, nil)
	if resp, _ := f.do(t, "POST", "/api/", "SELECT 1"); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("no key: %d", resp.StatusCode)
	}
	for _, key := range []string{"wrong", "engine-token"} {
		// A tab from an earlier session: Duck-UI shows the text of a 403.
		resp, body := f.do(t, "POST", "/api/", "SELECT 1", withKey(key))
		if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "Reload the page") {
			t.Errorf("key %q: %d %s", key, resp.StatusCode, body)
		}
	}
	if f.up.count() != 0 {
		t.Fatal("request without the UI key reached the engine")
	}

	resp, body := f.do(t, "POST", "/api/", "SELECT 42", withKey("ui-key"),
		withHeader("Authorization", "Basic eDp5"), withHeader("Cookie", "a=b"),
		withHeader("Origin", "http://127.0.0.1:5522"), withHeader("format", "JSONCompact"))
	if resp.StatusCode != 200 || !strings.Contains(body, `"meta"`) {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	got, gotBody := f.up.last(t)
	if gotBody != "SELECT 42" {
		t.Errorf("upstream body %q", gotBody)
	}
	if got.URL.Path != "/" {
		t.Errorf("upstream path %q", got.URL.Path)
	}
	if v := got.Header.Values(server.APIKeyHeader); len(v) != 1 || v[0] != "engine-token" {
		t.Errorf("upstream key %q", v)
	}
	for _, k := range []string{"Authorization", "Cookie", "Origin"} {
		if got.Header.Get(k) != "" {
			t.Errorf("upstream got %s", k)
		}
	}
	if got.Header.Get("format") != "JSONCompact" {
		t.Error("format header not passed")
	}
	if !got.Close {
		t.Error("proxy keeps the engine connection alive")
	}
	if resp.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Error("upstream CORS header passed to the browser")
	}

	f.do(t, "GET", "/api/ping?x=1", "", withKey("ui-key"))
	if got, _ := f.up.last(t); got.URL.Path != "/ping" || got.URL.RawQuery != "x=1" {
		t.Errorf("upstream URL %s", got.URL)
	}
	f.do(t, "POST", "/api", "SELECT 1", withKey("ui-key"))
	if got, _ := f.up.last(t); got.URL.Path != "/" {
		t.Errorf("/api: upstream path %q", got.URL.Path)
	}
	if resp, _ := f.do(t, "PUT", "/api/", "", withKey("ui-key")); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("PUT: %d", resp.StatusCode)
	}
}

func TestProxyNoKeepAlive(t *testing.T) {
	// httpserver serves one connection at a time: count the connections the
	// engine sees; each request must bring and close its own.
	var conns atomic.Int32
	f := setup(t, Options{Key: "k"}, nil)
	up := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	up.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	up.Start()
	defer up.Close()
	f.eng.moveTo(up)
	for range 3 {
		f.do(t, "POST", "/api/", "SELECT 1", withKey("k"))
	}
	if n := conns.Load(); n != 3 {
		t.Errorf("engine saw %d connections for 3 requests", n)
	}
}

func TestProxyEngineMoves(t *testing.T) {
	f := setup(t, Options{Key: "k"}, nil)
	f.do(t, "POST", "/api/", "first", withKey("k"))
	moved := newUpstream(t, nil)
	f.eng.moveTo(moved.Server) // a restart picked a new port
	resp, _ := f.do(t, "POST", "/api/", "second", withKey("k"))
	if resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	if _, b := moved.last(t); b != "second" {
		t.Errorf("moved engine got %q", b)
	}
	if f.up.count() != 1 {
		t.Errorf("old engine got %d requests", f.up.count())
	}
}

func TestProxyEngineDown(t *testing.T) {
	f := setup(t, Options{Key: "k"}, nil)
	f.up.Close()
	resp, body := f.do(t, "POST", "/api/", "SELECT 1", withKey("k"))
	if resp.StatusCode != http.StatusBadGateway || !strings.Contains(body, "DuckDB engine does not answer") {
		t.Errorf("%d %s", resp.StatusCode, body)
	}
	if resp.Header.Get("Content-Security-Policy") != CSP {
		t.Error("error response lacks CSP")
	}
}

func TestProxyEngineNotRunning(t *testing.T) {
	// The engine stopped, and its old port may now belong to someone else:
	// the token must not go there.
	f := setup(t, Options{Key: "k"}, nil)
	f.eng.down.Store(true)
	resp, body := f.do(t, "POST", "/api/", "SELECT 1", withKey("k"))
	if resp.StatusCode != http.StatusBadGateway || !strings.Contains(body, "DuckDB engine does not answer") {
		t.Errorf("%d %s", resp.StatusCode, body)
	}
	if n := f.up.count(); n != 0 {
		t.Errorf("proxy dialed a stopped engine's port: %d requests", n)
	}
	f.eng.down.Store(false)
	if resp, _ := f.do(t, "POST", "/api/", "SELECT 1", withKey("k")); resp.StatusCode != 200 {
		t.Errorf("engine back: %d", resp.StatusCode)
	}
}

func TestProxyCancel(t *testing.T) {
	// No response timeout, but a browser that gives up cancels the request
	// to the engine.
	gone := make(chan struct{})
	f := setup(t, Options{Key: "k"}, func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
		close(gone)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "POST", f.ts.URL+"/api/", strings.NewReader("SELECT 1"))
	req.Header.Set(server.APIKeyHeader, "k")
	addToken(f.h, req)
	if resp, err := f.ts.Client().Do(req); err == nil {
		_ = resp.Body.Close()
		t.Fatal("request did not fail")
	}
	select {
	case <-gone:
	case <-time.After(5 * time.Second):
		t.Error("engine request not cancelled")
	}
}

func TestUpstreamSecurityHeaders(t *testing.T) {
	f := setup(t, Options{Key: "k"}, func(w http.ResponseWriter, _ *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src *")
		h.Set("X-Content-Type-Options", "whatever")
		h.Set("Cross-Origin-Opener-Policy", "unsafe-none")
		h.Set("Cross-Origin-Embedder-Policy", "unsafe-none")
		h.Set("Cross-Origin-Resource-Policy", "cross-origin")
		h.Set("Referrer-Policy", "unsafe-url")
		_, _ = io.WriteString(w, "ok")
	})
	resp, _ := f.do(t, "POST", "/api/", "SELECT 1", withKey("k"))
	for k, v := range f.h.headers {
		if got := resp.Header.Values(k); len(got) != 1 || got[0] != v {
			t.Errorf("%s = %q, want only %q", k, got, v)
		}
	}
}

func TestCapLogsBrowserPath(t *testing.T) {
	var log strings.Builder
	var mu sync.Mutex
	f := setup(t, Options{Key: "k", MaxResponseBytes: 10, Log: lockedWriter{&mu, &log}}, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, strings.Repeat("x", 100))
	})
	f.do(t, "POST", "/api/", "SELECT 1", withKey("k"))
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(log.String(), "/api/:") {
		t.Errorf("log %q", log.String())
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func TestETag(t *testing.T) {
	f := setup(t, Options{}, nil)
	for _, path := range []string{"/", "/theme.js", "/fonts/x.woff2", "/assets/app-123.js", "/some/route"} {
		resp, _ := f.do(t, "GET", path, "")
		tag := resp.Header.Get("ETag")
		if !strings.HasPrefix(tag, `"`) || len(tag) < 10 {
			t.Errorf("%s: ETag %q", path, tag)
			continue
		}
		resp, body := f.do(t, "GET", path, "", withHeader("If-None-Match", tag))
		if resp.StatusCode != http.StatusNotModified || body != "" {
			t.Errorf("%s: %d with matching ETag", path, resp.StatusCode)
		}
		if resp, _ := f.do(t, "GET", path, "", withHeader("If-None-Match", `"other"`)); resp.StatusCode != 200 {
			t.Errorf("%s: %d with another ETag", path, resp.StatusCode)
		}
	}
	a, _ := f.do(t, "GET", "/theme.js", "")
	b, _ := f.do(t, "GET", "/fonts/x.woff2", "")
	if a.Header.Get("ETag") == b.Header.Get("ETag") {
		t.Error("different files share an ETag")
	}
}

func TestCapBeforeHeaders(t *testing.T) {
	f := setup(t, Options{Key: "k", MaxResponseBytes: 1 << 10}, func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.Atoi(r.URL.Query().Get("n"))
		w.Header().Set("Content-Length", strconv.Itoa(n))
		_, _ = io.WriteString(w, strings.Repeat("x", n))
	})
	resp, body := f.do(t, "POST", "/api/?n=1025", "", withKey("k"))
	if resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("status %d", resp.StatusCode)
	}
	for _, w := range []string{"1 KB", "LIMIT", "COPY TO"} {
		if !strings.Contains(body, w) {
			t.Errorf("message %q lacks %q", body, w)
		}
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") {
		t.Errorf("content type %q", resp.Header.Get("Content-Type"))
	}
	resp, body = f.do(t, "POST", "/api/?n=1024", "", withKey("k"))
	if resp.StatusCode != 200 || len(body) != 1024 {
		t.Errorf("at the cap: %d, %d bytes", resp.StatusCode, len(body))
	}
}

func TestCapMidStream(t *testing.T) {
	f := setup(t, Options{Key: "k", MaxResponseBytes: 1 << 10}, func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.Atoi(r.URL.Query().Get("n"))
		// No Content-Length: the size shows only while streaming.
		for range n / 100 {
			_, _ = io.WriteString(w, strings.Repeat("y", 100))
			w.(http.Flusher).Flush()
		}
	})
	req, _ := http.NewRequest("POST", f.ts.URL+"/api/?n=5000", nil)
	req.Header.Set(server.APIKeyHeader, "k")
	addToken(f.h, req)
	resp, err := f.ts.Client().Do(req)
	if err == nil {
		b, rerr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if rerr == nil {
			t.Fatalf("response over the cap completed: %d, %d bytes", resp.StatusCode, len(b))
		}
		if len(b) > 1<<10 {
			t.Errorf("got %d bytes past the cap", len(b))
		}
	}

	resp, body := f.do(t, "POST", "/api/?n=1000", "", withKey("k"))
	if resp.StatusCode != 200 || len(body) != 1000 {
		t.Errorf("under the cap: %d, %d bytes", resp.StatusCode, len(body))
	}
}

func TestNoCap(t *testing.T) {
	f := setup(t, Options{Key: "k", MaxResponseBytes: -1}, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, strings.Repeat("z", 5000))
	})
	if resp, body := f.do(t, "POST", "/api/", "", withKey("k")); resp.StatusCode != 200 || len(body) != 5000 {
		t.Errorf("%d, %d bytes", resp.StatusCode, len(body))
	}
}

func TestSizeString(t *testing.T) {
	for n, want := range map[int64]string{
		DefaultMaxResponseBytes: "256 MB",
		1 << 30:                 "1 GB",
		1 << 10:                 "1 KB",
		1500:                    "1500 bytes",
	} {
		if got := sizeString(n); got != want {
			t.Errorf("sizeString(%d) = %q, want %q", n, got, want)
		}
	}
}

// TestOwnTitleAndManifest checks that the page and the web app manifest
// come with the name metis, for the root, a client-side route and the
// manifest, while the bundle's own files keep Duck-UI.
func TestOwnTitleAndManifest(t *testing.T) {
	const duckIndex = `<html><head><title>Duck-UI: DuckDB</title></head><body>app</body></html>`
	const duckManifest = `{"name":"Duck-UI","short_name":"Duck-UI","start_url":".","icons":[{"src":"logo-192.png"}]}`
	duck := fstest.MapFS{
		"index.html":           {Data: []byte(duckIndex)},
		"manifest.webmanifest": {Data: []byte(duckManifest)},
	}
	eng := &fakeEngine{token: "engine-token"}
	eng.addr.Store("127.0.0.1:1")
	h, err := New(duck, eng, Options{})
	if err != nil {
		t.Fatal(err)
	}
	get := func(path string) (*httptest.ResponseRecorder, string) {
		req := httptest.NewRequest("GET", path, nil)
		req.Host = "127.0.0.1:8080"
		addToken(h, req)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec, rec.Body.String()
	}
	for _, p := range []string{"/", "/notebook"} {
		rec, body := get(p)
		if rec.Code != 200 || !strings.Contains(body, "<title>metis</title>") || strings.Contains(body, "Duck-UI") || !strings.Contains(body, "<body>app</body>") {
			t.Errorf("%s: status %d, body %q", p, rec.Code, body)
		}
		if rec.Header().Get("Cache-Control") != "no-cache" || rec.Header().Get("ETag") == "" {
			t.Errorf("%s: Cache-Control %q, ETag %q", p, rec.Header().Get("Cache-Control"), rec.Header().Get("ETag"))
		}
	}
	rec, body := get("/manifest.webmanifest")
	var members map[string]any
	if err := json.Unmarshal([]byte(body), &members); err != nil {
		t.Fatalf("manifest %q: %v", body, err)
	}
	if rec.Code != 200 || members["name"] != "metis" || members["short_name"] != "metis" || members["start_url"] != "." || members["icons"] == nil {
		t.Errorf("manifest: status %d, body %q", rec.Code, body)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/manifest+json" {
		t.Errorf("manifest Content-Type %q", ct)
	}
	// The bundle itself is not touched.
	if data, _ := duck.ReadFile("index.html"); string(data) != duckIndex {
		t.Errorf("the bundle's index.html changed: %q", data)
	}
	if data, _ := duck.ReadFile("manifest.webmanifest"); string(data) != duckManifest {
		t.Errorf("the bundle's manifest changed: %q", data)
	}
}

func TestRetitleAndRenameReject(t *testing.T) {
	for name, index := range map[string]string{"none": "<html></html>", "two": "<title>a</title><title>b</title>"} {
		if _, err := retitleIndex([]byte(index)); err == nil {
			t.Errorf("index with %s title elements: no error", name)
		}
	}
	for name, manifest := range map[string]string{
		"not json":      "x",
		"no name":       `{"short_name":"a"}`,
		"no short_name": `{"name":"a"}`,
	} {
		if _, err := renameManifest([]byte(manifest)); err == nil {
			t.Errorf("manifest %s: no error", name)
		}
	}
}
