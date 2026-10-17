//go:build windows

package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/monyskow/metis/internal/engine"
	"github.com/monyskow/metis/internal/server"
	"github.com/monyskow/metis/internal/ui"
	"github.com/monyskow/metis/internal/uiserver"
	"golang.org/x/sys/windows"
)

// TestWindowsShutdown stops metis serve and metis run with CTRL+BREAK, which
// Go turns into os.Interrupt like CTRL+C, and checks the exit code and that
// no duckdb.exe is left. It needs METIS_HOME pointing at a folder from
// scripts/build.sh.
//
// metis starts in a new process group, so the event reaches metis and
// whatever shares its console in that group, not this test. A test process
// without a console (a service, some CI runners) gets one first: the event
// travels through a console only.
func TestWindowsShutdown(t *testing.T) {
	home := os.Getenv(engine.HomeEnv)
	if home == "" {
		t.Skipf("%s not set", engine.HomeEnv)
	}
	if _, err := engine.New(home); err != nil {
		t.Skipf("no usable engine: %v", err)
	}
	ensureConsole()

	bin := filepath.Join(t.TempDir(), "metis.exe")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}

	t.Run("serve", func(t *testing.T) {
		if !ui.Available() {
			t.Skip("UI bundle not extracted; run scripts/build.sh")
		}
		ws := newWorkspace(t)
		m := startMetis(t, bin, home, nil, "serve", "-w", ws, "-no-open")
		var url string
		select {
		case url = <-m.match(serveURL.FindString):
		case err := <-m.done:
			t.Fatalf("metis serve exited: %v\n%s", err, m.stderr())
		case <-time.After(2 * time.Minute):
			t.Fatalf("no URL in output\n%s", m.stderr())
		}

		key, err := os.ReadFile(filepath.Join(ws, uiserver.KeyFile))
		if err != nil {
			t.Fatal(err)
		}
		req, _ := http.NewRequest(http.MethodPost, url+"api/", strings.NewReader("SELECT 6 * 7 AS answer"))
		req.Header.Set(server.APIKeyHeader, strings.TrimSpace(string(key)))
		req.Header.Set("format", "JSONCompact")
		resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
		if err != nil {
			t.Fatalf("query: %v\n%s", err, m.stderr())
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != 200 || !strings.Contains(string(b), "42") {
			t.Fatalf("query: %d %s", resp.StatusCode, b)
		}

		engines := m.engines(t)
		m.ctrlBreak(t)
		if code := m.exitCode(t); code != exitOK {
			t.Errorf("exit code %d, want %d\n%s", code, exitOK, m.stderr())
		}
		addr := strings.TrimSuffix(strings.TrimPrefix(url, "http://"), "/")
		if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
			_ = c.Close()
			t.Error("UI port still open")
		}
		checkEnded(t, engines)
	})

	t.Run("run", func(t *testing.T) {
		m, ws, engines := startSlowRun(t, bin, home)
		m.ctrlBreak(t)
		if code := m.exitCode(t); code != exitCancelled {
			t.Errorf("exit code %d, want %d\n%s\n%s", code, exitCancelled, m.stdout(), m.stderr())
		}
		checkEnded(t, engines)

		reports, _ := filepath.Glob(filepath.Join(ws, "logs", "run-*.json"))
		if len(reports) != 1 {
			t.Fatalf("reports: %v, want one", reports)
		}
		b, err := os.ReadFile(reports[0])
		if err != nil {
			t.Fatal(err)
		}
		var rep struct {
			Status string `json:"status"`
		}
		if err := json.Unmarshal(b, &rep); err != nil {
			t.Fatalf("report: %v\n%s", err, b)
		}
		if rep.Status != "cancelled" {
			t.Errorf("report status %q, want cancelled\n%s", rep.Status, b)
		}
	})

	// metis killed outright: what End task in Task Scheduler, taskkill /F
	// without /T, and Windows after the grace period of a closed console do.
	// Nothing in metis runs, so only the job object can end the engine,
	// which is in the middle of a query and would not read its closed stdin
	// for a long time.
	t.Run("run killed", func(t *testing.T) {
		m, _, engines := startSlowRun(t, bin, home)
		// taskkill without /F asks a program to close its windows. metis
		// has none, so this is expected to fail and change nothing.
		out, err := exec.Command("taskkill", "/PID", strconv.Itoa(m.cmd.Process.Pid)).CombinedOutput()
		t.Logf("taskkill without /F: err=%v: %s", err, strings.TrimSpace(string(out)))
		select {
		case err := <-m.done:
			t.Logf("metis exited on taskkill without /F: %v", err)
		case <-time.After(time.Second):
			t.Log("metis still running after taskkill without /F")
			if err := m.cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			<-m.done
		}
		checkEnded(t, engines)
	})

	// The restart key on a real console: stdin is the console's input
	// buffer, and the keys go in with WriteConsoleInput as if typed.
	t.Run("serve restart key", func(t *testing.T) {
		if !ui.Available() {
			t.Skip("UI bundle not extracted; run scripts/build.sh")
		}
		conin, err := os.OpenFile("CONIN$", os.O_RDWR, 0)
		if err != nil {
			t.Skipf("no console input: %v", err)
		}
		defer func() { _ = conin.Close() }()
		ws := newWorkspace(t)
		m := startMetis(t, bin, home, conin, "serve", "-w", ws, "-no-open")
		select {
		case <-m.match(func(s string) string {
			if strings.Contains(s, "Type r and Enter") {
				return s
			}
			return ""
		}):
		case err := <-m.done:
			t.Fatalf("metis serve exited: %v\n%s", err, m.stderr())
		case <-time.After(2 * time.Minute):
			t.Fatalf("no restart key in the banner: console stdin not seen as a terminal\n%s\n%s", m.stdout(), m.stderr())
		}
		before := m.engines(t)
		typeKeys(t, conin, "r\r")
		deadline := time.Now().Add(time.Minute)
		for !strings.Contains(m.stderr(), "metis: engine running again") {
			if time.Now().After(deadline) {
				t.Fatalf("no restart after r and Enter\n%s", m.stderr())
			}
			time.Sleep(100 * time.Millisecond)
		}
		checkEnded(t, before)
		after := m.engines(t)
		m.ctrlBreak(t)
		if code := m.exitCode(t); code != exitOK {
			t.Errorf("exit code %d, want %d\n%s", code, exitOK, m.stderr())
		}
		checkEnded(t, after)
		t.Logf("stderr of serve with a console:\n%s", m.stderr())
	})

	// Closing the console window: metis runs in a console of its own, and a
	// helper posts WM_CLOSE to that console's window, as the X button does.
	// The console then sends CTRL_CLOSE_EVENT, which Go delivers as SIGTERM,
	// and Windows kills metis if it is not gone within about 5 s.
	t.Run("serve console closed", func(t *testing.T) {
		if !ui.Available() {
			t.Skip("UI bundle not extracted; run scripts/build.sh")
		}
		ws := newWorkspace(t)
		m := startMetisFlags(t, bin, home, nil, windows.CREATE_NEW_CONSOLE, "serve", "-w", ws, "-no-open")
		var url string
		select {
		case url = <-m.match(serveURL.FindString):
		case err := <-m.done:
			t.Fatalf("metis serve exited: %v\n%s", err, m.stderr())
		case <-time.After(2 * time.Minute):
			t.Fatalf("no URL in output\n%s", m.stderr())
		}
		engines := m.engines(t)
		helper := exec.Command(os.Args[0], "-test.run=^TestCloseConsoleHelper$")
		helper.Env = append(os.Environ(), closeConsoleEnv+"="+strconv.Itoa(m.cmd.Process.Pid))
		out, err := helper.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "posted WM_CLOSE") {
			t.Fatalf("close console helper: %v\n%s", err, out)
		}
		t.Logf("helper: %s", out)
		start := time.Now()
		code := m.exitCode(t)
		t.Logf("metis exited %d after %s; stderr:\n%s", code, time.Since(start).Round(time.Millisecond), m.stderr())
		if code != exitOK {
			t.Errorf("exit code %d, want %d", code, exitOK)
		}
		if !strings.Contains(m.stderr(), "metis: stopping") {
			t.Error("metis did not stop on its own: no \"metis: stopping\"")
		}
		addr := strings.TrimSuffix(strings.TrimPrefix(url, "http://"), "/")
		if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
			_ = c.Close()
			t.Error("UI port still open")
		}
		checkEnded(t, engines)
	})
}

