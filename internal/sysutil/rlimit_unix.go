//go:build unix

// Package sysutil holds small OS-specific helpers.
package sysutil

import "syscall"

// OpenFileLimit returns the soft RLIMIT_NOFILE. The Go runtime already raises
// the soft limit to the hard limit at start-up, so this is the real ceiling on
// sockets a process can hold.
func OpenFileLimit() (uint64, bool) {
	var rl syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &rl); err != nil {
		return 0, false
	}
	return rl.Cur, true
}
