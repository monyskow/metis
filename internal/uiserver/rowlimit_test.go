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

// checksAfter sends sql as a UI query and returns how many check requests
// upstream got in total.
func checksAfter(t *testing.T, f *fixture, sql string) int {
	t.Helper()
	if resp, body := f.do(t, "POST", "/api/", sql, withKey("k"), jsonCompact()); resp.StatusCode != 200 {
		t.Fatalf("%s: status %d %s", sql, resp.StatusCode, body)
	}
	_, checks := f.up.queries()
	return checks
}

func TestRowLimitCheckCached(t *testing.T) {
	e := &rowEngine{check: answer(true), rows: 1}
	f := setupRows(t, Options{MaxRows: 3}, e)
	if n := checksAfter(t, f, "SELECT 1"); n != 1 {
		t.Fatalf("first query: %d checks", n)
	}
	// Trailing blanks and semicolons go before the lookup, as before the check.
	if n := checksAfter(t, f, "SELECT 1 ;\n"); n != 1 {
		t.Errorf("identical query: %d checks, want no new one", n)
	}
	if q, _ := f.up.queries(); len(q) != 2 || q[1] != wrapSQL("SELECT 1", 4) {
		t.Errorf("a cached answer must still wrap the query: %q", q)
	}
	if n := checksAfter(t, f, "SELECT 2"); n != 2 {
		t.Errorf("other text: %d checks, want 2", n)
	}
	f.h.maxRows = 5
	if n := checksAfter(t, f, "SELECT 1"); n != 3 {
		t.Errorf("other limit: %d checks, want 3", n)
	}
}

func TestRowLimitCheckCachedNo(t *testing.T) {
	// "Not a single SELECT" is an answer too, and passes the query unchanged.
	e := &rowEngine{check: answer(false), rows: 1}
	f := setupRows(t, Options{MaxRows: 3}, e)
	checksAfter(t, f, "SELECT 1; SELECT 2")
	if n := checksAfter(t, f, "SELECT 1; SELECT 2"); n != 1 {
		t.Errorf("%d checks, want 1", n)
	}
	if q, _ := f.up.queries(); len(q) != 2 || q[1] != "SELECT 1; SELECT 2" {
		t.Errorf("queries %q", q)
	}
}

