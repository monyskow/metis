package runner

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/monyskow/metis/internal/workspace"
)

func TestMain(m *testing.M) {
	if os.Getenv(fakeEnv) == "1" {
		os.Exit(runFake())
	}
	os.Exit(m.Run())
}

// testWS builds a workspace with a sources.sql holding a secret and the given
// scripts (slash path -> body).
func testWS(t *testing.T, scripts map[string]string) *workspace.Workspace {
	t.Helper()
	root := t.TempDir()
	files := map[string]string{"sources.sql": "ATTACH 'host=db password=TOPSECRET';\n"}
	for p, b := range scripts {
		files[p] = b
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
	return ws
}

func mustRun(t *testing.T, ws *workspace.Workspace, opt Options) *Report {
	t.Helper()
	rep, err := Run(context.Background(), fakeEngine{}, ws, opt)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return rep
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

type span struct {
	name       string
	start, end int64
}

func (a span) overlaps(b span) bool { return a.start < b.end && b.start < a.end }

// readSpans parses the fake's record file.
func readSpans(t *testing.T, path string) map[string]span {
	t.Helper()
	out := map[string]span{}
	sc := bufio.NewScanner(strings.NewReader(readFile(t, path)))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) != 3 {
			t.Fatalf("bad record line %q", sc.Text())
		}
		s, _ := strconv.ParseInt(f[1], 10, 64)
		e, _ := strconv.ParseInt(f[2], 10, 64)
		out[f[0]] = span{f[0], s, e}
	}
	return out
}

func scriptNames(rep *Report) [][]string {
	var out [][]string
	for _, st := range rep.Stages {
		var names []string
		for _, s := range st.Scripts {
			names = append(names, s.Script)
		}
		out = append(out, names)
	}
	return out
}

func TestRunStageOrderAndParallelism(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		parallel    int
		wantOverlap bool
	}{
		{"parallel 1 is serial", 1, false},
		{"parallel 2 overlaps", 2, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rec := filepath.Join(t.TempDir(), "rec.txt")
			body := func(extra string) string {
				return "-- fake: record " + rec + "\n-- fake: sleep 400ms\n" + extra
			}
			ws := testWS(t, map[string]string{
				"scripts/100_last.sql": body(""),
				"scripts/10_a.sql":     body(""),
				"scripts/10_b.sql":     body(""),
				"scripts/5_first.sql":  body(""),
			})
			rep := mustRun(t, ws, Options{Parallel: tt.parallel})
			if rep.Status != StatusOK {
				t.Fatalf("status = %s", rep.Status)
			}
			if got, want := scriptNames(rep), [][]string{
				{"scripts/5_first.sql"},
				{"scripts/10_a.sql", "scripts/10_b.sql"},
				{"scripts/100_last.sql"},
			}; !slices.EqualFunc(got, want, slices.Equal) {
				t.Fatalf("report order = %v, want %v", got, want)
			}

			sp := readSpans(t, rec)
			first, a, b, last := sp["5_first.sql"], sp["10_a.sql"], sp["10_b.sql"], sp["100_last.sql"]
			if first.end > a.start || first.end > b.start {
				t.Errorf("stage 5 must finish before stage 10 starts: %+v %+v %+v", first, a, b)
			}
			if a.end > last.start || b.end > last.start {
				t.Errorf("stage 10 must finish before stage 100 starts: %+v %+v %+v", a, b, last)
			}
			if got := a.overlaps(b); got != tt.wantOverlap {
				t.Errorf("10_a/10_b overlap = %v, want %v (%+v %+v)", got, tt.wantOverlap, a, b)
			}
		})
	}
}

func TestRunFailureSkipsLaterStages(t *testing.T) {
	t.Parallel()
	ws := testWS(t, map[string]string{
		"scripts/10_ok.sql":   "-- fake: echo fine\n",
		"scripts/20_boom.sql": "-- fake: echo about to fail\n-- fake: fail 3\n",
		"scripts/30_late.sql": "-- fake: write data/raw/late.parquet\n",
		"scripts/40_late.sql": "-- fake: echo never\n",
	})
	rep := mustRun(t, ws, Options{Parallel: 1})
	if rep.Status != StatusFailed {
		t.Fatalf("status = %s, want failed", rep.Status)
	}
	type want struct {
		stage  string
		status string
		script string
		code   int
	}
	for i, w := range []want{
		{StatusOK, StatusOK, StatusOK, 0},
		{StatusFailed, StatusFailed, StatusFailed, 3},
		{StatusSkipped, StatusSkipped, StatusSkipped, -1},
		{StatusSkipped, StatusSkipped, StatusSkipped, -1},
	} {
		st := rep.Stages[i]
		if st.Status != w.stage {
			t.Errorf("stage[%d] status = %s, want %s", i, st.Status, w.stage)
		}
		sc := st.Scripts[0]
		if sc.Status != w.script || sc.ExitCode != w.code {
			t.Errorf("stage[%d] script = %s exit %d, want %s exit %d", i, sc.Status, sc.ExitCode, w.script, w.code)
		}
	}
	if _, err := os.Stat(filepath.Join(ws.Root, "data/raw/late.parquet")); err == nil {
		t.Error("skipped script ran")
	}
	log := readFile(t, filepath.Join(ws.Root, rep.Log))
	if !strings.Contains(log, "[20_boom] about to fail") {
		t.Errorf("failing script output missing from log:\n%s", log)
	}
}

