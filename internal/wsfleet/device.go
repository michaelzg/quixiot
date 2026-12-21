package wsfleet

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/coder/websocket"

	"quixiot/internal/wsproto"
)

// endCause is why a device session ended; it picks the reconnect delay and the
// reconnect metric label.
type endCause int

const (
	causeDialFailed   endCause = iota // never got a welcome
	causeShutdown                     // fleet is stopping
	causeChurn                        // fleet chaos: abrupt TCP drop
	causeReboot                       // server sent a reboot command
	causeServerClosed                 // server sent a close frame (shutdown, replaced, ...)
	causeConnLost                     // read/write error without a close frame
)

func (c endCause) String() string {
	switch c {
	case causeDialFailed:
		return "dial_failed"
	case causeShutdown:
		return "shutdown"
	case causeChurn:
		return "churn"
	case causeReboot:
		return "reboot"
	case causeServerClosed:
		return "server_closed"
	case causeConnLost:
		return "connection_lost"
	default:
		return "other"
	}
}

const (
	writeTimeout   = 5 * time.Second
	welcomeTimeout = 5 * time.Second
	drainTimeout   = time.Second
	minBackoff     = 250 * time.Millisecond
	maxBackoff     = 10 * time.Second
)

// device is one simulated IoT device: one identity, one http.Client, and so
// one TCP + TLS connection at a time.
type device struct {
	n      int
	id     string
	f      *Fleet
	client *http.Client

	seq       atomic.Uint64 // telemetry sequence; survives reconnects, like a counter in flash
	eventSeq  atomic.Uint64
	interval  atomic.Int64 // telemetry period in ns; set by welcome and set_interval
	connected atomic.Bool
	sessions  atomic.Uint64 // successful sessions (welcome received)
	drop      chan struct{} // churn requests, capacity 1

	sensorMu sync.Mutex
	temp     float64
	humidity float64
	battery  float64
}

func newDevice(f *Fleet, n int, tlsConf *tls.Config) *device {
	transport := &http.Transport{
		TLSClientConfig:     tlsConf,
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout: 5 * time.Second,
		// Each upgrade gets a fresh TCP connection: a refused upgrade must not
		// leave a pooled conn behind that would hide the next connect's phases.
		DisableKeepAlives: true,
	}
	return &device{
		n:        n,
		id:       f.clientCN(n),
		f:        f,
		client:   &http.Client{Transport: transport},
		drop:     make(chan struct{}, 1),
		temp:     18 + rand.Float64()*8,
		humidity: 30 + rand.Float64()*30,
		battery:  60 + rand.Float64()*40,
	}
}

