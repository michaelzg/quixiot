//go:build linux

package tcpinfo

import (
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const supported = true

func read(rc syscall.RawConn) (Info, bool) {
	var (
		ti  *unix.TCPInfo
		err error
	)
	if cerr := rc.Control(func(fd uintptr) {
		ti, err = unix.GetsockoptTCPInfo(int(fd), unix.IPPROTO_TCP, unix.TCP_INFO)
	}); cerr != nil || err != nil || ti == nil {
		return Info{}, false
	}
	return fromKernel(ti), true
}

func fromKernel(ti *unix.TCPInfo) Info {
	// The kernel's own tcp_packets_in_flight(): sent, minus what was
	// selectively acked or presumed lost, plus what was resent.
	packets := int64(ti.Unacked) - int64(ti.Sacked) - int64(ti.Lost) + int64(ti.Retrans)
	if packets < 0 {
		packets = 0
	}
	return Info{
		RTT:           time.Duration(ti.Rtt) * time.Microsecond,
		TotalRetrans:  ti.Total_retrans,
		SegsOut:       ti.Segs_out,
		BytesInFlight: uint32(packets) * ti.Snd_mss,
		Cwnd:          ti.Snd_cwnd,
		NotSent:       ti.Notsent_bytes,
	}
}
