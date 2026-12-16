// Package workspace implements the workspace folder convention: an optional
// sources.sql, numbered scripts grouped into stages, and the data/ tree.
package workspace

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const (
	ScriptsDir = "scripts"
	DataDir    = "data"
	LogsDir    = "logs"
	TempDir    = "tmp"
	// ExtensionsDir holds DuckDB extensions the user adds by hand, in
	// DuckDB's layout v<duckdb version>/<platform>/. Every engine metis
	// starts for the workspace looks there after the tool folder.
	ExtensionsDir = "extensions"
)

// Workspace is the folder metis works in. Any folder is one; sources.sql,
// scripts/ and data/ are optional.
type Workspace struct {
	Root string
}

// IsIOError reports whether err is a file system error other than a missing
// file: permission denied, an I/O error, too many open files. Workspace
// functions return those as *fs.PathError with the real cause. Every other
// error they return is about the arguments or the workspace contents (no
// such folder, missing sources file, unknown script). Callers use this to
// tell exit code 1 from 2.
func IsIOError(err error) bool {
	var pe *fs.PathError
	return errors.As(err, &pe) && !errors.Is(err, fs.ErrNotExist)
}

// Open returns the workspace in dir, which must be an existing folder. A
// folder that cannot be read gives the real error.
func Open(dir string) (*Workspace, error) {
	root, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	// Stat before ReadDir: on Windows, ReadDir on a file fails with an error
	// that matches fs.ErrNotExist, which would hide "is not a folder".
	st, err := os.Stat(root)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("workspace folder %s does not exist", root)
	case err != nil:
		return nil, err // permission or I/O error: keep the real cause
	case !st.IsDir():
		return nil, fmt.Errorf("workspace %s is not a folder", root)
	}
	if _, err := os.ReadDir(root); err != nil {
		return nil, err // permission or I/O error: keep the real cause
	}
	return &Workspace{Root: root}, nil
}

// SourcesFile returns the workspace-relative init file for env:
// sources.sql when env is empty, sources.<env>.sql otherwise. A missing
// sources.sql is fine and gives "", no init file, unless the folder has
// sources.<env>.sql files: a deployed workspace that carries only those
// and runs without -env would run without its connections, which is
// likely a mistake, so that is an error. A missing sources.<env>.sql is
// always an error.
func (w *Workspace) SourcesFile(env string) (string, error) {
	name := "sources.sql"
	if env != "" {
		if strings.ContainsAny(env, `/\.'`) {
			return "", fmt.Errorf("invalid env name %q", env)
		}
		name = "sources." + env + ".sql"
	}
	_, err := os.Stat(filepath.Join(w.Root, name))
	switch {
	case err == nil:
		return name, nil
	case !errors.Is(err, fs.ErrNotExist):
		return "", err // permission or I/O error: keep the real cause
	case env != "":
		return "", fmt.Errorf("%s not found in %s", name, w.Root)
	}
	envs, err := w.envSources()
	if err != nil {
		return "", err
	}
	if len(envs) > 0 {
		return "", fmt.Errorf("no sources.sql in %s, only %s: pick one with -env",
			w.Root, strings.Join(envs, ", "))
	}
	return "", nil
}

