package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/monyskow/metis/internal/parquetkv"
	"github.com/monyskow/metis/internal/redact"
	"github.com/monyskow/metis/internal/workspace"
)

// Keys of the key-value metadata metis writes into Parquet files. They are
// documented in the README and docs/architecture.md.
const (
	KeyQuery         = "metis.query"
	KeyVersion       = "metis.version"
	KeyDuckDBVersion = "metis.duckdb_version"
	KeyWrittenAt     = "metis.written_at"
)

// tagParquet writes provenance metadata into the Parquet files under data/
// that a successful stage created or modified. hider is the one made
// before the stage's scripts started; the sources file is read again here
// and both are applied, as it may have changed during the stage. It
// updates changes and after to the files' new size and mtime, so the next
// stage does not report the footer rewrite as its own change.
//
// A file that cannot be tagged is logged and keeps the footer DuckDB wrote.
// It reports damaged when a file may have been left without a valid footer
// (see parquetkv.ErrDamaged); the stage must then fail.
func (r *run) tagParquet(ctx context.Context, st workspace.Stage, hider *redact.Hider, changes []workspace.Change, after *dataSnap) (damaged bool) {
	var targets []int
	for i, c := range changes {
		if c.Op != "deleted" && strings.EqualFold(filepath.Ext(c.Path), ".parquet") {
			targets = append(targets, i)
		}
	}
	if len(targets) == 0 {
		return false
	}
	query, err := stageQuery(r.ws, st, hider.With(r.hider()))
	if err != nil {
		r.sink.logf("stage %d: Parquet metadata not written: %v", st.Num, err)
		return false
	}
	pairs := []parquetkv.KeyValue{
		{Key: KeyQuery, Value: query},
		{Key: KeyVersion, Value: r.toolVersion},
		{Key: KeyDuckDBVersion, Value: r.duckdbVersion},
		{Key: KeyWrittenAt, Value: time.Now().UTC().Format(time.RFC3339)},
	}
	for _, i := range targets {
		// After CTRL+C the run should end quickly, not rewrite the footers
		// of thousands of partition files first.
		if err := ctx.Err(); err != nil {
			r.sink.logf("stage %d: Parquet metadata stopped: %v", st.Num, err)
			return damaged
		}
		if r.tagFile(ctx, &changes[i], pairs, after) {
			damaged = true
		}
	}
	return damaged
}

// tagFile writes pairs into the file of c and records its new size. It
// reports whether the file may have been left without a valid footer.
func (r *run) tagFile(ctx context.Context, c *workspace.Change, pairs []parquetkv.KeyValue, after *dataSnap) (damaged bool) {
	full := filepath.Join(r.ws.Root, filepath.FromSlash(c.Path))
	if err := parquetkv.Set(full, pairs); err != nil {
		r.sink.logf("%s: Parquet metadata not written: %v", c.Path, err)
		return errors.Is(err, parquetkv.ErrDamaged)
	}
	if err := after.refresh(ctx, c.Path, full); err != nil {
		r.sink.logf("%s: stat after writing Parquet metadata: %v", c.Path, err)
		return false
	}
	c.Size = after.files[c.Path].Size
	return false
}

// stageQuery returns the text of every script of st, each under a
// "-- script: <path>" line, with what hider hides replaced. All scripts
// are listed because the data/ diff is per stage: when scripts run at the
// same time, metis cannot tell which one wrote a file.
func stageQuery(ws *workspace.Workspace, st workspace.Stage, hider *redact.Hider) (string, error) {
	var b strings.Builder
	for _, s := range st.Scripts {
		text, err := os.ReadFile(filepath.Join(ws.Root, filepath.FromSlash(s.Path)))
		if err != nil {
			return "", err
		}
		b.WriteString("-- script: " + s.Path + "\n")
		b.WriteString(hider.Text(string(text)))
		if len(text) > 0 && text[len(text)-1] != '\n' {
			b.WriteByte('\n')
		}
	}
	return b.String(), nil
}

// refresh records the current size and mtime of the file rel at full, and
// hashes it again: it was just rewritten, so it is racy (see takeSnap) and
// needs a hash the next snapshot can compare with.
func (s *dataSnap) refresh(ctx context.Context, rel, full string) error {
	delete(s.hashes, rel)
	info, err := os.Stat(full)
	if err != nil {
		delete(s.files, rel)
		return err
	}
	s.files[rel] = workspace.FileInfo{Size: info.Size(), ModTime: info.ModTime().UnixNano()}
	h, err := hashFile(ctx, full)
	if err != nil {
		// As in takeSnap: without a hash, size and mtime alone decide.
		return nil
	}
	s.hashes[rel] = h
	return nil
}
