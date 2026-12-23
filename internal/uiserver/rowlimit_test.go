package uiserver

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/monyskow/metis/internal/server"
)

// rowEngine is a fake httpserver for the row limit: it answers the single
// SELECT check with check and any other query with rows rows.
type rowEngine struct {
	check func(w http.ResponseWriter, r *http.Request)
	rows  int
}

func isCheck(body string) bool { return strings.HasPrefix(body, "SELECT coalesce(") }

func (e *rowEngine) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// upstream read the body already; it is in its log.
		body := r.Header.Get("X-Test-Body")
		if isCheck(body) {
			e.check(w, r)
			return
		}
		data := make([]string, e.rows)
		for i := range data {
			data[i] = fmt.Sprintf("[%d]", i)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"meta":[{"name":"i","type":"BIGINT"}],"data":[%s],"rows":%d,"statistics":{"elapsed":0.0,"rows_read":0,"bytes_read":0}}`,
			strings.Join(data, ","), e.rows)
	}
}

func answer(ok bool) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"meta":[{"name":"ok","type":"BOOLEAN"}],"data":[[%t]],"rows":1}`, ok)
	}
}

// setupRows starts a proxy with the given options against e. The upstream
// handler sees the body in X-Test-Body, since newUpstream reads it first.
func setupRows(t *testing.T, opt Options, e *rowEngine) *fixture {
	t.Helper()
	opt.Key = "k"
	var f *fixture
	f = setup(t, opt, func(w http.ResponseWriter, r *http.Request) {
		_, body := f.up.last(t)
		r.Header.Set("X-Test-Body", body)
		e.handler(t)(w, r)
	})
	return f
}

func jsonCompact() reqOpt { return withHeader("format", "JSONCompact") }

// queries returns the bodies upstream got that are not checks, and the
// number of checks.
func (u *upstream) queries() (q []string, checks int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, b := range u.body {
		if isCheck(b) {
			checks++
		} else {
			q = append(q, b)
		}
	}
	return q, checks
}

func TestRowLimit(t *testing.T) {
	e := &rowEngine{check: answer(true)}
	f := setupRows(t, Options{MaxRows: 3}, e)

	e.rows = 3
	resp, body := f.do(t, "POST", "/api/", "SELECT * FROM t ;\n ", withKey("k"), jsonCompact(), withHeader("Accept-Encoding", "br"))
	if resp.StatusCode != 200 || !strings.Contains(body, `"rows":3`) {
		t.Fatalf("at the limit: %d %s", resp.StatusCode, body)
	}
	q, checks := f.up.queries()
	if checks != 1 || len(q) != 1 || q[0] != "SELECT * FROM (\nSELECT * FROM t\n) LIMIT 4" {
		t.Errorf("checks %d, queries %q", checks, q)
	}
	got, _ := f.up.last(t)
	// The transport may ask for gzip, which it then decodes itself.
	if ae := got.Header.Get("Accept-Encoding"); ae != "" && ae != "gzip" {
		t.Errorf("limited query sent with the browser's Accept-Encoding %q", ae)
	}

	e.rows = 4
	resp, body = f.do(t, "POST", "/api/", "SELECT * FROM t", withKey("k"), jsonCompact())
	if resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("over the limit: status %d", resp.StatusCode)
	}
	for _, w := range []string{"more than 3 rows", "LIMIT", "COPY TO", "-max-rows"} {
		if !strings.Contains(body, w) {
			t.Errorf("message %q lacks %q", body, w)
		}
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") {
		t.Errorf("content type %q", resp.Header.Get("Content-Type"))
	}
}

func TestRowLimitDefault(t *testing.T) {
	e := &rowEngine{check: answer(true)}
	f := setupRows(t, Options{}, e)
	f.do(t, "POST", "/api/", "FROM t", withKey("k"), jsonCompact())
	if q, _ := f.up.queries(); len(q) != 1 || !strings.HasSuffix(q[0], ") LIMIT 100001") {
		t.Errorf("queries %q", q)
	}
}

