package workspace

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// writeFiles creates files (slash paths, relative to root) with placeholder content.
func writeFiles(t *testing.T, root string, names ...string) {
	t.Helper()
	for _, n := range names {
		p := filepath.Join(root, filepath.FromSlash(n))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("SELECT 1;\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func newWS(t *testing.T, names ...string) *Workspace {
	t.Helper()
	root := t.TempDir()
	writeFiles(t, root, append([]string{"sources.sql"}, names...)...)
	ws, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	return ws
}

func TestOpen(t *testing.T) {
	t.Run("workspace", func(t *testing.T) {
		root := t.TempDir()
		writeFiles(t, root, "sources.sql")
		ws, err := Open(root)
		if err != nil {
			t.Fatal(err)
		}
		if ws.Root != root {
			t.Errorf("Root = %q, want %q", ws.Root, root)
		}
	})
	t.Run("relative dir becomes absolute", func(t *testing.T) {
		root := t.TempDir()
		writeFiles(t, root, "sources.sql")
		t.Chdir(root)
		ws, err := Open(".")
		if err != nil {
			t.Fatal(err)
		}
		if !filepath.IsAbs(ws.Root) {
			t.Errorf("Root %q is not absolute", ws.Root)
		}
	})
	t.Run("no sources.sql", func(t *testing.T) {
		root := t.TempDir()
		ws, err := Open(root)
		if err != nil || ws.Root != root {
			t.Errorf("Open = %v, %v; any folder is a workspace", ws, err)
		}
	})
	t.Run("missing dir", func(t *testing.T) {
		_, err := Open(filepath.Join(t.TempDir(), "nope"))
		if err == nil || !strings.Contains(err.Error(), "does not exist") || IsIOError(err) {
			t.Errorf("err = %v, want a usage error saying it does not exist", err)
		}
	})
	t.Run("not a folder", func(t *testing.T) {
		root := t.TempDir()
		writeFiles(t, root, "file.txt")
		_, err := Open(filepath.Join(root, "file.txt"))
		if err == nil || !strings.Contains(err.Error(), "is not a folder") || IsIOError(err) {
			t.Errorf("err = %v, want a usage error saying it is not a folder", err)
		}
	})
}

func TestSourcesFile(t *testing.T) {
	ws := newWS(t, "sources.prod.sql")
	tests := []struct {
		name    string
		env     string
		want    string
		wantErr string
	}{
		{name: "default", env: "", want: "sources.sql"},
		{name: "env", env: "prod", want: "sources.prod.sql"},
		{name: "env file missing", env: "dev", wantErr: "not found"},
		{name: "slash", env: "a/b", wantErr: "invalid env name"},
		{name: "backslash", env: `a\b`, wantErr: "invalid env name"},
		{name: "dot", env: "prod.old", wantErr: "invalid env name"},
		{name: "traversal", env: "../x", wantErr: "invalid env name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ws.SourcesFile(tt.env)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

// Without sources.sql there is no init file, unless only
// sources.<env>.sql files are there: then -env is likely missing.
func TestSourcesFileOptional(t *testing.T) {
	ws, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if got, err := ws.SourcesFile(""); got != "" || err != nil {
		t.Errorf("empty folder: %q, %v; want no file and no error", got, err)
	}
	if _, err := ws.SourcesFile("prod"); err == nil || !strings.Contains(err.Error(), "sources.prod.sql not found") {
		t.Errorf("-env prod without the file: %v", err)
	}
	// A folder named like an env file does not count.
	if err := os.Mkdir(filepath.Join(ws.Root, "sources.x.sql"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got, err := ws.SourcesFile(""); got != "" || err != nil {
		t.Errorf("with a folder sources.x.sql: %q, %v", got, err)
	}
	writeFiles(t, ws.Root, "sources.prod.sql", "sources.dev.sql")
	_, err = ws.SourcesFile("")
	if err == nil || IsIOError(err) || !strings.Contains(err.Error(), "only sources.dev.sql, sources.prod.sql: pick one with -env") {
		t.Errorf("only env files: %v", err)
	}
	if got, err := ws.SourcesFile("prod"); got != "sources.prod.sql" || err != nil {
		t.Errorf("-env prod: %q, %v", got, err)
	}
}

func TestScripts(t *testing.T) {
	ws := newWS(t,
		"scripts/10_b.sql", "scripts/05_a.sql", "scripts/100_c.sql",
		"scripts/notes.txt", "scripts/sub/20_nested.sql",
		"scripts/bad_name.sql", "other/30_x.sql", "other/99999999999999999999_x.sql",
	)
	// bad_name.sql has no prefix, so the default glob must fail on it.
	t.Run("default glob fails on missing prefix", func(t *testing.T) {
		_, err := ws.Scripts(nil)
		if err == nil || !strings.Contains(err.Error(), "no numeric stage prefix") {
			t.Errorf("err = %v", err)
		}
	})

	if err := os.Remove(filepath.Join(ws.Root, "scripts", "bad_name.sql")); err != nil {
		t.Fatal(err)
	}

	t.Run("default is scripts/*.sql only", func(t *testing.T) {
		got, err := ws.Scripts(nil)
		if err != nil {
			t.Fatal(err)
		}
		var paths []string
		for _, s := range got {
			paths = append(paths, s.Path)
		}
		want := []string{"scripts/05_a.sql", "scripts/100_c.sql", "scripts/10_b.sql"}
		if !reflect.DeepEqual(paths, want) {
			t.Errorf("paths = %v, want %v", paths, want)
		}
	})

	t.Run("fields", func(t *testing.T) {
		got, err := ws.Scripts([]string{"scripts/05_a.sql"})
		if err != nil {
			t.Fatal(err)
		}
		want := []Script{{Path: "scripts/05_a.sql", Name: "05_a", Stage: 5}}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("got %+v, want %+v", got, want)
		}
	})

	t.Run("explicit paths outside scripts/ and absolute", func(t *testing.T) {
		got, err := ws.Scripts([]string{"other/30_x.sql", filepath.Join(ws.Root, "scripts", "sub", "20_nested.sql")})
		if err != nil {
			t.Fatal(err)
		}
		if got[0].Path != "other/30_x.sql" || got[0].Stage != 30 {
			t.Errorf("got[0] = %+v", got[0])
		}
		if got[1].Path != "scripts/sub/20_nested.sql" || got[1].Stage != 20 {
			t.Errorf("got[1] = %+v", got[1])
		}
	})

	errTests := []struct {
		name    string
		paths   []string
		wantErr string
	}{
		{"outside relative", []string{"../evil/10_x.sql"}, "outside the workspace"},
		{"outside dotdot only", []string{".."}, "outside the workspace"},
		{"outside absolute", []string{filepath.Join(filepath.Dir(ws.Root), "10_x.sql")}, "outside the workspace"},
		{"missing", []string{"scripts/99_none.sql"}, "not found"},
		{"directory", []string{"scripts/sub"}, "not found"},
		{"no prefix", []string{"scripts/notes.txt"}, "no numeric stage prefix"},
		{"prefix overflow", []string{"other/99999999999999999999_x.sql"}, "bad stage prefix"},
	}
	for _, tt := range errTests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ws.Scripts(tt.paths)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("err = %v, want containing %q", err, tt.wantErr)
			}
		})
	}

	t.Run("no scripts", func(t *testing.T) {
		empty := newWS(t)
		if _, err := empty.Scripts(nil); err == nil || !strings.Contains(err.Error(), "no scripts") {
			t.Errorf("err = %v", err)
		}
	})
}

func TestScriptsNoPrefixMessage(t *testing.T) {
	ws := newWS(t, "scripts/load.sql", "scripts/1load.sql")
	for _, p := range []string{"scripts/load.sql", "scripts/1load.sql"} {
		_, err := ws.Scripts([]string{p})
		if err == nil || !strings.Contains(err.Error(), "no numeric stage prefix") {
			t.Errorf("%s: err = %v", p, err)
		}
	}
}

func TestGroupStages(t *testing.T) {
	in := []Script{
		{Path: "scripts/100_a.sql", Stage: 100},
		{Path: "scripts/10_z.sql", Stage: 10},
		{Path: "scripts/5_a.sql", Stage: 5},
		{Path: "scripts/10_b.sql", Stage: 10},
		{Path: "scripts/10_m.sql", Stage: 10},
	}
	got := GroupStages(in)
	var nums []int
	for _, s := range got {
		nums = append(nums, s.Num)
	}
	if want := []int{5, 10, 100}; !reflect.DeepEqual(nums, want) {
		t.Fatalf("stage order = %v, want %v (numeric, not lexical)", nums, want)
	}
	var paths []string
	for _, s := range got[1].Scripts {
		paths = append(paths, s.Path)
	}
	if want := []string{"scripts/10_b.sql", "scripts/10_m.sql", "scripts/10_z.sql"}; !reflect.DeepEqual(paths, want) {
		t.Errorf("stage 10 scripts = %v, want %v", paths, want)
	}
	if got := GroupStages(nil); len(got) != 0 {
		t.Errorf("GroupStages(nil) = %v", got)
	}
}

func TestSnapshotData(t *testing.T) {
	t.Run("missing data dir is empty", func(t *testing.T) {
		ws := newWS(t)
		snap, err := ws.SnapshotData()
		if err != nil {
			t.Fatal(err)
		}
		if snap == nil || len(snap) != 0 {
			t.Errorf("snap = %#v, want empty non-nil", snap)
		}
	})
	t.Run("walks nested files, skips dirs", func(t *testing.T) {
		ws := newWS(t, "data/raw/a.parquet", "data/mart/deep/b.parquet", "scripts/10_a.sql")
		if err := os.MkdirAll(filepath.Join(ws.Root, "data", "stage"), 0o755); err != nil {
			t.Fatal(err)
		}
		snap, err := ws.SnapshotData()
		if err != nil {
			t.Fatal(err)
		}
		if len(snap) != 2 {
			t.Fatalf("snap = %v", snap)
		}
		for _, p := range []string{"data/raw/a.parquet", "data/mart/deep/b.parquet"} {
			fi, ok := snap[p]
			if !ok {
				t.Errorf("missing %s", p)
			}
			if fi.Size != int64(len("SELECT 1;\n")) {
				t.Errorf("%s size = %d", p, fi.Size)
			}
		}
	})
	// A COPY keeps its output file open until it ends. NTFS updates the
	// size in the directory listing late for an open file, so a snapshot
	// that read it there showed 0 B on the progress line (#120).
	t.Run("live size of a file still open for writing", func(t *testing.T) {
		ws := newWS(t)
		dir := filepath.Join(ws.Root, "data")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		f, err := os.Create(filepath.Join(dir, "tmp_slow.parquet"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.Close() }()
		const size = 1 << 20
		if _, err := f.Write(make([]byte, size)); err != nil {
			t.Fatal(err)
		}
		snap, err := ws.SnapshotData()
		if err != nil {
			t.Fatal(err)
		}
		if got := snap["data/tmp_slow.parquet"].Size; got != size {
			t.Errorf("size = %d, want %d", got, size)
		}
	})
}

func TestDiff(t *testing.T) {
	before := Snapshot{
		"data/same":     {Size: 1, ModTime: 1},
		"data/modsize":  {Size: 1, ModTime: 1},
		"data/modtime":  {Size: 1, ModTime: 1},
		"data/deleted":  {Size: 7, ModTime: 1},
		"data/a_delete": {Size: 3, ModTime: 1},
	}
	after := Snapshot{
		"data/same":    {Size: 1, ModTime: 1},
		"data/modsize": {Size: 2, ModTime: 1},
		"data/modtime": {Size: 1, ModTime: 2},
		"data/z_new":   {Size: 9, ModTime: 5},
		"data/b_new":   {Size: 4, ModTime: 5},
	}
	got := Diff(before, after)
	want := []Change{
		{Path: "data/a_delete", Op: "deleted", Size: 3},
		{Path: "data/b_new", Op: "created", Size: 4},
		{Path: "data/deleted", Op: "deleted", Size: 7},
		{Path: "data/modsize", Op: "modified", Size: 2},
		{Path: "data/modtime", Op: "modified", Size: 1},
		{Path: "data/z_new", Op: "created", Size: 9},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

func TestDiffEmptyIsNonNil(t *testing.T) {
	for name, got := range map[string][]Change{
		"nil snapshots":  Diff(nil, nil),
		"equal":          Diff(Snapshot{"a": {Size: 1}}, Snapshot{"a": {Size: 1}}),
		"empty snapshot": Diff(Snapshot{}, Snapshot{}),
	} {
		if got == nil || len(got) != 0 {
			t.Errorf("%s: got %#v, want non-nil empty slice", name, got)
		}
	}
}
