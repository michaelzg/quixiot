package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/quic-go/quic-go"

	"quixiot/internal/metrics"
	"quixiot/internal/pubsubconn"
	"quixiot/internal/wire"
)

const (
	pubsubProtocol = "quixiot-pubsub-v1"
	clientIDHeader = "X-Client-ID"
	maxDatagramLen = 1024
)

type Surface string

const (
	SurfaceDatagram Surface = "datagram"
	SurfaceStream   Surface = "stream"
)

type PubSubMessage struct {
	Topic   string
	Payload []byte
	Surface Surface
}

type PubSubSession struct {
	// quic: a WebTransport session and its control stream.
	session pubsubTransportSession
	control *quic.Stream
	// h2 and h1: one ordered connection carries every frame both ways.
	conn       pubsubconn.Conn
	connCtx    context.Context
	connCancel context.CancelFunc

	logger  *slog.Logger
	metrics *metrics.ClientMetrics

	incoming chan PubSubMessage
	// incomingMu lets several readers deliver while closeIncoming waits for
	// them: a send on a closed channel panics even inside a select.
	incomingMu     sync.RWMutex
	incomingClosed bool

	writeMu         sync.Mutex
	closeOnce       sync.Once
	incomingCloseMu sync.Once

	// Message counters, cached so each message does not hash its labels and
	// lock the CounterVec. One map (topic -> prometheus.Counter) for each
	// surface and direction; topics per device are few and fixed.
	counters [4]sync.Map
}

func (c *Client) ConnectPubSub(ctx context.Context, clientID string) (*PubSubSession, error) {
	if clientID == "" {
		return nil, fmt.Errorf("client: client ID is required")
	}
	if c.tcp != nil {
		return c.connectPubSubTCP(ctx, clientID)
	}

	sess, resp, err := c.connectPubSubTransport(ctx, clientID)
	if err != nil {
		return nil, fmt.Errorf("client: dial pubsub: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("client: pubsub status %s", resp.Status)
	}

	control, err := sess.OpenStreamSync(ctx)
	if err != nil {
		_ = sess.Close()
		return nil, fmt.Errorf("client: open control stream: %w", err)
	}

	ps := &PubSubSession{
		session:  sess,
		control:  control,
		logger:   c.logger.With("client_id", clientID),
		metrics:  c.metrics,
		incoming: make(chan PubSubMessage, 256),
	}
	go ps.readDatagrams()
	go ps.readUniStreams()
	go func() {
		<-sess.Context().Done()
		ps.closeIncoming()
	}()
	return ps, nil
}

func (p *PubSubSession) Subscribe(ctx context.Context, topic string) error {
	return p.writeControl(ctx, wire.Frame{Kind: wire.KindSub, Topic: topic})
}

func (p *PubSubSession) Unsubscribe(ctx context.Context, topic string) error {
	return p.writeControl(ctx, wire.Frame{Kind: wire.KindUnsub, Topic: topic})
}

func (p *PubSubSession) PublishStream(ctx context.Context, topic string, payload []byte) error {
	// writeControl encodes synchronously, so payload need not be copied.
	if err := p.writeControl(ctx, wire.Frame{Kind: wire.KindPub, Topic: topic, Payload: payload}); err != nil {
		return err
	}
	p.count(SurfaceStream, "out", topic)
	return nil
}

func (p *PubSubSession) PublishDatagram(topic string, payload []byte) error {
	// Both ways of sending encode the frame, and so copy payload, before they
	// return; no pre-copy needed.
	frame := wire.Frame{Kind: wire.KindPub, Topic: topic, Payload: payload}
	if p.conn != nil {
		// TCP has no datagrams: telemetry waits its turn on the one stream.
		if err := p.conn.WriteFrame(p.connCtx, frame); err != nil {
			return fmt.Errorf("client: publish %s: %w", topic, err)
		}
		p.count(SurfaceStream, "out", topic)
		return nil
	}
	data, err := wire.Encode(frame)
	if err != nil {
		return err
	}
	if len(data) > maxDatagramLen {
		return fmt.Errorf("client: datagram frame too large: %d bytes", len(data))
	}
	if err := p.session.SendDatagram(data); err != nil {
		return fmt.Errorf("client: send datagram: %w", err)
	}
	p.count(SurfaceDatagram, "out", topic)
	return nil
}

func (p *PubSubSession) count(surface Surface, direction, topic string) {
	if p.metrics == nil {
		return
	}
	i := 0
	if surface == SurfaceStream {
		i += 2
	}
	if direction == "out" {
		i++
	}
	if c, ok := p.counters[i].Load(topic); ok {
		c.(prometheus.Counter).Inc()
		return
	}
	c := p.metrics.PubSubMessages.WithLabelValues(string(surface), direction, metrics.TopicKind(topic))
	p.counters[i].Store(topic, c)
	c.Inc()
}

func (p *PubSubSession) Messages() <-chan PubSubMessage {
	return p.incoming
}

func (p *PubSubSession) Close() error {
	var closeErr error
	p.closeOnce.Do(func() {
		if p.conn != nil {
			p.connCancel()
			closeErr = p.conn.Close()
			return
		}
		if p.control != nil {
			if err := p.control.Close(); err != nil && closeErr == nil {
				closeErr = err
			}
		}
		if p.session != nil {
			if err := p.session.Close(); err != nil && closeErr == nil {
				closeErr = err
			}
		}
	})
	return closeErr
}

func (p *PubSubSession) writeControl(ctx context.Context, frame wire.Frame) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	if p.conn != nil {
		if err := p.conn.WriteFrame(ctx, frame); err != nil {
			return fmt.Errorf("client: write control frame: %w", err)
		}
		return nil
	}

	p.writeMu.Lock()
	defer p.writeMu.Unlock()

	if err := p.control.SetWriteDeadline(deadlineFromContext(ctx)); err != nil {
		return fmt.Errorf("client: set control deadline: %w", err)
	}
	defer p.control.SetWriteDeadline(deadlineFromContext(nil))

	if err := wire.WriteStreamFrame(p.control, frame); err != nil {
		return fmt.Errorf("client: write control frame: %w", err)
	}
	return nil
}

