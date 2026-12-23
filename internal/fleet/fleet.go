// Package fleet runs a fleet of simulated devices inside one process.
//
// Each device is a goroutine with its own client, so its own sockets and
// connections: to the impairment proxy (or netem) every device is a separate
// flow, impaired on its own. Devices run the mixed role (state polls,
// uploads, telemetry and commands over pubsub), are grouped into sites of
// SiteSize, and redial when their connection or pubsub session ends.
//
// Transport picks the stack: quic (one QUIC connection per device), h2 (one
// TCP connection per device carrying everything) or h1 (three TCP
// connections per device). The workload is identical in every mode.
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
	Transport   string // quic (default), h2 or h1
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
	// UploadCycle, when positive, alternates uploads on and off: on for the
	// first half of each cycle, off for the second. Phases follow the wall
	// clock, so fleets started apart (one per transport) switch together.
	// Polls and pubsub latencies are labelled uploads="on"/"off" by phase.
	UploadCycle time.Duration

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
	case c.UploadCycle < 0:
		return errors.New("fleet: upload cycle must be non-negative")
	case c.RetryMin <= 0 || c.RetryMax < c.RetryMin:
		return errors.New("fleet: need 0 < retry-min <= retry-max")
	case c.Metrics == nil || c.Fleet == nil:
		return errors.New("fleet: metrics are required")
	}
	if _, err := client.ParseTransport(c.Transport); err != nil {
		return fmt.Errorf("fleet: %w", err)
	}
	return nil
}

// UploadsOn reports whether uploads run at t under cycle (always when cycle
// is zero). Phases are aligned to the Unix epoch.
func UploadsOn(cycle time.Duration, t time.Time) bool {
	if cycle <= 0 {
		return true
	}
	return t.UnixNano()%int64(cycle) < int64(cycle)/2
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
	if cfg.UploadCycle > 0 {
		go trackUploadPhase(ctx, cfg)
	} else {
		cfg.Fleet.UploadsEnabled.Set(1)
	}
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

	uploading  atomic.Int32 // uploads in flight right now
	lastUpload atomic.Int64 // UnixNano when the latest upload ended
}

// trackUploadPhase keeps the uploads-enabled gauge in step with the cycle.
func trackUploadPhase(ctx context.Context, cfg Config) {
	t := time.NewTicker(250 * time.Millisecond)
	defer t.Stop()
	for {
		v := 0.0
		if UploadsOn(cfg.UploadCycle, time.Now()) {
			v = 1
		}
		cfg.Fleet.UploadsEnabled.Set(v)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// uploadsEnabled gates the device's scheduled uploads.
func (d *device) uploadsEnabled() bool { return UploadsOn(d.cfg.UploadCycle, time.Now()) }

// uploadState labels a poll or pubsub message "off" only if, for its whole
// flight, uploads were switched off and none of this device's was still
// finishing: the control for head-of-line blocking behind upload segments.
func (d *device) uploadState(since time.Time) string {
	now := time.Now()
	if UploadsOn(d.cfg.UploadCycle, since) || UploadsOn(d.cfg.UploadCycle, now) ||
		d.uploading.Load() > 0 || d.lastUpload.Load() >= since.UnixNano() {
		return metrics.UploadsOn
	}
	// A phase that flipped on and back off during a long flight.
	if now.Sub(since) >= d.cfg.UploadCycle/2 {
		return metrics.UploadsOn
	}
	return metrics.UploadsOff
}

// trackedUploads counts the device's uploads in flight for uploadState.
type trackedUploads struct {
	d *device
	c roles.UploaderClient
}

func (t trackedUploads) UploadDeterministic(ctx context.Context, name string, size int64, seed int64) (client.UploadResult, error) {
	t.d.uploading.Add(1)
	defer func() {
		t.d.lastUpload.Store(time.Now().UnixNano())
		t.d.uploading.Add(-1)
	}()
	return t.c.UploadDeterministic(ctx, name, size, seed)
}

// run keeps one client (one QUIC connection at a time) for the device's
// lifetime and reopens its pubsub session whenever it ends.
func (d *device) run(ctx context.Context) {
	c, err := client.New(client.Options{
		BaseURL:   d.cfg.ServerURL,
		CAFile:    d.cfg.CAFile,
		Transport: d.cfg.Transport,
		Logger:    d.cfg.DeviceLogger,
		Metrics:   d.cfg.Metrics,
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
	var uploads roles.UploadState
	var enabled func() bool
	if cfg.UploadCycle > 0 {
		uploads, enabled = d.uploadState, d.uploadsEnabled
	}
	return roles.Mixed{
		Poller: roles.Poller{Client: c, ClientID: d.id, Interval: cfg.PollInterval, Logger: log, Metrics: cfg.Metrics, Uploads: uploads},
		Uploader: roles.Uploader{Client: trackedUploads{d, c}, ClientID: d.id, Interval: cfg.UploadInterval, Size: cfg.UploadSize,
			Logger: log, Metrics: cfg.Metrics, Enabled: enabled},
		Publisher: roles.Publisher{Session: ps, ClientID: d.id, TelemetryTopic: dc.TelemetryTopic, CommandTopic: dc.CommandTopic,
			TelemetryInterval: cfg.TelemetryInterval, CommandInterval: cfg.CommandInterval, PayloadSize: cfg.PayloadSize,
			Logger: log, Metrics: cfg.Metrics},
		Subscriber: roles.Subscriber{Session: ps, Topics: []string{dc.TelemetryTopic, dc.CommandTopic}, Logger: log, Metrics: cfg.Metrics,
			Uploads: uploads},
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
