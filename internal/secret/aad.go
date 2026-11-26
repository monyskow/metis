//go:build windows || darwin

package secret

// aad is bound into every sealed value: a fixed prefix and the name.
func aad(name string) []byte { return []byte("metis secret v1\x00" + name) }
