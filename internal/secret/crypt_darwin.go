//go:build darwin

package secret

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// scheme on macOS: AES-256-GCM with a random key per user, kept in the
// default (login) Keychain. The key goes through /usr/bin/security, so the
// build needs no cgo.
const scheme = SchemeKeychain

// The Keychain item holding the key. Tests use their own service.
var (
	keychainService = "metis"
	keychainAccount = "secrets-key"
	securityTool    = "/usr/bin/security"
)

// Exit codes of security: the low byte of the OSStatus.
const (
	secNotFound       = 44 // errSecItemNotFound
	secDuplicate      = 45 // errSecDuplicateItem
	secNoInteraction  = 36 // errSecInteractionNotAllowed, a locked Keychain without a GUI
	lockedKeychainMsg = "the login Keychain is locked (over SSH, run `security unlock-keychain` first)"
)

type gcmCipher struct{ aead cipher.AEAD }

// newCipher reads the key from the Keychain. With create, a missing key is
// made and stored; without, it is errNoKey.
func newCipher(create bool) (sealer, error) {
	key, err := readKey()
	if errors.Is(err, errNoKey) && create {
		key, err = addKey()
	}
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return gcmCipher{aead}, nil
}

// seal returns nonce + ciphertext; the name is the additional data.
func (c gcmCipher) seal(name string, value []byte) ([]byte, error) {
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return c.aead.Seal(nonce, nonce, value, aad(name)), nil
}

func (c gcmCipher) open(name string, blob []byte) ([]byte, error) {
	n := c.aead.NonceSize()
	if len(blob) < n+c.aead.Overhead() {
		return nil, errDamaged
	}
	return c.aead.Open(nil, blob[:n], blob[n:], aad(name))
}

// readKey returns the key stored in the Keychain.
func readKey() ([]byte, error) {
	cmd := exec.Command(securityTool, "find-generic-password", "-s", keychainService, "-a", keychainAccount, "-w")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, keychainError(err, stderr.String())
	}
	key, err := hex.DecodeString(strings.TrimSpace(stdout.String()))
	if err != nil || len(key) != 32 {
		return nil, fmt.Errorf("the Keychain item %s/%s does not hold a metis key", keychainService, keychainAccount)
	}
	return key, nil
}

// addKey stores a new random key and returns the key the Keychain then
// holds: another metis may have stored one at the same time, and add
// never replaces an item. The command goes to `security -i` on stdin, so
// the key is not in the process list.
func addKey() ([]byte, error) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	hexKey := hex.EncodeToString(key)
	cmd := exec.Command(securityTool, "-i")
	cmd.Stdin = strings.NewReader(fmt.Sprintf("add-generic-password -s %s -a %s -w %s\n",
		keychainService, keychainAccount, hexKey))
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	err := cmd.Run()
	// security does not echo the command, but its output goes into errors:
	// make sure the key cannot be part of it.
	out := strings.ReplaceAll(buf.String(), hexKey, "<hidden>")
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != secDuplicate {
			return nil, keychainError(err, out)
		}
	}
	// security -i passes on the exit code of a failed command (checked on
	// macOS 26), but a key that is still not there must not end up as a
	// bare "no key".
	got, err := readKey()
	if errors.Is(err, errNoKey) {
		msg := strings.TrimSpace(out)
		if msg == "" {
			msg = "no error shown"
		}
		return nil, fmt.Errorf("keychain: storing the key failed: %s", msg)
	}
	return got, err
}

// keychainError explains a failed security command.
func keychainError(err error, out string) error {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		switch {
		case exit.ExitCode() == secNotFound:
			return errNoKey
		case exit.ExitCode() == secNoInteraction || strings.Contains(out, "User interaction is not allowed"):
			return errors.New(lockedKeychainMsg)
		}
	}
	msg := strings.TrimSpace(out)
	if msg == "" {
		msg = err.Error()
	}
	return fmt.Errorf("keychain: %s", msg)
}

// UseKeychainService keeps the key under service instead of "metis", for
// tests, which must not touch a user's real key. The returned function
// deletes that item and puts the old service back.
func UseKeychainService(service string) (restore func()) {
	old := keychainService
	keychainService = service
	return func() {
		_ = exec.Command(securityTool, "delete-generic-password", "-s", service, "-a", keychainAccount).Run()
		keychainService = old
	}
}
