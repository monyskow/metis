package server_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/monyskow/metis/internal/engine"
	"github.com/monyskow/metis/internal/server"
)

// A public key that is not one of Query.Farm's (its first key with the last
// character changed), for CREATE EXTENSION REPOSITORY.
const foreignKey = "MIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8AMIIBCgKCAQEAwDrhV7fERQExCTYqwcpyAGEVUeWZFGuC0x4+oZquZvd0u0Y+1jNedBSAk3j8zAiwDLpab3qpB8+XHXA4Xe/MJSOop97G1u5zlwUHz3N1upkl7mRbLF9fwzc+aPTprpnI9EoQAdHXrMWRFEGeStTR/GFsc2E2uwN47KkQuU8ZVQIFrQfo8XZjam/PW4lWFkBDCeEfmBOXmx58u9/xzOMHQElJua3gbyfXqm+BDQmQ6tmo+CU0B+l19Yt9aJx5rlDT7h4ymBdx6bczEx8dOfLswI+g9G+igjdCNmNimfvajJF39soN6s+t8Q7Ai/zV7In2F0hiP+JY9yZ76DmW79mKRwIDAQAA"

// treeSums returns the SHA-256 of every file under dir, by relative path.
func treeSums(t *testing.T, dir string) map[string]string {
	t.Helper()
	sums := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		rel, _ := filepath.Rel(dir, path)
		sums[rel] = hex.EncodeToString(sum[:])
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return sums
}

