package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/monyskow/metis/internal/workspace"
)

func writeData(t *testing.T, ws *workspace.Workspace, rel, body string, mtime time.Time) {
	t.Helper()
	p := filepath.Join(ws.Root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

func TestTakeSnapHashesOnlyRacyFiles(t *testing.T) {
	t.Parallel()
	ws := testWS(t, nil)
	writeData(t, ws, "data/raw/old.csv", "old", time.Now().Add(-time.Hour))
	writeData(t, ws, "data/raw/new.csv", "new", time.Now())

	s, err := takeSnap(ws, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s.hashes["data/raw/old.csv"]; ok {
		t.Error("old file was hashed")
	}
	if _, ok := s.hashes["data/raw/new.csv"]; !ok {
		t.Error("recent file was not hashed")
	}
}

func TestDiffSnapsSameSizeAndMtime(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		rewrite string
		want    int
	}{
		{"content changed", "BBB", 1},
		{"content same", "AAA", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ws := testWS(t, nil)
			mt := time.Now()
			writeData(t, ws, "data/mart/x.parquet", "AAA", mt)
			before, err := takeSnap(ws, nil)
			if err != nil {
				t.Fatal(err)
			}
			writeData(t, ws, "data/mart/x.parquet", tt.rewrite, mt)
			after, err := takeSnap(ws, before)
			if err != nil {
				t.Fatal(err)
			}
			ch := diffSnaps(before, after)
			if len(ch) != tt.want {
				t.Fatalf("changes = %+v, want %d", ch, tt.want)
			}
			if tt.want == 1 && (ch[0].Op != "modified" || ch[0].Size != 3) {
				t.Errorf("change = %+v", ch[0])
			}
		})
	}
}

// A file hashed in the before snapshot is hashed again in the after snapshot
// even when it is no longer recent, so a long stage cannot hide a rewrite.
func TestTakeSnapRehashesFilesHashedBefore(t *testing.T) {
	t.Parallel()
	ws := testWS(t, nil)
	old := time.Now().Add(-time.Hour)
	writeData(t, ws, "data/raw/x.csv", "AAA", old)
	before, err := takeSnap(ws, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Pretend the file was racy when the stage started.
	h, err := hashFile(filepath.Join(ws.Root, "data/raw/x.csv"))
	if err != nil {
		t.Fatal(err)
	}
	before.hashes["data/raw/x.csv"] = h

	writeData(t, ws, "data/raw/x.csv", "BBB", old)
	after, err := takeSnap(ws, before)
	if err != nil {
		t.Fatal(err)
	}
	if ch := diffSnaps(before, after); len(ch) != 1 || ch[0].Op != "modified" {
		t.Errorf("changes = %+v, want one modified", ch)
	}
}

func TestRunDetectsSameSizeRewrite(t *testing.T) {
	t.Parallel()
	ws := testWS(t, map[string]string{
		"scripts/10_a.sql": "-- fake: write data/raw/x.parquet\n",
		"scripts/20_b.sql": "-- fake: samesize data/raw/x.parquet\n",
	})
	rep := mustRun(t, ws, Options{})
	ch := rep.Stages[1].DataChanges
	if len(ch) != 1 || ch[0].Op != "modified" || ch[0].Path != "data/raw/x.parquet" {
		t.Errorf("changes = %+v, want one modified data/raw/x.parquet", ch)
	}
}

// Not parallel: it swaps the package-level snapshotData hook. Parallel tests
// only resume after all sequential tests are done.
func TestRunWalksDataOncePerStageBoundary(t *testing.T) {
	var mu sync.Mutex
	walks := 0
	orig := snapshotData
	snapshotData = func(w *workspace.Workspace) (workspace.Snapshot, error) {
		mu.Lock()
		walks++
		mu.Unlock()
		return orig(w)
	}
	defer func() { snapshotData = orig }()

	ws := testWS(t, map[string]string{
		"scripts/10_a.sql": "-- fake: write data/raw/a.parquet\n",
		"scripts/20_b.sql": "-- fake: write data/raw/b.parquet\n",
		"scripts/30_c.sql": "",
	})
	rep := mustRun(t, ws, Options{})
	if rep.Status != StatusOK {
		t.Fatalf("status = %s", rep.Status)
	}
	if walks != 4 { // before stage 10, then after each of the 3 stages
		t.Errorf("walks = %d, want 4", walks)
	}
	if ch := rep.Stages[1].DataChanges; len(ch) != 1 || ch[0].Path != "data/raw/b.parquet" || ch[0].Op != "created" {
		t.Errorf("stage 20 changes = %+v", ch)
	}
}

func TestRunErrorKinds(t *testing.T) {
	t.Parallel()
	usage := map[string]struct {
		scripts map[string]string
		opt     Options
	}{
		"quote in path":    {map[string]string{"scripts/10_it's.sql": ""}, Options{}},
		"missing sources":  {map[string]string{"scripts/10_a.sql": ""}, Options{Env: "prod"}},
		"no stage matches": {map[string]string{"scripts/10_a.sql": ""}, Options{Stages: []int{99}}},
		"unknown script":   {map[string]string{"scripts/10_a.sql": ""}, Options{Paths: []string{"scripts/nope.sql"}}},
	}
	for name, tt := range usage {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ws := testWS(t, tt.scripts)
			if _, err := Run(context.Background(), fakeEngine{}, ws, tt.opt); !errors.Is(err, ErrUsage) {
				t.Errorf("err = %v, want ErrUsage", err)
			}
		})
	}
	t.Run("io error after validation", func(t *testing.T) {
		t.Parallel()
		// logs is a file, so MkdirAll fails after the arguments were checked.
		ws := testWS(t, map[string]string{"scripts/10_a.sql": "", "logs": "not a dir"})
		rep, err := Run(context.Background(), fakeEngine{}, ws, Options{})
		if err == nil || errors.Is(err, ErrUsage) {
			t.Errorf("err = %v, want a non-usage error", err)
		}
		if rep != nil {
			t.Errorf("rep = %+v, want nil", rep)
		}
	})
}
