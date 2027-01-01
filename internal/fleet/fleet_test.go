package fleet_test

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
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

// startServer runs a server for transport on loopback and returns its URL and
// metrics.
func startServer(t *testing.T, transport string, paths tlsutil.Paths) (string, *metrics.ServerMetrics) {
	t.Helper()
	quiet := slog.New(slog.DiscardHandler)
	tlsConf, err := tlsutil.LoadServerTLS(paths.Server, paths.ServerKey)
	if err != nil {
		t.Fatalf("LoadServerTLS: %v", err)
	}
	sm := metrics.NewServer()
	var srv interface {
		Serve(context.Context) error
	}
	var addr string
	if transport == metrics.TransportQUIC {
		pc, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("ListenPacket: %v", err)
		}
		t.Cleanup(func() { _ = pc.Close() })
		addr = pc.LocalAddr().String()
		srv, err = server.New(server.Options{
			PacketConn: pc, TLSConfig: tlsConf, Logger: quiet, Metrics: sm,
			Version: "test", StartedAt: time.Now(), UploadDir: t.TempDir(),
		})
		if err != nil {
			t.Fatalf("server.New: %v", err)
		}
	} else {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("Listen: %v", err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		addr = ln.Addr().String()
		srv, err = server.NewTCP(server.TCPOptions{
			Listener: ln, TLSConfig: tlsConf, Transport: transport, Logger: quiet, Metrics: sm,
			Version: "test", StartedAt: time.Now(), UploadDir: t.TempDir(),
		})
		if err != nil {
			t.Fatalf("server.NewTCP: %v", err)
		}
	}
	srvCtx, stopSrv := context.WithCancel(context.Background())
	srvDone := make(chan error, 1)
	go func() { srvDone <- srv.Serve(srvCtx) }()
	t.Cleanup(func() { stopSrv(); <-srvDone })
	return "https://" + addr, sm
}

// A small fleet against a real server, in every transport: every device
// connects, is counted in its site, runs its workload over the transport's
// connections, and is counted out again on shutdown.
func TestFleetRunsDevicesAgainstServer(t *testing.T) {
	cases := []struct {
		transport string
		// pubsub surface the devices receive telemetry on
		telemetry string
		// TCP connections each device holds: h2 shares one, h1 opens three
		connsPerDevice map[string]float64
	}{
		{metrics.TransportQUIC, "datagram", nil},
		{metrics.TransportH2, "stream", map[string]float64{"shared": 1}},
		{metrics.TransportH1, "stream", map[string]float64{"poll": 1, "upload": 1, "pubsub": 1}},
	}
	for _, tc := range cases {
		t.Run(tc.transport, func(t *testing.T) {
			runFleet(t, tc.transport, tc.telemetry, tc.connsPerDevice)
		})
	}
}

