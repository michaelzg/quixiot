// Package wsserver is the wss:// side of the quixiot WebSocket fleet.
//
// Each device holds one WebSocket over its own TCP + TLS 1.3 connection and
// authenticates with a client certificate (mutual TLS). The device identity is
// the verified certificate CommonName (client00001, ...) — never a field the
// device sends — and the hub derives the device's site from it.
//
// Per session the hub runs four goroutines:
//
//	reader   (the HTTP handler goroutine) decodes and dispatches device messages
//	writer   drains a bounded send queue; enqueue never blocks, a full queue drops
//	pinger   WebSocket ping/pong heartbeat; a missed pong ends the session
//	closer   waits for the session context and closes the conn with the right code
//
// Hub-wide loops push commands to random devices, broadcast to the whole fleet,
// expire unanswered commands, and log a periodic summary.
package wsserver

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/prometheus/client_golang/prometheus"

	"quixiot/internal/metrics"
	"quixiot/internal/tlsutil"
	"quixiot/internal/wsproto"
)

// Session end causes. They travel as context.Cause on the session context so
// the closer, the metrics, and the log all agree on why a session ended.
var (
	errPeerClosed     = errors.New("peer closed")
	errConnectionLost = errors.New("connection lost")
	errPingTimeout    = errors.New("ping timeout")
	errWriteFailed    = errors.New("write failed")
	errReplaced       = errors.New("replaced by a newer session")
	errShutdown       = errors.New("server shutting down")
)

func disconnectReason(cause error) string {
	switch {
	case errors.Is(cause, errPeerClosed):
		return "peer_closed"
	case errors.Is(cause, errConnectionLost):
		return "connection_lost"
	case errors.Is(cause, errPingTimeout):
		return "ping_timeout"
	case errors.Is(cause, errWriteFailed):
		return "write_failed"
	case errors.Is(cause, errReplaced):
		return "replaced"
	case errors.Is(cause, errShutdown):
		return "shutdown"
	default:
		return "other"
	}
}

// Options configures a Hub. Zero values get the defaults noted on each field.
type Options struct {
	Logger  *slog.Logger
	Metrics *metrics.WSServerMetrics

	// SiteSize is how many consecutive device numbers share a site. Default 50
	// (1000 devices -> 20 sites).
	SiteSize int
	// TelemetryInterval is the cadence advertised in the welcome. Default 1s.
	TelemetryInterval time.Duration
	// CommandRate is fleet-wide server-initiated commands per second. Default
	// 20; negative disables.
	CommandRate float64
	// CommandMix weights which commands are sent. Default DefaultCommandMix.
	CommandMix []CommandWeight
	// CommandTimeout expires unanswered commands. Default 10s.
	CommandTimeout time.Duration
	// BroadcastInterval is the period of fleet-wide broadcasts. Default 10s;
	// negative disables.
	BroadcastInterval time.Duration
	// PingInterval is the per-session heartbeat period. Default 15s; negative
	// disables.
	PingInterval time.Duration
	// PingTimeout bounds the wait for a pong. Default 10s.
	PingTimeout time.Duration
	// WriteTimeout bounds one WebSocket write. Default 5s.
	WriteTimeout time.Duration
	// SendQueue is the per-session outbound queue length. Default 256.
	SendQueue int
	// SummaryEvery is the period of the summary log line. Default 10s;
	// negative disables.
	SummaryEvery time.Duration
	// ShutdownTimeout bounds how long Close waits for sessions. Default 5s.
	ShutdownTimeout time.Duration
}

func (o Options) withDefaults() Options {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Metrics == nil {
		o.Metrics = metrics.NewWSServer()
	}
	if o.SiteSize <= 0 {
		o.SiteSize = 50
	}
	if o.TelemetryInterval <= 0 {
		o.TelemetryInterval = time.Second
	}
	if o.CommandRate == 0 {
		o.CommandRate = 20
	}
	if mixTotal(o.CommandMix) <= 0 {
		o.CommandMix = DefaultCommandMix
	}
	if o.CommandTimeout <= 0 {
		o.CommandTimeout = 10 * time.Second
	}
	if o.BroadcastInterval == 0 {
		o.BroadcastInterval = 10 * time.Second
	}
	if o.PingInterval == 0 {
		o.PingInterval = 15 * time.Second
	}
	if o.PingTimeout <= 0 {
		o.PingTimeout = 10 * time.Second
	}
	if o.WriteTimeout <= 0 {
		o.WriteTimeout = 5 * time.Second
	}
	if o.SendQueue <= 0 {
		o.SendQueue = 256
	}
	if o.SummaryEvery == 0 {
		o.SummaryEvery = 10 * time.Second
	}
	if o.ShutdownTimeout <= 0 {
		o.ShutdownTimeout = 5 * time.Second
	}
	return o
}

