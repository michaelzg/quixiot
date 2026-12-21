// Package fleet runs a fleet of simulated QUIC devices inside one process.
//
// Each device is a goroutine with its own client, so its own UDP socket and
// QUIC connection: to the impairment proxy every device is a separate flow,
// impaired on its own. Devices run the mixed role (state polls, uploads,
// telemetry and commands over pubsub), are grouped into sites of SiteSize,
// and redial when their connection or pubsub session ends.
package fleet

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"quixiot/internal/client"
	"quixiot/internal/metrics"
	"quixiot/internal/roles"
)

// Config describes the fleet and the workload every device runs.
type Config struct {
	ServerURL   string
	CAFile      string
	Count       int
	FirstDevice int // number of the first device, so fleets can split the ID space
	SiteSize    int
	Ramp        time.Duration // spread the first connects over this long

	PollInterval      time.Duration
	UploadInterval    time.Duration
	UploadSize        int64
	TelemetryInterval time.Duration
	CommandInterval   time.Duration
	PayloadSize       int

	RetryMin time.Duration // wait before redialling, doubled per quick failure
	RetryMax time.Duration

	Logger       *slog.Logger // fleet-level progress
	DeviceLogger *slog.Logger // per-device role logs; nil discards them
	Metrics      *metrics.ClientMetrics
	Fleet        *metrics.FleetMetrics
}

// Defaults returns a workload sized so a thousand devices run on a laptop:
// each device polls every 5 s, uploads 64 KiB a minute and publishes
// telemetry every 2 s.
func Defaults() Config {
	return Config{
		ServerURL:         "https://localhost:4444",
		CAFile:            "var/certs/ca.pem",
		Count:             1000,
		FirstDevice:       1,
		SiteSize:          50,
		Ramp:              20 * time.Second,
		PollInterval:      5 * time.Second,
		UploadInterval:    60 * time.Second,
		UploadSize:        64 << 10,
		TelemetryInterval: 2 * time.Second,
		CommandInterval:   7 * time.Second,
		PayloadSize:       256,
		RetryMin:          time.Second,
		RetryMax:          30 * time.Second,
	}
}

// DeviceID names device n (1-based), e.g. device00042.
func DeviceID(n int) string { return fmt.Sprintf("device%05d", n) }

// SiteFor names the site of device n, e.g. site001 for devices 1..siteSize.
func SiteFor(n, siteSize int) string { return fmt.Sprintf("site%03d", (n-1)/siteSize+1) }

func (c Config) validate() error {
	switch {
	case c.Count <= 0:
		return errors.New("fleet: count must be positive")
	case c.FirstDevice <= 0:
		return errors.New("fleet: first device must be positive")
	case c.SiteSize <= 0:
		return errors.New("fleet: site size must be positive")
	case c.PollInterval <= 0, c.UploadInterval <= 0, c.TelemetryInterval <= 0, c.CommandInterval <= 0:
		return errors.New("fleet: workload intervals must be positive")
	case c.UploadSize < 0 || c.PayloadSize <= 0:
		return errors.New("fleet: upload size must be non-negative and payload size positive")
	case c.RetryMin <= 0 || c.RetryMax < c.RetryMin:
		return errors.New("fleet: need 0 < retry-min <= retry-max")
	case c.Metrics == nil || c.Fleet == nil:
		return errors.New("fleet: metrics are required")
	}
	return nil
}

