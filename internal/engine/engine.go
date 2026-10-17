// Package engine locates the bundled DuckDB CLI and builds the commands that
// run it with offline extension settings.
package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// HomeEnv overrides the tool folder. Used in development and tests, where the
// metis binary does not sit next to bin/duckdb.
const HomeEnv = "METIS_HOME"

// Extensions is the set every distribution ships. A folder that lacks one
// (hand-built, or for an unsupported platform such as osx_amd64, #18) reports
// it as missing.
var Extensions = []string{
	"mssql",
	"httpserver",
	"sqlite_scanner",
	"postgres_scanner",
	"mysql_scanner",
	"excel",
}

// Engine is a DuckDB CLI inside a metis distribution folder.
type Engine struct {
	Home   string // distribution root
	Bin    string // bin/duckdb
	ExtDir string // extensions/, the extension_directory root
}

// Locate finds the distribution folder: METIS_HOME if set, otherwise the
// folder holding the running executable.
func Locate() (*Engine, error) {
	home := os.Getenv(HomeEnv)
	if home == "" {
		exe, err := os.Executable()
		if err != nil {
			return nil, err
		}
		if exe, err = filepath.EvalSymlinks(exe); err != nil {
			return nil, err
		}
		home = filepath.Dir(exe)
	}
	return New(home)
}

// New returns the engine in home. The extension directory must be absolute:
// macOS refuses to dlopen extensions through a relative path.
func New(home string) (*Engine, error) {
	home, err := filepath.Abs(home)
	if err != nil {
		return nil, err
	}
	e := &Engine{
		Home:   home,
		Bin:    filepath.Join(home, "bin", "duckdb"+exeSuffix()),
		ExtDir: filepath.Join(home, "extensions"),
	}
	if _, err := os.Stat(e.Bin); err != nil {
		return e, fmt.Errorf("duckdb not found at %s (set %s to the metis folder)", e.Bin, HomeEnv)
	}
	return e, nil
}

func exeSuffix() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

// Preamble is the SQL every metis-started process runs first. It keeps DuckDB
// from downloading anything and points spilling at the workspace.
func (e *Engine) Preamble(tempDir string) string {
	return fmt.Sprintf(`SET extension_directory = %s;
SET autoinstall_known_extensions = false;
SET autoload_known_extensions = true;
SET temp_directory = %s;
`, Quote(filepath.ToSlash(e.ExtDir)), Quote(filepath.ToSlash(tempDir)))
}

// Command returns duckdb in batch mode with -bail, run in dir. -init points at
// the null device so ~/.duckdbrc is never read.
func (e *Engine) Command(ctx context.Context, dir string, args ...string) *exec.Cmd {
	base := []string{"-bail", "-batch", "-init", os.DevNull}
	cmd := exec.CommandContext(ctx, e.Bin, append(base, args...)...)
	cmd.Dir = dir
	cmd.WaitDelay = 5 * time.Second
	prepare(cmd)
	return cmd
}

// Start starts cmd, a command from Command, and ties it to metis: on
// Windows a process metis started does not end when metis does, so it goes
// into a job object that dies with metis. Elsewhere it is cmd.Start.
func Start(cmd *exec.Cmd) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	tie(cmd.Process)
	return nil
}

// Run is Start followed by Wait.
func Run(cmd *exec.Cmd) error {
	if err := Start(cmd); err != nil {
		return err
	}
	return cmd.Wait()
}

// Version returns the DuckDB version tag, for example "v1.5.6".
func (e *Engine) Version(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, e.Bin, "-version").Output()
	if err != nil {
		return "", fmt.Errorf("duckdb -version: %w", err)
	}
	f := strings.Fields(string(out))
	if len(f) == 0 {
		return "", errors.New("duckdb -version: empty output")
	}
	return f[0], nil
}

// Platform returns DuckDB's platform name, for example "osx_arm64".
func (e *Engine) Platform(ctx context.Context) (string, error) {
	out, err := e.query(ctx, "SELECT platform FROM pragma_platform();")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// ExtensionPath is where DuckDB looks for name with the given version and
// platform under extension_directory.
func (e *Engine) ExtensionPath(version, platform, name string) string {
	return filepath.Join(e.ExtDir, version, platform, name+".duckdb_extension")
}

// LoadExtension loads one extension with the offline settings and returns
// DuckDB's error text on failure.
func (e *Engine) LoadExtension(ctx context.Context, name string) error {
	_, err := e.query(ctx, "LOAD "+name+";")
	return err
}

// query runs sql after the preamble in a scratch in-memory database and
// returns the single-column output in list mode without a header.
func (e *Engine) query(ctx context.Context, sql string) (string, error) {
	cmd := e.Command(ctx, "", "-list", "-noheader")
	cmd.Stdin = strings.NewReader(e.Preamble(os.TempDir()) + sql + "\n")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String() + stdout.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", errors.New(msg)
	}
	return stdout.String(), nil
}

// Quote returns s as a SQL string literal.
func Quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}
