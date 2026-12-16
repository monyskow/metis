package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/monyskow/metis/internal/engine"
	"github.com/monyskow/metis/internal/runner"
)

func newRunFlags() (*flag.FlagSet, *string, *bool) {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	env := fs.String("env", "", "")
	v := fs.Bool("v", false, "")
	return fs, env, v
}

func TestParseInterspersed(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		wantPos []string
		wantEnv string
		wantV   bool
		wantErr bool
	}{
		{name: "empty", args: nil},
		{name: "positionals only", args: []string{"a.sql", "b.sql"}, wantPos: []string{"a.sql", "b.sql"}},
		{name: "flags first", args: []string{"-env", "prod", "a.sql"}, wantPos: []string{"a.sql"}, wantEnv: "prod"},
		{name: "flag after positional", args: []string{"a.sql", "-env", "prod"}, wantPos: []string{"a.sql"}, wantEnv: "prod"},
		{name: "flag between positionals", args: []string{"a.sql", "-env=prod", "b.sql"}, wantPos: []string{"a.sql", "b.sql"}, wantEnv: "prod"},
		{name: "bool flag then positional", args: []string{"-v", "a.sql"}, wantPos: []string{"a.sql"}, wantV: true},
		{name: "double dash", args: []string{"a.sql", "--", "-env", "x"}, wantPos: []string{"a.sql", "-env", "x"}},
		{name: "double dash after flag", args: []string{"-env", "prod", "--", "-weird.sql"}, wantPos: []string{"-weird.sql"}, wantEnv: "prod"},
		{name: "single dash is positional", args: []string{"-", "a.sql"}, wantPos: []string{"-", "a.sql"}},
		{name: "unknown flag", args: []string{"a.sql", "-nope"}, wantErr: true},
		{name: "missing flag value", args: []string{"a.sql", "-env"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fs, env, v := newRunFlags()
			pos, err := parseInterspersed(fs, tt.args)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if !reflect.DeepEqual(pos, tt.wantPos) {
				t.Errorf("pos = %#v, want %#v", pos, tt.wantPos)
			}
			if *env != tt.wantEnv || *v != tt.wantV {
				t.Errorf("env = %q, v = %v", *env, *v)
			}
		})
	}
}

func TestParseStages(t *testing.T) {
	tests := []struct {
		in      string
		want    []int
		wantErr bool
	}{
		{in: "", want: nil},
		{in: "10", want: []int{10}},
		{in: "5,10,100", want: []int{5, 10, 100}},
		{in: " 5 , 10 ", want: []int{5, 10}},
		{in: "10,x", wantErr: true},
		{in: "10,", wantErr: true},
		{in: "1.5", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, err := parseStages(tt.in)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRun(t *testing.T) {
	notWS := t.TempDir()
	tests := []struct {
		name       string
		args       []string
		wantCode   int
		wantStdout string
		wantStderr string
	}{
		{name: "unknown command", args: []string{"frobnicate"}, wantCode: exitUsage, wantStderr: `unknown command "frobnicate"`},
		{name: "typo of a command", args: []string{"rnu"}, wantCode: exitUsage, wantStderr: `unknown command "rnu"`},
		{name: "flag first is serve", args: []string{"-port", "70000"}, wantCode: exitUsage, wantStderr: "bad -port 70000"},
		{name: "flag first is serve, help", args: []string{"-no-open", "-h"}, wantCode: exitOK, wantStderr: "Usage: metis [serve]"},
		{name: "help", args: []string{"help"}, wantCode: exitOK, wantStdout: "Usage:"},
		{name: "dash h", args: []string{"-h"}, wantCode: exitOK, wantStdout: "metis run"},
		{name: "init without dir", args: []string{"init"}, wantCode: exitUsage, wantStderr: "Usage: metis init"},
		{name: "run bad stage filter", args: []string{"run", "-w", notWS, "-stage-filter", "x"}, wantCode: exitUsage, wantStderr: "bad -stage-filter"},
		{name: "run bad flag", args: []string{"run", "-nope"}, wantCode: exitUsage},
		{name: "run without scripts", args: []string{"run", "-w", notWS}, wantCode: exitUsage, wantStderr: "no scripts"},
		{name: "run workspace missing", args: []string{"run", "-w", filepath.Join(notWS, "nope")}, wantCode: exitUsage, wantStderr: "does not exist"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(context.Background(), tt.args, &stdout, &stderr)
			if code != tt.wantCode {
				t.Errorf("code = %d, want %d (stderr: %s)", code, tt.wantCode, &stderr)
			}
			if !strings.Contains(stdout.String(), tt.wantStdout) {
				t.Errorf("stdout = %q, want containing %q", &stdout, tt.wantStdout)
			}
			if !strings.Contains(stderr.String(), tt.wantStderr) {
				t.Errorf("stderr = %q, want containing %q", &stderr, tt.wantStderr)
			}
		})
	}
}

func TestRunInit(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ws")
	var stdout, stderr bytes.Buffer
	if code := run(context.Background(), []string{"init", dir}, &stdout, &stderr); code != exitOK {
		t.Fatalf("code = %d, stderr: %s", code, &stderr)
	}
	if !strings.Contains(stdout.String(), "created sources.sql") {
		t.Errorf("stdout = %q", &stdout)
	}
	if _, err := os.Stat(filepath.Join(dir, "sources.sql")); err != nil {
		t.Error(err)
	}
	stdout.Reset()
	if code := run(context.Background(), []string{"init", dir}, &stdout, &stderr); code != exitOK {
		t.Fatalf("second init code = %d", code)
	}
	if !strings.Contains(stdout.String(), "nothing to create") {
		t.Errorf("stdout = %q", &stdout)
	}
}

// A missing engine is an install problem, so metis run exits 1, not 2.
func TestRunNoEngine(t *testing.T) {
	t.Setenv(engine.HomeEnv, t.TempDir())
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"run", "-w", newWorkspace(t)}, &stdout, &stderr)
	if code != exitFailed {
		t.Errorf("code = %d, want %d (stderr: %s)", code, exitFailed, &stderr)
	}
	if !strings.Contains(stderr.String(), "duckdb not found") {
		t.Errorf("stderr = %q", &stderr)
	}
}

