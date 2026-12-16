package uiserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"strings"

	"github.com/monyskow/metis/internal/server"
)

// errTooLarge marks a response cut by the size cap.
var errTooLarge = errors.New("response too large")

// engineDown is the answer while the engine does not run or answer.
const engineDown = "metis: the DuckDB engine does not answer (it may be restarting or stopped). Try again in a moment."

// target is where one /api/ request goes, fixed when it arrives.
type target struct {
	addr    string // engine host:port
	path    string // the browser's path, /api/..., for logs
	limited bool   // the query runs with the row limit
}

type targetKey struct{}

// serveAPI forwards /api/<path> to <engine>/<path>. The browser presents the
// UI key; the proxy swaps it for the engine token, so the token and the
// engine port never reach the browser.
func (h *Handler) serveAPI(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		textError(w, http.StatusForbidden, "metis: cross-site request refused")
		return
	}
	if r.Method != http.MethodPost && r.Method != http.MethodGet {
		textError(w, http.StatusMethodNotAllowed, "metis: method not allowed")
		return
	}
	switch {
	case r.Header.Get(server.APIKeyHeader) == "":
		textError(w, http.StatusUnauthorized, "metis: missing UI key")
		return
	case !h.keyOK(r):
		// Most likely a tab left open from an earlier metis serve with
		// another key. Not 401: Duck-UI shows 401 as "Authentication failed
		// - check your credentials" and drops this text.
		textError(w, http.StatusForbidden, "metis: this page belongs to an earlier metis session. Reload the page.")
		return
	}
	// A stopped or crashed engine leaves its old port behind, and another
	// program may bind it: never send the token there.
	if !h.eng.Running() {
		textError(w, http.StatusBadGateway, engineDown)
		return
	}
	// Read per request: a restart can move the engine to another port.
	t := target{addr: h.eng.Addr(), path: r.URL.Path}
	// Duck-UI sends every query as POST with format JSONCompact.
	changesParser := true
	if h.maxRows > 0 && r.Method == http.MethodPost && strings.EqualFold(r.Header.Get("format"), "JSONCompact") {
		t.limited, changesParser = h.limitRows(r, t.addr)
	}
	if changesParser {
		h.checks.beginChange()
		defer func() {
			ended := r.Context().Err() == nil
			if !ended {
				h.logger.Printf("%s: a query that may change the parser was aborted; the row limit check cache is off until the engine restarts", r.URL.Path)
			}
			h.checks.endChange(ended)
		}()
	}
	h.proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), targetKey{}, t)))
}

func (h *Handler) newProxy(tr http.RoundTripper) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Rewrite:        h.rewrite,
		Transport:      tr,
		ModifyResponse: h.modifyResponse,
		ErrorHandler:   h.proxyError,
		ErrorLog:       h.logger,
	}
}

func targetOf(r *http.Request) target {
	t, _ := r.Context().Value(targetKey{}).(target)
	return t
}

func (h *Handler) rewrite(pr *httputil.ProxyRequest) {
	out := pr.Out
	out.URL.Scheme = "http"
	out.URL.Host = targetOf(pr.In).addr
	out.URL.Path = "/" + strings.TrimPrefix(strings.TrimPrefix(out.URL.Path, "/api"), "/")
	out.URL.RawPath = ""
	out.Host = ""
	// Nothing the browser holds reaches the engine except the query.
	for _, k := range []string{server.APIKeyHeader, "Authorization", "Cookie", "Origin", "Referer"} {
		out.Header.Del(k)
	}
	out.Header.Set(server.APIKeyHeader, h.eng.Token())
	if targetOf(pr.In).limited {
		// The row count is read from the body, which must come plain.
		out.Header.Del("Accept-Encoding")
	}
}

func (h *Handler) modifyResponse(resp *http.Response) error {
	// httpserver may send CORS headers (its 1.5 builds answer "*"). The UI
	// is same-origin and no other site may read API responses.
	for k := range resp.Header {
		if strings.HasPrefix(k, "Access-Control-") {
			resp.Header.Del(k)
		}
	}
	// metis sets its own security headers on every response; an upstream
	// copy would be sent next to them.
	for k := range h.headers {
		resp.Header.Del(k)
	}
	if targetOf(resp.Request).limited && resp.StatusCode == http.StatusOK {
		return h.limitBody(resp)
	}
	if h.max < 0 {
		return nil
	}
	// httpserver builds the whole result before it answers, so it sends
	// Content-Length and the cap usually applies before any byte goes out.
	if resp.ContentLength > h.max {
		return fmt.Errorf("%w: %d bytes", errTooLarge, resp.ContentLength)
	}
	resp.Body = &capReader{rc: resp.Body, left: h.max}
	return nil
}

// tooLargeMessage is shown by Duck-UI as the query's error.
func (h *Handler) tooLargeMessage() string {
	return fmt.Sprintf("metis: the result is larger than %s, the limit for the UI. "+
		"Add LIMIT to the query, or write the result to a file with COPY TO.", sizeString(h.max))
}

func (h *Handler) proxyError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, errTooLarge):
		h.logger.Printf("%s: %v", targetOf(r).path, err)
		// Duck-UI shows the body of any status but 401 and 404 as
		// "HTTP error! Status: 500, Message: <body>", the same way it shows
		// a DuckDB error, which httpserver sends as 500 text/plain.
		textError(w, http.StatusInternalServerError, h.tooLargeMessage())
	case errors.Is(err, errTooManyRows):
		h.logger.Printf("%s: %v", targetOf(r).path, err)
		textError(w, http.StatusInternalServerError, h.tooManyRowsMessage())
	case r.Context().Err() != nil:
		// The browser went away (tab closed, query cancelled). Nobody reads
		// this answer.
		w.WriteHeader(http.StatusBadGateway)
	default:
		h.logger.Printf("%s: %v", targetOf(r).path, err)
		textError(w, http.StatusBadGateway, engineDown)
	}
}

// capReader passes at most left bytes and fails with errTooLarge when the
// upstream has more. The reverse proxy then aborts the response, so the
// browser sees a broken download instead of a truncated result.
type capReader struct {
	rc   io.ReadCloser
	left int64
}

func (c *capReader) Read(p []byte) (int, error) {
	if c.left <= 0 {
		var one [1]byte
		n, err := c.rc.Read(one[:])
		if n > 0 {
			return 0, errTooLarge
		}
		return 0, err
	}
	if int64(len(p)) > c.left {
		p = p[:c.left]
	}
	n, err := c.rc.Read(p)
	c.left -= int64(n)
	return n, err
}

func (c *capReader) Close() error { return c.rc.Close() }

// sizeString prints n in the largest whole binary unit, e.g. "256 MB".
func sizeString(n int64) string {
	for _, u := range []struct {
		name string
		size int64
	}{{"GB", 1 << 30}, {"MB", 1 << 20}, {"KB", 1 << 10}} {
		if n >= u.size && n%u.size == 0 {
			return fmt.Sprintf("%d %s", n/u.size, u.name)
		}
	}
	return fmt.Sprintf("%d bytes", n)
}
