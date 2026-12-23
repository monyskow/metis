package uiserver

import (
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// addToken adds the cookie the link sets to a request for h.
func addToken(h *Handler, r *http.Request) {
	r.AddCookie(&http.Cookie{Name: cookieName(r), Value: h.token})
}

// tokenTransport sends every request with the cookie of h, as a browser
// that opened the link does.
type tokenTransport struct{ h *Handler }

func (t tokenTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	addToken(t.h, r)
	return http.DefaultTransport.RoundTrip(r)
}

// serve answers one request with the handler, without a cookie of its own.
func (f *fixture) serve(method, path, host string, opts ...reqOpt) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(""))
	r.Host = host
	for _, o := range opts {
		o(r)
	}
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	return w
}

const testHost = "127.0.0.1:5522"

// Every path is refused without the token, whatever else the request
// carries; only files without a secret are open.
func TestNoToken(t *testing.T) {
	f := setup(t, Options{Key: "ui-key"}, nil)
	cookie := func(name, value string) reqOpt {
		return func(r *http.Request) { r.AddCookie(&http.Cookie{Name: name, Value: value}) }
	}
	credentials := map[string][]reqOpt{
		"nothing":             nil,
		"UI key":              {withKey("ui-key")},
		"wrong cookie":        {cookie("metis-5522", strings.Repeat("0", len(f.h.token)))},
		"empty cookie":        {cookie("metis-5522", "")},
		"UI key as cookie":    {cookie("metis-5522", "ui-key")},
		"cookie of port 9000": {cookie("metis-9000", f.h.token)},
	}
	paths := []string{
		"/", "/notebook", "/index.html", "/env.js", "/api", "/api/", "/api/ping", "/theme.js", "/assets/app-123.js",
		"/missing.js", ManifestPath, StylesheetURL, FirstRunScriptURL, "//env.js", "/x/../env.js",
		"/?page=live", "/env.js?token=" + f.h.token, "/api/?token=" + f.h.token, "/notebook?token=" + f.h.token,
	}
	for name, opts := range credentials {
		for _, path := range paths {
			for _, method := range []string{"GET", "POST", "HEAD"} {
				w := f.serve(method, path, testHost, opts...)
				if w.Code != http.StatusForbidden {
					t.Errorf("%s: %s %s: status %d, want 403", name, method, path, w.Code)
				}
				body := w.Body.String()
				if !strings.Contains(body, "with the link metis serve printed in the terminal") {
					t.Errorf("%s: %s %s: body %q", name, method, path, body)
				}
				if strings.Contains(body, "ui-key") || strings.Contains(body, f.h.token) {
					t.Errorf("%s: %s %s leaks a secret", name, method, path)
				}
				if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Content-Security-Policy") != CSP || len(w.Result().Cookies()) != 0 {
					t.Errorf("%s: %s %s: headers %v", name, method, path, w.Header())
				}
			}
		}
	}
	if n := f.up.count(); n != 0 {
		t.Errorf("%d requests without the token reached the engine", n)
	}
	for _, path := range []string{workerPath, appManifestPath, faviconPath, appIconPath, iconPath} {
		w := f.serve("GET", path, testHost)
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "ui-key") || strings.Contains(w.Body.String(), f.h.token) {
			t.Errorf("%s: status %d, want 200 and no secret", path, w.Code)
		}
	}
}

func TestLink(t *testing.T) {
	f := setup(t, Options{}, nil)
	link := f.h.Link(testHost)
	if want := "http://127.0.0.1:5522/?token=" + f.h.token; link != want {
		t.Errorf("link %q, want %q", link, want)
	}
	if other := setup(t, Options{}, nil).h; len(f.h.token) < 32 || other.token == f.h.token || f.h.token == f.h.key {
		t.Errorf("tokens %q and %q, UI key %q: want long and different", f.h.token, other.token, f.h.key)
	}
	// Any number of times, and also with an older cookie in the browser.
	for range 3 {
		w := f.serve("GET", "/?token="+f.h.token+"&page=dashboards", testHost, withHeader("Cookie", "metis-5522=old"))
		if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/?page=dashboards" {
			t.Fatalf("status %d, Location %q", w.Code, w.Header().Get("Location"))
		}
		if w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), f.h.token) {
			t.Errorf("Cache-Control %q, body %q", w.Header().Get("Cache-Control"), w.Body)
		}
		cookies := w.Result().Cookies()
		if len(cookies) != 1 {
			t.Fatalf("cookies %v", cookies)
		}
		c := cookies[0]
		if c.Name != "metis-5522" || c.Value != f.h.token || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.Domain != "" || c.MaxAge != 0 {
			t.Errorf("cookie %+v", c)
		}
	}
	// A wrong token is refused also next to the right cookie.
	for _, token := range []string{"", "wrong", f.h.token + "0", f.h.token[1:]} {
		w := f.serve("GET", "/?token="+token, testHost, func(r *http.Request) { addToken(f.h, r) })
		if w.Code != http.StatusForbidden || len(w.Result().Cookies()) != 0 {
			t.Errorf("token %q: status %d, cookies %v", token, w.Code, w.Result().Cookies())
		}
	}
	// The Host check comes first: a DNS rebinding page gets no cookie.
	if w := f.serve("GET", "/?token="+f.h.token, "evil.example:5522"); w.Code != http.StatusForbidden || len(w.Result().Cookies()) != 0 {
		t.Errorf("foreign host: status %d", w.Code)
	}
}

