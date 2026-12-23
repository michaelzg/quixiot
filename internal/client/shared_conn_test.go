package client

import (
	"context"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"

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
