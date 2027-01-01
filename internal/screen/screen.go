// Package screen serves the screen of metis-automation: a page with the state of
// all tasks, which refreshes itself, and a page per task with its run history and
// logs. It only shows, and only to a browser on the same machine.
package screen

import (
	"bytes"
	"crypto/rand"
	_ "embed" // for page.html
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"slices"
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

	// requestLimit bounds reading a request and writing its answer. For a log it
	// bounds each piece, because a large one can take longer over an SSH tunnel.
	requestLimit = 10 * time.Second

	// diskLimit bounds the wait for the disk of a workspace. It is shorter than
	// requestLimit, so that there is time left to say that the disk hangs.
	diskLimit = 5 * time.Second
)

// contentPolicy is the Content-Security-Policy of every response. The page adds
// the nonce of its own style and script, so nothing else can run in it.
const contentPolicy = "default-src 'none'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

//go:embed page.html
var pageSource string

var pageTemplate = template.Must(template.New("page").Funcs(template.FuncMap{
	"clock":       clock,
	"duration":    duration,
	"resultClass": resultClass,
}).Parse(pageSource))

// errNotNamed says that neither the history nor the running run of a task has the
// wanted log.
var errNotNamed = errors.New("no run of the task has this log")

// page is what the template of a whole page gets.
type page struct {
	Nonce   string // of its style and script
	Title   string
	Content any
}

