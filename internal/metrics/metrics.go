package metrics

import (
	"net/http"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const namespace = "quixiot"

type ServerMetrics struct {
	Registry *prometheus.Registry

	ConnectionsActive prometheus.Gauge
	ConnectionsTotal  prometheus.Counter
	HandshakeDuration prometheus.Histogram
	HTTPDuration      *prometheus.HistogramVec
	Bytes             *prometheus.CounterVec
	PubSubSubscribers *prometheus.GaugeVec
	PubSubDrops       *prometheus.CounterVec
	Streams           *prometheus.CounterVec
	UploadBytes       prometheus.Histogram
	UploadDuration    prometheus.Histogram
}

type ClientMetrics struct {
	Registry *prometheus.Registry

	Reconnects        prometheus.Counter
	Failures          *prometheus.CounterVec
	HandshakeDuration prometheus.Histogram
	RTT               prometheus.Histogram
	PubSubMessages    *prometheus.CounterVec
	PublishLatency    *prometheus.HistogramVec
	UploadDuration    prometheus.Histogram
	PollDuration      prometheus.Histogram
}

type ProxyMetrics struct {
	Registry *prometheus.Registry

	SessionsActive prometheus.Gauge
	SessionsTotal  prometheus.Counter
	Packets        *prometheus.CounterVec
	Bytes          *prometheus.CounterVec
	Drops          *prometheus.CounterVec
	Duplicates     *prometheus.CounterVec
	Reorders       *prometheus.CounterVec
	EnforcedDelay  *prometheus.HistogramVec
	ProfileInfo    *prometheus.GaugeVec
	ProfileSetting *prometheus.GaugeVec
}

func NewServer() *ServerMetrics {
	reg := newRegistry()
	m := &ServerMetrics{
		Registry: reg,
		ConnectionsActive: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace,
			Name:      "server_connections_active",
			Help:      "Current number of active QUIC connections on the server.",
		}),
		ConnectionsTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "server_connections_total",
			Help:      "Total QUIC connections accepted by the server.",
		}),
		HandshakeDuration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: namespace,
			Name:      "server_handshake_duration_seconds",
			Help:      "Observed QUIC handshake duration on the server side.",
			Buckets:   prometheus.DefBuckets,
		}),
		HTTPDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace,
			Name:      "server_http_request_duration_seconds",
			Help:      "HTTP/3 handler latency by method, path, and status.",
			Buckets:   prometheus.DefBuckets,
		}, []string{"method", "path", "status"}),
		Bytes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "server_bytes_total",
			Help:      "Bytes processed by the server, partitioned by surface and direction.",
		}, []string{"surface", "direction"}),
		PubSubSubscribers: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace,
			Name:      "server_pubsub_subscribers",
			Help:      "Current pubsub subscriptions by topic kind (telemetry, commands, other).",
		}, []string{"kind"}),
		PubSubDrops: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "server_pubsub_drops_total",
			Help:      "Dropped pubsub messages by surface, topic kind, and reason.",
		}, []string{"surface", "kind", "reason"}),
		Streams: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "server_streams_total",
			Help:      "Count of pubsub control and delivery stream events by kind and direction.",
		}, []string{"kind", "direction"}),
		UploadBytes: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: namespace,
			Name:      "server_upload_bytes",
			Help:      "Observed upload payload sizes in bytes.",
			Buckets:   prometheus.ExponentialBuckets(256, 4, 8),
		}),
		UploadDuration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: namespace,
			Name:      "server_upload_duration_seconds",
			Help:      "Observed upload handler duration in seconds.",
			Buckets:   prometheus.DefBuckets,
		}),
	}
	register(reg,
		m.ConnectionsActive,
		m.ConnectionsTotal,
		m.HandshakeDuration,
		m.HTTPDuration,
		m.Bytes,
		m.PubSubSubscribers,
		m.PubSubDrops,
		m.Streams,
		m.UploadBytes,
		m.UploadDuration,
	)
	return m
}

// clientLatencyBuckets spans 5 ms to 30 s in 26 even steps on a log scale,
// fine enough to draw how a fleet's requests spread out on a bad network.
var clientLatencyBuckets = prometheus.ExponentialBucketsRange(0.005, 30, 26)

