//go:build !unix

package main

// handleTTYInput is a no-op: there are no background jobs that stop on
// reading the console.
func handleTTYInput() {}
