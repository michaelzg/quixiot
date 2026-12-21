// Package wsfleet simulates a fleet of IoT devices, each holding its own
// WebSocket over its own TCP + mutual-TLS connection to cmd/wsserver.
//
// All devices live in one process as goroutines — a goroutine with a socket
// costs a few KiB, so 1000 devices is cheap — but nothing is shared between
// them on the wire: every device has its own client certificate, its own
// http.Transport, and therefore its own TCP connection and TLS session.
//
// Each device:
//   - sends telemetry on the cadence the server dictates and times the ack,
//   - answers server commands (read_sensor, locate, set_interval, reboot),
//   - publishes site events that the server relays to its site peers,
//   - receives fleet-wide broadcasts,
//   - reconnects with jittered exponential backoff when its session ends.
//
// The fleet optionally injects churn (abrupt TCP drops of random devices),
// prints a progress line every few seconds, and ends with a Report.
package wsfleet

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"quixiot/internal/metrics"
	"quixiot/internal/tlsutil"
	"quixiot/internal/wsproto"
)

// Options configures a fleet run.
type Options struct {
	// URL is the server endpoint, e.g. wss://127.0.0.1:8443/ws.
	URL string
	// CertDir is the fleet PKI directory written by tlsutil.EnsureFleetPKI.
	CertDir string
	// Count is the number of devices. Default 1000.
	Count int
	// FirstDevice is the first device number (default 1), so several fleet
	// processes can split one ID space: 1..1000 and 1001..2000.
	FirstDevice int
	// Ramp spreads device start-up evenly over this duration. Zero starts all
	// devices at once.
	Ramp time.Duration
	// SiteEventEvery is the mean time between site events per device. Zero
	// disables site events.
	SiteEventEvery time.Duration
	// ChurnEvery abruptly drops one random connected device per period. Zero
	// disables churn.
	ChurnEvery time.Duration
	// Duration ends the run after this long. Zero runs until ctx ends.
	Duration time.Duration
	// ReportEvery is the progress line period. Default 5s; negative disables.
	ReportEvery time.Duration
	// DialTimeout bounds TCP + TLS + upgrade. Default 10s.
	DialTimeout time.Duration
	// ShutdownTimeout bounds the wait for devices to close. Default 15s.
	ShutdownTimeout time.Duration

	Logger  *slog.Logger
	Metrics *metrics.WSFleetMetrics
	// Out receives progress lines and the final report. Nil discards them.
	Out io.Writer
}

