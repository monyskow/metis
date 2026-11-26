package runner_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/monyskow/metis/internal/engine"
	"github.com/monyskow/metis/internal/runner"
	"github.com/monyskow/metis/internal/workspace"
)

// leakySources are sources.sql files whose failing statement DuckDB quotes,
// with the secret that must not show, and what must show instead.
var leakySources = []struct {
	name, sources, secret string
	want                  []string
}{
	{
		// The case from #71: an unquoted value in CREATE SECRET.
		name: "line",
		sources: "CREATE SECRET pg (TYPE postgres, HOST '127.0.0.1', PORT 1, USER 'admin', PASSWORD 'PW_ok_4242');\n" +
			"CREATE SECRET s1 (\n    TYPE postgres,\n    USER admin, PASSWORD PW-bare-4242,\n    HOST 'localhost'\n);\n",
		secret: "PW",
		want:   []string{"Binder Error: Secret Parameter cannot contain column names", "LINE 3: <sources.sql text hidden>"},
	},
	{
		// The postgres extension repeats the connection string.
		name:    "attach",
		sources: "ATTACH 'host=127.0.0.1 port=1 user=admin password=PW_conn_4242 dbname=x' AS pg (TYPE postgres);\n",
		secret:  "PW_conn_4242",
		want:    []string{`IO Error: Unable to connect to Postgres at "<hidden>"`},
	},
	{
		// So does the mysql extension.
		name:    "attach-mysql",
		sources: "ATTACH 'host=127.0.0.1 port=1 user=admin password=PW_my_4242 database=x' AS my (TYPE mysql);\n",
		secret:  "PW_my_4242",
		want:    []string{`IO Error: Failed to connect to MySQL database with parameters "<hidden>"`},
	},
	{
		name:    "conversion",
		sources: "SELECT 'PW_cast_4242'::INTEGER;\n",
		secret:  "PW_cast_4242",
		want:    []string{"Conversion Error: Could not convert string '<hidden>' to INT32", "LINE 1: <sources.sql text hidden>"},
	},
	{
		// DuckDB prints an E'...' value with its escapes resolved.
		name:    "escape-string",
		sources: `ATTACH E'host=127.0.0.1 port=1 user=admin password=PW_esc\\_4242 dbname=x' AS pg (TYPE postgres);` + "\n",
		secret:  "PW_esc",
		want:    []string{`IO Error: Unable to connect to Postgres at "<hidden>"`},
	},
	{
		// A backslash-escaped quote must not throw off the literals after it.
		name: "after-escape-string",
		sources: `SELECT E'it\'s' AS a;` + "\n" +
			"ATTACH 'host=127.0.0.1 port=1 user=admin password=PW_after_4242 dbname=x' AS pg (TYPE postgres);\n",
		secret: "PW_after_4242",
		want:   []string{`IO Error: Unable to connect to Postgres at "<hidden>"`},
	},
	{
		name:    "dollar",
		sources: "ATTACH $$host=127.0.0.1 port=1 user=admin password=PW_dol_4242 dbname=x$$ AS pg (TYPE postgres);\n",
		secret:  "PW_dol_4242",
		want:    []string{`IO Error: Unable to connect to Postgres at "<hidden>"`},
	},
	{
		name:    "dollar-tag",
		sources: "ATTACH $c$host=127.0.0.1 port=1 user=admin password=PW_tag_4242 dbname=x$c$ AS pg (TYPE postgres);\n",
		secret:  "PW_tag_4242",
		want:    []string{`IO Error: Unable to connect to Postgres at "<hidden>"`},
	},
	{
		// Quotes in comments must not throw off the literals after them.
		name: "comments",
		sources: "-- don't\n/* it's /* nested's */ still' */\n" +
			"ATTACH 'host=127.0.0.1 port=1 user=admin password=PW_cmt_4242 dbname=x' AS pg (TYPE postgres);\n",
		secret: "PW_cmt_4242",
		want:   []string{`IO Error: Unable to connect to Postgres at "<hidden>"`},
	},
}

