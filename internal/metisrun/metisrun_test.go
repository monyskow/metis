package metisrun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/monyskow/metis/internal/engine"
)

const (
	okScript   = "scripts/10_ok.sql"
	failScript = "scripts/10_fail.sql"
	envScript  = "scripts/10_env.sql"
	slowScript = "scripts/20_slow.sql"

	exitCancelled = 130 // of metis run, see docs/architecture.md

	// testTimeout leaves a slow machine the time to get into the slow script.
	testTimeout = 12 * time.Second
)

// TestMain lets the test binary also play the other programs of the process
// tree: metis ("run ...", as Run starts it), its DuckDB, and metis-automation.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "run":
			os.Exit(standInMetis(os.Args[2:]))
		case "stand-in-duckdb":
			time.Sleep(5 * time.Minute)
			os.Exit(0)
		case "stand-in-automation":
			os.Exit(standInAutomation(os.Args[2:]))
		case "stand-in-command":
			os.Exit(standInCommand(os.Args[2]))
		}
	}
	os.Exit(m.Run())
}

// standInMetis behaves like metis run as far as this package can see it. args
// is "-w <workspace> [-env <env>] -- <script>".
func standInMetis(args []string) int {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	workspace, script := args[1], args[len(args)-1]
	fmt.Println("start " + script)
	switch script {
	case okScript, failScript:
		time.Sleep(200 * time.Millisecond)
		// The log is written after the output, as in metis run.
		fmt.Println("end " + script)
		log := filepath.Join(workspace, "logs", "run-1.log")
		if err := os.WriteFile(log, []byte("stage 10 ended"), 0o644); err != nil {
			return 1
		}
		if script == failScript {
			return 1
		}
		return 0
	case envScript:
		if args[2] == "-env" && args[3] == "prod" {
			return 0
		}
		return 2
	}

	duckdb := exec.Command(os.Args[0], "stand-in-duckdb")
	if err := duckdb.Start(); err != nil {
		fmt.Println(err)
		return 1
	}
	<-ctx.Done()
	_ = duckdb.Process.Kill()
	_ = duckdb.Wait()
	report := filepath.Join(workspace, "logs", "run-1.json")
	if err := os.WriteFile(report, []byte(`{"status": "cancelled"}`), 0o644); err != nil {
		fmt.Println(err)
		return 1
	}
	return exitCancelled
}

// standInAutomation runs the slow script. args is the metis program, the
// workspace, the timeout and, when the run gets a locked file, its path. It
// prints the process id of metis run, and the result when the run has ended.
func standInAutomation(args []string) int {
	timeout, err := time.ParseDuration(args[2])
	if err != nil {
		fmt.Println(err)
		return 1
	}
	var lock *os.File
	if len(args) > 3 {
		if lock, err = lockedFile(args[3]); err != nil {
			fmt.Println(err)
			return 1
		}
	}
	result, err := Run(context.Background(), Options{
		Metis: args[0], Workspace: args[1], Scripts: []string{slowScript}, Timeout: timeout,
		Inherit: lock,
		Output:  os.Stdout,
		Started: func(pid int) { fmt.Printf("metis pid %d\n", pid) },
	})
	fmt.Printf("result %s, exit code %d, error %v\n", result.State, result.ExitCode, err)
	return 0
}

var metisPIDLine = regexp.MustCompile(`metis pid (\d+)`)

// startAutomation starts the stand-in for metis-automation and returns when its
// slow script is running. args are those of standInAutomation.
func startAutomation(t *testing.T, attr *syscall.SysProcAttr, args ...string) (automation *exec.Cmd, out *output, metisPID, duckdbPID int) {
	t.Helper()
	out = &output{}
	automation = exec.Command(os.Args[0], append([]string{"stand-in-automation"}, args...)...)
	automation.SysProcAttr = attr
	automation.Stdout, automation.Stderr = out, out
	if err := automation.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = automation.Process.Kill() })
	waitUntil(t, "start of metis run", out, func() bool { return metisPIDLine.MatchString(out.String()) })
	metisPID, err := strconv.Atoi(metisPIDLine.FindStringSubmatch(out.String())[1])
	if err != nil {
		t.Fatal(err)
	}
	killGroupAfterTest(t, metisPID)
	return automation, out, metisPID, slowEngine(t, metisPID, out)
}

