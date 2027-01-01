package metrics

import "github.com/prometheus/client_golang/prometheus"

// Latency buckets for the WebSocket fleet. Loopback round trips are sub-ms, so
// DefBuckets (which start at 5 ms) would put everything in the first bucket.
// 20 µs to 5 s in steps of x1.23, so an interpolated percentile stays close.
var wsLatencyBuckets = prometheus.ExponentialBucketsRange(0.00002, 5, 61)

// WSServerMetrics instruments the wss:// hub (cmd/wsserver).
//
// Nothing here is labelled per device: with 1000 devices a client_id label
// would mean 1000 series per metric. The fleet is observed in aggregate; the
// per-device story lives in logs at debug level.
type WSServerMetrics struct {
	Registry *prometheus.Registry

	ConnectionsActive    prometheus.Gauge
	Connections          *prometheus.CounterVec
	Disconnects          *prometheus.CounterVec
	TLSHandshakeFailures prometheus.Counter
	SessionDuration      prometheus.Histogram
	Messages             *prometheus.CounterVec
	Bytes                *prometheus.CounterVec
	SendDrops            *prometheus.CounterVec
	CommandRTT           prometheus.Histogram
	CommandResults       *prometheus.CounterVec
	PingRTT              prometheus.Histogram
	TelemetryGaps        prometheus.Counter
	BroadcastFanout      prometheus.Histogram
	SiteMembers          *prometheus.GaugeVec
}

// WSFleetMetrics instruments the simulated device fleet (cmd/wsfleet).
type WSFleetMetrics struct {
	Registry *prometheus.Registry

	Devices          prometheus.Gauge
	DevicesConnected prometheus.Gauge
	ConnectPhase     *prometheus.HistogramVec
	ConnectFailures  *prometheus.CounterVec
	Reconnects       *prometheus.CounterVec
	Messages         *prometheus.CounterVec
	Bytes            *prometheus.CounterVec
	TelemetryRTT     prometheus.Histogram
	TelemetryUnacked prometheus.Counter
	SiteEventLatency prometheus.Histogram
	BroadcastLatency prometheus.Histogram
	Commands         *prometheus.CounterVec
}

func NewWSServer() *WSServerMetrics {
	reg := newRegistry()
	m := &WSServerMetrics{
		Registry: reg,
		ConnectionsActive: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace,
			Name:      "ws_server_connections_active",
			Help:      "Current number of open WebSocket sessions (one per authenticated device).",
		}),
		Connections: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "ws_server_connections_total",
			Help:      "WebSocket upgrade attempts that passed mutual TLS, by result (accepted, forbidden, upgrade_failed, shutting_down).",
		}, []string{"result"}),
		Disconnects: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "ws_server_disconnects_total",
			Help:      "Ended WebSocket sessions by reason (peer_closed, connection_lost, ping_timeout, write_failed, replaced, shutdown).",
		}, []string{"reason"}),
		TLSHandshakeFailures: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "ws_server_tls_handshake_failures_total",
			Help:      "TLS handshakes rejected before HTTP (missing or untrusted client certificate, bad device CN, ...).",
		}),
		SessionDuration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: namespace,
			Name:      "ws_server_session_duration_seconds",
			Help:      "Lifetime of ended WebSocket sessions.",
			Buckets:   prometheus.ExponentialBuckets(1, 2, 13), // 1 s .. ~68 min
		}),
		Messages: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "ws_server_messages_total",
			Help:      "Application messages by type and direction (in = from devices, out = to devices).",
		}, []string{"type", "direction"}),
		Bytes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "ws_server_bytes_total",
			Help:      "Application payload bytes by direction (WebSocket and TLS framing excluded).",
		}, []string{"direction"}),
		SendDrops: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "ws_server_send_drops_total",
			Help:      "Outbound messages dropped because a device's send queue was full, by message type.",
		}, []string{"type"}),
		CommandRTT: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: namespace,
			Name:      "ws_server_command_rtt_seconds",
			Help:      "Server-measured time from enqueueing a command to receiving the device's result.",
			Buckets:   wsLatencyBuckets,
		}),
		CommandResults: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "ws_server_command_results_total",
			Help:      "Outcomes of server-initiated commands (ok, error, timeout, abandoned, dropped, unknown).",
		}, []string{"result"}),
		PingRTT: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: namespace,
			Name:      "ws_server_ping_rtt_seconds",
			Help:      "WebSocket ping/pong round trip measured by the server heartbeat.",
			Buckets:   wsLatencyBuckets,
		}),
		TelemetryGaps: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "ws_server_telemetry_gaps_total",
			Help:      "Telemetry sequence numbers never received (devices number readings across reconnects).",
		}),
		BroadcastFanout: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: namespace,
			Name:      "ws_server_broadcast_fanout_seconds",
			Help:      "Time to enqueue one fleet-wide broadcast to every connected device.",
			Buckets:   wsLatencyBuckets,
		}),
		SiteMembers: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace,
			Name:      "ws_server_site_members",
			Help:      "Connected devices per site (site events fan out to these peers).",
		}, []string{"site"}),
	}
	register(reg,
		m.ConnectionsActive,
		m.Connections,
		m.Disconnects,
		m.TLSHandshakeFailures,
		m.SessionDuration,
		m.Messages,
		m.Bytes,
		m.SendDrops,
		m.CommandRTT,
		m.CommandResults,
		m.PingRTT,
		m.TelemetryGaps,
		m.BroadcastFanout,
		m.SiteMembers,
	)
	return m
}

