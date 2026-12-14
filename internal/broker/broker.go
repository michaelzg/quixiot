package broker

import (
	"log/slog"
	"sync"

	"github.com/prometheus/client_golang/prometheus"

	"quixiot/internal/metrics"
	"quixiot/internal/wire"
)

type Surface string

const (
	SurfaceDatagram Surface = "datagram"
	SurfaceStream   Surface = "stream"
)

type Broker struct {
	logger  *slog.Logger
	metrics *metrics.ServerMetrics
	stats   brokerStats

	mu     sync.RWMutex
	topics map[string]map[*Session]struct{}
}

func New(log *slog.Logger, m *metrics.ServerMetrics) *Broker {
	if log == nil {
		log = slog.Default()
	}
	return &Broker{
		logger:  log,
		metrics: m,
		stats:   newBrokerStats(m),
		topics:  make(map[string]map[*Session]struct{}),
	}
}

// brokerStats holds metric children resolved once at construction, so the
// per-message path does not hash label values and lock the vec each time.
// Every field is nil when metrics are disabled.
type brokerStats struct {
	datagramIn, datagramOut prometheus.Counter
	streamIn, streamOut     prometheus.Counter
	controlIn, deliveryOut  prometheus.Counter
}

func newBrokerStats(m *metrics.ServerMetrics) brokerStats {
	if m == nil {
		return brokerStats{}
	}
	return brokerStats{
		datagramIn:  m.Bytes.WithLabelValues("wt_datagram", "in"),
		datagramOut: m.Bytes.WithLabelValues("wt_datagram", "out"),
		streamIn:    m.Bytes.WithLabelValues("wt_stream", "in"),
		streamOut:   m.Bytes.WithLabelValues("wt_stream", "out"),
		controlIn:   m.Streams.WithLabelValues("control", "in"),
		deliveryOut: m.Streams.WithLabelValues("delivery", "out"),
	}
}

func addBytes(c prometheus.Counter, n int) {
	if c != nil {
		c.Add(float64(n))
	}
}

func inc(c prometheus.Counter) {
	if c != nil {
		c.Inc()
	}
}

func (b *Broker) Publish(frame wire.Frame, surface Surface) {
	switch surface {
	case SurfaceDatagram:
		addBytes(b.stats.datagramIn, len(frame.Payload))
	case SurfaceStream:
		addBytes(b.stats.streamIn, len(frame.Payload))
	default:
		if b.metrics != nil {
			b.metrics.Bytes.WithLabelValues(surfaceLabel(surface), "in").Add(float64(len(frame.Payload)))
		}
	}
	b.mu.RLock()
	subscribers := make([]*Session, 0, len(b.topics[frame.Topic]))
	for sess := range b.topics[frame.Topic] {
		subscribers = append(subscribers, sess)
	}
	b.mu.RUnlock()

	for _, sess := range subscribers {
		switch surface {
		case SurfaceDatagram:
			sess.enqueueDatagram(frame)
		default:
			sess.enqueueStream(frame)
		}
	}
}

func (b *Broker) subscribe(sess *Session, topic string) {
	b.mu.Lock()
	defer b.mu.Unlock()

	subs := b.topics[topic]
	if subs == nil {
		subs = make(map[*Session]struct{})
		b.topics[topic] = subs
	}
	subs[sess] = struct{}{}
	if b.metrics != nil {
		b.metrics.PubSubSubscribers.WithLabelValues(topic).Inc()
	}
}

func (b *Broker) unsubscribe(sess *Session, topic string) {
	b.mu.Lock()
	defer b.mu.Unlock()

	subs := b.topics[topic]
	if subs == nil {
		return
	}
	if _, ok := subs[sess]; ok && b.metrics != nil {
		b.metrics.PubSubSubscribers.WithLabelValues(topic).Dec()
	}
	delete(subs, sess)
	if len(subs) == 0 {
		delete(b.topics, topic)
	}
}

func (b *Broker) removeSession(sess *Session) {
	b.mu.Lock()
	defer b.mu.Unlock()

	for topic, subs := range b.topics {
		if _, ok := subs[sess]; ok && b.metrics != nil {
			b.metrics.PubSubSubscribers.WithLabelValues(topic).Dec()
		}
		delete(subs, sess)
		if len(subs) == 0 {
			delete(b.topics, topic)
		}
	}
}

func surfaceLabel(surface Surface) string {
	switch surface {
	case SurfaceDatagram:
		return "wt_datagram"
	case SurfaceStream:
		return "wt_stream"
	default:
		return string(surface)
	}
}
