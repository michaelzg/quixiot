package client

import (
	"context"
	"errors"
	"testing"

	"github.com/quic-go/quic-go"

	"quixiot/internal/metrics"
)

// fakeTransport is a pubsubTransportSession that discards sends.
type fakeTransport struct{ ctx context.Context }

func (f fakeTransport) Context() context.Context { return f.ctx }
func (f fakeTransport) OpenStreamSync(context.Context) (*quic.Stream, error) {
	return nil, errors.New("unsupported")
}
func (f fakeTransport) AcceptUniStream(context.Context) (*quic.ReceiveStream, error) {
	return nil, errors.New("unsupported")
}
func (f fakeTransport) SendDatagram([]byte) error                       { return nil }
func (f fakeTransport) ReceiveDatagram(context.Context) ([]byte, error) { return nil, context.Canceled }
func (f fakeTransport) Close() error                                    { return nil }

// BenchmarkPublishDatagram is the device-side cost of one telemetry publish
// (excluding the QUIC send itself), with client metrics enabled.
func BenchmarkPublishDatagram(b *testing.B) {
	ps := &PubSubSession{
		session: fakeTransport{ctx: context.Background()},
		metrics: metrics.NewClient(metrics.TransportQUIC),
	}
	payload := make([]byte, 128)
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if err := ps.PublishDatagram("clients/device-0042/telemetry", payload); err != nil {
				b.Fatal(err)
			}
		}
	})
}