func (o Options) withDefaults() Options {
	if o.Count <= 0 {
		o.Count = 1000
	}
	if o.FirstDevice <= 0 {
		o.FirstDevice = 1
	}
	if o.ReportEvery == 0 {
		o.ReportEvery = 5 * time.Second
	}
	if o.DialTimeout <= 0 {
		o.DialTimeout = 10 * time.Second
	}
	if o.ShutdownTimeout <= 0 {
		o.ShutdownTimeout = 15 * time.Second
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Metrics == nil {
		o.Metrics = metrics.NewWSFleet()
	}
	if o.Out == nil {
		o.Out = io.Discard
	}
	// The reporter, the device that completes the fleet, and Run all print;
	// an arbitrary io.Writer (a bytes.Buffer, say) is not safe for that.
	o.Out = &syncWriter{w: o.Out}
	return o
}

// syncWriter serializes writes to an io.Writer shared by goroutines.
type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

// Fleet is a set of simulated devices plus their shared statistics.
type Fleet struct {
	opts    Options
	log     *slog.Logger
	m       *metrics.WSFleetMetrics
	devices []*device
	stats   fleetStats
	start   time.Time

	msgIn, msgOut map[wsproto.Type]prometheus.Counter
	bytesIn       prometheus.Counter
	bytesOut      prometheus.Counter

	warnedMu sync.Mutex
	warned   map[string]bool // dial failure reasons already logged at warn
}

type fleetStats struct {
	connected         atomic.Int64
	peakConnected     atomic.Int64
	allConnectedAfter atomic.Int64 // ns since start; 0 until every device is up
	sessions          atomic.Uint64

	dialFailures counterSet
	reconnects   counterSet
	commands     counterSet
	churnDrops   atomic.Uint64

	msgsTx, msgsRx, bytesTx, bytesRx atomic.Uint64

	telemetrySent, telemetryAcked, telemetryUnacked atomic.Uint64
	// telemetryUnackedBy splits telemetryUnacked by how the session ended.
	// Its "churn" share was cut on purpose by the fleet.
	telemetryUnackedBy                      counterSet
	siteEventsSent, siteEventsRecv          atomic.Uint64
	broadcastsRecv, errorsRecv, invalidRecv atomic.Uint64

	telemetryRTT, siteLatency, broadcastLatency latencyHist
	connectTotal, tcpConnect, upgrade           latencyHist
	tlsFull, tlsResumed                         latencyHist
}

// New loads the CA and one client identity per device and builds the fleet.
func New(opts Options) (*Fleet, error) {
	opts = opts.withDefaults()
	if opts.URL == "" {
		return nil, fmt.Errorf("wsfleet: URL is required")
	}
	if last := opts.FirstDevice + opts.Count - 1; last > tlsutil.MaxFleetClients {
		return nil, fmt.Errorf("wsfleet: device %d exceeds the CN scheme (max %d)", last, tlsutil.MaxFleetClients)
	}
	paths := tlsutil.FleetPathsIn(opts.CertDir)
	roots, err := tlsutil.LoadCertPool(paths.CA)
	if err != nil {
		return nil, fmt.Errorf("wsfleet: %w (generate the fleet PKI with `make ws-certs`)", err)
	}

	f := &Fleet{
		opts:     opts,
		log:      opts.Logger,
		m:        opts.Metrics,
		msgIn:    make(map[wsproto.Type]prometheus.Counter),
		msgOut:   make(map[wsproto.Type]prometheus.Counter),
		bytesIn:  opts.Metrics.Bytes.WithLabelValues("in"),
		bytesOut: opts.Metrics.Bytes.WithLabelValues("out"),
		warned:   make(map[string]bool),
		stats: fleetStats{
			dialFailures:       newCounterSet("refused", "tls", "timeout", "upgrade", "welcome"),
			reconnects:         newCounterSet("churn", "reboot", "server_closed", "connection_lost", "shutdown"),
			telemetryUnackedBy: newCounterSet("churn", "reboot", "server_closed", "connection_lost", "shutdown"),
			commands:           newCounterSet(commandNames()...),
		},
	}
	for _, t := range wsproto.Types {
		f.msgIn[t] = f.m.Messages.WithLabelValues(string(t), "in")
		f.msgOut[t] = f.m.Messages.WithLabelValues(string(t), "out")
	}

	f.devices = make([]*device, 0, opts.Count)
	for i := range opts.Count {
		n := opts.FirstDevice + i
		cert, err := loadClientPair(paths, n)
		if err != nil {
			return nil, err
		}
		f.devices = append(f.devices, newDevice(f, n, tlsutil.NewClientIdentityTLS(roots, cert)))
	}
	f.m.Devices.Set(float64(opts.Count))
	return f, nil
}

// Run starts every device (ramped), runs until ctx ends or Duration elapses,
// closes every session, and returns the report.
func (f *Fleet) Run(ctx context.Context) Report {
	if f.opts.Duration > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, f.opts.Duration)
		defer cancel()
	}
	f.start = time.Now()
	f.log.Info("ws fleet starting",
		"devices", len(f.devices),
		"first", f.devices[0].id,
		"last", f.devices[len(f.devices)-1].id,
		"url", f.opts.URL,
		"ramp", f.opts.Ramp.String(),
		"site_event_every", f.opts.SiteEventEvery.String(),
		"churn_every", f.opts.ChurnEvery.String(),
		"duration", f.opts.Duration.String(),
	)

	var devices sync.WaitGroup
	devices.Add(1) // the launcher itself, so Wait can't return mid-ramp
	go func() {
		defer devices.Done()
		step := time.Duration(0)
		if len(f.devices) > 1 {
			step = f.opts.Ramp / time.Duration(len(f.devices)-1)
		}
		for i, d := range f.devices {
			devices.Add(1)
			go func() {
				defer devices.Done()
				d.run(ctx)
			}()
			if step > 0 && i < len(f.devices)-1 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(step):
				}
			}
		}
	}()

	var aux sync.WaitGroup
	aux.Add(2)
	go func() { defer aux.Done(); f.churnLoop(ctx) }()
	go func() { defer aux.Done(); f.reportLoop(ctx) }()

	<-ctx.Done()
	elapsed := time.Since(f.start)
	fmt.Fprintf(f.opts.Out, "[%6.1fs] stopping: closing %d sessions\n", elapsed.Seconds(), f.stats.connected.Load())

	done := make(chan struct{})
	go func() {
		devices.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(f.opts.ShutdownTimeout):
		f.log.Warn("ws fleet shutdown timed out", "still_connected", f.stats.connected.Load())
	}
	aux.Wait()
	return f.report(elapsed)
}

