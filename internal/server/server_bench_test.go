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

func newBenchHandler(b *testing.B) http.Handler {
	b.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelInfo}))
	a, err := newApp(log, "bench", time.Now().UTC(), b.TempDir(), 0, metrics.NewServer(), "h3")
	if err != nil {
		b.Fatal(err)
	}
	return a.instrumentHTTP(a.mux())
}

func benchmarkHandler(b *testing.B, target string) {
	h := newBenchHandler(b)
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
