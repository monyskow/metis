package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/monyskow/metis/internal/automation"
	"github.com/monyskow/metis/internal/metisrun"
)

// playEnv makes the test binary play another program: metis-automation, which
// passes the variable on, or metis when the file has that name.
const playEnv = "METIS_AUTOMATION_TEST_PLAY"

const slowStop = 4 * time.Second

// removeWait bounds the retries of the removal of binDir.
const removeWait = 2 * time.Second

// The copies of the test binary that the tests run, both in binDir.
var binDir, automationProgram string

func TestMain(m *testing.M) {
	if os.Getenv(playEnv) == "" {
		os.Exit(runTests(m))
	}
	if strings.HasPrefix(filepath.Base(os.Args[0]), "metis-automation") {
		os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
	}
	os.Exit(standInMetis(os.Args[1:]))
}

// runTests makes the copies of the test binary, runs the tests and returns the
// exit code. The copies are made before any test can start a process: a process
// forked while a copy is written holds it open for writing, and Linux then
// refuses to execute it (golang/go#22315).
func runTests(m *testing.M) int {
	dir, err := os.MkdirTemp("", "metis-automation-test")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer removeSharedFolder(dir)
	binDir = dir
	if _, err := copyTestBinary(dir, "metis"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if automationProgram, err = copyTestBinary(dir, "metis-automation"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return m.Run()
}

// removeSharedFolder removes the folder with the copies of the test binary and
// tries again for up to removeWait, because Windows can hold a program for a
// moment after its process ended. A folder that stays is only a warning: the
// tests have already passed or failed.
func removeSharedFolder(dir string) {
	deadline := time.Now().Add(removeWait)
	err := os.RemoveAll(dir)
	for err != nil && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
		err = os.RemoveAll(dir)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "warning:", err)
	}
}

// standInMetis runs until it is asked to end. args is what metis run gets,
// "run -w <workspace> ...". While it runs there is a file "running" in the
// workspace, with the arguments after the workspace. It leaves a log and a
// report, whose names come from its first line, as those of metis run. With a
// file "slow" in the workspace it takes slowStop to end.
func standInMetis(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	runID := time.Now().Format("run-20060102-150405")
	fmt.Printf("%s metis: run %s in %s, sources none, 1 stage(s), parallel 1\n", time.Now().Format(time.TimeOnly), runID, args[2])
	logs := filepath.Join(args[2], "logs")
	if err := errors.Join(os.MkdirAll(logs, 0o755),
		os.WriteFile(filepath.Join(logs, runID+".log"), nil, 0o644),
		os.WriteFile(filepath.Join(logs, runID+".json"), nil, 0o644)); err != nil {
		fmt.Println(err)
		return 1
	}
	running := filepath.Join(args[2], "running")
	if err := os.WriteFile(running, []byte(strings.Join(args[3:], " ")), 0o644); err != nil {
		fmt.Println(err)
		return 1
	}
	select {
	case <-ctx.Done():
	case <-time.After(time.Minute):
	}
	if _, err := os.Stat(filepath.Join(args[2], "slow")); err == nil {
		time.Sleep(slowStop)
	}
	if err := os.Remove(running); err != nil {
		fmt.Println(err)
		return 1
	}
	fmt.Println("asked to end")
	return 130
}

const validTasks = `version = 1

[tasks.load]
scripts = ["scripts/10_load.sql"]
every = "15s"
timeout = "60s"
`

// newAutomation makes an automation folder with automation.toml and one
// workspace folder per entry of tasks (folder name to tasks.toml content). It
// adds a free port, because the tests run side by side.
func newAutomation(t *testing.T, config string, tasks map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	config = strings.Replace(config, "version = 1\n", fmt.Sprintf("version = 1\nport = %d\n", freePort(t)), 1)
	files := map[string]string{"automation.toml": config}
	for name, content := range tasks {
		files[name+"/tasks.toml"] = content
		files[name+"/scripts/10_load.sql"] = "SELECT 1;\n"
	}
	for name, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// freePort returns a loopback port that nothing listens on.
func freePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	return listener.Addr().(*net.TCPAddr).Port
}

