package server

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/webtransport-go"

	"quixiot/internal/broker"
	"quixiot/internal/logging"
	"quixiot/internal/metrics"
	"quixiot/internal/upload"
)

const (
	defaultVersion                    = "dev"
	defaultPollIntervalSeconds        = 5
	DefaultUploadMaxBytes             = int64(1 << 30)
	defaultMaxIdleTimeout             = 45 * time.Second
	defaultInitialStreamReceiveWindow = 512 * 1024
	defaultMaxStreamReceiveWindow     = 8 * 1024 * 1024
	defaultInitialConnReceiveWindow   = 1024 * 1024
	defaultMaxConnReceiveWindow       = 16 * 1024 * 1024
	defaultMaxIncomingStreams         = 1000
	defaultMaxIncomingUniStreams      = 1000
	pubsubProtocol                    = "quixiot-pubsub-v1"
)

type Options struct {
	PacketConn net.PacketConn
	TLSConfig  *tls.Config
	Logger     *slog.Logger
	Version    string
	StartedAt  time.Time
	UploadDir  string
	// UploadMaxBytes caps retained upload files. Zero uses DefaultUploadMaxBytes.
	UploadMaxBytes int64
	Metrics        *metrics.ServerMetrics
}

type Server struct {
	*app
	packetConn net.PacketConn
	transport  *quic.Transport
	listener   *quic.EarlyListener
	http3      *http3.Server
	wt         *webtransport.Server
	closeOnce  sync.Once
}

type httpRouteKey struct {
	method, route string
	status        int
}

// app is what every transport's server shares: the handlers, the broker
// and the metrics. Only how requests arrive differs.
type app struct {
	broker    *broker.Broker
	metrics   *metrics.ServerMetrics
	uploads   *upload.Store
	logger    *slog.Logger
	version   string
	startedAt time.Time
	reqSeq    uint64

	// stateBodyPrefix is every /state response up to the uptime value, the
	// only field that changes between requests.
	stateBodyPrefix []byte

	// HTTP metric children, resolved lazily per (method, route, status) and
	// cached so a request does not format the status code and hash three
	// label values inside the HistogramVec.
	httpDurations sync.Map // httpRouteKey -> prometheus.Observer
	// Bytes of HTTP bodies, under this transport's surface label (h3, h2 or
	// h1). Nil when metrics are disabled.
	bytesIn, bytesOut prometheus.Counter
}

type stateResponse struct {
	Version      string    `json:"version"`
	StartedAt    time.Time `json:"started_at"`
	UptimeMillis int64     `json:"uptime_millis"`
}

type configResponse struct {
	ClientID            string `json:"client_id"`
	DesiredRole         string `json:"desired_role"`
	PollIntervalSeconds int    `json:"poll_interval_seconds"`
	TelemetryTopic      string `json:"telemetry_topic"`
	CommandTopic        string `json:"command_topic"`
}

func New(opts Options) (*Server, error) {
	if opts.PacketConn == nil {
		return nil, fmt.Errorf("server: packet conn is required")
	}
	if opts.TLSConfig == nil {
		return nil, fmt.Errorf("server: TLS config is required")
	}

	a, err := newApp(opts.Logger, opts.Version, opts.StartedAt, opts.UploadDir, opts.UploadMaxBytes, opts.Metrics, "h3")
	if err != nil {
		return nil, err
	}
	log := a.logger
	s := &Server{app: a, packetConn: opts.PacketConn}
	mux := a.mux()
	mux.HandleFunc("CONNECT /pubsub", s.handlePubSub)

	s.transport = &quic.Transport{Conn: opts.PacketConn}
	listener, err := s.transport.ListenEarly(http3.ConfigureTLSConfig(opts.TLSConfig), quicConfig())
	if err != nil {
		_ = s.transport.Close()
		return nil, fmt.Errorf("server: listen early: %w", err)
	}
	s.listener = listener
	s.http3 = &http3.Server{
		Handler:         s.instrumentHTTP(mux),
		QUICConfig:      quicConfig(),
		EnableDatagrams: true,
		Logger:          log,
	}
	webtransport.ConfigureHTTP3Server(s.http3)
	origConnContext := s.http3.ConnContext
	s.http3.ConnContext = func(ctx context.Context, conn *quic.Conn) context.Context {
		if origConnContext != nil {
			ctx = origConnContext(ctx, conn)
		}
		if s.metrics != nil {
			start := time.Now()
			s.metrics.ConnectionsActive.Inc()
			s.metrics.ConnectionsTotal.Inc()
			go func() {
				select {
				case <-conn.HandshakeComplete():
					s.metrics.HandshakeDuration.Observe(time.Since(start).Seconds())
				case <-conn.Context().Done():
				}
			}()
			context.AfterFunc(conn.Context(), func() {
				s.metrics.ConnectionsActive.Dec()
			})
		}
		return ctx
	}
	s.wt = &webtransport.Server{
		H3:                   s.http3,
		ApplicationProtocols: []string{pubsubProtocol},
	}
	return s, nil
}

