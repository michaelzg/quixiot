package pubsubconn

import (
	"bytes"
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"quixiot/internal/wire"
)

func echo(t *testing.T, accept func(http.ResponseWriter, *http.Request) (Conn, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/state" {
			_, _ = w.Write([]byte("ok"))
			return
		}
		c, err := accept(w, r)
		if err != nil {
			t.Errorf("accept: %v", err)
			return
		}
		defer c.Close()
		for {
			f, err := c.ReadFrame(r.Context())
			if err != nil {
				return
			}
			f.Topic = "echo/" + f.Topic
			if err := c.WriteFrame(r.Context(), f); err != nil {
				return
			}
		}
	}
}

func roundTrip(t *testing.T, ctx context.Context, c Conn) {
	t.Helper()
	for i, payload := range [][]byte{[]byte("a"), bytes.Repeat([]byte{7}, 300), nil} {
		in := wire.Frame{Kind: wire.KindPub, Topic: "clients/d/commands", Payload: payload}
		framed, err := wire.AppendStreamFrame(nil, in)
		if err != nil {
			t.Fatal(err)
		}
		for name, write := range map[string]func() error{
			"WriteFrame":       func() error { return c.WriteFrame(ctx, in) },
			"WriteStreamFrame": func() error { return c.WriteStreamFrame(ctx, framed) },
		} {
			if err := write(); err != nil {
				t.Fatalf("%s %d: %v", name, i, err)
			}
			got, err := c.ReadFrame(ctx)
			if err != nil {
				t.Fatalf("read %d after %s: %v", i, name, err)
			}
			if got.Kind != in.Kind || got.Topic != "echo/"+in.Topic || !bytes.Equal(got.Payload, in.Payload) {
				t.Fatalf("read %d after %s: got %+v", i, name, got)
			}
		}
	}
}

// A device's polls and its pubsub stream must share one TCP connection over h2.
func TestH2StreamSharesTheConnectionWithRequests(t *testing.T) {
	var conns atomic.Int32
	srv := httptest.NewUnstartedServer(echo(t, AcceptH2))
	srv.EnableHTTP2 = true
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	srv.StartTLS()
	defer srv.Close()

	tr := srv.Client().Transport.(*http.Transport).Clone()
	tr.ForceAttemptHTTP2 = true
	tr.MaxConnsPerHost = 1
	client := &http.Client{Transport: tr}
	resp, err := client.Get(srv.URL + "/state")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.ProtoMajor != 2 {
		t.Fatalf("GET went over %s", resp.Proto)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := DialH2(ctx, srv.URL+"/pubsub", client, nil)
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, ctx, c)
	// Another request while the stream is open rides the same connection.
	resp, err = client.Get(srv.URL + "/state")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	_ = c.Close()
	if n := conns.Load(); n != 1 {
		t.Fatalf("%d TCP connections, want polls and pubsub on one", n)
	}
}

func TestH1WebSocketRoundTrip(t *testing.T) {
	srv := httptest.NewUnstartedServer(echo(t, AcceptH1))
	srv.StartTLS()
	defer srv.Close()
	tr := srv.Client().Transport.(*http.Transport).Clone()
	tr.ForceAttemptHTTP2 = false
	tr.TLSClientConfig.NextProtos = []string{"http/1.1"}
	tr.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := DialH1(ctx, "wss"+srv.URL[len("https"):]+"/pubsub", &http.Client{Transport: tr}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	roundTrip(t, ctx, c)
}

func TestAcceptH2RejectsPlainRequests(t *testing.T) {
	rec := httptest.NewRecorder()
	if _, err := AcceptH2(rec, httptest.NewRequest(http.MethodGet, "/pubsub", nil)); err == nil {
		t.Fatal("AcceptH2 accepted a plain GET")
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d", rec.Code)
	}
}
