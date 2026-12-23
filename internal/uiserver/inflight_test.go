package uiserver

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/monyskow/metis/internal/server"
)

// RunningQueries names an /api/ query while the engine runs it, as one
// printable line, and the engine still gets the whole body.
func TestRunningQueries(t *testing.T) {
	var f *fixture
	var during []string
	f = setup(t, Options{Key: "k"}, func(w http.ResponseWriter, r *http.Request) {
		during = f.h.RunningQueries()
	})
	long := "SELECT 1 AS x\n  FROM t WHERE s = '\x1b]0;owned\x07" + strings.Repeat("y", maxTrackedSQL) + "'"
	resp, _ := f.do(t, "POST", "/api/", long, withKey("k"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if _, body := f.up.last(t); body != long {
		t.Errorf("engine got %d bytes, want %d", len(body), len(long))
	}
	want := "SELECT 1 AS x FROM t WHERE s = '?]0;owned?yyy"
	if len(during) != 1 || !strings.HasPrefix(during[0], want) || len([]rune(during[0])) != maxShownSQL+3 {
		t.Errorf("during the request: %q", during)
	}
	if got := f.h.RunningQueries(); len(got) != 0 {
		t.Errorf("after the request: %q", got)
	}

	f.do(t, "GET", "/api/?q=SELECT+2", "", withKey("k"))
	if len(during) != 1 || during[0] != "SELECT 2" {
		t.Errorf("GET: %q", during)
	}
}

// spyBody records whether anything read it.
type spyBody struct {
	io.Reader
	read bool
}

func (s *spyBody) Read(p []byte) (int, error) {
	s.read = true
	return s.Reader.Read(p)
}

// A request the proxy refuses is not read, so its text can never reach
// the terminal.
func TestRunningQueriesOnlyAfterChecks(t *testing.T) {
	f := setup(t, Options{Key: "k"}, nil)
	refused := map[string]func(*http.Request){
		"no key":    func(r *http.Request) {},
		"wrong key": func(r *http.Request) { r.Header.Set(server.APIKeyHeader, "other") },
		"cross-site": func(r *http.Request) {
			r.Header.Set(server.APIKeyHeader, "k")
			r.Header.Set("Sec-Fetch-Site", "cross-site")
		},
		"other host": func(r *http.Request) { r.Header.Set(server.APIKeyHeader, "k"); r.Host = "evil.example:80" },
	}
	for name, prepare := range refused {
		body := &spyBody{Reader: strings.NewReader("SELECT '\x1b[2J'")}
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/", body)
		prepare(r)
		addToken(f.h, r)
		w := httptest.NewRecorder()
		f.h.ServeHTTP(w, r)
		if w.Code < 400 {
			t.Errorf("%s: status %d, want a refusal", name, w.Code)
		}
		if body.read {
			t.Errorf("%s: body read", name)
		}
	}
	// The same request with the key is read: the test above is not vacuous.
	body := &spyBody{Reader: strings.NewReader("SELECT 1")}
	r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/", body)
	r.Header.Set(server.APIKeyHeader, "k")
	f.h.ServeHTTP(httptest.NewRecorder(), r)
	if body.read {
		t.Error("request without the token: body read")
	}
	addToken(f.h, r)
	f.h.ServeHTTP(httptest.NewRecorder(), r)
	if !body.read {
		t.Error("accepted request: body not read")
	}
}