func TestRowLimitHuge(t *testing.T) {
	// LIMIT n+1 must not overflow to a negative LIMIT.
	e := &rowEngine{check: answer(true), rows: 1}
	f := setupRows(t, Options{MaxRows: math.MaxInt64}, e)
	if resp, _ := f.do(t, "POST", "/api/", "FROM t", withKey("k"), jsonCompact()); resp.StatusCode != 200 {
		t.Errorf("status %d", resp.StatusCode)
	}
	if q, _ := f.up.queries(); len(q) != 1 || !strings.HasSuffix(q[0], ") LIMIT 9223372036854775807") {
		t.Errorf("queries %q", q)
	}
}

func TestRowLimitPassesUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name  string
		check func(http.ResponseWriter, *http.Request)
	}{
		{"not a single SELECT", answer(false)},
		{"engine error", func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "boom", 500) }},
		{"odd answer", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"data":[["yes"]]}`) }},
		{"no answer", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"data":[]}`) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &rowEngine{check: tc.check, rows: 10}
			f := setupRows(t, Options{MaxRows: 3}, e)
			resp, body := f.do(t, "POST", "/api/", "SELECT 1; SELECT 2;", withKey("k"), jsonCompact())
			if resp.StatusCode != 200 || !strings.Contains(body, `"rows":10`) {
				t.Errorf("%d %s", resp.StatusCode, body)
			}
			if q, checks := f.up.queries(); checks != 1 || len(q) != 1 || q[0] != "SELECT 1; SELECT 2;" {
				t.Errorf("checks %d, queries %q", checks, q)
			}
		})
	}
}

func TestRowLimitNoCheck(t *testing.T) {
	big := "SELECT '" + strings.Repeat("x", maxCheckedSQL) + "'"
	for _, tc := range []struct {
		name, method, format, sql string
		max                       int64
	}{
		{"GET", "GET", "JSONCompact", "", 3},
		{"other format", "POST", "JSONEachRow", "SELECT 1", 3},
		{"no format", "POST", "", "SELECT 1", 3},
		{"limit off", "POST", "JSONCompact", "SELECT 1", -1},
		{"long SQL", "POST", "JSONCompact", big, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &rowEngine{check: answer(true), rows: 10}
			f := setupRows(t, Options{MaxRows: tc.max}, e)
			opts := []reqOpt{withKey("k")}
			if tc.format != "" {
				opts = append(opts, withHeader("format", tc.format))
			}
			resp, _ := f.do(t, tc.method, "/api/", tc.sql, opts...)
			if resp.StatusCode != 200 {
				t.Errorf("status %d", resp.StatusCode)
			}
			if q, checks := f.up.queries(); checks != 0 || len(q) != 1 || q[0] != tc.sql {
				t.Errorf("checks %d, %d queries", checks, len(q))
			}
		})
	}
}

func TestRowLimitQuoting(t *testing.T) {
	e := &rowEngine{check: answer(true), rows: 1}
	f := setupRows(t, Options{MaxRows: 3}, e)
	sql := "SELECT 'it''s' AS a -- don't"
	f.do(t, "POST", "/api/", sql, withKey("k"), jsonCompact())
	f.up.mu.Lock()
	check := f.up.body[0]
	f.up.mu.Unlock()
	want := "json_serialize_sql('SELECT ''it''''s'' AS a -- don''t') AS a, " +
		"json_serialize_sql('SELECT * FROM (\nSELECT ''it''''s'' AS a -- don''t\n) LIMIT 4') AS b"
	if !strings.Contains(check, want) {
		t.Errorf("check\n%s\nlacks\n%s", check, want)
	}
	if q, _ := f.up.queries(); len(q) != 1 || q[0] != wrapSQL(sql, 4) {
		t.Errorf("queries %q", q)
	}
}

func TestRowLimitCheckToken(t *testing.T) {
	e := &rowEngine{check: answer(true), rows: 1}
	f := setupRows(t, Options{MaxRows: 3}, e)
	f.do(t, "POST", "/api/", "SELECT 1", withKey("k"), jsonCompact())
	f.up.mu.Lock()
	defer f.up.mu.Unlock()
	if len(f.up.reqs) != 2 {
		t.Fatalf("%d requests", len(f.up.reqs))
	}
	r := f.up.reqs[0]
	if r.Header.Get(server.APIKeyHeader) != "engine-token" || r.Header.Get("format") != "JSONCompact" || !r.Close {
		t.Errorf("check request headers %v, close %v", r.Header, r.Close)
	}
}