func runCheck(t *testing.T, dir string) (code int, stdout string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = run([]string{"check", "-dir", dir}, &out, &errOut)
	if errOut.Len() > 0 {
		t.Errorf("stderr = %q, want nothing", errOut.String())
	}
	return code, out.String()
}

const twoWorkspaces = `version = 1

[[workspace]]
name = "shop"
path = "shop"

[[workspace]]
name = "erp"
path = "erp"
`

func TestCheckValid(t *testing.T) {
	dir := newAutomation(t, twoWorkspaces, map[string]string{"shop": validTasks, "erp": "version = 1\n"})
	code, stdout := runCheck(t, dir)
	want := `automation.toml: ok, 2 workspace(s)
workspace "shop": ok, 1 task(s)
workspace "erp": ok, 0 task(s)
`
	if code != 0 || stdout != want {
		t.Errorf("code %d, stdout:\n%s\nwant code 0 and:\n%s", code, stdout, want)
	}
}

// Every error is printed, and a broken workspace does not hide the others.
func TestCheckInvalid(t *testing.T) {
	config := twoWorkspaces + "\n[[workspace]]\nname = \"gone\"\npath = \"gone\"\n\n[[workspace]]\nname = \"nowhere\"\n"
	dir := newAutomation(t, config, map[string]string{
		"shop": strings.Replace(validTasks, "15s", "1s", 1) + "retries = 3\n",
		"erp":  validTasks,
	})
	code, stdout := runCheck(t, dir)
	shopTasks := filepath.Join(dir, "shop", "tasks.toml")
	want := `error: ` + filepath.Join(dir, "automation.toml") + `: workspace "nowhere": missing key "path"
error: workspace "shop": ` + shopTasks + `: task "load": unknown key "retries"
error: workspace "shop": ` + shopTasks + `: task "load": every is 1s, the shortest interval is 5s
workspace "erp": ok, 1 task(s)
error: workspace "gone": workspace folder ` + filepath.Join(dir, "gone") + ` does not exist
`
	if code != 1 || stdout != want {
		t.Errorf("code %d, stdout:\n%s\nwant code 1 and:\n%s", code, stdout, want)
	}
}

// An invalid tasks.toml alone is enough for exit code 1, and so is a missing file.
func TestCheckExitFailed(t *testing.T) {
	oneBad := newAutomation(t, twoWorkspaces, map[string]string{"shop": validTasks, "erp": "version = 2\n"})
	for name, dir := range map[string]string{"one bad workspace": oneBad, "no automation.toml": t.TempDir()} {
		if code, stdout := runCheck(t, dir); code != 1 || !strings.Contains(stdout, "error: ") {
			t.Errorf("%s: code %d, stdout %q, want code 1 and an error", name, code, stdout)
		}
	}
}

func TestBadArguments(t *testing.T) {
	for _, args := range [][]string{nil, {"chekc"}, {"check", "-nope"}, {"check", "folder"}, {"run", "-nope"}, {"run", "folder"}} {
		var stdout, stderr bytes.Buffer
		if code := run(args, &stdout, &stderr); code != exitUsage || stderr.Len() == 0 {
			t.Errorf("run(%q) = %d, stderr %q, want %d and a message", args, code, stderr.String(), exitUsage)
		}
	}
}

const oneWorkspace = `version = 1

[[workspace]]
name = "shop"
path = "shop"
env = "prod"
`

// copyTestBinary copies the test binary into dir under the given program name.
func copyTestBinary(dir, name string) (string, error) {
	content, err := os.ReadFile(os.Args[0])
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	path := filepath.Join(dir, name)
	return path, os.WriteFile(path, content, 0o755)
}

// lineReader reads the output of metis-automation line by line.
type lineReader struct {
	t       *testing.T
	scanner *bufio.Scanner
}

// waitFor reads until a line contains text and returns that line.
func (r *lineReader) waitFor(text string) string {
	r.t.Helper()
	return r.waitForAll(text)[0]
}

