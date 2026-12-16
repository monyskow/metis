package server

import "testing"

// SetTempRoot points the serve temp root at dir for the test, for the
// external test package, which cannot reach the unexported variable.
func SetTempRoot(t *testing.T, dir string) {
	t.Helper()
	previous := tempRoot
	tempRoot = func() string { return dir }
	t.Cleanup(func() { tempRoot = previous })
}
