package secret

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestValidName(t *testing.T) {
	for _, n := range []string{"ERP_PASS", "_X", "A1", "PG_PASS_2", "DUCKDB_MY_PASS"} {
		if err := ValidName(n); err != nil {
			t.Errorf("ValidName(%q) = %v, want nil", n, err)
		}
	}
	for _, n := range []string{"", "erp_pass", "1ABC", "A-B", "A B", "A=B", "ÄRP",
		"METIS_HOME", "METIS_FAKE_DUCKDB", "METIS_X",
		"DUCKDB_PAGER", "DUCKDB_HTTPSERVER_FOREGROUND", "QUERY_FARM_TELEMETRY_OPT_OUT", "DUCKDB_AGENT_MODE"} {
		if err := ValidName(n); err == nil {
			t.Errorf("ValidName(%q) = nil, want an error", n)
		}
	}
}

func TestSetRejects(t *testing.T) {
	s, err := Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"", "a\x00b", strings.Repeat("x", MaxValue+1)} {
		if _, err := s.Set("ERP_PASS", v); err == nil {
			t.Errorf("Set(%q...) = nil, want an error", v[:min(len(v), 8)])
		}
	}
	if _, err := s.Set("bad name", "x"); err == nil {
		t.Error("Set with a bad name = nil, want an error")
	}
	if s.Len() != 0 {
		t.Errorf("Len = %d after refused sets", s.Len())
	}
}

func TestLoadMissing(t *testing.T) {
	s, err := Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if s.Len() != 0 || s.Foreign() {
		t.Errorf("missing file: Len %d, Foreign %v", s.Len(), s.Foreign())
	}
	vals, probs := s.Decrypt(nil)
	if len(vals) != 0 || len(probs) != 0 {
		t.Errorf("Decrypt of nothing = %v, %v", vals, probs)
	}
}

// TestRoundTrip stores, saves, loads and decrypts on this system. On macOS
// it uses a Keychain item of its own (see keychainTest).
func TestRoundTrip(t *testing.T) {
	keychainTest(t)
	root := t.TempDir()
	s, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"ERP_PASS": "pä$$ wörd'\"\\;", "PG_PASS": "x"}
	for n, v := range want {
		if _, err := s.Set(n, v); err != nil {
			t.Fatalf("Set %s: %v", n, err)
		}
	}
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(Path(root))
	if err != nil {
		t.Fatal(err)
	}
	if Encrypted {
		for _, v := range want {
			if len(v) > 3 && strings.Contains(string(b), base64.StdEncoding.EncodeToString([]byte(v))) {
				t.Errorf("file holds the value in clear text:\n%s", b)
			}
		}
	}
	var f file
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatalf("file is not JSON: %v\n%s", err, b)
	}
	if f.Version != 1 || f.Scheme != Scheme || len(f.Entries) != 2 {
		t.Errorf("file = %+v", f)
	}

	s, err = Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.Names(); !slices.Equal(got, []string{"ERP_PASS", "PG_PASS"}) {
		t.Errorf("Names = %v", got)
	}
	vals, probs := s.Decrypt(nil)
	if len(probs) != 0 {
		t.Fatalf("Decrypt problems: %v", probs)
	}
	for n, v := range want {
		if vals[n] != v {
			t.Errorf("%s decrypted wrong", n)
		}
	}
	vals, _ = s.Decrypt(func(n string) bool { return n == "PG_PASS" })
	if _, ok := vals["PG_PASS"]; ok || vals["ERP_PASS"] == "" {
		t.Errorf("Decrypt with skip = %d values", len(vals))
	}

	if !s.Remove("PG_PASS") || s.Remove("PG_PASS") {
		t.Error("Remove should report true once")
	}
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	s, _ = Load(root)
	if got := s.Names(); !slices.Equal(got, []string{"ERP_PASS"}) {
		t.Errorf("Names after rm = %v", got)
	}
}

