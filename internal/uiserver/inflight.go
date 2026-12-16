package uiserver

import (
	"bytes"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
)

// maxTrackedSQL is how much of a query's text inflight keeps. The terminal
// shows less; the rest of a longer body still goes to the engine.
const maxTrackedSQL = 64 << 10

// maxShownSQL is how many characters of a query RunningQueries returns.
const maxShownSQL = 200

// maxShownQueries is how many queries RunningQueries returns.
const maxShownQueries = 3

// inflight remembers the SQL of the /api/ requests the proxy is forwarding
// to the engine, so that metis serve can name the query that was running
// when it restarted the engine.
type inflight struct {
	mu      sync.Mutex
	next    uint64
	running map[uint64]trackedQuery
}

type trackedQuery struct {
	sql   string
	since time.Time
}

// RunningQueries returns the /api/ queries the proxy is forwarding, the
// longest running first, at most 3, each as one line of at most 200
// characters with control characters replaced by "?": the text comes from
// the browser and goes to the terminal.
func (h *Handler) RunningQueries() []string {
	return h.running.queries()
}

// requestSQL returns the query of an /api/ request: the body of a POST (as
// Duck-UI sends it) or the q parameter of a GET. The body is put back for
// the proxy.
func requestSQL(r *http.Request) string {
	if r.Method == http.MethodGet {
		return r.URL.Query().Get("q")
	}
	if r.Body == nil {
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

// add remembers sql until the returned func is called.
func (q *inflight) add(sql string) (done func()) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.running == nil {
		q.running = map[uint64]trackedQuery{}
	}
	q.next++
	id := q.next
	q.running[id] = trackedQuery{sql: sql, since: time.Now()}
	return func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		delete(q.running, id)
	}
}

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

// oneLine joins the words of s with single spaces, replaces characters that
// are not printable (such as ESC, which would drive the terminal) by "?",
// and cuts the result to limit characters, marking a cut with "...".
func oneLine(s string, limit int) string {
	s = strings.Join(strings.Fields(s), " ")
	s = strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return '?'
	}, s)
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return string(r[:limit]) + "..."
}
