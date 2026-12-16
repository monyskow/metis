package main

import (
	"bytes"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/monyskow/metis/internal/uiserver"
)

// maxTrackedSQL is how much of a query's text inflight keeps. The terminal
// shows less; the rest of a longer body still goes to the engine.
const maxTrackedSQL = 64 << 10

// maxShownSQL is how many characters of a query the memory message shows.
const maxShownSQL = 200

// maxShownQueries is how many running queries the memory message lists.
const maxShownQueries = 3

// inflight remembers the SQL of the /api/ requests the UI server is
// forwarding to the engine, so that the memory watchdog's message can name
// the query that was running when the engine was restarted.
type inflight struct {
	mu      sync.Mutex
	next    uint64
	running map[uint64]trackedQuery
}

type trackedQuery struct {
	sql   string
	since time.Time
}

// wrap returns h, remembering the SQL of each /api/ request while h serves
// it.
func (q *inflight) wrap(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sql := requestSQL(r)
		if sql == "" {
			h.ServeHTTP(w, r)
			return
		}
		id := q.add(sql)
		defer q.remove(id)
		h.ServeHTTP(w, r)
	})
}

// requestSQL returns the query of an /api/ request: the body of a POST (as
// Duck-UI sends it) or the q parameter of a GET. The body is put back for
// the proxy.
func requestSQL(r *http.Request) string {
	if !strings.HasPrefix(r.URL.Path, uiserver.APIPrefix) {
		return ""
	}
	if r.Method == http.MethodGet {
		return r.URL.Query().Get("q")
	}
	if r.Method != http.MethodPost || r.Body == nil {
		return ""
	}
	head, err := io.ReadAll(io.LimitReader(r.Body, maxTrackedSQL))
	// On a read error the proxy reads on and meets the same error; the
	// query is then not worth naming.
	r.Body = readCloser{io.MultiReader(bytes.NewReader(head), r.Body), r.Body}
	if err != nil {
		return ""
	}
	return string(head)
}

type readCloser struct {
	io.Reader
	io.Closer
}

func (q *inflight) add(sql string) uint64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.running == nil {
		q.running = map[uint64]trackedQuery{}
	}
	q.next++
	q.running[q.next] = trackedQuery{sql: sql, since: time.Now()}
	return q.next
}

func (q *inflight) remove(id uint64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.running, id)
}

// queries returns the running queries, the longest running first, at most
// maxShownQueries, each shortened to one line of at most maxShownSQL
// characters.
func (q *inflight) queries() []string {
	q.mu.Lock()
	all := make([]trackedQuery, 0, len(q.running))
	for _, t := range q.running {
		all = append(all, t)
	}
	q.mu.Unlock()
	slices.SortFunc(all, func(a, b trackedQuery) int { return a.since.Compare(b.since) })
	var out []string
	for _, t := range all[:min(len(all), maxShownQueries)] {
		out = append(out, oneLine(t.sql, maxShownSQL))
	}
	return out
}

// oneLine joins the words of s with single spaces and cuts the result to
// limit characters, marking a cut with "...".
func oneLine(s string, limit int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return string(r[:limit]) + "..."
}
