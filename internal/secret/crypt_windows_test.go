//go:build windows

package secret

import (
	"bytes"
	"errors"
	"testing"
)

// TestDPAPI seals and opens with DPAPI directly: the blob differs from the
// value, opens under the same name only, and a damaged blob fails as
// damaged while a blob for a key this user lacks does not.
func TestDPAPI(t *testing.T) {
	c, err := newCipher(true)
	if err != nil {
		t.Fatal(err)
	}
	value := []byte("pä$$wörd")
	blob, err := c.seal("ERP_PASS", value)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(blob, value) {
		t.Error("the sealed blob holds the value")
	}
	got, err := c.open("ERP_PASS", blob)
	if err != nil || !bytes.Equal(got, value) {
		t.Fatalf("open = %q, %v", got, err)
	}
	if _, err := c.open("PG_PASS", blob); err == nil {
		t.Error("open under another name succeeded")
	}
	bad := append([]byte(nil), blob...)
	bad[len(bad)/2] ^= 0xff
	if _, err := c.open("ERP_PASS", bad); !errors.Is(err, errDamaged) {
		t.Errorf("open of a damaged blob = %v, want errDamaged", err)
	}
	if _, err := c.open("ERP_PASS", []byte{1, 2}); !errors.Is(err, errDamaged) {
		t.Errorf("open of a too short blob = %v, want errDamaged", err)
	}
	// Bytes 24-39 of a DPAPI blob are the GUID of the master key. Another
	// one is what a blob from another user or machine looks like here.
	foreign := append([]byte(nil), blob...)
	foreign[24] ^= 0xff
	if _, err := c.open("ERP_PASS", foreign); err == nil || errors.Is(err, errDamaged) {
		t.Errorf("open of a blob for another master key = %v, want a non-damaged error", err)
	}
}