// waitForAll reads until each of the texts was in a line, in any order, and
// returns these lines in the order of the texts.
func (r *lineReader) waitForAll(texts ...string) []string {
	r.t.Helper()
	found := make([]string, len(texts))
	missing := len(texts)
	var read []string
	for missing > 0 && r.scanner.Scan() {
		line := r.scanner.Text()
		read = append(read, line)
		for i, text := range texts {
			if found[i] == "" && strings.Contains(line, text) {
				found[i] = line
				missing--
			}
		}
	}
	for i, text := range texts {
		if found[i] == "" {
			r.t.Fatalf("no line with %q in the output:\n%s", text, strings.Join(read, "\n"))
		}
	}
	return found
}

// waitForMetis waits until metis run has started in the workspace and returns
// its marker file and the arguments it got after the workspace.
func waitForMetis(t *testing.T, workspace string) (running, args string) {
	t.Helper()
	running = filepath.Join(workspace, "running")
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if content, err := os.ReadFile(running); err == nil && len(content) > 0 {
			return running, string(content)
		}
	}
	t.Fatal("metis run did not start within 30 seconds")
	return "", ""
}

func checkMetisEnded(t *testing.T, running string) {
	t.Helper()
	if _, err := os.Stat(running); !os.IsNotExist(err) {
		t.Errorf("metis run was not ended in order: %s is still there (%v)", running, err)
	}
}

// The tasks run with the metis on the PATH, and a cancelled context stops them.
func TestRunOneWorkspace(t *testing.T) {
	t.Setenv("PATH", binDir)
	t.Setenv(playEnv, "1")
	dir := newAutomation(t, oneWorkspace, map[string]string{"shop": strings.Replace(validTasks, "15s", "5s", 1)})

	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	output, stdout := io.Pipe()
	var stderr bytes.Buffer
	ended := make(chan bool, 1)
	go func() {
		started := runWorkspaces(ctx, dir, stdout, &stderr)
		_ = stdout.Close()
		ended <- started
	}()
	reader := &lineReader{t: t, scanner: bufio.NewScanner(output)}
	reader.waitFor(" shop: 1 task(s), run with " + binDir)
	planned := reader.waitFor(" shop: load: first run at ")
	reader.waitFor(" shop: load: started")
	running, args := waitForMetis(t, filepath.Join(dir, "shop"))
	if want := "-env prod -- scripts/10_load.sql"; args != want {
		t.Errorf("metis run got %q after the workspace, want %q", args, want)
	}
	stop()
	if line := reader.waitFor(" shop: load: stopped after"); !strings.HasSuffix(line, "last line: asked to end") {
		t.Errorf("result line %q does not end with the last line of metis run", line)
	}
	if started := <-ended; !started || stderr.Len() > 0 {
		t.Errorf("runWorkspaces = %t, stderr %q, want true and nothing", started, stderr.String())
	}
	checkMetisEnded(t, running)
	checkHistory(t, filepath.Join(dir, "shop"), planned)
}

// checkHistory checks that the history of the workspace has the stopped run,
// with a log and a report that exist. plannedLine is the output line that ends
// with its planned time.
func checkHistory(t *testing.T, workspace, plannedLine string) {
	t.Helper()
	entries, err := automation.ReadHistory(workspace)
	if err != nil || len(entries) != 1 {
		t.Fatalf("history %+v, %v, want one entry", entries, err)
	}
	entry := entries[0]
	if entry.Task != "load" || entry.Attempt != 1 || entry.Result != metisrun.StateStopped {
		t.Errorf("entry %+v, want the first attempt of load, stopped", entry)
	}
	if planned := entry.Planned.Local().Format(time.DateTime); !strings.HasSuffix(plannedLine, planned) {
		t.Errorf("planned time %s, want the one of %q", planned, plannedLine)
	}
	if entry.Start.Before(entry.Planned) || !entry.End.After(entry.Start) {
		t.Errorf("start %s and end %s do not fit the planned time %s", entry.Start, entry.End, entry.Planned)
	}
	for _, file := range []string{entry.Log, entry.Report} {
		if _, err := os.Stat(filepath.Join(workspace, filepath.FromSlash(file))); file == "" || err != nil {
			t.Errorf("log or report %q: %v", file, err)
		}
	}
}

