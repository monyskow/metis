// Command metis is a portable, offline SQL workbench and ETL runner built on
// the DuckDB CLI.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"golang.org/x/term"

	"github.com/monyskow/metis/internal/engine"
	"github.com/monyskow/metis/internal/runner"
	"github.com/monyskow/metis/internal/workspace"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

// Exit codes, frozen for cron and the task scheduler. The contract is in
// docs/architecture.md ("Stable interface"); TestExitCodeContract pins it.
const (
	exitOK        = 0
	exitFailed    = 1   // a script failed, the command could not start (engine or UI missing, I/O error), or doctor found a problem
	exitUsage     = 2   // bad arguments: unknown command or flag, workspace folder missing, missing sources.<env>.sql, unknown script, a secret that cannot be decrypted
	exitCancelled = 130 // interrupted (CTRL+C, SIGTERM) before the work was done
)

const usage = `metis: portable SQL workbench and ETL runner on DuckDB

Usage:
  metis [serve] [flags]         open the SQL UI in the browser (the default)
  metis run [flags] [scripts]   run scripts stage by stage
  metis doctor [flags]          check the tool folder and the workspace
  metis init <dir>              create a workspace with examples (optional)
  metis ext add <name>          download a DuckDB extension into the workspace
  metis secret set|list|rm      store passwords for getenv() in sources.sql
  metis version                 print versions

Run "metis <command> -h" for flags.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	// After the first signal, restore the default so a second CTRL+C exits
	// at once even while children shut down.
	go func() {
		<-ctx.Done()
		stop()
	}()
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	if len(os.Args) == 1 && code != exitOK && code != exitCancelled {
		// "metis" alone is what a double click on metis.exe runs: keep the
		// window open so the error can be read (Windows only).
		pauseIfOwnConsole()
	}
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	// No command, or a flag first, is serve: "metis" alone, or a double
	// click on metis.exe, opens the UI in the current folder.
	if len(args) == 0 {
		return cmdServe(ctx, nil, stdout, stderr)
	}
	switch args[0] {
	case "init":
		return cmdInit(args[1:], stdout, stderr)
	case "run":
		return cmdRun(ctx, args[1:], stdout, stderr)
	case "serve":
		return cmdServe(ctx, args[1:], stdout, stderr)
	case "secret":
		return cmdSecret(ctx, args[1:], stdout, stderr)
	case "doctor":
		return cmdDoctor(ctx, args[1:], stdout, stderr)
	case "ext":
		return cmdExt(ctx, args[1:], stdout, stderr)
	case "version", "-version", "--version":
		return cmdVersion(ctx, stdout, stderr)
	case "help", "-h", "-help", "--help":
		fmt.Fprint(stdout, usage)
		return exitOK
	}
	if strings.HasPrefix(args[0], "-") {
		return cmdServe(ctx, args, stdout, stderr)
	}
	fmt.Fprintf(stderr, "metis: unknown command %q\n\n%s", args[0], usage)
	return exitUsage
}

func cmdInit(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprintln(stderr, "Usage: metis init <dir>") }
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return exitUsage
	}
	dir := fs.Arg(0)
	created, err := workspace.Init(dir)
	for _, c := range created {
		fmt.Fprintf(stdout, "created %s\n", c)
	}
	if err != nil {
		fmt.Fprintf(stderr, "metis: %v\n", err)
		return exitFailed
	}
	if len(created) == 0 {
		fmt.Fprintf(stdout, "%s is already a workspace, nothing to create\n", dir)
	}
	return exitOK
}

func cmdRun(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("w", ".", "workspace `dir`")
	env := fs.String("env", "", "use sources.`<name>`.sql instead of sources.sql")
	par := fs.Int("parallel", runner.DefaultParallel(), "max scripts running at once inside a stage")
	stages := fs.String("stage-filter", "", "run only these stages, comma separated (e.g. 10,20)")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: metis run [flags] [scripts...]")
		fs.PrintDefaults()
	}
	paths, err := parseInterspersed(fs, args)
	if err != nil {
		return parseExit(err)
	}
	only, err := parseStages(*stages)
	if err != nil {
		fmt.Fprintf(stderr, "metis: %v\n", err)
		return exitUsage
	}

	ws, err := workspace.Open(*dir)
	if err != nil {
		fmt.Fprintf(stderr, "metis: %v\n", err)
		return workspaceExit(err)
	}
	opt := runner.Options{
		Env:      *env,
		Parallel: *par,
		Stages:   only,
		Paths:    paths,
		Out:      stdout,
		Progress: progressOut(stderr),
	}
	// Arguments first: a bad one exits 2 even on a machine without DuckDB.
	if err := runner.Validate(ws, opt); err != nil {
		fmt.Fprintf(stderr, "metis: %v\n", err)
		return runExit(nil, err)
	}
	// Secrets are workspace files: checked before the engine, too.
	secretEnv, hide, code := engineSecrets(ws.Root, stderr)
	if code != exitOK {
		return code
	}
	opt.Hide = hide
	// A missing or broken engine is an install problem, not a bad argument:
	// no flag of metis run points at it.
	endChildrenWithMetis(stderr)
	eng, err := locateEngine(ws)
	if err != nil {
		fmt.Fprintf(stderr, "metis: %v\n", err)
		return exitFailed
	}
	eng.Env = secretEnv
	ver, err := eng.Version(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "metis: %v\n", err)
		return exitFailed
	}
	plat, _ := eng.Platform(ctx)
	opt.ToolVersion, opt.DuckDBVersion, opt.Platform = version, ver, plat
	warnToolFolder(ws.Root, eng.Home, stderr)

	rep, err := runner.Run(ctx, eng, ws, opt)
	if err != nil {
		fmt.Fprintf(stderr, "metis: %v\n", err)
	}
	return runExit(rep, err)
}

// locateEngine finds the engine as engine.Locate does and, when ws is not
// nil, adds the workspace's extensions/ folder after the tool folder. run,
// serve and doctor go through it, so every engine they start can LOAD an
// extension the user copied there. A workspace that is the tool folder
// (metis.exe double-clicked) adds nothing: its extensions/ is the first
// entry already.
func locateEngine(ws *workspace.Workspace) (*engine.Engine, error) {
	eng, err := engine.Locate()
	if eng == nil || ws == nil {
		return eng, err
	}
	dir := filepath.Join(ws.Root, workspace.ExtensionsDir)
	if !sameFolder(dir, eng.ExtDir) {
		eng.UserExtDir = dir
	}
	return eng, err
}

// sameFolder reports whether a and b both exist and are the same folder.
func sameFolder(a, b string) bool {
	fa, err := os.Stat(a)
	if err != nil {
		return false
	}
	fb, err := os.Stat(b)
	return err == nil && os.SameFile(fa, fb)
}

// progressOut returns where metis run draws its progress line: stderr when
// it is a terminal, nil otherwise. A scheduled job or a pipe reading stderr
// must not get the "\r"-redrawn line.
func progressOut(stderr io.Writer) io.Writer {
	f, ok := stderr.(*os.File)
	if !ok || !term.IsTerminal(int(f.Fd())) {
		return nil
	}
	return f
}

var childrenOnce sync.Once

// endChildrenWithMetis makes every process metis starts from now on end
// when metis does (a job object on Windows, a no-op elsewhere). Commands
// that start the engine call it after their arguments are checked and
// before the first engine starts. A failure is a warning: an idle engine
// still ends when its stdin closes.
func endChildrenWithMetis(stderr io.Writer) {
	childrenOnce.Do(func() {
		if err := killChildrenOnExit(); err != nil {
			fmt.Fprintf(stderr, "metis: warning: duckdb may keep running if metis is killed: %v\n", err)
		}
	})
}

// runExit maps the result of runner.Run to an exit code. Only argument
// errors are usage errors; I/O errors (logs/ not writable, data/ folders not
// creatable) are failures.
func runExit(rep *runner.Report, err error) int {
	switch {
	case errors.Is(err, runner.ErrUsage):
		return exitUsage
	case err != nil:
		return exitFailed
	case rep.Status == runner.StatusOK:
		return exitOK
	case rep.Status == runner.StatusCancelled:
		return exitCancelled
	default:
		return exitFailed
	}
}

func cmdVersion(ctx context.Context, stdout, stderr io.Writer) int {
	fmt.Fprintf(stdout, "metis %s\n", version)
	endChildrenWithMetis(stderr)
	eng, err := engine.Locate()
	if err != nil {
		fmt.Fprintf(stdout, "duckdb: %v\n", err)
		return exitOK
	}
	if v, err := eng.Version(ctx); err == nil {
		fmt.Fprintf(stdout, "duckdb %s\n", v)
	}
	return exitOK
}

// parseInterspersed lets flags follow positional arguments, so
// "metis run scripts/10_a.sql -env prod" works. It returns the positional
// arguments. Everything after "--" is positional.
func parseInterspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos, rest []string
	if i := slices.Index(args, "--"); i >= 0 {
		args, rest = args[:i], args[i+1:]
	}
	for len(args) > 0 {
		if strings.HasPrefix(args[0], "-") && args[0] != "-" {
			if err := fs.Parse(args); err != nil {
				return nil, err
			}
			args = fs.Args()
			continue
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
	return append(pos, rest...), nil
}

// workspaceExit maps an error from the workspace package to an exit code:
// a permission or I/O error is a failure, anything else a bad argument.
func workspaceExit(err error) int {
	if workspace.IsIOError(err) {
		return exitFailed
	}
	return exitUsage
}

// parseExit maps a flag parse error to an exit code: -h is not an error.
func parseExit(err error) int {
	if errors.Is(err, flag.ErrHelp) {
		return exitOK
	}
	return exitUsage
}

func parseStages(s string) ([]int, error) {
	if s == "" {
		return nil, nil
	}
	var out []int
	for _, p := range strings.Split(s, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil {
			return nil, fmt.Errorf("bad -stage-filter value %q", p)
		}
		out = append(out, n)
	}
	return out, nil
}
