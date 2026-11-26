//go:build !windows && !darwin

package secret

// scheme on Linux and other systems: no system store a headless server can
// use, so values are kept as they are, in a file only the owner may read.
const scheme = SchemePlain

type plainCipher struct{}

func newCipher(bool) (sealer, error) { return plainCipher{}, nil }

func (plainCipher) seal(_ string, value []byte) ([]byte, error) {
	return append([]byte(nil), value...), nil
}

func (plainCipher) open(_ string, blob []byte) ([]byte, error) {
	return append([]byte(nil), blob...), nil
}

// UseKeychainService does nothing here: only macOS keeps a key in the
// Keychain.
func UseKeychainService(string) (restore func()) { return func() {} }