// SiteFor maps device number n (1-based) to its site name.
func SiteFor(n, siteSize int) string {
	if siteSize <= 0 {
		siteSize = 1
	}
	return fmt.Sprintf("site%03d", (n-1)/siteSize+1)
}

// Hub owns every device session.
type Hub struct {
	opts Options
	log  *slog.Logger
	m    *metrics.WSServerMetrics

	// msgIn/msgOut are resolved once so the hot path skips the label lookup.
	// They are read-only after New, so concurrent reads need no lock.
	msgIn  map[wsproto.Type]prometheus.Counter
	msgOut map[wsproto.Type]prometheus.Counter

	ctx    context.Context // hub lifetime; every session context derives from it
	cancel context.CancelCauseFunc
	wg     sync.WaitGroup // live sessions

	mu       sync.RWMutex
	closing  bool
	sessions map[string]*session // device ID -> live session
	order    []*session          // same sessions, for O(1) random pick
	sites    map[string]map[*session]struct{}

	seqMu   sync.Mutex
	lastSeq map[string]uint64 // survives reconnects, for gap detection

	nextCmdID   atomic.Uint64
	nextBcastID atomic.Uint64
	c           counters
}

// counters back Stats and the summary log; Prometheus has its own copy.
type counters struct {
	accepted, forbidden, upgradeFailed, tlsFailures, replaced atomic.Uint64
	msgsIn, msgsOut, bytesIn, bytesOut, sendDrops             atomic.Uint64
	telemetry, gaps                                           atomic.Uint64
	cmdsSent, cmdsOK, cmdsErr, cmdsTimeout, cmdsAbandoned     atomic.Uint64
	siteEventsIn, siteRelays                                  atomic.Uint64
	broadcasts, broadcastDeliveries                           atomic.Uint64
	pings                                                     atomic.Uint64
}

// Stats is a point-in-time snapshot of the hub's counters.
type Stats struct {
	Active              int
	Accepted            uint64
	Forbidden           uint64
	UpgradeFailed       uint64
	TLSFailures         uint64
	Replaced            uint64
	MessagesIn          uint64
	MessagesOut         uint64
	BytesIn             uint64
	BytesOut            uint64
	SendDrops           uint64
	Telemetry           uint64
	TelemetryGaps       uint64
	CommandsSent        uint64
	CommandsOK          uint64
	CommandsErr         uint64
	CommandsTimedOut    uint64
	CommandsAbandoned   uint64
	SiteEventsIn        uint64
	SiteRelays          uint64
	Broadcasts          uint64
	BroadcastDeliveries uint64
	Pings               uint64
}

// New builds a Hub. Call Run to start the hub-wide loops and mount the hub
// with NewHTTPServer (or as an http.Handler on a mutual-TLS server).
func New(opts Options) *Hub {
	opts = opts.withDefaults()
	ctx, cancel := context.WithCancelCause(context.Background())
	h := &Hub{
		opts:     opts,
		log:      opts.Logger,
		m:        opts.Metrics,
		msgIn:    make(map[wsproto.Type]prometheus.Counter),
		msgOut:   make(map[wsproto.Type]prometheus.Counter),
		ctx:      ctx,
		cancel:   cancel,
		sessions: make(map[string]*session),
		sites:    make(map[string]map[*session]struct{}),
		lastSeq:  make(map[string]uint64),
	}
	for _, t := range wsproto.Types {
		h.msgIn[t] = h.m.Messages.WithLabelValues(string(t), "in")
		h.msgOut[t] = h.m.Messages.WithLabelValues(string(t), "out")
	}
	return h
}

