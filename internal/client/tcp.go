package client

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	"quixiot/internal/metrics"
	"quixiot/internal/tcpinfo"
)

// Connection roles, the conn label of per-connection metrics. QUIC and h2
// carry every workload on one shared connection; h1 opens one per workload.
const (
	connShared = "shared"
	connPoll   = "poll"
	connUpload = "upload"
	connPubSub = "pubsub"
)

const (
	tcpDialTimeout     = 30 * time.Second
	tcpKeepAlive       = defaultKeepAlivePeriod
	tcpInfoInterval    = time.Second
	tcpIdleConnTimeout = defaultMaxIdleTimeout
)

// tcpClients holds the HTTP clients of the h2 and h1 transports.
//
// h2: one http.Transport allowed a single connection, so polls, uploads and
// the pubsub stream are all HTTP/2 streams on one TCP connection. A lost
// segment of any of them holds up the bytes behind it for all of them.
//
// h1: three HTTP/1.1-only transports, each allowed one keep-alive
// connection: polls, uploads, and the pubsub WebSocket. Nothing blocks
// across workloads, at the cost of three handshakes and three congestion
// windows per device.
type tcpClients struct {
	c          *Client
	transports map[string]*http.Transport
	clients    map[string]*http.Client

	mu     sync.Mutex
	dialed map[string]bool
	open   map[*trackedConn]struct{}
	closed bool
}

func newTCPClients(c *Client) *tcpClients {
	t := &tcpClients{
		c:          c,
		transports: make(map[string]*http.Transport),
		clients:    make(map[string]*http.Client),
		dialed:     make(map[string]bool),
		open:       make(map[*trackedConn]struct{}),
	}
	if c.transport == metrics.TransportH2 {
		tr := t.newTransport(connShared, true)
		client := &http.Client{Transport: tr}
		t.transports[connShared] = tr
		for _, role := range []string{connPoll, connUpload, connPubSub} {
			t.clients[role] = client
		}
		return t
	}
	for _, role := range []string{connPoll, connUpload, connPubSub} {
		tr := t.newTransport(role, false)
		t.transports[role] = tr
		t.clients[role] = &http.Client{Transport: tr}
	}
	return t
}

func (t *tcpClients) forRole(role string) *http.Client { return t.clients[role] }

// close drops every connection, busy ones included, which ends whatever is
// still running on them. Closing only idle connections would leave a request
// or a pubsub stream waiting for a network that may be gone.
func (t *tcpClients) close() {
	t.mu.Lock()
	t.closed = true
	open := t.open
	t.open = nil
	t.mu.Unlock()
	for conn := range open {
		_ = conn.Close()
	}
}

// track remembers an open connection for close, or refuses it if the client
// has been closed meanwhile.
func (t *tcpClients) track(conn *trackedConn) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return false
	}
	t.open[conn] = struct{}{}
	return true
}

func (t *tcpClients) untrack(conn *trackedConn) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.open, conn)
}

func (t *tcpClients) newTransport(conn string, h2 bool) *http.Transport {
	tr := &http.Transport{
		DialTLSContext:      t.dialer(conn, h2),
		MaxConnsPerHost:     1, // the whole point: one connection per role
		MaxIdleConnsPerHost: 1,
		IdleConnTimeout:     tcpIdleConnTimeout,
		ForceAttemptHTTP2:   h2,
	}
	if h2 {
		tr.Protocols = new(http.Protocols)
		tr.Protocols.SetHTTP2(true)
		tr.HTTP2 = &http.HTTP2Config{
			// Wait for a free stream rather than open a second connection.
			StrictMaxConcurrentRequests: true,
			// Ping an idle connection as often as QUIC sends keepalives, and
			// give up after as long a silence as QUIC's idle timeout.
			SendPingTimeout: tcpKeepAlive,
			PingTimeout:     tcpIdleConnTimeout - tcpKeepAlive,
			// The same receive windows as the QUIC client.
			MaxReceiveBufferPerStream:     defaultMaxStreamReceiveWindow,
			MaxReceiveBufferPerConnection: defaultMaxConnReceiveWindow,
		}
	} else {
		tr.Protocols = new(http.Protocols)
		tr.Protocols.SetHTTP1(true)
	}
	return tr
}