// automationProcess is a metis-automation run whose task is running.
type automationProcess struct {
	cmd     *exec.Cmd
	output  io.ReadCloser
	reader  *lineReader
	dir     string // the automation folder
	running string // see standInMetis
}

// startAutomation starts metis-automation, through the launcher command when
// one is given, and returns when its task is running.
func startAutomation(t *testing.T, launcher ...string) *automationProcess {
	t.Helper()
	dir := newAutomation(t, oneWorkspace, map[string]string{"shop": strings.Replace(validTasks, "15s", "5s", 1)})
	command := append(launcher, automationProgram, "run", "-dir", dir)
	automation := startProcess(t, command)
	automation.dir = dir
	automation.reader.waitFor("load: started")
	automation.running, _ = waitForMetis(t, filepath.Join(dir, "shop"))
	return automation
}

// startProcess starts a command in which the test binary plays metis-automation.
func startProcess(t *testing.T, command []string) *automationProcess {
	t.Helper()
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Env = append(os.Environ(), playEnv+"=1")
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// The end of the output then fails a test that waits for a line that never comes.
	limit := time.AfterFunc(2*time.Minute, func() { _ = cmd.Process.Kill() })
	t.Cleanup(func() {
		limit.Stop()
		_ = cmd.Process.Kill()
		// Until it is gone it can write into the folder that is deleted next.
		_ = cmd.Wait()
	})
	return &automationProcess{cmd: cmd, output: output, reader: &lineReader{t: t, scanner: bufio.NewScanner(output)}}
}

// checkStopped waits for the end of metis-automation and checks that it and its
// task ended in order.
func (p *automationProcess) checkStopped(t *testing.T) {
	t.Helper()
	if err := p.cmd.Wait(); err != nil {
		t.Errorf("metis-automation: %v, want exit code 0", err)
	}
	checkMetisEnded(t, p.running)
}

// Every signal stops the running task in order and gives exit code 0, also
// when nobody reads the output any more, as after CTRL+C in "... | tee log".
func TestRunSignals(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no signals to send; TestRunOneWorkspace covers the stop")
	}
	tests := map[string]struct {
		signal      syscall.Signal
		closeOutput bool
	}{
		"SIGTERM":                     {syscall.SIGTERM, false},
		"SIGINT":                      {syscall.SIGINT, false},
		"SIGHUP":                      {syscall.SIGHUP, false},
		"SIGINT with a closed output": {syscall.SIGINT, true},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if signal.Ignored(test.signal) {
				t.Skipf("the tests run with %s ignored, as under nohup", name)
			}
			automation := startAutomation(t)
			if test.closeOutput {
				if err := automation.output.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if err := automation.cmd.Process.Signal(test.signal); err != nil {
				t.Fatal(err)
			}
			if !test.closeOutput {
				automation.reader.waitFor("load: stopped after")
			}
			automation.checkStopped(t)
		})
	}
}

// A script ignores SIGINT for a program it starts in the background. CTRL+C is
// then meant for another program, and SIGTERM still stops this one.
func TestRunIgnoredSIGINT(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no signals to ignore")
	}
	t.Parallel()
	automation := startAutomation(t, "sh", "-c", `trap "" INT; exec "$0" "$@"`)
	if err := automation.cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	// The stand-in for metis would end at once.
	time.Sleep(time.Second)
	if _, err := os.Stat(automation.running); err != nil {
		t.Errorf("the ignored SIGINT stopped the task: %v", err)
	}
	if err := automation.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	automation.reader.waitFor("load: stopped after")
	automation.checkStopped(t)
}

