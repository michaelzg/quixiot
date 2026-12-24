package main

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"quixiot/internal/tlsutil"
)

func TestGenCertsIssuesOneCertPerDevice(t *testing.T) {
	dir := t.TempDir()
	if err := run([]string{"--gen-certs", "--cert-dir", dir, "--clients", "3", "--log-level", "error"}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ca.pem", "server.pem", "clients/client00001.pem", "clients/client00003.key"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("missing %s: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "clients", "client00004.pem")); err == nil {
		t.Error("issued more certs than asked for")
	}
}

func TestRejectsBadCommandMix(t *testing.T) {
	err := run([]string{"--cert-dir", t.TempDir(), "--command-mix", "dance=1", "--log-level", "error"})
	if err == nil || !strings.Contains(err.Error(), "unknown command") {
		t.Fatalf("want unknown command error, got %v", err)
	}
}

func TestServeNeedsThePKI(t *testing.T) {
	err := run([]string{"--cert-dir", t.TempDir(), "--metrics-addr", "", "--log-level", "error"})
	if err == nil || !strings.Contains(err.Error(), "make ws-certs") {
		t.Fatalf("want a hint to run make ws-certs, got %v", err)
	}
}

// TestShutdownStopsAcceptingBeforeGoingAway checks shutdown order: by the time
// a device reads its "going away" close, the listener must already be closed,
// so an immediate redial is refused instead of handshaking with a server that
// is leaving. A second device that never reads keeps the hub busy closing, so
// the old order (sessions first, listener after) is caught reliably.
func TestShutdownStopsAcceptingBeforeGoingAway(t *testing.T) {
	dir := t.TempDir()
	if err := run([]string{"--gen-certs", "--cert-dir", dir, "--clients", "2", "--log-level", "error"}); err != nil {
		t.Fatal(err)
	}
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := probe.Addr().String()
	probe.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- runContext(ctx, []string{"--addr", addr, "--cert-dir", dir, "--metrics-addr", "",
			"--command-rate", "0", "--broadcast-interval", "0", "--summary-every", "0", "--log-level", "error"})
	}()

	dial := func(n int) *websocket.Conn {
		t.Helper()
		paths := tlsutil.FleetPathsIn(dir)
		certFile, keyFile := paths.Client(n)
		tlsConf, err := tlsutil.LoadClientIdentityTLS(paths.CA, certFile, keyFile)
		if err != nil {
			t.Fatal(err)
		}
		client := &http.Client{Transport: &http.Transport{TLSClientConfig: tlsConf}}
		for deadline := time.Now().Add(10 * time.Second); ; {
			conn, _, err := websocket.Dial(context.Background(), "wss://"+addr+"/ws", &websocket.DialOptions{HTTPClient: client})
			if err == nil {
				t.Cleanup(func() { conn.CloseNow() })
				return conn
			}
			if time.Now().After(deadline) {
				t.Fatalf("server never came up: %v", err)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	conn := dial(1)
	silent := dial(2) // never reads, so it never answers the hub's close

	cancel()
	for {
		if _, _, err = conn.Read(context.Background()); err != nil {
			break
		}
	}
	if got := websocket.CloseStatus(err); got != websocket.StatusGoingAway {
		t.Fatalf("close status = %v (%v), want going away", got, err)
	}
	if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
		c.Close()
		t.Fatal("listener still accepting after devices were told to go away")
	}
	silent.CloseNow() // let the hub finish closing
	if err := <-done; err != nil {
		t.Fatalf("run: %v", err)
	}
}
