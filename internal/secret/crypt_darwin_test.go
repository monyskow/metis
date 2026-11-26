//go:build darwin

package secret

import (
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
