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

	wantExt := "SET extension_directory = " + Quote(filepath.ToSlash(filepath.Join(home, "extensions"))) + ";"
	for _, want := range []string{
		wantExt,
		"SET autoinstall_known_extensions = false;",
		"SET autoload_known_extensions = true;",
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
	got := e.ExtensionPath("v1.5.6", "osx_arm64", "mssql")
	want := filepath.Join("x", "extensions", "v1.5.6", "osx_arm64", "mssql.duckdb_extension")
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
