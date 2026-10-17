//go:build !darwin && !linux && !windows

package main

import "os"

// isTerminal is false: without a known check, metis offers no restart key.
func isTerminal(*os.File) bool { return false }

func ignoreTTYInput() {}
