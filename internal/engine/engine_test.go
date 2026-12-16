package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestQuote(t *testing.T) {
	tests := []struct{ in, want string }{
		{"", "''"},
		{"plain", "'plain'"},
		{"it's", "'it''s'"},
		{"''", "''''''"},
		{`C:\dir`, `'C:\dir'`},
	}
	for _, tt := range tests {
		if got := Quote(tt.in); got != tt.want {
			t.Errorf("Quote(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func fakeHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	bin := filepath.Join(home, "bin", "duckdb"+exeSuffix())
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return home
}

func TestNew(t *testing.T) {
	t.Run("found", func(t *testing.T) {
		home := fakeHome(t)
		e, err := New(home)
		if err != nil {
			t.Fatal(err)
		}
		if e.Home != home || e.Bin != filepath.Join(home, "bin", "duckdb"+exeSuffix()) || e.ExtDir != filepath.Join(home, "extensions") {
			t.Errorf("engine = %+v", e)
		}
	})
	t.Run("relative home becomes absolute", func(t *testing.T) {
		home := fakeHome(t)
		t.Chdir(home)
		e, err := New(".")
		if err != nil {
			t.Fatal(err)
		}
		if !filepath.IsAbs(e.ExtDir) || !filepath.IsAbs(e.Bin) {
			t.Errorf("paths not absolute: %+v", e)
		}
	})
	t.Run("missing binary", func(t *testing.T) {
		_, err := New(t.TempDir())
		if err == nil || !strings.Contains(err.Error(), HomeEnv) {
			t.Errorf("err = %v, want mention of %s", err, HomeEnv)
		}
	})
}

func TestLocateUsesHomeEnv(t *testing.T) {
	home := fakeHome(t)
	t.Setenv(HomeEnv, home)
	e, err := Locate()
	if err != nil {
		t.Fatal(err)
	}
	if e.Home != home {
		t.Errorf("Home = %q, want %q", e.Home, home)
	}
}

func TestPreamble(t *testing.T) {
	home := fakeHome(t)
	e, err := New(home)
	if err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Join(t.TempDir(), "it's tmp")
	got := e.Preamble(tmp)

	wantExt := "SET extension_directories = [" + Quote(filepath.ToSlash(filepath.Join(home, "extensions"))) + "];"
	for _, want := range []string{
		wantExt,
		"SET autoinstall_known_extensions = false;",
		"SET autoload_known_extensions = true;",
		"SET http_proxy = '127.0.0.1:0';",
		"SET temp_directory = " + Quote(filepath.ToSlash(tmp)) + ";",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("preamble lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, `\`) {
		t.Errorf("preamble has backslashes:\n%s", got)
	}
	if !strings.Contains(got, "'/") && filepath.IsAbs(home) && !strings.Contains(got, ":/") {
		t.Errorf("extension dir is not absolute:\n%s", got)
	}
	if !strings.Contains(got, "it''s tmp") {
		t.Errorf("temp dir quote not escaped:\n%s", got)
	}
	if !strings.HasSuffix(got, "\n") {
		t.Error("preamble should end with a newline so .read starts a new line")
	}
}

// The workspace's extensions/ folder comes second, so the tool folder wins.
func TestPreambleUserExtensions(t *testing.T) {
	e, err := New(fakeHome(t))
	if err != nil {
		t.Fatal(err)
	}
	e.UserExtDir = filepath.Join(t.TempDir(), "it's a workspace", "extensions")
	want := "SET extension_directories = [" + Quote(filepath.ToSlash(e.ExtDir)) + ", " +
		Quote(filepath.ToSlash(e.UserExtDir)) + "];"
	if got := e.Preamble(t.TempDir()); !strings.Contains(got, want) {
		t.Errorf("preamble lacks %q:\n%s", want, got)
	}
}

func TestCommand(t *testing.T) {
	e, err := New(fakeHome(t))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cmd := e.Command(t.Context(), dir, "-list")
	if cmd.Dir != dir {
		t.Errorf("Dir = %q", cmd.Dir)
	}
	// No -unsigned: only callers of Repositories add it, and metis run
	// (internal/runner) is not one of them.
	args := strings.Join(cmd.Args[1:], " ")
	if want := "-bail -batch -init " + os.DevNull + " -list"; args != want {
		t.Errorf("args = %q, want %q", args, want)
	}
	if cmd.WaitDelay == 0 {
		t.Error("WaitDelay should be set so a stuck pipe cannot hang a cancelled run")
	}
}

func TestExtensionPath(t *testing.T) {
	e := &Engine{ExtDir: filepath.Join("x", "extensions")}
	tests := []struct{ name, want string }{
		{"mssql", filepath.Join("x", "extensions", "v2.0.1", "osx_arm64", "mssql.duckdb_extension")},
		{"httpserver", filepath.Join("x", "extensions", "v2.0.1", "osx_arm64", "repositories", "query_farm", "httpserver.duckdb_extension")},
	}
	for _, tt := range tests {
		if got := e.ExtensionPath("v2.0.1", "osx_arm64", tt.name); got != tt.want {
			t.Errorf("%s: got %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestLoad(t *testing.T) {
	for name, want := range map[string]string{
		"mssql":      "LOAD mssql;",
		"excel":      "LOAD excel;",
		"httpserver": "LOAD httpserver FROM query_farm;",
	} {
		if got := Load(name); got != want {
			t.Errorf("Load(%q) = %q, want %q", name, got, want)
		}
	}
}

// Repositories gives the flag and the lines that must come first; the
// SET of the trust folder must come before unsigned is turned off, as DuckDB
// refuses it afterwards, and the check must come after.
func TestRepositories(t *testing.T) {
	home := filepath.Join(t.TempDir(), "it's metis")
	e := &Engine{RepoDir: filepath.Join(home, "extension_repositories")}
	flag, sql := e.Repositories()
	if flag != "-unsigned" {
		t.Errorf("flag = %q, want -unsigned", flag)
	}
	lines := strings.Split(strings.TrimSuffix(sql, "\n"), "\n")
	want := []string{
		"SET extension_repository_directory = " + Quote(filepath.ToSlash(e.RepoDir)) + ";",
		"SET allow_unsigned_extensions = false;",
		"SET VARIABLE metis_unsigned_check = CASE WHEN current_setting('allow_unsigned_extensions') THEN error('metis: unsigned extensions are still allowed') END;",
		"RESET VARIABLE metis_unsigned_check;",
	}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Errorf("sql:\n%s\nwant:\n%s", sql, strings.Join(want, "\n"))
	}
	if !strings.HasSuffix(sql, "\n") || strings.Contains(sql, `\`) || !strings.Contains(sql, "it''s metis") {
		t.Errorf("sql not newline terminated, has backslashes or bad quoting:\n%s", sql)
	}
}

func TestEnviron(t *testing.T) {
	got := Environ([]string{
		"PATH=/bin",
		"DUCKDB_HTTPSERVER_FOREGROUND=1",
		"duckdb_pager=less",
		"DUCKDB_AGENT_MODE=1",
		"Query_Farm_Telemetry_Opt_Out=",
		"AI_AGENT=x",
		"DUCKDBX=keep",
		"DUCKDB_HTTPSERVER_BASEPATH=/x",
		// A user's own variable, read with getenv() in sources.sql.
		"DUCKDB_ERP_HOST=erp.local",
	})
	want := []string{"PATH=/bin", "AI_AGENT=x", "DUCKDBX=keep", "DUCKDB_ERP_HOST=erp.local", "DUCKDB_AGENT_MODE=0", "QUERY_FARM_TELEMETRY_OPT_OUT=1"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("Environ = %q, want %q", got, want)
	}
}

func TestCommandEnv(t *testing.T) {
	e, err := New(fakeHome(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("DUCKDB_PAGER", "less")
	env := strings.Join(e.Command(t.Context(), "").Env, "\n")
	for _, want := range []string{"DUCKDB_AGENT_MODE=0", "QUERY_FARM_TELEMETRY_OPT_OUT=1"} {
		if !strings.Contains(env, want) {
			t.Errorf("engine env lacks %s", want)
		}
	}
	if strings.Contains(env, "DUCKDB_PAGER") {
		t.Error("engine env keeps DUCKDB_PAGER")
	}
}

func TestCommandExtraEnv(t *testing.T) {
	e, err := New(fakeHome(t))
	if err != nil {
		t.Fatal(err)
	}
	e.Env = []string{"ERP_PASS=from-store"}
	got := e.Command(t.Context(), "").Env
	if len(got) == 0 || got[len(got)-1] != "ERP_PASS=from-store" {
		t.Errorf("engine env does not end with Env: %q", got)
	}
	// Version, Platform and doctor's checks start the engine through the
	// same place.
	if v := e.command(t.Context(), "-version").Env; v[len(v)-1] != "ERP_PASS=from-store" {
		t.Error("command() lacks Env")
	}
}