func runFleet(t *testing.T, transport, telemetrySurface string, connsPerDevice map[string]float64) {
	quiet := slog.New(slog.DiscardHandler)
	paths, err := tlsutil.GenerateLocal(t.TempDir(), []string{"127.0.0.1", "localhost"}, time.Hour)
	if err != nil {
		t.Fatalf("GenerateLocal: %v", err)
	}
	serverURL, sm := startServer(t, transport, paths)

	const devices = 6
	cm := metrics.NewClient(transport)
	fm := metrics.NewFleet(cm.Registry)
	cfg := fleet.Defaults()
	cfg.ServerURL, cfg.CAFile, cfg.Transport = serverURL, paths.CA, transport
	cfg.Count, cfg.SiteSize, cfg.Ramp = devices, 3, 0
	cfg.PollInterval, cfg.UploadInterval, cfg.UploadSize = 100*time.Millisecond, 200*time.Millisecond, 4<<10
	cfg.TelemetryInterval, cfg.CommandInterval = 50*time.Millisecond, 200*time.Millisecond
	cfg.Logger, cfg.Metrics, cfg.Fleet = quiet, cm, fm

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- fleet.Run(ctx, cfg) }()

	waitFor(t, 10*time.Second, "all devices connected and working", func() bool {
		return testutil.ToFloat64(fm.DevicesConnected) == devices &&
			histCount(t, cm.Registry, "quixiot_client_poll_duration_seconds") >= devices &&
			histCount(t, cm.Registry, "quixiot_client_publish_latency_seconds") >= devices &&
			histCount(t, cm.Registry, "quixiot_client_upload_duration_seconds") >= devices &&
			testutil.ToFloat64(cm.PubSubMessages.WithLabelValues(telemetrySurface, "in", "telemetry")) >= devices &&
			testutil.ToFloat64(cm.PubSubMessages.WithLabelValues("stream", "in", "commands")) >= devices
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
	if got := testutil.ToFloat64(fm.Devices); got != devices {
		t.Errorf("devices = %v, want %d", got, devices)
	}
	if got := testutil.ToFloat64(cm.Reconnects); got != 0 {
		t.Errorf("reconnects on a clean link = %v, want 0", got)
	}
	if connsPerDevice != nil {
		var total float64
		for conn, per := range connsPerDevice {
			total += per * devices
			if got := testutil.ToFloat64(cm.Connections.WithLabelValues(conn)); got != per*devices {
				t.Errorf("client %s connections = %v, want %v", conn, got, per*devices)
			}
		}
		if got := testutil.ToFloat64(sm.ConnectionsActive); got != total {
			t.Errorf("server TCP connections = %v, want %v", got, total)
		}
	}
	// Every series carries the transport.
	if got := histCountLabelled(t, cm.Registry, "quixiot_client_poll_duration_seconds", "transport", transport); got == 0 {
		t.Errorf("no poll durations labelled transport=%q", transport)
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
	// Requests the devices called off while stopping are not failures.
	for _, role := range []string{"poll", "upload"} {
		if got := testutil.ToFloat64(cm.Failures.WithLabelValues(role)); got != 0 {
			t.Errorf("%s failures after shutdown = %v, want 0", role, got)
		}
	}
}

// With an upload cycle, uploads pause for half of it and polls and pubsub
// messages that ran entirely in a pause are labelled uploads="off".
func TestUploadCycleLabelsTheControlPhase(t *testing.T) {
	quiet := slog.New(slog.DiscardHandler)
	paths, err := tlsutil.GenerateLocal(t.TempDir(), []string{"127.0.0.1", "localhost"}, time.Hour)
	if err != nil {
		t.Fatalf("GenerateLocal: %v", err)
	}
	serverURL, _ := startServer(t, metrics.TransportH2, paths)
	cm := metrics.NewClient(metrics.TransportH2)
	fm := metrics.NewFleet(cm.Registry)
	cfg := fleet.Defaults()
	cfg.ServerURL, cfg.CAFile, cfg.Transport = serverURL, paths.CA, metrics.TransportH2
	cfg.Count, cfg.SiteSize, cfg.Ramp = 2, 2, 0
	cfg.PollInterval, cfg.UploadInterval, cfg.UploadSize = 40*time.Millisecond, 50*time.Millisecond, 4<<10
	cfg.TelemetryInterval, cfg.CommandInterval = 40*time.Millisecond, 40*time.Millisecond
	cfg.UploadCycle = 600 * time.Millisecond
	cfg.Logger, cfg.Metrics, cfg.Fleet = quiet, cm, fm

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- fleet.Run(ctx, cfg) }()
	waitFor(t, 10*time.Second, "polls and commands in both phases", func() bool {
		return histCountLabelled(t, cm.Registry, "quixiot_client_poll_duration_seconds", "uploads", "off") > 0 &&
			histCountLabelled(t, cm.Registry, "quixiot_client_poll_duration_seconds", "uploads", "on") > 0 &&
			histCountLabelled(t, cm.Registry, "quixiot_client_publish_latency_seconds", "uploads", "off") > 0
	})
	cancel()
	<-done
}

func TestUploadsOnFollowsTheWallClock(t *testing.T) {
	cycle := time.Minute
	base := time.Unix(1_800_000_000, 0) // a whole number of minutes
	if base.Unix()%60 != 0 {
		t.Fatal("base is not on a minute")
	}
	for _, tc := range []struct {
		at   time.Duration
		want bool
	}{{0, true}, {29 * time.Second, true}, {30 * time.Second, false}, {59 * time.Second, false}, {60 * time.Second, true}} {
		if got := fleet.UploadsOn(cycle, base.Add(tc.at)); got != tc.want {
			t.Errorf("UploadsOn at +%v = %v, want %v", tc.at, got, tc.want)
		}
	}
	if !fleet.UploadsOn(0, base.Add(45*time.Second)) {
		t.Error("uploads off without a cycle")
	}
}

// TestDevicesGiveUpOnAServerThatNeverAnswers: the connection is fine, but no
// request on it is ever answered. Devices must count that and keep retrying.
func TestDevicesGiveUpOnAServerThatNeverAnswers(t *testing.T) {
	paths, err := tlsutil.GenerateLocal(t.TempDir(), []string{"127.0.0.1"}, time.Hour)
	if err != nil {
		t.Fatalf("GenerateLocal: %v", err)
	}
	tlsConf, err := tlsutil.LoadServerTLS(paths.Server, paths.ServerKey)
	if err != nil {
		t.Fatalf("LoadServerTLS: %v", err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	srv.TLS = tlsConf
	srv.StartTLS()
	defer srv.Close()

	cfg := fleet.Defaults()
	cfg.ServerURL, cfg.CAFile, cfg.Transport = srv.URL, paths.CA, metrics.TransportH1
	cfg.Count, cfg.Ramp = 2, 0
	cfg.RequestTimeout = 100 * time.Millisecond
	cfg.RetryMin, cfg.RetryMax = 10*time.Millisecond, 20*time.Millisecond
	cfg.Logger = slog.New(slog.DiscardHandler)
	cfg.Metrics = metrics.NewClient(cfg.Transport)
	cfg.Fleet = metrics.NewFleet(cfg.Metrics.Registry)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- fleet.Run(ctx, cfg) }()
	waitFor(t, 20*time.Second, "failed connects to be counted and retried", func() bool {
		return testutil.ToFloat64(cfg.Metrics.Failures.WithLabelValues("connect")) >= 4
	})
	if got := testutil.ToFloat64(cfg.Fleet.DevicesConnected); got != 0 {
		t.Errorf("%v devices claim to be connected", got)
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run: %v", err)
	}
}

// TestFleetStopsWhenTheNetworkIsGone: `make down` stops the proxy and the
// server along with the fleet, so nothing the devices send while they shut
// down is ever acknowledged. Stopping must not wait for that.
func TestFleetStopsWhenTheNetworkIsGone(t *testing.T) {
	paths, err := tlsutil.GenerateLocal(t.TempDir(), []string{"127.0.0.1"}, time.Hour)
	if err != nil {
		t.Fatalf("GenerateLocal: %v", err)
	}
	for _, transport := range []string{metrics.TransportQUIC, metrics.TransportH2, metrics.TransportH1} {
		t.Run(transport, func(t *testing.T) {
			t.Parallel()
			target, _ := startServer(t, transport, paths)
			url, cut := startRelay(t, transport, target)
			cfg := fleet.Defaults()
			cfg.ServerURL, cfg.CAFile, cfg.Transport = url, paths.CA, transport
			cfg.Count, cfg.Ramp = 8, 0
			// Always busy: every kind of request is under way when the network goes.
			cfg.PollInterval, cfg.TelemetryInterval, cfg.CommandInterval = 5*time.Millisecond, 5*time.Millisecond, 5*time.Millisecond
			cfg.UploadInterval, cfg.UploadSize = 5*time.Millisecond, 4<<20
			cfg.Logger = slog.New(slog.DiscardHandler)
			cfg.Metrics = metrics.NewClient(transport)
			cfg.Fleet = metrics.NewFleet(cfg.Metrics.Registry)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- fleet.Run(ctx, cfg) }()
			waitFor(t, 30*time.Second, "devices to connect", func() bool {
				return testutil.ToFloat64(cfg.Fleet.DevicesConnected) == 8
			})
			cut()
			time.Sleep(2 * time.Second) // fill the queues that no longer drain
			start := time.Now()
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("Run: %v", err)
				}
				t.Logf("stopped in %v", time.Since(start).Round(time.Millisecond))
			case <-time.After(10 * time.Second):
				buf := make([]byte, 4<<20)
				t.Fatalf("still running 10 s after being stopped:\n%s", buf[:runtime.Stack(buf, true)])
			}
		})
	}
}