// newApp prepares the upload directory and the state every server shares.
// surface labels the bytes of HTTP bodies in server_bytes_total.
func newApp(log *slog.Logger, version string, startedAt time.Time, uploadDir string, uploadMaxBytes int64, m *metrics.ServerMetrics, surface string) (*app, error) {
	if log == nil {
		log = slog.Default()
	}
	if uploadDir == "" {
		uploadDir = "var/uploads"
	}
	if uploadMaxBytes < 0 {
		return nil, fmt.Errorf("server: upload max bytes must be non-negative")
	}
	if uploadMaxBytes == 0 {
		uploadMaxBytes = DefaultUploadMaxBytes
	}
	uploads, evicted, err := upload.OpenStore(uploadDir, uploadMaxBytes)
	if err != nil {
		return nil, fmt.Errorf("server: %w", err)
	}
	if evicted.Files > 0 {
		log.Warn("evicted old uploads at startup",
			"dir", uploadDir,
			"max_bytes", uploadMaxBytes,
			"removed_files", evicted.Files,
			"removed_bytes", evicted.Bytes,
		)
	}
	if version == "" {
		version = defaultVersion
	}
	if startedAt.IsZero() {
		startedAt = time.Now().UTC()
	}
	statePrefix, err := renderStatePrefix(version, startedAt)
	if err != nil {
		return nil, err
	}
	a := &app{
		broker:          broker.New(log, m),
		metrics:         m,
		uploads:         uploads,
		logger:          log,
		version:         version,
		startedAt:       startedAt,
		stateBodyPrefix: statePrefix,
	}
	if m != nil {
		a.bytesIn = m.Bytes.WithLabelValues(surface, "in")
		a.bytesOut = m.Bytes.WithLabelValues(surface, "out")
	}
	return a, nil
}

// mux routes the polls, uploads and metrics. Each server adds its own pubsub route.
func (a *app) mux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /state", a.handleState)
	mux.HandleFunc("GET /config/{clientID}", a.handleConfig)
	mux.Handle("POST /files/{name}", upload.Handler{
		Store:  a.uploads,
		Logger: a.logger,
		OnStored: func(resp upload.Response) {
			if a.metrics == nil {
				return
			}
			a.metrics.UploadBytes.Observe(float64(resp.Bytes))
			a.metrics.UploadDuration.Observe(float64(resp.DurationMillis) / 1000)
		},
	})
	if a.metrics != nil {
		mux.Handle("/metrics", metrics.Handler(a.metrics.Registry))
	}
	return mux
}

func (s *Server) Addr() net.Addr {
	return s.packetConn.LocalAddr()
}

func (s *Server) Serve(ctx context.Context) error {
	go func() {
		<-ctx.Done()
		_ = s.Close()
	}()

	for {
		conn, err := s.listener.Accept(ctx)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return fmt.Errorf("server: accept quic conn: %w", err)
		}

		go func(conn *quic.Conn) {
			if err := s.wt.ServeQUICConn(conn); err != nil && !errors.Is(err, net.ErrClosed) && ctx.Err() == nil {
				s.logger.Warn("serve webtransport conn failed", "remote", conn.RemoteAddr().String(), "error", err)
			}
		}(conn)
	}
}

