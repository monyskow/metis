package screen

import (
	"encoding/json"
	"errors"
	"html"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/monyskow/metis/internal/automation"
	"github.com/monyskow/metis/internal/metisrun"
)

// get sends a request to the screen with the given workspaces.
func get(method, host, path string, workspaces ...automation.WorkspaceState) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, nil)
	request.Host = host
	response := httptest.NewRecorder()
	newHandler(func() []automation.WorkspaceState { return workspaces }).ServeHTTP(response, request)
	return response
}

// cells returns the text of each cell of each table row, without the tags.
func cells(page string) [][]string {
	var rows [][]string
	for _, row := range regexp.MustCompile(`(?s)<tr>.*?</tr>`).FindAllString(page, -1) {
		var texts []string
		for _, cell := range regexp.MustCompile(`(?s)<t[dh][ >].*?</t[dh]>`).FindAllString(row, -1) {
			text := regexp.MustCompile(`<[^>]*>`).ReplaceAllString(cell, "|")
			texts = append(texts, strings.Trim(text, "|"))
		}
		rows = append(rows, texts)
	}
	return rows
}

// The page has one section per workspace, and every column has the right value.
func TestTasksByWorkspace(t *testing.T) {
	at := time.Date(2026, 12, 24, 20, 0, 0, 0, time.Local)
	response := get(http.MethodGet, "localhost:8080", "/",
		automation.WorkspaceState{Name: "shop", Started: true, Tasks: []automation.TaskState{
			{Name: "first", Phase: automation.PhaseWaiting, Next: at.Add(time.Hour)},
			{
				Name: "load", Phase: automation.PhaseRunning, RunningSince: at, LastStart: at.Add(-time.Minute).UTC(),
				LastDuration: 17157400 * time.Microsecond, LastResult: metisrun.StateTimedOut, Next: at.Add(time.Minute), Skipped: 3,
			},
		}},
		automation.WorkspaceState{Name: "gone", Err: errors.New("the folder is gone")},
		automation.WorkspaceState{Name: "slow"},
		automation.WorkspaceState{Name: "erp", Started: true, HistoryErr: errors.New("history.jsonl: no access"), Tasks: []automation.TaskState{
			{Name: "cut", Phase: automation.PhaseWaiting, LastStart: at, LastResult: automation.ResultCutOff, Next: at, Missed: true},
		}},
	)
	if response.Code != http.StatusOK {
		t.Fatalf("code %d: %s", response.Code, response.Body)
	}
	sections := strings.Split(response.Body.String(), "<section>")[1:]
	header := []string{"Task", "State", "Last start", "Last duration", "Next start", "Skipped runs", "Action"}
	want := []struct {
		name string
		text string
		rows [][]string
	}{
		{"shop", "", [][]string{
			header,
			{"first", "waiting", "-", "-", "2026-12-24 21:00:00", "0", "Run now|\n|Stop|\n|Disable|\n|Enable"},
			{"load", "running since 2026-12-24 20:00:00|last run: timed out", "2026-12-24 19:59:00", "17.157s", "2026-12-24 20:01:00", "3", "Run now|\n|Stop|\n|Disable|\n|Enable"},
		}},
		{"gone", "Not started: the folder is gone", nil},
		{"slow", "Not started yet", nil},
		{"erp", "history.jsonl: no access", [][]string{
			header,
			{"cut", "waiting|last run: cut off||a planned run was missed", "2026-12-24 20:00:00", "unknown", "2026-12-24 20:00:00", "0", "Run now|\n|Stop|\n|Disable|\n|Enable"},
		}},
	}
	if len(sections) != len(want) {
		t.Fatalf("%d sections, want %d:\n%s", len(sections), len(want), response.Body)
	}
	for i, want := range want {
		if !strings.Contains(sections[i], "<h2>"+want.name+"</h2>") || !strings.Contains(sections[i], want.text) {
			t.Errorf("section %d is not %q with %q:\n%s", i, want.name, want.text, sections[i])
		}
		got := cells(sections[i])
		if len(got) != len(want.rows) {
			t.Errorf("%s has rows %q, want %q", want.name, got, want.rows)
			continue
		}
		for row := range got {
			if strings.Join(got[row], "\n") != strings.Join(want.rows[row], "\n") {
				t.Errorf("%s: row %q, want %q", want.name, got[row], want.rows[row])
			}
		}
	}
}

// Names and reasons come from files that anybody may have written.
func TestEscaping(t *testing.T) {
	const evil = `<img src=x onerror="alert(1)">`
	for _, path := range []string{"/", "/tasks"} {
		page := get(http.MethodGet, "localhost", path,
			automation.WorkspaceState{Name: "1" + evil, Err: errors.New("2" + evil)},
			automation.WorkspaceState{Name: "3", Started: true, HistoryErr: errors.New("4" + evil), Tasks: []automation.TaskState{{Name: "5" + evil}}},
		).Body.String()
		if strings.Contains(page, "<img") {
			t.Errorf("%s has unescaped text:\n%s", path, page)
		}
		if count := strings.Count(page, "&lt;img src=x onerror="); count != 4 {
			t.Errorf("%s has %d of the 4 texts:\n%s", path, count, page)
		}
	}
}

