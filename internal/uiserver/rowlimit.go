package uiserver

import (
	"bytes"
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/monyskow/metis/internal/server"
)

// DefaultMaxRows is the most rows one UI query may return. httpserver
// builds the whole result in memory, outside memory_limit, before it sends
// a byte, so a table preview of a big table could take all the RAM.
const DefaultMaxRows int64 = 100000

// MaxMaxRows is the highest row limit: the query runs with LIMIT n+1,
// which must not overflow.
const MaxMaxRows int64 = math.MaxInt64 - 1

// maxCheckedSQL is the longest query the row limit applies to. Longer ones
// pass unchanged; nobody types a 1 MB SELECT.
const maxCheckedSQL = 1 << 20

// checkTimeout bounds the engine's answer to the single SELECT check. It
// takes about a millisecond; a query passes unchanged when it times out.
const checkTimeout = 5 * time.Second

// errTooManyRows marks a result with more rows than the limit.
var errTooManyRows = errors.New("too many rows")

// limitRows replaces the body of r with sql wrapped in a LIMIT when the
// engine at addr says sql is a single SELECT. It reports whether it did.
// Any other answer, or none, leaves the query as it was. It also reports
// whether the query may change how the engine parses later queries (see
// mayChangeParser), which makes the cached check answers stale.
func (h *Handler) limitRows(r *http.Request, addr string) (limited, changesParser bool) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxCheckedSQL+1))
	if err != nil || len(body) > maxCheckedSQL {
		// The proxy reads the rest, or meets the same error.
		r.Body = readCloser{io.MultiReader(bytes.NewReader(body), r.Body), r.Body}
		return false, true
	}
	sql := trimSQL(string(body))
	wrapped := wrapSQL(sql, h.maxRows+1)
	ok, err := h.cachedSingleSelect(r.Context(), addr, sql, wrapped)
	if err != nil && r.Context().Err() == nil {
		h.logger.Printf("%s: row limit check: %v", r.URL.Path, err)
	}
	if ok {
		body = []byte(wrapped)
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	return ok, !ok && mayChangeParser(sql)
}

// parserWords match the statements that can change how DuckDB parses later
// text: LOAD of a parser extension (such as prql), SET and RESET of a
// parser setting (such as enable_legacy_parser), PRAGMA, and CALL of a
// pragma function. A keyword cannot be quoted or split by a comment, so
// such a statement always contains one of these words. Other text that
// contains them (OFFSET, UPDATE ... SET, a column named loaded) only costs
// a cache that starts over.
var parserWords = regexp.MustCompile(`(?i)load|set|pragma|call`)

// mayChangeParser reports whether sql, a query that is not a single
// SELECT, may change how later queries parse. A single SELECT cannot.
func mayChangeParser(sql string) bool {
	return parserWords.MatchString(sql)
}

type readCloser struct {
	io.Reader
	io.Closer
}

// trimSQL drops trailing blanks and semicolons, which the subquery cannot
// hold.
func trimSQL(s string) string {
	return strings.TrimRight(s, " \t\r\n\f\v;")
}

// wrapSQL puts sql in a subquery with a LIMIT. The line breaks keep a
// trailing -- comment from swallowing the closing parenthesis.
func wrapSQL(sql string, limit int64) string {
	return "SELECT * FROM (\n" + sql + "\n) LIMIT " + strconv.FormatInt(limit, 10)
}

