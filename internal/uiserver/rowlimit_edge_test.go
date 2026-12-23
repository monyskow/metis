package uiserver

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/monyskow/metis/internal/server"
)

// realProxy serves the UI proxy of s with the given row limit and returns a
// function that posts a query the way Duck-UI does.
func realProxy(t *testing.T, s *server.Server, opt Options) func(sql string) (int, string) {
	t.Helper()
	h, err := New(fstest.MapFS{"index.html": {Data: []byte("<html>")}}, s, opt)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return func(sql string) (int, string) {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/", strings.NewReader(sql))
		req.Header.Set(server.APIKeyHeader, h.Key())
		req.Header.Set("format", "JSONCompact")
		addToken(h, req)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Error(err)
			return 0, ""
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
}

var statsRE = regexp.MustCompile(`,"statistics":\{[^}]*\}`)

func TestRealRowLimitLiterals(t *testing.T) {
	s := realServer(t)
	limited := realProxy(t, s, Options{MaxRows: 3})
	plain := realProxy(t, s, Options{MaxRows: -1})
	for _, sql := range []string{
		`SELECT 'a''b' AS q`,
		`SELECT '--' AS c`,
		`SELECT '/* x */' AS c`,
		`SELECT ';' AS c;`,
		`SELECT 'x; SELECT 2' AS c`,
		`SELECT 'zażółć gęślą jaźń 日本語 😀' AS u`,
		"SELECT 1 AS a,\r\n 2 AS b\r\n-- trailing\r\n;\r\n",
		"SELECT 'multi\nline' AS m",
		"SELECT $$it's $$ AS d",
		`SELECT '"rows":99,"statistics":{}}' AS evil`,
		`SELECT '"rows":99}' AS evil FROM range(3)`,
		`SELECT '"rows":99}' AS evil FROM range(4)`,
		`SELECT 1 /* open`,
		`SELECT 1 -- c ; `,
		"SELECT 1\n;\n-- only comment after",
		"  \n\t",
		"SELECT 1 AS \"we\"\"ird\"",
	} {
		lc, lb := limited(sql)
		pc, pb := plain(sql)
		if sql == `SELECT '"rows":99}' AS evil FROM range(4)` {
			if lc != 500 || !strings.Contains(lb, "more than 3 rows") {
				t.Errorf("%q: %d %s", sql, lc, lb)
			}
			continue
		}
		if lc != pc || statsRE.ReplaceAllString(lb, "") != statsRE.ReplaceAllString(pb, "") {
			t.Errorf("%q:\nlimited %d %s\nplain   %d %s", sql, lc, lb, pc, pb)
		}
	}
}

func TestRealRowLimitOne(t *testing.T) {
	s := realServer(t)
	one := realProxy(t, s, Options{MaxRows: 1})
	if code, body := one("SELECT 1 AS x"); code != 200 || !strings.Contains(body, `"rows":1`) {
		t.Errorf("one row: %d %s", code, body)
	}
	if code, body := one("SELECT 1 WHERE false"); code != 200 || !strings.Contains(body, `"rows":0`) {
		t.Errorf("no rows: %d %s", code, body)
	}
	code, body := one("SELECT * FROM range(2)")
	if code != 500 || !strings.Contains(body, "more than 1 rows") {
		t.Errorf("two rows: %d %s", code, body)
	}
}

// A -sql-after file that locks the engine (#91) forbids loading
// extensions. The single-SELECT check calls json_serialize_sql, so it
// still has to work there, or the limit would silently be off.
func TestRealRowLimitLocked(t *testing.T) {
	lock := filepath.Join(t.TempDir(), "lock.sql")
	sql := "SET enable_external_access = false;\nSET lock_configuration = true;\n"
	if err := os.WriteFile(lock, []byte(sql), 0o644); err != nil {
		t.Fatal(err)
	}
	s := realServerWith(t, server.Options{SQLAfter: []string{lock}})
	limited := realProxy(t, s, Options{MaxRows: 3})
	if code, body := limited("LOAD sqlite_scanner"); code == 200 {
		t.Fatalf("engine not locked, LOAD ran: %s", body)
	}
	if code, body := limited("SELECT * FROM range(3)"); code != 200 || !strings.Contains(body, `"rows":3`) {
		t.Errorf("three rows: %d %s", code, body)
	}
	if code, body := limited("SELECT * FROM range(4)"); code != 500 || !strings.Contains(body, "more than 3 rows") {
		t.Errorf("four rows under the lock: %d %s, want the row limit error", code, body)
	}
}

func TestRealRowLimitSQLCap(t *testing.T) {
	s := realServer(t)
	limited := realProxy(t, s, Options{MaxRows: 3})
	for _, extra := range []int{0, 1, -1} {
		sql := "SELECT * FROM range(10) /*"
		sql += strings.Repeat("x", maxCheckedSQL-len(sql)-2+extra) + "*/"
		if len(sql) != maxCheckedSQL+extra {
			t.Fatalf("len %d", len(sql))
		}
		code, body := limited(sql)
		wantLimit := extra <= 0
		got := code == 500 && strings.Contains(body, "more than 3 rows")
		if wantLimit != got {
			t.Errorf("len %d: limited %v, want %v (%d %.120s)", len(sql), got, wantLimit, code, body)
		}
		if !wantLimit && (code != 200 || !strings.Contains(body, `"rows":10`)) {
			t.Errorf("len %d: %d %.120s", len(sql), code, body)
		}
	}
}

func TestRealRowLimitConcurrent(t *testing.T) {
	s := realServer(t)
	limited := realProxy(t, s, Options{MaxRows: 5})
	var wg sync.WaitGroup
	for i := range 24 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n := 3 + i%4 // 3..6 rows, limit 5
			code, body := limited(fmt.Sprintf("SELECT range AS x FROM range(%d)", n))
			if n <= 5 && (code != 200 || !strings.Contains(body, fmt.Sprintf(`"rows":%d`, n))) {
				t.Errorf("n=%d: %d %.200s", n, code, body)
			}
			if n > 5 && (code != 500 || !strings.Contains(body, "more than 5 rows")) {
				t.Errorf("n=%d: %d %.200s", n, code, body)
			}
		}()
	}
	wg.Wait()
}

