// Package uiserver serves the embedded Duck-UI for metis serve: the static
// bundle, a per-session /env.js, and a same-origin /api/ reverse proxy to the
// engine's httpserver API with a response size cap. Every response carries a
// strict Content-Security-Policy, so the browser refuses outbound requests.
// A few files of metis's own under /metis/ (static/) adapt Duck-UI to that.
package uiserver

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/monyskow/metis/internal/server"
)

// Engine is the part of server.Server the proxy needs. Both values are read
// per request: after a restart the engine may listen on another port.
type Engine interface {
	Addr() string   // API host:port, for example 127.0.0.1:41234
	Token() string  // engine API key; it never reaches the browser
	Running() bool  // false while stopped, crashed or restarting
	Starts() uint64 // engine processes started; a restart changes it
}

// DefaultMaxResponseBytes caps one /api/ response. Duck-UI cannot hold
// results of roughly 500 MB of JSON and then reports "0 rows returned".
const DefaultMaxResponseBytes int64 = 256 << 20

// DefaultConnectionName is the connection Duck-UI shows for the engine.
const DefaultConnectionName = "metis"

// APIPrefix is the path the UI sends queries to.
const APIPrefix = "/api/"

// OwnPrefix is where metis serves its own files (static/) next to the
// bundle. The Duck-UI bundle has no metis/ folder.
const OwnPrefix = "/metis/"

// NoPythonURL is the Pyodide base URL env.js hands to Duck-UI. Its
// pyodide.mjs throws a clear error instead of loading Python from a CDN.
const NoPythonURL = OwnPrefix + "no-python/"

// StylesheetURL is metis's stylesheet on top of Duck-UI's. It hides the
// ways to add a Python notebook cell.
const StylesheetURL = OwnPrefix + "ui.css"

//go:embed static
var staticFiles embed.FS

// ownTypes are the Content-Types of the files under OwnPrefix; a file with
// another extension is not served.
var ownTypes = map[string]string{
	".css": "text/css; charset=utf-8",
	".mjs": "text/javascript; charset=utf-8",
}

// envLoader follows window.env in env.js and adds metis's stylesheet.
// env.js is the one page script metis writes. It is a classic script at the
// end of <body>, so it runs before the deferred app module renders, and it
// is a same-origin file, so the CSP needs no change.
const envLoader = `(function () {
  var l = document.createElement("link");
  l.rel = "stylesheet";
  l.href = "` + StylesheetURL + `";
  document.head.appendChild(l);
})();
`

// CSP is the Content-Security-Policy of every response. See
// docs/architecture.md for why each directive is there.
const CSP = "default-src 'self'; " +
	"script-src 'self' 'wasm-unsafe-eval'; " +
	"worker-src 'self'; " +
	"style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data: blob:; " +
	"font-src 'self' data:; " +
	"connect-src 'self' data: blob:; " +
	"object-src 'none'; " +
	"base-uri 'self'; " +
	"form-action 'self'; " +
	"frame-ancestors 'none'"

// Options configure the UI server.
type Options struct {
	// ConnectionName is the engine connection's name in the UI;
	// "" = DefaultConnectionName.
	ConnectionName string
	// MaxResponseBytes caps one /api/ response; 0 = DefaultMaxResponseBytes,
	// negative = no cap.
	MaxResponseBytes int64
	// MaxRows caps the rows of one UI query that is a single SELECT;
	// 0 = DefaultMaxRows, negative = no limit.
	MaxRows int64
	// Key is the per-session UI key that env.js hands to the browser and the
	// proxy requires; "" = a random one. It is not the engine token.
	Key string
	// Log receives proxy errors; nil = discarded.
	Log io.Writer
}

// Handler serves the UI. It is an http.Handler.
type Handler struct {
	files   fs.FS
	static  http.Handler
	eng     Engine
	name    string
	key     string
	max     int64
	maxRows int64
	proxy   *httputil.ReverseProxy
	client  *http.Client // the row limit check
	checks  *checkCache  // answers of the row limit check
	logger  *log.Logger
	headers map[string]string
	etags   sync.Map // file name -> quoted ETag
}