const closeConsoleEnv = "METIS_TEST_CLOSE_CONSOLE"

var (
	kernel32         = windows.NewLazySystemDLL("kernel32.dll")
	freeConsole      = kernel32.NewProc("FreeConsole")
	attachConsole    = kernel32.NewProc("AttachConsole")
	getConsoleWindow = kernel32.NewProc("GetConsoleWindow")
	postMessage      = windows.NewLazySystemDLL("user32.dll").NewProc("PostMessageW")
	getClassName     = windows.NewLazySystemDLL("user32.dll").NewProc("GetClassNameW")
)

// TestCloseConsoleHelper posts WM_CLOSE to the console window of the
// process in closeConsoleEnv. It runs as its own process because it must
// attach to that console, and detaches before the close event comes.
func TestCloseConsoleHelper(t *testing.T) {
	pid, _ := strconv.Atoi(os.Getenv(closeConsoleEnv))
	if pid == 0 {
		t.Skip("helper process only")
	}
	_, _, _ = freeConsole.Call()
	if r, _, err := attachConsole.Call(uintptr(pid)); r == 0 {
		t.Fatalf("AttachConsole(%d): %v", pid, err)
	}
	hwnd, _, _ := getConsoleWindow.Call()
	if hwnd == 0 {
		_, _, _ = freeConsole.Call()
		t.Fatal("console has no window")
	}
	var class [256]uint16
	_, _, _ = getClassName.Call(hwnd, uintptr(unsafe.Pointer(&class[0])), uintptr(len(class)))
	const wmClose, wmSysCommand, scClose = 0x0010, 0x0112, 0xF060
	r, _, err := postMessage.Call(hwnd, wmSysCommand, scClose, 0)
	_, _, _ = freeConsole.Call()
	if r == 0 {
		t.Fatalf("PostMessage: %v", err)
	}
	_ = wmClose
	fmt.Printf("posted WM_CLOSE to %#x, class %q\n", hwnd, windows.UTF16ToString(class[:]))
}

