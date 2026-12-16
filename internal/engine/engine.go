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
	"slices"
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

// QueryFarm is the extension repository httpserver comes from on DuckDB 2.x.
// The community repository only has a stub for 2.x that refuses to load.
const QueryFarm = "query_farm"

// repositories maps an extension to the user-provided repository it is
// installed from, under extensions/<ver>/<platform>/repositories/<repo>/.
// The others are core or community extensions, which a plain LOAD finds.
var repositories = map[string]string{"httpserver": QueryFarm}

// Engine is a DuckDB CLI inside a metis distribution folder.
type Engine struct {
	Home    string // distribution root
	Bin     string // bin/duckdb
	ExtDir  string // extensions/, the extension_directories entry
	RepoDir string // extension_repositories/, trust files of user-provided repositories

	// UserExtDir is the workspace's extensions/ folder, the second
	// extension_directories entry, or "" for none. It must be absolute,
	// as ExtDir. DuckDB takes an extension from the first entry that has
	// it, so a file here cannot replace one metis ships, except for a
	// plain LOAD of one shipped from a user-provided repository (see
	// FromRepository). Signature checks apply as for the tool folder.
	// DuckDB neither needs nor creates the folder.
	UserExtDir string

	// Env holds NAME=value entries added to the environment of every
	// process the engine starts, after Environ: the decrypted secrets of
	// the workspace (internal/secret).
	Env []string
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
		Home:    home,
		Bin:     filepath.Join(home, "bin", "duckdb"+exeSuffix()),
		ExtDir:  filepath.Join(home, "extensions"),
		RepoDir: filepath.Join(home, "extension_repositories"),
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
// from downloading anything and points spilling at tempDir: tmp/ in the
// workspace for metis run, a folder under the OS temp folder for serve.
// LOAD looks in the tool folder first, then in UserExtDir when set.
// extension_directories replaces extension_directory, which DuckDB 2
// deprecates with a warning on stdout; DuckDB 1.5 accepts both.
//
// autoinstall_known_extensions = false stops only automatic installs. An
// explicit INSTALL would still download into the tool's extension folder
// (#103), and DuckDB has no setting that blocks INSTALL but keeps LOAD:
// allow_community_extensions = false also refuses the shipped mssql. So
// every download goes through blockedProxy, which nothing can listen on.
// Nothing metis ships uses HTTP: httpfs is not shipped, httpserver only
// listens, and mssql's Azure AD token fetch needs an azure secret, which
// needs the azure extension, also not shipped. SQL can RESET http_proxy
// unless lock_configuration is on (see docs/architecture.md).
func (e *Engine) Preamble(tempDir string) string {
	dirs := Quote(filepath.ToSlash(e.ExtDir))
	if e.UserExtDir != "" {
		dirs += ", " + Quote(filepath.ToSlash(e.UserExtDir))
	}
	return fmt.Sprintf(`SET extension_directories = [%s];
SET autoinstall_known_extensions = false;
SET autoload_known_extensions = true;
SET http_proxy = %s;
SET temp_directory = %s;
`, dirs, Quote(blockedProxy), Quote(filepath.ToSlash(tempDir)))
}

// blockedProxy is the http_proxy of every engine. Port 0 cannot be
// connected to, so a download fails at once with "Could not establish
// connection".
const blockedProxy = "127.0.0.1:0"

// unsignedCheck is the variable the check in Repositories goes through, so
// the check prints no result.
const unsignedCheck = "metis_unsigned_check"

// Repositories returns what an engine needs to load an extension from a
// user-provided repository (httpserver from Query.Farm): a duckdb flag, and
// SQL that must come first on its stdin, before the Preamble.
//
// DuckDB looks for a repository's trust file only in
// extension_repository_directory, which defaults to ~/.duckdb. The CLI has
// no flag or environment variable for it, and SQL may set it only while
// unsigned extensions are allowed. So the engine starts with -unsigned, the
// first line points the setting at the tool folder, the second turns
// unsigned extensions off (DuckDB does not let it go back on), and the third
// stops the engine if they are still on. Nothing loads before these lines:
// the engine starts on an in-memory database, and extensions load only
// after the Preamble. Only the serve engine
// and doctor's httpserver check use this; metis run never does.
func (e *Engine) Repositories() (flag, sql string) {
	return "-unsigned", fmt.Sprintf(`SET extension_repository_directory = %s;
SET allow_unsigned_extensions = false;
SET VARIABLE %s = CASE WHEN current_setting('allow_unsigned_extensions') THEN error('metis: unsigned extensions are still allowed') END;
RESET VARIABLE %s;
`, Quote(filepath.ToSlash(e.RepoDir)), unsignedCheck, unsignedCheck)
}

// Command returns duckdb in batch mode with -bail, run in dir. -init points at
// the null device so ~/.duckdbrc is never read.
func (e *Engine) Command(ctx context.Context, dir string, args ...string) *exec.Cmd {
	base := []string{"-bail", "-batch", "-init", os.DevNull}
	cmd := e.command(ctx, append(base, args...)...)
	cmd.Dir = dir
	cmd.WaitDelay = 5 * time.Second
	return cmd
}

// command is the one place an engine process is made, so every duckdb
// metis starts gets the same process setup (on Windows a hidden console of
// its own) and the same environment: Environ of metis's own, plus Env.
func (e *Engine) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, e.Bin, args...)
	cmd.Env = append(Environ(os.Environ()), e.Env...)
	prepare(cmd)
	return cmd
}

