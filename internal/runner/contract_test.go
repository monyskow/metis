package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/monyskow/metis/internal/workspace"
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

var contractOpts = Options{Parallel: 1, ToolVersion: "1.2.3", DuckDBVersion: "v9.9.9", Platform: "test_plat"}

// contractRun runs a workspace that touches most of the format: a stage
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
	rep, err := Run(t.Context(), fakeEngine{}, ws, contractOpts)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Status != StatusFailed {
		t.Fatalf("status = %s, want failed", rep.Status)
	}
	return rep, ws.Root
}

// cancelledRun cancels a run while its first script runs.
func cancelledRun(t *testing.T) (*Report, string) {
	t.Helper()
	ws := testWS(t, map[string]string{
		"scripts/10_slow.sql": "-- fake: sleep 30s\n",
		"scripts/20_next.sql": "-- fake: echo never\n",
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	time.AfterFunc(500*time.Millisecond, cancel)
	rep, err := Run(ctx, fakeEngine{}, ws, contractOpts)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Status != StatusCancelled {
		t.Fatalf("status = %s, want cancelled", rep.Status)
	}
	return rep, ws.Root
}

// noSnapshotRun runs one script while every snapshot of data/ fails.
func noSnapshotRun(t *testing.T) (*Report, string) {
	t.Helper()
	ws := testWS(t, map[string]string{"scripts/10_a.sql": "-- fake: echo hi\n"})
	opt := contractOpts
	opt.snapshot = func(*workspace.Workspace) (workspace.Snapshot, error) {
		return nil, errors.New("disk on fire")
	}
	rep, err := Run(t.Context(), fakeEngine{}, ws, opt)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Stages[0].DataChanges != nil {
		t.Errorf("data_changes = %v, want null when not measured", rep.Stages[0].DataChanges)
	}
	return rep, ws.Root
}

// noSourcesRun runs one script in a workspace without sources.sql.
func noSourcesRun(t *testing.T) (*Report, string) {
	t.Helper()
	ws := testWS(t, map[string]string{"scripts/10_a.sql": "-- fake: echo hi\n"})
	if err := os.Remove(filepath.Join(ws.Root, "sources.sql")); err != nil {
		t.Fatal(err)
	}
	rep, err := Run(t.Context(), fakeEngine{}, ws, contractOpts)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Status != StatusOK {
		t.Fatalf("status = %s, want ok", rep.Status)
	}
	return rep, ws.Root
}

// noFooterRun runs a script that writes a .parquet file without a Parquet
// footer: metis cannot add its metadata, logs it, and the run stays ok.
func noFooterRun(t *testing.T) (*Report, string) {
	t.Helper()
	ws := testWS(t, map[string]string{"scripts/10_a.sql": "-- fake: writetext data/raw/x.parquet\n"})
	rep, err := Run(t.Context(), fakeEngine{}, ws, contractOpts)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Status != StatusOK {
		t.Fatalf("status = %s, want ok", rep.Status)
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

// normalizedLog returns the run's log with the clock, run id, workspace path
// and durations replaced by placeholders.
func normalizedLog(t *testing.T, rep *Report, root string) string {
	t.Helper()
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
	return b.String()
}

// TestLogFormatContract pins every line metis writes to the log.
func TestLogFormatContract(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	for _, c := range []struct {
		name string
		run  func(*testing.T) (*Report, string)
	}{
		{"failed run", contractRun},
		{"snapshot of data/ fails", noSnapshotRun},
		{"no sources file", noSourcesRun},
		{"Parquet metadata not written", noFooterRun},
	} {
		rep, root := c.run(t)
		b.WriteString("# " + c.name + "\n" + normalizedLog(t, rep, root))
	}
	golden(t, "log-format.golden", b.String())
}

func decodeReport(t *testing.T, rep *Report) any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader([]byte(readFile(t, rep.Path()))))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// TestReportSchemaContract pins the keys of the JSON report and the JSON
// type of each value. Which keys each kind of object has, per status, is
// pinned by TestReportKeysContract.
func TestReportSchemaContract(t *testing.T) {
	t.Parallel()
	rep, _ := contractRun(t)
	types := map[string][]string{}
	schemaWalk("", decodeReport(t, rep), types)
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

// TestReportKeysContract pins which keys each object in the report has, per
// kind and status: start and end are absent for a skipped script, present
// for every other one. Objects of the same kind and status must all have the
// same keys.
func TestReportKeysContract(t *testing.T) {
	t.Parallel()
	keys := map[string]string{}
	record := func(kind string, obj map[string]any) {
		if s, ok := obj["status"].(string); ok {
			kind += " " + s
		}
		ks := make([]string, 0, len(obj))
		for k := range obj {
			ks = append(ks, k)
		}
		slices.Sort(ks)
		got := strings.Join(ks, " ")
		if prev, ok := keys[kind]; ok && prev != got {
			t.Errorf("%s: keys differ between objects:\n  %s\n  %s", kind, prev, got)
		}
		keys[kind] = got
	}
	for _, run := range []func(*testing.T) (*Report, string){contractRun, cancelledRun, noSnapshotRun} {
		rep, _ := run(t)
		top := decodeReport(t, rep).(map[string]any)
		record("report", top)
		for _, st := range top["stages"].([]any) {
			st := st.(map[string]any)
			record("stage", st)
			for _, s := range st["scripts"].([]any) {
				record("script", s.(map[string]any))
			}
			if cs, ok := st["data_changes"].([]any); ok {
				for _, c := range cs {
					record("data_change", c.(map[string]any))
				}
			}
		}
	}
	var lines []string
	for kind, ks := range keys {
		lines = append(lines, kind+": "+ks)
	}
	slices.Sort(lines)
	golden(t, "report-keys.golden", strings.Join(lines, "\n")+"\n")
}

// The status words appear in the log, the report and scripts that read them.
func TestStatusContract(t *testing.T) {
	got := []string{StatusOK, StatusFailed, StatusSkipped, StatusCancelled}
	if want := []string{"ok", "failed", "skipped", "cancelled"}; !slices.Equal(got, want) {
		t.Errorf("statuses = %v, frozen at %v", got, want)
	}
}
