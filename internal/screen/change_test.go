package screen

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/monyskow/metis/internal/automation"
)

// pipeListener gives a server connections inside the process, which also work with
// the clock of synctest.
type pipeListener struct {
	connections chan net.Conn
	closed      chan struct{}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case connection := <-l.connections:
		return connection, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	close(l.closed)
	return nil
}

func (l *pipeListener) Addr() net.Addr { return &net.TCPAddr{} }

// dial is for http.Transport.
func (l *pipeListener) dial(context.Context, string, string) (net.Conn, error) {
	browser, server := net.Pipe()
	l.connections <- server
	return browser, nil
}

// servePipe starts the server of the screen, with its real limits, for the test.
func servePipe(t *testing.T, workspaces ...automation.WorkspaceState) *http.Client {
	t.Helper()
	listener := &pipeListener{connections: make(chan net.Conn), closed: make(chan struct{})}
	server := newServer(func() []automation.WorkspaceState { return workspaces })
	go func() { _ = server.Serve(listener) }()
	transport := &http.Transport{DialContext: listener.dial, MaxConnsPerHost: 6} // as a browser
	t.Cleanup(func() {
		transport.CloseIdleConnections()
		_ = server.Close()
	})
	return &http.Client{Transport: transport}
}

// request sends a request as the page does and returns the code and the text.
func request(t *testing.T, client *http.Client, method, path, token string) (int, string) {
	t.Helper()
	request, err := http.NewRequest(method, "http://localhost"+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Origin", "http://localhost")
	request.Header.Set(tokenHeader, token)
	response, err := client.Do(request)
	if err != nil {
		t.Errorf("%s: no answer: %v", path, err)
		return 0, ""
	}
	defer func() { _ = response.Body.Close() }()
	text, err := io.ReadAll(response.Body)
	if err != nil {
		t.Errorf("%s: %v", path, err)
	}
	return response.StatusCode, string(text)
}

// While the disk hangs, a request gets an answer after changeLimit that does not claim
// to know the result. The next ones are refused at once and start nothing, until the
// disk answers again. The other workspace and the tables work all the time.
func TestChangeHangs(t *testing.T) {
	const disable, enable = "/disable?workspace=shop&name=load", "/enable?workspace=shop&name=load"
	synctest.Test(t, func(t *testing.T) {
		hang := make(chan struct{})
		var changes atomic.Int32
		change := func(string) error {
			changes.Add(1)
			<-hang
			return nil
		}
		tasks := []automation.TaskState{{Name: "load", Phase: automation.PhaseWaiting}}
		client := servePipe(t,
			automation.WorkspaceState{Name: "shop", Started: true, Tasks: tasks, Disable: change, Enable: change},
			automation.WorkspaceState{Name: "erp", Started: true, Tasks: tasks, Disable: func(string) error { return nil }},
		)
		_, tables := request(t, client, http.MethodGet, "/tasks", "")
		token := pageToken(t, tables)
		check := func(path string, wantCode int, wantText string, wantTook time.Duration) {
			t.Helper()
			begin := time.Now()
			code, text := request(t, client, http.MethodPost, path, token)
			if took := time.Since(begin); code != wantCode || text != wantText || took != wantTook {
				t.Errorf("%s: code %d, %q after %s, want %d, %q after %s", path, code, text, took, wantCode, wantText, wantTook)
			}
		}

		check(disable, http.StatusGatewayTimeout, "load: the disk did not answer within 10s, so it is not known whether the change is stored. The table shows the state of the task.\n", changeLimit)
		check(disable, http.StatusConflict, "load was not disabled: an earlier change in this workspace still waits for the disk and can still be stored\n", 0)
		check(enable, http.StatusConflict, "load was not enabled: an earlier change in this workspace still waits for the disk and can still be stored\n", 0)
		if changes.Load() != 1 {
			t.Errorf("%d changes wait for the disk, want 1", changes.Load())
		}
		check("/disable?workspace=erp&name=load", http.StatusNoContent, "", 0)
		if code, _ := request(t, client, http.MethodGet, "/tasks", ""); code != http.StatusOK {
			t.Errorf("tables: code %d, want %d", code, http.StatusOK)
		}

		close(hang)
		synctest.Wait()
		check(enable, http.StatusNoContent, "", 0)
	})
}

// Clicks on many tasks while the disks of two workspaces hang leave connections of the
// browser free: the page goes on refreshing, and a task elsewhere can be stopped.
func TestHangingChangesLeaveConnections(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hang := make(chan struct{})
		change := func(string) error {
			<-hang
			return nil
		}
		names := []string{"1", "2", "3", "4", "5", "6"}
		var tasks []automation.TaskState
		for _, name := range names {
			tasks = append(tasks, automation.TaskState{Name: name, Phase: automation.PhaseRunning})
		}
		client := servePipe(t,
			automation.WorkspaceState{Name: "shop", Started: true, Tasks: tasks, Disable: change},
			automation.WorkspaceState{Name: "erp", Started: true, Tasks: tasks, Disable: change},
			automation.WorkspaceState{Name: "good", Started: true, Tasks: tasks, Stop: func(string) error { return nil }},
		)
		_, tables := request(t, client, http.MethodGet, "/tasks", "")
		token := pageToken(t, tables)

		var clicks sync.WaitGroup
		var unknown, sameWorkspace, others atomic.Int32
		for _, workspace := range []string{"shop", "erp"} {
			for _, name := range names {
				clicks.Go(func() {
					code, text := request(t, client, http.MethodPost, "/disable?workspace="+workspace+"&name="+name, token)
					switch {
					case code == http.StatusGatewayTimeout:
						unknown.Add(1)
					case code == http.StatusConflict && strings.Contains(text, "an earlier change in this workspace still waits for the disk"):
						sameWorkspace.Add(1)
					case code == http.StatusConflict && strings.Contains(text, "earlier changes, also in other workspaces, still wait for the disk"):
						others.Add(1)
					default:
						t.Errorf("%s: code %d, %q", workspace, code, text)
					}
				})
				synctest.Wait()
			}
		}
		begin := time.Now()
		if code, _ := request(t, client, http.MethodGet, "/tasks", ""); code != http.StatusOK {
			t.Errorf("tables: code %d, want %d", code, http.StatusOK)
		}
		if code, text := request(t, client, http.MethodPost, "/stop?workspace=good&name=1", token); code != http.StatusNoContent {
			t.Errorf("stop: code %d, want %d: %s", code, http.StatusNoContent, text)
		}
		if took := time.Since(begin); took != 0 {
			t.Errorf("the tables and the stop waited %s for a connection", took)
		}
		clicks.Wait()
		// shop has both of its places, erp the last one of all.
		if unknown.Load() != 3 || sameWorkspace.Load() != 4 || others.Load() != 5 {
			t.Errorf("%d unknown, %d refused for the workspace and %d for all, want 3, 4 and 5", unknown.Load(), sameWorkspace.Load(), others.Load())
		}
		close(hang)
	})
}

