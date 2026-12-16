// Package runner executes workspace scripts stage by stage, one DuckDB
// process per script, and records a log and a JSON run report.
package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/monyskow/metis/internal/lineout"
	"github.com/monyskow/metis/internal/redact"
	"github.com/monyskow/metis/internal/workspace"
)

// Engine is the part of engine.Engine the runner needs.
type Engine interface {
	Command(ctx context.Context, dir string, args ...string) *exec.Cmd
	Preamble(tempDir string) string
}

// Options configure one run.
type Options struct {
	Env      string   // picks sources.<env>.sql; sources.sql is optional without it
	Parallel int      // max scripts at once inside a stage; 0 = default
	Stages   []int    // only these stages; empty = all
	Paths    []string // only these scripts; empty = scripts/*.sql
	Out      io.Writer
	// Progress, when not nil, gets a line redrawn in place while a stage
	// runs: bytes written under data/ and elapsed time. It is meant for a
	// terminal; the caller leaves it nil otherwise. The log and the report
	// never get it.
	Progress io.Writer
	// Hide lists values replaced by redact.Hidden in all engine output,
	// stdout, the log, everywhere: the secrets the engine gets in its
	// environment.
	Hide []string

	ToolVersion   string
	DuckDBVersion string
	Platform      string

	// snapshot walks data/; nil means workspace.SnapshotData. Tests set it
	// to count walks.
	snapshot func(*workspace.Workspace) (workspace.Snapshot, error)
	// progressEvery is how often the Progress line is redrawn; 0 means
	// defaultProgressEvery. Tests make it short.
	progressEvery time.Duration
}

// Statuses of runs, stages and scripts. They appear in the log and the JSON
// report and are part of the stable format.
const (
	StatusOK        = "ok"
	StatusFailed    = "failed"
	StatusSkipped   = "skipped"
	StatusCancelled = "cancelled"
)

// SchemaVersion is the version of the JSON report format. Adding a key keeps
// it; renaming or removing a key, or changing a value's type or meaning,
// bumps it. The format is described in docs/architecture.md ("Stable
// interface") and pinned by testdata/report-schema.golden.
const SchemaVersion = 1

// Report is written to logs/run-<ts>.json.
type Report struct {
	SchemaVersion int           `json:"schema_version"`
	ToolVersion   string        `json:"tool_version"`
	DuckDBVersion string        `json:"duckdb_version"`
	Platform      string        `json:"platform"`
	Workspace     string        `json:"workspace"`
	Sources       string        `json:"sources"` // "" when there is no sources file
	Status        string        `json:"status"`
	Start         time.Time     `json:"start"`
	End           time.Time     `json:"end"`
	Log           string        `json:"log"`
	Stages        []StageReport `json:"stages"`

	path string
}

// StageReport covers one stage. Data changes are recorded per stage because
// scripts inside a stage run at the same time.
type StageReport struct {
	Stage       int                `json:"stage"`
	Status      string             `json:"status"`
	Start       time.Time          `json:"start"`
	End         time.Time          `json:"end"`
	Scripts     []ScriptReport     `json:"scripts"`
	DataChanges []workspace.Change `json:"data_changes"`
}

// ScriptReport covers one script.
type ScriptReport struct {
	Script     string    `json:"script"`
	Status     string    `json:"status"`
	ExitCode   int       `json:"exit_code"`
	Start      time.Time `json:"start,omitzero"`
	End        time.Time `json:"end,omitzero"`
	DurationMS int64     `json:"duration_ms"`
}

// Path returns where the JSON report was written.
func (r *Report) Path() string { return r.path }

// DefaultParallel is the number of CPUs, capped at 4.
func DefaultParallel() int {
	return min(runtime.NumCPU(), 4)
}

// ErrUsage marks errors from Run caused by bad arguments or workspace
// contents (missing sources file, no matching scripts), as opposed to I/O
// errors. Test with errors.Is.
var ErrUsage = errors.New("usage error")

// usageError keeps the original message, unlike errors.Join, and matches
// both ErrUsage and the wrapped error.
type usageError struct{ err error }

