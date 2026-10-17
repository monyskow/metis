package runner

import (
	"crypto/sha256"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/monyskow/metis/internal/workspace"
)

// racyWindow is how close to the snapshot time a file's mtime must be for
// the file to count as racy: a rewrite of the same size could land in the
// same mtime tick and leave size and mtime unchanged. FAT stores mtime in
// 2 second steps and network shares can be coarse or a little skewed, so
// the window has some margin on top of that.
const racyWindow = 5 * time.Second

// snapshotData walks data/. It is a variable so tests can count walks.
var snapshotData = (*workspace.Workspace).SnapshotData

// dataSnap is a snapshot of data/ plus content hashes of racy files.
//
// Size and mtime catch almost every write: a write after the snapshot gets
// a newer mtime, unless the file was last written within one mtime tick of
// the snapshot. Only those racy files are hashed, so big files written long
// ago are never read.
type dataSnap struct {
	files  workspace.Snapshot
	hashes map[string][sha256.Size]byte
}

// takeSnap walks data/ and hashes racy files. prev, when not nil, is the
// snapshot this one will be compared with: a file hashed there is hashed
// here too when its size and mtime did not change, so the two hashes can be
// compared.
func takeSnap(ws *workspace.Workspace, prev *dataSnap) (*dataSnap, error) {
	now := time.Now()
	files, err := snapshotData(ws)
	if err != nil {
		return nil, err
	}
	s := &dataSnap{files: files, hashes: map[string][sha256.Size]byte{}}
	cutoff := now.Add(-racyWindow).UnixNano()
	for p, fi := range files {
		need := fi.ModTime >= cutoff
		if !need && prev != nil {
			_, hashed := prev.hashes[p]
			need = hashed && prev.files[p] == fi
		}
		if !need {
			continue
		}
		h, err := hashFile(filepath.Join(ws.Root, filepath.FromSlash(p)))
		if err != nil {
			// Unreadable or gone: fall back to size and mtime for this file.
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

func hashFile(path string) ([sha256.Size]byte, error) {
	var sum [sha256.Size]byte
	f, err := os.Open(path)
	if err != nil {
		return sum, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return sum, err
	}
	copy(sum[:], h.Sum(nil))
	return sum, nil
}