// Options returns the effective (defaulted) options.
func (h *Hub) Options() Options { return h.opts }

// NewHTTPServer returns an HTTP/1.1-only server that serves the hub at /ws.
// tlsConf should come from tlsutil.LoadMutualServerTLS; start it with
// srv.ServeTLS(ln, "", "").
func (h *Hub) NewHTTPServer(tlsConf *tls.Config) *http.Server {
	mux := http.NewServeMux()
	mux.Handle("GET /ws", h)
	// WebSocket upgrades are an HTTP/1.1 mechanism; don't let ServeTLS offer h2.
	var protos http.Protocols
	protos.SetHTTP1(true)
	return &http.Server{
		Handler:           mux,
		TLSConfig:         tlsConf,
		Protocols:         &protos,
		ReadHeaderTimeout: 10 * time.Second,
		// net/http reports failed TLS handshakes (no client cert, untrusted CA,
		// bad CN) only through ErrorLog; tap it to count them.
		ErrorLog: log.New(handshakeErrorLog{h}, "", 0),
	}
}

// Run drives the hub-wide loops until ctx ends, then closes every session.
func (h *Hub) Run(ctx context.Context) {
	loops := []func(context.Context){h.commandLoop, h.broadcastLoop, h.sweepLoop, h.summaryLoop}
	var wg sync.WaitGroup
	for _, loop := range loops {
		wg.Add(1)
		go func() {
			defer wg.Done()
			loop(ctx)
		}()
	}
	<-ctx.Done()
	wg.Wait()
	h.Close()
}

// Close sends every device a "going away" close and waits (bounded) for the
// sessions to end. New upgrades are refused afterwards.
func (h *Hub) Close() {
	h.mu.Lock()
	h.closing = true
	h.mu.Unlock()
	h.cancel(errShutdown)

	done := make(chan struct{})
	go func() {
		h.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(h.opts.ShutdownTimeout):
		h.log.Warn("ws hub shutdown timed out", "still_open", h.Active())
	}
}

// Active returns the number of live sessions.
func (h *Hub) Active() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.order)
}

// Stats returns a snapshot of the hub counters.
func (h *Hub) Stats() Stats {
	return Stats{
		Active:              h.Active(),
		Accepted:            h.c.accepted.Load(),
		Forbidden:           h.c.forbidden.Load(),
		UpgradeFailed:       h.c.upgradeFailed.Load(),
		TLSFailures:         h.c.tlsFailures.Load(),
		Replaced:            h.c.replaced.Load(),
		MessagesIn:          h.c.msgsIn.Load(),
		MessagesOut:         h.c.msgsOut.Load(),
		BytesIn:             h.c.bytesIn.Load(),
		BytesOut:            h.c.bytesOut.Load(),
		SendDrops:           h.c.sendDrops.Load(),
		Telemetry:           h.c.telemetry.Load(),
		TelemetryGaps:       h.c.gaps.Load(),
		CommandsSent:        h.c.cmdsSent.Load(),
		CommandsOK:          h.c.cmdsOK.Load(),
		CommandsErr:         h.c.cmdsErr.Load(),
		CommandsTimedOut:    h.c.cmdsTimeout.Load(),
		CommandsAbandoned:   h.c.cmdsAbandoned.Load(),
		SiteEventsIn:        h.c.siteEventsIn.Load(),
		SiteRelays:          h.c.siteRelays.Load(),
		Broadcasts:          h.c.broadcasts.Load(),
		BroadcastDeliveries: h.c.broadcastDeliveries.Load(),
		Pings:               h.c.pings.Load(),
	}
}

// ---------------------------------------------------------------------------
// Sessions

type outbound struct {
	typ  wsproto.Type
	data []byte
}

type pendingCmd struct {
	name   wsproto.CommandName
	sentAt time.Time
}

type session struct {
	id, site    string
	conn        *websocket.Conn
	send        chan outbound
	ctx         context.Context
	cancel      context.CancelCauseFunc
	connectedAt time.Time

	idx        int  // position in Hub.order; guarded by Hub.mu
	registered bool // guarded by Hub.mu

	pendingMu sync.Mutex
	pending   map[uint64]pendingCmd
}

