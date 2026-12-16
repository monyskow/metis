// Package enginetest holds test helpers that need a real DuckDB engine.
package enginetest

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/monyskow/metis/internal/engine"
)

// InstallByHand puts the signed core extension name into dir, laid out as
// a workspace's extensions/ folder (v<version>/<platform>/), the way a
// user who copied the file by hand would: without the .info file INSTALL
// writes next to it. It returns the extension's path. The download runs
// in a scratch engine without metis's download block; when it fails (no
// network) the test is skipped.
func InstallByHand(t testing.TB, eng *engine.Engine, dir, name string) string {
	t.Helper()
	ctx := context.Background()
	cmd := eng.Command(ctx, "", "-list", "-noheader")
	cmd.Stdin = strings.NewReader(fmt.Sprintf("SET extension_directories = [%s];\nINSTALL %s;\n",
		engine.Quote(filepath.ToSlash(dir)), name))
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		t.Skipf("INSTALL %s failed, no network? %v: %s", name, err, out.String())
	}
	version, err := eng.Version(ctx)
	if err != nil {
		t.Fatal(err)
	}
	platform, err := eng.Platform(ctx)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, version, platform, name+".duckdb_extension")
	if err := os.Remove(file + ".info"); err != nil {
		t.Fatalf("INSTALL %s wrote no .info: %v", name, err)
	}
	return file
}

// CopyChanged copies the file src to dst with one byte flipped, creating
// dst's folders. DuckDB refuses the copy's signature, so a LOAD that
// succeeds with it in place must have loaded another file.
func CopyChanged(t testing.TB, src, dst string) {
	t.Helper()
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	b[len(b)/2] ^= 0xff
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, b, 0o644); err != nil {
		t.Fatal(err)
	}
}
