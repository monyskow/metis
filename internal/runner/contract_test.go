package runner

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The log line format and the JSON report schema are a public contract
// (docs/architecture.md, "Stable interface"). These tests pin them with
// golden files. If a change here is intended, run
//
//	go test ./internal/runner -run Contract -update
//
// and update the docs; a removed or renamed report key also bumps
// SchemaVersion.
var update = flag.Bool("update", false, "rewrite the golden files in testdata")

// contractRun runs a workspace that touches every part of the format: a stage
// that writes data, a failing script, a script skipped inside a running
// stage and a skipped stage.
func contractRun(t *testing.T) (*Report, string) {
	t.Helper()
	ws := testWS(t, map[string]string{
		"scripts/10_a.sql": "-- fake: write data/raw/a.parquet\n",
		"scripts/20_b.sql": "-- fake: echo hello\n-- fake: fail 3\n",
		"scripts/20_c.sql": "-- fake: echo never\n",
		"scripts/30_d.sql": "-- fake: echo never\n",
	})
	rep, err := Run(t.Context(), fakeEngine{}, ws, Options{
		Parallel: 1, ToolVersion: "1.2.3", DuckDBVersion: "v9.9.9", Platform: "test_plat",
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Status != StatusFailed {
		t.Fatalf("status = %s, want failed", rep.Status)
	}
	return rep, ws.Root
}

func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run with -update to create it)", err)
	}
	// Git on Windows may check the file out with CRLF.
	if w := strings.ReplaceAll(string(want), "\r\n", "\n"); got != w {
		t.Errorf("%s changed; this is a public format.\ngot:\n%s\nwant:\n%s", name, got, w)
	}
}

var (
	logClock = regexp.MustCompile(`^\d\d:\d\d:\d\d `)
	logRunID = regexp.MustCompile(`run-\d{8}-\d{6}(-\d+)?`)
	logDur   = regexp.MustCompile(` in [0-9][0-9.hmsµn]*`)
)

// TestLogFormatContract pins every line metis writes to the log, with the
// clock, run id, workspace path and durations replaced by placeholders.
func TestLogFormatContract(t *testing.T) {
	t.Parallel()
	rep, root := contractRun(t)
	log := readFile(t, filepath.Join(root, rep.Log))

	var b strings.Builder
	for line := range strings.SplitSeq(strings.TrimSuffix(log, "\n"), "\n") {
		if !logClock.MatchString(line) && !strings.HasPrefix(line, "[") {
			t.Errorf("line is neither a metis line nor a script line: %q", line)
		}
		line = strings.ReplaceAll(line, root, "<ws>")
		line = logClock.ReplaceAllString(line, "<hh:mm:ss> ")
		line = logRunID.ReplaceAllString(line, "run-<ts>")
		line = logDur.ReplaceAllString(line, " in <dur>")
		b.WriteString(line + "\n")
	}
	golden(t, "log-format.golden", b.String())
}

// TestReportSchemaContract pins the keys of the JSON report and the JSON
// type of each value. Keys present in only some array elements (start and
// end of a skipped script) are listed once.
func TestReportSchemaContract(t *testing.T) {
	t.Parallel()
	rep, _ := contractRun(t)
	dec := json.NewDecoder(bytes.NewReader([]byte(readFile(t, rep.Path()))))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatal(err)
	}
	types := map[string][]string{}
	schemaWalk("", v, types)
	var lines []string
	for p, ts := range types {
		slices.Sort(ts)
		lines = append(lines, p+" "+strings.Join(ts, "|"))
	}
	slices.Sort(lines)
	golden(t, "report-schema.golden", strings.Join(lines, "\n")+"\n")

	var head struct {
		SchemaVersion json.Number `json:"schema_version"`
	}
	if err := json.Unmarshal([]byte(readFile(t, rep.Path())), &head); err != nil {
		t.Fatal(err)
	}
	if head.SchemaVersion.String() != fmt.Sprint(SchemaVersion) {
		t.Errorf("schema_version = %s, want %d", head.SchemaVersion, SchemaVersion)
	}
}

func schemaWalk(path string, v any, types map[string][]string) {
	add := func(typ string) {
		if !slices.Contains(types[path], typ) {
			types[path] = append(types[path], typ)
		}
	}
	switch x := v.(type) {
	case map[string]any:
		if path != "" {
			add("object")
		}
		for k, e := range x {
			p := k
			if path != "" {
				p = path + "." + k
			}
			schemaWalk(p, e, types)
		}
	case []any:
		add("array")
		for _, e := range x {
			schemaWalk(path+"[]", e, types)
		}
	case string:
		add("string")
	case json.Number:
		add("number")
	case bool:
		add("bool")
	case nil:
		add("null")
	}
}

// The status words appear in the log, the report and scripts that read them.
func TestStatusContract(t *testing.T) {
	got := []string{StatusOK, StatusFailed, StatusSkipped, StatusCancelled}
	if want := []string{"ok", "failed", "skipped", "cancelled"}; !slices.Equal(got, want) {
		t.Errorf("statuses = %v, frozen at %v", got, want)
	}
}