func (p *PubSubSession) readDatagrams() {
	for {
		data, err := p.session.ReceiveDatagram(p.session.Context())
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				p.logger.Debug("pubsub datagram reader stopped", "error", err)
			}
			return
		}
		// The datagram buffer is ours (quic-go allocates one per datagram),
		// so decode without copying the payload.
		frame, err := wire.DecodeOwned(data)
		if err != nil {
			p.logger.Warn("drop invalid pubsub datagram", "error", err)
			continue
		}
		p.deliver(frame, SurfaceDatagram)
	}
}

func (p *PubSubSession) readUniStreams() {
	for {
		str, err := p.session.AcceptUniStream(p.session.Context())
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				p.logger.Debug("pubsub uni stream reader stopped", "error", err)
			}
			return
		}
		go p.readUniStream(str)
	}
}

func (p *PubSubSession) readUniStream(str *quic.ReceiveStream) {
	for {
		frame, err := wire.ReadStreamFrame(str)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				p.logger.Warn("read pubsub stream frame failed", "error", err)
			}
			return
		}
		p.deliver(frame, SurfaceStream)
	}
}

func (p *PubSubSession) deliver(frame wire.Frame, surface Surface) {
	if frame.Kind != wire.KindPub {
		return
	}
	// Every reader passes frames whose payload buffer belongs to this message
	// alone (a fresh datagram, or a buffer read for the frame), so the payload
	// is handed over without another copy.
	msg := PubSubMessage{
		Topic:   frame.Topic,
		Payload: frame.Payload,
		Surface: surface,
	}
	p.count(surface, "in", frame.Topic)
	p.incomingMu.RLock()
	defer p.incomingMu.RUnlock()
	if p.incomingClosed {
		return
	}
	select {
	case p.incoming <- msg:
	case <-p.done():
	}
}

func (p *PubSubSession) done() <-chan struct{} {
	if p.conn != nil {
		return p.connCtx.Done()
	}
	return p.session.Context().Done()
}

// connectPubSubTCP opens pubsub for the h2 and h1 transports: an HTTP/2
// stream on the device's one connection, or a WebSocket on its own.
func (c *Client) connectPubSubTCP(ctx context.Context, clientID string) (*PubSubSession, error) {
	hdr := http.Header{clientIDHeader: []string{clientID}}
	var (
		conn pubsubconn.Conn
		err  error
	)
	if c.transport == metrics.TransportH2 {
		conn, err = pubsubconn.DialH2(ctx, c.baseURL+"/pubsub", c.tcp.forRole(connPubSub), hdr)
	} else {
		conn, err = pubsubconn.DialH1(ctx, "wss"+strings.TrimPrefix(c.baseURL, "https")+"/pubsub", c.tcp.forRole(connPubSub), hdr)
	}
	if err != nil {
		return nil, fmt.Errorf("client: dial pubsub: %w", err)
	}
	connCtx, cancel := context.WithCancel(context.Background())
	ps := &PubSubSession{
		conn:       conn,
		connCtx:    connCtx,
		connCancel: cancel,
		logger:     c.logger.With("client_id", clientID),
		metrics:    c.metrics,
		incoming:   make(chan PubSubMessage, 256),
	}
	go ps.readConn()
	return ps, nil
}

func (p *PubSubSession) readConn() {
	defer p.closeIncoming()
	defer p.connCancel()
	for {
		frame, err := p.conn.ReadFrame(p.connCtx)
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, context.Canceled) {
				p.logger.Debug("pubsub conn reader stopped", "error", err)
			}
			return
		}
		p.deliver(frame, SurfaceStream)
	}
}

// closeIncoming closes Messages once the session is done. Callers end the
// session first, so a deliver blocked on a full channel returns and lets go
// of the read lock.
func (p *PubSubSession) closeIncoming() {
	p.incomingCloseMu.Do(func() {
		p.incomingMu.Lock()
		defer p.incomingMu.Unlock()
		p.incomingClosed = true
		close(p.incoming)
	})
}

func deadlineFromContext(ctx context.Context) (deadline time.Time) {
	if ctx == nil {
		return time.Time{}
	}
	deadline, _ = ctx.Deadline()
	return deadline
}
