package broker

import (
	"log/slog"
	"slices"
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

	// topics maps a topic to its subscribers. Each slice is immutable once
	// stored: subscribe/unsubscribe install a new slice (copy-on-write), so
	// Publish iterates a snapshot without copying it. Writers serialize on
	// mu; readers go through the sync.Map, whose Load on a stable key takes
	// no lock and writes no shared memory, so concurrent publishers from many
	// device sessions do not contend on an RWMutex reader count.
	mu     sync.Mutex
	topics sync.Map // string -> []*Session
}

func New(log *slog.Logger, m *metrics.ServerMetrics) *Broker {
	if log == nil {
		log = slog.Default()
	}
	return &Broker{
		logger:  log,
		metrics: m,
		stats:   newBrokerStats(m),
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
	subscribers := b.subscribers(frame.Topic)

	if len(subscribers) == 0 {
		return
	}
	if surface != SurfaceDatagram {
		// Frame once (length prefix included) for all subscribers, rather
		// than once per subscriber in each streamWriter.
		data, err := wire.AppendStreamFrame(nil, frame)
		if err != nil {
			b.logger.Warn("encode stream frame failed", "topic", frame.Topic, "error", err)
			return
		}
		item := outboundStream{topic: frame.Topic, data: data, payloadLen: len(frame.Payload)}
		for _, sess := range subscribers {
			sess.enqueueStream(item)
		}
		return
	}

	// Encode once and fan the same bytes out, instead of every subscriber's
	// writer re-encoding an identical frame.
	data, err := wire.Encode(frame)
	if err != nil {
		b.logger.Warn("encode datagram failed", "topic", frame.Topic, "error", err)
		return
	}
	if len(data) > maxDatagramBytes {
		if b.metrics != nil {
			b.metrics.PubSubDrops.WithLabelValues("wt_datagram", frame.Topic, "outgoing_oversize").Add(float64(len(subscribers)))
		}
		b.logger.Warn("drop oversized outgoing datagram", "topic", frame.Topic, "bytes", len(data), "subscribers", len(subscribers))
		return
	}
	item := outboundDatagram{topic: frame.Topic, data: data, payloadLen: len(frame.Payload)}
	for _, sess := range subscribers {
		sess.enqueueDatagram(item)
	}
}

func (b *Broker) subscribers(topic string) []*Session {
	v, ok := b.topics.Load(topic)
	if !ok {
		return nil
	}
	return v.([]*Session)
}

func (b *Broker) subscribe(sess *Session, topic string) {
	b.mu.Lock()
	defer b.mu.Unlock()

	subs := b.subscribers(topic)
	if slices.Contains(subs, sess) {
		return
	}
	next := make([]*Session, len(subs), len(subs)+1)
	copy(next, subs)
	b.topics.Store(topic, append(next, sess))
	if b.metrics != nil {
		b.metrics.PubSubSubscribers.WithLabelValues(topic).Inc()
	}
}

func (b *Broker) unsubscribe(sess *Session, topic string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.removeFromTopicLocked(sess, topic)
}

func (b *Broker) removeSession(sess *Session) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.topics.Range(func(topic, _ any) bool {
		b.removeFromTopicLocked(sess, topic.(string))
		return true
	})
}

// removeFromTopicLocked installs a new subscriber slice without sess.
func (b *Broker) removeFromTopicLocked(sess *Session, topic string) {
	subs := b.subscribers(topic)
	idx := slices.Index(subs, sess)
	if idx < 0 {
		return
	}
	if b.metrics != nil {
		b.metrics.PubSubSubscribers.WithLabelValues(topic).Dec()
	}
	if len(subs) == 1 {
		b.topics.Delete(topic)
		return
	}
	next := make([]*Session, 0, len(subs)-1)
	next = append(next, subs[:idx]...)
	b.topics.Store(topic, append(next, subs[idx+1:]...))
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
