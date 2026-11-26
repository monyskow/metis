package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/monyskow/metis/internal/engine"
	"github.com/monyskow/metis/internal/secret"
)

// testKeychain keeps the macOS key of this test in a Keychain item of its
// own, deleted at the end, and skips where there is no login Keychain.
func testKeychain(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "darwin" {
		return
	}
	if os.Getenv("CI") != "" {
		t.Skip("no login Keychain on CI")
	}
	if _, err := exec.LookPath("/usr/bin/security"); err != nil {
		t.Skip("no security tool")
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	t.Cleanup(secret.UseKeychainService("metis-test-" + hex.EncodeToString(b)))
}

// withInput makes secret set read s from a file, as from a pipe.
func withInput(t *testing.T, s string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "stdin")
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	old := secretIn
	secretIn = f
	t.Cleanup(func() {
		secretIn = old
		_ = f.Close()
	})
}

func metis(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errb strings.Builder
	code = run(context.Background(), args, &out, &errb)
	return code, out.String(), errb.String()
}

func TestSecretCommands(t *testing.T) {
	testKeychain(t)
	t.Setenv("PG_PASS", "from-env")
	dir := t.TempDir()

	withInput(t, "pä$$\r\n")
	code, out, errs := metis(t, "secret", "set", "ERP_PASS", "-w", dir)
	if code != exitOK || !strings.Contains(out, "stored ERP_PASS in secrets.json, "+secret.Describe()) {
		t.Fatalf("set: code %d, stdout %q, stderr %q", code, out, errs)
	}
	if !secret.Encrypted && !strings.Contains(out, "stored without encryption, file mode 0600") {
		t.Errorf("set on %s does not say it is not encrypted: %q", runtime.GOOS, out)
	}
	st, err := secret.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	vals, probs := st.Decrypt(nil)
	if len(probs) != 0 || vals["ERP_PASS"] != "pä$$" {
		t.Errorf("stored value wrong (one CRLF should be cut): %d problems", len(probs))
	}

	withInput(t, "other\n")
	code, _, errs = metis(t, "secret", "set", "-w", dir, "PG_PASS")
	if code != exitOK || !strings.Contains(errs, "PG_PASS is also set in the environment, which wins") {
		t.Errorf("set of a name in the environment: code %d, stderr %q", code, errs)
	}

	code, out, _ = metis(t, "secret", "list", "-w", dir)
	if code != exitOK {
		t.Fatalf("list: code %d", code)
	}
	wantLine(t, out, "ERP_PASS                 ok\n")
	wantLine(t, out, "PG_PASS                  environment (the variable wins over the stored value)\n")
	if strings.Contains(out, "pä$$") || strings.Contains(out, "other") {
		t.Errorf("list shows a value:\n%s", out)
	}

	code, out, _ = metis(t, "secret", "rm", "PG_PASS", "-w", dir)
	if code != exitOK || out != "removed PG_PASS\n" {
		t.Errorf("rm: code %d, stdout %q", code, out)
	}
	code, _, errs = metis(t, "secret", "rm", "PG_PASS", "-w", dir)
	if code != exitUsage || !strings.Contains(errs, "no secret PG_PASS") {
		t.Errorf("rm again: code %d, stderr %q", code, errs)
	}
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(secret.Path(dir)); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("secrets.json mode: %v %v", fi.Mode(), err)
		}
	}
}

func TestSecretUsageErrors(t *testing.T) {
	dir := t.TempDir()
	withInput(t, "x")
	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"secret"}, "Usage:"},
		{[]string{"secret", "frob"}, `unknown secret command "frob"`},
		{[]string{"secret", "set", "-w", dir}, "Usage:"},
		{[]string{"secret", "set", "A", "B", "-w", dir}, "Usage:"},
		{[]string{"secret", "list", "X", "-w", dir}, "Usage:"},
		{[]string{"secret", "set", "erp_pass", "-w", dir}, "bad secret name"},
		{[]string{"secret", "set", "DUCKDB_PAGER", "-w", dir}, "takes this variable away"},
		{[]string{"secret", "set", "METIS_HOME", "-w", dir}, "METIS_* names"},
		{[]string{"secret", "set", "X", "-w", filepath.Join(dir, "nope")}, "does not exist"},
		{[]string{"secret", "set", "X", "-nope"}, "flag provided but not defined"},
	} {
		code, _, errs := metis(t, tt.args...)
		if code != exitUsage || !strings.Contains(errs, tt.want) {
			t.Errorf("%v: code %d, stderr %q, want %q", tt.args, code, errs, tt.want)
		}
	}
	withInput(t, "\n")
	if code, _, errs := metis(t, "secret", "set", "X", "-w", dir); code != exitUsage || !strings.Contains(errs, "empty value") {
		t.Errorf("empty value: code %d, stderr %q", code, errs)
	}
	if _, err := os.Stat(secret.Path(dir)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refused set wrote secrets.json: %v", err)
	}
	if code, out, _ := metis(t, "secret", "list", "-w", dir); code != exitOK || !strings.Contains(out, "no secrets in") {
		t.Errorf("list of nothing: code %d, %q", code, out)
	}
}