// waitForNote waits until the note of the running task is complete, so that
// nothing in the state folder changes any more, and returns the process group
// in it, which is 0 on Windows. The stand-in for metis is killed at the end of
// the test, because it can outlive metis-automation.
func (p *automationProcess) waitForNote(t *testing.T) (group int) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		for name, content := range p.readState(t) {
			lines := strings.Split(strings.TrimSpace(content), "\n")
			var note struct {
				Group int    `json:"group"`
				Log   string `json:"log"`
			}
			if !strings.HasPrefix(name, "running/") || json.Unmarshal([]byte(lines[len(lines)-1]), &note) != nil {
				continue
			}
			if note.Log == "" || note.Group == 0 && runtime.GOOS != "windows" {
				continue
			}
			if metis, err := os.FindProcess(note.Group); err == nil && note.Group != 0 {
				t.Cleanup(func() { _ = metis.Kill() })
			}
			return note.Group
		}
	}
	t.Fatal("no complete note of the run within 30 seconds")
	return 0
}

// readState returns the content of every file in the state folder except the
// lock, which cannot be read on Windows while it is held.
func (p *automationProcess) readState(t *testing.T) map[string]string {
	t.Helper()
	state := os.DirFS(filepath.Join(p.dir, "shop", automation.StateDir))
	files := map[string]string{}
	err := fs.WalkDir(state, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		var content []byte
		if name != "lock" {
			content, err = fs.ReadFile(state, name)
		}
		files[name] = string(content)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// A second metis-automation is refused before it changes the state of the
// workspace, and the first one goes on.
func TestRunTakenWorkspace(t *testing.T) {
	t.Parallel()
	first := startAutomation(t)
	first.waitForNote(t)
	// Every process that runs the workspace would write this file again.
	if err := os.Remove(filepath.Join(first.dir, "shop", automation.StateDir, ".gitignore")); err != nil {
		t.Fatal(err)
	}
	before := first.readState(t)

	limit, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dir := newAutomation(t, workspaceEntries(filepath.Join(first.dir, "shop")), nil)
	second := exec.CommandContext(limit, first.cmd.Args[0], "run", "-dir", dir)
	second.Env = first.cmd.Env
	var stdout, stderr bytes.Buffer
	second.Stdout, second.Stderr = &stdout, &stderr
	_ = second.Run() // the exit code says it all

	want := fmt.Sprintf("error: workspace \"shop\": taken: a metis-automation already runs the tasks of %s\n", filepath.Join(first.dir, "shop"))
	if code := second.ProcessState.ExitCode(); code != exitFailed || stdout.Len() > 0 || stderr.String() != want {
		t.Errorf("code %d, stdout %q, stderr %q, want code %d and %q", code, stdout.String(), stderr.String(), exitFailed, want)
	}
	if after := first.readState(t); !maps.Equal(before, after) {
		t.Errorf("the refused process changed the state from %q to %q", before, after)
	}
	if _, err := os.Stat(first.running); err != nil {
		t.Errorf("the task of the first process is gone: %v", err)
	}
}

// After a hard kill the workspace is free at once, also on macOS and Linux,
// where the task runs on.
func TestRunAfterKill(t *testing.T) {
	t.Parallel()
	first := startAutomation(t)
	group := first.waitForNote(t)
	if err := first.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = first.cmd.Wait() // reports the kill
	if group != 0 {
		metis, err := os.FindProcess(group)
		if err != nil {
			t.Fatal(err)
		}
		if err := metis.Signal(syscall.Signal(0)); err != nil {
			t.Fatalf("metis run did not outlive metis-automation, so the test shows nothing: %v", err)
		}
	}
	second := startProcess(t, first.cmd.Args)
	second.reader.waitFor("load: first run at ")
}

// workspaceEntries returns automation.toml with one workspace per path. Each is
// named after its folder.
func workspaceEntries(paths ...string) string {
	config := "version = 1\n"
	for _, path := range paths {
		config += fmt.Sprintf("\n[[workspace]]\nname = %q\npath = %q\n", filepath.Base(path), filepath.ToSlash(path))
	}
	return config
}

// frequentTasks is a tasks.toml with one task that is due soon.
var frequentTasks = strings.Replace(validTasks, "15s", "5s", 1) + "exclusive = \"work.duckdb\"\n"

// The workspaces that can start run side by side, also with the same exclusive
// name. Each of the others is one warning. A stop ends the tasks of all.
func TestRunSeveralWorkspaces(t *testing.T) {
	t.Parallel()
	first := startAutomation(t)
	taken := filepath.Join(first.dir, "shop")
	sameFolder := "./erp"
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		sameFolder = "./ERP"
	}
	config := workspaceEntries("gone", "erp", "broken", taken, "crm", "idle") + fmt.Sprintf("\n[[workspace]]\nname = \"erp-test\"\npath = %q\n", sameFolder)
	dir := newAutomation(t, config, map[string]string{
		"erp":    frequentTasks,
		"crm":    frequentTasks,
		"broken": validTasks + "retries = 3\n",
		"idle":   "version = 1\n",
	})
	second := startProcess(t, []string{first.cmd.Args[0], "run", "-dir", dir})

	var read bytes.Buffer
	second.reader.scanner = bufio.NewScanner(io.TeeReader(second.output, &read))
	second.reader.waitForAll(
		" gone: warning: not started: workspace folder "+filepath.Join(dir, "gone")+" does not exist",
		" broken: warning: not started: "+filepath.Join(dir, "broken", "tasks.toml")+`: task "load": unknown key "retries"`,
		" shop: warning: not started: taken: a metis-automation already runs the tasks of "+taken,
		" idle: warning: not started: tasks.toml has no tasks",
		` erp-test: warning: not started: workspace "erp" has the same folder `+filepath.Join(dir, sameFolder),
		" erp: load: started",
		" crm: load: started",
	)
	erpRunning, _ := waitForMetis(t, filepath.Join(dir, "erp"))
	crmRunning, _ := waitForMetis(t, filepath.Join(dir, "crm"))
	if _, err := os.Stat(erpRunning); err != nil {
		t.Errorf("the tasks of the two workspaces do not run side by side: %v", err)
	}
	if runtime.GOOS == "windows" {
		return // no signal to send; TestRunOneWorkspace covers the stop
	}
	if err := os.WriteFile(filepath.Join(dir, "crm", "slow"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := second.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	second.reader.waitFor(" erp: load: stopped after")
	time.Sleep(time.Second) // erp has nothing left to do after its last line
	if lock, err := automation.LockWorkspace(automation.Workspace{Path: filepath.Join(dir, "erp")}); err == nil {
		_ = lock.Unlock()
		t.Error("erp is free while the task of crm is still stopping")
	}
	second.reader.waitFor(" crm: load: stopped after")
	second.running = erpRunning
	second.checkStopped(t)
	checkMetisEnded(t, crmRunning)

	everyLine := regexp.MustCompile(`^\d{4}-\d\d-\d\d \d\d:\d\d:\d\d (gone|erp|erp-test|broken|shop|crm|idle): `)
	planned := map[string]string{}
	for line := range strings.Lines(read.String()) {
		line = strings.TrimSuffix(line, "\n")
		if !everyLine.MatchString(line) {
			t.Errorf("line %q does not begin with the time and a workspace", line)
		}
		for _, name := range []string{"erp", "crm"} {
			if strings.Contains(line, " "+name+": load: first run at ") {
				planned[name] = line
			}
		}
	}
	for _, name := range []string{"erp", "crm"} {
		checkHistory(t, filepath.Join(dir, name), planned[name])
	}
	if _, err := os.Stat(first.running); err != nil {
		t.Errorf("the task of the other process is gone: %v", err)
	}
}

// A FIFO that nobody writes to plays a disk that hangs. The other workspace runs
// all the same, the tasks start once the disk answers, and a stop does not wait
// for a disk that never does.
func TestRunHangingWorkspace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no FIFO in a folder")
	}
	t.Parallel()
	dir := newAutomation(t, workspaceEntries("late", "never", "shop"), map[string]string{
		"late": "", "never": "", "shop": frequentTasks,
	})
	lateTasks := filepath.Join(dir, "late", "tasks.toml")
	for _, path := range []string{lateTasks, filepath.Join(dir, "never", "tasks.toml")} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if output, err := exec.Command("mkfifo", path).CombinedOutput(); err != nil {
			t.Fatalf("mkfifo: %v: %s", err, output)
		}
	}
	automation := startProcess(t, []string{automationProgram, "run", "-dir", dir})
	automation.reader.waitForAll(
		" shop: load: started",
		" late: warning: not started yet, the disk did not answer within 5s",
		" never: warning: not started yet, the disk did not answer within 5s",
	)
	shopRunning, _ := waitForMetis(t, filepath.Join(dir, "shop"))

	if err := os.WriteFile(lateTasks, []byte(frequentTasks), 0o644); err != nil {
		t.Fatal(err)
	}
	automation.reader.waitFor(" late: load: started")
	automation.running, _ = waitForMetis(t, filepath.Join(dir, "late"))

	stopped := time.Now()
	if err := automation.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	automation.reader.waitForAll(" shop: load: stopped after", " late: load: stopped after")
	automation.checkStopped(t)
	checkMetisEnded(t, shopRunning)
	if took := time.Since(stopped); took > 8*time.Second {
		t.Errorf("the stop took %s, so it waited for the disk that hangs", took)
	}
}

