package client

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"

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

func (nopConn) WriteFrame(context.Context, wire.Frame) error  { return nil }
func (nopConn) ReadFrame(context.Context) (wire.Frame, error) { return wire.Frame{}, io.EOF }
func (nopConn) Close() error                                  { return nil }
