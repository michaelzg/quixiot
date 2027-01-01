package proxy

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"quixiot/internal/impair"
	"quixiot/internal/metrics"
)

const (
	ReadBufferSize = 8 * 1024 * 1024
	defaultIdleTTL = 5 * time.Minute
	sweepInterval  = time.Minute
	maxPacketSize  = 64 * 1024
	queueDepth     = 256

	// pooledBufSize covers a full-size QUIC packet on a 1500-byte MTU path
	// with headroom; larger datagrams fall back to an exact allocation.
	pooledBufSize   = 2048
	bufFreeListSize = 1024
)

var errSessionQueueFull = errors.New("proxy: session ingress queue full")

type Options struct {
	ListenConn   *net.UDPConn
	UpstreamAddr *net.UDPAddr
	Logger       *slog.Logger
	IdleTimeout  time.Duration
	DialUDP      func(network string, laddr, raddr *net.UDPAddr) (*net.UDPConn, error)
	Profile      impair.Profile
	Metrics      *metrics.ProxyMetrics
}

type Proxy struct {
	listenConn   *net.UDPConn
	upstreamAddr *net.UDPAddr
	logger       *slog.Logger
	idleTimeout  time.Duration
	dialUDP      func(network string, laddr, raddr *net.UDPAddr) (*net.UDPConn, error)
	profile      impair.Profile
	metrics      *metrics.ProxyMetrics

	// Metric children resolved once; WithLabelValues on every packet costs a
	// label hash plus a lock inside the vec.
	toServerStats directionStats
	toClientStats directionStats

	// bufs is a free list of packet buffers for the impaired path. A buffered
	// channel is used instead of sync.Pool because putting a []byte into a
	// sync.Pool allocates its slice header.
	bufs chan []byte

	sessionsMu sync.Mutex
	sessions   map[netip.AddrPort]*session

	closeOnce sync.Once
	closed    chan struct{}
}

type directionStats struct {
	packets prometheus.Counter
	bytes   prometheus.Counter
}

func newDirectionStats(m *metrics.ProxyMetrics, direction string) directionStats {
	if m == nil {
		return directionStats{}
	}
	return directionStats{
		packets: m.Packets.WithLabelValues(direction),
		bytes:   m.Bytes.WithLabelValues(direction),
	}
}

func (d directionStats) observe(n int) {
	if d.packets == nil {
		return
	}
	d.packets.Inc()
	d.bytes.Add(float64(n))
}

type packet struct {
	data []byte
}

type session struct {
	owner        *Proxy
	key          netip.AddrPort
	clientAddr   netip.AddrPort
	listenConn   *net.UDPConn
	upstreamAddr *net.UDPAddr
	upstreamConn *net.UDPConn
	logger       *slog.Logger

	toServer chan packet
	toClient chan packet

	toServerPipeline *impair.Pipeline
	toClientPipeline *impair.Pipeline

	// directTo* are set for unimpaired directions: the reading goroutine
	// writes each datagram itself instead of queueing it for an apply loop.
	directToServer bool
	directToClient bool

	lastSeen  atomic.Int64
	closeOnce sync.Once
	done      chan struct{}
	onClose   func()
}

func New(opts Options) (*Proxy, error) {
	if opts.ListenConn == nil {
		return nil, fmt.Errorf("proxy: listen conn is required")
	}
	if opts.UpstreamAddr == nil {
		return nil, fmt.Errorf("proxy: upstream addr is required")
	}

	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	idleTimeout := opts.IdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = defaultIdleTTL
	}
	profile, err := impair.NormalizeProfile(opts.Profile)
	if err != nil {
		return nil, err
	}

	if err := opts.ListenConn.SetReadBuffer(ReadBufferSize); err != nil {
		return nil, fmt.Errorf("proxy: set listen read buffer: %w", err)
	}

	return &Proxy{
		listenConn:    opts.ListenConn,
		upstreamAddr:  opts.UpstreamAddr,
		logger:        log,
		idleTimeout:   idleTimeout,
		dialUDP:       pickDialUDP(opts.DialUDP),
		profile:       profile,
		metrics:       opts.Metrics,
		toServerStats: newDirectionStats(opts.Metrics, "to_server"),
		toClientStats: newDirectionStats(opts.Metrics, "to_client"),
		bufs:          make(chan []byte, bufFreeListSize),
		sessions:      make(map[netip.AddrPort]*session),
		closed:        make(chan struct{}),
	}, nil
}

func (p *Proxy) Addr() net.Addr {
	return p.listenConn.LocalAddr()
}

