package metrics

import (
	"math"
	"net/http"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const namespace = "quixiot"

// Bucket bounds of the proxy's delay and the server's handler times (the
// client's are LatencyBuckets). histogram_quantile interpolates inside one
// bucket, so a percentile is only as good as the bucket it lands in: DefBuckets
// put a proxy delay of 50-100 ms into a single one and misreport it by up to
// 2x. These keep each bucket narrow; the ratio between bounds is noted.
var (
	delayBuckets   = prometheus.ExponentialBucketsRange(0.001, 10, 100)  // x1.10
	handlerBuckets = prometheus.ExponentialBucketsRange(0.00002, 60, 60) // x1.29
)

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

	// TCP servers (h2, h1) only: the kernel's TCP_INFO for every accepted
	// connection, sampled every second. Retransmits here are segments lost
	// on the way to the devices.
	TCPRetransmits prometheus.Counter
	TCPSegmentsOut prometheus.Counter
	TCPRTT         prometheus.Histogram
}

// ClientMetrics are the device-side measurements. Every series carries the
// transport the device used (quic, h2 or h1), so fleets on different stacks
// can share one Prometheus and still be told apart. The transport is fixed
// per process, so NewClient curries it in and call sites only name the rest.
type ClientMetrics struct {
	Registry  *prometheus.Registry
	Transport string

	Reconnects        prometheus.Counter
	Failures          *prometheus.CounterVec // role
	HandshakeDuration prometheus.ObserverVec // conn
	RTT               prometheus.ObserverVec // conn
	PubSubMessages    *prometheus.CounterVec // surface, direction, kind
	PublishLatency    prometheus.ObserverVec // surface, kind, uploads
	UploadDuration    prometheus.Observer
	UploadBytes       prometheus.Counter
	PollDuration      prometheus.ObserverVec // uploads
	Connections       *prometheus.GaugeVec   // conn

	// From the kernel's TCP_INFO, sampled every second per TCP connection
	// (Linux only; h2 and h1). conn is shared for h2, poll/upload/pubsub for h1.
	TCPRetransmits   *prometheus.CounterVec // conn
	TCPSegmentsOut   *prometheus.CounterVec // conn
	TCPBytesInFlight prometheus.ObserverVec // conn
	TCPCwnd          prometheus.ObserverVec // conn
	// Bytes queued in the kernel behind what is in flight: on a shared h2
	// connection a poll written now leaves only after all of them.
	TCPNotSent prometheus.ObserverVec // conn

	// quic-go's own loss accounting, the QUIC counterpart of TCPRetransmits.
	QUICPacketsLost *prometheus.CounterVec // conn
	QUICPacketsSent *prometheus.CounterVec // conn
}