// Each of these is an error on stderr before any task starts.
func TestRunStartErrors(t *testing.T) {
	tests := map[string]struct {
		config string
		tasks  map[string]string
		path   string
		want   []string // one part of each line on stderr
	}{
		"invalid automation.toml": {oneWorkspace + "ports = 1\n", map[string]string{"shop": validTasks}, binDir, []string{`unknown key "ports"`}},
		"no workspace":            {"version = 1\n", nil, binDir, []string{"automation.toml has no workspace"}},
		"no metis":                {twoWorkspaces, map[string]string{"shop": validTasks, "erp": validTasks}, "", []string{"nor on the PATH"}},
		"no tasks":                {oneWorkspace, map[string]string{"shop": "version = 1\n"}, binDir, []string{`workspace "shop": tasks.toml has no tasks`}},
		"no workspace can start": {
			twoWorkspaces, map[string]string{"shop": validTasks + "retries = 3\nretry_delay = 1\n"}, binDir,
			[]string{`workspace "shop": `, `workspace "shop": `, `workspace "erp": workspace folder `},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("PATH", test.path)
			var stdout, stderr bytes.Buffer
			code := run([]string{"run", "-dir", newAutomation(t, test.config, test.tasks)}, &stdout, &stderr)
			if code != exitFailed || stdout.Len() > 0 {
				t.Errorf("code %d, stdout %q, want code %d and nothing", code, stdout.String(), exitFailed)
			}
			lines := strings.Split(strings.TrimSuffix(stderr.String(), "\n"), "\n")
			if len(lines) != len(test.want) {
				t.Fatalf("stderr %q, want %d line(s)", stderr.String(), len(test.want))
			}
			for i, line := range lines {
				if !strings.HasPrefix(line, "error: ") || !strings.Contains(line, test.want[i]) {
					t.Errorf("line %q, want an error with %q", line, test.want[i])
				}
			}
		})
	}
}

