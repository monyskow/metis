// Command metis-automation is the optional companion of metis that starts
// the tasks of a workspace at their planned time.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/monyskow/metis/internal/automation"
	"github.com/monyskow/metis/internal/metisrun"
	"github.com/monyskow/metis/internal/workspace"
)

// Exit codes, with the same meaning as those of metis.
const (
	exitOK     = 0 // also run stopped by a signal
	exitFailed = 1 // check found an error, or run could not start
	exitUsage  = 2 // unknown command or flag
)

const usage = `metis-automation: runs metis tasks at planned times (in development)

Usage:
  metis-automation check [flags]   check automation.toml and the tasks.toml of every workspace
  metis-automation run [flags]     run the tasks of the workspace at their planned times

Run "metis-automation <command> -h" for flags.
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return exitUsage
	}
	switch args[0] {
	case "check":
		return cmdCheck(args[1:], stdout, stderr)
	case "run":
		return cmdRun(args[1:], stdout, stderr)
	case "help", "-h", "-help", "--help":
		fmt.Fprint(stdout, usage)
		return exitOK
	}
	fmt.Fprintf(stderr, "metis-automation: unknown command %q\n\n%s", args[0], usage)
	return exitUsage
}

func cmdCheck(args []string, stdout, stderr io.Writer) int {
	dir, code, ok := parseDir("check", args, stderr)
	if !ok {
		return code
	}
	if !check(dir, stdout) {
		return exitFailed
	}
	return exitOK
}

func cmdRun(args []string, stdout, stderr io.Writer) int {
	dir, code, ok := parseDir("run", args, stderr)
	if !ok {
		return code
	}
	// The signals stay caught until the tasks have ended: a second CTRL+C that
	// ended this process would leave them running on macOS and Linux.
	ctx, stop := signal.NotifyContext(context.Background(), stopSignals()...)
	defer stop()
	if err := runWorkspace(ctx, dir, stdout); err != nil {
		printErrors(stderr, "", err)
		return exitFailed
	}
	return exitOK
}

// stopSignals returns the signals that stop the tasks. Besides CTRL+C and
// SIGTERM these are the two that would end this process without its tasks when
// the terminal is closed or the program that reads stdout is gone.
func stopSignals() []os.Signal {
	signals := []os.Signal{syscall.SIGTERM, syscall.SIGPIPE}
	// Catching a signal that is ignored at the start would undo that. nohup
	// ignores SIGHUP, and a script ignores SIGINT for a program it starts in
	// the background, so that CTRL+C reaches only the one in the foreground.
	for _, sig := range []os.Signal{os.Interrupt, syscall.SIGHUP} {
		if !signal.Ignored(sig) {
			signals = append(signals, sig)
		}
	}
	return signals
}

// parseDir reads the flags of a command, which are the same for all of them.
// When ok is false, the command ends with the exit code.
func parseDir(command string, args []string, stderr io.Writer) (dir string, code int, ok bool) {
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&dir, "dir", ".", "automation `folder`, the one with "+automation.ConfigFile)
	flags.Usage = func() {
		fmt.Fprintf(stderr, "Usage: metis-automation %s [flags]\n", command)
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return "", exitOK, false
		}
		return "", exitUsage, false
	}
	if flags.NArg() > 0 {
		flags.Usage()
		return "", exitUsage, false
	}
	return dir, exitOK, true
}

// runWorkspace runs the tasks of the only workspace in the automation folder
// dir until ctx is cancelled. An error means that no task was started.
func runWorkspace(ctx context.Context, dir string, stdout io.Writer) error {
	config, err := automation.ReadConfig(dir)
	if err != nil {
		return err
	}
	if count := len(config.Workspaces); count != 1 {
		return fmt.Errorf("%s has %d workspaces, only one workspace is supported so far", automation.ConfigFile, count)
	}
	entry := config.Workspaces[0]
	tasks, err := readWorkspaceTasks(entry.Path)
	if err != nil {
		return err
	}
	// Nothing would ever run: a changed file is not read again.
	if len(tasks) == 0 {
		return fmt.Errorf("workspace %q has no tasks", entry.Name)
	}
	metis, err := metisrun.Find()
	if err != nil {
		return err
	}
	lock, err := automation.LockWorkspace(entry)
	if err != nil {
		return err
	}
	automation.RunWorkspace(ctx, metis, entry, tasks, stdout)
	// All tasks have ended, and the end of this process frees the lock anyway.
	_ = lock.Unlock()
	return nil
}

// check prints the result of automation.toml and of every workspace in it, and
// reports whether all are valid.
func check(dir string, stdout io.Writer) bool {
	config, err := automation.ReadConfig(dir)
	valid := err == nil
	if err != nil {
		printErrors(stdout, "", err)
	} else {
		fmt.Fprintf(stdout, "%s: ok, %d workspace(s)\n", automation.ConfigFile, len(config.Workspaces))
	}
	if config == nil {
		return false
	}
	for _, entry := range config.Workspaces {
		label := fmt.Sprintf("workspace %q: ", entry.Name)
		tasks, err := readWorkspaceTasks(entry.Path)
		if err != nil {
			valid = false
			printErrors(stdout, label, err)
			continue
		}
		fmt.Fprintf(stdout, "%sok, %d task(s)\n", label, len(tasks))
	}
	return valid
}

func readWorkspaceTasks(path string) ([]automation.Task, error) {
	ws, err := workspace.Open(path)
	if err != nil {
		return nil, err
	}
	return automation.ReadTasks(ws)
}

// printErrors prints each of the joined errors on a line of its own.
func printErrors(stdout io.Writer, label string, err error) {
	for line := range strings.Lines(err.Error()) {
		fmt.Fprintf(stdout, "error: %s%s\n", label, strings.TrimSuffix(line, "\n"))
	}
}
