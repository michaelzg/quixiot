// Package tcpinfo reads the kernel's TCP_INFO for a connection: smoothed RTT,
// retransmits, bytes in flight and congestion window. It is how the h2 and h1
// transports report what TCP did with the packets netem dropped. Only Linux
// exposes TCP_INFO in this form; elsewhere Read reports false and Watch
// returns at once.
package tcpinfo

import (
	"context"
	"crypto/tls"
	"net"
	"sync"
	"syscall"
	"time"
)

// Info is one TCP_INFO sample.
type Info struct {
	RTT           time.Duration // smoothed round-trip time (tcpi_rtt)
	TotalRetrans  uint32        // segments retransmitted over the connection's life
	SegsOut       uint32        // segments sent, retransmissions included
	BytesInFlight uint32        // sent and not yet acknowledged, in bytes
	Cwnd          uint32        // congestion window, in segments
	NotSent       uint32        // written by the app, not yet sent: the send queue (tcpi_notsent_bytes)
}

// Supported reports whether Read can return samples on this platform.
func Supported() bool { return supported }

// Read returns the current TCP_INFO of c, unwrapping TLS. ok is false when c
// is not a TCP connection, the platform has no TCP_INFO, or c is closed.
func Read(c net.Conn) (info Info, ok bool) {
	rc := rawConn(c)
	if rc == nil {
		return Info{}, false
	}
	return read(rc)
}

// Sampler turns one connection's running TCP_INFO totals into deltas. Watch
// drives it once a second; call Sample once more just before closing the
// connection so the last second's retransmits are not lost.
type Sampler struct {
	c  net.Conn
	fn func(prev, cur Info)

	mu   sync.Mutex
	prev Info
	done bool
}

// NewSampler calls fn with the previous and the current sample (prev is the
// zero Info the first time).
func NewSampler(c net.Conn, fn func(prev, cur Info)) *Sampler {
	return &Sampler{c: c, fn: fn}
}

// Sample reads TCP_INFO once and reports whether the connection answered.
func (s *Sampler) Sample() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done {
		return false
	}
	cur, ok := Read(s.c)
	if !ok {
		s.done = true
		return false
	}
	s.fn(s.prev, cur)
	s.prev = cur
	return true
}

// Watch samples every interval until ctx ends or the connection stops
// answering. It returns at once where TCP_INFO is unsupported.
func (s *Sampler) Watch(ctx context.Context, interval time.Duration) {
	if !supported {
		return
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for s.Sample() {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Watch samples c every interval until ctx ends or c stops answering.
func Watch(ctx context.Context, c net.Conn, interval time.Duration, fn func(prev, cur Info)) {
	NewSampler(c, fn).Watch(ctx, interval)
}

func rawConn(c net.Conn) syscall.RawConn {
	for {
		switch v := c.(type) {
		case *tls.Conn:
			c = v.NetConn()
			continue
		case interface{ NetConn() net.Conn }:
			c = v.NetConn()
			continue
		case syscall.Conn:
			rc, err := v.SyscallConn()
			if err != nil {
				return nil
			}
			return rc
		default:
			return nil
		}
	}
}