func TestRowLimitCheckFailureNotCached(t *testing.T) {
	for _, tc := range []struct {
		name  string
		check func(http.ResponseWriter, *http.Request)
	}{
		{"engine error", func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "boom", 500) }},
		{"odd answer", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"data":[]}`) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &rowEngine{check: tc.check, rows: 1}
			f := setupRows(t, Options{MaxRows: 3}, e)
			checksAfter(t, f, "SELECT 1")
			if n := checksAfter(t, f, "SELECT 1"); n != 2 {
				t.Errorf("after a failed check: %d checks, want 2", n)
			}
			// Once the engine answers, the answer is used and cached.
			e.check = answer(true)
			if n := checksAfter(t, f, "SELECT 1"); n != 3 {
				t.Errorf("%d checks, want 3", n)
			}
			if n := checksAfter(t, f, "SELECT 1"); n != 3 {
				t.Errorf("%d checks, want 3", n)
			}
			if q, _ := f.up.queries(); q[len(q)-1] != wrapSQL("SELECT 1", 4) {
				t.Errorf("queries %q", q)
			}
		})
	}
}

func TestRowLimitCheckTimeoutNotCached(t *testing.T) {
	// A browser that gives up during the check cancels it, like a timeout:
	// no answer, nothing cached.
	block := make(chan struct{})
	e := &rowEngine{check: func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-block:
			answer(true)(w, r)
		case <-r.Context().Done():
		}
	}, rows: 1}
	f := setupRows(t, Options{MaxRows: 3}, e)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "POST", f.ts.URL+"/api/", strings.NewReader("SELECT 1"))
	req.Header.Set(server.APIKeyHeader, "k")
	req.Header.Set("format", "JSONCompact")
	if resp, err := f.ts.Client().Do(req); err == nil {
		_ = resp.Body.Close()
		t.Fatal("request did not fail")
	}
	close(block)
	if n := checksAfter(t, f, "SELECT 1"); n != 2 {
		t.Errorf("after a cancelled check: %d checks, want 2", n)
	}
}

func TestRowLimitCacheClearedOnRestart(t *testing.T) {
	// A restart on the same address, with no request while it was down.
	e := &rowEngine{check: answer(true), rows: 1}
	f := setupRows(t, Options{MaxRows: 3}, e)
	checksAfter(t, f, "SELECT 1")
	if n := checksAfter(t, f, "SELECT 1"); n != 1 {
		t.Fatalf("%d checks, want 1", n)
	}
	f.eng.starts.Add(1)
	if n := checksAfter(t, f, "SELECT 1"); n != 2 {
		t.Errorf("after a restart: %d checks, want 2", n)
	}
}

func TestRowLimitCacheClearedOnParserChange(t *testing.T) {
	// Only the SELECTs are single SELECTs; LOAD, SET and CREATE are not.
	e := &rowEngine{check: func(w http.ResponseWriter, r *http.Request) {
		answer(strings.Contains(r.Header.Get("X-Test-Body"), "SELECT 1"))(w, r)
	}, rows: 1}
	f := setupRows(t, Options{MaxRows: 3}, e)
	checksAfter(t, f, "SELECT 1")
	if n := checksAfter(t, f, "SELECT 1"); n != 1 {
		t.Fatalf("%d checks, want 1", n)
	}
	// Not a single SELECT, and no word that could change the parser: the
	// cache stays, so a catalog reload after DDL is still answered from it.
	checksAfter(t, f, "CREATE TABLE t (i INTEGER)")
	if n := checksAfter(t, f, "SELECT 1"); n != 2 {
		t.Errorf("after CREATE: %d checks, want 2 (one for the CREATE)", n)
	}
	want := 2
	for _, sql := range []string{"LOAD prql", "set enable_legacy_parser = true", "RESET enable_legacy_parser", "PRAGMA x", "CALL x()"} {
		checksAfter(t, f, sql)
		want += 2 // the query itself, then SELECT 1 again
		if n := checksAfter(t, f, "SELECT 1"); n != want {
			t.Errorf("after %q: %d checks, want %d", sql, n, want)
			want = n
		}
	}
}

func TestRowLimitCacheClearedByUncheckedQuery(t *testing.T) {
	// A query the proxy does not read (here another format) may be a LOAD.
	e := &rowEngine{check: answer(true), rows: 1}
	f := setupRows(t, Options{MaxRows: 3}, e)
	checksAfter(t, f, "SELECT 1")
	f.do(t, "POST", "/api/", "LOAD prql", withKey("k"), withHeader("format", "JSONEachRow"))
	if n := checksAfter(t, f, "SELECT 1"); n != 2 {
		t.Errorf("%d checks, want 2", n)
	}
}

func TestMayChangeParser(t *testing.T) {
	for sql, want := range map[string]bool{
		"LOAD prql":                              true,
		"  load\tprql":                           true,
		"INSTALL prql FROM community; LOAD prql": true,
		"SET enable_legacy_parser = true":        true,
		"reset enable_legacy_parser":             true,
		"PRAGMA enable_profiling":                true,
		"CALL pragma_version()":                  true,
		"CREATE TABLE t (i INTEGER)":             false,
		"DROP TABLE t":                           false,
		"ATTACH 'x.duckdb' AS x":                 false,
	} {
		if got := mayChangeParser(sql); got != want {
			t.Errorf("mayChangeParser(%q) = %v, want %v", sql, got, want)
		}
	}
}

func TestCheckCacheNewEngine(t *testing.T) {
	c := newCheckCache(10)
	gen := c.engineSeen(1)
	c.put(gen, "a", true)
	if gen := c.engineSeen(1); gen != c.gen {
		t.Fatal("same engine changed the generation")
	}
	if _, found := c.get("a"); !found {
		t.Fatal("answer lost for the same engine")
	}
	c.engineSeen(2)
	if _, found := c.get("a"); found {
		t.Error("answer of the old engine kept after a restart")
	}
}

func TestCheckCacheStalePut(t *testing.T) {
	// A check that started before a reset may have been answered by the old
	// engine.
	c := newCheckCache(10)
	gen := c.engineSeen(1)
	c.beginChange()
	c.endChange(true)
	c.put(gen, "a", true)
	if _, found := c.get("a"); found {
		t.Error("stale answer cached")
	}
}

func TestCheckCacheEviction(t *testing.T) {
	c := newCheckCache(2)
	gen := c.engineSeen(1)
	c.put(gen, "a", true)
	c.put(gen, "b", false)
	c.get("a") // a is now the most recently used
	c.put(gen, "c", true)
	if _, found := c.get("b"); found {
		t.Error("least recently used entry b not evicted")
	}
	for k, want := range map[string]bool{"a": true, "c": true} {
		if ok, found := c.get(k); !found || ok != want {
			t.Errorf("get(%q) = %v, %v", k, ok, found)
		}
	}
	if c.order.Len() != 2 || len(c.entries) != 2 {
		t.Errorf("%d entries in list, %d in map", c.order.Len(), len(c.entries))
	}
}

func TestCheckCacheKeySize(t *testing.T) {
	c := newCheckCache(10)
	gen := c.engineSeen(1)
	long := strings.Repeat("x", maxCachedSQL+1)
	c.put(gen, long, true)
	if _, found := c.get(long); found {
		t.Error("key over maxCachedSQL cached")
	}
	edge := long[:maxCachedSQL]
	c.put(gen, edge, true)
	if _, found := c.get(edge); !found {
		t.Error("key of maxCachedSQL bytes not cached")
	}
}

func TestRowLimitCacheConcurrent(t *testing.T) {
	// Run with -race. Every answer works both as a check answer and as a
	// one-row result, so the fake engine need not tell them apart.
	f := setup(t, Options{Key: "k", MaxRows: 3}, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"meta":[{"name":"ok","type":"BOOLEAN"}],"data":[[true]],"rows":1}`)
	})
	const workers, perWorker, texts = 8, 20, 5
	var wg sync.WaitGroup
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			default:
				f.h.checks.beginChange()
				time.Sleep(time.Millisecond)
				f.h.checks.endChange(true)
				time.Sleep(time.Millisecond)
			}
		}
	}()
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range perWorker {
				req, _ := http.NewRequest("POST", f.ts.URL+"/api/", strings.NewReader(fmt.Sprintf("SELECT %d", (w+i)%texts)))
				req.Header.Set(server.APIKeyHeader, "k")
				req.Header.Set("format", "JSONCompact")
				resp, err := f.ts.Client().Do(req)
				if err != nil {
					t.Error(err)
					return
				}
				_ = resp.Body.Close()
				if resp.StatusCode != 200 {
					t.Errorf("status %d", resp.StatusCode)
				}
			}
		}()
	}
	wg.Wait()
	close(stop)
	<-stopped

	// With the changes over and the cache empty, each text is checked
	// once, then answered from the cache.
	f.h.checks.beginChange()
	f.h.checks.endChange(true)
	_, before := f.up.queries()
	for range 2 {
		for i := range texts {
			checksAfter(t, f, fmt.Sprintf("SELECT %d", i))
		}
	}
	if _, after := f.up.queries(); after-before != texts {
		t.Errorf("%d checks for %d texts sent twice, want %d", after-before, texts, texts)
	}
}