// New returns the UI handler for the bundle ui (index.html at its root) and
// the engine eng. It fails when the bundle is missing, which is the case for
// a plain go build without scripts/build.sh.
func New(ui fs.FS, eng Engine, opt Options) (*Handler, error) {
	if st, err := fs.Stat(ui, "index.html"); err != nil || st.IsDir() {
		return nil, errors.New("the Duck-UI bundle is not embedded in this binary; build it with scripts/build.sh")
	}
	if opt.ConnectionName == "" {
		opt.ConnectionName = DefaultConnectionName
	}
	if opt.MaxResponseBytes == 0 {
		opt.MaxResponseBytes = DefaultMaxResponseBytes
	}
	if opt.MaxRows == 0 {
		opt.MaxRows = DefaultMaxRows
	}
	opt.MaxRows = min(opt.MaxRows, MaxMaxRows)
	if opt.Key == "" {
		k, err := server.NewToken()
		if err != nil {
			return nil, err
		}
		opt.Key = k
	}
	if opt.Log == nil {
		opt.Log = io.Discard
	}
	h := &Handler{
		files:   ui,
		static:  http.FileServerFS(ui),
		eng:     eng,
		name:    opt.ConnectionName,
		key:     opt.Key,
		max:     opt.MaxResponseBytes,
		maxRows: opt.MaxRows,
		checks:  newCheckCache(maxCacheEntries),
		logger:  log.New(opt.Log, "metis ui: ", log.LstdFlags),
		headers: map[string]string{
			"Content-Security-Policy": CSP,
			// Cross-origin isolation, as in Duck-UI's serve.json. The dist
			// tarball does not ship serve.json, so the values live here.
			"Cross-Origin-Opener-Policy":   "same-origin",
			"Cross-Origin-Embedder-Policy": "credentialless",
			// No other site may load env.js (which holds the UI key) or any
			// other file with <script src> or similar.
			"Cross-Origin-Resource-Policy": "same-origin",
			"X-Content-Type-Options":       "nosniff",
			"Referrer-Policy":              "no-referrer",
		},
	}
	// No proxy, no keep-alive, a dial timeout, no response timeout. The
	// request context still cancels a running request.
	tr := server.NewTransport()
	h.proxy = h.newProxy(tr)
	h.client = &http.Client{Transport: tr}
	return h, nil
}

// Key returns the UI key the browser gets in env.js.
func (h *Handler) Key() string { return h.key }

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	for k, v := range h.headers {
		w.Header().Set(k, v)
	}
	// DNS rebinding: a foreign site resolved to 127.0.0.1 is same-origin for
	// the browser, but its Host header still carries the foreign name.
	if !loopbackHost(r.Host) {
		textError(w, http.StatusForbidden, "metis: open the UI as http://127.0.0.1:<port>/ or http://localhost:<port>/")
		return
	}
	p := r.URL.Path
	switch {
	case p == "/env.js":
		if !sameOrigin(r) {
			textError(w, http.StatusForbidden, "metis: cross-site request refused")
			return
		}
		h.serveEnv(w, r)
	case p == "/api" || strings.HasPrefix(p, APIPrefix):
		h.serveAPI(w, r)
	case strings.HasPrefix(p, OwnPrefix):
		h.serveOwn(w, r)
	default:
		h.serveStatic(w, r)
	}
}

// loopbackHost reports whether the Host header names this machine: the UI is
// reached directly or through an SSH tunnel, on any port.
func loopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(host, "["), "]"))
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

// sameOrigin rejects requests that a browser marks as coming from another
// site. Clients that send no Sec-Fetch-Site header (curl, old browsers) pass;
// the UI key still guards /api/.
func sameOrigin(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "", "same-origin", "none":
		return true
	}
	return false
}