// TestRealRunSourcesLeavesOutputOnFile: a sources.sql that ends with
// .output or .once pointing at a file must not swallow the end marker, or
// the script's output would stay filtered (and partly in that file).
func TestRealRunSourcesLeavesOutputOnFile(t *testing.T) {
	home := os.Getenv(engine.HomeEnv)
	if home == "" {
		t.Skipf("%s not set", engine.HomeEnv)
	}
	eng, err := engine.New(home)
	if err != nil {
		t.Skipf("no usable engine: %v", err)
	}
	for _, cmd := range []string{".output", ".once"} {
		t.Run(cmd, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			files := map[string]string{
				"sources.sql":      "SELECT 'source_literal' AS s;\n" + cmd + " tmp/side.txt\n",
				"scripts/10_a.sql": "SELECT 'source_literal' AS shown;\nSELECT 'not_a_number'::INTEGER;\n",
			}
			for p, b := range files {
				full := filepath.Join(root, filepath.FromSlash(p))
				if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(full, []byte(b), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			ws, err := workspace.Open(root)
			if err != nil {
				t.Fatal(err)
			}
			rep, err := runner.Run(context.Background(), eng, ws, runner.Options{})
			if err != nil {
				t.Fatal(err)
			}
			log, err := os.ReadFile(filepath.Join(root, rep.Log))
			if err != nil {
				t.Fatal(err)
			}
			// The script's own text and results are shown in full.
			for _, w := range []string{"source_literal", "LINE 1: SELECT 'not_a_number'::INTEGER;", "^^^"} {
				if !strings.Contains(string(log), w) {
					t.Errorf("log lacks %q:\n%s", w, log)
				}
			}
			if strings.Contains(string(log), "metis: hide") {
				t.Errorf("markers in the log:\n%s", log)
			}
			// The stdout end marker went to the engine's stdout, not into
			// the file (where serve's stdout filter would never see it).
			side, _ := os.ReadFile(filepath.Join(root, "tmp", "side.txt"))
			if strings.Contains(string(side), "metis: hide") {
				t.Errorf("marker written to the .output file:\n%s", side)
			}
		})
	}
}

// TestRealRunHidesSourcesText runs the real DuckDB on a broken sources.sql
// and checks the secret is in neither the output, the log nor the report.
func TestRealRunHidesSourcesText(t *testing.T) {
	home := os.Getenv(engine.HomeEnv)
	if home == "" {
		t.Skipf("%s not set", engine.HomeEnv)
	}
	eng, err := engine.New(home)
	if err != nil {
		t.Skipf("no usable engine: %v", err)
	}
	for _, tt := range leakySources {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			files := map[string]string{"sources.sql": tt.sources, "scripts/10_a.sql": "SELECT 1;\n"}
			for p, b := range files {
				full := filepath.Join(root, filepath.FromSlash(p))
				if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(full, []byte(b), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			ws, err := workspace.Open(root)
			if err != nil {
				t.Fatal(err)
			}
			var out strings.Builder
			rep, err := runner.Run(context.Background(), eng, ws, runner.Options{Out: &out})
			if err != nil {
				t.Fatal(err)
			}
			if rep.Status != runner.StatusFailed {
				t.Fatalf("status %s, want failed\n%s", rep.Status, out.String())
			}
			log, err := os.ReadFile(filepath.Join(root, rep.Log))
			if err != nil {
				t.Fatal(err)
			}
			report, err := os.ReadFile(rep.Path())
			if err != nil {
				t.Fatal(err)
			}
			for name, s := range map[string]string{"output": out.String(), "log": string(log), "report": string(report)} {
				if strings.Contains(s, tt.secret) || strings.Contains(s, "metis: hide") {
					t.Errorf("%s shows the secret or a marker:\n%s", name, s)
				}
			}
			for _, w := range tt.want {
				if !strings.Contains(string(log), w) {
					t.Errorf("log lacks %q:\n%s", w, log)
				}
			}
		})
	}
}
