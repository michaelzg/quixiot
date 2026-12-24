package proxy

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"syscall"
	"testing"
	"time"

	"quixiot/internal/impair"
	"quixiot/internal/metrics"
)

// startEchoProxy wires client -> proxy -> UDP echo server and returns the
// client socket already connected to the proxy.
func startEchoProxy(b *testing.B, profile impair.Profile) *net.UDPConn {
	b.Helper()
	echo, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		b.Fatal(err)
	}
	_ = echo.SetReadBuffer(ReadBufferSize)
	go func() {
		buf := make([]byte, maxPacketSize)
		for {
			n, addr, err := echo.ReadFromUDPAddrPort(buf)
			if err != nil {
				return
			}
			_, _ = echo.WriteToUDPAddrPort(buf[:n], addr)
		}
	}()
	b.Cleanup(func() { _ = echo.Close() })

	listen, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		b.Fatal(err)
	}
	p, err := New(Options{
		ListenConn:   listen,
		UpstreamAddr: echo.LocalAddr().(*net.UDPAddr),
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		Profile:      profile,
		Metrics:      metrics.NewProxy(),
	})
	if err != nil {
		b.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = p.Serve(ctx); close(done) }()
	b.Cleanup(func() { cancel(); <-done })

	client, err := net.DialUDP("udp", nil, listen.LocalAddr().(*net.UDPAddr))
	if err != nil {
		b.Fatal(err)
	}
	_ = client.SetReadBuffer(ReadBufferSize)
	b.Cleanup(func() { _ = client.Close() })
	return client
}

// benchmarkProxyEcho measures one packet's full trip client->proxy->upstream
// ->proxy->client, keeping `window` packets in flight. Lost packets (none on
// loopback in practice) are tolerated via a read deadline.
func benchmarkProxyEcho(b *testing.B, profile impair.Profile, window int) {
	client := startEchoProxy(b, profile)
	pkt := make([]byte, 1200)
	buf := make([]byte, maxPacketSize)

	// Warm up: open the session.
	_, _ = client.Write(pkt)
	_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := client.Read(buf); err != nil {
		b.Fatalf("warmup: %v", err)
	}

	b.SetBytes(int64(len(pkt)))
	b.ReportAllocs()
	cpuStart := processCPU()
	b.ResetTimer()
	sent, recv, lost := 0, 0, 0
	for recv+lost < b.N {
		for sent < b.N && sent-(recv+lost) < window {
			if _, err := client.Write(pkt); err != nil {
				b.Fatal(err)
			}
			sent++
		}
		_ = client.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		if _, err := client.Read(buf); err != nil {
			lost += sent - (recv + lost)
			continue
		}
		recv++
	}
	b.StopTimer()
	// Process CPU time (user+sys) per round trip covers the proxy, the echo
	// server and the client together. Unlike wall time it does not count
	// time spent waiting for a core, so it stays meaningful on a busy host.
	b.ReportMetric(float64(processCPU()-cpuStart)/float64(b.N), "cpu-ns/op")
	if lost > 0 {
		b.ReportMetric(float64(lost)/float64(b.N), "lost/op")
	}
}

func BenchmarkProxyEchoPassthrough(b *testing.B) {
	benchmarkProxyEcho(b, impair.PassthroughProfile(), 32)
}

func BenchmarkProxyEchoPassthroughPingPong(b *testing.B) {
	benchmarkProxyEcho(b, impair.PassthroughProfile(), 1)
}

// BenchmarkProxyEchoImpaired runs every packet through the impairment
// pipeline (100us latency each way, no loss) so the scheduled path is timed.
func BenchmarkProxyEchoImpaired(b *testing.B) {
	dir := impair.DirectionConfig{Latency: 100 * time.Microsecond}
	benchmarkProxyEcho(b, impair.Profile{Name: "bench", ToServer: dir, ToClient: dir}, 32)
}

func BenchmarkSessionSeed(b *testing.B) {
	key := netip.MustParseAddrPort("127.0.0.1:54321")
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = sessionSeed(42, key, "to-server")
	}
}

func processCPU() time.Duration {
	var ru syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}
