package upload

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"
)

// Handler stores each uploaded body in Store and answers with its SHA-256.
type Handler struct {
	Store    *Store
	Logger   *slog.Logger
	OnStored func(Response)
}

type Response struct {
	Bytes          int64  `json:"bytes"`
	SHA256         string `json:"sha256"`
	DurationMillis int64  `json:"durationMs"`
}

func (h Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.Store == nil {
		http.Error(w, "upload directory not configured", http.StatusInternalServerError)
		return
	}
	maxBytes := h.Store.MaxBytes()
	if maxBytes > 0 && r.ContentLength > maxBytes {
		http.Error(w, fmt.Sprintf("upload exceeds storage cap of %d bytes", maxBytes), http.StatusRequestEntityTooLarge)
		return
	}

	name, err := sanitizeFilename(r.PathValue("name"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	start := time.Now()
	tmp, err := h.Store.createTemp(name)
	if err != nil {
		http.Error(w, fmt.Sprintf("create temp file: %v", err), http.StatusInternalServerError)
		return
	}
	tmpPath := tmp.Name()
	cleanupTemp := true
	defer func() {
		_ = tmp.Close()
		if cleanupTemp {
			_ = os.Remove(tmpPath)
		}
	}()

	hasher := sha256.New()
	body := r.Body
	if maxBytes > 0 {
		body = http.MaxBytesReader(w, r.Body, maxBytes)
	}
	written, err := io.Copy(io.MultiWriter(tmp, hasher), body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, fmt.Sprintf("upload exceeds storage cap of %d bytes", maxBytes), http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, fmt.Sprintf("stream upload body: %v", err), http.StatusBadRequest)
		return
	}
	if err := tmp.Close(); err != nil {
		http.Error(w, fmt.Sprintf("close temp file: %v", err), http.StatusInternalServerError)
		return
	}
	evicted, err := h.Store.commit(tmpPath, name, written)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	cleanupTemp = false
	if evicted.Files > 0 {
		h.logger().Debug("evicted old uploads",
			"max_bytes", maxBytes,
			"removed_files", evicted.Files,
			"removed_bytes", evicted.Bytes,
		)
	}

	resp := Response{
		Bytes:          written,
		SHA256:         hex.EncodeToString(hasher.Sum(nil)),
		DurationMillis: time.Since(start).Milliseconds(),
	}
	if log := h.logger(); log != nil {
		log.Debug("stored upload",
			"name", name,
			"bytes", resp.Bytes,
			"sha256", resp.SHA256,
			"duration_ms", resp.DurationMillis,
		)
	}
	if h.OnStored != nil {
		h.OnStored(resp)
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		h.logger().Error("write upload response", "error", err)
	}
}

func sanitizeFilename(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", fmt.Errorf("upload name is required")
	}
	if strings.ContainsAny(name, `/\`) {
		return "", fmt.Errorf("upload name must not contain path separators")
	}
	if name == "." || name == ".." {
		return "", fmt.Errorf("upload name must not be %q", name)
	}

	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z':
			b.WriteRune(r)
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r)
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '.', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	safe := b.String()
	if safe == "" || safe == "." || safe == ".." {
		return "", fmt.Errorf("upload name %q has no safe filename content", name)
	}
	return safe, nil
}

func (h Handler) logger() *slog.Logger {
	if h.Logger != nil {
		return h.Logger
	}
	return slog.Default()
}
