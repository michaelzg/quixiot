package server_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"quixiot/internal/client"
	"quixiot/internal/metrics"
	"quixiot/internal/server"
	"quixiot/internal/tlsutil"
)

func startTCPServer(t *testing.T, transport string, sm *metrics.ServerMetrics) (string, string) {
	t.Helper()
	paths, err := tlsutil.GenerateLocal(t.TempDir(), []string{"127.0.0.1", "localhost"}, time.Hour)
	if err != nil {
		t.Fatalf("GenerateLocal: %v", err)
	}
	tlsConf, err := tlsutil.LoadServerTLS(paths.Server, paths.ServerKey)
	if err != nil {
		t.Fatalf("LoadServerTLS: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	srv, err := server.NewTCP(server.TCPOptions{
		Listener: ln, TLSConfig: tlsConf, Transport: transport,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Version: "tcp-test",
		UploadDir: t.TempDir(), Metrics: sm,
	})
	if err != nil {
		t.Fatalf("NewTCP: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-errCh; err != nil {
			t.Errorf("Serve: %v", err)
		}
	})
	return "https://" + ln.Addr().String(), paths.CA
}

// runWorkloads polls, uploads, and round-trips a command and a telemetry
// message through the broker on one client.
func runWorkloads(t *testing.T, c *client.Client) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	waitForServerReady(t, c)
	if _, err := c.GetConfig(ctx, "device-1"); err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	res, err := c.UploadDeterministic(ctx, "device-1-000.bin", 256<<10, 7)
	if err != nil {
		t.Fatalf("UploadDeterministic: %v", err)
	}
	if res.Bytes != 256<<10 {
		t.Fatalf("uploaded %d bytes", res.Bytes)
	}
	ps, err := c.ConnectPubSub(ctx, "device-1")
	if err != nil {
		t.Fatalf("ConnectPubSub: %v", err)
	}
	defer ps.Close()
	for _, topic := range []string{"site/1/commands", "site/1/telemetry"} {
		if err := ps.Subscribe(ctx, topic); err != nil {
			t.Fatalf("Subscribe %s: %v", topic, err)
		}
	}
	// Subscriptions are applied in order with publishes on the same
	// connection, so the first publish after them is delivered.
	if err := ps.PublishStream(ctx, "site/1/commands", []byte("reboot")); err != nil {
		t.Fatalf("PublishStream: %v", err)
	}
	if err := ps.PublishDatagram("site/1/telemetry", []byte("21.5C")); err != nil {
		t.Fatalf("PublishDatagram: %v", err)
	}
	got := map[string][]byte{}
	for len(got) < 2 {
		select {
		case m := <-ps.Messages():
			if m.Surface != client.SurfaceStream {
				t.Errorf("%s arrived on %s; over TCP everything is one ordered stream", m.Topic, m.Surface)
			}
			got[m.Topic] = m.Payload
		case <-ctx.Done():
			t.Fatalf("messages received: %v", got)
		}
	}
	if !bytes.Equal(got["site/1/commands"], []byte("reboot")) || !bytes.Equal(got["site/1/telemetry"], []byte("21.5C")) {
		t.Fatalf("payloads %q", got)
	}
}

// h2: polls, uploads and pubsub all share one TCP connection, so a lost
// upload segment stalls the others.
func TestH2SharesOneTCPConnectionAcrossAllWorkloads(t *testing.T) {
	sm := metrics.NewServer()
	baseURL, ca := startTCPServer(t, metrics.TransportH2, sm)
	c, err := client.New(client.Options{BaseURL: baseURL, CAFile: ca, Transport: metrics.TransportH2,
		Metrics: metrics.NewClient(metrics.TransportH2)})
	if err != nil {
		t.Fatalf("client.New: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	runWorkloads(t, c)
	if got := testutil.ToFloat64(sm.ConnectionsTotal); got != 1 {
		t.Fatalf("server accepted %v TCP connections, want 1", got)
	}
}

// h1: one connection each for polls, uploads and the pubsub WebSocket.
func TestH1OpensAConnectionPerWorkload(t *testing.T) {
	sm := metrics.NewServer()
	baseURL, ca := startTCPServer(t, metrics.TransportH1, sm)
	cm := metrics.NewClient(metrics.TransportH1)
	c, err := client.New(client.Options{BaseURL: baseURL, CAFile: ca, Transport: metrics.TransportH1, Metrics: cm})
	if err != nil {
		t.Fatalf("client.New: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	runWorkloads(t, c)
	if got := testutil.ToFloat64(sm.ConnectionsTotal); got != 3 {
		t.Fatalf("server accepted %v TCP connections, want 3", got)
	}
	// One TLS handshake per workload's connection.
	mfs, err := cm.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	handshakes := map[string]uint64{}
	for _, mf := range mfs {
		if mf.GetName() != "quixiot_client_handshake_duration_seconds" {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() == "conn" {
					handshakes[lp.GetValue()] += m.GetHistogram().GetSampleCount()
				}
			}
		}
	}
	for _, conn := range []string{"poll", "upload", "pubsub"} {
		if handshakes[conn] != 1 {
			t.Errorf("client %s handshakes = %d, want 1 (all: %v)", conn, handshakes[conn], handshakes)
		}
	}
}

// A device only gets the protocol under test: an h2 client cannot fall back
// to HTTP/1.1 on an h1 server, and the other way round.
func TestTCPTransportsDoNotNegotiateDown(t *testing.T) {
	for _, tc := range []struct{ server, client string }{
		{metrics.TransportH1, metrics.TransportH2},
		{metrics.TransportH2, metrics.TransportH1},
	} {
		baseURL, ca := startTCPServer(t, tc.server, metrics.NewServer())
		c, err := client.New(client.Options{BaseURL: baseURL, CAFile: ca, Transport: tc.client})
		if err != nil {
			t.Fatalf("client.New: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		if _, err := c.GetState(ctx); err == nil {
			t.Errorf("%s client reached an %s server", tc.client, tc.server)
		}
		cancel()
		_ = c.Close()
	}
}

func TestNewTCPRejectsOtherTransports(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	paths, err := tlsutil.GenerateLocal(t.TempDir(), []string{"127.0.0.1"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	tlsConf, err := tlsutil.LoadServerTLS(paths.Server, paths.ServerKey)
	if err != nil {
		t.Fatal(err)
	}
	for _, tr := range []string{"", "quic", "h3"} {
		if _, err := server.NewTCP(server.TCPOptions{Listener: ln, TLSConfig: tlsConf, Transport: tr, UploadDir: t.TempDir()}); err == nil {
			t.Errorf("NewTCP accepted transport %q", tr)
		}
	}
}
