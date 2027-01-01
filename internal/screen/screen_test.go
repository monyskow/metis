package screen

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"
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
	header := []string{"Task", "State", "Last start", "Last duration", "Next start", "Skipped runs"}
	want := []struct {
		name string
		text string
		rows [][]string
	}{
		{"shop", "", [][]string{
			header,
			{"first", "waiting", "-", "-", "2026-12-24 21:00:00", "0"},
			{"load", "running since 2026-12-24 20:00:00|last run: timed out", "2026-12-24 19:59:00", "17.157s", "2026-12-24 20:01:00", "3"},
		}},
		{"gone", "Not started: the folder is gone", nil},
		{"slow", "Not started yet", nil},
		{"erp", "history.jsonl: no access", [][]string{
			header,
			{"cut", "waiting|last run: cut off||a planned run was missed", "2026-12-24 20:00:00", "unknown", "2026-12-24 20:00:00", "0"},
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

func TestReadOnly(t *testing.T) {
	for _, path := range []string{"/", "/tasks"} {
		if code := get(http.MethodPost, "localhost", path).Code; code != http.StatusMethodNotAllowed {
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