// startRelay forwards traffic to the server at target until cut is called;
// after that everything sent into it silently disappears.
func startRelay(t *testing.T, transport, target string) (url string, cut func()) {
	t.Helper()
	target = strings.TrimPrefix(target, "https://")
	var dead atomic.Bool
	if transport != metrics.TransportQUIC {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		pipe := func(dst, src net.Conn) {
			buf := make([]byte, 32<<10)
			for !dead.Load() {
				n, err := src.Read(buf)
				if err != nil {
					return
				}
				if !dead.Load() {
					_, _ = dst.Write(buf[:n])
				}
			}
		}
		go func() {
			for {
				in, err := ln.Accept()
				if err != nil {
					return
				}
				out, err := net.Dial("tcp", target)
				if err != nil {
					_ = in.Close()
					return
				}
				t.Cleanup(func() { _ = in.Close(); _ = out.Close() })
				go pipe(out, in)
				go pipe(in, out)
			}
		}()
		return "https://" + ln.Addr().String(), func() { dead.Store(true) }
	}
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	go func() {
		conns := map[string]net.Conn{}
		buf := make([]byte, 64<<10)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			if dead.Load() {
				continue
			}
			up := conns[from.String()]
			if up == nil {
				if up, err = net.Dial("udp", target); err != nil {
					return
				}
				t.Cleanup(func() { _ = up.Close() })
				conns[from.String()] = up
				go func() {
					buf := make([]byte, 64<<10)
					for {
						n, err := up.Read(buf)
						if err != nil {
							return
						}
						if !dead.Load() {
							_, _ = pc.WriteTo(buf[:n], from)
						}
					}
				}()
			}
			_, _ = up.Write(buf[:n])
		}
	}()
	return "https://" + pc.LocalAddr().String(), func() { dead.Store(true) }
}

