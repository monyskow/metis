package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/monyskow/metis/internal/parquetkv"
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
// that a successful stage created or modified. It then updates changes and
// after to the files' new size and mtime, so the next stage does not report
// the footer rewrite as its own change. A file that cannot be tagged is
// logged and left as DuckDB wrote it: its data is fine, only the metadata
// is missing.
func (r *run) tagParquet(ctx context.Context, st workspace.Stage, changes []workspace.Change, after *dataSnap) {
	var targets []int
	for i, c := range changes {
		if c.Op != "deleted" && strings.EqualFold(filepath.Ext(c.Path), ".parquet") {
			targets = append(targets, i)
		}
	}
	if len(targets) == 0 {
		return
	}
	query, err := r.stageQuery(st)
	if err != nil {
		r.sink.logf("stage %d: Parquet metadata not written: %v", st.Num, err)
		return
	}
	pairs := []parquetkv.KeyValue{
		{Key: KeyQuery, Value: query},
		{Key: KeyVersion, Value: r.toolVersion},
		{Key: KeyDuckDBVersion, Value: r.duckdbVersion},
		{Key: KeyWrittenAt, Value: time.Now().UTC().Format(time.RFC3339)},
	}
	for _, i := range targets {
		c := &changes[i]
		full := filepath.Join(r.ws.Root, filepath.FromSlash(c.Path))
		if err := parquetkv.Set(full, pairs); err != nil {
			r.sink.logf("%s: Parquet metadata not written: %v", c.Path, err)
			continue
		}
		if err := after.refresh(ctx, c.Path, full); err != nil {
			r.sink.logf("%s: stat after writing Parquet metadata: %v", c.Path, err)
			continue
		}
		c.Size = after.files[c.Path].Size
	}
}

// stageQuery returns the text of every script of st, each under a
// "-- script: <path>" line, with secrets hidden. All scripts are listed
// because the data/ diff is per stage: when scripts run at the same time,
// metis cannot tell which one wrote a file.
func (r *run) stageQuery(st workspace.Stage) (string, error) {
	hider := r.hider()
	var b strings.Builder
	for _, s := range st.Scripts {
		text, err := os.ReadFile(filepath.Join(r.ws.Root, filepath.FromSlash(s.Path)))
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