// Connected returns the number of devices with a live session.
func (f *Fleet) Connected() int { return int(f.stats.connected.Load()) }

func (f *Fleet) clientCN(n int) string { return tlsutil.ClientCN(n) }

// ---------------------------------------------------------------------------
// Recording (called from device goroutines)

func (f *Fleet) recordConnect(d *device, trace *connectTrace, start, upgraded time.Time) {
	trace.mu.Lock()
	t := struct {
		tcpStart, tcpDone, tlsStart, tlsDone time.Time
		resumed                              bool
	}{trace.tcpStart, trace.tcpDone, trace.tlsStart, trace.tlsDone, trace.resumed}
	trace.mu.Unlock()

	observe := func(h *latencyHist, phase string, d time.Duration) {
		h.Observe(d)
		f.m.ConnectPhase.WithLabelValues(phase).Observe(d.Seconds())
	}
	observe(&f.stats.connectTotal, "total", upgraded.Sub(start))
	if !t.tcpStart.IsZero() && !t.tcpDone.IsZero() {
		observe(&f.stats.tcpConnect, "tcp", t.tcpDone.Sub(t.tcpStart))
	}
	if !t.tlsStart.IsZero() && !t.tlsDone.IsZero() {
		if t.resumed {
			observe(&f.stats.tlsResumed, "tls_resumed", t.tlsDone.Sub(t.tlsStart))
		} else {
			observe(&f.stats.tlsFull, "tls_full", t.tlsDone.Sub(t.tlsStart))
		}
		observe(&f.stats.upgrade, "upgrade", upgraded.Sub(t.tlsDone))
	}

	d.sessions.Add(1)
	d.connected.Store(true)
	f.stats.sessions.Add(1)
	c := f.stats.connected.Add(1)
	f.m.DevicesConnected.Inc()
	for {
		peak := f.stats.peakConnected.Load()
		if c <= peak || f.stats.peakConnected.CompareAndSwap(peak, c) {
			break
		}
	}
	if c == int64(len(f.devices)) {
		after := time.Since(f.start)
		if f.stats.allConnectedAfter.CompareAndSwap(0, int64(after)) {
			f.log.Info("ws fleet fully connected", "devices", c, "after", after.String())
			fmt.Fprintf(f.opts.Out, "[%6.1fs] all %d devices connected\n", after.Seconds(), c)
		}
	}
	f.log.Debug("ws device connected", "client_id", d.id, "resumed", t.resumed)
}

func (f *Fleet) recordDisconnect(d *device) {
	d.connected.Store(false)
	f.stats.connected.Add(-1)
	f.m.DevicesConnected.Dec()
}

