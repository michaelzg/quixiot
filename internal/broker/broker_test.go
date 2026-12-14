package broker

import (
	"bytes"
	"io"
	"log/slog"
	"testing"

	"quixiot/internal/wire"
)

func TestBrokerPublishesToSubscribers(t *testing.T) {
	b := New(slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	a := &Session{
		broker:      b,
		outDatagram: make(chan outboundDatagram, 1),
		outStream:   make(chan outboundStream, 1),
		subs:        make(map[string]struct{}),
	}
	c := &Session{
		broker:      b,
		outDatagram: make(chan outboundDatagram, 1),
		outStream:   make(chan outboundStream, 1),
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
	sess := &Session{
		outDatagram: make(chan outboundDatagram, 2),
	}

	sess.enqueueDatagram(outboundDatagram{topic: "topic", data: []byte("first")})
	sess.enqueueDatagram(outboundDatagram{topic: "topic", data: []byte("second")})
	sess.enqueueDatagram(outboundDatagram{topic: "topic", data: []byte("third")})

	got1 := <-sess.outDatagram
	got2 := <-sess.outDatagram
	if string(got1.data) != "second" || string(got2.data) != "third" {
		t.Fatalf("queue contents: want second/third got %q/%q", got1.data, got2.data)
	}
}

func TestBrokerPublishesStreamFramesToSubscribers(t *testing.T) {
	b := New(slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	subs := make([]*Session, 2)
	for i := range subs {
		subs[i] = &Session{
			broker:      b,
			outDatagram: make(chan outboundDatagram, 1),
			outStream:   make(chan outboundStream, 1),
			subs:        make(map[string]struct{}),
		}
		b.subscribe(subs[i], "cmds")
	}
	b.Publish(wire.Frame{Kind: wire.KindPub, Topic: "cmds", Payload: []byte("reboot")}, SurfaceStream)

	for _, sess := range subs {
		select {
		case item := <-sess.outStream:
			got, err := wire.ReadStreamFrame(bytes.NewReader(item.data))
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
