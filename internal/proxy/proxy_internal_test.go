package proxy

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"quixiot/internal/metrics"
)

func TestClientKeyPreservesIPv6Zone(t *testing.T) {
	addr := netip.AddrPortFrom(netip.MustParseAddr("fe80::1").WithZone("en0"), 4443)

	got := clientKey(addr)
	want := netip.MustParseAddrPort("[fe80::1%en0]:4443")
	if got != want {
		t.Fatalf("addrport: want %s got %s", want, got)
	}
}

func TestClientKeyUnmapsIPv4(t *testing.T) {
	addr := netip.MustParseAddrPort("[::ffff:127.0.0.1]:4443")

	got := clientKey(addr)
	want := netip.MustParseAddrPort("127.0.0.1:4443")
	if got != want {
		t.Fatalf("addrport: want %s got %s", want, got)
	}
}

func TestProxyContinuesAfterSessionCreationFailure(t *testing.T) {
	listenConn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("ListenUDP: %v", err)
	}

	p, err := New(Options{
		ListenConn:   listenConn,
		UpstreamAddr: &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 4444},
		DialUDP: func(network string, laddr, raddr *net.UDPAddr) (*net.UDPConn, error) {
			return nil, fmt.Errorf("boom")
		},
		IdleTimeout: time.Minute,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- p.Serve(ctx)
	}()

	clientConn, err := net.DialUDP("udp", nil, p.Addr().(*net.UDPAddr))
	if err != nil {
		t.Fatalf("DialUDP client: %v", err)
	}
	defer clientConn.Close()

	if _, err := clientConn.Write([]byte("probe")); err != nil {
		t.Fatalf("write probe: %v", err)
	}

	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Serve returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not exit after cancel")
	}
}

func TestSessionEnqueueIncomingReturnsQueueFullWhenFull(t *testing.T) {
	sess := &session{
		toServer: make(chan packet, 1),
		done:     make(chan struct{}),
	}
	sess.toServer <- packet{data: []byte("first")}

	err := sess.enqueueIncoming([]byte("second"))
	if !errors.Is(err, errSessionQueueFull) {
		t.Fatalf("enqueueIncoming: want %v got %v", errSessionQueueFull, err)
	}
}

// A packet the proxy loses because a session's queue is full is not part of
// the profile, so it must be counted, and not as an impairment drop.
func TestProxyCountsPacketsLostToAFullQueue(t *testing.T) {
	listenConn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("ListenUDP: %v", err)
	}
	m := metrics.NewProxy()
	p, err := New(Options{ListenConn: listenConn, UpstreamAddr: listenConn.LocalAddr().(*net.UDPAddr), Logger: slog.New(slog.DiscardHandler), Metrics: m})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	clientConn, err := net.DialUDP("udp", nil, p.Addr().(*net.UDPAddr))
	if err != nil {
		t.Fatalf("DialUDP client: %v", err)
	}
	defer clientConn.Close()

	// A session for this client whose queue is full and never drained.
	key := clientKey(clientConn.LocalAddr().(*net.UDPAddr).AddrPort())
	upstreamConn, err := net.DialUDP("udp", nil, p.upstreamAddr)
	if err != nil {
		t.Fatalf("DialUDP upstream: %v", err)
	}
	sess := &session{owner: p, key: key, upstreamConn: upstreamConn, logger: p.logger, toServer: make(chan packet, 1), done: make(chan struct{})}
	sess.touch()
	sess.toServer <- packet{data: []byte("first")}
	p.sessions[key] = sess

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- p.Serve(ctx) }()
	if _, err := clientConn.Write([]byte("second")); err != nil {
		t.Fatalf("write: %v", err)
	}
	lost := m.QueueFull.WithLabelValues("to_server")
	for deadline := time.Now().Add(5 * time.Second); testutil.ToFloat64(lost) != 1; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("queue-full losses = %v, want 1", testutil.ToFloat64(lost))
		}
	}
	if got := testutil.ToFloat64(m.Drops.WithLabelValues("to_server")); got != 0 {
		t.Errorf("impairment drops = %v, want 0", got)
	}
	cancel()
	if err := <-errCh; err != nil {
		t.Errorf("Serve: %v", err)
	}
}

func TestSessionSeedStable(t *testing.T) {
	// Seeds must not change between releases: profiles are reproducible by
	// seed. Reference values computed with FNV-1a over key.String().
	for _, key := range []string{"127.0.0.1:4443", "[::1]:9", "[fe80::1%en0]:65535", "[2001:db8:1:2:3:4:5:6%a-very-long-zone-name-x]:1"} {
		k := netip.MustParseAddrPort(key)
		h := fnv.New64a()
		_, _ = h.Write([]byte(k.String()))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte("to-server"))
		want := int64(h.Sum64() ^ uint64(42))
		if got := sessionSeed(42, k, "to-server"); got != want {
			t.Fatalf("%s: got %d want %d", key, got, want)
		}
	}
}