// Run starts every device and blocks until ctx ends and all devices stop.
func Run(ctx context.Context, cfg Config) error {
	if err := cfg.validate(); err != nil {
		return err
	}
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	if cfg.DeviceLogger == nil {
		cfg.DeviceLogger = slog.New(slog.DiscardHandler)
	}

	cfg.Fleet.Devices.Set(float64(cfg.Count))
	last := cfg.FirstDevice + cfg.Count - 1
	for n := cfg.FirstDevice; n <= last; n += cfg.SiteSize {
		cfg.Fleet.SiteConnected.WithLabelValues(SiteFor(n, cfg.SiteSize)).Set(0)
	}

	var connected atomic.Int64
	var wg sync.WaitGroup
	for i := range cfg.Count {
		n := cfg.FirstDevice + i
		delay := time.Duration(int64(cfg.Ramp) * int64(i) / int64(cfg.Count))
		wg.Go(func() {
			if !sleep(ctx, delay) {
				return
			}
			d := &device{cfg: cfg, n: n, id: DeviceID(n), site: SiteFor(n, cfg.SiteSize), connected: &connected}
			d.run(ctx)
		})
	}

	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	for {
		select {
		case <-done:
			return nil
		case <-ticker.C:
			log.Info("fleet progress", "connected", connected.Load(), "devices", cfg.Count)
		}
	}
}

type device struct {
	cfg       Config
	n         int
	id, site  string
	connected *atomic.Int64
}

// run keeps one client (one QUIC connection at a time) for the device's
// lifetime and reopens its pubsub session whenever it ends.
func (d *device) run(ctx context.Context) {
	c, err := client.New(client.Options{
		BaseURL: d.cfg.ServerURL,
		CAFile:  d.cfg.CAFile,
		Logger:  d.cfg.DeviceLogger,
		Metrics: d.cfg.Metrics,
	})
	if err != nil {
		d.cfg.DeviceLogger.Error("device setup failed", "device", d.id, "error", err)
		return
	}
	defer c.Close()

	wait := d.cfg.RetryMin
	for ctx.Err() == nil {
		start := time.Now()
		err := d.session(ctx, c)
		if ctx.Err() != nil {
			return
		}
		d.cfg.DeviceLogger.Warn("device session ended", "device", d.id, "error", err)
		if time.Since(start) > d.cfg.RetryMax {
			wait = d.cfg.RetryMin // it ran for a while: start backing off afresh
		}
		// Full jitter, so a fleet that lost its server doesn't redial in step.
		if !sleep(ctx, wait/2+rand.N(wait/2+1)) {
			return
		}
		wait = min(wait*2, d.cfg.RetryMax)
	}
}

func (d *device) session(ctx context.Context, c *client.Client) error {
	// Mixed returns on the first role error without stopping the others, so
	// give it a context that ends with this session.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cfg := d.cfg
	dc, err := c.GetConfig(ctx, d.id)
	if err != nil {
		return fmt.Errorf("get config: %w", err)
	}
	ps, err := c.ConnectPubSub(ctx, d.id)
	if err != nil {
		return fmt.Errorf("connect pubsub: %w", err)
	}
	defer ps.Close()

	d.setConnected(true)
	defer d.setConnected(false)

	log := cfg.DeviceLogger.With("device", d.id, "site", d.site)
	return roles.Mixed{
		Poller: roles.Poller{Client: c, ClientID: d.id, Interval: cfg.PollInterval, Logger: log, Metrics: cfg.Metrics},
		Uploader: roles.Uploader{Client: c, ClientID: d.id, Interval: cfg.UploadInterval, Size: cfg.UploadSize,
			Logger: log, Metrics: cfg.Metrics},
		Publisher: roles.Publisher{Session: ps, ClientID: d.id, TelemetryTopic: dc.TelemetryTopic, CommandTopic: dc.CommandTopic,
			TelemetryInterval: cfg.TelemetryInterval, CommandInterval: cfg.CommandInterval, PayloadSize: cfg.PayloadSize,
			Logger: log, Metrics: cfg.Metrics},
		Subscriber: roles.Subscriber{Session: ps, Topics: []string{dc.TelemetryTopic, dc.CommandTopic}, Logger: log, Metrics: cfg.Metrics},
	}.Run(ctx)
}

func (d *device) setConnected(on bool) {
	delta := 1.0
	if !on {
		delta = -1
	}
	d.connected.Add(int64(delta))
	d.cfg.Fleet.DevicesConnected.Add(delta)
	d.cfg.Fleet.SiteConnected.WithLabelValues(d.site).Add(delta)
}

// sleep waits for d or until ctx ends, reporting whether the wait completed.
func sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