func (s *Server) Close() error {
	var closeErr error
	s.closeOnce.Do(func() {
		if s.wt != nil {
			if err := s.wt.Close(); err != nil && closeErr == nil {
				closeErr = err
			}
		}
		if s.listener != nil {
			if err := s.listener.Close(); err != nil && closeErr == nil {
				closeErr = err
			}
		}
		if s.transport != nil {
			if err := s.transport.Close(); err != nil && closeErr == nil {
				closeErr = err
			}
		}
	})
	return closeErr
}

func quicConfig() *quic.Config {
	return &quic.Config{
		MaxIdleTimeout:                   defaultMaxIdleTimeout,
		InitialStreamReceiveWindow:       defaultInitialStreamReceiveWindow,
		MaxStreamReceiveWindow:           defaultMaxStreamReceiveWindow,
		InitialConnectionReceiveWindow:   defaultInitialConnReceiveWindow,
		MaxConnectionReceiveWindow:       defaultMaxConnReceiveWindow,
		MaxIncomingStreams:               defaultMaxIncomingStreams,
		MaxIncomingUniStreams:            defaultMaxIncomingUniStreams,
		EnableDatagrams:                  true,
		EnableStreamResetPartialDelivery: true,
	}
}

func (s *app) handleState(w http.ResponseWriter, r *http.Request) {
	uptime := time.Since(s.startedAt).Milliseconds()
	body := make([]byte, 0, len(s.stateBodyPrefix)+24)
	body = append(body, s.stateBodyPrefix...)
	body = strconv.AppendInt(body, uptime, 10)
	body = append(body, "}\n"...)
	if err := writeJSONBytes(w, http.StatusOK, body); err != nil {
		s.requestLogger(r).Error("write state response", "error", err)
		return
	}
	// Build the request-scoped logger only when the record will be emitted:
	// logger.With clones the handler and boxes four attributes per call.
	if s.logger.Enabled(r.Context(), slog.LevelDebug) {
		s.requestLogger(r).Debug("served state", "uptime_millis", uptime)
	}
}

// renderStatePrefix renders stateResponse up to the uptime value. It uses
// encoding/json so that escaping matches exactly.
func renderStatePrefix(version string, startedAt time.Time) ([]byte, error) {
	full, err := json.Marshal(stateResponse{Version: version, StartedAt: startedAt})
	if err != nil {
		return nil, fmt.Errorf("server: render state: %w", err)
	}
	return bytes.TrimSuffix(full, []byte("0}")), nil
}

func (s *app) handleConfig(w http.ResponseWriter, r *http.Request) {
	clientID := r.PathValue("clientID")
	body := appendConfigJSON(make([]byte, 0, 160+3*len(clientID)), clientID)
	if err := writeJSONBytes(w, http.StatusOK, body); err != nil {
		s.requestLogger(r).Error("write config response", "error", err, "client_id", clientID)
		return
	}
	if s.logger.Enabled(r.Context(), slog.LevelDebug) {
		s.requestLogger(r).Debug("served config", "client_id", clientID)
	}
}

// appendConfigJSON renders the /config body. IDs made only of characters
// that encoding/json emits verbatim are spliced in directly; anything else
// falls back to encoding/json so escaping is always identical.
func appendConfigJSON(dst []byte, clientID string) []byte {
	if !jsonVerbatim(clientID) {
		var buf bytes.Buffer
		_ = json.NewEncoder(&buf).Encode(configResponse{
			ClientID:            clientID,
			DesiredRole:         "poller",
			PollIntervalSeconds: defaultPollIntervalSeconds,
			TelemetryTopic:      "clients/" + clientID + "/telemetry",
			CommandTopic:        "clients/" + clientID + "/commands",
		})
		return append(dst, buf.Bytes()...)
	}
	dst = append(dst, `{"client_id":"`...)
	dst = append(dst, clientID...)
	dst = append(dst, `","desired_role":"poller","poll_interval_seconds":`...)
	dst = strconv.AppendInt(dst, defaultPollIntervalSeconds, 10)
	dst = append(dst, `,"telemetry_topic":"clients/`...)
	dst = append(dst, clientID...)
	dst = append(dst, `/telemetry","command_topic":"clients/`...)
	dst = append(dst, clientID...)
	dst = append(dst, "/commands\"}\n"...)
	return dst
}

