package client

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/webtransport-go"

	"quixiot/internal/tlsutil"
)

// TestFailedDialLeavesTheClientUsable: the QUIC handshake completes, but the
// connection dies or the caller gives up before the server's HTTP/3 SETTINGS
// arrive. That call must fail, and so must the next one, rather than both
// waiting forever on the lock the failed dial still held.
func TestFailedDialLeavesTheClientUsable(t *testing.T) {
	for _, tc := range []struct {
		name       string
		peerCloses bool
	}{
		{"connection dies", true},
		{"caller gives up", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			paths, err := tlsutil.GenerateLocal(t.TempDir(), []string{"127.0.0.1"}, time.Hour)
			if err != nil {
				t.Fatalf("GenerateLocal: %v", err)
			}
			tlsConf, err := tlsutil.LoadServerTLS(paths.Server, paths.ServerKey)
			if err != nil {
				t.Fatalf("LoadServerTLS: %v", err)
			}
			tlsConf.NextProtos = []string{http3.NextProtoH3}
			ln, err := quic.ListenAddr("127.0.0.1:0", tlsConf, quicConfig())
			if err != nil {
				t.Fatalf("ListenAddr: %v", err)
			}
			defer ln.Close()
			go func() {
				for {
					conn, err := ln.Accept(context.Background())
					if err != nil {
						return
					}
					if tc.peerCloses {
						_ = conn.CloseWithError(0, "no settings for you")
					}
				}
			}()

			c, err := New(Options{
				BaseURL: "https://" + ln.Addr().(*net.UDPAddr).String(),
				CAFile:  paths.CA,
				Logger:  slog.New(slog.DiscardHandler),
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			for call := 1; call <= 2; call++ {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				done := make(chan error, 1)
				go func() {
					_, err := c.GetConfig(ctx, "device00001")
					done <- err
				}()
				select {
				case err := <-done:
					if err == nil {
						t.Errorf("call %d succeeded without HTTP/3 settings", call)
					}
				case <-time.After(15 * time.Second):
					t.Fatalf("call %d still hanging long after its 1 s deadline", call)
				}
				cancel()
			}
			if err := c.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
		})
	}
}

// TestConnectPubSubStopsWithItsContext: the server takes the CONNECT request
// and never answers it, on a connection that is otherwise fine.
func TestConnectPubSubStopsWithItsContext(t *testing.T) {
	paths, err := tlsutil.GenerateLocal(t.TempDir(), []string{"127.0.0.1"}, time.Hour)
	if err != nil {
		t.Fatalf("GenerateLocal: %v", err)
	}
	tlsConf, err := tlsutil.LoadServerTLS(paths.Server, paths.ServerKey)
	if err != nil {
		t.Fatalf("LoadServerTLS: %v", err)
	}
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenPacket: %v", err)
	}
	defer pc.Close()
	asked := make(chan struct{}, 1)
	srv := &http3.Server{
		TLSConfig:       http3.ConfigureTLSConfig(tlsConf),
		EnableDatagrams: true,
		Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			asked <- struct{}{}
			<-r.Context().Done()
		}),
	}
	webtransport.ConfigureHTTP3Server(srv)
	go func() { _ = srv.Serve(pc) }()
	defer srv.Close()

	c, err := New(Options{
		BaseURL: "https://" + pc.LocalAddr().String(),
		CAFile:  paths.CA,
		Logger:  slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer c.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := c.ConnectPubSub(ctx, "device00001")
		done <- err
	}()
	select {
	case <-asked:
	case err := <-done:
		t.Fatalf("ConnectPubSub returned before the server saw the request: %v", err)
	case <-time.After(15 * time.Second):
		t.Fatal("the server never saw the request")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Error("ConnectPubSub succeeded without an answer")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("ConnectPubSub still waiting 10 s after its context ended")
	}
}

// A delivery stream can arrive while the session closes. Queueing it must not
// panic, as it would if closing the session closed the queue.
func TestUniStreamDuringCloseDoesNotPanic(t *testing.T) {
	for range 200 {
		ctx, cancel := context.WithCancelCause(context.Background())
		s := &pubsubTransportSessionImpl{
			shared: &sharedConn{}, ctx: ctx, cancel: cancel, uniQueue: make(chan *quic.ReceiveStream, 64),
		}
		var wg sync.WaitGroup
		wg.Go(func() {
			for range 20 {
				select { // enqueueUniStream without touching a real stream on ctx.Done
				case <-s.ctx.Done():
				case s.uniQueue <- nil:
				}
			}
		})
		s.closeWithCause(context.Canceled)
		wg.Wait()
	}
}