// On a terminal the value is asked twice, without echo.
func TestSecretSetTerminal(t *testing.T) {
	testKeychain(t)
	dir := t.TempDir()
	oldTerm, oldRead := isTerminal, readPassword
	t.Cleanup(func() { isTerminal, readPassword = oldTerm, oldRead })
	isTerminal = func(*os.File) bool { return true }
	answers := []string{"one", "two"}
	readPassword = func(context.Context, *os.File) ([]byte, error) {
		a := answers[0]
		answers = answers[1:]
		return []byte(a), nil
	}
	code, _, errs := metis(t, "secret", "set", "ERP_PASS", "-w", dir)
	if code != exitUsage || !strings.Contains(errs, "the two values differ") || !strings.Contains(errs, "value for ERP_PASS: ") {
		t.Errorf("different values: code %d, stderr %q", code, errs)
	}
	answers = []string{"same", "same"}
	if code, _, errs := metis(t, "secret", "set", "ERP_PASS", "-w", dir); code != exitOK {
		t.Errorf("same values: code %d, stderr %q", code, errs)
	}
}

// CTRL+C at the prompt stores nothing and exits 130.
func TestSecretSetCancelled(t *testing.T) {
	dir := t.TempDir()
	oldTerm, oldRead := isTerminal, readPassword
	t.Cleanup(func() { isTerminal, readPassword = oldTerm, oldRead })
	isTerminal = func(*os.File) bool { return true }
	readPassword = func(ctx context.Context, _ *os.File) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var out, errb strings.Builder
	if code := run(ctx, []string{"secret", "set", "ERP_PASS", "-w", dir}, &out, &errb); code != exitCancelled {
		t.Errorf("code %d, stderr %q", code, &errb)
	}
	if _, err := os.Stat(secret.Path(dir)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("cancelled set wrote secrets.json: %v", err)
	}
}