func NewClient() *ClientMetrics {
	reg := newRegistry()
	m := &ClientMetrics{
		Registry: reg,
		Reconnects: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "client_reconnects_total",
			Help:      "QUIC connections re-established after the previous one closed.",
		}),
		Failures: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "client_failures_total",
			Help:      "Polls, uploads and publishes that returned an error, by role.",
		}, []string{"role"}),
		HandshakeDuration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: namespace,
			Name:      "client_handshake_duration_seconds",
			Help:      "Observed QUIC handshake duration on the client side.",
			Buckets:   prometheus.DefBuckets,
		}),
		// Sampled once a second per connection, so a fleet sharing this
		// registry reports the distribution across all of its devices.
		RTT: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: namespace,
			Name:      "client_rtt_seconds",
			Help:      "Smoothed RTT of the active QUIC connection, sampled every second.",
			Buckets:   prometheus.ExponentialBuckets(0.001, 2, 14), // 1 ms .. ~8 s
		}),
		// surface is datagram (never resent) or stream (resent until delivered).
		PubSubMessages: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "client_pubsub_messages_total",
			Help:      "Pubsub messages sent or received by the client, by surface, direction and topic kind.",
		}, []string{"surface", "direction", "kind"}),
		PublishLatency: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace,
			Name:      "client_publish_latency_seconds",
			Help:      "Publish-to-receive latency of stamped pubsub payloads, by the surface they arrived on.",
			Buckets:   clientLatencyBuckets,
		}, []string{"surface"}),
		UploadDuration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: namespace,
			Name:      "client_upload_duration_seconds",
			Help:      "Observed uploader role latency in seconds.",
			Buckets:   clientLatencyBuckets,
		}),
		PollDuration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: namespace,
			Name:      "client_poll_duration_seconds",
			Help:      "Observed poller role latency in seconds.",
			Buckets:   clientLatencyBuckets,
		}),
	}
	register(reg,
		m.Reconnects,
		m.Failures,
		m.HandshakeDuration,
		m.RTT,
		m.PubSubMessages,
		m.PublishLatency,
		m.UploadDuration,
		m.PollDuration,
	)
	for _, role := range []string{"poll", "upload", "publish"} {
		m.Failures.WithLabelValues(role)
	}
	return m
}

func NewProxy() *ProxyMetrics {
	reg := newRegistry()
	m := &ProxyMetrics{
		Registry: reg,
		SessionsActive: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace,
			Name:      "proxy_sessions_active",
			Help:      "Current active proxy NAT sessions.",
		}),
		SessionsTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "proxy_sessions_total",
			Help:      "Total proxy sessions opened.",
		}),
		Packets: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "proxy_packets_total",
			Help:      "Observed packets by proxy direction.",
		}, []string{"direction"}),
		Bytes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "proxy_bytes_total",
			Help:      "Observed bytes by proxy direction.",
		}, []string{"direction"}),
		Drops: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "proxy_dropped_total",
			Help:      "Packets dropped by impairments by direction.",
		}, []string{"direction"}),
		Duplicates: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "proxy_duplicated_total",
			Help:      "Packets duplicated by impairments by direction.",
		}, []string{"direction"}),
		Reorders: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "proxy_reordered_total",
			Help:      "Packets reordered by impairments by direction.",
		}, []string{"direction"}),
		EnforcedDelay: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace,
			Name:      "proxy_enforced_delay_seconds",
			Help:      "Enforced impairment delay in seconds by direction.",
			Buckets:   prometheus.DefBuckets,
		}, []string{"direction"}),
		ProfileInfo: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace,
			Name:      "proxy_profile_info",
			Help:      "Static info metric with the name of the impairment profile currently loaded by the proxy. Always 1 for the active profile; missing for unloaded profiles. Use with label_values() or for annotations on profile swaps.",
		}, []string{"name"}),
		ProfileSetting: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace,
			Name:      "proxy_profile_setting",
			Help:      "Configured impairment setting of the loaded proxy profile, by direction and setting (drop_ratio, duplicate_ratio, reorder_ratio, reorder_hold_seconds, latency_seconds, jitter_seconds, bandwidth_bytes_per_second; 0 bandwidth means unlimited). Lets dashboards put the configured impairment next to the observed one.",
		}, []string{"profile", "direction", "setting"}),
	}
	register(reg,
		m.SessionsActive,
		m.SessionsTotal,
		m.Packets,
		m.Bytes,
		m.Drops,
		m.Duplicates,
		m.Reorders,
		m.EnforcedDelay,
		m.ProfileInfo,
		m.ProfileSetting,
	)
	return m
}

func Handler(reg *prometheus.Registry) http.Handler {
	return promhttp.HandlerFor(reg, promhttp.HandlerOpts{Registry: reg})
}

func newRegistry() *prometheus.Registry {
	reg := prometheus.NewRegistry()
	reg.MustRegister(prometheus.NewGoCollector())
	reg.MustRegister(prometheus.NewProcessCollector(prometheus.ProcessCollectorOpts{}))
	return reg
}

func register(reg *prometheus.Registry, collectors ...prometheus.Collector) {
	reg.MustRegister(collectors...)
}

// TopicKind maps a pubsub topic to a bounded label value. Topics are per
// device (clients/<id>/telemetry), so labelling by topic would create a series
// per device; the last path segment is what dashboards group by anyway.
func TopicKind(topic string) string {
	switch kind := topic[strings.LastIndexByte(topic, '/')+1:]; kind {
	case "telemetry", "commands":
		return kind
	default:
		return "other"
	}
}