// On a disk that works, quick clicks on one task after another are all stored, and no
// place stays taken.
func TestChangeQuickClicks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		disks := newWorkspaceDisks()
		var clicks sync.WaitGroup
		for range 20 {
			clicks.Go(func() {
				err := disks.storeChange("shop", func() error {
					time.Sleep(150 * time.Millisecond)
					return nil
				})
				if err != nil {
					t.Errorf("a click was refused: %v", err)
				}
			})
			time.Sleep(100 * time.Millisecond)
		}
		clicks.Wait()
	})
}

// A change that is only slow gets its real result, also a second one that waits
// behind it.
func TestChangeSlow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		errFull := errors.New("the disk is full")
		disks := newWorkspaceDisks()
		for _, want := range []error{nil, errFull} {
			second := make(chan error)
			change := func() error {
				time.Sleep(changeLimit - time.Second)
				return want
			}
			go func() { second <- disks.storeChange("shop", change) }()
			if err := disks.storeChange("shop", change); err != want {
				t.Errorf("error %v, want %v", err, want)
			}
			if err := <-second; err != want {
				t.Errorf("second request: error %v, want %v", err, want)
			}
		}
	})
}

// A stop of metis-automation can also leave it open whether a change is stored.
func TestChangeUnknownAtStop(t *testing.T) {
	s := newRunScreen(automation.TaskState{Name: "load"})
	s.err = fmt.Errorf("stopping, so %w", automation.ErrStoredUnknown)
	response := s.send(http.MethodPost, "/disable?workspace=shop&name=load", s.pageHeaders(t))
	if response.Code != http.StatusGatewayTimeout || strings.Contains(response.Body.String(), "was not") {
		t.Errorf("code %d, %q, want %d without a claim that nothing changed", response.Code, response.Body, http.StatusGatewayTimeout)
	}
}