func TestForeignHostRefused(t *testing.T) {
	hosts := map[string]int{
		"127.0.0.1:8080": http.StatusOK, "localhost:9000": http.StatusOK, "LOCALHOST": http.StatusOK, "[::1]:8080": http.StatusOK, "[::1]": http.StatusOK,
		"evil.example:8080": http.StatusForbidden, "127.0.0.1.evil.example": http.StatusForbidden, "localhost.evil.example:8080": http.StatusForbidden,
		"192.168.1.5:8080": http.StatusForbidden, "": http.StatusForbidden,
	}
	for host, want := range hosts {
		for _, path := range []string{"/", "/tasks"} {
			response := get(http.MethodGet, host, path, automation.WorkspaceState{Name: "shop"})
			if response.Code != want || (want != http.StatusOK && strings.Contains(response.Body.String(), "shop")) {
				t.Errorf("host %q, %s: code %d, want %d: %s", host, path, response.Code, want, response.Body)
			}
		}
	}
	if code := get(http.MethodGet, "evil.example", "/nothing").Code; code != http.StatusForbidden {
		t.Errorf("unknown path with a foreign host: code %d, want %d", code, http.StatusForbidden)
	}
}

// runScreen is a screen whose workspace "shop" has the tasks given and notes which
// of them are started, stopped, disabled and enabled.
type runScreen struct {
	handler  http.Handler
	started  []string
	stopped  []string
	disabled []string
	enabled  []string
	err      error // what the functions of the workspace return
}

func newRunScreen(tasks ...automation.TaskState) *runScreen {
	s := &runScreen{}
	shop := automation.WorkspaceState{Name: "shop", Started: true, Tasks: tasks, RunNow: func(task string) error {
		s.started = append(s.started, task)
		return s.err
	}, Stop: func(task string) error {
		s.stopped = append(s.stopped, task)
		return s.err
	}, Disable: func(task string) error {
		s.disabled = append(s.disabled, task)
		return s.err
	}, Enable: func(task string) error {
		s.enabled = append(s.enabled, task)
		return s.err
	}}
	s.handler = newHandler(func() []automation.WorkspaceState { return []automation.WorkspaceState{shop, {Name: "slow"}} })
	return s
}

// checkUntouched checks that no request has reached a task.
func (s *runScreen) checkUntouched(t *testing.T) {
	t.Helper()
	if len(s.started)+len(s.stopped)+len(s.disabled)+len(s.enabled) > 0 {
		t.Errorf("started %q, stopped %q, disabled %q and enabled %q, want nothing", s.started, s.stopped, s.disabled, s.enabled)
	}
}

// send sends a request to localhost:8080, with the headers given.
func (s *runScreen) send(method, path string, headers map[string]string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, nil)
	request.Host = "localhost:8080"
	for name, value := range headers {
		if name == "Host" {
			request.Host = value // not one of the headers for net/http
			continue
		}
		request.Header.Set(name, value)
	}
	response := httptest.NewRecorder()
	s.handler.ServeHTTP(response, request)
	return response
}

// pageHeaders returns the headers with which the page sends a changing request.
func (s *runScreen) pageHeaders(t *testing.T) map[string]string {
	t.Helper()
	return map[string]string{"Origin": "http://localhost:8080", tokenHeader: pageToken(t, s.send(http.MethodGet, "/tasks", nil).Body.String())}
}

// pageToken returns the token that the tables have.
func pageToken(t *testing.T, tables string) string {
	t.Helper()
	token := regexp.MustCompile(`data-token="([^"]+)"`).FindStringSubmatch(tables)
	if token == nil {
		t.Fatal("the tables have no token")
	}
	return token[1]
}

// The buttons change their own task, whatever characters its name has.
func TestButtons(t *testing.T) {
	names := []string{"load", "../log", "a/b", "a&name=b?c#d", `"><img src=x>`, "zażółć +%20", "."}
	var tasks []automation.TaskState
	for _, name := range names {
		tasks = append(tasks, automation.TaskState{Name: name, Phase: automation.PhaseWaiting})
	}
	s := newRunScreen(tasks...)
	for _, button := range regexp.MustCompile(`data-action="([^"]*)"`).FindAllStringSubmatch(s.send(http.MethodGet, "/", nil).Body.String(), -1) {
		if response := s.send(http.MethodPost, html.UnescapeString(button[1]), s.pageHeaders(t)); response.Code != http.StatusNoContent {
			t.Errorf("%s: code %d, want %d: %s", button[1], response.Code, http.StatusNoContent, response.Body)
		}
	}
	if !slices.Equal(s.started, names) {
		t.Errorf("started %q, want %q", s.started, names)
	}
	if !slices.Equal(s.stopped, names) {
		t.Errorf("stopped %q, want %q", s.stopped, names)
	}
	if !slices.Equal(s.disabled, names) {
		t.Errorf("disabled %q, want %q", s.disabled, names)
	}
	if !slices.Equal(s.enabled, names) {
		t.Errorf("enabled %q, want %q", s.enabled, names)
	}
}

