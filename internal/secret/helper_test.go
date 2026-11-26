package secret

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"os/exec"
	"runtime"
	"testing"
)

// keychainTest makes a test that stores values use a Keychain item of its
// own on macOS, deleted at the end. It skips on CI, where the login
// Keychain may be missing or locked, and without the security tool.
// Elsewhere it does nothing.
func keychainTest(t *testing.T) {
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
	t.Cleanup(UseKeychainService("metis-test-" + hex.EncodeToString(b)))
}