func sameSums(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// A -sql file runs after 'forbidden' too: it cannot undo the lock-down
// either, and the start fails naming the file.
func TestRealSQLFileLockedDown(t *testing.T) {
	eng := realEngine(t)
	dir := t.TempDir()
	for _, sql := range []string{
		"SET allow_unsigned_extensions = true;",
		"SET allow_extension_repositories = 'allowed';",
		"CREATE EXTENSION REPOSITORY own WITH PREFIX 'http://127.0.0.1:9' USING PUBLIC KEY '" + foreignKey + "';",
	} {
		f := filepath.Join(dir, "unlock.sql")
		if err := os.WriteFile(f, []byte(sql+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := server.Start(context.Background(), eng, realWS(t, ""), server.Options{SQL: []string{f}})
		if err == nil || !strings.HasPrefix(err.Error(), f+" failed") {
			t.Errorf("%s: start error %v, want %s failed", sql, err, f)
		}
	}
}

// mustFail posts sql and fails the test if the engine runs it.
func mustFail(t *testing.T, s *server.Server, sql string) {
	t.Helper()
	code, body, err := post(context.Background(), s, s.Token(), sql)
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	if code == http.StatusOK {
		t.Errorf("%s: ran (%d %s), want an error", sql, code, body)
		return
	}
	t.Logf("%s: %d %s", sql, code, strings.TrimSpace(body))
}

// The serve engine starts with -unsigned (#58). Once it serves, SQL through
// the API must not be able to load an extension DuckDB's or Query.Farm's
// keys did not sign, or to trust a key of its own. Nothing is written to
// HOME or the tool folder, also by INSTALL with the network on (#103).
func TestRealLockedDown(t *testing.T) {
	eng := realEngine(t)
	home := emptyHome(t)
	before := treeSums(t, eng.RepoDir)
	extBefore := treeSums(t, eng.ExtDir)
	// sources.sql runs after 'forbidden' and can still load extensions.
	ws := realWS(t, "LOAD sqlite_scanner;\n")
	s, err := server.Start(context.Background(), eng, ws, server.Options{StopTimeout: realStopTimeout})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)

	if body := mustPost(t, s, "SELECT current_setting('allow_unsigned_extensions') AS u, current_setting('allow_extension_repositories') AS r"); !strings.Contains(body, `"u":false`) || !strings.Contains(body, `"r":"forbidden"`) {
		t.Errorf("settings: %s, want unsigned false and repositories forbidden", body)
	}
	mustPost(t, s, "SET threads = 2") // other settings still work

	scratch := filepath.ToSlash(t.TempDir())
	mustFail(t, s, "SET allow_unsigned_extensions = true")
	mustFail(t, s, "SET extension_repository_directory = '"+scratch+"'")
	mustFail(t, s, "SET allow_extension_repositories = 'allowed'")
	mustFail(t, s, "CREATE EXTENSION REPOSITORY own WITH PREFIX 'http://127.0.0.1:9' USING PUBLIC KEY '"+foreignKey+"'")

	// A tampered mssql, in the layout DuckDB expects, with its .info: the
	// community key must reject it, by path and by name.
	ver := strings.Trim(mustPostValue(t, s, "SELECT version() AS v"), `"`)
	plat := strings.Trim(mustPostValue(t, s, "SELECT platform AS v FROM pragma_platform()"), `"`)
	src := eng.ExtensionPath(ver, plat, "mssql")
	dst := filepath.Join(t.TempDir(), "ext")
	tampered := filepath.Join(dst, ver, plat, "mssql.duckdb_extension")
	if err := os.MkdirAll(filepath.Dir(tampered), 0o755); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	b[len(b)/2] ^= 0xff
	if err := os.WriteFile(tampered, b, 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.ReadFile(src + ".info")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tampered+".info", info, 0o644); err != nil {
		t.Fatal(err)
	}
	mustFail(t, s, "LOAD '"+filepath.ToSlash(tampered)+"'")
	mustPost(t, s, "SET extension_directories = ['"+filepath.ToSlash(dst)+"']")
	mustFail(t, s, "LOAD mssql")

	// INSTALL goes to a scratch folder, so a broken block cannot overwrite
	// the tool folder's extensions.
	installDir := t.TempDir()
	mustPost(t, s, "SET extension_directories = ['"+filepath.ToSlash(installDir)+"']")
	mustFail(t, s, "INSTALL fts")
	mustFail(t, s, "FORCE INSTALL excel")
	mustFail(t, s, "INSTALL h3 FROM community")
	if sums := treeSums(t, installDir); len(sums) != 0 {
		t.Errorf("INSTALL wrote %v", sums)
	}
	// The known gap (#103): the block is not one-way, SQL can undo it.
	mustPost(t, s, "RESET http_proxy")
	if v := mustPostValue(t, s, "SELECT current_setting('http_proxy') AS v"); v != `""` {
		t.Errorf("http_proxy after RESET = %s, want empty", v)
	}

	// The real mssql and httpserver work after 'forbidden'.
	mustPost(t, s, "SET extension_directories = ['"+filepath.ToSlash(eng.ExtDir)+"']")
	mustPost(t, s, "LOAD mssql")
	if body := mustPost(t, s, "SELECT count(*) AS n FROM duckdb_extensions() WHERE loaded AND extension_name IN ('mssql', 'httpserver', 'sqlite_scanner')"); !strings.Contains(body, `"n":3`) {
		t.Errorf("loaded extensions: %s, want mssql, httpserver and sqlite_scanner", body)
	}

	s.Stop()
	assertEmptyDir(t, home)
	if after := treeSums(t, eng.RepoDir); !sameSums(before, after) {
		t.Errorf("%s changed: %v, was %v", eng.RepoDir, after, before)
	}
	if after := treeSums(t, eng.ExtDir); !sameSums(extBefore, after) {
		t.Errorf("%s changed: %v, was %v", eng.ExtDir, after, extBefore)
	}
}

// mustPostValue returns the value of the single column v of a one-row
// result, as JSON text.
func mustPostValue(t *testing.T, s *server.Server, sql string) string {
	t.Helper()
	body := strings.TrimSpace(mustPost(t, s, sql))
	_, v, ok := strings.Cut(body, `"v":`)
	if !ok {
		t.Fatalf("%s: %s", sql, body)
	}
	return strings.TrimSuffix(v, "}")
}

// The tool folder may be read-only (installed by an admin): DuckDB only
// reads the trust file.
func TestRealReadOnlyTrustFolder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("read-only folders work differently on Windows")
	}
	real := realEngine(t)
	home := emptyHome(t)
	tool := t.TempDir()
	if err := os.MkdirAll(filepath.Join(tool, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real.Bin, filepath.Join(tool, "bin", filepath.Base(real.Bin))); err != nil {
		t.Skipf("symlink: %v", err)
	}
	if err := os.Symlink(real.ExtDir, filepath.Join(tool, "extensions")); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(tool, "extension_repositories")
	if err := os.CopyFS(repo, os.DirFS(real.RepoDir)); err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join(repo, "*"))
	for _, f := range files {
		if err := os.Chmod(f, 0o444); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(repo, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(repo, 0o755) })
	eng, err := engine.New(tool)
	if err != nil {
		t.Fatal(err)
	}
	before := treeSums(t, repo)

	s, err := server.Start(context.Background(), eng, realWS(t, "LOAD mssql;\n"), server.Options{StopTimeout: realStopTimeout})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)
	if body := mustPost(t, s, "SELECT current_database() AS db"); !strings.Contains(body, `"db":"metis"`) {
		t.Errorf("current_database: %s", body)
	}
	s.Stop()
	assertEmptyDir(t, home)
	if after := treeSums(t, repo); !sameSums(before, after) {
		t.Errorf("%s changed: %v, was %v", repo, after, before)
	}
}
