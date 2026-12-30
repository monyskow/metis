package automation

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/monyskow/metis/internal/workspace"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// docExample returns the TOML example under the heading "### `<file>`" of
// docs/automation.md, so the documentation cannot drift from the code.
func docExample(t *testing.T, file string) string {
	t.Helper()
	doc, err := os.ReadFile(filepath.Join("..", "..", "docs", "automation.md"))
	if err != nil {
		t.Fatal(err)
	}
	text := strings.ReplaceAll(string(doc), "\r\n", "\n")
	pattern := regexp.MustCompile("(?s)\n### `" + regexp.QuoteMeta(file) + "`\n+```toml\n(.*?)```")
	match := pattern.FindStringSubmatch(text)
	if match == nil {
		t.Fatalf("docs/automation.md has no TOML example for %s", file)
	}
	return match[1]
}

// newWorkspace makes a workspace with the given tasks.toml and scripts.
func newWorkspace(t *testing.T, tasksFile string, scripts ...string) *workspace.Workspace {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, TasksFile), tasksFile)
	for _, script := range scripts {
		writeFile(t, filepath.Join(dir, filepath.FromSlash(script)), "SELECT 1;\n")
	}
	ws, err := workspace.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return ws
}

// checkErrors compares the lines of err with want. Every line must start with
// the path of the file, which want leaves out.
func checkErrors(t *testing.T, err error, file string, want []string) {
	t.Helper()
	if err == nil {
		t.Fatalf("no error, want %q", want)
	}
	var got []string
	for _, line := range strings.Split(err.Error(), "\n") {
		message, ok := strings.CutPrefix(line, file+": ")
		if !ok {
			t.Errorf("error %q does not start with the file %s", line, file)
		}
		got = append(got, message)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("errors:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestReadConfigDocExample(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, ConfigFile), docExample(t, ConfigFile))
	config, err := ReadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.FromSlash("D:/etl/mal-dashboards")
	if !filepath.IsAbs(path) { // a drive letter means nothing outside Windows
		path = filepath.Join(dir, path)
	}
	notify := []string{"powershell", "-ExecutionPolicy", "Bypass", "-File", "notify.ps1"}
	want := &Config{
		Port:       8080,
		MaxRunning: 2,
		OnFailure:  notify,
		Workspaces: []Workspace{{
			Name: "mal-dashboards", Path: path, Env: "prod",
			KeepSuccessfulLogs: 48 * time.Hour, KeepOtherLogs: 30 * 24 * time.Hour,
			OnFailure: notify, AutomationDir: dir,
		}},
	}
	if !reflect.DeepEqual(config, want) {
		t.Errorf("config = %+v, want %+v", config, want)
	}
}

func TestReadTasksDocExample(t *testing.T) {
	ws := newWorkspace(t, docExample(t, TasksFile),
		"scripts/10_extract.sql", "scripts/20_compute.sql", "scripts/30_publish.sql", "scripts/90_correction.sql")
	tasks, err := ReadTasks(ws)
	if err != nil {
		t.Fatal(err)
	}
	want := []Task{
		{
			Name:      "machine_times",
			Scripts:   []string{"scripts/10_extract.sql", "scripts/20_compute.sql", "scripts/30_publish.sql"},
			Every:     15 * time.Second,
			Timeout:   time.Minute,
			Exclusive: "work.duckdb",
		},
		{
			Name:      "machine_times_correction",
			Scripts:   []string{"scripts/90_correction.sql"},
			DailyAt:   &TimeOfDay{Hour: 4},
			Timeout:   30 * time.Minute,
			Exclusive: "work.duckdb",
			Retry:     &Retry{Count: 3, Delay: 5 * time.Minute, MaxDelay: 15 * time.Minute},
		},
	}
	if !reflect.DeepEqual(tasks, want) {
		t.Errorf("tasks = %+v, want %+v", tasks, want)
	}
}

func TestReadConfigDefaults(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, ConfigFile), "version = 1\n[[workspace]]\nname = \"shop\"\npath = \"../shop\"\n")
	config, err := ReadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := &Config{
		Port:       8080,
		MaxRunning: 2,
		Workspaces: []Workspace{{
			Name: "shop", Path: filepath.Join(filepath.Dir(dir), "shop"),
			KeepSuccessfulLogs: 24 * time.Hour, KeepOtherLogs: 30 * 24 * time.Hour,
			AutomationDir: dir,
		}},
	}
	if !reflect.DeepEqual(config, want) {
		t.Errorf("config = %+v, want %+v", config, want)
	}
}

