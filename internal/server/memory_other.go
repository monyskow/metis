//go:build !darwin && !linux && !windows

package server

import (
	"errors"
	"runtime"
)

var errMemoryUnsupported = errors.New("reading memory is not supported on " + runtime.GOOS)

// processMemory is not implemented here; the watchdog reports that once.
func processMemory(int) (uint64, error) { return 0, errMemoryUnsupported }

// TotalMemory is not implemented here.
func TotalMemory() (uint64, error) { return 0, errMemoryUnsupported }