func (e usageError) Error() string   { return e.err.Error() }
func (e usageError) Unwrap() []error { return []error{e.err, ErrUsage} }

// argError marks a workspace error as a usage error, unless it is a file
// system error (see workspace.IsIOError).
func argError(err error) error {
	if workspace.IsIOError(err) {
		return err
	}
	return usageError{err}
}

// Validate checks the arguments in opt against the workspace (sources file,
// scripts, stage filter) without running anything, so a caller can report
// bad arguments before it looks for the engine. Run does the same checks.
// Errors caused by the arguments match ErrUsage.
func Validate(ws *workspace.Workspace, opt Options) error {
	_, _, err := plan(ws, opt)
	return err
}

// plan returns the sources file and the stages to run.
func plan(ws *workspace.Workspace, opt Options) (string, []workspace.Stage, error) {
	sources, err := ws.SourcesFile(opt.Env)
	if err != nil {
		return "", nil, argError(err)
	}
	scripts, err := ws.Scripts(opt.Paths)
	if err != nil {
		return "", nil, argError(err)
	}
	stages := filterStages(workspace.GroupStages(scripts), opt.Stages)
	if len(stages) == 0 {
		return "", nil, usageError{errors.New("no scripts match the stage filter")}
	}
	for _, s := range scripts {
		if strings.Contains(s.Path, "'") {
			return "", nil, usageError{fmt.Errorf("script path %s contains a quote", s.Path)}
		}
	}
	return sources, stages, nil
}

// Run executes the workspace. It returns an error only when the run could not
// start or the report could not be written; script failures are in the
// report's Status. Errors caused by the arguments match ErrUsage.
func Run(ctx context.Context, eng Engine, ws *workspace.Workspace, opt Options) (*Report, error) {
	if opt.Out == nil {
		opt.Out = io.Discard
	}
	if opt.Parallel <= 0 {
		opt.Parallel = DefaultParallel()
	}
	sources, stages, err := plan(ws, opt)
	if err != nil {
		return nil, err
	}
	// COPY TO does not create folders, and data/ is usually not versioned.
	dirs := append([]string{workspace.LogsDir, workspace.TempDir}, workspace.DataDirs...)
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(ws.Root, filepath.FromSlash(d)), 0o755); err != nil {
			return nil, err
		}
	}

	start := time.Now()
	logFile, base, err := createLog(filepath.Join(ws.Root, workspace.LogsDir), start)
	if err != nil {
		return nil, err
	}
	defer func() { _ = logFile.Close() }()

	rep := &Report{
		SchemaVersion: SchemaVersion,
		ToolVersion:   opt.ToolVersion,
		DuckDBVersion: opt.DuckDBVersion,
		Platform:      opt.Platform,
		Workspace:     ws.Root,
		Sources:       sources,
		Status:        StatusOK,
		Start:         start,
		Log:           filepath.ToSlash(filepath.Join(workspace.LogsDir, base+".log")),
		path:          filepath.Join(ws.Root, workspace.LogsDir, base+".json"),
	}
	prog := newProgress(opt)
	r := &run{
		eng:      eng,
		ws:       ws,
		sources:  sources,
		sink:     sink{lineout.NewSink(io.MultiWriter(prog.wrap(opt.Out), logFile))},
		progress: prog,
		par:      opt.Parallel,
		walk:     opt.snapshot,
		hide:     opt.Hide,

		toolVersion:   opt.ToolVersion,
		duckdbVersion: opt.DuckDBVersion,
	}
	if r.walk == nil {
		r.walk = (*workspace.Workspace).SnapshotData
	}
	shown := sources
	if shown == "" {
		shown = "none"
	}
	r.sink.logf("run %s in %s, sources %s, %d stage(s), parallel %d",
		base, ws.Root, shown, len(stages), opt.Parallel)

	// The snapshot after one stage is the snapshot before the next one:
	// nothing runs in between, so data/ is walked once per stage boundary.
	var snap *dataSnap
	for _, st := range stages {
		if rep.Status != StatusOK {
			rep.Stages = append(rep.Stages, skippedStage(st))
			continue
		}
		var sr StageReport
		sr, snap = r.stage(ctx, st, snap)
		rep.Stages = append(rep.Stages, sr)
		if sr.Status != StatusOK {
			rep.Status = sr.Status
		}
	}
	rep.End = time.Now()
	r.sink.logf("run %s %s in %s, report %s", base, rep.Status,
		rep.End.Sub(rep.Start).Round(time.Millisecond), filepath.ToSlash(filepath.Join(workspace.LogsDir, base+".json")))

	if err := writeReport(rep); err != nil {
		return rep, err
	}
	return rep, nil
}