type ProxyMetrics struct {
	Registry *prometheus.Registry

	SessionsActive prometheus.Gauge
	SessionsTotal  prometheus.Counter
	Packets        *prometheus.CounterVec
	Bytes          *prometheus.CounterVec
	Drops          *prometheus.CounterVec
	QueueFull      *prometheus.CounterVec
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
			Help:      "Current number of active connections on the server (QUIC, or TCP for the h2 and h1 transports).",
		}),
		ConnectionsTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "server_connections_total",
			Help:      "Total connections accepted by the server (QUIC, or TCP for the h2 and h1 transports).",
		}),
		HandshakeDuration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: namespace,
			Name:      "server_handshake_duration_seconds",
			Help:      "Observed QUIC handshake duration on the server side.",
			Buckets:   handlerBuckets,
		}),
		HTTPDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace,
			Name:      "server_http_request_duration_seconds",
			Help:      "HTTP/3 handler latency by method, path, and status.",
			Buckets:   handlerBuckets,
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
			Help:      "Upload handler duration in seconds, including receiving the body over the network.",
			Buckets:   handlerBuckets,
		}),
		TCPRetransmits: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "server_tcp_retransmits_total",
			Help:      "TCP segments the server retransmitted (TCP_INFO total_retrans), summed over its connections. TCP transports only.",
		}),
		TCPSegmentsOut: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "server_tcp_segments_out_total",
			Help:      "TCP segments the server sent, retransmissions included (TCP_INFO segs_out). TCP transports only.",
		}),
		TCPRTT: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: namespace,
			Name:      "server_tcp_rtt_seconds",
			Help:      "Smoothed RTT (TCP_INFO srtt) of each server TCP connection, sampled every second. TCP transports only.",
			Buckets:   LatencyBuckets,
		}),
	}
	register(reg,
		m.TCPRetransmits,
		m.TCPSegmentsOut,
		m.TCPRTT,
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

// LatencyBuckets are the bucket bounds of every client latency histogram:
// 20 per decade (about 12% apart) from 10 ms to 2 s, where p50, p90 and p99 of
// polls and pubsub sit on every profile, and coarser outside that band, from
// 1 ms up to 60 s. DefBuckets jump from 250 ms to 500 ms to 1 s, which hides
// exactly the difference the TCP comparison measures.
var LatencyBuckets = latencyBuckets()

func latencyBuckets() []float64 {
	out := []float64{0.001, 0.002, 0.005}
	for k := 0; k <= 46; k++ { // 10 ms .. 2 s
		out = append(out, roundSig(0.01*math.Pow(10, float64(k)/20), 3))
	}
	for _, v := range []float64{2.5, 3, 4, 5, 6.5, 8, 10, 13, 16, 20, 25, 30, 45, 60} {
		out = append(out, v)
	}
	return out
}

func roundSig(v float64, digits int) float64 {
	if v == 0 {
		return 0
	}
	scale := math.Pow(10, float64(digits)-math.Ceil(math.Log10(math.Abs(v))))
	return math.Round(v*scale) / scale
}

// Transports a client can run over. The label value of every client series.
const (
	TransportQUIC = "quic"
	TransportH2   = "h2"
	TransportH1   = "h1"
)

// NewClient returns the client metrics of a process whose devices all use
// transport (quic, h2 or h1; empty means quic).
func NewClient(transport string) *ClientMetrics {
	if transport == "" {
		transport = TransportQUIC
	}
	reg := newRegistry()
	t := prometheus.Labels{"transport": transport}
	vec := func(opts prometheus.HistogramOpts, labels ...string) *prometheus.HistogramVec {
		opts.Namespace = namespace
		return prometheus.NewHistogramVec(opts, append([]string{"transport"}, labels...))
	}
	counter := func(opts prometheus.CounterOpts, labels ...string) *prometheus.CounterVec {
		opts.Namespace = namespace
		return prometheus.NewCounterVec(opts, append([]string{"transport"}, labels...))
	}

	reconnects := counter(prometheus.CounterOpts{
		Name: "client_reconnects_total",
		Help: "Connections re-established after the previous one closed, by transport.",
	})
	failures := counter(prometheus.CounterOpts{
		Name: "client_failures_total",
		Help: "Session setups (connect), polls, uploads and publishes that failed or timed out, by transport and role.",
	}, "role")
	handshake := vec(prometheus.HistogramOpts{
		Name:    "client_handshake_duration_seconds",
		Help:    "Time to open a connection: the QUIC handshake, or TCP connect plus the TLS 1.3 handshake. conn names the connection (shared, or poll/upload/pubsub for h1).",
		Buckets: LatencyBuckets,
	}, "conn")
	// Sampled once a second per connection, so a fleet sharing this
	// registry reports the distribution across all of its devices.
	rtt := vec(prometheus.HistogramOpts{
		Name:    "client_rtt_seconds",
		Help:    "Smoothed RTT of each open connection, sampled every second: quic-go's estimate for QUIC, the kernel's TCP_INFO srtt for TCP.",
		Buckets: LatencyBuckets,
	}, "conn")
	// surface is datagram (never resent) or stream (resent until delivered).
	// Over TCP every message travels on the one ordered stream.
	messages := counter(prometheus.CounterOpts{
		Name: "client_pubsub_messages_total",
		Help: "Pubsub messages sent or received by the client, by transport, surface, direction and topic kind.",
	}, "surface", "direction", "kind")
	publish := vec(prometheus.HistogramOpts{
		Name:    "client_publish_latency_seconds",
		Help:    "Publish-to-receive latency of stamped pubsub payloads, by transport, the surface they arrived on, topic kind, and whether uploads were running (uploads=on|off).",
		Buckets: LatencyBuckets,
	}, "surface", "kind", "uploads")
	upload := vec(prometheus.HistogramOpts{
		Name:    "client_upload_duration_seconds",
		Help:    "Time to upload one file and read the server's verdict, by transport.",
		Buckets: LatencyBuckets,
	})
	uploadBytes := counter(prometheus.CounterOpts{
		Name: "client_upload_bytes_total",
		Help: "Bytes of completed uploads, by transport.",
	})
	poll := vec(prometheus.HistogramOpts{
		Name:    "client_poll_duration_seconds",
		Help:    "Time to fetch /state then /config, by transport and whether uploads were running (uploads=on|off).",
		Buckets: LatencyBuckets,
	}, "uploads")
	conns := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "client_connections",
		Help:      "Open transport connections, by transport and conn (shared, or poll/upload/pubsub for h1).",
	}, []string{"transport", "conn"})
	retrans := counter(prometheus.CounterOpts{
		Name: "client_tcp_retransmits_total",
		Help: "TCP segments the client retransmitted (TCP_INFO total_retrans), by transport and conn.",
	}, "conn")
	segsOut := counter(prometheus.CounterOpts{
		Name: "client_tcp_segments_out_total",
		Help: "TCP segments the client sent, retransmissions included (TCP_INFO segs_out), by transport and conn.",
	}, "conn")
	inflight := vec(prometheus.HistogramOpts{
		Name:    "client_tcp_bytes_in_flight",
		Help:    "Bytes sent and not yet acknowledged on each TCP connection (TCP_INFO (unacked - sacked - lost + retrans) x mss), sampled every second.",
		Buckets: []float64{0, 1460, 2920, 5840, 11680, 23360, 46720, 93440, 186880, 373760, 747520},
	}, "conn")
	cwnd := vec(prometheus.HistogramOpts{
		Name:    "client_tcp_cwnd_segments",
		Help:    "Congestion window of each TCP connection in segments (TCP_INFO snd_cwnd), sampled every second.",
		Buckets: []float64{1, 2, 4, 8, 10, 16, 32, 64, 128, 256},
	}, "conn")
	notSent := vec(prometheus.HistogramOpts{
		Name:    "client_tcp_notsent_bytes",
		Help:    "Bytes written to each TCP connection and not yet sent (TCP_INFO notsent_bytes), sampled every second.",
		Buckets: []float64{0, 1460, 2920, 5840, 11680, 23360, 46720, 93440, 186880, 373760, 747520},
	}, "conn")
	quicLost := counter(prometheus.CounterOpts{
		Name: "client_quic_packets_lost_total",
		Help: "QUIC packets the client declared lost (quic-go ConnectionStats), by transport and conn.",
	}, "conn")
	quicSent := counter(prometheus.CounterOpts{
		Name: "client_quic_packets_sent_total",
		Help: "QUIC packets the client sent (quic-go ConnectionStats), by transport and conn.",
	}, "conn")

	m := &ClientMetrics{
		Registry:          reg,
		Transport:         transport,
		Reconnects:        reconnects.With(t),
		Failures:          failures.MustCurryWith(t),
		HandshakeDuration: handshake.MustCurryWith(t),
		RTT:               rtt.MustCurryWith(t),
		PubSubMessages:    messages.MustCurryWith(t),
		PublishLatency:    publish.MustCurryWith(t),
		UploadDuration:    upload.With(t),
		UploadBytes:       uploadBytes.With(t),
		PollDuration:      poll.MustCurryWith(t),
		Connections:       conns.MustCurryWith(t),
		TCPRetransmits:    retrans.MustCurryWith(t),
		TCPSegmentsOut:    segsOut.MustCurryWith(t),
		TCPBytesInFlight:  inflight.MustCurryWith(t),
		TCPCwnd:           cwnd.MustCurryWith(t),
		TCPNotSent:        notSent.MustCurryWith(t),
		QUICPacketsLost:   quicLost.MustCurryWith(t),
		QUICPacketsSent:   quicSent.MustCurryWith(t),
	}
	register(reg, reconnects, failures, handshake, rtt, messages, publish, upload, uploadBytes, poll, conns,
		retrans, segsOut, inflight, cwnd, notSent, quicLost, quicSent)
	for _, role := range []string{"connect", "poll", "upload", "publish"} {
		m.Failures.WithLabelValues(role)
	}
	return m
}

// Uploads label values: whether a device's uploads were running while a
// poll or pubsub message was in flight. Used by the TCP comparison's control.
const (
	UploadsOn  = "on"
	UploadsOff = "off"
)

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
		QueueFull: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "proxy_queue_full_total",
			Help:      "Packets lost because a session's ingress queue was full: proxy overload, not part of the profile and not counted in proxy_dropped_total.",
		}, []string{"direction"}),
		Duplicates: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "proxy_duplicated_total",
			Help:      "Packets duplicated by impairments by direction.",
		}, []string{"direction"}),
		Reorders: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "proxy_reordered_total",
			Help:      "Packets held back so a later packet can overtake them, by direction. With no later packet within reorder_hold they arrive late but in order.",
		}, []string{"direction"}),
		EnforcedDelay: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace,
			Name:      "proxy_enforced_delay_seconds",
			Help:      "Enforced latency, jitter and bandwidth queueing in seconds by direction (a reorder hold comes on top).",
			Buckets:   delayBuckets,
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
		m.QueueFull,
		m.Duplicates,
		m.Reorders,
		m.EnforcedDelay,
		m.ProfileInfo,
		m.ProfileSetting,
	)
	m.QueueFull.WithLabelValues("to_server")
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