func TestRunFailureSkipsRestOfStage(t *testing.T) {
	t.Parallel()
	ws := testWS(t, map[string]string{
		"scripts/10_a.sql": "-- fake: fail 7\n",
		"scripts/10_b.sql": "-- fake: write data/raw/b.parquet\n",
	})
	rep := mustRun(t, ws, Options{Parallel: 1})
	st := rep.Stages[0]
	if st.Status != StatusFailed || st.Scripts[0].ExitCode != 7 {
		t.Errorf("stage = %+v", st)
	}
	if b := st.Scripts[1]; b.Status != StatusSkipped || b.ExitCode != -1 {
		t.Errorf("10_b = %+v, want skipped/-1", b)
	}
}

func TestRunCancel(t *testing.T) {
	t.Parallel()
	ws := testWS(t, map[string]string{
		"scripts/10_slow.sql": "-- fake: sleep 30s\n",
		"scripts/20_next.sql": "-- fake: echo next\n",
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(500*time.Millisecond, cancel)

	begin := time.Now()
	rep, err := Run(ctx, fakeEngine{}, ws, Options{Parallel: 1})
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(begin); d > 10*time.Second {
		t.Errorf("Run took %s after cancel, child was not killed", d)
	}
	if rep.Status != StatusCancelled {
		t.Errorf("status = %s, want cancelled", rep.Status)
	}
	if st := rep.Stages[0]; st.Status != StatusCancelled || st.Scripts[0].Status != StatusCancelled || st.Scripts[0].ExitCode != -1 {
		t.Errorf("stage 10 = %+v", st)
	}
	if st := rep.Stages[1]; st.Status != StatusSkipped {
		t.Errorf("stage 20 status = %s, want skipped", st.Status)
	}
	if _, err := os.Stat(rep.Path()); err != nil {
		t.Errorf("report not written after cancel: %v", err)
	}
}

func TestRunAlreadyCancelled(t *testing.T) {
	t.Parallel()
	ws := testWS(t, map[string]string{"scripts/10_a.sql": "-- fake: write data/raw/a.parquet\n"})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rep, err := Run(ctx, fakeEngine{}, ws, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Status != StatusCancelled {
		t.Errorf("status = %s, want cancelled", rep.Status)
	}
	if s := rep.Stages[0].Scripts[0]; s.Status != StatusSkipped || s.ExitCode != -1 {
		t.Errorf("script = %+v", s)
	}
}

func TestRunSelection(t *testing.T) {
	t.Parallel()
	scripts := map[string]string{
		"scripts/10_a.sql":  "",
		"scripts/20_b.sql":  "",
		"scripts/20_c.sql":  "",
		"scripts/30_d.sql":  "",
		"extra/40_free.sql": "",
	}
	tests := []struct {
		name    string
		opt     Options
		want    [][]string
		wantErr string
	}{
		{"all default", Options{}, [][]string{{"scripts/10_a.sql"}, {"scripts/20_b.sql", "scripts/20_c.sql"}, {"scripts/30_d.sql"}}, ""},
		{"stage filter", Options{Stages: []int{30, 10}}, [][]string{{"scripts/10_a.sql"}, {"scripts/30_d.sql"}}, ""},
		{"explicit paths", Options{Paths: []string{"scripts/20_c.sql", "extra/40_free.sql"}}, [][]string{{"scripts/20_c.sql"}, {"extra/40_free.sql"}}, ""},
		{"paths and stage filter", Options{Paths: []string{"scripts/20_c.sql", "extra/40_free.sql"}, Stages: []int{40}}, [][]string{{"extra/40_free.sql"}}, ""},
		{"filter matches nothing", Options{Stages: []int{99}}, nil, "no scripts match"},
		{"outside path", Options{Paths: []string{"../x/10_a.sql"}}, nil, "outside the workspace"},
		{"unknown env", Options{Env: "prod"}, nil, "sources.prod.sql not found"},
		{"bad env", Options{Env: "a/b"}, nil, "invalid env name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ws := testWS(t, scripts)
			rep, err := Run(context.Background(), fakeEngine{}, ws, tt.opt)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				if rep != nil {
					t.Error("report should be nil when the run could not start")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if rep.Status != StatusOK {
				t.Errorf("status = %s", rep.Status)
			}
			if got := scriptNames(rep); !slices.EqualFunc(got, tt.want, slices.Equal) {
				t.Errorf("ran %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRunEnvPicksSourcesFile(t *testing.T) {
	t.Parallel()
	ws := testWS(t, map[string]string{
		"sources.prod.sql": "-- prod\n",
		"scripts/10_a.sql": "-- fake: dumpstdin tmp/stdin.txt\n",
	})
	rep := mustRun(t, ws, Options{Env: "prod"})
	if rep.Sources != "sources.prod.sql" {
		t.Errorf("Sources = %q", rep.Sources)
	}
	if in := readFile(t, filepath.Join(ws.Root, "tmp/stdin.txt")); !strings.Contains(in, ".read 'sources.prod.sql'") {
		t.Errorf("stdin = %q", in)
	}
}

// sources.sql is optional: without it the engine gets no sources .read and
// no hide markers, the report says "" and the log "sources none".
func TestRunWithoutSources(t *testing.T) {
	t.Parallel()
	ws := testWS(t, map[string]string{"scripts/10_a.sql": "-- fake: dumpstdin tmp/stdin.txt\n"})
	if err := os.Remove(filepath.Join(ws.Root, "sources.sql")); err != nil {
		t.Fatal(err)
	}
	rep := mustRun(t, ws, Options{})
	if rep.Status != StatusOK || rep.Sources != "" {
		t.Errorf("status %s, Sources %q; want ok and no sources", rep.Status, rep.Sources)
	}
	in := readFile(t, filepath.Join(ws.Root, "tmp/stdin.txt"))
	if strings.Count(in, ".read ") != 1 || strings.Contains(in, "metis: hide") {
		t.Errorf("stdin has a sources .read or hide markers:\n%s", in)
	}
	if log := readFile(t, filepath.Join(ws.Root, rep.Log)); !strings.Contains(log, ", sources none, ") {
		t.Errorf("log does not say sources none:\n%s", log)
	}
	if !strings.Contains(readFile(t, rep.Path()), `"sources": ""`) {
		t.Errorf("report has no empty sources key:\n%s", readFile(t, rep.Path()))
	}
}

// Only sources.<env>.sql files and no -env is still a usage error, and so
// is a workspace without scripts.
func TestRunUsageWithoutSources(t *testing.T) {
	t.Parallel()
	ws := testWS(t, map[string]string{"scripts/10_a.sql": ""})
	if err := os.Rename(filepath.Join(ws.Root, "sources.sql"), filepath.Join(ws.Root, "sources.prod.sql")); err != nil {
		t.Fatal(err)
	}
	if err := Validate(ws, Options{}); !errors.Is(err, ErrUsage) || !strings.Contains(err.Error(), "pick one with -env") {
		t.Errorf("only sources.prod.sql: %v", err)
	}
	if err := Validate(ws, Options{Env: "prod"}); err != nil {
		t.Errorf("-env prod: %v", err)
	}
	empty := testWS(t, nil)
	if err := os.Remove(filepath.Join(empty.Root, "sources.sql")); err != nil {
		t.Fatal(err)
	}
	if err := Validate(empty, Options{}); !errors.Is(err, ErrUsage) || !strings.Contains(err.Error(), "no scripts") {
		t.Errorf("no scripts: %v", err)
	}
}

func TestRunRejectsQuoteInPath(t *testing.T) {
	t.Parallel()
	ws := testWS(t, map[string]string{"scripts/10_it's.sql": ""})
	if _, err := Run(context.Background(), fakeEngine{}, ws, Options{}); err == nil || !strings.Contains(err.Error(), "quote") {
		t.Errorf("err = %v, want quote error", err)
	}
}

func TestRunCreatesDirs(t *testing.T) {
	t.Parallel()
	ws := testWS(t, map[string]string{"scripts/10_a.sql": ""})
	mustRun(t, ws, Options{})
	for _, d := range []string{"data/raw", "data/stage", "data/mart", "logs", "tmp"} {
		if st, err := os.Stat(filepath.Join(ws.Root, d)); err != nil || !st.IsDir() {
			t.Errorf("%s not created: %v", d, err)
		}
	}
}

func TestRunStdinReadsSourcesBeforeEcho(t *testing.T) {
	t.Parallel()
	ws := testWS(t, map[string]string{"scripts/10_a.sql": "-- fake: dumpstdin tmp/stdin.txt\n"})
	rep := mustRun(t, ws, Options{})
	in := readFile(t, filepath.Join(ws.Root, "tmp/stdin.txt"))

	iPre := strings.Index(in, "SET temp_directory")
	iSrc := strings.Index(in, ".read 'sources.sql'")
	iEcho := strings.Index(in, ".echo on")
	iScript := strings.Index(in, ".read 'scripts/10_a.sql'")
	if iPre != 0 {
		t.Errorf("preamble must come first, stdin:\n%s", in)
	}
	if iPre >= iSrc || iSrc >= iEcho || iEcho >= iScript {
		t.Errorf("want preamble < sources < .echo on < script, got %d %d %d %d\n%s", iPre, iSrc, iEcho, iScript, in)
	}
	if !strings.Contains(in, "tmp") {
		t.Errorf("preamble should get the workspace tmp dir:\n%s", in)
	}
	// The fake echoes what it reads after .echo on, like duckdb does.
	log := readFile(t, filepath.Join(ws.Root, rep.Log))
	if strings.Contains(log, "TOPSECRET") {
		t.Errorf("secret from sources.sql leaked into the log:\n%s", log)
	}
	if !strings.Contains(log, "[10_a] -- fake: dumpstdin") {
		t.Errorf("echoed script lines should be in the log:\n%s", log)
	}
}

func TestRunLogCapture(t *testing.T) {
	t.Parallel()
	ws := testWS(t, map[string]string{
		"scripts/10_a.sql": "-- fake: echo hello\n-- fake: stderr oops\n-- fake: partial tail without newline\n",
	})
	var out strings.Builder
	rep := mustRun(t, ws, Options{Out: &out})

	if !regexpLog.MatchString(rep.Log) {
		t.Errorf("Log = %q, want logs/run-<ts>.log", rep.Log)
	}
	log := readFile(t, filepath.Join(ws.Root, rep.Log))
	for _, want := range []string{
		"[10_a] hello\n",
		"[10_a] oops\n",
		"[10_a] tail without newline\n", // flushed, with a newline added
		"metis: start scripts/10_a.sql",
		"metis: ok scripts/10_a.sql (exit 0)",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("log lacks %q:\n%s", want, log)
		}
	}
	if out.String() != log {
		t.Errorf("Out and log differ:\nout:\n%s\nlog:\n%s", out.String(), log)
	}
}

func TestRunLogLinesNeverInterleave(t *testing.T) {
	t.Parallel()
	ws := testWS(t, map[string]string{
		"scripts/10_a.sql": "-- fake: spam 300 aaa\n",
		"scripts/10_b.sql": "-- fake: spam 300 bbb\n",
		"scripts/10_c.sql": "-- fake: spam 300 ccc\n",
	})
	rep := mustRun(t, ws, Options{Parallel: 3})
	log := readFile(t, filepath.Join(ws.Root, rep.Log))
	counts := map[string]int{}
	for _, line := range strings.Split(strings.TrimSuffix(log, "\n"), "\n") {
		if strings.Contains(line, " metis: ") {
			continue
		}
		var name, tag string
		switch {
		case strings.HasPrefix(line, "[10_a] "):
			name, tag = "[10_a] ", "aaa"
		case strings.HasPrefix(line, "[10_b] "):
			name, tag = "[10_b] ", "bbb"
		case strings.HasPrefix(line, "[10_c] "):
			name, tag = "[10_c] ", "ccc"
		default:
			t.Fatalf("unprefixed or garbled line %q", line)
		}
		rest := strings.TrimPrefix(line, name)
		if strings.HasPrefix(rest, "-- fake: ") { // echoed script line
			continue
		}
		if !strings.HasPrefix(rest, tag+"-part1-part2-") {
			t.Fatalf("interleaved line %q", line)
		}
		counts[tag]++
	}
	for _, tag := range []string{"aaa", "bbb", "ccc"} {
		if counts[tag] != 300 {
			t.Errorf("%s lines = %d, want 300", tag, counts[tag])
		}
	}
}

func TestRunReportJSON(t *testing.T) {
	t.Parallel()
	ws := testWS(t, map[string]string{
		"scripts/10_a.sql": "-- fake: write data/raw/a.parquet\n",
		"scripts/10_b.sql": "-- fake: write data/raw/b.parquet\n",
		"scripts/20_c.sql": "-- fake: write data/mart/c.parquet\n-- fake: write data/raw/a.parquet\n",
		"scripts/30_d.sql": "-- fake: echo no data change\n",
	})
	rep := mustRun(t, ws, Options{Parallel: 2, ToolVersion: "1.2.3", DuckDBVersion: "v9.9.9", Platform: "test_plat"})

	if want := filepath.Join(ws.Root, "logs"); filepath.Dir(rep.Path()) != want || filepath.Ext(rep.Path()) != ".json" {
		t.Errorf("Path() = %q", rep.Path())
	}
	if base := strings.TrimSuffix(filepath.Base(rep.Path()), ".json"); rep.Log != "logs/"+base+".log" {
		t.Errorf("Log %q does not match report %q", rep.Log, rep.Path())
	}

	var got Report
	if err := json.Unmarshal([]byte(readFile(t, rep.Path())), &got); err != nil {
		t.Fatal(err)
	}
	if got.ToolVersion != "1.2.3" || got.DuckDBVersion != "v9.9.9" || got.Platform != "test_plat" ||
		got.Workspace != ws.Root || got.Sources != "sources.sql" || got.Status != StatusOK {
		t.Errorf("report header = %+v", got)
	}
	if got.Start.IsZero() || got.End.Before(got.Start) {
		t.Errorf("start/end = %v / %v", got.Start, got.End)
	}
	if len(got.Stages) != 3 {
		t.Fatalf("stages = %d", len(got.Stages))
	}
	type ch = workspace.Change
	paths := func(cs []ch) []string {
		var out []string
		for _, c := range cs {
			out = append(out, c.Op+" "+c.Path)
		}
		return out
	}
	for i, want := range [][]string{
		{"created data/raw/a.parquet", "created data/raw/b.parquet"},
		{"created data/mart/c.parquet", "modified data/raw/a.parquet"},
		{},
	} {
		if g := paths(got.Stages[i].DataChanges); !slices.Equal(g, want) && (len(g) != 0 || len(want) != 0) {
			t.Errorf("stage[%d] data_changes = %v, want %v", i, g, want)
		}
	}
	if got.Stages[0].DataChanges[0].Size == 0 {
		t.Error("change size should be recorded")
	}
	for _, st := range got.Stages {
		for _, s := range st.Scripts {
			if s.Start.IsZero() || s.End.Before(s.Start) {
				t.Errorf("%s times = %v / %v", s.Script, s.Start, s.End)
			}
		}
	}

	// data_changes must be a JSON array (not null) for stages without changes.
	var raw struct {
		Stages []map[string]json.RawMessage `json:"stages"`
	}
	if err := json.Unmarshal([]byte(readFile(t, rep.Path())), &raw); err != nil {
		t.Fatal(err)
	}
	if s := string(raw.Stages[2]["data_changes"]); s != "[]" {
		t.Errorf("data_changes for unchanged stage = %s, want []", s)
	}
}

func TestRunDetectsDeletedFile(t *testing.T) {
	t.Parallel()
	ws := testWS(t, map[string]string{
		"scripts/10_a.sql": "-- fake: write data/raw/old.parquet\n",
		"scripts/20_b.sql": "-- fake: remove data/raw/old.parquet\n",
	})
	rep := mustRun(t, ws, Options{})
	ch := rep.Stages[1].DataChanges
	if len(ch) != 1 || ch[0].Op != "deleted" || ch[0].Path != "data/raw/old.parquet" {
		t.Errorf("changes = %+v", ch)
	}
}

func TestRunConcurrentRunsGetDistinctLogs(t *testing.T) {
	t.Parallel()
	ws := testWS(t, map[string]string{"scripts/10_a.sql": ""})
	var wg sync.WaitGroup
	paths := make([]string, 3)
	for i := range paths {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rep, err := Run(context.Background(), fakeEngine{}, ws, Options{})
			if err != nil {
				t.Error(err)
				return
			}
			paths[i] = rep.Path()
		}()
	}
	wg.Wait()
	seen := map[string]bool{}
	for _, p := range paths {
		if p == "" || seen[p] {
			t.Errorf("report paths not distinct: %v", paths)
		}
		seen[p] = true
	}
}

func TestDefaultParallel(t *testing.T) {
	if n := DefaultParallel(); n < 1 || n > 4 {
		t.Errorf("DefaultParallel = %d", n)
	}
}

func TestHelperProcess(t *testing.T) {
	// Entry point for the fake duckdb is TestMain; this exists so
	// -test.run=^TestHelperProcess$ selects no real tests in the child.
}