// quoteSQL makes s a SQL string literal.
func quoteSQL(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// checkSQL asks the engine whether sql and its wrapped form each parse as
// exactly one SELECT. json_serialize_sql parses without running or binding
// anything; it fails for every statement but SELECT (PIVOT, EXPLAIN, CALL
// and PRAGMA included) and lists one entry per statement. DESCRIBE, SHOW,
// SUMMARIZE, FROM-first and VALUES are SELECTs to it.
func checkSQL(sql, wrapped string) string {
	one := func(col string) string {
		return col + "->>'$.error' = 'false' AND json_array_length(" + col + ", '$.statements') = 1"
	}
	return "SELECT coalesce(" + one("a") + " AND " + one("b") + ", false) AS ok FROM (SELECT " +
		"json_serialize_sql(" + quoteSQL(sql) + ") AS a, " +
		"json_serialize_sql(" + quoteSQL(wrapped) + ") AS b)"
}

// singleSelect runs checkSQL on the engine at addr.
func (h *Handler) singleSelect(ctx context.Context, addr, sql, wrapped string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+"/", strings.NewReader(checkSQL(sql, wrapped)))
	if err != nil {
		return false, err
	}
	req.Header.Set(server.APIKeyHeader, h.eng.Token())
	req.Header.Set("format", "JSONCompact")
	resp, err := h.client.Do(req)
	if err != nil {
		return false, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return false, err
	}
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("status %d: %s", resp.StatusCode, firstLine(string(b)))
	}
	var ans struct {
		Data [][]bool `json:"data"`
	}
	if err := json.Unmarshal(b, &ans); err != nil || len(ans.Data) != 1 || len(ans.Data[0]) != 1 {
		return false, fmt.Errorf("unexpected answer %.200q", b)
	}
	return ans.Data[0][0], nil
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return s
}

// limitBody reads a limited query's JSONCompact answer and fails with
// errTooManyRows when it has more than h.maxRows rows. The answer is at
// most h.maxRows+1 rows, and the size cap still applies while reading.
func (h *Handler) limitBody(resp *http.Response) error {
	if h.max >= 0 && resp.ContentLength > h.max {
		return fmt.Errorf("%w: %d bytes", errTooLarge, resp.ContentLength)
	}
	var rd io.Reader = resp.Body
	if h.max >= 0 {
		rd = &capReader{rc: resp.Body, left: h.max}
	}
	body, err := io.ReadAll(rd)
	_ = resp.Body.Close()
	if err != nil {
		return err
	}
	if n, ok := resultRows(body); ok && n > h.maxRows {
		return fmt.Errorf("%w: more than %d", errTooManyRows, h.maxRows)
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
	resp.Header.Del("Transfer-Encoding")
	return nil
}

// rowsTail matches the end of a JSONCompact answer:
// ...]],"rows":N,"statistics":{...}}. Only numbers follow "rows", so the
// match is the top-level field, never a string or a nested value in data.
var rowsTail = regexp.MustCompile(`"rows":(\d+)(,"statistics":\{[^{}"]*("[a-z_]+":[^{}"]*)*\})?\}\s*$`)

// resultRows returns the row count of a JSONCompact answer: the rows field
// at its end, else the length of data.
func resultRows(body []byte) (int64, bool) {
	if i := bytes.LastIndex(body, []byte(`"rows":`)); i >= 0 {
		if m := rowsTail.FindSubmatch(body[i:]); m != nil {
			if n, err := strconv.ParseInt(string(m[1]), 10, 64); err == nil {
				return n, true
			}
		}
	}
	var v struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &v); err != nil || v.Data == nil {
		return 0, false
	}
	return int64(len(v.Data)), true
}

// tooManyRowsMessage is shown by Duck-UI as the query's error.
func (h *Handler) tooManyRowsMessage() string {
	return fmt.Sprintf("metis: the result has more than %d rows, the limit for the UI. "+
		"Add LIMIT to the query, write the result to a file with COPY TO, "+
		"or start metis serve with a higher -max-rows.", h.maxRows)
}

// maxCacheEntries bounds the check cache. A catalog load sends one DESCRIBE
// per table, and a reload sends the same texts again, so this covers the
// catalog of a few thousand tables.
const maxCacheEntries = 4096

// maxCachedSQL is the longest wrapped query whose check answer is cached,
// which keeps the cache under about 16 MB. Longer queries are checked every
// time; they are typed by hand, not sent in bulk by the catalog.
const maxCachedSQL = 4 << 10