// jsonVerbatim reports whether encoding/json would copy s into a string
// literal unchanged (printable ASCII other than quote, backslash and the
// HTML-escaped <, >, &).
func jsonVerbatim(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c >= 0x7f || c == '"' || c == '\\' || c == '<' || c == '>' || c == '&' {
			return false
		}
	}
	return true
}

func (s *Server) handlePubSub(w http.ResponseWriter, r *http.Request) {
	s.requestLogger(r).Info("upgrading pubsub session")
	s.broker.HandleRequest(w, r, s.wt)
}

func (s *app) instrumentHTTP(next http.Handler) http.Handler {
	if s.metrics == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)

		s.httpDuration(r.Method, routeLabel(r), rec.status).Observe(time.Since(start).Seconds())
		if r.ContentLength > 0 {
			s.bytesIn.Add(float64(r.ContentLength))
		}
		if rec.bytes > 0 {
			s.bytesOut.Add(float64(rec.bytes))
		}
	})
}

func (s *app) httpDuration(method, route string, status int) prometheus.Observer {
	key := httpRouteKey{method: method, route: route, status: status}
	if obs, ok := s.httpDurations.Load(key); ok {
		return obs.(prometheus.Observer)
	}
	obs := s.metrics.HTTPDuration.WithLabelValues(method, route, strconv.Itoa(status))
	s.httpDurations.Store(key, obs)
	return obs
}

func routeLabel(r *http.Request) string {
	if r == nil {
		return "/"
	}
	pattern := r.Pattern
	if idx := strings.IndexByte(pattern, ' '); idx >= 0 {
		pattern = pattern[idx+1:]
	}
	if pattern != "" {
		return pattern
	}
	if r.URL != nil && r.URL.Path != "" {
		return r.URL.Path
	}
	return "/"
}

type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (r *statusRecorder) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

func (r *statusRecorder) Write(p []byte) (int, error) {
	n, err := r.ResponseWriter.Write(p)
	r.bytes += n
	return n, err
}

func (r *statusRecorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

func (r *statusRecorder) Flush() {
	if flusher, ok := r.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (r *statusRecorder) FlushError() error {
	if flusher, ok := r.ResponseWriter.(interface{ FlushError() error }); ok {
		return flusher.FlushError()
	}
	r.Flush()
	return nil
}

func (r *statusRecorder) SetReadDeadline(deadline time.Time) error {
	if controller, ok := r.ResponseWriter.(interface{ SetReadDeadline(time.Time) error }); ok {
		return controller.SetReadDeadline(deadline)
	}
	return http.ErrNotSupported
}

func (r *statusRecorder) SetWriteDeadline(deadline time.Time) error {
	if controller, ok := r.ResponseWriter.(interface{ SetWriteDeadline(time.Time) error }); ok {
		return controller.SetWriteDeadline(deadline)
	}
	return http.ErrNotSupported
}

func (r *statusRecorder) ReceivedSettings() <-chan struct{} {
	if settingser, ok := r.ResponseWriter.(http3.Settingser); ok {
		return settingser.ReceivedSettings()
	}
	ch := make(chan struct{})
	close(ch)
	return ch
}

func (r *statusRecorder) Settings() *http3.Settings {
	if settingser, ok := r.ResponseWriter.(http3.Settingser); ok {
		return settingser.Settings()
	}
	return nil
}

func (r *statusRecorder) HTTPStream() *http3.Stream {
	if streamer, ok := r.ResponseWriter.(http3.HTTPStreamer); ok {
		return streamer.HTTPStream()
	}
	return nil
}

func (s *app) requestLogger(r *http.Request) *slog.Logger {
	reqID := strconv.FormatUint(atomic.AddUint64(&s.reqSeq, 1), 10)
	return logging.RequestAttrs(s.logger, r.Method, r.URL.Path, r.RemoteAddr, reqID)
}

// writeJSONBytes writes a pre-rendered JSON body in a single Write.
func writeJSONBytes(w http.ResponseWriter, status int, body []byte) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if _, err := w.Write(body); err != nil {
		return fmt.Errorf("server: write JSON: %w", err)
	}
	return nil
}