func TestReadConfigErrors(t *testing.T) {
	const shop = "[[workspace]]\nname = \"shop\"\npath = \"shop\"\n"
	tests := []struct {
		name    string
		content string
		want    []string
	}{
		{"missing version", shop, []string{`missing key "version"`}},
		{"unsupported version", "version = 2\n" + shop, []string{`version 2 is not supported, only 1 is`}},
		{"version as text", "version = \"1\"\n" + shop, []string{`version must be a whole number`}},
		{"unknown key", "version = 1\nmax_runing = 2\n" + shop, []string{`unknown key "max_runing"`}},
		{"unknown key of a workspace", "version = 1\n" + shop + "evn = \"prod\"\n",
			[]string{`workspace "shop": unknown key "evn"`}},
		{"missing keys of a workspace", "version = 1\n[[workspace]]\nname = \"shop\"\n[[workspace]]\npath = \"x\"\n",
			[]string{`workspace "shop": missing key "path"`, `workspace 2: missing key "name"`}},
		{"same name twice", "version = 1\n" + shop + "[[workspace]]\nname = \"shop\"\npath = \"other\"\n",
			[]string{`workspace "shop": workspaces 1 and 2 have the same name`}},
		{"env as a file name", "version = 1\n" + shop + "env = \"sources.prod.sql\"\n",
			[]string{`workspace "shop": env "sources.prod.sql" is not valid, use only <env> of sources.<env>.sql`}},
		{"port out of range", "version = 1\nport = 70000\n" + shop,
			[]string{`port is 70000, it must be from 1 to 65535`}},
		{"keep times", "version = 1\nkeep_successful_logs = \"0s\"\nkeep_other_logs = \"30d\"\n" + shop,
			[]string{
				`keep_successful_logs is "0s", it must be above zero`,
				`keep_other_logs is "30d", it must be a duration such as "15s", "30m" or "1h30m"`,
			}},
		{"no command", "version = 1\n[on_failure]\n" + shop, []string{`[on_failure]: missing key "command"`}},
		{"command as text", "version = 1\n[on_failure]\ncommand = \"notify.ps1\"\n" + shop,
			[]string{`[on_failure]: command must be a list of texts in quotes`}},
		{"single brackets", "version = 1\n[workspace]\nname = \"shop\"\n",
			[]string{`workspace must be written as [[workspace]]`}},
		{"all together", "version = 3\nport = 0\nmax_running = 0\nhost = \"x\"\n[on_failure]\ncommand = []\n[[workspace]]\nname = \"\"\npath = 5\n",
			[]string{
				`version 3 is not supported, only 1 is`,
				`unknown key "host"`,
				`port is 0, it must be from 1 to 65535`,
				`max_running is 0, it must be from 1 to 2147483647`,
				`[on_failure]: command must not be empty`,
				`workspace 1: name must not be empty`,
				`workspace 1: path must be a text in quotes`,
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			file := filepath.Join(dir, ConfigFile)
			writeFile(t, file, tt.content)
			_, err := ReadConfig(dir)
			checkErrors(t, err, file, tt.want)
		})
	}
}

// The workspaces that can be read come back with the error, so that a mistake
// in one entry does not hide the state of the others.
func TestReadConfigKeepsReadableWorkspaces(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, ConfigFile),
		"version = 1\n[[workspace]]\nname = \"broken\"\n[[workspace]]\nname = \"shop\"\npath = \"shop\"\n")
	config, err := ReadConfig(dir)
	if err == nil {
		t.Fatal("no error for the workspace without a path")
	}
	if len(config.Workspaces) != 1 || config.Workspaces[0].Name != "shop" || config.Workspaces[0].Path != filepath.Join(dir, "shop") {
		t.Errorf("workspaces = %+v, want only shop", config.Workspaces)
	}
}

