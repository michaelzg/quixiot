package upload

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func benchmarkUpload(b *testing.B, size int, existingFiles int) {
	dir := b.TempDir()
	for i := 0; i < existingFiles; i++ {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("old-%04d.bin", i)), []byte("x"), 0o644); err != nil {
			b.Fatal(err)
		}
	}
	h := Handler{
		Dir:             dir,
		Logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		MaxStorageBytes: 1 << 40,
		Usage:           &Usage{},
	}
	mux := http.NewServeMux()
	mux.Handle("POST /files/{name}", h)
	body := bytes.Repeat([]byte{0xA5}, size)
	b.SetBytes(int64(size))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/files/bench.bin", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
	}
}

func BenchmarkUpload64KiB(b *testing.B)         { benchmarkUpload(b, 64<<10, 0) }
func BenchmarkUpload4MiB(b *testing.B)          { benchmarkUpload(b, 4<<20, 0) }
func BenchmarkUpload64KiB500Files(b *testing.B) { benchmarkUpload(b, 64<<10, 500) }

func BenchmarkSanitizeFilename(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := sanitizeFilename("device-0042_telemetry.2026-12-13.bin"); err != nil {
			b.Fatal(err)
		}
	}
}