// One browser opens two serves on different ports and one of them through a
// tunnel with another local port: each keeps its own cookie.
func TestTwoServesAndTunnel(t *testing.T) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar}
	a, b := setup(t, Options{Key: "key-a"}, nil), setup(t, Options{Key: "key-b"}, nil)
	// The tunnel: another local port, the same handler, the browser's Host.
	tunnel := httptest.NewServer(a.h)
	defer tunnel.Close()
	pages := []struct {
		url, key string
		h        *Handler
	}{{a.ts.URL, "key-a", a.h}, {b.ts.URL, "key-b", b.h}, {tunnel.URL, "key-a", a.h}}
	get := func(link string) (int, string) {
		t.Helper()
		resp, err := client.Get(link)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if resp.Request.URL.Query().Has(tokenParam) {
			t.Errorf("%s: the token stays in the address", link)
		}
		return resp.StatusCode, string(body)
	}
	for _, p := range pages {
		u, err := url.Parse(p.url)
		if err != nil {
			t.Fatal(err)
		}
		if code, body := get(p.h.Link(u.Host)); code != 200 || !strings.Contains(body, "<html>") {
			t.Fatalf("%s: %d %s", p.url, code, body)
		}
	}
	// Only after all links were opened: none replaced another's cookie.
	for _, p := range pages {
		if code, body := get(p.url + "/env.js"); code != 200 || !strings.Contains(body, p.key) {
			t.Errorf("%s: env.js %d without %s", p.url, code, p.key)
		}
	}
}

// The token stays between the browser and metis.
func TestTokenNotForwardedOrLogged(t *testing.T) {
	var log strings.Builder
	var mu sync.Mutex
	f := setup(t, Options{Key: "k", Log: lockedWriter{&mu, &log}}, nil)
	f.do(t, "POST", "/api/", "SELECT 1", withKey("k"))
	got, _ := f.up.last(t)
	for name, values := range got.Header {
		if strings.Contains(strings.Join(values, " "), f.h.token) {
			t.Errorf("the engine got the token in %s", name)
		}
	}
	f.up.Close()
	f.do(t, "POST", "/api/", "SELECT 1", withKey("k")) // logs an error
	mu.Lock()
	defer mu.Unlock()
	if log.Len() == 0 || strings.Contains(log.String(), f.h.token) {
		t.Errorf("log %q, want an error without the token", log.String())
	}
}

// Duck-UI's worker answers pages from its cache, so the token check would
// not see them. metis's must take its place and leave requests alone.
func TestServiceWorker(t *testing.T) {
	f := setup(t, Options{}, nil)
	w := f.serve("GET", workerPath, testHost, withHeader("Service-Worker", "script"))
	body := w.Body.String()
	if w.Code != 200 || w.Header().Get("Content-Type") != "text/javascript; charset=utf-8" || w.Header().Get("Cache-Control") != "no-cache" {
		t.Errorf("status %d, headers %v", w.Code, w.Header())
	}
	if !strings.Contains(body, "skipWaiting()") || strings.Contains(body, `addEventListener("fetch"`) || strings.Contains(body, "precacheAndRoute") {
		t.Errorf("not metis's worker:\n%s", body)
	}
	if w := f.serve("GET", workerPath, "evil.example"); w.Code != http.StatusForbidden {
		t.Errorf("foreign host: status %d", w.Code)
	}
}
