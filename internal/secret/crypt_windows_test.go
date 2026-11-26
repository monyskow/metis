//go:build windows

package secret

import (
	"bytes"
	"testing"
)

// TestDPAPI seals and opens with DPAPI directly: the blob differs from the
// value, opens under the same name only, and a damaged blob fails.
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
	if _, err := c.open("ERP_PASS", bad); err == nil {
		t.Error("open of a damaged blob succeeded")
	}
}
