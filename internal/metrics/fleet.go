package metrics

import "github.com/prometheus/client_golang/prometheus"

// FleetMetrics describes the in-process QUIC device fleet (cmd/fleet). Its
// devices share one ClientMetrics registry, so the client_* series already
// add up across the fleet; these describe the fleet's shape. Nothing here
// carries a per-device label: a thousand devices stay one Prometheus target.
type FleetMetrics struct {
	Devices          prometheus.Gauge
	DevicesConnected prometheus.Gauge
	SiteConnected    *prometheus.GaugeVec
}

// NewFleet registers the fleet gauges on reg, normally the shared
// ClientMetrics registry of the fleet process.
func NewFleet(reg *prometheus.Registry) *FleetMetrics {
	m := &FleetMetrics{
		Devices: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace,
			Name:      "fleet_devices",
			Help:      "Configured number of simulated QUIC devices.",
		}),
		DevicesConnected: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace,
			Name:      "fleet_devices_connected",
			Help:      "Devices with an open QUIC connection and pubsub session.",
		}),
		SiteConnected: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace,
			Name:      "fleet_site_connected",
			Help:      "Connected devices per site.",
		}, []string{"site"}),
	}
	register(reg, m.Devices, m.DevicesConnected, m.SiteConnected)
	return m
}