// A task that is running or queued cannot be started.
func TestRunNowButtonDisabled(t *testing.T) {
	for phase, want := range map[automation.Phase]bool{
		automation.PhaseWaiting: false, automation.PhaseWaitingForRetry: false, automation.PhaseQueued: true, automation.PhaseRunning: true,
	} {
		page := newRunScreen(automation.TaskState{Name: "load", Phase: phase}).send(http.MethodGet, "/", nil).Body.String()
		if got := strings.Contains(page, ` aria-disabled="true">Run now</button>`); got != want {
			t.Errorf("%s: the button is disabled: %t, want %t", phase, got, want)
		}
	}
}

// Only a task that does something can be stopped, and only once.
func TestStopButtonDisabled(t *testing.T) {
	for _, test := range []struct {
		task automation.TaskState
		want bool
	}{
		{automation.TaskState{Phase: automation.PhaseWaiting}, true},
		{automation.TaskState{Phase: automation.PhaseWaitingForRetry}, false},
		{automation.TaskState{Phase: automation.PhaseQueued}, false},
		{automation.TaskState{Phase: automation.PhaseRunning, RunningSince: time.Now()}, false},
		{automation.TaskState{Phase: automation.PhaseRunning, RunningSince: time.Now(), Stopping: true}, true},
	} {
		page := newRunScreen(test.task).send(http.MethodGet, "/", nil).Body.String()
		if got := strings.Contains(page, ` aria-disabled="true">Stop</button>`); got != test.want {
			t.Errorf("%+v: the button is disabled: %t, want %t", test.task, got, test.want)
		}
		if got := strings.Contains(page, ", stopping"); got != test.task.Stopping {
			t.Errorf("%+v: the page says that it is stopping: %t", test.task, got)
		}
	}
}

// A disabled task has a mark and no next start, also while "run now" runs it. Only
// the button that changes something can be pressed.
func TestDisabledTask(t *testing.T) {
	at := time.Date(2026, 12, 24, 20, 0, 0, 0, time.Local)
	for _, test := range []struct {
		task        automation.TaskState
		state, next string
	}{
		{automation.TaskState{Phase: automation.PhaseWaiting}, "waiting", "2026-12-24 20:00:00"},
		{automation.TaskState{Phase: automation.PhaseWaiting, Disabled: true}, "<strong>disabled", "-"},
		{automation.TaskState{Phase: automation.PhaseWaiting, Disabled: true, LastResult: metisrun.StateOK}, "<strong>disabled||last run: ok", "-"},
		{automation.TaskState{Phase: automation.PhaseQueued, Disabled: true}, "<strong>disabled| queued", "-"},
		{automation.TaskState{Phase: automation.PhaseRunning, RunningSince: at, Disabled: true}, "<strong>disabled| running since 2026-12-24 20:00:00", "-"},
	} {
		test.task.Name, test.task.Next = "load", at
		page := newRunScreen(test.task).send(http.MethodGet, "/", nil).Body.String()
		row := cells(strings.ReplaceAll(page, `<strong class="disabled">`, "&lt;strong&gt;"))[1]
		if state := html.UnescapeString(row[1]); state != test.state || row[4] != test.next {
			t.Errorf("state %q and next start %q, want %q and %q", state, row[4], test.state, test.next)
		}
		for button, want := range map[string]bool{"Disable": test.task.Disabled, "Enable": !test.task.Disabled} {
			if got := strings.Contains(page, ` aria-disabled="true">`+button+`</button>`); got != want {
				t.Errorf("%s: the button %s is disabled: %t, want %t", test.state, button, got, want)
			}
		}
	}
}

