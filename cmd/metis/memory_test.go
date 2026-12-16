package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParseSize(t *testing.T) {
	good := map[string]uint64{
		"0":       0,
		"8GB":     8e9,
		"8gb":     8e9,
		"1.5 GiB": 3 << 29,
		"512MB":   512e6,
		"512MiB":  512 << 20,
		"2TB":     2e12,
		"100KB":   1e5,
	}
	for in, want := range good {
		got, err := parseSize(in)
		if err != nil || got != want {
			t.Errorf("parseSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "8", "8 bytes", "GB", "-1GB", "8XB", "1e30TB", "NaNGB"} {
		if got, err := parseSize(in); err == nil {
			t.Errorf("parseSize(%q) = %d, want an error", in, got)
		}
	}
}

func TestMaxMemory(t *testing.T) {
	var out strings.Builder
	n, err := maxMemory("", &out)
	if err != nil || n == 0 {
		t.Errorf("default: %d, %v (%s)", n, err, out.String())
	}
	if n, err := maxMemory("0", io.Discard); err != nil || n != 0 {
		t.Errorf("0: %d, %v", n, err)
	}
	if n, err := maxMemory("2GB", io.Discard); err != nil || n != 2e9 {
		t.Errorf("2GB: %d, %v", n, err)
	}
	for _, in := range []string{"50MB", "8"} {
		if _, err := maxMemory(in, io.Discard); err == nil || !strings.Contains(err.Error(), "-max-memory") {
			t.Errorf("%s: err = %v, want a -max-memory error", in, err)
		}
	}
}

func TestSizeText(t *testing.T) {
	for n, want := range map[uint64]string{512e6: "512 MB", 8e9: "8.0 GB", 41_231_686_041: "41.2 GB"} {
		if got := sizeText(n); got != want {
			t.Errorf("sizeText(%d) = %q, want %q", n, got, want)
		}
	}
}

// The tracker sees the SQL of an /api/ request while it runs, and the
// proxy behind it still gets the whole body.
func TestInflight(t *testing.T) {
	q := &inflight{}
	var during []string
	var body string
	h := q.wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		during = q.queries()
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		body = string(b)
	}))
	long := "SELECT 1 AS x\n  FROM t WHERE s = '" + strings.Repeat("y", maxTrackedSQL) + "'"
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/", strings.NewReader(long)))
	if body != long {
		t.Errorf("proxy got %d bytes, want %d", len(body), len(long))
	}
	if len(during) != 1 || !strings.HasPrefix(during[0], "SELECT 1 AS x FROM t WHERE s = 'yyy") || len(during[0]) != maxShownSQL+3 {
		t.Errorf("during the request: %q", during)
	}
	if got := q.queries(); len(got) != 0 {
		t.Errorf("after the request: %q", got)
	}

	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/?q=SELECT+2", nil))
	if len(during) != 1 || during[0] != "SELECT 2" {
		t.Errorf("GET: %q", during)
	}
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/env.js", nil))
	if len(during) != 0 {
		t.Errorf("not /api/: %q", during)
	}
}