// ServeHTTP authenticates the device from its client certificate, upgrades to
// WebSocket, and runs the session until it ends.
func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	id, site, err := h.identify(r)
	if err != nil {
		h.c.forbidden.Add(1)
		h.m.Connections.WithLabelValues("forbidden").Inc()
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	if h.ctx.Err() != nil {
		h.m.Connections.WithLabelValues("shutting_down").Inc()
		http.Error(w, "server shutting down", http.StatusServiceUnavailable)
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		// Telemetry JSON is small; per-message deflate would cost a 32 KiB
		// window per connection for little gain.
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		h.c.upgradeFailed.Add(1)
		h.m.Connections.WithLabelValues("upgrade_failed").Inc()
		h.log.Debug("ws upgrade failed", "client_id", id, "error", err)
		return
	}
	conn.SetReadLimit(wsproto.MaxMessageBytes)
	h.serveSession(id, site, conn)
}

func (h *Hub) identify(r *http.Request) (id, site string, err error) {
	if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		return "", "", errors.New("client certificate required")
	}
	cn := r.TLS.PeerCertificates[0].Subject.CommonName
	n, err := tlsutil.ParseClientCN(cn)
	if err != nil {
		return "", "", err
	}
	return cn, SiteFor(n, h.opts.SiteSize), nil
}

func (h *Hub) serveSession(id, site string, conn *websocket.Conn) {
	ctx, cancel := context.WithCancelCause(h.ctx)
	s := &session{
		id:          id,
		site:        site,
		conn:        conn,
		send:        make(chan outbound, h.opts.SendQueue),
		ctx:         ctx,
		cancel:      cancel,
		connectedAt: time.Now(),
		pending:     make(map[uint64]pendingCmd),
	}
	sitePeers, err := h.register(s)
	if err != nil {
		cancel(err)
		_ = conn.Close(websocket.StatusGoingAway, "server shutting down")
		h.m.Connections.WithLabelValues("shutting_down").Inc()
		return
	}
	defer h.wg.Done() // paired with wg.Add in register
	h.c.accepted.Add(1)
	h.m.Connections.WithLabelValues("accepted").Inc()
	h.m.ConnectionsActive.Inc()
	h.log.Debug("ws session open", "client_id", id, "site", site, "site_peers", sitePeers)

	var wg sync.WaitGroup
	wg.Add(3)
	go func() { defer wg.Done(); h.writeLoop(s) }()
	go func() { defer wg.Done(); h.pingLoop(s) }()
	go func() {
		defer wg.Done()
		<-ctx.Done()
		h.closeConn(s, context.Cause(ctx))
	}()

	cancel(h.readLoop(s)) // no-op if something else already ended the session
	wg.Wait()

	cause := context.Cause(ctx)
	h.unregister(s)
	h.m.ConnectionsActive.Dec()
	reason := disconnectReason(cause)
	h.m.Disconnects.WithLabelValues(reason).Inc()
	lifetime := time.Since(s.connectedAt)
	h.m.SessionDuration.Observe(lifetime.Seconds())

	s.pendingMu.Lock()
	abandoned := len(s.pending)
	clear(s.pending)
	s.pendingMu.Unlock()
	if abandoned > 0 {
		h.c.cmdsAbandoned.Add(uint64(abandoned))
		h.m.CommandResults.WithLabelValues("abandoned").Add(float64(abandoned))
	}
	h.log.Debug("ws session closed", "client_id", id, "reason", reason, "cause", cause, "lifetime", lifetime.String())
}

// register installs s, replacing any live session with the same identity (the
// newest connection wins, as with MQTT client takeover), and queues its
// welcome. It returns the number of other devices at s's site.
//
// The welcome is queued under the same write lock that publishes s: the
// command, broadcast and relay paths all find sessions under the read lock, so
// nothing can be queued for s ahead of its welcome.
func (h *Hub) register(s *session) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closing {
		return 0, errShutdown
	}
	h.wg.Add(1) // under mu, so it can never race Close's wg.Wait
	if old, ok := h.sessions[s.id]; ok {
		h.removeLocked(old)
		old.cancel(errReplaced)
		h.c.replaced.Add(1)
	}
	s.idx = len(h.order)
	s.registered = true
	h.order = append(h.order, s)
	h.sessions[s.id] = s
	members := h.sites[s.site]
	if members == nil {
		members = make(map[*session]struct{})
		h.sites[s.site] = members
	}
	members[s] = struct{}{}
	h.m.SiteMembers.WithLabelValues(s.site).Set(float64(len(members)))
	h.send(s, wsproto.Message{
		Type: wsproto.TypeWelcome,
		Welcome: &wsproto.Welcome{
			ClientID:            s.id,
			Site:                s.site,
			SitePeers:           len(members) - 1,
			TelemetryIntervalMS: int(h.opts.TelemetryInterval / time.Millisecond),
		},
	})
	return len(members) - 1, nil
}

