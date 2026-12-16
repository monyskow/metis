package parquetkv

import (
	"bytes"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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