// newWorkspace makes a workspace with the scripts of these tests.
func newWorkspace(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		okScript:   "SELECT 1;\n",
		failScript: "SELECT error('broken on purpose');\n",
		envScript:  "SELECT * FROM only_in_prod;\n",
		// It holds the lock on a DuckDB file, and is long enough that only
		// metis can end it: 10^12 rows.
		slowScript:         "ATTACH 'work.duckdb' AS work;\nSELECT sum(a.range * b.range) FROM range(1000000) a, range(1000000) b;\n",
		"sources.sql":      "",
		"sources.prod.sql": "CREATE VIEW only_in_prod AS SELECT 1;\n",
	}
	for _, folder := range []string{"scripts", "logs"} {
		if err := os.Mkdir(filepath.Join(dir, folder), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(name)), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// output collects what a process prints.
type output struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buffer.Write(p)
}

func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buffer.String()
}

// waitUntil fails the test when condition does not hold within a minute.
func waitUntil(t *testing.T, what string, out *output, condition func() bool) {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); !condition(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within a minute; output:\n%s", what, out)
		}
	}
}

// slowEngine waits until metis run is in the slow script and returns the
// process id of its DuckDB.
func slowEngine(t *testing.T, metisPID int, out *output) int {
	t.Helper()
	waitUntil(t, "start of the slow script", out, func() bool {
		return strings.Contains(out.String(), "start "+slowScript)
	})
	var children []int
	waitUntil(t, "DuckDB process", out, func() bool {
		children = childProcesses(t, metisPID)
		return len(children) == 1
	})
	// Time to get into the statement.
	time.Sleep(500 * time.Millisecond)
	if !isRunning(t, children[0]) {
		t.Fatalf("DuckDB ended early; output:\n%s", out)
	}
	return children[0]
}

// slowRun is a run of the slow script in the background.
type slowRun struct {
	workspace string
	out       *output
	metisPID  int
	duckdbPID int
	stop      context.CancelFunc
	done      chan struct{} // closed when Run has returned
	result    Result
	err       error
}

// startSlowRun returns when the slow script is running.
func startSlowRun(t *testing.T, metis string, timeout time.Duration) *slowRun {
	t.Helper()
	return startSlowRunWith(t, metis, timeout, nil)
}

// startSlowRunWith is startSlowRun with a file for the processes of the run.
func startSlowRunWith(t *testing.T, metis string, timeout time.Duration, inherit *os.File) *slowRun {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	run := &slowRun{workspace: newWorkspace(t), out: &output{}, stop: cancel, done: make(chan struct{})}
	started := make(chan int, 1)
	go func() {
		defer close(run.done)
		run.result, run.err = Run(ctx, Options{
			Metis: metis, Workspace: run.workspace, Scripts: []string{slowScript},
			Timeout: timeout, Output: run.out, Inherit: inherit,
			Started: func(pid int) { started <- pid },
		})
	}()
	t.Cleanup(func() {
		cancel()
		<-run.done
	})
	select {
	case run.metisPID = <-started:
	case <-run.done:
		t.Fatalf("metis run did not start: %v", run.err)
	}
	run.duckdbPID = slowEngine(t, run.metisPID, run.out)
	return run
}

// checkEnded waits for the run and checks its result, and that neither metis
// run nor DuckDB is left at the moment Run returns: the next run may start then.
func (r *slowRun) checkEnded(t *testing.T, want State) {
	t.Helper()
	<-r.done
	for _, pid := range []int{r.metisPID, r.duckdbPID} {
		if isRunning(t, pid) {
			t.Errorf("process %d is still running", pid)
		}
	}
	if r.err != nil {
		t.Errorf("Run: %v", r.err)
	}
	if r.result.State != want {
		t.Errorf("state %q, want %q; output:\n%s", r.result.State, want, r.out)
	}
}

// checkCancelledReport checks that metis run wrote its report before it ended.
func checkCancelledReport(t *testing.T, workspace string) {
	t.Helper()
	reports, err := filepath.Glob(filepath.Join(workspace, "logs", "run-*.json"))
	if err != nil || len(reports) != 1 {
		t.Fatalf("reports %v, error %v; want one report", reports, err)
	}
	content, err := os.ReadFile(reports[0])
	if err != nil {
		t.Fatal(err)
	}
	var report struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(content, &report); err != nil {
		t.Fatal(err)
	}
	if report.Status != "cancelled" {
		t.Errorf("report status %q, want cancelled", report.Status)
	}
}