// run keeps the device connected until ctx ends, reconnecting with backoff.
func (d *device) run(ctx context.Context) {
	backoff := minBackoff
	for {
		cause := d.session(ctx)
		if ctx.Err() != nil {
			return
		}
		var wait time.Duration
		switch cause {
		case causeDialFailed:
			// Full jitter keeps a fleet that lost its server from redialling
			// in synchronized waves.
			wait = rand.N(backoff) + time.Millisecond
			backoff = min(backoff*2, maxBackoff)
		case causeReboot:
			backoff = minBackoff
			wait = time.Second + rand.N(2*time.Second)
			d.f.stats.reconnects.Inc(cause.String())
			d.f.m.Reconnects.WithLabelValues(cause.String()).Inc()
		default:
			backoff = minBackoff
			wait = rand.N(minBackoff) + time.Millisecond
			d.f.stats.reconnects.Inc(cause.String())
			d.f.m.Reconnects.WithLabelValues(cause.String()).Inc()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// connectTrace collects connect-phase timestamps from httptrace callbacks,
// which run on the transport's goroutines — hence the mutex.
type connectTrace struct {
	mu                 sync.Mutex
	tcpStart, tcpDone  time.Time
	tlsStart, tlsDone  time.Time
	resumed            bool
	connectErr, tlsErr error
}

func (t *connectTrace) clientTrace() *httptrace.ClientTrace {
	return &httptrace.ClientTrace{
		ConnectStart: func(_, _ string) {
			t.mu.Lock()
			t.tcpStart = time.Now()
			t.mu.Unlock()
		},
		ConnectDone: func(_, _ string, err error) {
			t.mu.Lock()
			t.tcpDone, t.connectErr = time.Now(), err
			t.mu.Unlock()
		},
		TLSHandshakeStart: func() {
			t.mu.Lock()
			t.tlsStart = time.Now()
			t.mu.Unlock()
		},
		TLSHandshakeDone: func(cs tls.ConnectionState, err error) {
			t.mu.Lock()
			t.tlsDone, t.resumed, t.tlsErr = time.Now(), cs.DidResume, err
			t.mu.Unlock()
		},
	}
}

// session dials, waits for the welcome, then runs the device until the
// session ends. It returns why it ended.
func (d *device) session(ctx context.Context) endCause {
	// A churn request aimed at the previous session must not kill this one.
	select {
	case <-d.drop:
	default:
	}

	trace := &connectTrace{}
	dctx, cancel := context.WithTimeout(httptrace.WithClientTrace(ctx, trace.clientTrace()), d.f.opts.DialTimeout)
	start := time.Now()
	conn, _, err := websocket.Dial(dctx, d.f.opts.URL, &websocket.DialOptions{
		HTTPClient:      d.client,
		CompressionMode: websocket.CompressionDisabled,
	})
	cancel()
	if err != nil {
		if ctx.Err() == nil {
			d.f.recordDialFailure(d, dialFailureReason(err), err)
		}
		return causeDialFailed
	}
	upgraded := time.Now()
	conn.SetReadLimit(wsproto.MaxMessageBytes)

	welcome, err := d.awaitWelcome(conn)
	if err != nil {
		_ = conn.CloseNow()
		if ctx.Err() == nil {
			d.f.recordDialFailure(d, "welcome", err)
		}
		return causeDialFailed
	}
	if welcome.TelemetryIntervalMS > 0 {
		d.interval.Store(int64(welcome.TelemetryIntervalMS) * int64(time.Millisecond))
	}
	d.f.recordConnect(d, trace, start, upgraded)
	defer d.f.recordDisconnect(d)

	pending := &pendingTelemetry{sent: make(map[uint64]time.Time)}
	rebootCh := make(chan struct{}, 1)
	readerDone := make(chan error, 1)
	go func() { readerDone <- d.readLoop(conn, pending, rebootCh) }()

	// First reading lands somewhere in the first interval so a ramped fleet
	// doesn't report in lock-step.
	telemetry := time.NewTimer(rand.N(d.telemetryInterval()) + time.Millisecond)
	defer telemetry.Stop()
	// Site events arrive as a Poisson process (exponential gaps). A nil
	// channel blocks forever, which is how a select case is switched off.
	var siteTimer *time.Timer
	var siteEvents <-chan time.Time
	if mean := d.f.opts.SiteEventEvery; mean > 0 {
		siteTimer = time.NewTimer(expDuration(mean))
		defer siteTimer.Stop()
		siteEvents = siteTimer.C
	}

	var cause endCause
	readerFinished := false
loop:
	for {
		select {
		case <-ctx.Done():
			// Graceful stop: send nothing new, let in-flight telemetry be
			// acked, then close with a proper close frame.
			if readerFinished = d.drain(pending, readerDone); readerFinished {
				_ = conn.CloseNow()
			} else {
				_ = conn.Close(websocket.StatusNormalClosure, "fleet shutdown")
			}
			cause = causeShutdown
			break loop
		case <-d.drop:
			// No close frame: the server finds out from the dead socket,
			// exactly as with a device that lost power.
			_ = conn.CloseNow()
			cause = causeChurn
			break loop
		case <-rebootCh:
			// An orderly reboot: flush in-flight telemetry like a shutdown.
			if readerFinished = d.drain(pending, readerDone); readerFinished {
				_ = conn.CloseNow()
			} else {
				_ = conn.Close(websocket.StatusGoingAway, "rebooting")
			}
			cause = causeReboot
			break loop
		case err := <-readerDone:
			readerFinished = true
			_ = conn.CloseNow()
			if websocket.CloseStatus(err) != -1 {
				cause = causeServerClosed
			} else {
				cause = causeConnLost
			}
			d.f.log.Debug("ws device session lost", "client_id", d.id, "error", err)
			break loop
		case <-telemetry.C:
			if err := d.sendTelemetry(conn, pending); err != nil {
				_ = conn.CloseNow()
				cause = causeConnLost
				break loop
			}
			telemetry.Reset(jitter(d.telemetryInterval()))
		case <-siteEvents:
			if err := d.sendSiteEvent(conn); err != nil {
				_ = conn.CloseNow()
				cause = causeConnLost
				break loop
			}
			siteTimer.Reset(expDuration(d.f.opts.SiteEventEvery))
		}
	}
	if !readerFinished {
		<-readerDone
	}
	if n := pending.drain(); n > 0 {
		d.f.stats.telemetryUnacked.Add(uint64(n))
		d.f.m.TelemetryUnacked.Add(float64(n))
		d.f.stats.telemetryUnackedBy.Add(cause.String(), uint64(n))
	}
	return cause
}

// drain waits (bounded) until every telemetry reading has been acked. It
// reports whether the reader exited meanwhile, i.e. the conn is already gone.
func (d *device) drain(pending *pendingTelemetry, readerDone <-chan error) (readerFinished bool) {
	deadline := time.NewTimer(drainTimeout)
	defer deadline.Stop()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for pending.len() > 0 {
		select {
		case <-readerDone:
			return true
		case <-deadline.C:
			return false
		case <-tick.C:
		}
	}
	return false
}

func (d *device) awaitWelcome(conn *websocket.Conn) (*wsproto.Welcome, error) {
	// A Read whose context expires closes the conn; that is fine here, since
	// a server that never welcomes us is a failed connect anyway.
	rctx, cancel := context.WithTimeout(context.Background(), welcomeTimeout)
	defer cancel()
	_, data, err := conn.Read(rctx)
	if err != nil {
		return nil, fmt.Errorf("await welcome: %w", err)
	}
	d.f.recordRx(len(data))
	msg, err := wsproto.Decode(data)
	if err != nil {
		return nil, err
	}
	if msg.Type != wsproto.TypeWelcome {
		return nil, fmt.Errorf("await welcome: got %q first", msg.Type)
	}
	d.f.recordIn(msg.Type)
	if msg.Welcome.ClientID != d.id {
		return nil, fmt.Errorf("await welcome: server thinks we are %q", msg.Welcome.ClientID)
	}
	return msg.Welcome, nil
}

// readLoop handles every server message until the connection ends. It never
// returns early on its own, so the session goroutine can always rely on a
// concurrent reader to complete a close handshake.
func (d *device) readLoop(conn *websocket.Conn, pending *pendingTelemetry, rebootCh chan<- struct{}) error {
	for {
		_, data, err := conn.Read(context.Background())
		if err != nil {
			return err
		}
		received := time.Now()
		d.f.recordRx(len(data))
		msg, err := wsproto.Decode(data)
		if err != nil {
			d.f.stats.invalidRecv.Add(1)
			continue
		}
		d.f.recordIn(msg.Type)

		switch msg.Type {
		case wsproto.TypeAck:
			if sentAt, ok := pending.take(msg.ID); ok {
				rtt := received.Sub(sentAt)
				d.f.stats.telemetryAcked.Add(1)
				d.f.stats.telemetryRTT.Observe(rtt)
				d.f.m.TelemetryRTT.Observe(rtt.Seconds())
			}
		case wsproto.TypeCommand:
			d.handleCommand(conn, msg, rebootCh)
		case wsproto.TypeSiteEvent:
			lat := received.Sub(time.Unix(0, msg.SentAt))
			d.f.stats.siteEventsRecv.Add(1)
			d.f.stats.siteLatency.Observe(lat)
			d.f.m.SiteEventLatency.Observe(lat.Seconds())
		case wsproto.TypeBroadcast:
			lat := received.Sub(time.Unix(0, msg.SentAt))
			d.f.stats.broadcastsRecv.Add(1)
			d.f.stats.broadcastLatency.Observe(lat)
			d.f.m.BroadcastLatency.Observe(lat.Seconds())
		case wsproto.TypeError:
			d.f.stats.errorsRecv.Add(1)
			d.f.log.Warn("ws device got protocol error", "client_id", d.id, "text", msg.Text)
		}
	}
}

func (d *device) handleCommand(conn *websocket.Conn, msg wsproto.Message, rebootCh chan<- struct{}) {
	cmd := msg.Command
	res := wsproto.CommandResult{OK: true}
	switch cmd.Name {
	case wsproto.CommandReadSensor:
		r := d.read()
		res.Reading = &r
	case wsproto.CommandLocate:
		res.Detail = "led blinking"
	case wsproto.CommandSetInterval:
		if cmd.IntervalMS <= 0 {
			res.OK, res.Detail = false, "interval_ms must be positive"
			break
		}
		d.interval.Store(int64(cmd.IntervalMS) * int64(time.Millisecond))
		res.Detail = fmt.Sprintf("telemetry every %dms", cmd.IntervalMS)
	case wsproto.CommandReboot:
		res.Detail = "rebooting"
	default:
		res.OK, res.Detail = false, fmt.Sprintf("unknown command %q", cmd.Name)
	}
	d.f.stats.commands.Inc(string(cmd.Name))
	d.f.m.Commands.WithLabelValues(string(cmd.Name)).Inc()

	// Answer first, then reboot: the server sees the result before the close.
	_ = d.write(conn, wsproto.Message{Type: wsproto.TypeCommandResult, ID: msg.ID, SentAt: msg.SentAt, Result: &res})
	if cmd.Name == wsproto.CommandReboot {
		select {
		case rebootCh <- struct{}{}:
		default:
		}
	}
}

func (d *device) sendTelemetry(conn *websocket.Conn, pending *pendingTelemetry) error {
	id := d.seq.Add(1)
	r := d.read()
	now := time.Now()
	// Track before writing: the ack can beat the write's return.
	pending.add(id, now)
	if err := d.write(conn, wsproto.Message{Type: wsproto.TypeTelemetry, ID: id, SentAt: now.UnixNano(), Reading: &r}); err != nil {
		pending.take(id) // never sent, so not awaiting an ack either
		return err
	}
	d.f.stats.telemetrySent.Add(1)
	return nil
}

var siteEventKinds = []struct {
	kind   string
	weight int
}{
	{"motion", 60},
	{"door_open", 30},
	{"temp_alert", 10},
}

func (d *device) sendSiteEvent(conn *websocket.Conn) error {
	roll := rand.IntN(100)
	kind := siteEventKinds[0].kind
	for _, k := range siteEventKinds {
		if roll < k.weight {
			kind = k.kind
			break
		}
		roll -= k.weight
	}
	err := d.write(conn, wsproto.Message{
		Type:   wsproto.TypeSiteEvent,
		ID:     d.eventSeq.Add(1),
		SentAt: time.Now().UnixNano(),
		Event:  &wsproto.Event{Kind: kind, Detail: "zone " + string(rune('A'+rand.IntN(4)))},
	})
	if err == nil {
		d.f.stats.siteEventsSent.Add(1)
	}
	return err
}

// write is safe to call from the session and reader goroutines at once:
// websocket.Conn serializes concurrent writers internally.
func (d *device) write(conn *websocket.Conn, msg wsproto.Message) error {
	data, err := wsproto.Encode(msg)
	if err != nil {
		return err
	}
	wctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
	defer cancel()
	if err := conn.Write(wctx, websocket.MessageText, data); err != nil {
		return err
	}
	d.f.recordTx(msg.Type, len(data))
	return nil
}

// read advances the simulated sensors one step and returns the sample.
func (d *device) read() wsproto.Reading {
	d.sensorMu.Lock()
	defer d.sensorMu.Unlock()
	d.temp = clamp(d.temp+rand.NormFloat64()*0.1, -10, 45)
	d.humidity = clamp(d.humidity+rand.NormFloat64()*0.3, 5, 95)
	d.battery = clamp(d.battery-0.001, 0, 100)
	return wsproto.Reading{
		TempC:      round2(d.temp),
		Humidity:   round2(d.humidity),
		BatteryPct: round2(d.battery),
	}
}

func (d *device) telemetryInterval() time.Duration {
	if iv := time.Duration(d.interval.Load()); iv > 0 {
		return iv
	}
	return time.Second
}

// pendingTelemetry tracks readings awaiting an ack, keyed by sequence number.
// The session goroutine adds; the reader goroutine takes.
type pendingTelemetry struct {
	mu   sync.Mutex
	sent map[uint64]time.Time
}

func (p *pendingTelemetry) add(id uint64, at time.Time) {
	p.mu.Lock()
	p.sent[id] = at
	p.mu.Unlock()
}

func (p *pendingTelemetry) take(id uint64) (time.Time, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	at, ok := p.sent[id]
	delete(p.sent, id)
	return at, ok
}

func (p *pendingTelemetry) len() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.sent)
}

func (p *pendingTelemetry) drain() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := len(p.sent)
	clear(p.sent)
	return n
}

func dialFailureReason(err error) string {
	msg := err.Error()
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "refused"
	case strings.Contains(msg, "tls:") || strings.Contains(msg, "x509:"):
		return "tls"
	case strings.Contains(msg, "status code"):
		return "upgrade"
	default:
		return "other"
	}
}

func jitter(d time.Duration) time.Duration {
	return time.Duration(float64(d) * (0.9 + 0.2*rand.Float64()))
}

func expDuration(mean time.Duration) time.Duration {
	return time.Duration(rand.ExpFloat64()*float64(mean)) + time.Millisecond
}

func clamp(v, lo, hi float64) float64 { return max(lo, min(hi, v)) }

func round2(v float64) float64 { return float64(int(v*100)) / 100 }