// envSources lists the sources.<env>.sql files in the root, sorted.
func (w *Workspace) envSources() ([]string, error) {
	entries, err := os.ReadDir(w.Root)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if ok, _ := filepath.Match("sources.?*.sql", e.Name()); ok && !e.IsDir() {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out, nil
}

// Script is one SQL file. Path is workspace-relative with forward slashes.
type Script struct {
	Path  string
	Name  string
	Stage int
}

// Stage is the scripts sharing a numeric prefix. They may run concurrently.
type Stage struct {
	Num     int
	Scripts []Script
}

var stagePrefix = regexp.MustCompile(`^(\d+)_`)

// Scripts returns the scripts to run. With no paths it takes every .sql file
// directly in scripts/. Paths are relative to the workspace root.
func (w *Workspace) Scripts(paths []string) ([]Script, error) {
	if len(paths) == 0 {
		// filepath.Glob would hide an unreadable scripts/ as "no scripts".
		entries, err := os.ReadDir(filepath.Join(w.Root, ScriptsDir))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err // permission or I/O error: keep the real cause
		}
		for _, e := range entries {
			if ok, _ := filepath.Match("*.sql", e.Name()); ok {
				paths = append(paths, filepath.Join(ScriptsDir, e.Name()))
			}
		}
	}
	var out []Script
	seen := map[string]bool{}
	for _, p := range paths {
		s, err := w.script(p)
		if err != nil {
			return nil, err
		}
		// The same script twice would run as two processes writing one file.
		if !seen[s.Path] {
			seen[s.Path] = true
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no scripts in %s", filepath.Join(w.Root, ScriptsDir))
	}
	return out, nil
}

func (w *Workspace) script(p string) (Script, error) {
	abs := p
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(w.Root, p)
	}
	rel, err := filepath.Rel(w.Root, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return Script{}, fmt.Errorf("%s is outside the workspace", p)
	}
	st, err := os.Stat(abs)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return Script{}, err // permission or I/O error: keep the real cause
	}
	if err != nil || st.IsDir() {
		return Script{}, fmt.Errorf("script %s not found", p)
	}
	name := filepath.Base(abs)
	m := stagePrefix.FindStringSubmatch(name)
	if m == nil {
		return Script{}, fmt.Errorf("script %s has no numeric stage prefix (like 10_name.sql)", p)
	}
	stage, err := strconv.Atoi(m[1])
	if err != nil {
		return Script{}, fmt.Errorf("script %s: bad stage prefix: %w", p, err)
	}
	return Script{
		Path:  filepath.ToSlash(rel),
		Name:  strings.TrimSuffix(name, filepath.Ext(name)),
		Stage: stage,
	}, nil
}

// GroupStages groups scripts by stage, stages ascending, scripts by name.
func GroupStages(scripts []Script) []Stage {
	byNum := map[int][]Script{}
	for _, s := range scripts {
		byNum[s.Stage] = append(byNum[s.Stage], s)
	}
	stages := make([]Stage, 0, len(byNum))
	for n, ss := range byNum {
		sort.Slice(ss, func(i, j int) bool { return ss[i].Path < ss[j].Path })
		stages = append(stages, Stage{Num: n, Scripts: ss})
	}
	sort.Slice(stages, func(i, j int) bool { return stages[i].Num < stages[j].Num })
	return stages
}

// FileInfo is what a snapshot records about one file.
type FileInfo struct {
	Size    int64
	ModTime int64 // unix nanoseconds
}

// Snapshot maps workspace-relative paths under data/ to file info.
type Snapshot map[string]FileInfo

// SnapshotData walks data/. A missing data/ is an empty snapshot.
func (w *Workspace) SnapshotData() (Snapshot, error) {
	snap := Snapshot{}
	root := filepath.Join(w.Root, DataDir)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) && path == root {
				return filepath.SkipDir
			}
			// Files can vanish while a script rewrites them.
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		// Not d.Info(): on Windows it is the size in the directory listing,
		// which NTFS updates late for a file another process holds open, so
		// a running COPY would show 0 B. Lstat asks the file itself and, like
		// d.Info(), does not follow symlinks.
		info, err := os.Lstat(path)
		if err != nil {
			// DuckDB renames tmp_ files when a COPY ends, so a file seen by
			// the walk can be gone by now.
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		rel, _ := filepath.Rel(w.Root, path)
		snap[filepath.ToSlash(rel)] = FileInfo{Size: info.Size(), ModTime: info.ModTime().UnixNano()}
		return nil
	})
	return snap, err
}

// Change is one file created, modified or deleted between two snapshots.
type Change struct {
	Path string `json:"path"`
	Op   string `json:"op"`
	Size int64  `json:"size"`
}

// Diff lists changes from before to after, sorted by path.
func Diff(before, after Snapshot) []Change {
	out := []Change{}
	for p, a := range after {
		b, ok := before[p]
		switch {
		case !ok:
			out = append(out, Change{Path: p, Op: "created", Size: a.Size})
		case a != b:
			out = append(out, Change{Path: p, Op: "modified", Size: a.Size})
		}
	}
	for p, b := range before {
		if _, ok := after[p]; !ok {
			out = append(out, Change{Path: p, Op: "deleted", Size: b.Size})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}
