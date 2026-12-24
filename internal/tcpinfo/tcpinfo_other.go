//go:build !linux

package tcpinfo

import "syscall"

const supported = false

func read(syscall.RawConn) (Info, bool) { return Info{}, false }
