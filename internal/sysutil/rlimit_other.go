//go:build !unix

// Package sysutil holds small OS-specific helpers.
package sysutil

// OpenFileLimit is unknown on this platform.
func OpenFileLimit() (uint64, bool) { return 0, false }
