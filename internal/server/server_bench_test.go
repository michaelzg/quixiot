package server

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"quixiot/internal/metrics"
)

type discardResponseWriter struct{ h http.Header }

func (w *discardResponseWriter) Header() http.Header         { return w.h }
func (w *discardResponseWriter) Write(p []byte) (int, error) { return len(p), nil }
func (w *discardResponseWriter) WriteHeader(int)             {}

func newBenchServer() (*Server, http.Handler) {
	m := metrics.NewServer()
	s := &Server{
		logger:    slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelInfo})),
		version:   "bench",
		startedAt: time.Now().UTC(),
		metrics:   m,
	}
	// Mirror New's metric setup.
	s.h3BytesIn = m.Bytes.WithLabelValues("h3", "in")
	s.h3BytesOut = m.Bytes.WithLabelValues("h3", "out")
	mux := http.NewServeMux()
	mux.HandleFunc("GET /state", s.handleState)
	mux.HandleFunc("GET /config/{clientID}", s.handleConfig)
	return s, s.instrumentHTTP(mux)
}

func benchmarkHandler(b *testing.B, target string) {
	_, h := newBenchServer()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	w := &discardResponseWriter{h: make(http.Header)}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		clear(w.h)
		h.ServeHTTP(w, req)
	}
}

func BenchmarkHandleState(b *testing.B)  { benchmarkHandler(b, "/state") }
func BenchmarkHandleConfig(b *testing.B) { benchmarkHandler(b, "/config/device-0042") }