func (h *Hub) unregister(s *session) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.removeLocked(s)
}

// removeLocked is idempotent; a replaced session is removed by register and
// again (as a no-op) by its own unregister.
func (h *Hub) removeLocked(s *session) {
	if !s.registered {
		return
	}
	s.registered = false
	// Swap-remove from order, fixing the moved session's index.
	last := len(h.order) - 1
	h.order[s.idx] = h.order[last]
	h.order[s.idx].idx = s.idx
	h.order[last] = nil
	h.order = h.order[:last]
	if h.sessions[s.id] == s {
		delete(h.sessions, s.id)
	}
	if members := h.sites[s.site]; members != nil {
		delete(members, s)
		h.m.SiteMembers.WithLabelValues(s.site).Set(float64(len(members)))
		if len(members) == 0 {
			delete(h.sites, s.site)
		}
	}
}

func (h *Hub) randomSession() *session {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if len(h.order) == 0 {
		return nil
	}
	return h.order[rand.IntN(len(h.order))]
}

func (h *Hub) closeConn(s *session, cause error) {
	switch {
	case errors.Is(cause, errShutdown):
		_ = s.conn.Close(websocket.StatusGoingAway, "server shutting down")
	case errors.Is(cause, errReplaced):
		_ = s.conn.Close(websocket.StatusPolicyViolation, "replaced by a newer session")
	default:
		// Peer already gone, heartbeat failed, or a write failed: no point in a
		// close handshake.
		_ = s.conn.CloseNow()
	}
}

// readLoop reads until the connection ends and returns why. It reads with a
// background context: cancelling a Read's context makes the library drop the
// TCP connection, which would pre-empt the closer's graceful close frame.
func (h *Hub) readLoop(s *session) error {
	for {
		typ, data, err := s.conn.Read(context.Background())
		if err != nil {
			if s.ctx.Err() != nil {
				return context.Cause(s.ctx) // we ended it; keep our cause
			}
			if websocket.CloseStatus(err) != -1 {
				return errPeerClosed
			}
			return fmt.Errorf("%w: %v", errConnectionLost, err)
		}
		h.c.msgsIn.Add(1)
		h.c.bytesIn.Add(uint64(len(data)))
		h.m.Bytes.WithLabelValues("in").Add(float64(len(data)))
		if typ != websocket.MessageText {
			h.m.Messages.WithLabelValues("binary", "in").Inc()
			h.sendError(s, "only text messages are supported")
			continue
		}
		msg, err := wsproto.Decode(data)
		if err != nil {
			h.m.Messages.WithLabelValues("invalid", "in").Inc()
			h.sendError(s, err.Error())
			continue
		}
		h.msgIn[msg.Type].Inc()

		switch msg.Type {
		case wsproto.TypeTelemetry:
			h.onTelemetry(s, msg)
		case wsproto.TypeCommandResult:
			h.onCommandResult(s, msg)
		case wsproto.TypeSiteEvent:
			h.onSiteEvent(s, msg)
		default:
			h.sendError(s, fmt.Sprintf("devices may not send %q", msg.Type))
		}
	}
}

func (h *Hub) writeLoop(s *session) {
	for {
		select {
		case <-s.ctx.Done():
			return
		case out := <-s.send:
			// Background-derived for the same reason as readLoop; the select
			// above is what stops the loop.
			wctx, cancel := context.WithTimeout(context.Background(), h.opts.WriteTimeout)
			err := s.conn.Write(wctx, websocket.MessageText, out.data)
			cancel()
			if err != nil {
				s.cancel(fmt.Errorf("%w: %v", errWriteFailed, err))
				return
			}
			h.c.msgsOut.Add(1)
			h.c.bytesOut.Add(uint64(len(out.data)))
			h.msgOut[out.typ].Inc()
			h.m.Bytes.WithLabelValues("out").Add(float64(len(out.data)))
		}
	}
}

