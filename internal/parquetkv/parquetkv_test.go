package parquetkv

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The files in testdata were written by DuckDB 2.0.1:
//
//	plain.parquet    nested columns, 4 row groups, no key-value metadata
//	with-kv.parquet  KV_METADATA {owner: 'team-a', 'metis.version': 'old'}

// copyFixture copies testdata/name to a temp folder and returns its path.
func copyFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// readKV returns the key-value metadata of the file at p, as key=value.
func readKV(t *testing.T, p string) []string {
	t.Helper()
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	footer, _, err := readFooter(f)
	if err != nil {
		t.Fatal(err)
	}
	fields, err := splitFields(footer)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := mergeKV(fields, nil)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		r := &reader{b: e.raw}
		var lastID int16
		value := "<none>"
		for {
			id, typ, err := r.fieldHeader(lastID)
			if err != nil {
				t.Fatal(err)
			}
			if typ == typeStop {
				break
			}
			b, err := r.binary()
			if err != nil {
				t.Fatal(err)
			}
			if id == 2 {
				value = string(b)
			}
			lastID = id
		}
		out = append(out, e.key+"="+value)
	}
	return out
}

func TestSetKeepsDataAndOtherFields(t *testing.T) {
	p := copyFixture(t, "plain.parquet")
	before, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	oldLen := int(binary.LittleEndian.Uint32(before[len(before)-8:]))
	dataEnd := len(before) - 8 - oldLen

	if err := Set(p, []KeyValue{{"metis.query", "SELECT 1;\n-- é"}}); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before[:dataEnd], after[:dataEnd]) {
		t.Fatal("bytes before the footer changed")
	}
	if !bytes.HasSuffix(after, []byte(magic)) {
		t.Fatal("no PAR1 at the end")
	}
	if got := readKV(t, p); strings.Join(got, "|") != "metis.query=SELECT 1;\n-- é" {
		t.Fatalf("kv = %q", got)
	}

	// Every field but key_value_metadata is copied as it was.
	oldFields, err := splitFields(before[dataEnd : dataEnd+oldLen])
	if err != nil {
		t.Fatal(err)
	}
	newLen := int(binary.LittleEndian.Uint32(after[len(after)-8:]))
	newFields, err := splitFields(after[len(after)-8-newLen : len(after)-8])
	if err != nil {
		t.Fatal(err)
	}
	var kept []field
	for _, f := range newFields {
		if f.id != kvField {
			kept = append(kept, f)
		}
	}
	if len(kept) != len(oldFields) {
		t.Fatalf("%d fields kept, want %d", len(kept), len(oldFields))
	}
	for i := range kept {
		if kept[i].id != oldFields[i].id || !bytes.Equal(kept[i].value, oldFields[i].value) {
			t.Fatalf("field %d changed", oldFields[i].id)
		}
	}
}

func TestSetKeepsOtherKeysAndReplacesOwn(t *testing.T) {
	p := copyFixture(t, "with-kv.parquet")
	if err := Set(p, []KeyValue{{"metis.version", "v1.2.3"}, {"metis.query", "q"}}); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(readKV(t, p), "|")
	if got != "owner=team-a|metis.version=v1.2.3|metis.query=q" {
		t.Fatalf("kv = %s", got)
	}

	// A second, shorter write must leave a valid file, not a stale tail.
	if err := Set(p, []KeyValue{{"metis.version", "v1"}, {"metis.query", ""}}); err != nil {
		t.Fatal(err)
	}
	got = strings.Join(readKV(t, p), "|")
	if got != "owner=team-a|metis.version=v1|metis.query=" {
		t.Fatalf("kv after second write = %s", got)
	}
}

func TestSetManyKeys(t *testing.T) {
	p := copyFixture(t, "plain.parquet")
	var pairs []KeyValue
	for i := range 20 {
		pairs = append(pairs, KeyValue{Key: "k" + string(rune('a'+i)), Value: strings.Repeat("v", 200)})
	}
	if err := Set(p, pairs); err != nil {
		t.Fatal(err)
	}
	if got := readKV(t, p); len(got) != 20 {
		t.Fatalf("%d keys, want 20", len(got))
	}
}

func TestSetRejectsNonParquet(t *testing.T) {
	cases := map[string][]byte{
		"text":      []byte("hello, this is not a parquet file at all"),
		"encrypted": append([]byte("PARE0000"), []byte("\x04\x00\x00\x00PARE")...),
		"bad-len":   []byte("PAR1\xff\xff\xff\x00PAR1"),
		"tiny":      []byte("PAR1"),
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "x.parquet")
			if err := os.WriteFile(p, content, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := Set(p, []KeyValue{{"k", "v"}}); err == nil {
				t.Fatal("no error")
			}
			after, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(after, content) {
				t.Fatal("file changed after an error")
			}
		})
	}
}