// The answer says why a task was not changed.
func TestChangeProblems(t *testing.T) {
	s := newRunScreen(automation.TaskState{Name: "load"})
	headers := s.pageHeaders(t)
	for path, text := range map[string]string{
		"/run?workspace=shop&name=gone": "There is no task", "/run?workspace=gone&name=load": "There is no task",
		"/run": "There is no task", "/run?workspace=slow&name=load": "have not started",
		"/stop?workspace=shop&name=gone": "There is no task", "/stop?workspace=slow&name=load": "have not started",
		"/disable?workspace=shop&name=gone": "There is no task", "/disable?workspace=slow&name=load": "have not started",
		"/enable?workspace=shop&name=gone": "There is no task", "/enable?workspace=slow&name=load": "have not started",
	} {
		if response := s.send(http.MethodPost, path, headers); response.Code != http.StatusNotFound || !strings.Contains(response.Body.String(), text) {
			t.Errorf("%s: code %d, want %d with %q: %s", path, response.Code, http.StatusNotFound, text, response.Body)
		}
	}
	s.checkUntouched(t)
	s.err = errors.New("no way")
	for path, want := range map[string]string{
		"/run": "load was not started: no way\n", "/stop": "load was not stopped: no way\n",
		"/disable": "load was not disabled: no way\n", "/enable": "load was not enabled: no way\n",
	} {
		response := s.send(http.MethodPost, path+"?workspace=shop&name=load", headers)
		if response.Code != http.StatusConflict || response.Body.String() != want {
			t.Errorf("%s: code %d, %q, want %d, %q", path, response.Code, response.Body, http.StatusConflict, want)
		}
	}
}

// Only the page itself can change something. The check does not depend on the
// route, so it also covers one that is added later.
func TestForeignChangeRefused(t *testing.T) {
	s := newRunScreen(automation.TaskState{Name: "load"})
	valid := s.pageHeaders(t)
	otherStart := newRunScreen().pageHeaders(t)
	requests := map[string]map[string]string{
		"nothing":                 {},
		"no origin":               {tokenHeader: valid[tokenHeader]},
		"no token":                {"Origin": valid["Origin"]},
		"wrong token":             {"Origin": valid["Origin"], tokenHeader: "wrong"},
		"token of an old start":   otherStart,
		"foreign origin":          {"Origin": "https://evil.example", tokenHeader: valid[tokenHeader]},
		"similar origin":          {"Origin": "http://localhost:8080.evil.example", tokenHeader: valid[tokenHeader]},
		"opaque origin":           {"Origin": "null", tokenHeader: valid[tokenHeader]},
		"page on another port":    {"Origin": "http://localhost:9000", tokenHeader: valid[tokenHeader]},
		"page with another name":  {"Origin": "http://127.0.0.1:8080", tokenHeader: valid[tokenHeader]},
		"foreign host and origin": {"Origin": "http://evil.example:8080", "Host": "evil.example:8080", tokenHeader: valid[tokenHeader]},
	}
	for name, headers := range requests {
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions} {
			for _, path := range []string{"/run?workspace=shop&name=load", "/stop?workspace=shop&name=load", "/disable?workspace=shop&name=load", "/enable?workspace=shop&name=load", "/", "/later"} {
				if code := s.send(method, path, headers).Code; code != http.StatusForbidden {
					t.Errorf("%s, %s %s: code %d, want %d", name, method, path, code, http.StatusForbidden)
				}
			}
		}
	}
	// A link or an image on another web page sends a GET, which no origin has to allow.
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		for _, path := range []string{"/run", "/stop", "/disable", "/enable"} {
			if code := s.send(method, path+"?workspace=shop&name=load", valid).Code; code != http.StatusMethodNotAllowed {
				t.Errorf("%s %s: code %d, want %d", method, path, code, http.StatusMethodNotAllowed)
			}
		}
	}
	s.checkUntouched(t)
	// Behind an SSH tunnel the port of the browser is another one.
	tunnel := map[string]string{"Host": "127.0.0.1:9000", "Origin": "http://127.0.0.1:9000", tokenHeader: valid[tokenHeader]}
	response := s.send(http.MethodPost, "/run?workspace=shop&name=load", tunnel)
	if response.Code != http.StatusNoContent || len(s.started) != 1 {
		t.Errorf("through a tunnel: code %d, started %q, want %d and load", response.Code, s.started, http.StatusNoContent)
	}
}

// The pages are only shown, also to a request that may change something.
func TestReadOnly(t *testing.T) {
	s := newRunScreen()
	for _, path := range []string{"/", "/tasks", "/task", "/log"} {
		if code := s.send(http.MethodPost, path, s.pageHeaders(t)).Code; code != http.StatusMethodNotAllowed {
			t.Errorf("POST %s: code %d, want %d", path, code, http.StatusMethodNotAllowed)
		}
	}
}

// The policy lets the style and the script of the page run and nothing else, so
// the page also needs nothing from another address.
func TestContentPolicy(t *testing.T) {
	first, second := get(http.MethodGet, "localhost", "/"), get(http.MethodGet, "localhost", "/")
	nonces := regexp.MustCompile(`<(?:script|style) nonce="([^"]+)">`).FindAllStringSubmatch(first.Body.String(), -1)
	if len(nonces) != 2 || nonces[0][1] != nonces[1][1] {
		t.Fatalf("nonces %q, want the same one for the style and the script", nonces)
	}
	nonce := nonces[0][1]
	want := contentPolicy + "; script-src 'nonce-" + nonce + "'; style-src 'nonce-" + nonce + "'"
	if got := first.Header().Get("Content-Security-Policy"); got != want {
		t.Errorf("policy %q, want %q", got, want)
	}
	if strings.Contains(second.Body.String(), nonce) {
		t.Error("two responses have the same nonce")
	}
	if address := regexp.MustCompile(`(https?:)?//[a-z]|\b(src|href)=`).FindString(first.Body.String()); address != "" {
		t.Errorf("the page refers to another file: %q", address)
	}
}