func (f *Fleet) recordDialFailure(d *device, reason string, err error) {
	f.stats.dialFailures.Inc(reason)
	f.m.ConnectFailures.WithLabelValues(reason).Inc()
	// The first failure of each kind is worth a warning (it is usually a
	// misconfiguration); the next thousand are not.
	f.warnedMu.Lock()
	first := !f.warned[reason]
	f.warned[reason] = true
	f.warnedMu.Unlock()
	if first {
		f.log.Warn("ws device connect failed", "client_id", d.id, "reason", reason, "error", err)
	} else {
		f.log.Debug("ws device connect failed", "client_id", d.id, "reason", reason, "error", err)
	}
}

func (f *Fleet) recordTx(t wsproto.Type, n int) {
	f.stats.msgsTx.Add(1)
	f.stats.bytesTx.Add(uint64(n))
	f.msgOut[t].Inc()
	f.bytesOut.Add(float64(n))
}

func (f *Fleet) recordRx(n int) {
	f.stats.msgsRx.Add(1)
	f.stats.bytesRx.Add(uint64(n))
	f.bytesIn.Add(float64(n))
}

func (f *Fleet) recordIn(t wsproto.Type) { f.msgIn[t].Inc() }

// ---------------------------------------------------------------------------
// Loops

func (f *Fleet) churnLoop(ctx context.Context) {
	if f.opts.ChurnEvery <= 0 {
		return
	}
	ticker := time.NewTicker(f.opts.ChurnEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		// A few random probes find a connected device quickly while most of
		// the fleet is up, without scanning all of it.
		for range 16 {
			d := f.devices[rand.IntN(len(f.devices))]
			if !d.connected.Load() {
				continue
			}
			select {
			case d.drop <- struct{}{}:
				f.stats.churnDrops.Add(1)
			default:
			}
			break
		}
	}
}

func (f *Fleet) reportLoop(ctx context.Context) {
	if f.opts.ReportEvery <= 0 {
		return
	}
	ticker := time.NewTicker(f.opts.ReportEvery)
	defer ticker.Stop()
	prevAt := time.Now()
	prevTx, prevRx := f.stats.msgsTx.Load(), f.stats.msgsRx.Load()
	prevRTT, prevSite := f.stats.telemetryRTT.Snapshot(), f.stats.siteLatency.Snapshot()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		// select picks at random when both are ready; a tick that lands with
		// shutdown would report the close storm as steady-state latency.
		if ctx.Err() != nil {
			return
		}
		now := time.Now()
		secs := now.Sub(prevAt).Seconds()
		tx, rx := f.stats.msgsTx.Load(), f.stats.msgsRx.Load()
		rtt, site := f.stats.telemetryRTT.Snapshot(), f.stats.siteLatency.Snapshot()
		wRTT, wSite := rtt.Sub(prevRTT), site.Sub(prevSite)

		fmt.Fprintf(f.opts.Out,
			"[%6.1fs] connected %4d/%d  tx %6.0f/s  rx %6.0f/s  telemetry rtt p50 %s p99 %s  site-event p99 %s  reconnects %d  dial-failures %d\n",
			now.Sub(f.start).Seconds(),
			f.stats.connected.Load(), len(f.devices),
			float64(tx-prevTx)/secs, float64(rx-prevRx)/secs,
			fmtDur(wRTT.Quantile(0.50)), fmtDur(wRTT.Quantile(0.99)),
			fmtDur(wSite.Quantile(0.99)),
			f.stats.reconnects.Total(), f.stats.dialFailures.Total(),
		)
		prevAt, prevTx, prevRx, prevRTT, prevSite = now, tx, rx, rtt, site
	}
}

func commandNames() []string {
	out := make([]string, len(wsproto.Commands))
	for i, c := range wsproto.Commands {
		out[i] = string(c)
	}
	return out
}