// automationURL returns the address of the screen of the automation folder.
func automationURL(t *testing.T, dir string) string {
	t.Helper()
	config, err := automation.ReadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("http://127.0.0.1:%d/", config.Port)
}

// waitForPage loads the screen until it contains all the texts.
func waitForPage(t *testing.T, url string, texts ...string) {
	t.Helper()
	var page string
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		response, err := http.Get(url)
		if err != nil {
			t.Fatal(err)
		}
		content, err := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		page = string(content)
		if !slices.ContainsFunc(texts, func(text string) bool { return !strings.Contains(page, text) }) {
			return
		}
	}
	t.Fatalf("the page does not contain all of %q:\n%s", texts, page)
}

// The screen shows the state of the running program.
func TestRunScreen(t *testing.T) {
	t.Parallel()
	dir := newAutomation(t, workspaceEntries("shop", "gone"), map[string]string{"shop": frequentTasks})
	process := startProcess(t, []string{automationProgram, "run", "-dir", dir})
	process.reader.waitFor("load: first run at ")
	url := automationURL(t, dir)
	waitForPage(t, url, "<td>waiting</td>", "Not started: workspace folder "+filepath.Join(dir, "gone")+" does not exist")
	process.reader.waitFor("load: started")
	waitForPage(t, url, "<td>running since ")
}

