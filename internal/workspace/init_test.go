package workspace

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestInit(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "new", "ws") // parent does not exist yet
	created, err := Init(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"scripts", "data/raw", "data/stage", "data/mart", "logs"} {
		if st, err := os.Stat(filepath.Join(dir, filepath.FromSlash(d))); err != nil || !st.IsDir() {
			t.Errorf("dir %s missing: %v", d, err)
		}
	}
	for _, f := range []string{"sources.sql", "scripts/10_example.sql", ".gitignore"} {
		b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(f)))
		if err != nil || len(b) == 0 {
			t.Errorf("file %s missing or empty: %v", f, err)
		}
	}
	for _, want := range []string{"scripts/", "data/raw/", "sources.sql", "scripts/10_example.sql", ".gitignore"} {
		found := false
		for _, c := range created {
			found = found || c == want
		}
		if !found {
			t.Errorf("created %v does not list %q", created, want)
		}
	}

	// A local or test SQL Server usually has a self-signed certificate,
	// which the secret example must accept (#151).
	sources, err := os.ReadFile(filepath.Join(dir, "sources.sql"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"-- TRUST_SERVER_CERTIFICATE true accepts a self-signed server certificate:\n",
		"-- CREATE SECRET erp_secret (TYPE mssql, HOST 'host', PORT 1433,\n" +
			"--     DATABASE 'erp', USER getenv('ERP_USER'), PASSWORD getenv('ERP_PASS'),\n" +
			"--     TRUST_SERVER_CERTIFICATE true);\n",
	} {
		if !strings.Contains(string(sources), want) {
			t.Errorf("sources.sql has no %q:\n%s", want, sources)
		}
	}

	// The generated layout is a valid workspace with a runnable example.
	ws, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	scripts, err := ws.Scripts(nil)
	if err != nil || len(scripts) != 1 || scripts[0].Stage != 10 {
		t.Errorf("scripts = %+v, err = %v", scripts, err)
	}
	gi, _ := os.ReadFile(filepath.Join(dir, ".gitignore"))
	if !strings.Contains(string(gi), "sources*.sql") {
		t.Errorf(".gitignore should ignore sources files:\n%s", gi)
	}
	if !strings.Contains(string(gi), "\nsecrets.json*\n") {
		t.Errorf(".gitignore should ignore secrets.json:\n%s", gi)
	}
}

func TestInitIdempotent(t *testing.T) {
	dir := t.TempDir()
	if _, err := Init(dir); err != nil {
		t.Fatal(err)
	}
	created, err := Init(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(created) != 0 {
		t.Errorf("second Init created %v", created)
	}
}

func TestInitKeepsExistingFiles(t *testing.T) {
	dir := t.TempDir()
	custom := map[string]string{
		"sources.sql":            "-- mine\nATTACH 'secret';\n",
		"scripts/10_example.sql": "SELECT 42;\n",
		".gitignore":             "custom\n",
	}
	if err := os.MkdirAll(filepath.Join(dir, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	for n, c := range custom {
		if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(n)), []byte(c), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	created, err := Init(dir)
	if err != nil {
		t.Fatal(err)
	}
	for n, want := range custom {
		got, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(n)))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Errorf("%s overwritten: %q", n, got)
		}
	}
	want := []string{"data/raw/", "data/stage/", "data/mart/", "logs/"}
	if !reflect.DeepEqual(created, want) {
		t.Errorf("created = %v, want %v", created, want)
	}
}

func TestInitFileInTheWay(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "scripts"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// "scripts" exists as a file: Init skips creating the dir, then fails
	// writing scripts/10_example.sql.
	if _, err := Init(dir); err == nil {
		t.Error("want error when scripts is a regular file")
	}
}