func TestRowLimitCancel(t *testing.T) {
	// A browser that gives up during the check cancels it.
	gone := make(chan struct{})
	var once sync.Once
	e := &rowEngine{check: func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
		once.Do(func() { close(gone) })
	}}
	f := setupRows(t, Options{MaxRows: 3}, e)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "POST", f.ts.URL+"/api/", strings.NewReader("SELECT 1"))
	req.Header.Set(server.APIKeyHeader, "k")
	req.Header.Set("format", "JSONCompact")
	addToken(f.h, req)
	if resp, err := f.ts.Client().Do(req); err == nil {
		_ = resp.Body.Close()
		t.Fatal("request did not fail")
	}
	select {
	case <-gone:
	case <-time.After(5 * time.Second):
		t.Error("check request not cancelled")
	}
}

func TestRowLimitKeepsByteCap(t *testing.T) {
	e := &rowEngine{check: answer(true), rows: 50}
	f := setupRows(t, Options{MaxRows: 100, MaxResponseBytes: 100}, e)
	resp, body := f.do(t, "POST", "/api/", "SELECT 1", withKey("k"), jsonCompact())
	if resp.StatusCode != http.StatusInternalServerError || !strings.Contains(body, "100 bytes") {
		t.Errorf("%d %s", resp.StatusCode, body)
	}
}

func TestRowLimitEngineError(t *testing.T) {
	// A DuckDB error passes as it is.
	e := &rowEngine{check: answer(true)}
	var f *fixture
	f = setup(t, Options{Key: "k", MaxRows: 3}, func(w http.ResponseWriter, r *http.Request) {
		if _, b := f.up.last(t); isCheck(b) {
			e.check(w, r)
			return
		}
		http.Error(w, "Binder Error: no table t", 500)
	})
	resp, body := f.do(t, "POST", "/api/", "FROM t", withKey("k"), jsonCompact())
	if resp.StatusCode != 500 || !strings.Contains(body, "Binder Error") {
		t.Errorf("%d %s", resp.StatusCode, body)
	}
}

func TestTrimSQL(t *testing.T) {
	for in, want := range map[string]string{
		"SELECT 1":            "SELECT 1",
		"SELECT 1;":           "SELECT 1",
		"SELECT 1 ; ;\n\t ":   "SELECT 1",
		"SELECT 1; -- c":      "SELECT 1; -- c",
		"  SELECT 1":          "  SELECT 1",
		"SELECT ';'":          "SELECT ';'",
		"SELECT 1;\r\n":       "SELECT 1",
		";;":                  "",
		"SELECT 1; SELECT 2;": "SELECT 1; SELECT 2",
	} {
		if got := trimSQL(in); got != want {
			t.Errorf("trimSQL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestResultRows(t *testing.T) {
	for _, tc := range []struct {
		body string
		n    int64
		ok   bool
	}{
		{`{"meta":[],"data":[[1],[2]],"rows":2,"statistics":{"elapsed":0.0,"rows_read":0,"bytes_read":0}}`, 2, true},
		{`{"meta":[],"data":[[1],[2]],"rows":2}`, 2, true},
		{`{"meta":[],"data":[[1],[2]],"rows":2}` + "\n", 2, true},
		// No rows field: count data.
		{`{"meta":[],"data":[[1],[2],[3]]}`, 3, true},
		// A nested "rows" in data is not the count.
		{`{"meta":[],"data":[[{"rows":9}],[{"rows":9}]]}`, 2, true},
		{`not json`, 0, false},
		{`{"meta":[]}`, 0, false},
	} {
		n, ok := resultRows([]byte(tc.body))
		if n != tc.n || ok != tc.ok {
			t.Errorf("resultRows(%s) = %d, %v, want %d, %v", tc.body, n, ok, tc.n, tc.ok)
		}
	}
}