func TestListen(t *testing.T) {
	listener, err := listen(0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	address := listener.Addr().(*net.TCPAddr)
	if !address.IP.IsLoopback() {
		t.Errorf("listens on %s, want only the loopback address", address)
	}
	checkTaken(t, address.Port)
}

// macOS lets a second program open the port for one address.
func TestPortTakenOnAllAddresses(t *testing.T) {
	other, err := net.Listen("tcp4", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()
	checkTaken(t, other.Addr().(*net.TCPAddr).Port)
}

func checkTaken(t *testing.T, port int) {
	t.Helper()
	stop, err := Start(port, nil, io.Discard)
	if err == nil {
		stop()
		t.Fatalf("port %d was opened a second time", port)
	}
	if !strings.Contains(err.Error(), "port "+strconv.Itoa(port)+" ") {
		t.Errorf("error %q does not name the port %d", err, port)
	}
}

const (
	loadLog    = "logs/run-20261224-200000.log"
	runningLog = "logs/run-20261224-210000.log"
)

// newShop returns the state of a started workspace "shop" in a new folder, with
// the files and the history given. Its task "load" is running and writes runningLog.
func newShop(t *testing.T, files map[string]string, history ...automation.HistoryEntry) automation.WorkspaceState {
	t.Helper()
	dir := t.TempDir()
	var lines []byte
	for _, entry := range history {
		line, err := json.Marshal(entry)
		if err != nil {
			t.Fatal(err)
		}
		lines = append(append(lines, line...), '\n')
	}
	all := map[string]string{automation.StateDir + "/" + automation.HistoryFile: string(lines)}
	maps.Copy(all, files)
	for name, content := range all {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(content), 0o644)); err != nil {
			t.Fatal(err)
		}
	}
	return automation.WorkspaceState{Name: "shop", Path: dir, Started: true, Tasks: []automation.TaskState{
		{Name: "load", Phase: automation.PhaseRunning, RunningSince: evening.Add(time.Hour), RunningLog: runningLog},
		{Name: "report", Phase: automation.PhaseWaiting},
	}}
}

var evening = time.Date(2026, 12, 24, 20, 0, 0, 0, time.Local)

// run returns an entry of the task load that started so long after evening.
func run(after time.Duration, attempt int, result metisrun.State, log string) automation.HistoryEntry {
	start := evening.Add(after)
	return automation.HistoryEntry{Task: "load", Planned: evening, Start: start, End: start.Add(90 * time.Second), Attempt: attempt, Result: result, Log: log}
}

// logURL returns the address of a log of the task.
func logURL(task, file string) string {
	return "/log?" + url.Values{"workspace": {"shop"}, "task": {task}, "file": {file}}.Encode()
}

// links returns the addresses on a page, as a browser understands them.
func links(page string) []string {
	var addresses []string
	for _, match := range regexp.MustCompile(`href="([^"]*)"`).FindAllStringSubmatch(page, -1) {
		addresses = append(addresses, html.UnescapeString(match[1]))
	}
	return addresses
}

func TestTaskPage(t *testing.T) {
	other := run(time.Hour, 1, metisrun.StateOK, "")
	other.Task = "report"
	shop := newShop(t, map[string]string{loadLog: "first log", runningLog: "log so far"},
		run(0, 1, metisrun.StateFailed, loadLog),
		run(20*time.Minute, 3, metisrun.StateOK, ""),
		other,
		// Found at a later start, so it is not in order.
		run(10*time.Minute, 2, automation.ResultCutOff, ""),
	)
	response := get(http.MethodGet, "localhost", "/task?workspace=shop&name=load", shop)
	page := response.Body.String()
	if response.Code != http.StatusOK || !strings.Contains(page, "Running since 2026-12-24 21:00:00") {
		t.Errorf("code %d, page without the running run:\n%s", response.Code, page)
	}
	want := [][]string{
		{"Planned", "Start", "Duration", "Attempt", "Result", "Log"},
		{"2026-12-24 20:00:00", "2026-12-24 20:20:00", "1m30s", "3", "ok", "-"},
		{"2026-12-24 20:00:00", "2026-12-24 20:10:00", "unknown", "2", "cut off", "-"},
		{"2026-12-24 20:00:00", "2026-12-24 20:00:00", "1m30s", "1", "failed", "log"},
	}
	if got := cells(page); !reflect.DeepEqual(got, want) {
		t.Errorf("rows %q, want %q", got, want)
	}
	var logs []string
	for _, link := range links(page) {
		if strings.HasPrefix(link, "/log") {
			logs = append(logs, get(http.MethodGet, "localhost", link, shop).Body.String())
		}
	}
	if want := []string{"log so far", "first log"}; !slices.Equal(logs, want) {
		t.Errorf("the links lead to %q, want %q", logs, want)
	}
}