// serveEnv writes the runtime configuration Duck-UI reads from window.env.
// The bundle ships its own empty env.js; this one replaces it.
func (h *Handler) serveEnv(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		textError(w, http.StatusMethodNotAllowed, "metis: method not allowed")
		return
	}
	port := "80"
	if _, p, err := net.SplitHostPort(r.Host); err == nil && p != "" {
		port = p
	}
	env, err := json.Marshal(map[string]any{
		"DUCK_UI_EXTERNAL_CONNECTION_NAME": h.name,
		// The host the browser used, so an SSH tunnel on another local port
		// works. Duck-UI needs the scheme, or it prefixes https://.
		"DUCK_UI_EXTERNAL_HOST":       "http://" + r.Host + strings.TrimSuffix(APIPrefix, "/"),
		"DUCK_UI_EXTERNAL_PORT":       port,
		"DUCK_UI_EXTERNAL_API_KEY":    h.key,
		"DUCK_UI_DUCKDB_WASM_USE_CDN": false,
		"DUCK_UI_STUN_URLS":           "",
		// Python cells need Pyodide, which metis does not ship. This base
		// URL makes them fail at once with a message that says so.
		"DUCK_UI_PYODIDE_BASE_URL": NoPythonURL,
	})
	if err != nil {
		textError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = fmt.Fprintf(w, "window.env = %s;\n%s", env, envLoader)
}

// serveOwn serves metis's own files from static/ under OwnPrefix.
func (h *Handler) serveOwn(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		textError(w, http.StatusMethodNotAllowed, "metis: method not allowed")
		return
	}
	name, ok := strings.CutPrefix(path.Clean(r.URL.Path), OwnPrefix)
	ctype := ownTypes[path.Ext(name)]
	if !ok || ctype == "" {
		http.NotFound(w, r)
		return
	}
	data, err := staticFiles.ReadFile("static/" + name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	// A content-hash ETag, as for bundle files, so a reload gets a 304.
	// ServeContent answers If-None-Match and HEAD.
	sum := sha256.Sum256(data)
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("ETag", `"`+hex.EncodeToString(sum[:16])+`"`)
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
}

// serveStatic serves files of the bundle. Paths without a file extension
// that match no file are client-side routes and get index.html. A missing
// file with an extension is a 404, never index.html: a script or stylesheet
// answered with HTML would fail in confusing ways.
func (h *Handler) serveStatic(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		textError(w, http.StatusMethodNotAllowed, "metis: method not allowed")
		return
	}
	name := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
	if name == "" {
		name = "index.html"
	}
	st, err := fs.Stat(h.files, name)
	switch {
	case err == nil && st.IsDir():
		// No directory listings.
		http.NotFound(w, r)
		return
	case err == nil && strings.HasPrefix(name, "assets/"):
		// File names under assets/ carry a content hash.
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	case err == nil:
		w.Header().Set("Cache-Control", "no-cache")
	case path.Ext(name) == "":
		r2 := r.Clone(r.Context())
		r2.URL.Path = "/"
		r2.URL.RawPath = ""
		w.Header().Set("Cache-Control", "no-cache")
		h.setETag(w, "index.html")
		h.static.ServeHTTP(w, r2)
		return
	default:
		http.NotFound(w, r)
		return
	}
	h.setETag(w, name)
	h.static.ServeHTTP(w, r)
}

// setETag sets a content-hash ETag, which the file server then matches
// against If-None-Match for a 304. Embedded files have no modification time,
// so without it every load would fetch every file again in full. Hashes are
// computed on first use and kept for the life of the handler.
func (h *Handler) setETag(w http.ResponseWriter, name string) {
	if v, ok := h.etags.Load(name); ok {
		w.Header().Set("ETag", v.(string))
		return
	}
	f, err := h.files.Open(name)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	sum := sha256.New()
	if _, err := io.Copy(sum, f); err != nil {
		return
	}
	tag := `"` + hex.EncodeToString(sum.Sum(nil)[:16]) + `"`
	h.etags.Store(name, tag)
	w.Header().Set("ETag", tag)
}

func textError(w http.ResponseWriter, code int, msg string) {
	h := w.Header()
	h.Del("Content-Length")
	h.Del("Content-Encoding")
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_, _ = io.WriteString(w, msg+"\n")
}

// keyOK compares the UI key in constant time.
func (h *Handler) keyOK(r *http.Request) bool {
	got := r.Header.Get(server.APIKeyHeader)
	return subtle.ConstantTimeCompare([]byte(got), []byte(h.key)) == 1
}
