package extension_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/monyskow/metis/internal/engine"
	"github.com/monyskow/metis/internal/extension"
)

// installByDuckDB runs INSTALL for each statement's extension in a scratch
// engine without metis's download block, into dir. It skips the test when
// that fails (no network).
func installByDuckDB(t *testing.T, eng *engine.Engine, dir string, installs ...string) {
	t.Helper()
	cmd := eng.Command(context.Background(), "", "-list", "-noheader")
	cmd.Stdin = strings.NewReader(fmt.Sprintf("SET extension_directories = [%s];\n%s\n",
		engine.Quote(filepath.ToSlash(dir)), strings.Join(installs, "\n")))
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		t.Skipf("INSTALL failed, no network? %v: %s", err, out.String())
	}
}

// parseInfo decodes a .info file into its fields, numbers and texts both
// as strings. Field ids 100 and 105 are numbers, the others texts.
func parseInfo(t *testing.T, b []byte) map[uint16]string {
	t.Helper()
	fields := map[uint16]string{}
	for {
		if len(b) < 2 {
			t.Fatalf("truncated .info")
		}
		id := binary.LittleEndian.Uint16(b)
		b = b[2:]
		if id == 0xffff {
			return fields
		}
		n, size := binary.Uvarint(b)
		if size <= 0 {
			t.Fatalf("bad varint in field %d", id)
		}
		b = b[size:]
		if id == 100 || id == 105 {
			fields[id] = fmt.Sprint(n)
			continue
		}
		fields[id] = string(b[:n])
		b = b[n:]
	}
}

// Add fetches the same files INSTALL fetches, for a core extension (fts,
// C++) and a community one built on the C API (h3), and writes the same
// .info fields, except the etag (104) and key fingerprint (107).
func TestRealAddMatchesInstall(t *testing.T) {
	home := os.Getenv(engine.HomeEnv)
	if home == "" {
		t.Skipf("%s not set", engine.HomeEnv)
	}
	eng, err := engine.New(home)
	if err != nil {
		t.Skipf("no usable engine: %v", err)
	}
	ctx := context.Background()
	version, err := eng.Version(ctx)
	if err != nil {
		t.Fatal(err)
	}
	platform, err := eng.Platform(ctx)
	if err != nil {
		t.Fatal(err)
	}
	byDuckDB, byMetis := t.TempDir(), t.TempDir()
	installByDuckDB(t, eng, byDuckDB, "INSTALL fts;", "INSTALL h3 FROM community;")

	for _, name := range []string{"fts", "h3"} {
		res, err := extension.Add(ctx, extension.Request{Name: name, Version: version, Platform: platform, Dir: byMetis})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		want := filepath.Join(byDuckDB, version, platform, name+".duckdb_extension")
		assertSameFile(t, want, res.Path)
		wantInfo := readInfo(t, want+".info")
		delete(wantInfo, 104)
		delete(wantInfo, 107)
		if got := readInfo(t, res.Path+".info"); !maps.Equal(got, wantInfo) {
			t.Errorf("%s .info:\n got %v\nwant %v", name, got, wantInfo)
		}
	}
}

func readInfo(t *testing.T, path string) map[uint16]string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return parseInfo(t, b)
}

func assertSameFile(t *testing.T, want, got string) {
	t.Helper()
	a, err := os.ReadFile(want)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(got)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) {
		t.Errorf("%s differs from what INSTALL wrote (%d and %d bytes)", got, len(b), len(a))
	}
}
