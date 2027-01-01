package client

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"quixiot/internal/metrics"
	"quixiot/internal/wire"
)

// TestDeliverRacesCloseIncoming: readers of a QUIC session (datagrams and
// streams) keep delivering while the session ends and Messages is closed.
// Before the read lock, a deliver that picked the send case after the close
// panicked with "send on closed channel".
func TestDeliverRacesCloseIncoming(t *testing.T) {
	for range 200 {
		ctx, cancel := context.WithCancel(context.Background())
		p := &PubSubSession{
			conn:       nopConn{},
			connCtx:    ctx,
			connCancel: cancel,
			logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
			incoming:   make(chan PubSubMessage, 1),
		}
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 8 {
					p.deliver(wire.Frame{Kind: wire.KindPub, Topic: "telemetry"}, SurfaceDatagram)
				}
			}()
		}
		cancel()
		p.closeIncoming()
		wg.Wait()
		for range p.incoming {
		}
	}
}

type nopConn struct{}

func (nopConn) WriteFrame(context.Context, wire.Frame) error   { return nil }
func (nopConn) WriteStreamFrame(context.Context, []byte) error { return nil }
func (nopConn) ReadFrame(context.Context) (wire.Frame, error)  { return wire.Frame{}, io.EOF }
func (nopConn) Close() error                                   { return nil }

// The counters are cached by topic but labelled by topic kind, so two devices'
// topics share one series, and surfaces and directions stay apart.
func TestMessageCountersKeepTheirLabels(t *testing.T) {
	m := metrics.NewClient(metrics.TransportQUIC)
	p := &PubSubSession{metrics: m}
	for range 2 {
		p.count(SurfaceDatagram, "out", "clients/a/telemetry")
		p.count(SurfaceDatagram, "out", "clients/b/telemetry")
		p.count(SurfaceDatagram, "in", "clients/a/telemetry")
		p.count(SurfaceStream, "in", "clients/a/commands")
	}
	for _, c := range []struct {
		surface, direction, kind string
		want                     float64
	}{
		{"datagram", "out", "telemetry", 4},
		{"datagram", "in", "telemetry", 2},
		{"stream", "in", "commands", 2},
		{"stream", "out", "commands", 0},
	} {
		if got := testutil.ToFloat64(m.PubSubMessages.WithLabelValues(c.surface, c.direction, c.kind)); got != c.want {
			t.Errorf("%s %s %s = %v, want %v", c.surface, c.direction, c.kind, got, c.want)
		}
	}
}
