package client

import (
	"testing"
	"time"

	"quixiot/internal/metrics"
	"quixiot/internal/tlsutil"
)

func TestParseTransport(t *testing.T) {
	for in, want := range map[string]string{
		"":     metrics.TransportQUIC,
		"quic": metrics.TransportQUIC,
		"h2":   metrics.TransportH2,
		"h1":   metrics.TransportH1,
	} {
		got, err := ParseTransport(in)
		if err != nil || got != want {
			t.Errorf("ParseTransport(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"tcp", "H2", "http/1.1", "h3"} {
		if _, err := ParseTransport(bad); err == nil {
			t.Errorf("ParseTransport(%q) accepted", bad)
		}
	}
}

func TestNewPicksTheTransportsConnections(t *testing.T) {
	ca := writeTestCA(t)
	for _, tc := range []struct {
		transport string
		tcp       bool
		// roles that get their own HTTP client
		distinct int
	}{
		{metrics.TransportQUIC, false, 1},
		{metrics.TransportH2, true, 1},
		{metrics.TransportH1, true, 2},
	} {
		c, err := New(Options{BaseURL: "https://127.0.0.1:1", CAFile: ca, Transport: tc.transport})
		if err != nil {
			t.Fatalf("New(%s): %v", tc.transport, err)
		}
		if c.Transport() != tc.transport {
			t.Errorf("Transport() = %q, want %q", c.Transport(), tc.transport)
		}
		if (c.tcp != nil) != tc.tcp {
			t.Errorf("%s: TCP transports set = %v, want %v", tc.transport, c.tcp != nil, tc.tcp)
		}
		// Polls and uploads share a connection in quic and h2, and do not in h1.
		poll, upload := c.clientFor(connPoll), c.clientFor(connUpload)
		if same := poll == upload; same != (tc.distinct == 1) {
			t.Errorf("%s: polls and uploads share a client = %v", tc.transport, same)
		}
		_ = c.Close()
	}
	if _, err := New(Options{BaseURL: "https://127.0.0.1:1", CAFile: ca, Transport: "udp"}); err == nil {
		t.Error("New accepted transport udp")
	}
}

func writeTestCA(t *testing.T) string {
	t.Helper()
	paths, err := tlsutil.GenerateLocal(t.TempDir(), []string{"127.0.0.1"}, time.Hour)
	if err != nil {
		t.Fatalf("GenerateLocal: %v", err)
	}
	return paths.CA
}