// A task name in quotes can have any character, and the links still lead to it.
func TestLinksWithOddNames(t *testing.T) {
	for _, name := range []string{"../log", "a/b", "a&name=b?c#d", `"><img src=x>`, "zażółć +%20", "."} {
		shop := newShop(t, map[string]string{loadLog: "the log"}, automation.HistoryEntry{Task: name, Start: evening, End: evening, Log: loadLog})
		shop.Name, shop.Tasks = name, []automation.TaskState{{Name: name}}
		tasks := links(get(http.MethodGet, "localhost", "/", shop).Body.String())
		if len(tasks) != 1 {
			t.Fatalf("%q: links %q, want one", name, tasks)
		}
		page := get(http.MethodGet, "localhost", tasks[0], shop).Body.String()
		if strings.Contains(page, "<img") {
			t.Errorf("%q is not escaped:\n%s", name, page)
		}
		pageLinks := links(page)
		if last := get(http.MethodGet, "localhost", pageLinks[len(pageLinks)-1], shop); last.Body.String() != "the log" {
			t.Errorf("%q: the links %q do not lead to the log: %s", name, pageLinks, last.Body)
		}
	}
}

// A log can have anything in it, also what a script has read from a foreign file.
func TestLogIsText(t *testing.T) {
	const text = "\ufeff<!DOCTYPE html><script>alert(1)</script>\n\x00\xff"
	shop := newShop(t, map[string]string{loadLog: text}, run(0, 1, metisrun.StateOK, loadLog))
	response := get(http.MethodGet, "localhost", logURL("load", loadLog), shop)
	header := response.Header()
	if response.Code != http.StatusOK || response.Body.String() != text {
		t.Errorf("code %d, log %q, want it unchanged", response.Code, response.Body)
	}
	if header.Get("Content-Type") != "text/plain; charset=utf-8" || header.Get("X-Content-Type-Options") != "nosniff" || header.Get("Content-Security-Policy") != contentPolicy {
		t.Errorf("a browser could take the log for a page: %v", header)
	}
}

// Only the exact names in the history of the task, or of its running run, open a
// file, and also those only when they are logs.
func TestLogRefused(t *testing.T) {
	const unnamed = "logs/run-20261224-195959.log"
	files := map[string]string{loadLog: "SECRET", runningLog: "SECRET", unnamed: "SECRET", "secret.txt": "SECRET", "logs/run-20261224-200000.json": "SECRET"}
	tampered := []string{"secret.txt", "../secret.txt", "logs/../secret.txt", `logs\run-20261224-200000.log`, "logs/run-20261224-200000.json", "/etc/hosts", `C:\Windows\win.ini`}
	history := []automation.HistoryEntry{run(0, 1, metisrun.StateOK, loadLog), run(0, 1, metisrun.StateOK, "")}
	for _, file := range tampered {
		history = append(history, run(0, 1, metisrun.StateOK, file))
	}
	shop := newShop(t, files, history...)
	for file, want := range map[string]int{
		unnamed: http.StatusNotFound, "": http.StatusNotFound, "logs/../" + loadLog: http.StatusNotFound, "./" + loadLog: http.StatusNotFound,
		filepath.Join(shop.Path, loadLog): http.StatusNotFound, "logs/./run-20261224-200000.log": http.StatusNotFound,
	} {
		checkRefused(t, get(http.MethodGet, "localhost", logURL("load", file), shop), want, file)
	}
	for _, file := range tampered {
		checkRefused(t, get(http.MethodGet, "localhost", logURL("load", file), shop), http.StatusInternalServerError, file)
	}
	// They belong to another task.
	for _, file := range []string{loadLog, runningLog} {
		checkRefused(t, get(http.MethodGet, "localhost", logURL("report", file), shop), http.StatusNotFound, file)
	}
	checkRefused(t, get(http.MethodGet, "evil.example", logURL("load", loadLog), shop), http.StatusForbidden, loadLog)
	checkRefused(t, get(http.MethodPost, "localhost", logURL("load", loadLog), shop), http.StatusForbidden, loadLog)
}

func checkRefused(t *testing.T, response *httptest.ResponseRecorder, want int, file string) {
	t.Helper()
	if response.Code != want || strings.Contains(response.Body.String(), "SECRET") {
		t.Errorf("%q: code %d, want %d: %s", file, response.Code, want, response.Body)
	}
}

