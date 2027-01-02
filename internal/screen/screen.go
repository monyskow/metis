// Package screen serves the screen of metis-automation: a page with the state of
// all tasks, which refreshes itself, and a page per task with its run history and
// logs. A person can start, stop, disable and enable a task on it. It answers only a
// browser on the same machine.
package screen

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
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
	"sync"
	"sync/atomic"
	"time"

	"github.com/monyskow/metis/internal/automation"
	"github.com/monyskow/metis/internal/metisrun"
)

const (
	loopback = "127.0.0.1"

	// probeLimit bounds the search for a program that already has the port. On
	// loopback the answer comes at once, but Windows tries a closed port again.
	probeLimit = 500 * time.Millisecond

	// requestLimit bounds reading a request and writing each piece of its answer. A
	// large log or a long history can take longer over an SSH tunnel.
	requestLimit = 10 * time.Second

	// diskLimit bounds the wait for the disk of a workspace. It is shorter than
	// requestLimit, so that there is time left to say that the disk hangs.
	diskLimit = 5 * time.Second

	// changeLimit bounds the wait until a change is stored in a workspace.
	changeLimit = 10 * time.Second

	// pressLimit is how long the page waits for the answer to a button. It is longer
	// than changeLimit, so that the page gets the answer that comes after it.
	pressLimit = changeLimit + 5*time.Second

	// maxWaitingChanges is how many requests wait for a change to be stored at once,
	// in all workspaces. Each one holds a connection, and a browser opens only 6 to
	// one address. The others are for the refresh, "run now" and "stop".
	maxWaitingChanges = 3

	// maxChanges is how many changes of one workspace wait for its disk. It is less
	// than maxWaitingChanges, so that one disk that hangs leaves a place for others.
	maxChanges = 2

	// maxReads is how many requests read the disk of one workspace at once. Each one
	// that hangs holds a thread, and Go ends the whole process, with all tasks, at
	// 10,000 threads.
	maxReads = 8

	// pieceSize is the part of a response that has a requestLimit of its own.
	pieceSize = 32 * 1024
)

// tokenHeader is the header in which the page sends back its token.
const tokenHeader = "X-Metis-Automation-Token"

// contentPolicy is the Content-Security-Policy of every response. The page adds
// the nonce of its own style and script, so nothing else can run in it.
const contentPolicy = "default-src 'none'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

//go:embed page.html
var pageSource string

var pageTemplate = template.Must(template.New("page").Funcs(template.FuncMap{
	"clock":       clock,
	"duration":    duration,
	"resultClass": resultClass,
	"busy":        busy,
	"canStop":     canStop,
	"tokenHeader": func() string { return tokenHeader },
	"pressLimit":  func() int64 { return pressLimit.Milliseconds() },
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

// taskTables is the content of the page of all tasks. The token is in it and not in
// the page around it, so that an open page gets the new one after a restart.
type taskTables struct {
	Token      string
	Workspaces []automation.WorkspaceState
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
	server := newServer(workspaces)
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

// newServer returns the server of the screen with its limits.
func newServer(workspaces func() []automation.WorkspaceState) *http.Server {
	return &http.Server{
		Handler:      newHandler(workspaces),
		ReadTimeout:  requestLimit,
		WriteTimeout: requestLimit,
	}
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
	disks := newWorkspaceDisks()
	token := rand.Text()
	routes.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		renderPage(w, http.StatusOK, "page", "metis-automation", taskTables{token, workspaces()})
	})
	routes.HandleFunc("GET /tasks", func(w http.ResponseWriter, _ *http.Request) {
		render(w, http.StatusOK, "tasks", taskTables{token, workspaces()})
	})
	// The names are in the query, because a task name can have any character. In a
	// path, one like "../x" would lead to another address.
	routes.HandleFunc("GET /task", func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		serveTask(w, disks, workspaces(), query.Get("workspace"), query.Get("name"))
	})
	routes.HandleFunc("GET /log", func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		serveLog(w, disks, workspaces(), query.Get("workspace"), query.Get("task"), query.Get("file"))
	})
	routes.HandleFunc("POST /run", func(w http.ResponseWriter, r *http.Request) {
		changeTask(w, r, workspaces(), "started", func(ws automation.WorkspaceState, task string) error { return ws.RunNow(task) })
	})
	routes.HandleFunc("POST /stop", func(w http.ResponseWriter, r *http.Request) {
		changeTask(w, r, workspaces(), "stopped", func(ws automation.WorkspaceState, task string) error { return ws.Stop(task) })
	})
	routes.HandleFunc("POST /disable", func(w http.ResponseWriter, r *http.Request) {
		changeTask(w, r, workspaces(), "disabled", func(ws automation.WorkspaceState, task string) error {
			return disks.storeChange(ws.Name, func() error { return ws.Disable(task) })
		})
	})
	routes.HandleFunc("POST /enable", func(w http.ResponseWriter, r *http.Request) {
		changeTask(w, r, workspaces(), "enabled", func(ws automation.WorkspaceState, task string) error {
			return disks.storeChange(ws.Name, func() error { return ws.Enable(task) })
		})
	})
	return guard(routes, token)
}

