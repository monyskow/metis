// Command metis-automation is the optional companion of metis that starts
// tasks at their planned time. So far it only checks its two files.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/monyskow/metis/internal/automation"
	"github.com/monyskow/metis/internal/workspace"
)

// Exit codes, with the same meaning as those of metis.
const (
	exitOK     = 0
	exitFailed = 1 // check found an error
	exitUsage  = 2 // unknown command or flag
)

const usage = `metis-automation: runs metis tasks at planned times (in development)

Usage:
  metis-automation check [flags]   check automation.toml and the tasks.toml of every workspace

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
	case "help", "-h", "-help", "--help":
		fmt.Fprint(stdout, usage)
		return exitOK
	}
	fmt.Fprintf(stderr, "metis-automation: unknown command %q\n\n%s", args[0], usage)
	return exitUsage
}

func cmdCheck(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("check", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dir := flags.String("dir", ".", "automation `folder`, the one with "+automation.ConfigFile)
	flags.Usage = func() {
		fmt.Fprintln(stderr, "Usage: metis-automation check [flags]")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}
	if flags.NArg() > 0 {
		flags.Usage()
		return exitUsage
	}
	if !check(*dir, stdout) {
		return exitFailed
	}
	return exitOK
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