// startSlowRun starts metis run on a workspace whose stage 20 runs for a
// long time, and returns once that script's engine is up.
func startSlowRun(t *testing.T, bin, home string) (*metisProc, string, []windows.Handle) {
	t.Helper()
	ws := newWorkspace(t)
	// Long enough that only metis can end it: 10^12 rows.
	slow := "SELECT sum(a.range * b.range) FROM range(1000000) a, range(1000000) b;\n"
	if err := os.WriteFile(filepath.Join(ws, "scripts", "20_slow.sql"), []byte(slow), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "scripts", "30_after.sql"), []byte("SELECT 1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	m := startMetis(t, bin, home, nil, "run", "-w", ws)
	select {
	case <-m.match(func(s string) string {
		if strings.Contains(s, "start scripts/20_slow.sql") {
			return s
		}
		return ""
	}):
	case err := <-m.done:
		t.Fatalf("metis run exited: %v\n%s\n%s", err, m.stdout(), m.stderr())
	case <-time.After(2 * time.Minute):
		t.Fatalf("20_slow.sql did not start\n%s\n%s", m.stdout(), m.stderr())
	}
	// Stage 10 is over when stage 20 starts, so the one running engine is
	// 20_slow.sql's. Still running a second later, it is in the query.
	engines := m.engines(t)
	if len(engines) != 1 {
		t.Fatalf("%d running engines, want the one of 20_slow.sql", len(engines))
	}
	time.Sleep(time.Second)
	if !alive(engines[0]) {
		t.Fatalf("engine of 20_slow.sql ended early\n%s\n%s", m.stdout(), m.stderr())
	}
	return m, ws, engines
}

// inputRecord is INPUT_RECORD holding a KEY_EVENT_RECORD.
type inputRecord struct {
	eventType   uint16
	_           uint16
	keyDown     int32
	repeatCount uint16
	virtualKey  uint16
	scanCode    uint16
	char        uint16
	controlKeys uint32
}

var writeConsoleInput = windows.NewLazySystemDLL("kernel32.dll").NewProc("WriteConsoleInputW")

// typeKeys puts s into the console input buffer as key presses. Enter is
// "\r".
func typeKeys(t *testing.T, conin *os.File, s string) {
	t.Helper()
	const keyEvent = 1
	var recs []inputRecord
	for _, c := range s {
		vk := uint16(c)
		if c >= 'a' && c <= 'z' {
			vk = uint16(c - 'a' + 'A')
		}
		for _, down := range []int32{1, 0} {
			recs = append(recs, inputRecord{eventType: keyEvent, keyDown: down, repeatCount: 1, virtualKey: vk, char: uint16(c)})
		}
	}
	var n uint32
	r, _, err := writeConsoleInput.Call(conin.Fd(), uintptr(unsafe.Pointer(&recs[0])), uintptr(len(recs)), uintptr(unsafe.Pointer(&n)))
	if r == 0 {
		t.Fatalf("WriteConsoleInput: %v", err)
	}
}

// serveURL is the UI address in the banner of metis serve.
var serveURL = regexp.MustCompile(`http://127\.0\.0\.1:[0-9]+/`)

var allocConsole = windows.NewLazySystemDLL("kernel32.dll").NewProc("AllocConsole")

// ensureConsole gives this process a console if it has none. AllocConsole
// fails when there already is one, which is fine.
func ensureConsole() { _, _, _ = allocConsole.Call() }

// metisProc is a metis subprocess with its output collected.
type metisProc struct {
	cmd  *exec.Cmd
	done chan error // Wait's result

	mu       sync.Mutex
	out      strings.Builder
	errOut   strings.Builder
	watchers []func(string) bool
}

type lockedBuilder struct {
	mu *sync.Mutex
	b  *strings.Builder
}

func (l lockedBuilder) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

// startMetis starts metis in a process group of its own. stdin nil means
// the null device.
func startMetis(t *testing.T, bin, home string, stdin *os.File, args ...string) *metisProc {
	t.Helper()
	return startMetisFlags(t, bin, home, stdin, windows.CREATE_NEW_PROCESS_GROUP, args...)
}

// startMetisFlags starts metis with the given process creation flags.
func startMetisFlags(t *testing.T, bin, home string, stdin *os.File, flags uint32, args ...string) *metisProc {
	t.Helper()
	m := &metisProc{done: make(chan error, 1)}
	m.cmd = exec.Command(bin, args...)
	if stdin != nil {
		m.cmd.Stdin = stdin
	}
	m.cmd.Env = append(os.Environ(), engine.HomeEnv+"="+home)
	m.cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: flags}
	m.cmd.Stderr = lockedBuilder{&m.mu, &m.errOut}
	stdout, err := m.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := m.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.cmd.Process.Kill() })
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			line := sc.Text()
			m.mu.Lock()
			m.out.WriteString(line + "\n")
			keep := m.watchers[:0]
			for _, w := range m.watchers {
				if !w(line) {
					keep = append(keep, w)
				}
			}
			m.watchers = keep
			m.mu.Unlock()
		}
		_, _ = io.Copy(io.Discard, stdout)
		m.done <- m.cmd.Wait()
	}()
	return m
}

