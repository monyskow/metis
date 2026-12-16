package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/monyskow/metis/internal/engine"
)

// Bad arguments exit 2 before metis looks for DuckDB or the network: the
// tool folder here is empty.
func TestExtAddArgs(t *testing.T) {
	t.Setenv(engine.HomeEnv, t.TempDir())
	dir := t.TempDir()
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"ext"}, "Usage: metis ext add"},
		{[]string{"ext", "list"}, "Usage: metis ext add"},
		{[]string{"ext", "add", "-w", dir}, "Usage: metis ext add"},
		{[]string{"ext", "add", "-w", dir, "fts", "h3"}, "Usage: metis ext add"},
		{[]string{"ext", "add", "-w", dir, "fts;"}, `bad extension name "fts;"`},
		{[]string{"ext", "add", "-w", dir, "excel"}, "metis ships excel already, LOAD excel works without ext add"},
		{[]string{"ext", "add", "-w", dir, "httpserver"}, "metis ships httpserver already, LOAD httpserver FROM query_farm works"},
		{[]string{"ext", "add", "-w", filepath.Join(dir, "missing"), "fts"}, "missing"},
	} {
		var stdout, stderr strings.Builder
		code := run(context.Background(), tc.args, &stdout, &stderr)
		if code != exitUsage || !strings.Contains(stderr.String(), tc.want) {
			t.Errorf("%v: exit %d, stderr %q; want %d with %q", tc.args, code, stderr.String(), exitUsage, tc.want)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "extensions")); !os.IsNotExist(err) {
		t.Errorf("extensions/ created: %v", err)
	}
}

// metis ext add never writes into the tool folder.
func TestExtAddToolFolder(t *testing.T) {
	eng := realEngine(t)
	t.Setenv(engine.HomeEnv, eng.Home)
	var stdout, stderr strings.Builder
	code := run(context.Background(), []string{"ext", "add", "-w", eng.Home, "fts"}, &stdout, &stderr)
	if code != exitUsage || !strings.Contains(stderr.String(), "is the metis folder") {
		t.Errorf("exit %d, stderr %q; want %d", code, stderr.String(), exitUsage)
	}
}

// extAdd runs metis ext add for name in dir and skips the test when the
// download fails for lack of network.
func extAdd(t *testing.T, dir, name string) (int, string) {
	t.Helper()
	var stdout, stderr strings.Builder
	code := run(context.Background(), []string{"ext", "add", name, "-w", dir}, &stdout, &stderr)
	if strings.Contains(stderr.String(), "check the network connection") {
		t.Skipf("no network: %s", &stderr)
	}
	return code, stdout.String() + stderr.String()
}

// After metis ext add, a core extension (fts) and a community one built
// on the C API (h3) load offline in metis run, with the run settings, and
// doctor lists them as ok. An unknown name is a bad argument.
func TestRealExtAdd(t *testing.T) {
	eng := realEngine(t)
	t.Setenv(engine.HomeEnv, eng.Home)
	ctx := context.Background()
	ver, err := eng.Version(ctx)
	if err != nil {
		t.Fatal(err)
	}
	plat, err := eng.Platform(ctx)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for name, repo := range map[string]string{"fts": "core", "h3": "community"} {
		code, out := extAdd(t, dir, name)
		file := filepath.Join(dir, "extensions", ver, plat, name+".duckdb_extension")
		if code != exitOK || !strings.Contains(out, "from "+repo+": "+file) {
			t.Fatalf("ext add %s: exit %d\n%s", name, code, out)
		}
	}
	code, out := extAdd(t, dir, "no_such_extension_metis")
	if code != exitUsage || !strings.Contains(out, `"no_such_extension_metis" for DuckDB `+ver+" on "+plat) {
		t.Errorf("unknown name: exit %d\n%s", code, out)
	}

	script := "LOAD fts;\nLOAD h3;\n" +
		"COPY (SELECT stem('running', 'porter') AS s, h3_latlng_to_cell(52.2, 21.0, 5) AS c) TO 'data/raw/out.csv';\n"
	writeScript(t, dir, "10_a.sql", script)
	var stdout, stderr strings.Builder
	if code := run(ctx, []string{"run", "-w", dir}, &stdout, &stderr); code != exitOK {
		t.Fatalf("run: exit %d\n%s%s", code, &stdout, &stderr)
	}
	csv, err := os.ReadFile(filepath.Join(dir, "data", "raw", "out.csv"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(csv), "run,") {
		t.Errorf("out.csv %q", csv)
	}

	stdout.Reset()
	run(ctx, []string{"doctor", "-w", dir}, &stdout, &stderr)
	for _, name := range []string{"fts", "h3"} {
		wantLine(t, stdout.String(), ver+"/"+plat+"/"+name+".duckdb_extension ok\n")
	}
}

func writeScript(t *testing.T, dir, name, sql string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "scripts", name), []byte(sql), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A name that could leave the extensions folder (a path, a dot-dot, an
// absolute path, a space, a NUL, empty) exits 2 before anything is
// created in the workspace or beside it.
func TestExtAddRejectsPathNames(t *testing.T) {
	t.Setenv(engine.HomeEnv, t.TempDir())
	parent := t.TempDir()
	dir := filepath.Join(parent, "ws")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"../x", "..", ".", "a/b", `a\b`, "/etc/passwd", "", " fts", "fts\x00", "fts.duckdb_extension", "f-ts", "é"} {
		var stdout, stderr strings.Builder
		code := run(context.Background(), []string{"ext", "add", "-w", dir, "--", name}, &stdout, &stderr)
		if code != exitUsage || !strings.Contains(stderr.String(), "bad extension name") {
			t.Errorf("%q: exit %d, stderr %q; want %d, bad extension name", name, code, stderr.String(), exitUsage)
		}
	}
	for _, d := range []string{parent, dir} {
		entries, err := os.ReadDir(d)
		if err != nil {
			t.Fatal(err)
		}
		if d == parent && len(entries) != 1 || d == dir && len(entries) != 0 {
			t.Errorf("%s holds %d entries after rejected names", d, len(entries))
		}
	}
}

// A shipped name in any case is refused: DuckDB matches names without case.
func TestExtAddShippedNamesAnyCase(t *testing.T) {
	t.Setenv(engine.HomeEnv, t.TempDir())
	dir := t.TempDir()
	for name, want := range map[string]string{
		"EXCEL":      "metis ships excel already",
		"HttpServer": "metis ships httpserver already, LOAD httpserver FROM query_farm",
		"Mssql":      "metis ships mssql already",
	} {
		var stdout, stderr strings.Builder
		code := run(context.Background(), []string{"ext", "add", "-w", dir, name}, &stdout, &stderr)
		if code != exitUsage || !strings.Contains(stderr.String(), want) {
			t.Errorf("%s: exit %d, stderr %q; want %d with %q", name, code, stderr.String(), exitUsage, want)
		}
	}
}