// forEachMetis runs test with the stand-in, which needs nothing, and with the
// real metis and DuckDB, which need METIS_HOME pointing at a folder from
// scripts/build.sh.
func forEachMetis(t *testing.T, test func(t *testing.T, metis string)) {
	t.Run("stand-in", func(t *testing.T) { test(t, os.Args[0]) })
	t.Run("real", func(t *testing.T) {
		home := os.Getenv(engine.HomeEnv)
		if home == "" {
			t.Skipf("%s not set", engine.HomeEnv)
		}
		if _, err := engine.New(home); err != nil {
			t.Fatal(err)
		}
		metis := filepath.Join(t.TempDir(), "metis.exe")
		build := exec.Command("go", "build", "-o", metis, "github.com/monyskow/metis/cmd/metis")
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("go build: %v\n%s", err, out)
		}
		test(t, metis)
	})
}

func TestRun(t *testing.T) {
	forEachMetis(t, func(t *testing.T, metis string) {
		t.Run("ends by itself", func(t *testing.T) {
			t.Parallel()
			checkOwnEnd(t, metis)
		})
		t.Run("stop", func(t *testing.T) {
			t.Parallel()
			run := startSlowRun(t, metis, time.Hour)
			run.stop()
			run.checkEnded(t, StateStopped)
			checkAsked(t, run)
		})
		t.Run("timeout", func(t *testing.T) {
			t.Parallel()
			run := startSlowRun(t, metis, testTimeout)
			run.checkEnded(t, StateTimedOut)
			if took := run.result.End.Sub(run.result.Start); took < testTimeout {
				t.Errorf("ended after %s, before the timeout of %s", took, testTimeout)
			}
			checkAsked(t, run)
		})
		t.Run("kill after the grace period", func(t *testing.T) {
			t.Parallel()
			run := startSlowRun(t, metis, 0)
			// A suspended metis run cannot react to the request.
			suspend(t, run.metisPID)
			begin := time.Now()
			run.stop()
			run.checkEnded(t, StateStopped)
			if took := time.Since(begin); took < stopGrace || took > stopGrace+5*time.Second {
				t.Errorf("killed after %s, want about %s", took, stopGrace)
			}
		})
		t.Run("stop leaves other runs alone", func(t *testing.T) {
			t.Parallel()
			asked, killed, other := startSlowRun(t, metis, 0), startSlowRun(t, metis, 0), startSlowRun(t, metis, 0)
			suspend(t, killed.metisPID)
			asked.stop()
			killed.stop()
			asked.checkEnded(t, StateStopped)
			killed.checkEnded(t, StateStopped)
			select {
			case <-other.done:
				t.Fatalf("the other run ended too: %+v; output:\n%s", other.result, other.out)
			case <-time.After(time.Second):
			}
			if !isRunning(t, other.duckdbPID) {
				t.Error("DuckDB of the other run ended too")
			}
			other.stop()
			other.checkEnded(t, StateStopped)
			checkAsked(t, other)
		})
	})
}

// checkAsked checks that metis run ended because it was asked to, not because
// it was killed.
func checkAsked(t *testing.T, run *slowRun) {
	t.Helper()
	if run.result.ExitCode != exitCancelled {
		t.Errorf("exit code %d, want %d; output:\n%s", run.result.ExitCode, exitCancelled, run.out)
	}
	checkCancelledReport(t, run.workspace)
}

func checkOwnEnd(t *testing.T, metis string) {
	tests := []struct {
		script, env string
		state       State
		exitCode    int
	}{
		{okScript, "", StateOK, 0},
		{failScript, "", StateFailed, 1},
		{envScript, "prod", StateOK, 0},
		{envScript, "unknown", StateFailed, 2},
	}
	for _, tt := range tests {
		var out output
		before := time.Now()
		result, err := Run(context.Background(), Options{
			Metis: metis, Workspace: newWorkspace(t), Scripts: []string{tt.script}, Env: tt.env,
			Timeout: time.Minute, Output: &out,
		})
		if err != nil || result.State != tt.state || result.ExitCode != tt.exitCode {
			t.Errorf("%s, env %q: %+v, error %v; want state %q, exit code %d; output:\n%s",
				tt.script, tt.env, result, err, tt.state, tt.exitCode, &out)
		}
		if result.Start.Before(before) || result.End.Before(result.Start) || result.End.After(time.Now()) {
			t.Errorf("%s: start %s and end %s do not fit", tt.script, result.Start, result.End)
		}
		if out.String() == "" {
			t.Errorf("%s: no output", tt.script)
		}
	}
}