// match returns a channel that gets f(line) for the first stdout line where
// it is not empty.
func (m *metisProc) match(f func(string) string) <-chan string {
	ch := make(chan string, 1)
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, line := range strings.Split(m.out.String(), "\n") {
		if s := f(line); s != "" {
			ch <- s
			return ch
		}
	}
	m.watchers = append(m.watchers, func(line string) bool {
		if s := f(line); s != "" {
			ch <- s
			return true
		}
		return false
	})
	return ch
}

func (m *metisProc) stdout() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.out.String()
}

func (m *metisProc) stderr() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.errOut.String()
}

// ctrlBreak sends CTRL+BREAK to metis's process group.
func (m *metisProc) ctrlBreak(t *testing.T) {
	t.Helper()
	if err := windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, uint32(m.cmd.Process.Pid)); err != nil {
		t.Fatalf("GenerateConsoleCtrlEvent: %v", err)
	}
}

// exitCode waits for metis to exit and returns its exit code.
func (m *metisProc) exitCode(t *testing.T) int {
	t.Helper()
	select {
	case err := <-m.done:
		var ee *exec.ExitError
		if err != nil && !errors.As(err, &ee) {
			t.Fatalf("wait: %v", err)
		}
		return m.cmd.ProcessState.ExitCode()
	case <-time.After(30 * time.Second):
		t.Fatalf("metis did not stop within 30 s of CTRL+BREAK\n%s\n%s", m.stdout(), m.stderr())
		return -1
	}
}

