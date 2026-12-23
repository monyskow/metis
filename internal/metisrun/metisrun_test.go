package metisrun

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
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
	case okScript:
		return 0
	case failScript:
		return 1
	case envScript:
		if args[2] == "-env" && args[3] == "prod" {
			return 0
		}
		return 2
	}

	// metis run has its own job object on Windows; this is the same thing.
	if runtime.GOOS == "windows" {
		if err := setUp(); err != nil {
			fmt.Println(err)
			return 1
		}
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
// workspace and the timeout. It prints the process id of metis run, and the
// result when the run has ended.
func standInAutomation(args []string) int {
	timeout, err := time.ParseDuration(args[2])
	if err != nil {
		fmt.Println(err)
		return 1
	}
	result, err := Run(context.Background(), Options{
		Metis: args[0], Workspace: args[1], Scripts: []string{slowScript}, Timeout: timeout,
		Output:  os.Stdout,
		started: func(pid int) { fmt.Printf("metis pid %d\n", pid) },
	})
	fmt.Printf("result %s, exit code %d, error %v\n", result.State, result.ExitCode, err)
	return 0
}

// newWorkspace makes a workspace with the scripts of these tests.
func newWorkspace(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		okScript:   "SELECT 1;\n",
		failScript: "SELECT error('broken on purpose');\n",
		envScript:  "SELECT * FROM only_in_prod;\n",
		// Long enough that only metis can end it: 10^12 rows.
		slowScript:         "SELECT sum(a.range * b.range) FROM range(1000000) a, range(1000000) b;\n",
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
	ctx, cancel := context.WithCancel(context.Background())
	run := &slowRun{workspace: newWorkspace(t), out: &output{}, stop: cancel, done: make(chan struct{})}
	started := make(chan int, 1)
	go func() {
		defer close(run.done)
		run.result, run.err = Run(ctx, Options{
			Metis: metis, Workspace: run.workspace, Scripts: []string{slowScript},
			Timeout: timeout, Output: run.out, started: func(pid int) { started <- pid },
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
// run nor DuckDB is left.
func (r *slowRun) checkEnded(t *testing.T, want State) {
	t.Helper()
	<-r.done
	if r.err != nil {
		t.Errorf("Run: %v", r.err)
	}
	if r.result.State != want {
		t.Errorf("state %q, want %q; output:\n%s", r.result.State, want, r.out)
	}
	checkGone(t, r.metisPID, r.duckdbPID)
}

// checkGone fails unless the processes are gone. Windows ends the processes of
// a job shortly after the job is closed, so they get a moment.
func checkGone(t *testing.T, pids ...int) {
	t.Helper()
	for _, pid := range pids {
		begin := time.Now()
		for isRunning(t, pid) {
			if time.Since(begin) > 2*time.Second {
				t.Errorf("process %d is still running", pid)
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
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
