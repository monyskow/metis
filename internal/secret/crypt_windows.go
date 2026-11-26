//go:build windows

package secret

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// scheme on Windows: DPAPI in the current user's scope. Only the same user
// on the same machine (or with the same roaming profile) can decrypt.
const scheme = SchemeDPAPI

type dpapiCipher struct{}

func newCipher(bool) (sealer, error) { return dpapiCipher{}, nil }

// seal encrypts with CryptProtectData. The entropy holds the name, so a
// value copied to another entry does not decrypt.
func (dpapiCipher) seal(name string, value []byte) ([]byte, error) {
	var out windows.DataBlob
	if err := windows.CryptProtectData(blob(value), nil, blob(aad(name)), 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out); err != nil {
		return nil, err
	}
	return take(&out), nil
}

func (dpapiCipher) open(name string, data []byte) ([]byte, error) {
	var out windows.DataBlob
	if err := windows.CryptUnprotectData(blob(data), nil, blob(aad(name)), 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out); err != nil {
		return nil, err
	}
	return take(&out), nil
}

func blob(b []byte) *windows.DataBlob {
	if len(b) == 0 {
		return &windows.DataBlob{}
	}
	return &windows.DataBlob{Size: uint32(len(b)), Data: &b[0]}
}

// take copies the bytes DPAPI returned, wipes them and frees them.
func take(b *windows.DataBlob) []byte {
	if b.Data == nil {
		return nil
	}
	src := unsafe.Slice(b.Data, b.Size)
	out := append([]byte(nil), src...)
	clear(src)
	_, _ = windows.LocalFree(windows.Handle(unsafe.Pointer(b.Data)))
	return out
}

// UseKeychainService does nothing here: only macOS keeps a key in the
// Keychain.
func UseKeychainService(string) (restore func()) { return func() {} }