// Each problem has a page that says what is wrong.
func TestMessages(t *testing.T) {
	shop := newShop(t, map[string]string{runningLog: ""}, run(0, 1, metisrun.StateOK, loadLog))
	slow := automation.WorkspaceState{Name: "slow"}
	unreadable := newShop(t, map[string]string{runningLog: "log so far"})
	unreadable.Name = "unreadable"
	// Reading a folder as a file fails on every system.
	history := filepath.Join(unreadable.Path, automation.StateDir, automation.HistoryFile)
	if err := errors.Join(os.Remove(history), os.Mkdir(history, 0o755)); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		path string
		code int
		text string
	}{
		{logURL("load", loadLog), http.StatusNotFound, "The log " + loadLog + " has been deleted."},
		{logURL("load", "logs/run-20200101-000000.log"), http.StatusNotFound, "Old runs are deleted together with their logs"},
		{"/task?workspace=shop&name=report", http.StatusOK, "No run has ended yet"},
		{"/task?workspace=shop&name=gone", http.StatusNotFound, "There is no task"},
		{"/task?workspace=gone&name=load", http.StatusNotFound, "There is no task"},
		{"/task?workspace=slow&name=load", http.StatusNotFound, "have not started"},
		{"/log?workspace=slow&task=load&file=" + loadLog, http.StatusNotFound, "have not started"},
		{"/task?workspace=unreadable&name=load", http.StatusOK, "The run history cannot be read: read the run history: "},
		{"/log?workspace=unreadable&task=load&file=" + loadLog, http.StatusInternalServerError, "cannot be opened: read the run history: "},
		// This one does not need the history.
		{"/log?workspace=unreadable&task=load&file=" + runningLog, http.StatusOK, "log so far"},
	}
	for _, test := range tests {
		response := get(http.MethodGet, "localhost", test.path, shop, slow, unreadable)
		if response.Code != test.code || !strings.Contains(response.Body.String(), test.text) {
			t.Errorf("%s: code %d, want %d with %q:\n%s", test.path, response.Code, test.code, test.text, response.Body)
		}
	}
}

// A large log may take longer than other answers. The run that writes it makes it
// longer in the meantime, which must not disturb the answer.
func TestLargeGrowingLog(t *testing.T) {
	size := 64 << 20
	shop := newShop(t, map[string]string{runningLog: strings.Repeat("a", size)})
	server := httptest.NewUnstartedServer(newHandler(func() []automation.WorkspaceState { return []automation.WorkspaceState{shop} }))
	server.Config.WriteTimeout = 100 * time.Millisecond
	server.Start()
	defer server.Close()
	response, err := http.Get(server.URL + logURL("load", runningLog))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	writing, err := os.OpenFile(filepath.Join(shop.Path, runningLog), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = writing.WriteString("more")
	if err := errors.Join(err, writing.Close()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * server.Config.WriteTimeout)
	if got, err := io.Copy(io.Discard, response.Body); got != int64(size) || err != nil {
		t.Errorf("%d bytes, %v, want the %d that were there at the request", got, err, size)
	}
}

// The page of a long history may take longer than requestLimit too. It has every run.
func TestLongHistorySlowBrowser(t *testing.T) {
	const runs = 20_000
	history := make([]automation.HistoryEntry, runs)
	for i := range history {
		history[i] = run(time.Duration(i)*time.Second, 1, metisrun.StateOK, loadLog)
	}
	shop := newShop(t, nil, history...)
	server := httptest.NewUnstartedServer(newHandler(func() []automation.WorkspaceState { return []automation.WorkspaceState{shop} }))
	server.Config.WriteTimeout = 100 * time.Millisecond
	server.Start()
	defer server.Close()
	response, err := http.Get(server.URL + "/task?workspace=shop&name=load")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	time.Sleep(3 * server.Config.WriteTimeout)
	page, err := io.ReadAll(response.Body)
	if count := strings.Count(string(page), ">log</a>"); count != runs || err != nil {
		t.Errorf("%d runs in %d bytes, %v, want %d", count, len(page), err, runs)
	}
}

// A page is one write for the template, and each of its pieces needs a limit of its
// own.
func TestPatientWriterPieces(t *testing.T) {
	var pieces []int
	var got strings.Builder
	target := writerFunc(func(p []byte) (int, error) {
		pieces = append(pieces, len(p))
		return got.Write(p)
	})
	text := strings.Repeat("abc", pieceSize)
	writer := &patientWriter{target, http.NewResponseController(httptest.NewRecorder())}
	if n, err := io.WriteString(writer, text); n != len(text) || err != nil || got.String() != text {
		t.Errorf("wrote %d of %d bytes, %v", n, len(text), err)
	}
	if want := []int{pieceSize, pieceSize, pieceSize}; !slices.Equal(pieces, want) {
		t.Errorf("pieces %d, want %d", pieces, want)
	}
}

// writerFunc is a response that is not one.
type writerFunc func(p []byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func newDisk() *workspaceDisk { return newWorkspaceDisks().of("shop") }

// However many requests come while the disk hangs, only maxReads of them wait for it,
// and the later ones get their answer at once. When the disk answers again, so do the
// pages, and what came too late is let go.
func TestDiskHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		disk := newDisk()
		hang := make(chan struct{})
		var started, discarded atomic.Int32
		read := func() (string, error) {
			started.Add(1)
			<-hang
			return "text", nil
		}
		request := func() error {
			_, err := readDisk(disk, read, func(string) { discarded.Add(1) })
			return err
		}
		begin := time.Now()
		var requests sync.WaitGroup
		for range 1000 {
			requests.Go(func() {
				if err := request(); err == nil {
					t.Error("no error while the disk hangs")
				}
			})
		}
		requests.Wait()
		if took := time.Since(begin); took != diskLimit {
			t.Errorf("the answers took %s, want %s", took, diskLimit)
		}
		begin = time.Now()
		for range 1000 {
			if err := request(); err == nil || time.Since(begin) != 0 {
				t.Fatalf("error %v after %s, want one at once", err, time.Since(begin))
			}
		}
		if started.Load() != maxReads {
			t.Errorf("%d reads hang, want %d", started.Load(), maxReads)
		}
		close(hang)
		synctest.Wait()
		if discarded.Load() != maxReads {
			t.Errorf("%d late results let go, want %d", discarded.Load(), maxReads)
		}
		if err := request(); err != nil {
			t.Errorf("the disk answers again, but the request gets %v", err)
		}
	})
}