func (p *Proxy) Serve(ctx context.Context) error {
	go func() {
		<-ctx.Done()
		_ = p.Close()
	}()
	go p.sweepLoop(ctx)

	buf := make([]byte, maxPacketSize)
	for {
		// ReadFromUDPAddrPort returns the source as a value; ReadFromUDP
		// heap-allocates a *net.UDPAddr for every datagram.
		n, clientAddr, err := p.listenConn.ReadFromUDPAddrPort(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) || ctx.Err() != nil || p.isClosed() {
				return nil
			}
			return fmt.Errorf("proxy: read client packet: %w", err)
		}

		key := clientKey(clientAddr)
		sess, err := p.getOrCreateSession(key, clientAddr)
		if err != nil {
			p.logger.Warn("drop client packet: failed to create proxy session",
				"client", key.String(),
				"upstream", p.upstreamAddr.String(),
				"error", err,
			)
			continue
		}
		p.toServerStats.observe(n)
		if sess.directToServer {
			// Unimpaired: write upstream from this goroutine. No copy, no
			// channel hop, no wakeup of a second goroutine.
			sess.touch()
			sess.writeUpstream(buf[:n])
			continue
		}
		if err := sess.enqueueIncoming(p.copyPacket(buf[:n])); err != nil {
			if p.isClosed() {
				return nil
			}
			if errors.Is(err, errSessionQueueFull) {
				if p.metrics != nil {
					p.metrics.QueueFull.WithLabelValues("to_server").Inc()
				}
				p.logger.Warn("drop client packet for overloaded session", "client", key.String(), "error", err)
				continue
			}
			p.logger.Warn("drop client packet for closed session", "client", key.String(), "error", err)
		}
	}
}

func (p *Proxy) Close() error {
	var closeErr error
	p.closeOnce.Do(func() {
		close(p.closed)

		p.sessionsMu.Lock()
		sessions := make([]*session, 0, len(p.sessions))
		for key, sess := range p.sessions {
			delete(p.sessions, key)
			sessions = append(sessions, sess)
		}
		p.sessionsMu.Unlock()

		for _, sess := range sessions {
			if err := sess.close(); err != nil && closeErr == nil {
				closeErr = err
			}
		}
		if err := p.listenConn.Close(); err != nil && closeErr == nil && !errors.Is(err, net.ErrClosed) {
			closeErr = err
		}
	})
	return closeErr
}

func (p *Proxy) getOrCreateSession(key netip.AddrPort, clientAddr netip.AddrPort) (*session, error) {
	p.sessionsMu.Lock()
	if sess, ok := p.sessions[key]; ok {
		p.sessionsMu.Unlock()
		return sess, nil
	}
	p.sessionsMu.Unlock()

	upstreamConn, err := p.dialUDP("udp", nil, p.upstreamAddr)
	if err != nil {
		return nil, fmt.Errorf("proxy: dial upstream for %s: %w", key, err)
	}
	if err := upstreamConn.SetReadBuffer(ReadBufferSize); err != nil {
		_ = upstreamConn.Close()
		return nil, fmt.Errorf("proxy: set upstream read buffer: %w", err)
	}
	toServerPipeline, err := impair.NewPipelineWithHooks(p.profile.ToServer, sessionSeed(p.profile.Seed, key, "to-server"), p.pipelineHooks("to_server"))
	if err != nil {
		_ = upstreamConn.Close()
		return nil, err
	}
	toClientPipeline, err := impair.NewPipelineWithHooks(p.profile.ToClient, sessionSeed(p.profile.Seed, key, "to-client"), p.pipelineHooks("to_client"))
	if err != nil {
		_ = upstreamConn.Close()
		return nil, err
	}

	sess := &session{
		owner:            p,
		key:              key,
		clientAddr:       clientAddr,
		listenConn:       p.listenConn,
		upstreamAddr:     p.upstreamAddr,
		upstreamConn:     upstreamConn,
		logger:           p.logger.With("client", key.String(), "upstream", p.upstreamAddr.String()),
		toServer:         make(chan packet, queueDepth),
		toClient:         make(chan packet, queueDepth),
		toServerPipeline: toServerPipeline,
		toClientPipeline: toClientPipeline,
		directToServer:   toServerPipeline.Passthrough(),
		directToClient:   toClientPipeline.Passthrough(),
		done:             make(chan struct{}),
	}
	if p.metrics != nil {
		p.metrics.SessionsActive.Inc()
		p.metrics.SessionsTotal.Inc()
		sess.onClose = func() {
			p.metrics.SessionsActive.Dec()
		}
	}
	sess.touch()

	p.sessionsMu.Lock()
	if existing, ok := p.sessions[key]; ok {
		p.sessionsMu.Unlock()
		_ = sess.close()
		return existing, nil
	}
	p.sessions[key] = sess
	p.sessionsMu.Unlock()

	if !sess.directToServer {
		go sess.toServerLoop()
	}
	go sess.returnReadLoop()
	if !sess.directToClient {
		go sess.toClientLoop()
	}

	p.logger.Info("opened proxy session", "client", key.String(), "upstream", p.upstreamAddr.String())
	return sess, nil
}

