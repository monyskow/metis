package runner

import (
	"context"
	"crypto/sha256"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/monyskow/metis/internal/workspace"
)

// racyWindow is how close to a snapshot's time a file's mtime must be for
// the file to count as racy: a rewrite of the same size could land in the
// same mtime tick and leave size and mtime unchanged. FAT stores mtime in
// 2 second steps and network shares can be coarse, so the window has some
// margin on top of that.
//
// The snapshot time comes from the local clock, while mtimes on a network
// share come from the server's clock. A server ahead of the local clock is
// fine (future mtimes are racy). A server behind it by more than the window
// can make a fresh file look old, and a same-size rewrite within one mtime
// tick then goes unnoticed. Hashing every file would close that gap but
// would read all of data/ at every stage boundary.
const racyWindow = 5 * time.Second

// dataSnap is a snapshot of data/ plus content hashes of racy files.
//
// Size and mtime catch almost every write: a write after the snapshot gets
// a newer mtime, unless the file was last written within one mtime tick of
// the snapshot. Only those racy files are hashed, so big files written long
// ago are never read.
type dataSnap struct {
	at     time.Time // local time when the walk started
	files  workspace.Snapshot
	hashes map[string][sha256.Size]byte
}

// takeSnap walks data/ and hashes racy files. prev, when not nil, is the
// snapshot this one will be compared with. A file hashed there is hashed
// here too when its size and mtime did not change and it was racy relative
// to prev's time, so the two hashes can be compared. A file that was not
// racy at prev's time cannot have been rewritten without a new mtime, so the
// chain ends after one boundary.
//
// Once ctx is done no more files are hashed; the walk itself is cheap and
// still completes.
func (r *run) takeSnap(ctx context.Context, prev *dataSnap) (*dataSnap, error) {
	now := time.Now()
	files, err := r.walk(r.ws)
	if err != nil {
		return nil, err
	}
	s := &dataSnap{at: now, files: files, hashes: map[string][sha256.Size]byte{}}
	cutoff := now.Add(-racyWindow).UnixNano()
	for p, fi := range files {
		if ctx.Err() != nil {
			break
		}
		need := fi.ModTime >= cutoff
		if !need && prev != nil {
			_, hashed := prev.hashes[p]
			need = hashed && prev.files[p] == fi &&
				fi.ModTime >= prev.at.Add(-racyWindow).UnixNano()
		}
		if !need {
			continue
		}
		h, err := hashFile(ctx, filepath.Join(r.ws.Root, filepath.FromSlash(p)))
		if err != nil {
			// Unreadable, gone or cancelled: size and mtime only for this file.
			continue
		}
		s.hashes[p] = h
	}
	return s, nil
}

// diffSnaps lists changes from before to after. On top of size and mtime it
// reports a file as modified when both snapshots hashed it and the hashes
// differ.
func diffSnaps(before, after *dataSnap) []workspace.Change {
	out := workspace.Diff(before.files, after.files)
	added := false
	for p, ha := range after.hashes {
		hb, ok := before.hashes[p]
		if !ok || ha == hb || before.files[p] != after.files[p] {
			continue // no hash to compare, or Diff already saw the change
		}
		out = append(out, workspace.Change{Path: p, Op: "modified", Size: after.files[p].Size})
		added = true
	}
	if added {
		sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	}
	return out
}

func hashFile(ctx context.Context, path string) ([sha256.Size]byte, error) {
	var sum [sha256.Size]byte
	f, err := os.Open(path)
	if err != nil {
		return sum, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, ctxReader{ctx, f}); err != nil {
		return sum, err
	}
	copy(sum[:], h.Sum(nil))
	return sum, nil
}

// ctxReader stops reading once ctx is done, so a cancelled run does not
// finish hashing a big file.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}