func TestRunRejectsUnknownTransport(t *testing.T) {
	cfg := fleet.Defaults()
	cfg.Metrics = metrics.NewClient("")
	cfg.Fleet = metrics.NewFleet(cfg.Metrics.Registry)
	cfg.Transport = "sctp"
	if err := fleet.Run(context.Background(), cfg); err == nil {
		t.Fatal("Run: expected error for transport sctp")
	}
}

// When the server goes away every device must stop counting as connected, and
// when it returns every device must reconnect and publish again.
func TestFleetRecoversFromServerRestart(t *testing.T) {
	quiet := slog.New(slog.DiscardHandler)
	paths, err := tlsutil.GenerateLocal(t.TempDir(), []string{"127.0.0.1"}, time.Hour)
	if err != nil {
		t.Fatalf("GenerateLocal: %v", err)
	}
	start := func(addr string) (string, func()) {
		tlsConf, err := tlsutil.LoadServerTLS(paths.Server, paths.ServerKey)
		if err != nil {
			t.Fatalf("LoadServerTLS: %v", err)
		}
		pc, err := net.ListenPacket("udp", addr)
		if err != nil {
			t.Fatalf("ListenPacket: %v", err)
		}
		srv, err := server.New(server.Options{PacketConn: pc, TLSConfig: tlsConf, Logger: quiet, UploadDir: t.TempDir()})
		if err != nil {
			t.Fatalf("server.New: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- srv.Serve(ctx) }()
		var once sync.Once
		stop := func() { once.Do(func() { cancel(); <-done; _ = srv.Close(); _ = pc.Close() }) }
		t.Cleanup(stop)
		return pc.LocalAddr().String(), stop
	}
	addr, stop := start("127.0.0.1:0")

	cm := metrics.NewClient(metrics.TransportQUIC)
	fm := metrics.NewFleet(cm.Registry)
	cfg := fleet.Defaults()
	cfg.ServerURL, cfg.CAFile = "https://"+addr, paths.CA
	cfg.Count, cfg.SiteSize, cfg.Ramp = 4, 2, 0
	cfg.PollInterval, cfg.UploadSize = 100*time.Millisecond, 1<<10
	cfg.TelemetryInterval, cfg.CommandInterval = 50*time.Millisecond, 200*time.Millisecond
	cfg.RetryMin, cfg.RetryMax = 50*time.Millisecond, 500*time.Millisecond
	cfg.Logger, cfg.Metrics, cfg.Fleet = quiet, cm, fm

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- fleet.Run(ctx, cfg) }()
	defer func() { cancel(); <-done }()

	connected := func() float64 { return testutil.ToFloat64(fm.DevicesConnected) }
	received := cm.PubSubMessages.WithLabelValues("datagram", "in", "telemetry")
	waitFor(t, 15*time.Second, "all devices connected", func() bool { return connected() == 4 })
	stop()
	// Usually at once. But a device that misses the server's goodbye notices only
	// when QUIC's 45 s idle timeout runs out.
	waitFor(t, 60*time.Second, "all devices counted out", func() bool { return connected() == 0 })
	start(addr)
	waitFor(t, 30*time.Second, "all devices back", func() bool { return connected() == 4 })
	before := testutil.ToFloat64(received)
	waitFor(t, 15*time.Second, "telemetry flowing again", func() bool { return testutil.ToFloat64(received) >= before+20 })
	if got := testutil.ToFloat64(cm.Reconnects); got < 4 {
		t.Errorf("reconnects = %v, want at least one per device", got)
	}
}

func TestRunRejectsBadConfig(t *testing.T) {
	cfg := fleet.Defaults()
	cfg.Metrics = metrics.NewClient("")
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

// histCountLabelled counts samples in the series of name whose label has value.
func histCountLabelled(t *testing.T, reg *prometheus.Registry, name, label, value string) uint64 {
	t.Helper()
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	var n uint64
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() == label && lp.GetValue() == value {
					n += m.GetHistogram().GetSampleCount()
				}
			}
		}
	}
	return n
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