// TestSetReadByDuckDB checks the result with the duckdb on PATH, when there
// is one: the rows still read and parquet_kv_metadata shows the keys.
func TestSetReadByDuckDB(t *testing.T) {
	duckdb, err := exec.LookPath("duckdb")
	if err != nil {
		t.Skip("no duckdb on PATH")
	}
	p := copyFixture(t, "with-kv.parquet")
	if err := Set(p, []KeyValue{{"metis.query", "it's"}}); err != nil {
		t.Fatal(err)
	}
	q := "SELECT (SELECT sum(x) FROM '" + filepath.ToSlash(p) + "') || ',' || " +
		"string_agg(decode(key) || '=' || decode(value), ',' ORDER BY decode(key)) " +
		"FROM parquet_kv_metadata('" + filepath.ToSlash(p) + "')"
	out, err := exec.Command(duckdb, "-no-agent", "-list", "-noheader", "-c", q).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != "42,metis.query=it's,metis.version=old,owner=team-a" {
		t.Fatalf("duckdb says %q", got)
	}
}

// memFile is a file in memory whose writes and truncates fail on demand.
type memFile struct {
	b             []byte
	writes        int          // WriteAt calls so far
	failWrite     map[int]bool // fail the n-th WriteAt, counting from 1
	failTruncates bool
}

func (m *memFile) ReadAt(p []byte, off int64) (int, error) {
	if off >= int64(len(m.b)) {
		return 0, errShort
	}
	n := copy(p, m.b[off:])
	if n < len(p) {
		return n, errShort
	}
	return n, nil
}

// WriteAt writes half of p before it fails, like a disk that fills up.
func (m *memFile) WriteAt(p []byte, off int64) (int, error) {
	m.writes++
	if m.failWrite[m.writes] {
		p = p[:len(p)/2]
	}
	if end := int(off) + len(p); end > len(m.b) {
		m.b = append(m.b, make([]byte, end-len(m.b))...)
	}
	copy(m.b[off:], p)
	if m.failWrite[m.writes] {
		return len(p), errors.New("no space left on device")
	}
	return len(p), nil
}

func (m *memFile) Truncate(size int64) error {
	if m.failTruncates {
		return errors.New("truncate failed")
	}
	if int(size) <= len(m.b) {
		m.b = m.b[:size]
		return nil
	}
	m.b = append(m.b, make([]byte, int(size)-len(m.b))...)
	return nil
}

func (m *memFile) Sync() error { return nil }

func (m *memFile) Stat() (os.FileInfo, error) { return memInfo(len(m.b)), nil }

// memInfo is the FileInfo of a memFile; only Size is used.
type memInfo int64

func (i memInfo) Name() string       { return "mem" }
func (i memInfo) Size() int64        { return int64(i) }
func (i memInfo) Mode() os.FileMode  { return 0o644 }
func (i memInfo) ModTime() time.Time { return time.Time{} }
func (i memInfo) IsDir() bool        { return false }
func (i memInfo) Sys() any           { return nil }

func TestSetFailedWriteLeavesFileAsItWas(t *testing.T) {
	orig, err := os.ReadFile(filepath.Join("testdata", "with-kv.parquet"))
	if err != nil {
		t.Fatal(err)
	}
	pairs := []KeyValue{{"metis.query", strings.Repeat("q", 500)}}
	for _, tt := range []struct {
		name          string
		failWrite     map[int]bool
		failTruncates bool
		damaged       bool
	}{
		// Write 1 reserves space past the end, write 2 is the new
		// footer, write 3 puts the old footer back.
		{name: "reserve fails", failWrite: map[int]bool{1: true}},
		{name: "new footer fails", failWrite: map[int]bool{2: true}},
		{name: "new footer and restore fail", failWrite: map[int]bool{2: true, 3: true}, damaged: true},
		{name: "reserve and cut back fail", failWrite: map[int]bool{1: true}, failTruncates: true, damaged: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := &memFile{b: bytes.Clone(orig), failWrite: tt.failWrite, failTruncates: tt.failTruncates}
			err := set(m, pairs)
			if err == nil {
				t.Fatal("no error")
			}
			if got := errors.Is(err, ErrDamaged); got != tt.damaged {
				t.Fatalf("errors.Is(ErrDamaged) = %v, want %v: %v", got, tt.damaged, err)
			}
			if !tt.damaged && !bytes.Equal(m.b, orig) {
				t.Fatalf("file changed after %v", err)
			}
		})
	}
}