// checkCache keeps the engine's answers to the single SELECT check, keyed
// by the wrapped query. The wrapped text holds both the query and the
// limit, so a different text or limit is a different key. The answer
// depends only on the engine's parser, so it stays valid while the same
// engine process runs and nothing changes its parser. The cache starts over
// on a new engine process (engineSeen), and is off while a query that may
// change the parser runs (beginChange, endChange). It is safe for
// concurrent use.
type checkCache struct {
	max int // most entries

	mu       sync.Mutex
	entries  map[string]*list.Element // key -> element of order
	order    *list.List               // *checkEntry, most recently used first
	starts   uint64                   // engine process the answers came from
	gen      uint64                   // bumped by every reset
	changing int                      // queries in flight that may change the parser
	off      bool                     // off until the next engine process, see endChange
}

type checkEntry struct {
	key string
	ok  bool
}

func newCheckCache(maxEntries int) *checkCache {
	return &checkCache{max: maxEntries, entries: map[string]*list.Element{}, order: list.New()}
}

// engineSeen notes the engine process of a request (Engine.Starts) and
// returns the cache generation to hand to put. A new process may run other
// SQL at start, such as an edited sources.sql that loads a parser
// extension, so the cache starts over.
func (c *checkCache) engineSeen(starts uint64) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if starts != c.starts {
		c.resetLocked()
		c.starts = starts
		c.off = false
	}
	return c.gen
}

// usable reports whether the cache may serve and store answers.
func (c *checkCache) usable() bool { return c.changing == 0 && !c.off }

// get returns the cached answer for key and whether there was one.
func (c *checkCache) get(key string) (ok, found bool) {
	if len(key) > maxCachedSQL {
		return false, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.usable() {
		return false, false
	}
	el, found := c.entries[key]
	if !found {
		return false, false
	}
	c.order.MoveToFront(el)
	return el.Value.(*checkEntry).ok, true
}

// put stores the answer ok for key. A check that started before a reset
// (gen is older) may have been answered by another engine process or by
// the parser before a change, so its answer is dropped.
func (c *checkCache) put(gen uint64, key string, ok bool) {
	if len(key) > maxCachedSQL {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if gen != c.gen || !c.usable() {
		return
	}
	if el, found := c.entries[key]; found {
		el.Value.(*checkEntry).ok = ok
		c.order.MoveToFront(el)
		return
	}
	c.entries[key] = c.order.PushFront(&checkEntry{key: key, ok: ok})
	if c.order.Len() > c.max {
		oldest := c.order.Back()
		c.order.Remove(oldest)
		delete(c.entries, oldest.Value.(*checkEntry).key)
	}
}

// beginChange empties the cache and turns it off before a query that may
// change the parser goes to the engine. Checks in flight then belong to
// an old generation, so their answers are dropped.
func (c *checkCache) beginChange() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.changing++
	c.resetLocked()
}

// endChange follows beginChange once the query has ended. Checks that
// overlapped it may have seen the parser before the change, so the cache
// starts over again. A query that did not end normally (the browser went
// away) may still run in the engine, which does not stop an aborted query,
// and change the parser later: the cache then stays off until the next
// engine process.
func (c *checkCache) endChange(ended bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.changing--
	c.resetLocked()
	if !ended {
		c.off = true
	}
}

func (c *checkCache) resetLocked() {
	c.entries = map[string]*list.Element{}
	c.order.Init()
	c.gen++
}

// cachedSingleSelect answers the single SELECT check from h.checks, or asks
// the engine at addr and caches its answer. A failed check (HTTP error,
// timeout, odd answer) is not cached, so the next identical query asks
// again.
func (h *Handler) cachedSingleSelect(ctx context.Context, addr, sql, wrapped string) (bool, error) {
	gen := h.checks.engineSeen(h.eng.Starts())
	if ok, found := h.checks.get(wrapped); found {
		return ok, nil
	}
	ok, err := h.singleSelect(ctx, addr, sql, wrapped)
	if err != nil {
		return false, err
	}
	h.checks.put(gen, wrapped, ok)
	return ok, nil
}