func TestRealRowLimitAfterRestart(t *testing.T) {
	s := realServer(t)
	limited := realProxy(t, s, Options{MaxRows: 3})
	if code, body := limited("SELECT 1"); code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	if err := s.Restart(context.Background()); err != nil {
		t.Fatal(err)
	}
	if code, body := limited("SELECT * FROM range(4)"); code != 500 || !strings.Contains(body, "more than 3 rows") {
		t.Errorf("after restart: %d %s", code, body)
	}
	if code, body := limited("SELECT * FROM range(3)"); code != 200 || !strings.Contains(body, `"rows":3`) {
		t.Errorf("after restart: %d %s", code, body)
	}
}

func TestRowLimitByteCapExact(t *testing.T) {
	e := &rowEngine{check: answer(true), rows: 2}
	f := setupRows(t, Options{MaxRows: 5}, e)
	_, full := f.do(t, "POST", "/api/", "SELECT 1", withKey("k"), jsonCompact())
	n := int64(len(full))
	for _, tc := range []struct {
		max  int64
		code int
	}{{n, 200}, {n - 1, 500}, {n + 1, 200}} {
		f := setupRows(t, Options{MaxRows: 5, MaxResponseBytes: tc.max}, e)
		resp, body := f.do(t, "POST", "/api/", "SELECT 1", withKey("k"), jsonCompact())
		if resp.StatusCode != tc.code {
			t.Errorf("cap %d (body %d): status %d %.100s", tc.max, n, resp.StatusCode, body)
		}
		if tc.code == 200 && body != full {
			t.Errorf("cap %d: body changed", tc.max)
		}
	}
}

func TestResultRowsEdges(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		n          int64
		ok         bool
	}{
		{"text rows at end of string", `{"data":[["\"rows\":99}"]],"rows":1}`, 1, true},
		{"text rows with stats lookalike", `{"data":[["\"rows\":99,\"statistics\":{}}"]],"rows":1,"statistics":{"elapsed":0.1}}`, 1, true},
		{"rows missing, text in data", `{"data":[["\"rows\":99}"],["x"]]}`, 2, true},
		{"huge count falls back to data", `{"data":[],"rows":99999999999999999999}`, 0, true},
		{"crlf tail", "{\"data\":[],\"rows\":0}\r\n", 0, true},
	} {
		n, ok := resultRows([]byte(tc.body))
		if n != tc.n || ok != tc.ok {
			t.Errorf("%s: got %d, %v, want %d, %v", tc.name, n, ok, tc.n, tc.ok)
		}
	}
}
