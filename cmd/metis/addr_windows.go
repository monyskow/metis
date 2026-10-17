//go:build windows

package main

import (
	"errors"
	"syscall"
)

// wsaeaddrinuse is WSAEADDRINUSE. Winsock returns it for a taken port; the
// syscall.EADDRINUSE of the windows port is a different, invented value.
const wsaeaddrinuse = syscall.Errno(10048)

// addrInUse reports whether a listen error means another program holds the
// port.
func addrInUse(err error) bool {
	return errors.Is(err, wsaeaddrinuse) || errors.Is(err, syscall.EADDRINUSE)
}