type run struct {
	eng     Engine
	ws      *workspace.Workspace
	sources string
	sink    sink
	par     int
	walk    func(*workspace.Workspace) (workspace.Snapshot, error)
	hide    []string // Options.Hide

	progress *progress // nil without Options.Progress

	// For the Parquet metadata, see tagParquet.
	toolVersion   string
	duckdbVersion string
}

// stage runs one stage. before is the snapshot of data/ taken at the end of
// the previous stage, or nil to take a fresh one. It returns the snapshot
// taken after the stage, nil when that failed.
func (r *run) stage(ctx context.Context, st workspace.Stage, before *dataSnap) (StageReport, *dataSnap) {
	sr := StageReport{Stage: st.Num, Status: StatusOK, Start: time.Now()}
	r.sink.logf("stage %d: %d script(s)", st.Num, len(st.Scripts))
	// Read the sources file before the scripts can change it, so its
	// literals at this point are hidden in the Parquet metadata too.
	stageHider := r.hider()

	if before == nil {
		var err error
		// On error before stays nil: a partial snapshot would report bogus
		// changes.
		if before, err = r.takeSnap(ctx, nil); err != nil {
			r.sink.logf("stage %d: snapshot of data/ failed: %v", st.Num, err)
		}
	}
	stopProgress := r.watchProgress(st.Num, sr.Start, before)

	sr.Scripts = make([]ScriptReport, len(st.Scripts))
	var stop atomic.Bool
	sem := make(chan struct{}, r.par)
	var wg sync.WaitGroup
	for i, s := range st.Scripts {
		sem <- struct{}{}
		if stop.Load() || ctx.Err() != nil {
			<-sem
			sr.Scripts[i] = ScriptReport{Script: s.Path, Status: StatusSkipped, ExitCode: -1}
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			res := r.script(ctx, s)
			if res.Status != StatusOK {
				stop.Store(true)
			}
			sr.Scripts[i] = res
		}()
	}
	wg.Wait()

	for _, s := range sr.Scripts {
		if s.Status == StatusCancelled || (ctx.Err() != nil && s.Status != StatusOK) {
			sr.Status = StatusCancelled
			break
		}
		if s.Status != StatusOK {
			sr.Status = StatusFailed
		}
	}

	after, err := r.takeSnap(ctx, before)
	if err != nil {
		r.sink.logf("stage %d: snapshot of data/ failed: %v", st.Num, err)
	} else if before != nil {
		sr.DataChanges = diffSnaps(before, after)
	}
	// Only a stage that ended ok: a failed script may have left a file
	// half written.
	if sr.Status == StatusOK && sr.DataChanges != nil {
		if r.tagParquet(ctx, st, stageHider, sr.DataChanges, after) {
			sr.Status = StatusFailed
		}
	}
	stopProgress()
	sr.End = time.Now()
	// DataChanges is nil, not empty, when a snapshot failed: the report
	// then says null, and the log must not claim zero changes.
	changes := "data changes not measured"
	if sr.DataChanges != nil {
		changes = fmt.Sprintf("%d data file(s) changed", len(sr.DataChanges))
	}
	r.sink.logf("stage %d %s in %s, %s",
		st.Num, sr.Status, sr.End.Sub(sr.Start).Round(time.Millisecond), changes)
	return sr, after
}