func (h *Hub) pingLoop(s *session) {
	interval := h.opts.PingInterval
	if interval <= 0 {
		return
	}
	// Spread heartbeats: 1000 sessions opened during a 10 s ramp would
	// otherwise ping in lock-step bursts for as long as they live.
	timer := time.NewTimer(rand.N(interval))
	defer timer.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-timer.C:
		}
		pctx, cancel := context.WithTimeout(context.Background(), h.opts.PingTimeout)
		start := time.Now()
		err := s.conn.Ping(pctx)
		cancel()
		if err != nil {
			if s.ctx.Err() == nil {
				s.cancel(fmt.Errorf("%w: %v", errPingTimeout, err))
			}
			return
		}
		h.c.pings.Add(1)
		h.m.PingRTT.Observe(time.Since(start).Seconds())
		timer.Reset(interval)
	}
}

// enqueue never blocks: a device that cannot keep up loses messages (counted)
// rather than stalling the reader, the broadcaster, or its site peers.
func (h *Hub) enqueue(s *session, typ wsproto.Type, data []byte) bool {
	if s.ctx.Err() != nil {
		return false
	}
	select {
	case s.send <- outbound{typ: typ, data: data}:
		return true
	default:
		h.c.sendDrops.Add(1)
		h.m.SendDrops.WithLabelValues(string(typ)).Inc()
		return false
	}
}

func (h *Hub) send(s *session, msg wsproto.Message) bool {
	data, err := wsproto.Encode(msg)
	if err != nil {
		h.log.Error("ws encode failed", "type", msg.Type, "error", err)
		return false
	}
	return h.enqueue(s, msg.Type, data)
}

func (h *Hub) sendError(s *session, text string) {
	h.send(s, wsproto.Message{Type: wsproto.TypeError, Text: text})
}

// ---------------------------------------------------------------------------
// Device -> server messages

func (h *Hub) onTelemetry(s *session, msg wsproto.Message) {
	h.c.telemetry.Add(1)

	// Devices number readings across reconnects, so a jump in the sequence
	// means readings that left the device but never arrived here.
	h.seqMu.Lock()
	last := h.lastSeq[s.id]
	if msg.ID == 1 {
		last = 0 // the fleet process restarted and numbers from 1 again
	}
	if msg.ID > last {
		h.lastSeq[s.id] = msg.ID
	}
	h.seqMu.Unlock()
	if last != 0 && msg.ID > last+1 {
		gap := msg.ID - last - 1
		h.c.gaps.Add(gap)
		h.m.TelemetryGaps.Add(float64(gap))
	}

	h.send(s, wsproto.Message{Type: wsproto.TypeAck, ID: msg.ID, SentAt: msg.SentAt})
}

func (h *Hub) onCommandResult(s *session, msg wsproto.Message) {
	s.pendingMu.Lock()
	p, ok := s.pending[msg.ID]
	delete(s.pending, msg.ID)
	s.pendingMu.Unlock()
	if !ok {
		// Already timed out, or never ours.
		h.m.CommandResults.WithLabelValues("unknown").Inc()
		return
	}
	h.m.CommandRTT.Observe(time.Since(p.sentAt).Seconds())
	if msg.Result.OK {
		h.c.cmdsOK.Add(1)
		h.m.CommandResults.WithLabelValues("ok").Inc()
	} else {
		h.c.cmdsErr.Add(1)
		h.m.CommandResults.WithLabelValues("error").Inc()
	}
}

