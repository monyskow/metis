//go:build !windows

package extension

// inUse reports false: on macOS and Linux an extension file a running
// engine has loaded can be replaced and removed, the engine keeps the old
// inode.
func inUse(string) (bool, error) {
	return false, nil
}
