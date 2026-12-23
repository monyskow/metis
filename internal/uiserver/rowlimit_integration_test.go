package uiserver

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/monyskow/metis/internal/server"
)

// TestRealRowLimit runs the row limit against the real engine (see
// realServer).
func TestRealRowLimit(t *testing.T) {
	s := realServer(t)
	serve := func(maxRows int64) (*Handler, func(sql string) (int, string)) {
		h, err := New(fstest.MapFS{"index.html": {Data: []byte("<html>")}}, s, Options{MaxRows: maxRows})
		if err != nil {
			t.Fatal(err)
		}
		ts := httptest.NewServer(h)
		t.Cleanup(ts.Close)
		return h, func(sql string) (int, string) {
			t.Helper()
			req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/", strings.NewReader(sql))
			req.Header.Set(server.APIKeyHeader, h.Key())
			req.Header.Set("format", "JSONCompact")
			addToken(h, req)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			b, _ := io.ReadAll(resp.Body)
			return resp.StatusCode, string(b)
		}
	}
	h, limited := serve(5)
	_, plain := serve(-1)
	if code, body := plain("CREATE TABLE t AS SELECT range AS x, range % 3 AS g FROM range(4)"); code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	stats := regexp.MustCompile(`,"statistics":\{[^}]*\}`)
	for _, tc := range []struct {
		sql     string
		wrapped bool
	}{
		{"SELECT x FROM t", true},
		{"FROM t", true},
		{"FROM t SELECT x", true},
		{"WITH a AS (SELECT 1 AS v) SELECT * FROM a", true},
		{"VALUES (1), (2)", true},
		{"SELECT 1 UNION ALL SELECT 2", true},
		{"DESCRIBE t", true},
		{"DESCRIBE SELECT 1", true},
		{"SHOW TABLES", true},
		{"SHOW ALL TABLES", true},
		{"SUMMARIZE t", true},
		{"UNPIVOT t ON x INTO NAME n VALUE v", true},
		{"SELECT x FROM t ORDER BY x DESC", true},
		{"SELECT 1;", true},
		{"SELECT 1 ;\n", true},
		{"-- lead\nSELECT 1 -- trail", true},
		{"/* a */ SELECT 1 /* b */", true},
		{"SELECT 'it''s; -- not a comment'", true},
		{"SELECT 1; -- c", false},
		{"SELECT 1; SELECT 2", false},
		{"PIVOT t ON g USING sum(x)", false},
		{"EXPLAIN SELECT 1", false},
		{"CALL pragma_version()", false},
		{"PRAGMA version", false},
		{"CREATE OR REPLACE TABLE c1 AS SELECT 1 AS v", false},
		{"INSERT INTO c1 VALUES (2)", false},
		{"SET threads = 2", false},
		{"SELEC nope", false},
		{"SELECT 1) UNION (SELECT 2", false},
		{"", false},
	} {
		sql := trimSQL(tc.sql)
		ok, err := h.singleSelect(context.Background(), s.Addr(), sql, wrapSQL(sql, 6))
		if err != nil || ok != tc.wrapped {
			t.Errorf("%q: single SELECT %v (%v), want %v", tc.sql, ok, err, tc.wrapped)
		}
		lc, lb := limited(tc.sql)
		pc, pb := plain(tc.sql)
		if lc != pc || stats.ReplaceAllString(lb, "") != stats.ReplaceAllString(pb, "") {
			t.Errorf("%q: with the limit %d %s\nwithout %d %s", tc.sql, lc, lb, pc, pb)
		}
	}

	// Known side effect: the subquery renames duplicate columns.
	if code, body := limited("SELECT 1 AS a, 2 AS a"); code != 200 || !strings.Contains(body, `"a_1"`) {
		t.Errorf("duplicate names: %d %s", code, body)
	}
	if code, body := limited("SELECT * FROM range(5)"); code != 200 || !strings.Contains(body, `"rows":5`) {
		t.Errorf("at the limit: %d %s", code, body)
	}
	code, body := limited("SELECT * FROM range(6)")
	if code != http.StatusInternalServerError || !strings.Contains(body, "more than 5 rows") {
		t.Errorf("over the limit: %d %s", code, body)
	}

	// The engine stops at the limit: results far too big for memory fail
	// fast, and the engine answers after.
	_, deflt := serve(0)
	wide := "SELECT range"
	for i := range 19 {
		wide += fmt.Sprintf(", range::VARCHAR || 'some text in column %d' AS c%d", i, i)
	}
	for _, sql := range []string{
		"SELECT * FROM range(100_000_000)",
		wide + " FROM range(100_000_000)",
	} {
		begin := time.Now()
		code, body := deflt(sql)
		if code != http.StatusInternalServerError || !strings.Contains(body, "more than 100000 rows") {
			t.Errorf("%.40s: %d %.300s", sql, code, body)
		}
		d := time.Since(begin)
		if d > 10*time.Second {
			t.Errorf("%.40s: took %s", sql, d)
		}
		t.Logf("%.40s: %s", sql, d)
	}
	if code, body := deflt("SELECT 'still alive' AS s"); code != 200 || !strings.Contains(body, "still alive") {
		t.Errorf("after the limit: %d %s", code, body)
	}
}
