// Package screen serves the screen of metis-automation: one page with the state
// of all tasks, which refreshes itself. It only shows, and only to a browser on
// the same machine.
package screen

import (
	"bytes"
	"crypto/rand"
	_ "embed" // for page.html
	"errors"
	"fmt"
	"html/template"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/monyskow/metis/internal/automation"
	"github.com/monyskow/metis/internal/metisrun"
)

const (
	loopback = "127.0.0.1"

	// probeLimit bounds the search for a program that already has the port. On
	// loopback the answer comes at once, but Windows tries a closed port again.
	probeLimit = 500 * time.Millisecond

	// requestLimit bounds reading a request and writing its answer.
	requestLimit = 10 * time.Second
)

// contentPolicy is the Content-Security-Policy of every response. The page adds
// the nonce of its own style and script, so nothing else can run in it.
const contentPolicy = "default-src 'none'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

//go:embed page.html
var pageSource string

var pageTemplate = template.Must(template.New("page").Funcs(template.FuncMap{
	"clock":        clock,
	"lastDuration": lastDuration,
	"resultClass":  resultClass,
}).Parse(pageSource))

// Start serves the screen on the given port of the loopback address until stop is
// called. workspaces returns the state to show and is called for every request,
// from any goroutine. When the screen ends before stop, warnings gets a line.
func Start(port int, workspaces func() []automation.WorkspaceState, warnings io.Writer) (stop func(), err error) {
	listener, err := listen(port)
	if err != nil {
		return nil, err
	}
	server := &http.Server{
		Handler:      newHandler(workspaces),
		ReadTimeout:  requestLimit,
		WriteTimeout: requestLimit,
	}
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintf(warnings, "warning: the screen ended, the tasks run on: %v\n", err)
		}
	}()
	return func() {
		_ = server.Close() // nothing is left to do for a page that is still loading
		<-ended
	}, nil
}

// listen opens the port on the loopback address only.
func listen(port int) (net.Listener, error) {
	address := net.JoinHostPort(loopback, strconv.Itoa(port))
	// On macOS the port can be opened a second time when the other program
	// listens on all addresses. That program would then lose its local clients.
	if other, err := net.DialTimeout("tcp", address, probeLimit); err == nil {
		_ = other.Close()
		return nil, fmt.Errorf("port %d is taken by another program", port)
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return nil, fmt.Errorf("port %d cannot be opened: %w", port, err)
	}
	return listener, nil
}

// newHandler returns the handler of all requests to the screen.
func newHandler(workspaces func() []automation.WorkspaceState) http.Handler {
	routes := http.NewServeMux()
	routes.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		nonce := rand.Text()
		w.Header().Set("Content-Security-Policy", fmt.Sprintf("%s; script-src 'nonce-%s'; style-src 'nonce-%[2]s'", contentPolicy, nonce))
		render(w, "page", struct {
			Nonce      string
			Workspaces []automation.WorkspaceState
		}{nonce, workspaces()})
	})
	routes.HandleFunc("GET /tasks", func(w http.ResponseWriter, _ *http.Request) {
		render(w, "tasks", workspaces())
	})
	return guard(routes)
}

// guard refuses requests for another host and sets the headers of every response.
// It is around all routes, so that one added later is covered too.
func guard(routes http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := w.Header()
		header.Set("Content-Security-Policy", contentPolicy)
		header.Set("Cross-Origin-Resource-Policy", "same-origin")
		header.Set("X-Content-Type-Options", "nosniff")
		header.Set("Referrer-Policy", "no-referrer")
		header.Set("Cache-Control", "no-store")
		// DNS rebinding: a foreign site whose name leads to 127.0.0.1 is the same
		// origin for the browser, but the Host header still has the foreign name.
		if !isLoopbackHost(r.Host) {
			http.Error(w, "metis-automation: open the page as http://127.0.0.1:<port>/ or http://localhost:<port>/", http.StatusForbidden)
			return
		}
		routes.ServeHTTP(w, r)
	})
}

// isLoopbackHost reports whether a Host header names this machine. The port does
// not count, because an SSH tunnel can have another one.
func isLoopbackHost(hostport string) bool {
	host := hostport
	if name, _, err := net.SplitHostPort(hostport); err == nil {
		host = name
	}
	switch strings.ToLower(host) {
	case "localhost", loopback, "::1", "[::1]":
		return true
	}
	return false
}

// render writes a template as the response, or an error when it fails halfway.
func render(w http.ResponseWriter, name string, data any) {
	var content bytes.Buffer
	if err := pageTemplate.ExecuteTemplate(&content, name, data); err != nil {
		http.Error(w, "metis-automation: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = content.WriteTo(w) // fails only when the browser is gone
}

// clock returns the local time of the server, or "-" for no time.
func clock(at time.Time) string {
	if at.IsZero() {
		return "-"
	}
	return at.Local().Format(time.DateTime)
}

// lastDuration returns how long the last run of the task took.
func lastDuration(task automation.TaskState) string {
	switch {
	case task.LastStart.IsZero():
		return "-"
	case task.LastResult == automation.ResultCutOff:
		return "unknown"
	}
	return task.LastDuration.Round(time.Millisecond).String()
}

// resultClass returns the CSS class for the color of a result.
func resultClass(result metisrun.State) string {
	switch result {
	case metisrun.StateOK:
		return "good"
	case metisrun.StateFailed, metisrun.StateTimedOut:
		return "bad"
	}
	return "neutral"
}
