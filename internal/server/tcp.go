package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"quixiot/internal/metrics"
	"quixiot/internal/pubsubconn"
	"quixiot/internal/tcpinfo"
)

// TCPOptions configures a server for the h2 and h1 transports: the same
// polls, uploads and pubsub as the QUIC server, over TLS 1.3 on TCP.
type TCPOptions struct {
	Listener net.Listener
	// TLSConfig supplies the certificate. Its ALPN list is replaced to match
	// Transport, so a device can only get the protocol under test.
	TLSConfig *tls.Config
	// Transport is "h2" (one connection per device carries everything) or
	// "h1" (HTTP/1.1, with pubsub on a WebSocket).
	Transport      string
	Logger         *slog.Logger
	Version        string
	StartedAt      time.Time
	UploadDir      string
	UploadMaxBytes int64
	Metrics        *metrics.ServerMetrics
}

// TCPServer serves the QuixIoT endpoints over HTTP/2 or HTTP/1.1.
type TCPServer struct {
	*app
	ln        net.Listener
	http      *http.Server
	closeOnce sync.Once
}

// tcpInfoInterval is how often each accepted connection's TCP_INFO is read.
const tcpInfoInterval = time.Second

func NewTCP(opts TCPOptions) (*TCPServer, error) {
	if opts.Listener == nil {
		return nil, fmt.Errorf("server: listener is required")
	}
	if opts.TLSConfig == nil {
		return nil, fmt.Errorf("server: TLS config is required")
	}
	tlsConf := opts.TLSConfig.Clone()
	protocols := new(http.Protocols)
	switch opts.Transport {
	case metrics.TransportH2:
		tlsConf.NextProtos = []string{"h2"}
		protocols.SetHTTP2(true)
	case metrics.TransportH1:
		tlsConf.NextProtos = []string{"http/1.1"}
		protocols.SetHTTP1(true)
	default:
		return nil, fmt.Errorf("server: TCP transport must be h2 or h1, got %q", opts.Transport)
	}
	tlsConf.MinVersion = tls.VersionTLS13

	a, err := newApp(opts.Logger, opts.Version, opts.StartedAt, opts.UploadDir, opts.UploadMaxBytes, opts.Metrics, opts.Transport)
	if err != nil {
		return nil, err
	}
	s := &TCPServer{app: a, ln: opts.Listener}
	mux := a.mux(opts.UploadDir, opts.UploadMaxBytes)
	if opts.Transport == metrics.TransportH2 {
		mux.HandleFunc("POST /pubsub", s.handlePubSub) // a full-duplex stream on the shared connection
	} else {
		mux.HandleFunc("GET /pubsub", s.handlePubSub) // a WebSocket upgrade, on its own connection
	}
	s.http = &http.Server{
		Handler:           s.instrumentHTTP(mux),
		TLSConfig:         tlsConf,
		Protocols:         protocols,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       defaultMaxIdleTimeout,
		ErrorLog:          slog.NewLogLogger(a.logger.Handler(), slog.LevelDebug),
		HTTP2: &http.HTTP2Config{
			MaxConcurrentStreams: defaultMaxIncomingStreams,
			// The same flow-control windows as the QUIC server, so neither
			// stack is held back by a smaller receive window.
			MaxReceiveBufferPerStream:     defaultMaxStreamReceiveWindow,
			MaxReceiveBufferPerConnection: defaultMaxConnReceiveWindow,
		},
	}
	return s, nil
}

func (s *TCPServer) Addr() net.Addr { return s.ln.Addr() }

// Serve accepts connections until ctx ends or Close is called.
func (s *TCPServer) Serve(ctx context.Context) error {
	go func() {
		<-ctx.Done()
		_ = s.Close()
	}()
	err := s.http.ServeTLS(trackedListener{Listener: s.ln, s: s}, "", "")
	if errors.Is(err, http.ErrServerClosed) || ctx.Err() != nil {
		return nil
	}
	return err
}

func (s *TCPServer) Close() error {
	var err error
	s.closeOnce.Do(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err = s.http.Shutdown(shutdownCtx); err != nil {
			err = s.http.Close()
		}
	})
	return err
}

func (s *TCPServer) handlePubSub(w http.ResponseWriter, r *http.Request) {
	var (
		conn pubsubconn.Conn
		err  error
	)
	switch {
	case pubsubconn.IsH2Stream(r):
		conn, err = pubsubconn.AcceptH2(w, r)
	case pubsubconn.IsUpgrade(r):
		conn, err = pubsubconn.AcceptH1(w, r)
	default:
		http.Error(w, "pubsub needs an HTTP/2 stream or a WebSocket upgrade", http.StatusBadRequest)
		return
	}
	if err != nil {
		s.requestLogger(r).Warn("pubsub accept failed", "error", err)
		return
	}
	s.broker.ServeConn(r.Context(), conn, r.Header.Get("X-Client-ID"), r.RemoteAddr)
}

// trackedListener counts connections and samples each one's TCP_INFO until it
// closes, hijacked WebSockets included.
type trackedListener struct {
	net.Listener
	s *TCPServer
}

func (l trackedListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	m := l.s.metrics
	if m == nil {
		return c, nil
	}
	m.ConnectionsActive.Inc()
	m.ConnectionsTotal.Inc()
	ctx, cancel := context.WithCancel(context.Background())
	sampler := tcpinfo.NewSampler(c, func(prev, cur tcpinfo.Info) {
		m.TCPRetransmits.Add(float64(cur.TotalRetrans - prev.TotalRetrans))
		m.TCPSegmentsOut.Add(float64(cur.SegsOut - prev.SegsOut))
		if cur.RTT > 0 {
			m.TCPRTT.Observe(cur.RTT.Seconds())
		}
	})
	go sampler.Watch(ctx, tcpInfoInterval)
	return &trackedConn{Conn: c, done: func() {
		cancel()
		sampler.Sample() // the last second, before the socket goes
		m.ConnectionsActive.Dec()
	}}, nil
}

type trackedConn struct {
	net.Conn
	once sync.Once
	done func()
}

func (c *trackedConn) Close() error {
	c.once.Do(c.done)
	return c.Conn.Close()
}

// NetConn lets tcpinfo reach the TCP socket underneath.
func (c *trackedConn) NetConn() net.Conn { return c.Conn }