// dialer opens one TCP connection and runs the TLS 1.3 handshake on it,
// timing both together (the counterpart of the QUIC handshake), and samples
// the connection's TCP_INFO until it closes.
func (t *tcpClients) dialer(conn string, h2 bool) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		cfg, err := t.c.sharedTLSConfig()
		if err != nil {
			return nil, err
		}
		if h2 {
			cfg.NextProtos = []string{"h2"}
		} else {
			cfg.NextProtos = []string{"http/1.1"}
		}
		start := time.Now()
		d := net.Dialer{Timeout: tcpDialTimeout, KeepAlive: tcpKeepAlive}
		raw, err := d.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		tracked := &trackedConn{Conn: raw}
		tracked.untrack = func() { t.untrack(tracked) }
		if !t.track(tracked) {
			_ = raw.Close()
			return nil, errClientClosed
		}
		tc := tls.Client(tracked, cfg)
		if err := tc.HandshakeContext(ctx); err != nil {
			_ = tracked.Close()
			return nil, fmt.Errorf("client: TLS handshake with %s: %w", addr, err)
		}
		if got := tc.ConnectionState().NegotiatedProtocol; got != cfg.NextProtos[0] {
			_ = tc.Close()
			return nil, fmt.Errorf("client: server picked ALPN %q, want %q", got, cfg.NextProtos[0])
		}
		t.connected(conn, tracked, time.Since(start))
		// net/http needs the *tls.Conn itself to switch to HTTP/2.
		return tc, nil
	}
}

func (t *tcpClients) connected(conn string, tracked *trackedConn, handshake time.Duration) {
	t.mu.Lock()
	again := t.dialed[conn]
	t.dialed[conn] = true
	t.mu.Unlock()

	m := t.c.metrics
	if m == nil {
		return
	}
	if again {
		m.Reconnects.Inc()
	}
	m.HandshakeDuration.WithLabelValues(conn).Observe(handshake.Seconds())
	gauge := m.Connections.WithLabelValues(conn)
	gauge.Inc()

	rtt := m.RTT.WithLabelValues(conn)
	retrans := m.TCPRetransmits.WithLabelValues(conn)
	segs := m.TCPSegmentsOut.WithLabelValues(conn)
	inflight := m.TCPBytesInFlight.WithLabelValues(conn)
	cwnd := m.TCPCwnd.WithLabelValues(conn)
	notSent := m.TCPNotSent.WithLabelValues(conn)
	sampler := tcpinfo.NewSampler(tracked, func(prev, cur tcpinfo.Info) {
		if cur.RTT > 0 {
			rtt.Observe(cur.RTT.Seconds())
		}
		retrans.Add(float64(cur.TotalRetrans - prev.TotalRetrans))
		segs.Add(float64(cur.SegsOut - prev.SegsOut))
		inflight.Observe(float64(cur.BytesInFlight))
		cwnd.Observe(float64(cur.Cwnd))
		notSent.Observe(float64(cur.NotSent))
	})
	ctx, cancel := context.WithCancel(context.Background())
	go sampler.Watch(ctx, tcpInfoInterval)
	tracked.setOnClose(func() {
		cancel()
		sampler.Sample() // the last second, before the socket goes
		gauge.Dec()
	})
}

// trackedConn is the TCP connection under TLS, so closing the TLS
// connection (or a hijacked WebSocket) is seen here.
type trackedConn struct {
	net.Conn
	once    sync.Once
	untrack func()

	mu      sync.Mutex
	closed  bool
	onClose func()
}

// setOnClose registers f to run before the connection closes, at once if it
// already has.
func (c *trackedConn) setOnClose(f func()) {
	c.mu.Lock()
	closed := c.closed
	c.onClose = f
	c.mu.Unlock()
	if closed {
		f()
	}
}

func (c *trackedConn) Close() error {
	c.once.Do(func() {
		c.mu.Lock()
		c.closed = true
		onClose := c.onClose
		c.mu.Unlock()
		if onClose != nil {
			onClose()
		}
		c.untrack()
	})
	return c.Conn.Close()
}

// NetConn lets tcpinfo reach the TCP socket underneath.
func (c *trackedConn) NetConn() net.Conn { return c.Conn }
