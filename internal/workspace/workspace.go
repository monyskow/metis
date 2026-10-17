// Package workspace implements the workspace folder convention: sources.sql,
// numbered scripts grouped into stages, and the data/ tree.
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
)

// Workspace is a folder with sources.sql at its root.
type Workspace struct {
	Root string
}

// Open checks that dir is a workspace.
func Open(dir string) (*Workspace, error) {
	root, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	// A deployed workspace may carry only sources.<env>.sql.
	if m, _ := filepath.Glob(filepath.Join(root, "sources*.sql")); len(m) == 0 {
		return nil, fmt.Errorf("%s is not a workspace: no sources.sql (create one with metis init)", root)
	}
	return &Workspace{Root: root}, nil
}

// SourcesFile returns the workspace-relative init file for env: sources.sql
// when env is empty, sources.<env>.sql otherwise.
func (w *Workspace) SourcesFile(env string) (string, error) {
	name := "sources.sql"
	if env != "" {
		if strings.ContainsAny(env, `/\.'`) {
			return "", fmt.Errorf("invalid env name %q", env)
		}
		name = "sources." + env + ".sql"
	}
	if _, err := os.Stat(filepath.Join(w.Root, name)); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("%s not found in %s", name, w.Root)
		}
		return "", err // permission or I/O error: keep the real cause
	}
	return name, nil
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
		matches, err := filepath.Glob(filepath.Join(w.Root, ScriptsDir, "*.sql"))
		if err != nil {
			return nil, err
		}
		for _, m := range matches {
			rel, _ := filepath.Rel(w.Root, m)
			paths = append(paths, rel)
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
		info, err := d.Info()
		if err != nil {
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