func (p *Proxy) sweepLoop(ctx context.Context) {
	ticker := time.NewTicker(sweepInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-p.closed:
			return
		case <-ticker.C:
			var idle []*session

			p.sessionsMu.Lock()
			for key, sess := range p.sessions {
				if sess.idleFor() > p.idleTimeout {
					delete(p.sessions, key)
					idle = append(idle, sess)
				}
			}
			p.sessionsMu.Unlock()

			for _, sess := range idle {
				p.logger.Info("evict idle proxy session", "client", sess.key.String(), "idle_for", sess.idleFor().String())
				_ = sess.close()
			}
		}
	}
}

func (p *Proxy) isClosed() bool {
	select {
	case <-p.closed:
		return true
	default:
		return false
	}
}

func (s *session) toServerLoop() {
	s.applyLoop(s.toServer, s.toServerPipeline, func(data []byte) error {
		_, err := s.upstreamConn.Write(data)
		return err
	}, "write to upstream failed")
}

// writeUpstream sends one datagram to the server, tearing the session down
// on failure.
func (s *session) writeUpstream(data []byte) bool {
	if _, err := s.upstreamConn.Write(data); err != nil {
		if !errors.Is(err, net.ErrClosed) {
			s.logger.Warn("write to upstream failed", "error", err)
		}
		_ = s.owner.removeSession(s.key, s)
		return false
	}
	return true
}

// writeClient sends one datagram back to the client, tearing the session
// down on failure.
func (s *session) writeClient(data []byte) bool {
	if _, err := s.listenConn.WriteToUDPAddrPort(data, s.clientAddr); err != nil {
		if !errors.Is(err, net.ErrClosed) {
			s.logger.Warn("write to client failed", "error", err)
		}
		_ = s.owner.removeSession(s.key, s)
		return false
	}
	return true
}

func (s *session) returnReadLoop() {
	buf := make([]byte, maxPacketSize)
	for {
		n, err := s.upstreamConn.Read(buf)
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				s.logger.Warn("read from upstream failed", "error", err)
			}
			_ = s.owner.removeSession(s.key, s)
			return
		}

		s.touch()
		s.owner.toClientStats.observe(n)
		if s.directToClient {
			if !s.writeClient(buf[:n]) {
				return
			}
			continue
		}
		select {
		case <-s.done:
			return
		case s.toClient <- packet{data: s.owner.copyPacket(buf[:n])}:
		}
	}
}

func (s *session) toClientLoop() {
	s.applyLoop(s.toClient, s.toClientPipeline, func(data []byte) error {
		_, err := s.listenConn.WriteToUDPAddrPort(data, s.clientAddr)
		return err
	}, "write to client failed")
}

func (s *session) applyLoop(input <-chan packet, pipeline *impair.Pipeline, write func([]byte) error, logMessage string) {
	// Go 1.23+ timers never deliver stale values after Stop/Reset, so no
	// channel draining is needed. The timer is only re-armed when the
	// pipeline's next wake time actually changes, and the clock is read once
	// per wake-up rather than once per step.
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()

	var (
		ready [][]byte
		armed time.Time
		isSet bool
		now   = time.Now()
	)
	for {
		if !s.flushReady(pipeline, &ready, now, write, logMessage) {
			return
		}
		next, ok := pipeline.NextWake()
		switch {
		case !ok:
			if isSet {
				timer.Stop()
				isSet = false
			}
		case !isSet || !next.Equal(armed):
			timer.Reset(max(next.Sub(now), 0))
			armed, isSet = next, true
		}
		var timerCh <-chan time.Time
		if isSet {
			timerCh = timer.C
		}

		select {
		case <-s.done:
			now = time.Now()
			pipeline.Flush(now)
			_ = s.flushReady(pipeline, &ready, now, write, logMessage)
			return
		case pkt := <-input:
			now = time.Now()
			pipeline.Enqueue(now, pkt.data)
		case <-timerCh:
			isSet = false
			now = time.Now()
		}
	}
}

