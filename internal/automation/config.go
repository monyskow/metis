// Package automation runs the tasks of a workspace at their planned times. It
// also reads and checks the two files of metis-automation: automation.toml,
// with the settings and the list of workspaces, and tasks.toml, with the tasks
// of one workspace. The rules of the files live only here, so
// that everything that reads or writes the files agrees on them.
package automation

import (
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"time"
)

const (
	// ConfigFile is the name of the settings file in the automation folder.
	ConfigFile = "automation.toml"

	defaultPort       = 8080
	defaultMaxRunning = 2

	defaultKeepSuccessfulLogs = 24 * time.Hour
	defaultKeepOtherLogs      = 30 * 24 * time.Hour
)

// Config is the content of automation.toml.
type Config struct {
	// Port is the loopback port of the screen.
	Port int
	// MaxRunning limits the tasks running at once in all workspaces together.
	MaxRunning int
	// OnFailure is the command that reports a failing task, the program first.
	// It is empty when none is configured.
	OnFailure  []string
	Workspaces []Workspace
}

// Workspace is one [[workspace]] entry of automation.toml.
type Workspace struct {
	Name string
	// Path is absolute. In the file it may be relative to the automation
	// folder.
	Path string
	// Env picks sources.<env>.sql, as metis run -env does. It may be empty.
	Env string
	// KeepSuccessfulLogs is how long the logs, reports and history entries of
	// successful runs stay after their end, KeepOtherLogs the same for all other
	// runs. The file has them once, for all workspaces. Zero keeps them forever.
	KeepSuccessfulLogs time.Duration
	KeepOtherLogs      time.Duration
	// OnFailure is Config.OnFailure, which the file has once, for all workspaces.
	// It runs in AutomationDir, the absolute path of the automation folder, so
	// that it can name a script next to the file.
	OnFailure     []string
	AutomationDir string
}

// ReadConfig reads automation.toml in the folder dir. The error joins every
// problem of the file. When the file has problems but can be parsed, the
// Config is returned with the error and holds the workspaces that have both a
// name and a path, so that a caller can still check those. Such a Config must
// not be used to run tasks.
func ReadConfig(dir string) (*Config, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	top, err := readFile(filepath.Join(dir, ConfigFile))
	if err != nil {
		return nil, err
	}
	top.checkKeys([]string{"version"}, []string{"port", "max_running", "keep_successful_logs", "keep_other_logs", "on_failure", "workspace"})

	config := &Config{Port: defaultPort, MaxRunning: defaultMaxRunning}
	if port, ok := top.integerBetween("port", 1, math.MaxUint16); ok {
		config.Port = port
	}
	if maxRunning, ok := top.integerBetween("max_running", 1, math.MaxInt32); ok {
		config.MaxRunning = maxRunning
	}
	if onFailure, ok := top.table("on_failure", "[on_failure]"); ok {
		onFailure.checkKeys([]string{"command"}, nil)
		config.OnFailure, _ = onFailure.texts("command")
	}
	keepSuccessful, keepOther := readKeepTimes(top)
	config.Workspaces = readWorkspaces(top, dir)
	for i := range config.Workspaces {
		config.Workspaces[i].KeepSuccessfulLogs = keepSuccessful
		config.Workspaces[i].KeepOtherLogs = keepOther
		config.Workspaces[i].OnFailure = config.OnFailure
		config.Workspaces[i].AutomationDir = dir
	}
	return config, top.problems.err()
}

// readKeepTimes returns how long the logs of successful and of other runs stay.
func readKeepTimes(top *table) (successful, other time.Duration) {
	successful, other = defaultKeepSuccessfulLogs, defaultKeepOtherLogs
	if keep, ok := top.duration("keep_successful_logs"); ok {
		successful = keep
	}
	if keep, ok := top.duration("keep_other_logs"); ok {
		other = keep
	}
	return successful, other
}

// readWorkspaces returns the [[workspace]] entries that have a name and a path.
func readWorkspaces(top *table, dir string) []Workspace {
	// An inline list, workspace = [{...}], has another Go type and is refused:
	// one way to write an entry is enough.
	entries, _ := value[[]map[string]any](top, "workspace", "written as [[workspace]]")
	var workspaces []Workspace
	firstWithName := map[string]int{}
	for i, values := range entries {
		number := i + 1
		entry := &table{where: fmt.Sprintf("workspace %d", number), values: values, problems: top.problems}
		name, hasName := entry.text("name")
		if hasName {
			entry.where = fmt.Sprintf("workspace %q", name)
			if first, taken := firstWithName[name]; taken {
				entry.report("workspaces %d and %d have the same name", first, number)
			} else {
				firstWithName[name] = number
			}
		}
		entry.checkKeys([]string{"name", "path"}, []string{"env"})
		path, hasPath := entry.text("path")
		env, _ := entry.text("env")
		// The same characters as in workspace.SourcesFile: metis run refuses
		// such a name, so no task of the workspace could succeed.
		if strings.ContainsAny(env, `/\.'`) {
			entry.report("env %q is not valid, use only <env> of sources.<env>.sql", env)
		}
		if !hasName || !hasPath {
			continue
		}
		path = filepath.FromSlash(path)
		if !filepath.IsAbs(path) {
			path = filepath.Join(dir, path)
		}
		workspaces = append(workspaces, Workspace{Name: name, Path: path, Env: env})
	}
	return workspaces
}