// alive reports whether the process h is still running.
func alive(h windows.Handle) bool {
	ev, err := windows.WaitForSingleObject(h, 0)
	return err == nil && ev == uint32(windows.WAIT_TIMEOUT)
}

// engines returns handles to the running duckdb.exe children of metis, waiting up
// to 30 s for one to show up. The handles keep the pids from being reused.
func (m *metisProc) engines(t *testing.T) []windows.Handle {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		var hs []windows.Handle
		for _, pid := range duckdbChildren(t, uint32(m.cmd.Process.Pid)) {
			h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
			if err != nil {
				continue
			}
			// An engine that already ended (a finished script, the engine
			// a restart replaced) can still be listed.
			if !alive(h) {
				_ = windows.CloseHandle(h)
				continue
			}
			hs = append(hs, h)
		}
		if len(hs) > 0 {
			t.Cleanup(func() {
				for _, h := range hs {
					_ = windows.CloseHandle(h)
				}
			})
			return hs
		}
		if time.Now().After(deadline) {
			t.Fatalf("no duckdb.exe child of metis\n%s\n%s", m.stdout(), m.stderr())
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// duckdbChildren lists the pids of the duckdb.exe processes whose parent is
// pid.
func duckdbChildren(t *testing.T, pid uint32) []uint32 {
	t.Helper()
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = windows.CloseHandle(snap) }()
	var pids []uint32
	e := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	for err = windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		if e.ParentProcessID == pid && strings.EqualFold(windows.UTF16ToString(e.ExeFile[:]), "duckdb.exe") {
			pids = append(pids, e.ProcessID)
		}
	}
	return pids
}

// checkEnded fails unless every process in hs has ended. metis has already
// exited, so they get only a short grace period.
func checkEnded(t *testing.T, hs []windows.Handle) {
	t.Helper()
	for _, h := range hs {
		ev, err := windows.WaitForSingleObject(h, 2000)
		if err != nil {
			t.Fatal(err)
		}
		pid, _ := windows.GetProcessId(h)
		if ev != windows.WAIT_OBJECT_0 {
			t.Errorf("duckdb.exe pid %d still running after metis exited", pid)
			continue
		}
		// duckdb.exe ends with STATUS_CONTROL_C_EXIT on CTRL+BREAK. It must
		// not get the event: metis stops it, by closing stdin or killing it.
		var code uint32
		if err := windows.GetExitCodeProcess(h, &code); err != nil {
			t.Fatal(err)
		}
		if code == uint32(windows.STATUS_CONTROL_C_EXIT) {
			t.Errorf("duckdb.exe pid %d got the console's CTRL+BREAK (exit 0x%x); it must have a console of its own", pid, code)
		}
	}
}
