//go:build !darwin && !linux && !windows

package server

import (
	"errors"
	"runtime"
)

var errMemoryUnsupported = errors.New("reading memory is not supported on " + runtime.GOOS)

// processRSS is not implemented here; the watchdog reports that once.
func processRSS(int) (uint64, error) { return 0, errMemoryUnsupported }

// PhysicalMemory is not implemented here.
func PhysicalMemory() (uint64, error) { return 0, errMemoryUnsupported }
