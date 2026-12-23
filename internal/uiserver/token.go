package uiserver

import (
	"crypto/subtle"
	"net"
	"net/http"
	"net/url"
)

// tokenParam is the query parameter of the link that carries the token.
const tokenParam = "token"

// openTheLink is the answer to a request without the token. A person sees
// it in the browser when they open the bare address, or a link from an
// earlier start, and Duck-UI shows it when a query gets it.
const openTheLink = "metis: open the UI with the link metis serve printed in the terminal. " +
	"The address alone does not open it, and the link is new on every start of metis serve."

// workerPath is where Duck-UI registers its service worker. metis answers
// it with static/sw.js.
const workerPath = "/sw.js"

// Link returns the address that opens the UI served at addr (host:port). It
// carries the token and works any number of times while the handler lives.
func (h *Handler) Link(addr string) string {
	link := url.URL{
		Scheme:   "http",
		Host:     addr,
		Path:     "/",
		RawQuery: url.Values{tokenParam: {h.token}}.Encode(),
	}
	return link.String()
}

// isLink reports whether r opens the link, with a right or a wrong token.
// Only the root page takes a token, so a redirect never leaves it.
func isLink(r *http.Request) bool {
	return r.URL.Path == "/" && r.URL.Query().Has(tokenParam) &&
		(r.Method == http.MethodGet || r.Method == http.MethodHead)
}

// serveLink answers the link: with the right token the browser gets the
// cookie and goes to the same page without the token, which so leaves the
// address bar.
func (h *Handler) serveLink(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	if !h.tokenOK(query.Get(tokenParam)) {
		textError(w, http.StatusForbidden, openTheLink)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName(r),
		Value:    h.token,
		Path:     "/",
		HttpOnly: true,
		// Not Strict: a link opened from another page, such as a terminal in
		// the browser, would then lose the cookie on the redirect. Lax sends
		// it only when the UI itself is opened from elsewhere.
		SameSite: http.SameSiteLaxMode,
		// Not Secure: the UI is plain HTTP on loopback.
	})
	query.Del(tokenParam)
	target := url.URL{Path: "/", RawQuery: query.Encode()}
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, target.String(), http.StatusSeeOther)
}

// hasToken reports whether r carries the cookie the link sets.
func (h *Handler) hasToken(r *http.Request) bool {
	cookie, err := r.Cookie(cookieName(r))
	return err == nil && h.tokenOK(cookie.Value)
}

// tokenOK compares the token in constant time.
func (h *Handler) tokenOK(got string) bool {
	return subtle.ConstantTimeCompare([]byte(got), []byte(h.token)) == 1
}

// isPublic reports whether the path p is answered without the token. These
// files hold no secret, and the browser asks for them without cookies (the
// web app manifest and its icons) or before the link was opened (the worker
// that replaces Duck-UI's, see static/sw.js).
func (h *Handler) isPublic(p string) bool {
	return p == workerPath || p == appManifestPath || h.icons[p].data != nil
}

// cookieName names the cookie after the port the browser used. Cookies are
// shared by all ports of a host, so with one name two serves would log each
// other out. The browser's port, not the listener's: two SSH tunnels may
// lead to the same port on two servers.
func cookieName(r *http.Request) string {
	return "metis-" + browserPort(r)
}

// browserPort returns the port of the address the browser used, which an
// SSH tunnel may make another one than metis listens on.
func browserPort(r *http.Request) string {
	if _, port, err := net.SplitHostPort(r.Host); err == nil && port != "" {
		return port
	}
	return "80"
}