// taskPage is the content of the page of one task.
type taskPage struct {
	Workspace  string
	Task       automation.TaskState
	Runs       []automation.HistoryEntry // the newest first
	HistoryErr error
}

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
		renderPage(w, http.StatusOK, "page", "metis-automation", workspaces())
	})
	routes.HandleFunc("GET /tasks", func(w http.ResponseWriter, _ *http.Request) {
		render(w, http.StatusOK, "tasks", workspaces())
	})
	// The names are in the query, because a task name can have any character. In a
	// path, one like "../x" would lead to another address.
	routes.HandleFunc("GET /task", func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		serveTask(w, workspaces(), query.Get("workspace"), query.Get("name"))
	})
	routes.HandleFunc("GET /log", func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		serveLog(w, workspaces(), query.Get("workspace"), query.Get("task"), query.Get("file"))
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

// serveTask answers with the page of a task.
func serveTask(w http.ResponseWriter, workspaces []automation.WorkspaceState, workspace, name string) {
	ws, task, problem := findTask(workspaces, workspace, name)
	if problem != "" {
		renderMessage(w, http.StatusNotFound, problem)
		return
	}
	runs, err := readDisk(func() ([]automation.HistoryEntry, error) { return readRuns(ws.Path, task.Name) }, nil)
	renderPage(w, http.StatusOK, "task", task.Name, taskPage{Workspace: ws.Name, Task: task, Runs: runs, HistoryErr: err})
}

// serveLog answers with the text of a log that a run of the task has.
func serveLog(w http.ResponseWriter, workspaces []automation.WorkspaceState, workspace, name, file string) {
	ws, task, problem := findTask(workspaces, workspace, name)
	if problem != "" {
		renderMessage(w, http.StatusNotFound, problem)
		return
	}
	log, err := readDisk(
		func() (*os.File, error) { return openLog(ws.Path, task, file) },
		func(log *os.File) { _ = log.Close() })
	switch {
	case errors.Is(err, errNotNamed):
		renderMessage(w, http.StatusNotFound, fmt.Sprintf("No run of the task %s has the log %q. Old runs are deleted together with their logs, so it may have been deleted.", task.Name, file))
		return
	case errors.Is(err, fs.ErrNotExist):
		renderMessage(w, http.StatusNotFound, fmt.Sprintf("The log %s has been deleted.", file))
		return
	case err != nil:
		renderMessage(w, http.StatusInternalServerError, fmt.Sprintf("The log %s cannot be opened: %v", file, err))
		return
	}
	defer func() { _ = log.Close() }()
	info, err := log.Stat()
	if err != nil {
		renderMessage(w, http.StatusInternalServerError, fmt.Sprintf("The log %s cannot be read: %v", file, err))
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	// Up to the size of now, because a run that is going on adds to its log.
	_, _ = io.CopyN(&patientWriter{w, http.NewResponseController(w)}, log, info.Size()) // fails only when the browser or the disk is gone
}

// findTask returns the task with the given name in the workspace with the given
// name. Without one, problem is a sentence for the page.
func findTask(workspaces []automation.WorkspaceState, workspace, name string) (ws automation.WorkspaceState, task automation.TaskState, problem string) {
	for _, ws := range workspaces {
		if ws.Name != workspace {
			continue
		}
		if !ws.Started {
			return ws, task, fmt.Sprintf("The tasks of the workspace %s have not started, see the page of all tasks.", workspace)
		}
		for _, task := range ws.Tasks {
			if task.Name == name {
				return ws, task, ""
			}
		}
	}
	return ws, task, fmt.Sprintf("There is no task %q in a workspace %q.", name, workspace)
}

// readRuns returns the ended runs of a task, the newest first.
func readRuns(workspaceDir, task string) ([]automation.HistoryEntry, error) {
	history, err := automation.ReadHistory(workspaceDir)
	runs := slices.DeleteFunc(history, func(run automation.HistoryEntry) bool { return run.Task != task })
	// Not simply the order of the file: a run that was cut off is added at a later
	// start.
	slices.SortStableFunc(runs, func(a, b automation.HistoryEntry) int { return b.Start.Compare(a.Start) })
	return runs, err
}

// openLog opens a log only when the running run or the history of the task names
// it. So no request can choose another file.
func openLog(workspaceDir string, task automation.TaskState, file string) (*os.File, error) {
	if file == "" {
		return nil, errNotNamed // as in the entry of a run without a log
	}
	if file == task.RunningLog {
		return automation.OpenRunLog(workspaceDir, file)
	}
	runs, err := readRuns(workspaceDir, task.Name)
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(runs, func(run automation.HistoryEntry) bool { return run.Log == file }) {
		return nil, errNotNamed
	}
	return automation.OpenRunLog(workspaceDir, file)
}

// readDisk returns the result of read, or an error when the disk hangs longer than
// diskLimit. A result that comes later goes to discard, which may be nil.
func readDisk[T any](read func() (T, error), discard func(T)) (T, error) {
	type result struct {
		value T
		err   error
	}
	results := make(chan result)
	givenUp := make(chan struct{})
	go func() {
		value, err := read()
		select {
		case results <- result{value, err}:
		case <-givenUp:
			if err == nil && discard != nil {
				discard(value)
			}
		}
	}()
	select {
	case result := <-results:
		return result.value, result.err
	case <-time.After(diskLimit):
		close(givenUp)
		var none T
		return none, fmt.Errorf("the disk did not answer within %s", diskLimit)
	}
}

// patientWriter gives every piece of a response a requestLimit of its own.
type patientWriter struct {
	target     io.Writer
	controller *http.ResponseController
}

func (w *patientWriter) Write(p []byte) (int, error) {
	// Without support for it, the limit of the whole response stays.
	_ = w.controller.SetWriteDeadline(time.Now().Add(requestLimit))
	return w.target.Write(p)
}

// renderMessage answers with a page that has only a message.
func renderMessage(w http.ResponseWriter, code int, message string) {
	renderPage(w, code, "message", "metis-automation", message)
}

// renderPage writes the template of a whole page as the response. Only the style
// and the script with the nonce of this response can run in it.
func renderPage(w http.ResponseWriter, code int, name, title string, content any) {
	nonce := rand.Text()
	w.Header().Set("Content-Security-Policy", fmt.Sprintf("%s; script-src 'nonce-%s'; style-src 'nonce-%[2]s'", contentPolicy, nonce))
	render(w, code, name, page{Nonce: nonce, Title: title, Content: content})
}

// render writes a template as the response, or an error when it fails halfway.
func render(w http.ResponseWriter, code int, name string, data any) {
	var content bytes.Buffer
	if err := pageTemplate.ExecuteTemplate(&content, name, data); err != nil {
		http.Error(w, "metis-automation: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	_, _ = content.WriteTo(w) // fails only when the browser is gone
}

// clock returns the local time of the server, or "-" for no time.
func clock(at time.Time) string {
	if at.IsZero() {
		return "-"
	}
	return at.Local().Format(time.DateTime)
}

// duration returns how long an ended run took, or "-" when there is none.
func duration(start time.Time, took time.Duration, result metisrun.State) string {
	switch {
	case start.IsZero():
		return "-"
	case result == automation.ResultCutOff:
		return "unknown"
	}
	return took.Round(time.Millisecond).String()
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
