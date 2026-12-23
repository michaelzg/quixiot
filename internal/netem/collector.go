package netem

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Collector exports a netem qdisc's settings and counters, read from tc at
// scrape time. Every series carries the transport and direction, so
// Prometheus can show the loss each transport's packets actually met.
type Collector struct {
	dev       string
	rule      Rule
	transport string

	sent, sentBytes, dropped, backlog *prometheus.Desc
	loss, delay, jitter, rate, up     *prometheus.Desc
	info                              *prometheus.Desc
}

// NewCollector reports rule, made from the named profile, as installed on
// dev for transport's traffic.
func NewCollector(dev, transport, profile string, rule Rule) *Collector {
	labels := prometheus.Labels{"transport": transport, "direction": string(rule.Direction), "dev": dev}
	d := func(name, help string) *prometheus.Desc {
		return prometheus.NewDesc("quixiot_netem_"+name, help, nil, labels)
	}
	return &Collector{
		dev: dev, rule: rule, transport: transport,
		sent:      d("sent_packets_total", "Packets netem passed on."),
		sentBytes: d("sent_bytes_total", "Bytes netem passed on."),
		dropped:   d("dropped_packets_total", "Packets netem dropped (random loss, plus any queue overflow)."),
		backlog:   d("backlog_packets", "Packets queued in netem now."),
		loss:      d("configured_loss_ratio", "Random loss netem is set to, 0..1."),
		delay:     d("configured_delay_seconds", "Mean one-way delay netem is set to."),
		jitter:    d("configured_jitter_seconds", "Uniform ± jitter netem is set to."),
		rate:      d("configured_rate_bits_per_second", "Rate netem shapes the interface to (0 = unshaped)."),
		up:        d("up", "1 if tc reported the netem qdisc at this scrape."),
		info: prometheus.NewDesc("quixiot_netem_profile_info", "The impair profile netem was set from (always 1).",
			nil, prometheus.Labels{"transport": transport, "direction": string(rule.Direction), "dev": dev, "profile": profile}),
	}
}

func (c *Collector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{c.sent, c.sentBytes, c.dropped, c.backlog, c.loss, c.delay, c.jitter, c.rate, c.up, c.info} {
		ch <- d
	}
}

func (c *Collector) Collect(ch chan<- prometheus.Metric) {
	gauge := func(d *prometheus.Desc, v float64) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v)
	}
	gauge(c.info, 1)
	gauge(c.loss, c.rule.LossRatio)
	gauge(c.delay, c.rule.Delay.Seconds())
	gauge(c.jitter, c.rule.Jitter.Seconds())
	gauge(c.rate, float64(c.rule.RateBits))

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	s, err := ReadStats(ctx, c.dev)
	if err != nil {
		gauge(c.up, 0)
		return
	}
	gauge(c.up, 1)
	counter := func(d *prometheus.Desc, v uint64) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.CounterValue, float64(v))
	}
	counter(c.sent, s.SentPackets)
	counter(c.sentBytes, s.SentBytes)
	counter(c.dropped, s.Dropped)
	gauge(c.backlog, float64(s.Backlog))
}