// guard refuses requests for another host and changing requests that do not come
// from the page, and sets the headers of every response. It is around all routes, so
// that one added later is covered too. A route for GET must not change anything.
func guard(routes http.Handler, token string) http.Handler {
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
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if err := checkChange(r, token); err != nil {
				http.Error(w, "metis-automation: "+err.Error(), http.StatusForbidden)
				return
			}
		}
		routes.ServeHTTP(w, r)
	})
}

// checkChange returns why a changing request does not come from the page. Another
// web page in the same browser can send one, but the browser then names that page as
// its origin, and the page cannot read the token.
func checkChange(r *http.Request, token string) error {
	// The host is that of the browser, so this also fits behind an SSH tunnel.
	if r.Header.Get("Origin") != "http://"+r.Host {
		return errors.New("refused, the request does not come from the page of metis-automation")
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get(tokenHeader)), []byte(token)) != 1 {
		return errors.New("refused, the token of the page is missing or from an earlier start of metis-automation; try again")
	}
	return nil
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

// changeTask calls change for the task that the request names. The answer is empty or
// says why the task was not changed, or that nobody knows whether it was. changed is a
// word such as "started".
func changeTask(w http.ResponseWriter, r *http.Request, workspaces []automation.WorkspaceState, changed string, change func(ws automation.WorkspaceState, task string) error) {
	query := r.URL.Query()
	ws, task, problem := findTask(workspaces, query.Get("workspace"), query.Get("name"))
	if problem != "" {
		http.Error(w, problem, http.StatusNotFound)
		return
	}
	err := change(ws, task.Name)
	// The change can take as long as the limit of the whole response. Without support
	// for it, that limit stays.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(requestLimit))
	switch {
	case errors.Is(err, automation.ErrStoredUnknown):
		http.Error(w, fmt.Sprintf("%s: %v. The table shows the state of the task.", task.Name, err), http.StatusGatewayTimeout)
		return
	case err != nil:
		http.Error(w, fmt.Sprintf("%s was not %s: %v", task.Name, changed, err), http.StatusConflict)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// storeChange returns the result of change, which waits for the disk of the
// workspace, or automation.ErrStoredUnknown when that takes longer than changeLimit.
// The change is not taken back then and can still be stored. Until it has ended,
// every other change of the workspace is refused at once, because it would only wait
// behind it. So is one for which there is no place: to wait for a place would hold a
// connection of the browser, see maxWaitingChanges.
func (d *workspaceDisks) storeChange(workspace string, change func() error) error {
	disk := d.of(workspace)
	errDiskBusy := errors.New("an earlier change in this workspace still waits for the disk and can still be stored")
	if disk.lateChanges.Load() > 0 {
		return errDiskBusy
	}
	select {
	case disk.changes <- struct{}{}:
	default:
		return errDiskBusy
	}
	select {
	case d.waitingChanges <- struct{}{}:
		defer func() { <-d.waitingChanges }()
	default:
		<-disk.changes
		return errors.New("earlier changes, also in other workspaces, still wait for the disk")
	}
	var result error // must not be read before ended is closed
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		result = change()
		<-disk.changes
	}()
	select {
	case <-ended:
		return result
	case <-time.After(changeLimit):
		disk.lateChanges.Add(1)
		go func() {
			<-ended
			disk.lateChanges.Add(-1)
		}()
		return fmt.Errorf("the disk did not answer within %s, so %w", changeLimit, automation.ErrStoredUnknown)
	}
}

// serveTask answers with the page of a task.
func serveTask(w http.ResponseWriter, disks *workspaceDisks, workspaces []automation.WorkspaceState, workspace, name string) {
	ws, task, problem := findTask(workspaces, workspace, name)
	if problem != "" {
		renderMessage(w, http.StatusNotFound, problem)
		return
	}
	runs, err := readDisk(disks.of(ws.Name), func() ([]automation.HistoryEntry, error) { return readRuns(ws.Path, task.Name) }, nil)
	renderPage(w, http.StatusOK, "task", task.Name, taskPage{Workspace: ws.Name, Task: task, Runs: runs, HistoryErr: err})
}

// serveLog answers with the text of a log that a run of the task has.
func serveLog(w http.ResponseWriter, disks *workspaceDisks, workspaces []automation.WorkspaceState, workspace, name, file string) {
	ws, task, problem := findTask(workspaces, workspace, name)
	if problem != "" {
		renderMessage(w, http.StatusNotFound, problem)
		return
	}
	disk := disks.of(ws.Name)
	log, err := readDisk(disk,
		func() (sizedLog, error) { return openLog(ws.Path, task, file) },
		func(log sizedLog) { _ = log.Close() })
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
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Length", strconv.FormatInt(log.size, 10))
	// Not further than the size, because a run that is going on adds to its log.
	_, _ = io.CopyN(newPatientWriter(w), &diskReader{disk, log}, log.size) // fails only when the browser or the disk is gone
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

// sizedLog is an open log with the size that it had when it was opened.
type sizedLog struct {
	*os.File
	size int64
}

// openLog opens a log only when the running run or the history of the task names
// it. So no request can choose another file.
func openLog(workspaceDir string, task automation.TaskState, file string) (sizedLog, error) {
	if file == "" {
		return sizedLog{}, errNotNamed // as in the entry of a run without a log
	}
	if file != task.RunningLog {
		runs, err := readRuns(workspaceDir, task.Name)
		if err != nil {
			return sizedLog{}, err
		}
		if !slices.ContainsFunc(runs, func(run automation.HistoryEntry) bool { return run.Log == file }) {
			return sizedLog{}, errNotNamed
		}
	}
	log, err := automation.OpenRunLog(workspaceDir, file)
	if err != nil {
		return sizedLog{}, err
	}
	info, err := log.Stat()
	if err != nil {
		return sizedLog{}, errors.Join(err, log.Close())
	}
	return sizedLog{log, info.Size()}, nil
}

// workspaceDisks has the workspaceDisk of each workspace that was used, by its name.
type workspaceDisks struct {
	byName         sync.Map
	waitingChanges chan struct{} // has a value for each request that waits for a change
}

func newWorkspaceDisks() *workspaceDisks {
	return &workspaceDisks{waitingChanges: make(chan struct{}, maxWaitingChanges)}
}

func (d *workspaceDisks) of(workspace string) *workspaceDisk {
	disk, _ := d.byName.LoadOrStore(workspace, &workspaceDisk{places: make(chan struct{}, maxReads), changes: make(chan struct{}, maxChanges)})
	return disk.(*workspaceDisk)
}

// workspaceDisk bounds how many requests wait for the disk of a workspace. Reads and
// changes do not hold up each other.
type workspaceDisk struct {
	places chan struct{} // has a value for each read that goes on, also a late one
	late   atomic.Int32  // the reads that no request waits for any more
	// changes has a value for each change that has not ended, also a late one.
	changes chan struct{}
	// lateChanges are the changes that no request waits for any more.
	lateChanges atomic.Int32
}

// readDisk returns the result of read, or an error when the disk hangs longer than
// diskLimit. A result that comes later goes to discard, which may be nil. While an
// earlier read still hangs, readDisk does not wait at all.
func readDisk[T any](disk *workspaceDisk, read func() (T, error), discard func(T)) (T, error) {
	var none T
	if disk.late.Load() > 0 {
		return none, errors.New("the disk still does not answer")
	}
	errLimit := fmt.Errorf("the disk did not answer within %s", diskLimit)
	limit := time.After(diskLimit)
	select {
	case disk.places <- struct{}{}:
	case <-limit:
		return none, errLimit
	}
	type result struct {
		value T
		err   error
	}
	results := make(chan result)
	givenUp := make(chan struct{})
	go func() {
		defer func() { <-disk.places }()
		value, err := read()
		select {
		case results <- result{value, err}:
		case <-givenUp:
			if err == nil && discard != nil {
				discard(value)
			}
			disk.late.Add(-1)
		}
	}()
	select {
	case result := <-results:
		return result.value, result.err
	case <-limit:
		disk.late.Add(1)
		close(givenUp)
		return none, errLimit
	}
}

// diskReader reads a file with readDisk. Between two reads, while the browser takes
// the text, it holds no place. So slow browsers do not keep others waiting.
type diskReader struct {
	disk *workspaceDisk
	file io.Reader
}

func (r *diskReader) Read(p []byte) (int, error) {
	content, err := readDisk(r.disk, func() ([]byte, error) {
		// Not into p, which the caller can use again while a late read still writes.
		piece := make([]byte, len(p))
		n, err := r.file.Read(piece)
		return piece[:n], err
	}, nil)
	return copy(p, content), err
}

// patientWriter gives every piece of a response a requestLimit of its own.
type patientWriter struct {
	target     io.Writer
	controller *http.ResponseController
}

func newPatientWriter(w http.ResponseWriter) *patientWriter {
	return &patientWriter{w, http.NewResponseController(w)}
}

func (w *patientWriter) Write(p []byte) (int, error) {
	written := 0
	for piece := range slices.Chunk(p, pieceSize) {
		// Without support for it, the limit of the whole response stays.
		_ = w.controller.SetWriteDeadline(time.Now().Add(requestLimit))
		n, err := w.target.Write(piece)
		written += n
		if err != nil {
			return written, err
		}
	}
	return written, nil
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
	_, _ = content.WriteTo(newPatientWriter(w)) // fails only when the browser is gone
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

// busy reports whether a task in this phase cannot be started.
func busy(phase automation.Phase) bool {
	return phase == automation.PhaseRunning || phase == automation.PhaseQueued
}

// canStop reports whether there is something to stop that is not being stopped yet.
func canStop(task automation.TaskState) bool {
	return !task.Stopping && (busy(task.Phase) || task.Phase == automation.PhaseWaitingForRetry)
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
