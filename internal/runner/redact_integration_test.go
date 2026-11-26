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
