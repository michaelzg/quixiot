package broker

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"

	"quixiot/internal/metrics"
	"quixiot/internal/pubsubconn"
	"quixiot/internal/wire"
)

// surfaceConn labels bytes that crossed a TCP pubsub connection.
const surfaceConn Surface = "conn"

const connOutDepth = 256

// ConnSession is a pubsub session over TCP (the h2 and h1 transports). TCP
// has one ordered byte stream and nothing like a datagram, so every frame,
// telemetry included, goes out on it in order and none is dropped: where
// QUIC would lose a datagram, TCP delivers it late.
type ConnSession struct {
	broker   *Broker
	conn     pubsubconn.Conn
	clientID string
	logger   *slog.Logger
	ctx      context.Context
	cancel   context.CancelFunc
	out      chan wire.Frame

	subsMu sync.Mutex
	subs   map[string]struct{}
}

// ServeConn runs a pubsub session on conn until the device goes away or ctx
// ends. It blocks, so an HTTP handler can call it and return when it does.
func (b *Broker) ServeConn(ctx context.Context, conn pubsubconn.Conn, clientID, remote string) {
	if clientID == "" {
		clientID = "anonymous"
	}
	ctx, cancel := context.WithCancel(ctx)
	s := &ConnSession{
		broker:   b,
		conn:     conn,
		clientID: clientID,
		logger:   b.logger.With("client_id", clientID, "remote", remote),
		ctx:      ctx,
		cancel:   cancel,
		out:      make(chan wire.Frame, connOutDepth),
		subs:     make(map[string]struct{}),
	}
	s.logger.Info("pubsub session opened")
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		s.writer()
	}()
	s.reader()
	cancel()
	<-writerDone
	b.removeSession(s)
	_ = conn.Close()
	s.logger.Info("pubsub session closed")
}

func (s *ConnSession) reader() {
	for {
		frame, err := s.conn.ReadFrame(s.ctx)
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, context.Canceled) {
				s.logger.Debug("pubsub conn read ended", "error", err)
			}
			return
		}
		if m := s.broker.metrics; m != nil {
			m.Streams.WithLabelValues("control", "in").Inc()
		}
		switch frame.Kind {
		case wire.KindSub:
			s.subscribe(frame.Topic)
		case wire.KindUnsub:
			s.unsubscribe(frame.Topic)
		case wire.KindPub:
			s.broker.Publish(frame, surfaceConn)
		default:
			s.logger.Warn("ignoring unexpected frame", "kind", frame.Kind, "topic", frame.Topic)
		}
	}
}

func (s *ConnSession) writer() {
	for {
		select {
		case <-s.ctx.Done():
			return
		case frame := <-s.out:
			if err := s.conn.WriteFrame(s.ctx, frame); err != nil {
				s.logger.Debug("pubsub conn write failed", "topic", frame.Topic, "error", err)
				s.cancel()
				return
			}
			if m := s.broker.metrics; m != nil {
				m.Streams.WithLabelValues("delivery", "out").Inc()
				m.Bytes.WithLabelValues(surfaceLabel(surfaceConn), "out").Add(float64(len(frame.Payload)))
			}
		}
	}
}

func (s *ConnSession) enqueueDatagram(frame wire.Frame) { s.enqueueStream(frame) }

func (s *ConnSession) enqueueStream(frame wire.Frame) {
	select {
	case s.out <- frame:
	case <-s.ctx.Done():
	}
}

func (s *ConnSession) subscribe(topic string) {
	s.subsMu.Lock()
	if _, ok := s.subs[topic]; ok {
		s.subsMu.Unlock()
		return
	}
	s.subs[topic] = struct{}{}
	s.subsMu.Unlock()
	s.broker.subscribe(s, topic)
	s.logger.Debug("subscribed", "topic", topic, "kind", metrics.TopicKind(topic))
}

func (s *ConnSession) unsubscribe(topic string) {
	s.subsMu.Lock()
	delete(s.subs, topic)
	s.subsMu.Unlock()
	s.broker.unsubscribe(s, topic)
}
