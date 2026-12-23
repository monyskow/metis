package automation

import (
	"fmt"
	"maps"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/monyskow/metis/internal/workspace"
)

const (
	// TasksFile is the name of the task file in a workspace.
	TasksFile = "tasks.toml"

	// MinEvery is the shortest interval a task may have.
	MinEvery = 5 * time.Second
)

// Task is one [tasks.<name>] table of tasks.toml. Either Every or DailyAt is
// set, never both.
type Task struct {
	Name string
	// Scripts are relative to the workspace, with forward slashes.
	Scripts []string
	Every   time.Duration
	DailyAt *TimeOfDay
	Timeout time.Duration
	// Exclusive is the name shared by tasks that must not run at the same
	// time. It may be empty.
	Exclusive string
	// Retry is nil when a failed task waits for its next planned time.
	Retry *Retry
}

// TimeOfDay is a local time of the server.
type TimeOfDay struct {
	Hour   int
	Minute int
}

// Retry says how a failed task is tried again.
type Retry struct {
	// Count is the number of extra attempts after the first failure.
	Count int
	// Delay is the wait before the first retry. It doubles before each next
	// one, but never above MaxDelay.
	Delay    time.Duration
	MaxDelay time.Duration
}

// ReadTasks reads tasks.toml of the workspace and returns its tasks sorted by
// name. The error joins every problem of the file; there are no tasks then.
func ReadTasks(ws *workspace.Workspace) ([]Task, error) {
	top, err := readFile(filepath.Join(ws.Root, TasksFile))
	if err != nil {
		return nil, err
	}
	// A file without tasks is valid: a missing [tasks] would otherwise make
	// it impossible to remove the last task.
	top.checkKeys([]string{"version"}, []string{"tasks"})

	var tasks []Task
	if taskTables, ok := top.table("tasks", "tasks"); ok {
		for _, name := range slices.Sorted(maps.Keys(taskTables.values)) {
			if entry, ok := taskTables.table(name, fmt.Sprintf("task %q", name)); ok {
				tasks = append(tasks, readTask(entry, name, ws))
			}
		}
	}
	if err := top.problems.err(); err != nil {
		return nil, err
	}
	return tasks, nil
}

func readTask(entry *table, name string, ws *workspace.Workspace) Task {
	entry.checkKeys([]string{"scripts", "timeout"}, []string{"every", "daily_at", "exclusive", "retry"})
	task := Task{Name: name, Scripts: readScripts(entry, ws)}
	readSchedule(entry, &task)
	task.Timeout, _ = entry.duration("timeout")
	task.Exclusive, _ = entry.text("exclusive")
	if retry, ok := entry.table("retry", entry.where+": retry"); ok {
		task.Retry = readRetry(retry)
	}
	return task
}

// readScripts checks each script by itself, so that every bad one is reported.
func readScripts(entry *table, ws *workspace.Workspace) []string {
	paths, _ := entry.texts("scripts")
	var scripts []string
	for _, path := range paths {
		found, err := ws.Scripts([]string{path})
		if err != nil {
			entry.report("%w", err)
			continue
		}
		// metis run refuses such a path, so the task could never succeed.
		if strings.Contains(found[0].Path, "'") {
			entry.report("script path %s contains a quote", path)
			continue
		}
		scripts = append(scripts, found[0].Path)
	}
	return scripts
}

// readSchedule sets Every or DailyAt.
func readSchedule(entry *table, task *Task) {
	_, hasEvery := entry.values["every"]
	_, hasDailyAt := entry.values["daily_at"]
	if hasEvery && hasDailyAt {
		entry.report("every and daily_at are both set, only one is allowed")
	}
	if !hasEvery && !hasDailyAt {
		entry.report("every or daily_at is missing")
	}
	if every, ok := entry.duration("every"); ok {
		if every < MinEvery {
			entry.report("every is %s, the shortest interval is %s", every, MinEvery)
		}
		task.Every = every
	}
	task.DailyAt = readTimeOfDay(entry, "daily_at")
}

// readTimeOfDay returns nil when the key is missing or wrong.
func readTimeOfDay(entry *table, key string) *TimeOfDay {
	const layout = "15:04"
	const wanted = `a time from "00:00" to "23:59"`
	text, ok := value[string](entry, key, wanted)
	if !ok {
		return nil
	}
	parsed, err := time.Parse(layout, text)
	// time.Parse also takes a one-digit hour such as "4:00".
	if err != nil || len(text) != len(layout) {
		entry.report("%s is %q, it must be %s", key, text, wanted)
		return nil
	}
	return &TimeOfDay{Hour: parsed.Hour(), Minute: parsed.Minute()}
}

func readRetry(entry *table) *Retry {
	entry.checkKeys([]string{"count", "delay", "max_delay"}, nil)
	retry := &Retry{}
	retry.Count, _ = entry.integerBetween("count", 1, math.MaxInt32)
	retry.Delay, _ = entry.duration("delay")
	retry.MaxDelay, _ = entry.duration("max_delay")
	return retry
}
