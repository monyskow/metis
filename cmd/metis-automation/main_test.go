package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const validTasks = `version = 1

[tasks.load]
scripts = ["scripts/10_load.sql"]
every = "15s"
timeout = "60s"
`

// newAutomation makes an automation folder with automation.toml and one
// workspace folder per entry of tasks (folder name to tasks.toml content).
func newAutomation(t *testing.T, config string, tasks map[string]string) string {
	t.Helper()
	dir := t.TempDir()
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
	for _, args := range [][]string{nil, {"chekc"}, {"check", "-nope"}, {"check", "folder"}} {
		var stdout, stderr bytes.Buffer
		if code := run(args, &stdout, &stderr); code != exitUsage || stderr.Len() == 0 {
			t.Errorf("run(%q) = %d, stderr %q, want %d and a message", args, code, stderr.String(), exitUsage)
		}
	}
}
