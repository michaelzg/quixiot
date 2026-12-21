package fleet_test

import (
	"context"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"quixiot/internal/fleet"
	"quixiot/internal/metrics"
	"quixiot/internal/server"
	"quixiot/internal/tlsutil"
)

func TestNaming(t *testing.T) {
	if got := fleet.DeviceID(42); got != "device00042" {
		t.Errorf("DeviceID(42) = %q", got)
	}
	for n, want := range map[int]string{1: "site001", 50: "site001", 51: "site002", 1000: "site020"} {
		if got := fleet.SiteFor(n, 50); got != want {
			t.Errorf("SiteFor(%d, 50) = %q, want %q", n, got, want)
		}
	}
}

// A small fleet against a real server: every device connects, is counted in
// its site, runs its workload, and is counted out again on shutdown.
func TestFleetRunsDevicesAgainstServer(t *testing.T) {
	quiet := slog.New(slog.DiscardHandler)
	dir := t.TempDir()
	paths, err := tlsutil.GenerateLocal(dir, []string{"127.0.0.1", "localhost"}, time.Hour)
	if err != nil {
		t.Fatalf("GenerateLocal: %v", err)
	}
	tlsConf, err := tlsutil.LoadServerTLS(paths.Server, paths.ServerKey)
	if err != nil {
		t.Fatalf("LoadServerTLS: %v", err)
	}
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenPacket: %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	srv, err := server.New(server.Options{
		PacketConn: pc, TLSConfig: tlsConf, Logger: quiet,
		Version: "test", StartedAt: time.Now(), UploadDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	srvCtx, stopSrv := context.WithCancel(context.Background())
	srvDone := make(chan error, 1)
	go func() { srvDone <- srv.Serve(srvCtx) }()
	t.Cleanup(func() { stopSrv(); <-srvDone })

	cm := metrics.NewClient()
	fm := metrics.NewFleet(cm.Registry)
	cfg := fleet.Defaults()
	cfg.ServerURL = "https://" + pc.LocalAddr().String()
	cfg.CAFile = paths.CA
	cfg.Count, cfg.SiteSize, cfg.Ramp = 6, 3, 0
	cfg.PollInterval, cfg.UploadInterval, cfg.UploadSize = 100*time.Millisecond, 200*time.Millisecond, 4<<10
	cfg.TelemetryInterval, cfg.CommandInterval = 50*time.Millisecond, 200*time.Millisecond
	cfg.Logger, cfg.Metrics, cfg.Fleet = quiet, cm, fm

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- fleet.Run(ctx, cfg) }()

	waitFor(t, 10*time.Second, "all devices connected and working", func() bool {
		return testutil.ToFloat64(fm.DevicesConnected) == 6 &&
			histCount(t, cm.Registry, "quixiot_client_poll_duration_seconds") >= 6 &&
			histCount(t, cm.Registry, "quixiot_client_publish_latency_seconds") >= 6 &&
			histCount(t, cm.Registry, "quixiot_client_upload_duration_seconds") >= 6 &&
			testutil.ToFloat64(cm.PubSubMessages.WithLabelValues("datagram", "in", "telemetry")) >= 6 &&
			testutil.ToFloat64(cm.PubSubMessages.WithLabelValues("stream", "in", "commands")) >= 6
	})
	for _, role := range []string{"poll", "upload", "publish"} {
		if got := testutil.ToFloat64(cm.Failures.WithLabelValues(role)); got != 0 {
			t.Errorf("%s failures on a clean link = %v, want 0", role, got)
		}
	}
	for _, site := range []string{"site001", "site002"} {
		if got := testutil.ToFloat64(fm.SiteConnected.WithLabelValues(site)); got != 3 {
			t.Errorf("%s connected = %v, want 3", site, got)
		}
	}
	if got := testutil.ToFloat64(fm.Devices); got != 6 {
		t.Errorf("devices = %v, want 6", got)
	}
	if got := testutil.ToFloat64(cm.Reconnects); got != 0 {
		t.Errorf("reconnects on a clean link = %v, want 0", got)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
	if got := testutil.ToFloat64(fm.DevicesConnected); got != 0 {
		t.Errorf("connected after shutdown = %v, want 0", got)
	}
}

func TestRunRejectsBadConfig(t *testing.T) {
	cfg := fleet.Defaults()
	cfg.Metrics = metrics.NewClient()
	cfg.Fleet = metrics.NewFleet(cfg.Metrics.Registry)
	cfg.SiteSize = 0
	if err := fleet.Run(context.Background(), cfg); err == nil {
		t.Fatal("Run: expected error for site size 0")
	}
}

func histCount(t *testing.T, reg *prometheus.Registry, name string) uint64 {
	t.Helper()
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	for _, mf := range mfs {
		if mf.GetName() == name {
			var n uint64
			for _, m := range mf.GetMetric() {
				n += m.GetHistogram().GetSampleCount()
			}
			return n
		}
	}
	return 0
}

func waitFor(t *testing.T, timeout time.Duration, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
