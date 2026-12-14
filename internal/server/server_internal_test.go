package server

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"
)

func TestRouteLabelPrefersPatternPath(t *testing.T) {
	req := &http.Request{
		Pattern: "GET /config/{clientID}",
		URL:     &url.URL{Path: "/config/device-123"},
	}

	if got := routeLabel(req); got != "/config/{clientID}" {
		t.Fatalf("routeLabel: want /config/{clientID} got %q", got)
	}
}

func TestRouteLabelFallsBackToURLPath(t *testing.T) {
	req := &http.Request{
		URL: &url.URL{Path: "/metrics"},
	}

	if got := routeLabel(req); got != "/metrics" {
		t.Fatalf("routeLabel: want /metrics got %q", got)
	}
}

func encodeLikeBefore(t *testing.T, v any) string {
	t.Helper()
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(v); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

func TestConfigJSONMatchesEncodingJSON(t *testing.T) {
	for _, id := range []string{"device-123", "a.b_c:d", "quote\"d", `back\slash`, "<tag>&", "caf\u00e9", "ctl\x01", "\u2028", "bad\xffutf8"} {
		want := encodeLikeBefore(t, configResponse{
			ClientID:            id,
			DesiredRole:         "poller",
			PollIntervalSeconds: defaultPollIntervalSeconds,
			TelemetryTopic:      "clients/" + id + "/telemetry",
			CommandTopic:        "clients/" + id + "/commands",
		})
		if got := string(appendConfigJSON(nil, id)); got != want {
			t.Fatalf("id %q:\n got %s\nwant %s", id, got, want)
		}
	}
}

func TestStateJSONMatchesEncodingJSON(t *testing.T) {
	started := time.Date(2026, 12, 13, 1, 2, 3, 456789, time.UTC)
	s := &Server{version: `v1 "<beta>"`, startedAt: started}
	rec := httptest.NewRecorder()
	s.logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	s.handleState(rec, httptest.NewRequest(http.MethodGet, "/state", nil))

	var got stateResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal %q: %v", rec.Body.String(), err)
	}
	want := encodeLikeBefore(t, stateResponse{Version: s.version, StartedAt: started, UptimeMillis: got.UptimeMillis})
	if rec.Body.String() != want {
		t.Fatalf("\n got %s\nwant %s", rec.Body.String(), want)
	}
	if rec.Header().Get("Content-Length") != strconv.Itoa(len(want)) {
		t.Fatalf("content-length %q for %d-byte body", rec.Header().Get("Content-Length"), len(want))
	}
}