// The exit codes are a public contract (docs/architecture.md, "Stable
// interface"): cron jobs and scheduled tasks test them. Changing one breaks
// them.
func TestExitCodeContract(t *testing.T) {
	for name, c := range map[string]struct{ got, want int }{
		"ok":        {exitOK, 0},
		"failed":    {exitFailed, 1},
		"usage":     {exitUsage, 2},
		"cancelled": {exitCancelled, 130},
	} {
		if c.got != c.want {
			t.Errorf("%s = %d, frozen at %d", name, c.got, c.want)
		}
	}
}

func TestWorkspaceExit(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want int
	}{
		{"plain error", errors.New("sources.prod.sql not found"), exitUsage},
		{"missing file", &fs.PathError{Op: "stat", Path: "sources.sql", Err: fs.ErrNotExist}, exitUsage},
		{"permission denied", &fs.PathError{Op: "stat", Path: "sources.sql", Err: fs.ErrPermission}, exitFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := workspaceExit(tt.err); got != tt.want {
				t.Errorf("workspaceExit = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestRunExit(t *testing.T) {
	tests := []struct {
		name string
		rep  *runner.Report
		err  error
		want int
	}{
		{"usage error", nil, fmt.Errorf("wrapped: %w", runner.ErrUsage), exitUsage},
		{"io error before start", nil, errors.New("mkdir logs: not a directory"), exitFailed},
		{"report not written", &runner.Report{Status: runner.StatusOK}, errors.New("write report"), exitFailed},
		{"ok", &runner.Report{Status: runner.StatusOK}, nil, exitOK},
		{"failed", &runner.Report{Status: runner.StatusFailed}, nil, exitFailed},
		{"cancelled", &runner.Report{Status: runner.StatusCancelled}, nil, exitCancelled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := runExit(tt.rep, tt.err); got != tt.want {
				t.Errorf("runExit = %d, want %d", got, tt.want)
			}
		})
	}
}

// Scheduled jobs and pipes read stderr: they must not get the progress line.
func TestProgressOutOnlyOnTerminal(t *testing.T) {
	if got := progressOut(&bytes.Buffer{}); got != nil {
		t.Errorf("progressOut(buffer) = %v, want nil", got)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(); _ = w.Close() }()
	if got := progressOut(w); got != nil {
		t.Errorf("progressOut(pipe) = %v, want nil", got)
	}
	f, err := os.Create(filepath.Join(t.TempDir(), "stderr.txt"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if got := progressOut(f); got != nil {
		t.Errorf("progressOut(file) = %v, want nil", got)
	}
}
