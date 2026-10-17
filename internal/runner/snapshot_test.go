package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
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

func testRun(ws *workspace.Workspace) *run {
	return &run{ws: ws, walk: (*workspace.Workspace).SnapshotData}
}

func TestTakeSnapHashesOnlyRacyFiles(t *testing.T) {
	t.Parallel()
	ws := testWS(t, nil)
	writeData(t, ws, "data/raw/old.csv", "old", time.Now().Add(-time.Hour))
	writeData(t, ws, "data/raw/new.csv", "new", time.Now())

	s, err := testRun(ws).takeSnap(context.Background(), nil)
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
			before, err := testRun(ws).takeSnap(context.Background(), nil)
			if err != nil {
				t.Fatal(err)
			}
			writeData(t, ws, "data/mart/x.parquet", tt.rewrite, mt)
			after, err := testRun(ws).takeSnap(context.Background(), before)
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
	before, err := testRun(ws).takeSnap(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	// Pretend the file was racy when the stage started, an hour ago.
	h, err := hashFile(context.Background(), filepath.Join(ws.Root, "data/raw/x.csv"))
	if err != nil {
		t.Fatal(err)
	}
	before.hashes["data/raw/x.csv"] = h
	before.at = old

	writeData(t, ws, "data/raw/x.csv", "BBB", old)
	after, err := testRun(ws).takeSnap(context.Background(), before)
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

func TestRunWalksDataOncePerStageBoundary(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	walks := 0
	count := func(w *workspace.Workspace) (workspace.Snapshot, error) {
		mu.Lock()
		walks++
		mu.Unlock()
		return w.SnapshotData()
	}

	ws := testWS(t, map[string]string{
		"scripts/10_a.sql": "-- fake: write data/raw/a.parquet\n",
		"scripts/20_b.sql": "-- fake: write data/raw/b.parquet\n",
		"scripts/30_c.sql": "",
	})
	rep := mustRun(t, ws, Options{snapshot: count})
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

// The re-hash chain ends after one boundary: a file hashed at a snapshot
// whose time is long after the file's mtime is not read again.
func TestTakeSnapRehashChainEnds(t *testing.T) {
	t.Parallel()
	old := time.Now().Add(-time.Hour)
	tests := []struct {
		name   string
		prevAt time.Time
		want   bool
	}{
		{"racy at prev snapshot", old.Add(time.Second), true},
		{"not racy at prev snapshot", time.Now(), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ws := testWS(t, nil)
			writeData(t, ws, "data/raw/x.csv", "AAA", old)
			prev, err := testRun(ws).takeSnap(context.Background(), nil)
			if err != nil {
				t.Fatal(err)
			}
			prev.hashes["data/raw/x.csv"] = [32]byte{1}
			prev.at = tt.prevAt
			s, err := testRun(ws).takeSnap(context.Background(), prev)
			if err != nil {
				t.Fatal(err)
			}
			if _, got := s.hashes["data/raw/x.csv"]; got != tt.want {
				t.Errorf("hashed = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestTakeSnapStopsHashingWhenCancelled(t *testing.T) {
	t.Parallel()
	ws := testWS(t, nil)
	writeData(t, ws, "data/raw/new.csv", "new", time.Now())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s, err := testRun(ws).takeSnap(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s.files["data/raw/new.csv"]; !ok {
		t.Error("walk skipped the file")
	}
	if len(s.hashes) != 0 {
		t.Errorf("hashes = %d after cancel, want 0", len(s.hashes))
	}
	if _, err := hashFile(ctx, filepath.Join(ws.Root, "data/raw/new.csv")); !errors.Is(err, context.Canceled) {
		t.Errorf("hashFile err = %v, want context.Canceled", err)
	}
}

func TestRunPermissionErrorIsNotUsage(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs Unix permissions and a non-root user")
	}
	ws := testWS(t, map[string]string{"locked/10_a.sql": ""})
	locked := filepath.Join(ws.Root, "locked")
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(locked, 0o755) }()
	_, err := Run(context.Background(), fakeEngine{}, ws, Options{Paths: []string{"locked/10_a.sql"}})
	if err == nil || errors.Is(err, ErrUsage) || !errors.Is(err, os.ErrPermission) {
		t.Errorf("err = %v, want a permission error that is not ErrUsage", err)
	}
}