// parserChangeEngine starts a proxy against a fake engine on which the
// query LOAD prql runs until release is closed or the request is
// cancelled; arrived is closed once it runs. The checks say that only
// texts with "SELECT 1" are single SELECTs.
func parserChangeEngine(t *testing.T) (f *fixture, arrived, release chan struct{}) {
	t.Helper()
	arrived, release = make(chan struct{}), make(chan struct{})
	f = setup(t, Options{Key: "k", MaxRows: 3}, func(w http.ResponseWriter, r *http.Request) {
		_, body := f.up.last(t)
		switch {
		case isCheck(body):
			answer(strings.Contains(body, "SELECT 1"))(w, r)
		case body == "LOAD prql":
			close(arrived)
			select {
			case <-release:
			case <-r.Context().Done():
			}
			_, _ = io.WriteString(w, `{"meta":[],"data":[],"rows":0}`)
		default:
			_, _ = io.WriteString(w, `{"meta":[{"name":"i","type":"INTEGER"}],"data":[[1]],"rows":1}`)
		}
	})
	return f, arrived, release
}

func TestRowLimitCacheOffDuringParserChange(t *testing.T) {
	f, arrived, release := parserChangeEngine(t)
	checksAfter(t, f, "SELECT 1")
	done := make(chan struct{})
	go func() {
		defer close(done)
		req, _ := http.NewRequest("POST", f.ts.URL+"/api/", strings.NewReader("LOAD prql"))
		req.Header.Set(server.APIKeyHeader, "k")
		req.Header.Set("format", "JSONCompact")
		resp, err := f.ts.Client().Do(req)
		if err != nil {
			t.Error(err)
			return
		}
		_ = resp.Body.Close()
	}()
	<-arrived
	// 1 check for the first SELECT 1, 1 for LOAD. While LOAD runs, the
	// cache neither serves the old answer nor stores a new one.
	if n := checksAfter(t, f, "SELECT 1"); n != 3 {
		t.Errorf("during LOAD: %d checks, want 3", n)
	}
	if n := checksAfter(t, f, "SELECT 1"); n != 4 {
		t.Errorf("during LOAD, again: %d checks, want 4", n)
	}
	close(release)
	<-done
	if n := checksAfter(t, f, "SELECT 1"); n != 5 {
		t.Errorf("after LOAD: %d checks, want 5", n)
	}
	if n := checksAfter(t, f, "SELECT 1"); n != 5 {
		t.Errorf("after LOAD, again: %d checks, want 5 (cached)", n)
	}
}