func NewWSFleet() *WSFleetMetrics {
	reg := newRegistry()
	m := &WSFleetMetrics{
		Registry: reg,
		Devices: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace,
			Name:      "ws_fleet_devices",
			Help:      "Configured number of simulated devices.",
		}),
		DevicesConnected: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace,
			Name:      "ws_fleet_devices_connected",
			Help:      "Devices with an established WebSocket session (welcome received).",
		}),
		ConnectPhase: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace,
			Name:      "ws_fleet_connect_phase_seconds",
			Help:      "Client-measured connect time by phase: tcp, tls_full, tls_resumed, upgrade, total.",
			Buckets:   wsLatencyBuckets,
		}, []string{"phase"}),
		ConnectFailures: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "ws_fleet_connect_failures_total",
			Help:      "Failed connection attempts by reason (refused, tls, timeout, upgrade, welcome, other).",
		}, []string{"reason"}),
		Reconnects: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "ws_fleet_reconnects_total",
			Help:      "Sessions that ended and were redialled, by cause (churn, reboot, server_closed, connection_lost).",
		}, []string{"cause"}),
		Messages: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "ws_fleet_messages_total",
			Help:      "Application messages by type and direction (out = device to server).",
		}, []string{"type", "direction"}),
		Bytes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "ws_fleet_bytes_total",
			Help:      "Application payload bytes by direction.",
		}, []string{"direction"}),
		TelemetryRTT: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: namespace,
			Name:      "ws_fleet_telemetry_rtt_seconds",
			Help:      "Device-measured time from sending a telemetry reading to receiving its ack.",
			Buckets:   wsLatencyBuckets,
		}),
		TelemetryUnacked: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "ws_fleet_telemetry_unacked_total",
			Help:      "Telemetry readings still unacknowledged when their session ended.",
		}),
		SiteEventLatency: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: namespace,
			Name:      "ws_fleet_site_event_latency_seconds",
			Help:      "Publish-to-receive latency of site events relayed device -> server -> peer devices.",
			Buckets:   wsLatencyBuckets,
		}),
		BroadcastLatency: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: namespace,
			Name:      "ws_fleet_broadcast_latency_seconds",
			Help:      "Server-send-to-device-receive latency of fleet-wide broadcasts.",
			Buckets:   wsLatencyBuckets,
		}),
		Commands: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "ws_fleet_commands_total",
			Help:      "Server commands handled by devices, by command name.",
		}, []string{"command"}),
	}
	register(reg,
		m.Devices,
		m.DevicesConnected,
		m.ConnectPhase,
		m.ConnectFailures,
		m.Reconnects,
		m.Messages,
		m.Bytes,
		m.TelemetryRTT,
		m.TelemetryUnacked,
		m.SiteEventLatency,
		m.BroadcastLatency,
		m.Commands,
	)
	return m
}