func (h *Hub) onSiteEvent(s *session, msg wsproto.Message) {
	h.c.siteEventsIn.Add(1)
	// From and Site are stamped from the authenticated session, not copied
	// from the device's message: a device cannot speak for another.
	data, err := wsproto.Encode(wsproto.Message{
		Type:   wsproto.TypeSiteEvent,
		ID:     msg.ID,
		From:   s.id,
		Site:   s.site,
		SentAt: msg.SentAt,
		Event:  msg.Event,
	})
	if err != nil {
		h.log.Error("ws encode failed", "type", wsproto.TypeSiteEvent, "error", err)
		return
	}
	var relayed uint64
	h.mu.RLock()
	for peer := range h.sites[s.site] {
		if peer != s && h.enqueue(peer, wsproto.TypeSiteEvent, data) {
			relayed++
		}
	}
	h.mu.RUnlock()
	h.c.siteRelays.Add(relayed)
}

// ---------------------------------------------------------------------------
// Hub-wide loops

// CommandWeight is one entry of a command mix: Name is picked with
// probability Weight / (sum of all weights).
type CommandWeight struct {
	Name   wsproto.CommandName
	Weight int
}

// DefaultCommandMix is what the server asks for by default. Reboots are
// deliberately rare: each takes a device offline for 1-3 s, so at the default
// 20 commands/s a 1% share reboots one device every ~5 s — steady churn that
// still lets the whole fleet be connected at once.
var DefaultCommandMix = []CommandWeight{
	{wsproto.CommandReadSensor, 50},
	{wsproto.CommandLocate, 25},
	{wsproto.CommandSetInterval, 24},
	{wsproto.CommandReboot, 1},
}

// ParseCommandMix parses "read_sensor=50,locate=25,set_interval=24,reboot=1".
// Omitted commands get weight 0; at least one weight must be positive.
func ParseCommandMix(s string) ([]CommandWeight, error) {
	var mix []CommandWeight
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, weight, ok := strings.Cut(part, "=")
		if !ok {
			return nil, fmt.Errorf("wsserver: command mix entry %q: want name=weight", part)
		}
		cmd := wsproto.CommandName(strings.TrimSpace(name))
		if !slices.Contains(wsproto.Commands, cmd) {
			return nil, fmt.Errorf("wsserver: unknown command %q (want one of %v)", cmd, wsproto.Commands)
		}
		w, err := strconv.Atoi(strings.TrimSpace(weight))
		if err != nil || w < 0 {
			return nil, fmt.Errorf("wsserver: command mix weight %q must be a non-negative integer", weight)
		}
		mix = append(mix, CommandWeight{Name: cmd, Weight: w})
	}
	if mixTotal(mix) <= 0 {
		return nil, fmt.Errorf("wsserver: command mix %q has no positive weight", s)
	}
	return mix, nil
}

func mixTotal(mix []CommandWeight) int {
	total := 0
	for _, c := range mix {
		total += max(c.Weight, 0)
	}
	return total
}

func (h *Hub) pickCommand() wsproto.Command {
	roll := rand.IntN(mixTotal(h.opts.CommandMix))
	name := h.opts.CommandMix[len(h.opts.CommandMix)-1].Name
	for _, c := range h.opts.CommandMix {
		if roll < c.Weight {
			name = c.Name
			break
		}
		roll -= max(c.Weight, 0)
	}
	cmd := wsproto.Command{Name: name}
	if name == wsproto.CommandSetInterval {
		// Half, same, or double the base cadence.
		factors := []float64{0.5, 1, 2}
		d := time.Duration(float64(h.opts.TelemetryInterval) * factors[rand.IntN(len(factors))])
		cmd.IntervalMS = max(1, int(d/time.Millisecond))
	}
	return cmd
}

func (h *Hub) commandLoop(ctx context.Context) {
	if h.opts.CommandRate <= 0 {
		return
	}
	ticker := time.NewTicker(time.Duration(float64(time.Second) / h.opts.CommandRate))
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		s := h.randomSession()
		if s == nil {
			continue
		}
		cmd := h.pickCommand()
		id := h.nextCmdID.Add(1)
		data, err := wsproto.Encode(wsproto.Message{
			Type:    wsproto.TypeCommand,
			ID:      id,
			SentAt:  time.Now().UnixNano(),
			Command: &cmd,
		})
		if err != nil {
			h.log.Error("ws encode failed", "type", wsproto.TypeCommand, "error", err)
			continue
		}
		// Record before enqueueing: a fast device could answer before we'd
		// otherwise get to it.
		s.pendingMu.Lock()
		s.pending[id] = pendingCmd{name: cmd.Name, sentAt: time.Now()}
		s.pendingMu.Unlock()
		if !h.enqueue(s, wsproto.TypeCommand, data) {
			s.pendingMu.Lock()
			delete(s.pending, id)
			s.pendingMu.Unlock()
			h.m.CommandResults.WithLabelValues("dropped").Inc()
			continue
		}
		h.c.cmdsSent.Add(1)
	}
}

