//go:build !windows

package main

import (
	"errors"
	"syscall"
)

// addrInUse reports whether a listen error means another program holds the
// port.
func addrInUse(err error) bool {
	return errors.Is(err, syscall.EADDRINUSE)
}