func TestRowLimitCacheOffAfterAbortedParserChange(t *testing.T) {
	// The engine keeps running an aborted query, so the LOAD may take
	// effect at any later time: no caching until the engine restarts.
	f, arrived, _ := parserChangeEngine(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		req, _ := http.NewRequestWithContext(ctx, "POST", f.ts.URL+"/api/", strings.NewReader("LOAD prql"))
		req.Header.Set(server.APIKeyHeader, "k")
		req.Header.Set("format", "JSONCompact")
		if resp, err := f.ts.Client().Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()
	<-arrived
	cancel()
	<-done
	// Wait until the proxy has noticed: endChange runs when serveAPI ends.
	deadline := time.Now().Add(5 * time.Second)
	for {
		f.h.checks.mu.Lock()
		off := f.h.checks.off && f.h.checks.changing == 0
		f.h.checks.mu.Unlock()
		if off || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	checksAfter(t, f, "SELECT 1")
	if n := checksAfter(t, f, "SELECT 1"); n != 3 {
		t.Errorf("after an aborted LOAD: %d checks, want 3 (no caching)", n)
	}
	f.eng.starts.Add(1)
	checksAfter(t, f, "SELECT 1")
	if n := checksAfter(t, f, "SELECT 1"); n != 4 {
		t.Errorf("after a restart: %d checks, want 4 (cached again)", n)
	}
}