func (h *Hub) broadcastLoop(ctx context.Context) {
	if h.opts.BroadcastInterval <= 0 {
		return
	}
	ticker := time.NewTicker(h.opts.BroadcastInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		id := h.nextBcastID.Add(1)
		data, err := wsproto.Encode(wsproto.Message{
			Type:   wsproto.TypeBroadcast,
			ID:     id,
			SentAt: time.Now().UnixNano(),
			Text:   fmt.Sprintf("fleet notice #%d: firmware 1.%d.0 rollout window is open", id, id),
		})
		if err != nil {
			h.log.Error("ws encode failed", "type", wsproto.TypeBroadcast, "error", err)
			continue
		}
		// One encoded payload, shared by every session's queue: the []byte is
		// never mutated after this point, so sharing it is safe.
		start := time.Now()
		var delivered uint64
		h.mu.RLock()
		for _, s := range h.order {
			if h.enqueue(s, wsproto.TypeBroadcast, data) {
				delivered++
			}
		}
		h.mu.RUnlock()
		h.m.BroadcastFanout.Observe(time.Since(start).Seconds())
		h.c.broadcasts.Add(1)
		h.c.broadcastDeliveries.Add(delivered)
	}
}

func (h *Hub) sweepLoop(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		h.mu.RLock()
		live := slices.Clone(h.order)
		h.mu.RUnlock()
		now := time.Now()
		var expired int
		for _, s := range live {
			s.pendingMu.Lock()
			for id, p := range s.pending {
				if now.Sub(p.sentAt) > h.opts.CommandTimeout {
					delete(s.pending, id)
					expired++
				}
			}
			s.pendingMu.Unlock()
		}
		if expired > 0 {
			h.c.cmdsTimeout.Add(uint64(expired))
			h.m.CommandResults.WithLabelValues("timeout").Add(float64(expired))
		}
	}
}

func (h *Hub) summaryLoop(ctx context.Context) {
	if h.opts.SummaryEvery <= 0 {
		return
	}
	ticker := time.NewTicker(h.opts.SummaryEvery)
	defer ticker.Stop()
	prev, prevAt := h.Stats(), time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		cur, now := h.Stats(), time.Now()
		secs := now.Sub(prevAt).Seconds()
		h.log.Info("ws server summary",
			"active", cur.Active,
			"accepted", cur.Accepted,
			"msgs_in_per_s", rate(cur.MessagesIn-prev.MessagesIn, secs),
			"msgs_out_per_s", rate(cur.MessagesOut-prev.MessagesOut, secs),
			"telemetry_gaps", cur.TelemetryGaps,
			"commands_ok", cur.CommandsOK,
			"commands_timed_out", cur.CommandsTimedOut,
			"site_relays", cur.SiteRelays,
			"broadcasts", cur.Broadcasts,
			"send_drops", cur.SendDrops,
			"replaced", cur.Replaced,
			"tls_failures", cur.TLSFailures,
		)
		prev, prevAt = cur, now
	}
}

func rate(n uint64, secs float64) float64 {
	if secs <= 0 {
		return 0
	}
	return float64(int(float64(n)/secs*10)) / 10
}

// handshakeErrorLog adapts http.Server.ErrorLog to slog and counts TLS
// handshake rejections.
type handshakeErrorLog struct{ h *Hub }

var _ io.Writer = handshakeErrorLog{}

func (w handshakeErrorLog) Write(p []byte) (int, error) {
	line := strings.TrimSpace(string(p))
	if strings.Contains(line, "TLS handshake error") {
		w.h.c.tlsFailures.Add(1)
		w.h.m.TLSHandshakeFailures.Inc()
		w.h.log.Warn("ws tls handshake rejected", "detail", line)
		return len(p), nil
	}
	w.h.log.Warn("ws http server", "detail", line)
	return len(p), nil
}