func (r *run) script(ctx context.Context, s workspace.Script) ScriptReport {
	res := ScriptReport{Script: s.Path, Start: time.Now()}
	r.sink.logf("start %s", s.Path)

	out := lineout.NewPrefixer(r.sink.Sink, "["+s.Name+"] ")
	// sources.sql is read for its literals right before each engine starts,
	// as each engine reads it again and it may have changed during the run.
	// One writer for both streams: exec then gives the engine one pipe for
	// stdout and stderr, so errors stay in order with the markers.
	hide := r.hider().Writer(out)
	cmd := r.eng.Command(ctx, r.ws.Root)
	cmd.Stdin = strings.NewReader(r.input(s))
	cmd.Stdout, cmd.Stderr = hide, hide
	err := cmd.Run()
	hide.Flush()
	out.Flush()

	res.End = time.Now()
	res.DurationMS = res.End.Sub(res.Start).Milliseconds()
	var exitErr *exec.ExitError
	switch {
	case err == nil:
		res.Status = StatusOK
	case ctx.Err() != nil:
		res.Status, res.ExitCode = StatusCancelled, -1
	case errors.As(err, &exitErr):
		res.Status, res.ExitCode = StatusFailed, exitErr.ExitCode()
	default:
		res.Status, res.ExitCode = StatusFailed, -1
		r.sink.logf("%s: %v", s.Path, err)
	}
	r.sink.logf("%s %s (exit %d) in %s", res.Status, s.Path, res.ExitCode,
		res.End.Sub(res.Start).Round(time.Millisecond))
	return res
}

// watchProgress starts the progress line for a stage, measured against
// before. The returned func stops it and clears the line.
func (r *run) watchProgress(stage int, start time.Time, before *dataSnap) (stop func()) {
	if r.progress == nil {
		return func() {}
	}
	var baseline workspace.Snapshot
	if before != nil {
		baseline = before.files
	}
	walk := func() (workspace.Snapshot, error) { return r.walk(r.ws) }
	return r.progress.watch(stage, start, baseline, walk)
}

// hider hides the literals of the sources file, read now, and the secret
// values the engine gets.
func (r *run) hider() *redact.Hider {
	var files []redact.File
	if r.sources != "" {
		files = append(files, redact.File{Label: r.sources, Path: filepath.Join(r.ws.Root, r.sources)})
	}
	return redact.New(files...).WithValues(r.hide...)
}

// input is what the DuckDB process reads on stdin. sources.sql, when there
// is one, is read before .echo is turned on, so connection strings never
// reach the log, and between redact markers, so DuckDB errors that quote it
// are hidden too.
func (r *run) input(s workspace.Script) string {
	tmp := filepath.Join(r.ws.Root, workspace.TempDir)
	in := r.eng.Preamble(tmp)
	if r.sources != "" {
		in += redact.Wrap(r.sources, ".read '"+r.sources+"'\n")
	}
	return in +
		".timer on\n" +
		".echo on\n" +
		".read '" + s.Path + "'\n"
}

func filterStages(stages []workspace.Stage, only []int) []workspace.Stage {
	if len(only) == 0 {
		return stages
	}
	keep := map[int]bool{}
	for _, n := range only {
		keep[n] = true
	}
	var out []workspace.Stage
	for _, s := range stages {
		if keep[s.Num] {
			out = append(out, s)
		}
	}
	return out
}

func skippedStage(st workspace.Stage) StageReport {
	sr := StageReport{Stage: st.Num, Status: StatusSkipped}
	for _, s := range st.Scripts {
		sr.Scripts = append(sr.Scripts, ScriptReport{Script: s.Path, Status: StatusSkipped, ExitCode: -1})
	}
	return sr
}

// createLog opens logs/run-<ts>.log, adding a counter when two runs start in
// the same second.
func createLog(dir string, t time.Time) (*os.File, string, error) {
	ts := t.Format("20060102-150405")
	for i := 1; ; i++ {
		base := "run-" + ts
		if i > 1 {
			base = fmt.Sprintf("%s-%d", base, i)
		}
		f, err := os.OpenFile(filepath.Join(dir, base+".log"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err == nil {
			return f, base, nil
		}
		if !errors.Is(err, os.ErrExist) || i > 100 {
			return nil, "", err
		}
	}
}

func writeReport(rep *Report) error {
	b, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(rep.path, append(b, '\n'), 0o644)
}