// In a git repository that does not ignore secrets.json, set warns.
func TestSecretSetGitWarning(t *testing.T) {
	testKeychain(t)
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	if err := exec.Command("git", "init", "-q", dir).Run(); err != nil {
		t.Skipf("git init: %v", err)
	}
	withInput(t, "xxxx")
	_, _, errs := metis(t, "secret", "set", "ERP_PASS", "-w", dir)
	if !strings.Contains(errs, "secrets.json is in a git repository and not ignored") {
		t.Errorf("no warning: %q", errs)
	}
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("secrets.json*\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	withInput(t, "xxxx")
	if _, _, errs := metis(t, "secret", "set", "ERP_PASS", "-w", dir); strings.Contains(errs, "git") {
		t.Errorf("warning with the file ignored: %q", errs)
	}
	// Ignored but already tracked: an ignore rule does not help.
	if err := exec.Command("git", "-C", dir, "add", "-f", "secrets.json").Run(); err != nil {
		t.Fatal(err)
	}
	withInput(t, "xxxx")
	_, _, errs = metis(t, "secret", "set", "ERP_PASS", "-w", dir)
	if !strings.Contains(errs, "git tracks secrets.json: run `git rm --cached secrets.json`") || !strings.Contains(errs, "history") {
		t.Errorf("tracked file: %q", errs)
	}
}

// A value too short to be hidden in output is stored with a warning.
func TestSecretSetShortValue(t *testing.T) {
	testKeychain(t)
	dir := t.TempDir()
	for v, warn := range map[string]bool{"abc": true, "abcd": false, "long-enough\nab": true} {
		withInput(t, v)
		code, _, errs := metis(t, "secret", "set", "ERP_PASS", "-w", dir)
		if code != exitOK || strings.Contains(errs, "is not hidden in output") != warn {
			t.Errorf("%q: code %d, stderr %q", v, code, errs)
		}
	}
}

// An empty variable in the environment does not win over the stored value.
func TestSecretEmptyEnv(t *testing.T) {
	testKeychain(t)
	dir := t.TempDir()
	withInput(t, "stored-value")
	if code, _, errs := metis(t, "secret", "set", "ERP_PASS", "-w", dir); code != exitOK {
		t.Fatalf("set: %d %s", code, errs)
	}
	t.Setenv("ERP_PASS", "")
	env, hide, code := engineSecrets(dir, io.Discard)
	if code != exitOK || !slices.Equal(env, []string{"ERP_PASS=stored-value"}) || !slices.Equal(hide, []string{"stored-value"}) {
		t.Errorf("env %d entries, hide %d, code %d", len(env), len(hide), code)
	}
	_, out, _ := metis(t, "secret", "list", "-w", dir)
	wantLine(t, out, "ERP_PASS                 ok\n")
}

// foreignSecrets writes a secrets file of another system into dir.
func foreignSecrets(t *testing.T, dir string) {
	t.Helper()
	other := secret.SchemeDPAPI
	if secret.Scheme == secret.SchemeDPAPI {
		other = secret.SchemePlain
	}
	body := `{"version": 1, "scheme": "` + other + `", "entries": {"ERP_PASS": "AAAA"}}`
	if err := os.WriteFile(secret.Path(dir), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A secret that cannot be decrypted stops run and serve with exit 2,
// before the engine is looked for. One the environment sets does not.
func TestSecretCannotDecrypt(t *testing.T) {
	t.Setenv(engine.HomeEnv, t.TempDir()) // no engine
	dir := newWorkspace(t)
	foreignSecrets(t, dir)
	for _, args := range [][]string{
		{"run", "-w", dir},
		{"serve", "-w", dir, "-no-open"},
	} {
		code, _, errs := metis(t, args...)
		if code != exitUsage || !strings.Contains(errs, "metis: secret ERP_PASS cannot be decrypted") ||
			!strings.Contains(errs, "metis secret set ERP_PASS") {
			t.Errorf("%v: code %d, stderr %q", args, code, errs)
		}
	}

	code, out, _ := metis(t, "doctor", "-w", dir)
	if code != exitFailed {
		t.Errorf("doctor: code %d", code)
	}
	wantLine(t, out, "  secrets            secrets.json, written on another system")
	wantLine(t, out, "    ERP_PASS         CANNOT DECRYPT: the file was written on another system")

	t.Setenv("ERP_PASS", "from-env")
	code, _, errs := metis(t, "run", "-w", dir)
	if code != exitFailed || !strings.Contains(errs, "duckdb not found") {
		t.Errorf("run with the name in the environment: code %d, stderr %q", code, errs)
	}
	_, out, _ = metis(t, "doctor", "-w", dir)
	wantLine(t, out, "    ERP_PASS         environment (the stored value cannot be decrypted and is not used)")
	if strings.Contains(out, "CANNOT DECRYPT") {
		t.Errorf("doctor counts an overridden value:\n%s", out)
	}
}

func TestSecretBrokenFile(t *testing.T) {
	t.Setenv(engine.HomeEnv, t.TempDir())
	dir := newWorkspace(t)
	if err := os.WriteFile(secret.Path(dir), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := metis(t, "run", "-w", dir); code != exitUsage || !strings.Contains(errs, "secrets.json") {
		t.Errorf("run: code %d, stderr %q", code, errs)
	}
	_, out, _ := metis(t, "doctor", "-w", dir)
	wantLine(t, out, "  secrets            BROKEN: secrets.json")
}

func TestDoctorSecrets(t *testing.T) {
	testKeychain(t)
	t.Setenv(engine.HomeEnv, t.TempDir())
	dir := t.TempDir()
	_, out, _ := metis(t, "doctor", "-w", dir)
	wantLine(t, out, "  secrets            none\n")

	withInput(t, "value-1")
	if code, _, errs := metis(t, "secret", "set", "ERP_PASS", "-w", dir); code != exitOK {
		t.Fatalf("set: %d %s", code, errs)
	}
	_, out, _ = metis(t, "doctor", "-w", dir)
	wantLine(t, out, "  secrets            secrets.json, "+secret.Describe()+"\n")
	wantLine(t, out, "    ERP_PASS         ok\n")
	if strings.Contains(out, "value-1") {
		t.Errorf("doctor shows the value:\n%s", out)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(secret.Path(dir), 0o644); err != nil {
			t.Fatal(err)
		}
		code, out, _ := metis(t, "doctor", "-w", dir)
		if code != exitFailed || !strings.Contains(out, "READABLE BY OTHERS (mode 0644)") {
			t.Errorf("doctor with mode 0644: code %d\n%s", code, out)
		}
	}
}

// TestRealRunHidesSecret stores a secret, runs a script that selects it
// with the real engine, and checks that the value reached getenv() and is
// hidden in the output and the log. It needs METIS_HOME.
func TestRealRunHidesSecret(t *testing.T) {
	realEngine(t)
	testKeychain(t)
	const value = "Real-s3cret-value"
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	const name = "TEST_ONLY_SECRET_X"
	t.Setenv(name, "")
	_ = os.Unsetenv(name) // not in the environment; Setenv's cleanup restores it
	script := "SELECT getenv('" + name + "') = '" + value + "' AS same, getenv('" + name + "') AS v;\n"
	if err := os.WriteFile(filepath.Join(dir, "scripts", "10_a.sql"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	withInput(t, value+"\n")
	if code, _, errs := metis(t, "secret", "set", name, "-w", dir); code != exitOK {
		t.Fatalf("set: %d %s", code, errs)
	}
	code, out, errs := metis(t, "run", "-w", dir)
	if code != exitOK {
		t.Fatalf("run: code %d\n%s\n%s", code, out, errs)
	}
	logs, _ := filepath.Glob(filepath.Join(dir, "logs", "run-*"))
	all := out + errs
	for _, p := range logs {
		b, _ := os.ReadFile(p)
		all += string(b)
	}
	if strings.Contains(all, value) {
		t.Errorf("the value shows:\n%s", all)
	}
	// The echoed script and the result both hide it; true means getenv()
	// returned the stored value.
	if !strings.Contains(out, "<hidden>") || !strings.Contains(out, "true") {
		t.Errorf("output lacks <hidden> or true:\n%s", out)
	}
}