// More requests than places take turns on a disk that works.
func TestDiskParallelRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		disk := newDisk()
		var requests sync.WaitGroup
		for range 10 * maxReads {
			requests.Go(func() {
				text, err := readDisk(disk, func() (string, error) {
					time.Sleep(100 * time.Millisecond)
					return "text", nil
				}, nil)
				if text != "text" || err != nil {
					t.Errorf("%q, %v, want the text", text, err)
				}
			})
		}
		requests.Wait()
	})
}

// readerFunc is a file that is not one.
type readerFunc func(p []byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// The disk can also hang in the middle of a log. A browser that is slow to take the
// text holds no place meanwhile.
func TestDiskHangsInLog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		disk := newDisk()
		hang := make(chan struct{})
		reads := 0
		log := &diskReader{disk, readerFunc(func(p []byte) (int, error) {
			if reads++; reads > 1 {
				<-hang
			}
			return copy(p, "piece"), nil
		})}
		p := make([]byte, 100)
		if n, err := log.Read(p); string(p[:n]) != "piece" || err != nil {
			t.Errorf("read %q, %v", p[:n], err)
		}
		synctest.Wait()
		if len(disk.places) != 0 {
			t.Error("a place is taken between two reads")
		}
		clear(p)
		begin := time.Now()
		if n, err := log.Read(p); n != 0 || err == nil || time.Since(begin) != diskLimit {
			t.Errorf("%d bytes, %v after %s, want an error after %s", n, err, time.Since(begin), diskLimit)
		}
		if len(disk.places) != 1 {
			t.Errorf("%d places taken, want the one of the late read", len(disk.places))
		}
		close(hang)
		synctest.Wait()
		if p[0] != 0 {
			t.Error("the late read wrote into memory that the caller uses again")
		}
	})
}

// A disk that hangs is a message on the pages of its workspace. Those of another
// workspace work.
func TestHangingWorkspace(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no named pipes in a folder")
	}
	shop := newShop(t, nil)
	erp := newShop(t, map[string]string{loadLog: "the log"}, run(0, 1, metisrun.StateOK, loadLog))
	erp.Name = "erp"
	// Opening a named pipe waits for the other side.
	history := filepath.Join(shop.Path, automation.StateDir, automation.HistoryFile)
	if err := os.Remove(history); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("mkfifo", history).CombinedOutput(); err != nil {
		t.Fatalf("mkfifo: %v: %s", err, out)
	}
	t.Cleanup(func() {
		pipe, err := os.OpenFile(history, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond) // until the readers have it open and see its end
		_ = pipe.Close()
	})
	handler := newHandler(func() []automation.WorkspaceState { return []automation.WorkspaceState{shop, erp} })
	check := func(path string, want string) {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Host = "localhost"
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if !strings.Contains(response.Body.String(), want) {
			t.Errorf("%s: no %q in %s", path, want, response.Body)
		}
	}
	check("/task?workspace=shop&name=load", "The run history cannot be read: the disk did not answer within 5s")
	check("/task?workspace=shop&name=load", "The run history cannot be read: the disk still does not answer")
	check(logURL("load", loadLog), "cannot be opened: the disk still does not answer")
	check("/task?workspace=erp&name=load", ">log</a>")
	check("/log?workspace=erp&task=load&file="+loadLog, "the log")
}
