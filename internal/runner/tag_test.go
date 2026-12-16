package runner

import (
	"context"
	"crypto/sha256"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/monyskow/metis/internal/lineout"
	"github.com/monyskow/metis/internal/redact"
	"github.com/monyskow/metis/internal/workspace"
)

func TestRunTagsParquetOfStage(t *testing.T) {
	t.Parallel()
	ws := testWS(t, map[string]string{
		// sources.sql from testWS holds 'host=db password=TOPSECRET'.
		"scripts/10_a.sql": "-- again 'host=db password=TOPSECRET', token TOKEN_val_4242\n-- fake: write data/raw/a.parquet\n",
		"scripts/10_b.sql": "-- fake: write data/raw/b.csv",
		"scripts/20_c.sql": "-- fake: echo nothing written\n",
		"scripts/30_d.sql": "-- fake: write data/raw/d.parquet\n-- fake: fail 1\n",
	})
	rep := mustRun(t, ws, Options{
		Parallel: 2, Hide: []string{"TOKEN_val_4242"},
		ToolVersion: "1.2.3", DuckDBVersion: "v9.9.9",
	})
	if rep.Status != StatusFailed {
		t.Fatalf("status = %s", rep.Status)
	}

	a := readFile(t, filepath.Join(ws.Root, "data", "raw", "a.parquet"))
	for _, want := range []string{
		"metis.query", "-- script: scripts/10_a.sql\n-- again '<hidden>', token <hidden>\n",
		"-- script: scripts/10_b.sql\n-- fake: write data/raw/b.csv\n",
		"metis.version", "1.2.3", "metis.duckdb_version", "v9.9.9", "metis.written_at",
	} {
		if !strings.Contains(a, want) {
			t.Errorf("a.parquet lacks %q", want)
		}
	}
	for _, secret := range []string{"TOPSECRET", "TOKEN_val_4242"} {
		if strings.Contains(a, secret) {
			t.Errorf("a.parquet holds %q", secret)
		}
	}

	// Not a .parquet file, and a file of a failed stage: left as written.
	for _, f := range []string{"b.csv", "d.parquet"} {
		if strings.Contains(readFile(t, filepath.Join(ws.Root, "data", "raw", f)), "metis.query") {
			t.Errorf("%s was tagged", f)
		}
	}

	// The report has the size after tagging, and the next stage does not
	// count the footer rewrite as its own change.
	info, err := os.Stat(filepath.Join(ws.Root, "data", "raw", "a.parquet"))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range rep.Stages[0].DataChanges {
		if c.Path == "data/raw/a.parquet" && c.Size != info.Size() {
			t.Errorf("reported size %d, file size %d", c.Size, info.Size())
		}
	}
	if n := len(rep.Stages[1].DataChanges); n != 0 {
		t.Errorf("stage 20 reports %d change(s): %v", n, rep.Stages[1].DataChanges)
	}
}

// A script that rewrites sources.sql must not let the literals it had when
// the stage started into the metadata.
func TestRunTagHidesSourcesChangedDuringStage(t *testing.T) {
	t.Parallel()
	ws := testWS(t, map[string]string{
		// sources.sql from testWS holds 'host=db password=TOPSECRET'.
		"new-sources.sql": "ATTACH 'host=db password=NEWSECRET';\n",
		"scripts/10_a.sql": "-- old 'host=db password=TOPSECRET' new 'host=db password=NEWSECRET'\n" +
			"-- fake: copy new-sources.sql sources.sql\n-- fake: write data/raw/a.parquet\n",
	})
	rep := mustRun(t, ws, Options{})
	if rep.Status != StatusOK {
		t.Fatalf("status = %s", rep.Status)
	}
	a := readFile(t, filepath.Join(ws.Root, "data", "raw", "a.parquet"))
	if !strings.Contains(a, "-- old '<hidden>' new '<hidden>'\n") {
		t.Errorf("a.parquet lacks the hidden script line:\n%q", a)
	}
}

func TestTagParquetStopsWhenCancelled(t *testing.T) {
	t.Parallel()
	ws := testWS(t, map[string]string{"scripts/10_a.sql": "SELECT 1;\n"})
	var paths []string
	var changes []workspace.Change
	for _, name := range []string{"a", "b", "c"} {
		p := "data/raw/" + name + ".parquet"
		full := filepath.Join(ws.Root, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, fakeParquet("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, full)
		changes = append(changes, workspace.Change{Path: p, Op: "created"})
	}
	var log strings.Builder
	r := &run{ws: ws, sink: sink{lineout.NewSink(&log)}}
	after := &dataSnap{files: workspace.Snapshot{}, hashes: map[string][sha256.Size]byte{}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	stages, err := ws.Scripts(nil)
	if err != nil {
		t.Fatal(err)
	}
	st := workspace.GroupStages(stages)[0]
	if r.tagParquet(ctx, st, redact.New(), changes, after) {
		t.Error("reported damage")
	}
	for _, p := range paths {
		if strings.Contains(readFile(t, p), "metis.query") {
			t.Errorf("%s tagged after cancel", p)
		}
	}
	if want := "metis: stage 10: Parquet metadata stopped: context canceled\n"; !strings.Contains(log.String(), want) {
		t.Errorf("log lacks %q:\n%s", want, log.String())
	}
}
