package broker

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"quixiot/internal/metrics"
	"quixiot/internal/wire"
)

func TestBrokerPublishesToSubscribers(t *testing.T) {
	b := New(slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	a := &Session{
		broker:      b,
		outDatagram: make(chan outbound, 1),
		outStream:   make(chan outbound, 1),
		subs:        make(map[string]struct{}),
	}
	c := &Session{
		broker:      b,
		outDatagram: make(chan outbound, 1),
		outStream:   make(chan outbound, 1),
		subs:        make(map[string]struct{}),
	}

	b.subscribe(a, "topic-a")
	b.subscribe(c, "topic-a")
	frame := wire.Frame{Kind: wire.KindPub, Topic: "topic-a", Payload: []byte("hello")}
	b.Publish(frame, SurfaceDatagram)

	for _, sess := range []*Session{a, c} {
		select {
		case item := <-sess.outDatagram:
			got, err := wire.Decode(item.data)
			if err != nil {
				t.Fatalf("decode delivered datagram: %v", err)
			}
			if got.Topic != "topic-a" || string(got.Payload) != "hello" || item.payloadLen != len("hello") {
				t.Fatalf("unexpected frame: %+v", got)
			}
		default:
			t.Fatal("expected datagram delivery")
		}
	}
}

func TestSessionDatagramQueueDropsOldest(t *testing.T) {
	m := metrics.NewServer()
	sess := &Session{
		broker:      New(slog.New(slog.DiscardHandler), m),
		outDatagram: make(chan outbound, 2),
	}

	sess.enqueueDatagram(outbound{topic: "topic", data: []byte("first")})
	sess.enqueueDatagram(outbound{topic: "topic", data: []byte("second")})
	sess.enqueueDatagram(outbound{topic: "topic", data: []byte("third")})

	got1 := <-sess.outDatagram
	got2 := <-sess.outDatagram
	if string(got1.data) != "second" || string(got2.data) != "third" {
		t.Fatalf("queue contents: want second/third got %q/%q", got1.data, got2.data)
	}
	if got := testutil.ToFloat64(m.PubSubDrops.WithLabelValues("wt_datagram", "other", "queue_full")); got != 1 {
		t.Fatalf("queue_full drops = %v, want 1", got)
	}
}

func TestBrokerPublishesStreamFramesToSubscribers(t *testing.T) {
	b := New(slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	subs := make([]*Session, 2)
	for i := range subs {
		subs[i] = &Session{
			broker:      b,
			outDatagram: make(chan outbound, 1),
			outStream:   make(chan outbound, 1),
			subs:        make(map[string]struct{}),
		}
		b.subscribe(subs[i], "cmds")
	}
	b.Publish(wire.Frame{Kind: wire.KindPub, Topic: "cmds", Payload: []byte("reboot")}, SurfaceStream)

	for _, sess := range subs {
		select {
		case item := <-sess.outStream:
			got, err := wire.ReadStreamFrame(bytes.NewReader(item.framed))
			if err != nil {
				t.Fatalf("read delivered stream frame: %v", err)
			}
			if got.Kind != wire.KindPub || got.Topic != "cmds" || string(got.Payload) != "reboot" || item.payloadLen != 6 {
				t.Fatalf("unexpected frame: %+v (payloadLen %d)", got, item.payloadLen)
			}
		default:
			t.Fatal("expected stream delivery")
		}
	}
}

// chanConn is a TCP pubsub connection whose peer is the test.
type chanConn struct {
	in  chan wire.Frame
	out chan []byte
}

func (c chanConn) ReadFrame(ctx context.Context) (wire.Frame, error) {
	select {
	case f, ok := <-c.in:
		if !ok {
			return wire.Frame{}, io.EOF
		}
		return f, nil
	case <-ctx.Done():
		return wire.Frame{}, ctx.Err()
	}
}

func (c chanConn) WriteFrame(context.Context, wire.Frame) error { panic("broker re-encoded a frame") }

func (c chanConn) WriteStreamFrame(_ context.Context, framed []byte) error {
	c.out <- framed
	return nil
}

func (c chanConn) Close() error { return nil }

// TCP sessions get the same once-encoded bytes as QUIC ones, and leave the
// byte counters and the subscriber gauge right.
func TestBrokerFansOutToConnSessions(t *testing.T) {
	m := metrics.NewServer()
	b := New(slog.New(slog.NewTextHandler(io.Discard, nil)), m)
	const topic = "clients/d1/commands"
	conns := make([]chanConn, 2)
	served := make(chan struct{}, len(conns))
	for i := range conns {
		conns[i] = chanConn{in: make(chan wire.Frame), out: make(chan []byte, 1)}
		go func() {
			b.ServeConn(context.Background(), conns[i], "d", "test")
			served <- struct{}{}
		}()
		conns[i].in <- wire.Frame{Kind: wire.KindSub, Topic: topic}
		// Not a pubsub kind: once it is taken, the subscription is in place.
		conns[i].in <- wire.Frame{Kind: wire.KindErr, Topic: topic}
	}
	subscribers := m.PubSubSubscribers.WithLabelValues("commands")
	if got := testutil.ToFloat64(subscribers); got != 2 {
		t.Fatalf("subscribers = %v, want 2", got)
	}

	conns[0].in <- wire.Frame{Kind: wire.KindPub, Topic: topic, Payload: []byte("reboot")}
	var framed [2][]byte
	for i, c := range conns {
		select {
		case framed[i] = <-c.out:
		case <-time.After(5 * time.Second):
			t.Fatalf("conn %d got nothing", i)
		}
		got, err := wire.ReadStreamFrame(bytes.NewReader(framed[i]))
		if err != nil || got.Topic != topic || string(got.Payload) != "reboot" {
			t.Fatalf("conn %d got %+v, %v", i, got, err)
		}
	}
	if &framed[0][0] != &framed[1][0] {
		t.Error("each subscriber got its own copy of the encoded frame")
	}

	for _, c := range conns {
		close(c.in)
	}
	for range conns {
		<-served
	}
	if got := testutil.ToFloat64(subscribers); got != 0 {
		t.Errorf("subscribers = %v after both left, want 0", got)
	}
	for direction, want := range map[string]float64{"in": 6, "out": 12} {
		if got := testutil.ToFloat64(m.Bytes.WithLabelValues("tcp_stream", direction)); got != want {
			t.Errorf("tcp_stream bytes %s = %v, want %v", direction, got, want)
		}
	}
}