// The page must still listen when the answer after changeLimit comes.
func TestPageWaitsForChange(t *testing.T) {
	page := get(http.MethodGet, "localhost", "/").Body.String()
	limit := regexp.MustCompile(`const pressLimit = *(\d+) *;`).FindStringSubmatch(page)
	if limit == nil {
		t.Fatal("the script has no pressLimit")
	}
	milliseconds, err := strconv.Atoi(limit[1])
	if err != nil {
		t.Fatal(err)
	}
	if got := time.Duration(milliseconds) * time.Millisecond; got <= changeLimit {
		t.Errorf("the page waits %s, want more than %s", got, changeLimit)
	}
}

// writeWorkspace makes a workspace whose only task, load, never comes due in the test.
func writeWorkspace(t *testing.T, name string) automation.Workspace {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		automation.TasksFile:  "version = 1\n[tasks.load]\nscripts = [\"scripts/10_load.sql\"]\ntimeout = \"1m\"\nevery = \"24h\"\n",
		"scripts/10_load.sql": "SELECT 1;\n",
	}
	for file, content := range files {
		writeFile(t, filepath.Join(dir, filepath.FromSlash(file)), content)
	}
	return automation.Workspace{Name: name, Path: dir, KeepSuccessfulLogs: time.Hour, KeepOtherLogs: time.Hour}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(content), 0o644)); err != nil {
		t.Fatal(err)
	}
}

// The buttons with the real scheduler and real files: a change is stored, one that
// cannot be stored changes nothing, and a workspace whose stored state cannot be read
// shows why it has not started.
func TestDisableInWorkspace(t *testing.T) {
	t.Parallel()
	shop, broken := writeWorkspace(t, "shop"), writeWorkspace(t, "broken")
	writeFile(t, filepath.Join(broken.Path, automation.StateDir, "disabled.json"), "{")
	config := &automation.Config{MaxRunning: 1, Workspaces: []automation.Workspace{shop, broken}}
	status := automation.NewStatus(config)
	ctx, stop := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		automation.RunWorkspaces(ctx, "metis-is-not-needed", config, status, io.Discard)
	}()
	defer func() {
		stop()
		<-ended
	}()
	s := &runScreen{handler: newHandler(status.Workspaces)}
	sections := func() []string {
		return strings.Split(s.send(http.MethodGet, "/tasks", nil).Body.String(), "<section>")[1:]
	}
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if states := status.Workspaces(); states[0].Started && states[1].Err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the workspaces are not ready: %+v", status.Workspaces())
		}
	}
	if section := sections()[1]; !strings.Contains(section, "Not started: read the disabled tasks: .automation/disabled.json: ") || strings.Contains(section, "<button") {
		t.Errorf("the page does not say why the workspace has not started:\n%s", section)
	}

	press := func(action string) *httptest.ResponseRecorder {
		return s.send(http.MethodPost, "/"+action+"?workspace=shop&name=load", s.pageHeaders(t))
	}
	check := func(wantDisabled bool, wantFile string) {
		t.Helper()
		if got := strings.Contains(sections()[0], ">disabled</strong>"); got != wantDisabled {
			t.Errorf("the page shows the task as disabled: %t, want %t", got, wantDisabled)
		}
		if content, err := os.ReadFile(filepath.Join(shop.Path, automation.StateDir, "disabled.json")); string(content) != wantFile || err != nil {
			t.Errorf("stored %q, %v, want %q", content, err, wantFile)
		}
	}
	for _, change := range []struct {
		action   string
		disabled bool
		file     string
	}{{"disable", true, "{\"disabled\":[\"load\"]}\n"}, {"enable", false, "{\"disabled\":[]}\n"}} {
		if response := press(change.action); response.Code != http.StatusNoContent {
			t.Errorf("%s: code %d, want %d: %s", change.action, response.Code, http.StatusNoContent, response.Body)
		}
		check(change.disabled, change.file)
	}

	// A folder in the place of the new file fails on every system, also for root.
	writeFile(t, filepath.Join(shop.Path, automation.StateDir, "disabled.json.new", "file"), "")
	response := press("disable")
	if response.Code != http.StatusConflict || !strings.HasPrefix(response.Body.String(), "load was not disabled: the change could not be stored: ") {
		t.Errorf("code %d, want %d and the reason: %s", response.Code, http.StatusConflict, response.Body)
	}
	check(false, "{\"disabled\":[]}\n")
}
