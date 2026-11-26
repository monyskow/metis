//go:build darwin

package secret

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestKeychainOtherKey decrypts with another user's key, simulated by a
// second Keychain item: first with none there, then with a new one.
func TestKeychainOtherKey(t *testing.T) {
	keychainTest(t)
	root := t.TempDir()
	s, _ := Load(root)
	if _, err := s.Set("ERP_PASS", "secret"); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}

	keychainTest(t) // another service: no key yet
	s, _ = Load(root)
	_, probs := s.Decrypt(nil)
	if len(probs) != 1 || !strings.Contains(probs[0].Error(), "another user or on another machine") {
		t.Fatalf("without a key: %v", probs)
	}
	if _, err := readKey(); err != errNoKey {
		t.Errorf("Decrypt made a key: readKey = %v", err)
	}

	if _, err := s.Set("OTHER", "x"); err != nil { // makes a key
		t.Fatal(err)
	}
	vals, probs := s.Decrypt(nil)
	if vals["OTHER"] != "x" || len(probs) != 1 || probs[0].Name != "ERP_PASS" {
		t.Errorf("with another key: vals %d, probs %v", len(vals), probs)
	}
}

// A failing security tool is a problem of the store, not of the value.
func TestKeychainToolFails(t *testing.T) {
	keychainTest(t)
	root := t.TempDir()
	s, _ := Load(root)
	if _, err := s.Set("ERP_PASS", "x"); err != nil {
		t.Fatal(err)
	}
	old := securityTool
	securityTool = "/nonexistent/security"
	t.Cleanup(func() { securityTool = old })
	_, probs := s.Decrypt(nil)
	if len(probs) != 1 || !probs[0].Store || !strings.Contains(probs[0].Reason, "keychain:") {
		t.Errorf("problems = %+v", probs)
	}
}

// A security -i that exits 0 but stores nothing, and echoes its input,
// gives an error with its output and without the key.
func TestKeychainAddSilentFailure(t *testing.T) {
	tool := filepath.Join(t.TempDir(), "security")
	script := "#!/bin/sh\nif [ \"$1\" = -i ]; then cat; echo 'add-generic-password: returned -1'; exit 0; fi\n" +
		"echo 'security: The specified item could not be found in the keychain.' >&2\nexit 44\n"
	if err := os.WriteFile(tool, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	old := securityTool
	securityTool = tool
	t.Cleanup(func() { securityTool = old })
	_, err := addKey()
	if err == nil {
		t.Fatal("addKey succeeded")
	}
	msg := err.Error()
	if !strings.Contains(msg, "storing the key failed") || !strings.Contains(msg, "returned -1") || !strings.Contains(msg, "<hidden>") {
		t.Errorf("error = %q", msg)
	}
	if regexp.MustCompile(`[0-9a-f]{64}`).MatchString(msg) {
		t.Errorf("error holds the key: %q", msg)
	}
}

func TestKeychainKeyStable(t *testing.T) {
	keychainTest(t)
	a, err := addKey()
	if err != nil {
		t.Fatal(err)
	}
	// A second add keeps the first key.
	b, err := addKey()
	if err != nil {
		t.Fatal(err)
	}
	if string(a) != string(b) || len(a) != 32 {
		t.Error("the key changed or has the wrong size")
	}
}
