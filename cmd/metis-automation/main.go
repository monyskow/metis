// Command metis-automation is the optional companion of metis that starts
// the tasks of its workspaces at their planned times.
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
  metis-automation run [flags]     run the tasks of every workspace at their planned times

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
	if !runWorkspaces(ctx, dir, stdout, stderr) {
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

// runWorkspaces runs the tasks of every workspace in the automation folder dir
// until ctx is cancelled. When no task could be started it prints the reasons on
// stderr and returns false.
func runWorkspaces(ctx context.Context, dir string, stdout, stderr io.Writer) bool {
	config, err := automation.ReadConfig(dir)
	if err != nil {
		printErrors(stderr, "", err)
		return false
	}
	if len(config.Workspaces) == 0 {
		printErrors(stderr, "", fmt.Errorf("%s has no workspace", automation.ConfigFile))
		return false
	}
	metis, err := metisrun.Find()
	if err != nil {
		printErrors(stderr, "", err)
		return false
	}
	failures := automation.RunWorkspaces(ctx, metis, config, automation.NewStatus(config), stdout)
	for _, failure := range failures {
		printErrors(stderr, workspaceLabel(failure.Workspace), failure.Err)
	}
	return len(failures) == 0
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
		label := workspaceLabel(entry.Name)
		tasks, err := automation.ReadWorkspaceTasks(entry.Path)
		if err != nil {
			valid = false
			printErrors(stdout, label, err)
			continue
		}
		fmt.Fprintf(stdout, "%sok, %d task(s)\n", label, len(tasks))
	}
	return valid
}

func workspaceLabel(name string) string {
	return fmt.Sprintf("workspace %q: ", name)
}

// printErrors prints each of the joined errors on a line of its own.
func printErrors(out io.Writer, label string, err error) {
	for line := range strings.Lines(err.Error()) {
		fmt.Fprintf(out, "error: %s%s\n", label, strings.TrimSuffix(line, "\n"))
	}
}