func TestReadTasksErrors(t *testing.T) {
	const script = "scripts/10_a.sql"
	// task returns a file with one task that has these keys besides scripts.
	task := func(keys string) string {
		return "version = 1\n[tasks.load]\nscripts = [\"" + script + "\"]\n" + keys
	}
	tests := []struct {
		name    string
		content string
		want    []string
	}{
		{"missing version", "[tasks]\n", []string{`missing key "version"`}},
		{"unsupported version", "version = 2\n", []string{`version 2 is not supported, only 1 is`}},
		{"unknown top key", "version = 1\n[task.load]\n", []string{`unknown key "task"`}},
		{"unknown key", task("evry = \"15s\"\ntimeout = \"1m\"\n"),
			[]string{`task "load": unknown key "evry"`, `task "load": every or daily_at is missing`}},
		{"missing keys", "version = 1\n[tasks.load]\nevery = \"15s\"\n",
			[]string{`task "load": missing key "scripts"`, `task "load": missing key "timeout"`}},
		{"both schedules", task("every = \"15s\"\ndaily_at = \"04:00\"\ntimeout = \"1m\"\n"),
			[]string{`task "load": every and daily_at are both set, only one is allowed`}},
		{"every below the limit", task("every = \"4.9s\"\ntimeout = \"1m\"\n"),
			[]string{`task "load": every is 4.9s, the shortest interval is 5s`}},
		{"every without a unit", task("every = 15\ntimeout = \"1m\"\n"),
			[]string{`task "load": every must be a duration such as "15s", "30m" or "1h30m"`}},
		{"wrong duration", task("every = \"15s\"\ntimeout = \"1 minute\"\n"),
			[]string{`task "load": timeout is "1 minute", it must be a duration such as "15s", "30m" or "1h30m"`}},
		{"negative duration", task("every = \"15s\"\ntimeout = \"-1m\"\n"),
			[]string{`task "load": timeout is "-1m", it must be above zero`}},
		{"time out of range", task("daily_at = \"24:00\"\ntimeout = \"1m\"\n"),
			[]string{`task "load": daily_at is "24:00", it must be a time from "00:00" to "23:59"`}},
		{"time with one digit", task("daily_at = \"4:00\"\ntimeout = \"1m\"\n"),
			[]string{`task "load": daily_at is "4:00", it must be a time from "00:00" to "23:59"`}},
		{"retry", task("every = \"15s\"\ntimeout = \"1m\"\nretry = { count = 0, delay = \"x\", max = \"1m\" }\n"),
			[]string{
				`task "load": retry: missing key "max_delay"`,
				`task "load": retry: unknown key "max"`,
				`task "load": retry: count is 0, it must be from 1 to 2147483647`,
				`task "load": retry: delay is "x", it must be a duration such as "15s", "30m" or "1h30m"`,
			}},
		{"scripts", "version = 1\n[tasks.load]\nscripts = [\"scripts/10_a.sql\", \"scripts/20_no.sql\", \"../10_out.sql\", \"scripts\"]\nevery = \"15s\"\ntimeout = \"1m\"\n",
			[]string{
				`task "load": script scripts/20_no.sql not found`,
				`task "load": ../10_out.sql is outside the workspace`,
				`task "load": script scripts not found`,
			}},
		{"task that is no table", "version = 1\n[tasks]\nload = 5\n", []string{`tasks: load must be a table`}},
		{"several tasks", "version = 1\n[tasks.b]\nscripts = []\nevery = \"5s\"\ntimeout = \"1m\"\n[tasks.a]\nscripts = [5]\nevery = \"5s\"\n",
			[]string{
				`task "a": missing key "timeout"`,
				`task "a": scripts must be a list of texts in quotes`,
				`task "b": scripts must not be empty`,
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ws := newWorkspace(t, tt.content, script)
			tasks, err := ReadTasks(ws)
			if tasks != nil {
				t.Errorf("tasks = %+v with an error, want none", tasks)
			}
			checkErrors(t, err, filepath.Join(ws.Root, TasksFile), tt.want)
		})
	}
}

// The shortest interval itself is allowed, and a file may have no tasks.
func TestReadTasksLimits(t *testing.T) {
	ws := newWorkspace(t, "version = 1\n[tasks.load]\nscripts = [\"scripts/10_a.sql\"]\nevery = \"5s\"\ntimeout = \"1m\"\n", "scripts/10_a.sql")
	if tasks, err := ReadTasks(ws); err != nil || len(tasks) != 1 || tasks[0].Every != MinEvery {
		t.Errorf("ReadTasks = %+v, %v, want one task every %s", tasks, err, MinEvery)
	}
	if tasks, err := ReadTasks(newWorkspace(t, "version = 1\n")); err != nil || len(tasks) != 0 {
		t.Errorf("ReadTasks of a file without tasks = %+v, %v, want none and no error", tasks, err)
	}
}

func TestReadFileNotTOML(t *testing.T) {
	ws := newWorkspace(t, "version = 1\n[tasks.load]\nevery = 15s\n")
	_, err := ReadTasks(ws)
	if err == nil || !strings.Contains(err.Error(), filepath.Join(ws.Root, TasksFile)) || !strings.Contains(err.Error(), "line 3") {
		t.Errorf("err = %v, want the file and line 3", err)
	}
}