// With a taken port no workspace is touched.
func TestRunTakenPort(t *testing.T) {
	t.Setenv("PATH", binDir)
	dir := newAutomation(t, oneWorkspace, map[string]string{"shop": validTasks})
	config, err := automation.ReadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	other, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", config.Port))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()

	var stdout, stderr bytes.Buffer
	code := run([]string{"run", "-dir", dir}, &stdout, &stderr)
	want := fmt.Sprintf("error: port %d is taken by another program; set another port with the key \"port\" in %s\n", config.Port, filepath.Join(dir, "automation.toml"))
	if code != exitFailed || stdout.Len() > 0 || stderr.String() != want {
		t.Errorf("code %d, stdout %q, stderr %q, want code %d and %q", code, stdout.String(), stderr.String(), exitFailed, want)
	}
	if _, err := os.Stat(filepath.Join(dir, "shop", automation.StateDir)); !os.IsNotExist(err) {
		t.Errorf("the workspace was opened: %v", err)
	}
}

// On Linux a browser that closes its connection before the answer raises the
// same signal as a stdout that nobody reads. Only the latter stops the tasks.
func TestRunBrowserGone(t *testing.T) {
	t.Parallel()
	process := startAutomation(t)
	url := automationURL(t, process.dir)
	address := strings.TrimSuffix(strings.TrimPrefix(url, "http://"), "/")
	for range 50 {
		browser, err := net.Dial("tcp", address)
		if err != nil {
			t.Fatal(err)
		}
		// Several requests, because only a write after the first one fails.
		_, err = io.WriteString(browser, strings.Repeat("GET / HTTP/1.1\r\nHost: localhost\r\n\r\n", 20))
		if err := errors.Join(err, browser.Close()); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(time.Second) // the stand-in for metis would end at once
	if _, err := os.Stat(process.running); err != nil {
		t.Errorf("the task was stopped: %v", err)
	}
	waitForPage(t, url, "<td>running since ")
}

// When nobody reads stdout any more, the next line stops the program in order.
func TestRunOutputGone(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a closed output does not stop the program on Windows")
	}
	t.Parallel()
	dir := newAutomation(t, oneWorkspace, map[string]string{"shop": frequentTasks})
	process := startProcess(t, []string{automationProgram, "run", "-dir", dir})
	process.reader.waitFor("load: first run at ")
	if err := process.output.Close(); err != nil {
		t.Fatal(err)
	}
	process.running = filepath.Join(dir, "shop", "running")
	process.checkStopped(t)
}

// After CTRL+C in "... | tee log" tee is gone and the next line cannot be
// written. More signals must still not end the program before its slow task.
func TestRunSignalsAfterOutputGone(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no signals to send")
	}
	for _, sig := range []os.Signal{os.Interrupt, syscall.SIGHUP} {
		if signal.Ignored(sig) {
			t.Skipf("the tests run with %s ignored, as under nohup", sig)
		}
	}
	t.Parallel()
	process := startAutomation(t)
	process.waitForNote(t)
	workspace := filepath.Join(process.dir, "shop")
	if err := os.WriteFile(filepath.Join(workspace, "slow"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := process.output.Close(); err != nil {
		t.Fatal(err)
	}
	for _, sig := range []os.Signal{os.Interrupt, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP} {
		if err := process.cmd.Process.Signal(sig); err != nil {
			t.Fatalf("%s: %v", sig, err)
		}
		time.Sleep(500 * time.Millisecond) // for the line that fails, and less than slowStop in total
	}
	process.checkStopped(t)
	entries, err := automation.ReadHistory(workspace)
	if err != nil || len(entries) != 1 || entries[0].Result != metisrun.StateStopped {
		t.Errorf("history %+v, %v, want one stopped run", entries, err)
	}
}