// TestEntryBoundToName moves a stored value to another name: on systems
// that encrypt it must not decrypt there.
func TestEntryBoundToName(t *testing.T) {
	if !Encrypted {
		t.Skip("values are not encrypted on " + runtime.GOOS)
	}
	keychainTest(t)
	root := t.TempDir()
	s, _ := Load(root)
	if _, err := s.Set("A_PASS", "secret-a"); err != nil {
		t.Fatal(err)
	}
	s.entries["B_PASS"] = s.entries["A_PASS"]
	vals, probs := s.Decrypt(nil)
	if vals["A_PASS"] != "secret-a" || len(probs) != 1 || probs[0].Name != "B_PASS" {
		t.Errorf("vals %d, probs %v", len(vals), probs)
	}
}

func writeFile(t *testing.T, root, body string) {
	t.Helper()
	if err := os.WriteFile(Path(root), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCorruptEntry(t *testing.T) {
	if !Encrypted {
		t.Skip("any bytes are a value on " + runtime.GOOS)
	}
	keychainTest(t)
	root := t.TempDir()
	s, _ := Load(root)
	if _, err := s.Set("OK_PASS", "fine"); err != nil {
		t.Fatal(err)
	}
	s.entries["BAD_PASS"] = []byte("not a sealed value, long enough to look like one")
	vals, probs := s.Decrypt(nil)
	if vals["OK_PASS"] != "fine" {
		t.Error("the good value did not decrypt")
	}
	if len(probs) != 1 {
		t.Fatalf("problems = %v", probs)
	}
	msg := probs[0].Error()
	// DPAPI tells junk from a blob of another user; AES-GCM cannot, so on
	// macOS junk reads as a value set with another key.
	reason := "another user or on another machine"
	if Scheme == SchemeDPAPI {
		reason = "damaged"
	}
	for _, want := range []string{"BAD_PASS", "cannot be decrypted", reason, "metis secret set BAD_PASS"} {
		if !strings.Contains(msg, want) {
			t.Errorf("problem %q lacks %q", msg, want)
		}
	}
}

func TestForeignScheme(t *testing.T) {
	root := t.TempDir()
	other := SchemeDPAPI
	if Scheme == SchemeDPAPI {
		other = SchemeKeychain
	}
	writeFile(t, root, `{"version": 1, "scheme": "`+other+`", "entries": {"ERP_PASS": "AAAA", "PG_PASS": "AAAA"}}`)
	s, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if !s.Foreign() {
		t.Fatal("Foreign = false")
	}
	vals, probs := s.Decrypt(nil)
	if len(vals) != 0 || len(probs) != 2 {
		t.Fatalf("vals %d, probs %v", len(vals), probs)
	}
	msg := probs[0].Error()
	for _, want := range []string{"ERP_PASS", "another system", other, "metis secret set ERP_PASS"} {
		if !strings.Contains(msg, want) {
			t.Errorf("problem %q lacks %q", msg, want)
		}
	}

	keychainTest(t)
	dropped, err := s.Set("ERP_PASS", "new")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(dropped, []string{"PG_PASS"}) || s.Foreign() || s.Len() != 1 {
		t.Errorf("Set over a foreign file: dropped %v, foreign %v, len %d", dropped, s.Foreign(), s.Len())
	}
}

func TestLoadErrors(t *testing.T) {
	for name, body := range map[string]string{
		"not json":   `{`,
		"version":    `{"version": 2, "scheme": "plain", "entries": {}}`,
		"no scheme":  `{"version": 1, "entries": {}}`,
		"bad name":   `{"version": 1, "scheme": "plain", "entries": {"bad name": "AAAA"}}`,
		"not base64": `{"version": 1, "scheme": "plain", "entries": {"ERP_PASS": "!!"}}`,
		"unknown":    `{"version": 1, "scheme": "plain", "entries": {}, "extra": 1}`,
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writeFile(t, root, body)
			_, err := Load(root)
			if err == nil || !strings.Contains(err.Error(), FileName) {
				t.Errorf("Load = %v, want an error naming %s", err, FileName)
			}
		})
	}
}

func TestSaveMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no file modes on Windows")
	}
	keychainTest(t)
	root := t.TempDir()
	// An existing file with a wider mode is replaced, not rewritten.
	writeFile(t, root, `{"version": 1, "scheme": "`+Scheme+`", "entries": {}}`)
	if err := os.Chmod(Path(root), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Set("ERP_PASS", "x"); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(Path(root))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want 0600", fi.Mode().Perm())
	}
	left, _ := filepath.Glob(filepath.Join(root, FileName+".*.tmp"))
	if len(left) != 0 {
		t.Errorf("temporary files left: %v", left)
	}
}

func TestEnviron(t *testing.T) {
	base := []string{"PATH=/bin", "ERP_PASS=from-env"}
	vals := map[string]string{"ERP_PASS": "stored", "PG_PASS": "pg", "B_PASS": "b"}
	got := Environ(base, vals)
	if want := []string{"B_PASS=b", "PG_PASS=pg"}; !slices.Equal(got, want) {
		t.Errorf("Environ = %v, want %v", got, want)
	}
	if !InEnv(base, "ERP_PASS") || InEnv(base, "PG_PASS") {
		t.Error("InEnv wrong")
	}
	// Windows compares names without case.
	lower := []string{"pg_pass=x"}
	if got := InEnv(lower, "PG_PASS"); got != (runtime.GOOS == "windows") {
		t.Errorf("InEnv(pg_pass) = %v on %s", got, runtime.GOOS)
	}
	// An empty variable counts as unset: the stored value is added (after
	// it, so it wins in exec). The last of two entries counts.
	if got := Environ([]string{"PG_PASS="}, map[string]string{"PG_PASS": "pg"}); !slices.Equal(got, []string{"PG_PASS=pg"}) {
		t.Errorf("Environ with an empty variable = %v", got)
	}
	if InEnv([]string{"PG_PASS="}, "PG_PASS") || !InEnv([]string{"PG_PASS=", "PG_PASS=x"}, "PG_PASS") || InEnv([]string{"PG_PASS=x", "PG_PASS="}, "PG_PASS") {
		t.Error("InEnv with empty or repeated variables wrong")
	}
}

// An entry that opens to something that is no value (empty, a NUL) is
// damaged, not set elsewhere.
func TestDamagedEntry(t *testing.T) {
	keychainTest(t)
	s, _ := Load(t.TempDir())
	c, err := newCipher(true)
	if err != nil {
		t.Fatal(err)
	}
	blob, err := c.seal("NUL_PASS", []byte("a\x00b"))
	if err != nil {
		t.Fatal(err)
	}
	s.entries["NUL_PASS"] = blob
	if Scheme == SchemePlain {
		s.entries["EMPTY_PASS"] = nil
	} else {
		s.entries["EMPTY_PASS"] = []byte{1, 2} // too short to be sealed
	}
	_, probs := s.Decrypt(nil)
	if len(probs) != 2 {
		t.Fatalf("problems = %v", probs)
	}
	for _, p := range probs {
		if !strings.Contains(p.Error(), "damaged") || !strings.Contains(p.Error(), "metis secret set "+p.Name) {
			t.Errorf("problem %q does not say damaged", p.Error())
		}
	}
}

// Lock keeps a second taker waiting until the first lets go.
func TestLock(t *testing.T) {
	root := t.TempDir()
	unlock, err := Lock(root)
	if err != nil {
		t.Fatal(err)
	}
	old := lockWait
	lockWait = 100 * time.Millisecond
	t.Cleanup(func() { lockWait = old })
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		if _, err := Lock(root); err == nil {
			t.Error("second Lock got the lock")
		}
	}
	unlock()
	unlock2, err := Lock(root)
	if err != nil {
		t.Fatalf("Lock after unlock: %v", err)
	}
	unlock2()
}
