package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