func TestRunDoesNotStart(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "metis")
	result, err := Run(context.Background(), Options{Metis: missing, Workspace: t.TempDir(), Scripts: []string{okScript}})
	if err == nil || result != (Result{}) {
		t.Errorf("missing metis: %+v, %v; want no result and an error", result, err)
	}
	result, err = Run(context.Background(), Options{Metis: os.Args[0], Workspace: t.TempDir()})
	if err == nil || result != (Result{}) {
		t.Errorf("no scripts: %+v, %v; want no result and an error", result, err)
	}
}

func TestFindIn(t *testing.T) {
	name := "metis"
	if runtime.GOOS == "windows" {
		name = "metis.exe"
	}
	ownFolder, pathFolder := t.TempDir(), t.TempDir()
	t.Setenv("PATH", pathFolder)

	_, err := findIn(ownFolder)
	if err == nil || !strings.Contains(err.Error(), ownFolder) || !strings.Contains(err.Error(), "PATH") {
		t.Errorf("error %v, want one naming %s and the PATH", err, ownFolder)
	}
	// The own folder comes last here, so it must win over the PATH.
	for _, folder := range []string{pathFolder, ownFolder} {
		want := filepath.Join(folder, name)
		if err := os.WriteFile(want, []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
		if got, err := findIn(ownFolder); err != nil || got != want {
			t.Errorf("found %q, %v; want %q", got, err, want)
		}
	}
}

// A metis run that something else kills leaves DuckDB behind (docs/automation.md,
// "Killing a publish"). The next run of the task must not meet it. Several
// tries, because on Windows DuckDB ends by itself within milliseconds.
func TestRunKilledFromOutside(t *testing.T) {
	forEachMetis(t, func(t *testing.T, metis string) {
		for range 5 {
			run := startSlowRun(t, metis, time.Hour)
			process, err := os.FindProcess(run.metisPID)
			if err != nil {
				t.Fatal(err)
			}
			if err := process.Kill(); err != nil {
				t.Fatal(err)
			}
			run.checkEnded(t, StateFailed)
		}
	})
}

func TestRunCancelledBeforeStart(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result, err := Run(ctx, Options{
		Metis: os.Args[0], Workspace: newWorkspace(t), Scripts: []string{okScript},
		Started: func(int) { t.Error("metis run was started") },
	})
	if err != nil || result.State != StateStopped {
		t.Errorf("%+v, %v; want state %q", result, err, StateStopped)
	}
}

// writerFunc is a function used as an io.Writer.
type writerFunc func(p []byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// The stop comes when metis run has already failed, but its output is still
// being read. It did not cause the failure and must not hide it.
func TestStopAfterFailure(t *testing.T) {
	forEachMetis(t, func(t *testing.T, metis string) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		started := make(chan int, 1)
		stopOnce := sync.OnceFunc(func() {
			pid := <-started
			for deadline := time.Now().Add(time.Minute); isRunning(t, pid) && time.Now().Before(deadline); {
				time.Sleep(20 * time.Millisecond)
			}
			// Time for Run to notice the exit, and then the stop.
			time.Sleep(200 * time.Millisecond)
			cancel()
			time.Sleep(200 * time.Millisecond)
		})
		result, err := Run(ctx, Options{
			Metis: metis, Workspace: newWorkspace(t), Scripts: []string{failScript},
			Output:  writerFunc(func(p []byte) (int, error) { stopOnce(); return len(p), nil }),
			Started: func(pid int) { started <- pid },
		})
		if err != nil || result.State != StateFailed || result.ExitCode != 1 {
			t.Errorf("%+v, %v; want state %q, exit code 1", result, err, StateFailed)
		}
	})
}

// A full disk under Output must not end the run or cut its own log, and must
// not go unnoticed, whatever the exit code.
func TestOutputError(t *testing.T) {
	forEachMetis(t, func(t *testing.T, metis string) {
		for script, want := range map[string]State{okScript: StateOK, failScript: StateFailed} {
			workspace := newWorkspace(t)
			errDiskFull := errors.New("disk full")
			result, err := Run(context.Background(), Options{
				Metis: metis, Workspace: workspace, Scripts: []string{script},
				Output: writerFunc(func([]byte) (int, error) { return 0, errDiskFull }),
			})
			if !errors.Is(err, errDiskFull) || result.State != want {
				t.Errorf("%s: %+v, %v; want state %q and the write error", script, result, err, want)
			}
			logs, _ := filepath.Glob(filepath.Join(workspace, "logs", "run-*.log"))
			if len(logs) != 1 {
				t.Errorf("%s: logs %v, want one", script, logs)
				continue
			}
			log, err := os.ReadFile(logs[0])
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(log), "stage 10 ") {
				t.Errorf("%s: the log is cut:\n%s", script, log)
			}
		}
	})
}