func (s *session) flushReady(pipeline *impair.Pipeline, ready *[][]byte, now time.Time, write func([]byte) error, logMessage string) bool {
	*ready = pipeline.AppendReady((*ready)[:0], now)
	for i, data := range *ready {
		if err := write(data); err != nil {
			if !errors.Is(err, net.ErrClosed) {
				s.logger.Warn(logMessage, "error", err)
			}
			_ = s.owner.removeSession(s.key, s)
			return false
		}
		s.touch()
		s.owner.recyclePacket(data)
		(*ready)[i] = nil
	}
	return true
}

// enqueueIncoming hands a client packet straight to the session's to-server
// impairment loop. (It used to pass through a separate accept goroutine whose
// only job was touch(); that cost an extra channel hop and goroutine wakeup
// per packet.)
func (s *session) enqueueIncoming(pkt []byte) error {
	select {
	case <-s.done:
		return os.ErrClosed
	case s.toServer <- packet{data: pkt}:
		s.touch()
		return nil
	default:
		return errSessionQueueFull
	}
}

func (s *session) close() error {
	var closeErr error
	s.closeOnce.Do(func() {
		close(s.done)
		if s.onClose != nil {
			s.onClose()
		}
		if err := s.upstreamConn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			closeErr = err
		}
	})
	return closeErr
}

func (p *Proxy) removeSession(key netip.AddrPort, sess *session) error {
	p.sessionsMu.Lock()
	if current, ok := p.sessions[key]; ok && current == sess {
		delete(p.sessions, key)
	}
	p.sessionsMu.Unlock()
	return sess.close()
}

func (s *session) touch() {
	s.lastSeen.Store(time.Now().UnixNano())
}

func (s *session) idleFor() time.Duration {
	last := time.Unix(0, s.lastSeen.Load())
	return time.Since(last)
}

// clientKey normalizes a client address for the session table so that an
// IPv4 client seen through a dual-stack socket (::ffff:a.b.c.d) and the same
// client seen as plain IPv4 share one session. Zones are preserved.
func clientKey(addr netip.AddrPort) netip.AddrPort {
	return netip.AddrPortFrom(addr.Addr().Unmap(), addr.Port())
}

// copyPacket copies a datagram out of a read buffer, reusing a recycled
// buffer when one is available.
func (p *Proxy) copyPacket(src []byte) []byte {
	if len(src) <= pooledBufSize {
		select {
		case buf := <-p.bufs:
			return append(buf[:0], src...)
		default:
			buf := make([]byte, len(src), pooledBufSize)
			copy(buf, src)
			return buf
		}
	}
	dst := make([]byte, len(src))
	copy(dst, src)
	return dst
}

// recyclePacket returns a written packet's buffer to the free list.
func (p *Proxy) recyclePacket(buf []byte) {
	if cap(buf) != pooledBufSize {
		return
	}
	select {
	case p.bufs <- buf:
	default:
	}
}

func pickDialUDP(fn func(network string, laddr, raddr *net.UDPAddr) (*net.UDPConn, error)) func(network string, laddr, raddr *net.UDPAddr) (*net.UDPConn, error) {
	if fn != nil {
		return fn
	}
	return net.DialUDP
}

// sessionSeed derives a per-session, per-direction RNG seed: FNV-1a over
// key.String(), a zero byte and direction, XORed with the profile seed. The
// key is formatted into a stack buffer so no string is allocated.
func sessionSeed(base int64, key netip.AddrPort, direction string) int64 {
	var buf [64]byte // longest form: [ipv6%zone]:65535; AppendTo grows if needed
	hasher := fnv.New64a()
	_, _ = hasher.Write(key.AppendTo(buf[:0]))
	_, _ = hasher.Write([]byte{0})
	_, _ = hasher.Write([]byte(direction))
	return int64(hasher.Sum64() ^ uint64(base))
}

func (p *Proxy) pipelineHooks(direction string) impair.Hooks {
	if p.metrics == nil {
		return impair.Hooks{}
	}
	// Resolve the labelled children once per session rather than on every
	// impaired packet.
	drops := p.metrics.Drops.WithLabelValues(direction)
	duplicates := p.metrics.Duplicates.WithLabelValues(direction)
	reorders := p.metrics.Reorders.WithLabelValues(direction)
	delay := p.metrics.EnforcedDelay.WithLabelValues(direction)
	return impair.Hooks{
		OnDrop:      drops.Inc,
		OnDuplicate: duplicates.Inc,
		OnReorder:   reorders.Inc,
		OnDelay: func(d time.Duration) {
			if d > 0 {
				delay.Observe(d.Seconds())
			}
		},
	}
}