// EngineEnv lists the environment variables the bundled DuckDB 2.0.1 CLI and
// extensions read, which metis takes away from every engine it starts. Any
// other variable, also one named DUCKDB_* by the user for getenv() in
// sources.sql, is passed on. The list comes from the names in the shipped
// binaries (`grep -aoE 'DUCKDB_[A-Z0-9_]+'` on bin/duckdb and every
// extension; the other matches are C type names) and the getenv calls in
// github.com/Query-farm/httpserver at the pinned ref. Check it again when
// the pin or the extension list changes; docs/upgrading.md lists it too.
var EngineEnv = []string{
	// The CLI (agent mode, pager, editor, startup file, history).
	"DUCKDB_AGENT_MODE",
	"DUCKDB_EDITOR",
	"DUCKDB_FILE",
	"DUCKDB_HISTORY",
	"DUCKDB_PAGER",
	// httpserver (URL prefix, logging, blocking httpserve_start, telemetry).
	"DUCKDB_HTTPSERVER_BASEPATH",
	"DUCKDB_HTTPSERVER_DEBUG",
	"DUCKDB_HTTPSERVER_FOREGROUND",
	"DUCKDB_HTTPSERVER_SYSLOG",
	"QUERY_FARM_TELEMETRY_OPT_OUT",
}

// Environ returns env for an engine: without the variables in EngineEnv,
// and with DUCKDB_AGENT_MODE=0, which keeps the DuckDB 2 CLI from switching
// to agent output when it sees AI_AGENT or similar, and from adding agent
// hints to errors, and QUERY_FARM_TELEMETRY_OPT_OUT=1, which keeps
// httpserver from sending its telemetry ping. Names are compared without
// case, as Windows does.
func Environ(env []string) []string {
	out := make([]string, 0, len(env)+2)
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if slices.ContainsFunc(EngineEnv, func(v string) bool { return strings.EqualFold(v, name) }) {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "DUCKDB_AGENT_MODE=0", "QUERY_FARM_TELEMETRY_OPT_OUT=1")
}

// Version returns the DuckDB version tag, for example "v1.5.6".
func (e *Engine) Version(ctx context.Context) (string, error) {
	out, err := e.command(ctx, "-version").Output()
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
// platform under extension_directories. An extension from a user-provided
// repository lives under repositories/<repo>/.
func (e *Engine) ExtensionPath(version, platform, name string) string {
	file := name + ".duckdb_extension"
	if repo, ok := repositories[name]; ok {
		return filepath.Join(e.ExtDir, version, platform, "repositories", repo, file)
	}
	return filepath.Join(e.ExtDir, version, platform, file)
}

// FromRepository reports whether metis ships name from a user-provided
// repository. Such an extension sits under repositories/<repo>/, so a
// plain LOAD of the same name does not look at the shipped file and takes
// one from a later extension_directories entry instead.
func FromRepository(name string) bool {
	_, ok := repositories[name]
	return ok
}

// Load returns the LOAD statement for name. An extension from a
// user-provided repository must name it: a plain LOAD refuses it.
func Load(name string) string {
	if repo, ok := repositories[name]; ok {
		return "LOAD " + name + " FROM " + repo + ";"
	}
	return "LOAD " + name + ";"
}

// LoadExtension loads one extension with the offline settings and returns
// DuckDB's error text on failure. One from a user-provided repository is
// loaded as the serve engine loads it, see Repositories.
func (e *Engine) LoadExtension(ctx context.Context, name string) error {
	var args []string
	first := ""
	if _, ok := repositories[name]; ok {
		flag, sql := e.Repositories()
		args, first = []string{flag}, sql
	}
	_, err := e.run(ctx, args, first+e.Preamble(os.TempDir())+Load(name)+"\n")
	return err
}

// query runs sql after the preamble in a scratch in-memory database and
// returns the single-column output in list mode without a header.
func (e *Engine) query(ctx context.Context, sql string) (string, error) {
	return e.run(ctx, nil, e.Preamble(os.TempDir())+sql+"\n")
}

// run feeds stdin to a scratch in-memory engine started with the extra args
// and returns its output in list mode without a header.
func (e *Engine) run(ctx context.Context, args []string, stdin string) (string, error) {
	cmd := e.Command(ctx, "", append([]string{"-list", "-noheader"}, args...)...)
	cmd.Stdin = strings.NewReader(stdin)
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