// standInCommand plays a program of RunCommand. It prints its folder and a
// variable, and then does what mode says.
func standInCommand(mode string) int {
	dir, err := os.Getwd()
	if err != nil {
		fmt.Println(err)
		return 1
	}
	fmt.Printf("in %s with %s\n", filepath.Base(dir), os.Getenv("STAND_IN_VALUE"))
	if mode == "fail" {
		return 3
	}
	if mode == "ok" {
		return 0
	}
	// Like a script that starts a program in the background.
	child := exec.Command(os.Args[0], "stand-in-duckdb")
	if err := child.Start(); err != nil {
		fmt.Println(err)
		return 1
	}
	fmt.Printf("child %d\n", child.Process.Pid)
	if mode == "leave a child" {
		return 0
	}
	time.Sleep(5 * time.Minute)
	return 0
}

var childLine = regexp.MustCompile(`child (\d+)\r?\n`)

// checkChildEnded checks that the child of standInCommand is gone.
func checkChildEnded(t *testing.T, out *output) {
	t.Helper()
	match := childLine.FindStringSubmatch(out.String())
	if match == nil {
		t.Fatalf("no child in the output:\n%s", out)
	}
	pid, err := strconv.Atoi(match[1])
	if err != nil {
		t.Fatal(err)
	}
	if isRunning(t, pid) {
		t.Errorf("child %d is still running", pid)
	}
}

func TestRunCommand(t *testing.T) {
	tests := []struct {
		mode     string
		timeout  time.Duration
		state    State
		exitCode int
	}{
		{"ok", time.Minute, StateOK, 0},
		{"fail", time.Minute, StateFailed, 3},
		{"leave a child", time.Minute, StateOK, 0},
		{"hang", 5 * time.Second, StateTimedOut, -1},
	}
	for _, tt := range tests {
		t.Run(tt.mode, func(t *testing.T) {
			t.Parallel()
			dir := filepath.Join(t.TempDir(), "folder of the command")
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			var out output
			result, err := RunCommand(context.Background(), CommandOptions{
				Command: []string{os.Args[0], "stand-in-command", tt.mode}, Dir: dir,
				Env: []string{"STAND_IN_VALUE=a \"value\" & more"}, Timeout: tt.timeout, Output: &out,
			})
			if err != nil || result.State != tt.state {
				t.Errorf("%+v, error %v; want state %q", result, err, tt.state)
			}
			// On Windows CTRL+BREAK ends the stand-in with a code of its own.
			if tt.exitCode >= 0 && result.ExitCode != tt.exitCode {
				t.Errorf("exit code %d, want %d", result.ExitCode, tt.exitCode)
			}
			if want := "in folder of the command with a \"value\" & more\n"; !strings.HasPrefix(out.String(), want) {
				t.Errorf("output %q, want it to begin with %q", out.String(), want)
			}
			if tt.mode == "hang" || tt.mode == "leave a child" {
				checkChildEnded(t, &out)
			}
		})
	}
}

func TestRunCommandStop(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	var out output
	go func() {
		for ctx.Err() == nil && !childLine.MatchString(out.String()) {
			time.Sleep(20 * time.Millisecond)
		}
		stop()
	}()
	result, err := RunCommand(ctx, CommandOptions{
		Command: []string{os.Args[0], "stand-in-command", "hang"}, Dir: t.TempDir(), Timeout: time.Minute, Output: &out,
	})
	if err != nil || result.State != StateStopped {
		t.Errorf("%+v, %v; want state %q", result, err, StateStopped)
	}
	checkChildEnded(t, &out)
}

func TestRunCommandDoesNotStart(t *testing.T) {
	for name, command := range map[string][]string{
		"empty":       nil,
		"not on PATH": {"no-such-program-of-metis"},
		"no file":     {filepath.Join(t.TempDir(), "missing")},
	} {
		result, err := RunCommand(context.Background(), CommandOptions{Command: command, Dir: t.TempDir()})
		if err == nil || result != (Result{}) {
			t.Errorf("%s: %+v, %v; want no result and an error", name, result, err)
		}
	}
}
