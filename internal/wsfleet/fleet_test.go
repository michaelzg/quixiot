package wsfleet

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"math"
	"net"
	"strings"
	"testing"
	"time"

	"quixiot/internal/tlsutil"
	"quixiot/internal/wsserver"
)

func TestLatencyHistQuantiles(t *testing.T) {
	var h latencyHist
	// 1..1000 µs uniformly: p50 ≈ 500 µs, p99 ≈ 990 µs.
	for i := 1; i <= 1000; i++ {
		h.Observe(time.Duration(i) * time.Microsecond)
	}
	s := h.Snapshot()
	if s.Count() != 1000 {
		t.Fatalf("count = %d", s.Count())
	}
	within := func(got, want time.Duration) bool {
		return math.Abs(float64(got-want))/float64(want) <= 0.06 // one bucket is ~9% wide
	}
	if p50 := s.Quantile(0.5); !within(p50, 500*time.Microsecond) {
		t.Errorf("p50 = %v", p50)
	}
	if p99 := s.Quantile(0.99); !within(p99, 990*time.Microsecond) {
		t.Errorf("p99 = %v", p99)
	}
	if s.Summary().Max != time.Millisecond {
		t.Errorf("max = %v", s.Summary().Max)
	}

	// Windowing: only the new observations show up in the difference.
	prev := s
	for range 100 {
		h.Observe(50 * time.Millisecond)
	}
	w := h.Snapshot().Sub(prev)
	if w.Count() != 100 || !within(w.Quantile(0.5), 50*time.Millisecond) {
		t.Errorf("window count %d p50 %v", w.Count(), w.Quantile(0.5))
	}

	var empty histSnapshot
	if empty.Quantile(0.99) != 0 {
		t.Error("empty histogram should report 0")
	}
	if bucketOf(0) != 0 || bucketOf(time.Hour) != histBuckets-1 {
		t.Error("out-of-range values must clamp")
	}
}

// runFleet runs a small, fast fleet against a real hub over mutual TLS and
// returns both sides' view once every session has ended.
func runFleet(t *testing.T, devices int, hubOpts wsserver.Options, fleetOpts Options) (Report, wsserver.Stats) {
	t.Helper()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))

	certDir := t.TempDir()
	if _, _, err := tlsutil.EnsureFleetPKI(tlsutil.FleetPKIOptions{
		Dir: certDir, SANs: []string{"127.0.0.1"}, Clients: devices, ValidFor: 48 * time.Hour,
	}); err != nil {
		t.Fatal(err)
	}
	paths := tlsutil.FleetPathsIn(certDir)
	tlsConf, err := tlsutil.LoadMutualServerTLS(paths.Server, paths.ServerKey, paths.CA)
	if err != nil {
		t.Fatal(err)
	}

	hubOpts.Logger = quiet
	hubOpts.SummaryEvery = -1
	hub := wsserver.New(hubOpts)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := hub.NewHTTPServer(tlsConf)
	go func() { _ = srv.ServeTLS(ln, "", "") }()
	hubCtx, stopHub := context.WithCancel(context.Background())
	hubDone := make(chan struct{})
	go func() {
		hub.Run(hubCtx)
		close(hubDone)
	}()
	defer func() {
		stopHub()
		<-hubDone
		_ = srv.Close()
	}()

	var out bytes.Buffer
	fleetOpts.URL = "wss://" + ln.Addr().String() + "/ws"
	fleetOpts.CertDir = certDir
	fleetOpts.Count = devices
	fleetOpts.Logger = quiet
	fleetOpts.Out = &out
	fleet, err := New(fleetOpts)
	if err != nil {
		t.Fatal(err)
	}
	r := fleet.Run(context.Background())
	r.Print(&out)
	t.Log("\n" + out.String())
	if !strings.Contains(out.String(), "connected") {
		t.Errorf("no progress lines printed")
	}

	deadline := time.Now().Add(5 * time.Second)
	for hub.Active() > 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	s := hub.Stats()
	if s.Active != 0 {
		t.Fatalf("hub still has %d sessions", s.Active)
	}
	return r, s
}

func mustMix(t *testing.T, s string) []wsserver.CommandWeight {
	t.Helper()
	mix, err := wsserver.ParseCommandMix(s)
	if err != nil {
		t.Fatal(err)
	}
	return mix
}

// TestFleetChurnAgainstHub drops random devices every 250 ms and checks that
// the fleet still reaches full concurrency, keeps every interaction flowing,
// and that hub and fleet tell the same story.
func TestFleetChurnAgainstHub(t *testing.T) {
	if testing.Short() {
		t.Skip("end-to-end fleet run")
	}
	r, s := runFleet(t, 24,
		wsserver.Options{
			SiteSize:          6,
			TelemetryInterval: 40 * time.Millisecond,
			CommandRate:       150,
			CommandMix:        mustMix(t, "read_sensor=2,locate=1,set_interval=1"),
			BroadcastInterval: 150 * time.Millisecond,
			PingInterval:      100 * time.Millisecond,
		},
		Options{
			Ramp:           200 * time.Millisecond,
			SiteEventEvery: 150 * time.Millisecond,
			ChurnEvery:     250 * time.Millisecond,
			Duration:       3 * time.Second,
			ReportEvery:    time.Second,
		})

	if !r.Passed() {
		t.Fatalf("report checks failed")
	}
	if r.ChurnDrops == 0 || r.Reconnects["churn"] == 0 {
		t.Fatalf("churn did not exercise reconnects: drops %d reconnects %v", r.ChurnDrops, r.Reconnects)
	}
	if r.TLSResumed.Count == 0 {
		t.Fatalf("reconnects never resumed a TLS session")
	}
	if r.Commands["read_sensor"] == 0 || r.Commands["set_interval"] == 0 || r.BroadcastsRecv == 0 || r.SiteEventsRecv == 0 {
		t.Fatalf("missing interactions: commands %v broadcasts %d site events %d", r.Commands, r.BroadcastsRecv, r.SiteEventsRecv)
	}
	if s.Pings == 0 || s.CommandsOK == 0 {
		t.Fatalf("hub: pings %d commands ok %d", s.Pings, s.CommandsOK)
	}

	// A successful write only means the kernel took the bytes: a churned
	// device drops its socket with messages still in flight, in either
	// direction. So a receiver may count a little less than its sender —
	// never more, and never more than a few messages per abrupt drop. The
	// same goes for sessions: an upgrade the hub accepted just as the run
	// ended may never have reached its device.
	slack := 8 * r.ChurnDrops
	inFlight := func(what string, sent, received uint64) {
		t.Helper()
		if received > sent || sent-received > slack {
			t.Errorf("%s: sent %d, received %d (allowed in flight at churn: %d)", what, sent, received, slack)
		}
	}
	inFlight("sessions (hub accepted, fleet welcomed)", s.Accepted, r.Sessions)
	inFlight("device -> hub messages", r.MessagesTx, s.MessagesIn)
	inFlight("device -> hub telemetry", r.TelemetrySent, s.Telemetry)
	inFlight("hub -> device messages", s.MessagesOut, r.MessagesRx)
	// SiteRelays counts enqueues, so it also includes relays still queued
	// for a session that then ended.
	inFlight("site relays", s.SiteRelays, r.SiteEventsRecv)
	if s.TLSFailures != 0 || s.SendDrops != 0 {
		t.Errorf("tls failures %d drops %d", s.TLSFailures, s.SendDrops)
	}
}

// TestFleetRebootsAgainstHub sends nothing but reboot commands: every device
// that gets one must answer, close cleanly, and come back.
func TestFleetRebootsAgainstHub(t *testing.T) {
	if testing.Short() {
		t.Skip("end-to-end fleet run")
	}
	r, s := runFleet(t, 12,
		wsserver.Options{
			TelemetryInterval: 50 * time.Millisecond,
			CommandRate:       10,
			CommandMix:        mustMix(t, "reboot=1"),
			BroadcastInterval: -1,
			PingInterval:      -1,
		},
		Options{
			Ramp:        100 * time.Millisecond,
			Duration:    3 * time.Second,
			ReportEvery: time.Second,
		})

	if r.NeverConnected != 0 {
		t.Fatalf("%d devices never connected", r.NeverConnected)
	}
	if r.Commands["reboot"] == 0 || r.Reconnects["reboot"] == 0 {
		t.Fatalf("no reboots: commands %v reconnects %v", r.Commands, r.Reconnects)
	}
	// Reboots answer before closing, so the hub never loses one to the close.
	if s.CommandsOK == 0 || s.CommandsAbandoned > 1 {
		t.Fatalf("hub: commands ok %d abandoned %d", s.CommandsOK, s.CommandsAbandoned)
	}
	if r.Sessions <= uint64(r.Devices) {
		t.Fatalf("sessions %d: rebooted devices did not reconnect", r.Sessions)
	}
}

func TestNewFailsClearlyWithoutCerts(t *testing.T) {
	_, err := New(Options{URL: "wss://127.0.0.1:1/ws", CertDir: t.TempDir(), Count: 1})
	if err == nil || !strings.Contains(err.Error(), "make ws-certs") {
		t.Fatalf("want a hint to run make ws-certs, got %v", err)
	}

	certDir := t.TempDir()
	if _, _, err := tlsutil.EnsureFleetPKI(tlsutil.FleetPKIOptions{
		Dir: certDir, SANs: []string{"127.0.0.1"}, Clients: 2, ValidFor: time.Hour * 48,
	}); err != nil {
		t.Fatal(err)
	}
	_, err = New(Options{URL: "wss://127.0.0.1:1/ws", CertDir: certDir, Count: 3})
	if err == nil || !strings.Contains(err.Error(), "client00003") {
		t.Fatalf("want an error naming the missing device cert, got %v", err)
	}
}

// TestTelemetryCheckExcludesOnlyChurnLosses pins down the ack check: readings
// lost when churn cut a session are reported but forgiven; readings left
// unacked anywhere else count against the hub.
func TestTelemetryCheckExcludesOnlyChurnLosses(t *testing.T) {
	check := func(sent, acked, unacked, churnLost uint64) Check {
		t.Helper()
		f := &Fleet{}
		f.stats.telemetrySent.Store(sent)
		f.stats.telemetryAcked.Store(acked)
		f.stats.telemetryUnacked.Store(unacked)
		f.stats.telemetryUnackedBy = newCounterSet("churn", "shutdown")
		f.stats.telemetryUnackedBy.Add("churn", churnLost)
		f.stats.telemetryUnackedBy.Add("shutdown", unacked-churnLost)
		for _, c := range f.report(time.Second).Checks {
			if strings.HasPrefix(c.Name, "telemetry acknowledged") {
				return c
			}
		}
		t.Fatal("no telemetry check in report")
		return Check{}
	}
	for _, tc := range []struct {
		name                            string
		sent, acked, unacked, churnLost uint64
		ok                              bool
	}{
		{"all acked", 1000, 1000, 0, 0, true},
		{"5% lost to churn only", 1000, 950, 50, 50, true},
		{"2% lost on clean session ends", 1000, 980, 20, 0, false},
		{"hub never acks, churn hid some", 1000, 0, 1000, 600, false},
		{"everything lost to churn", 10, 0, 10, 10, false},
		{"nothing sent", 0, 0, 0, 0, false},
	} {
		if c := check(tc.sent, tc.acked, tc.unacked, tc.churnLost); c.OK != tc.ok {
			t.Errorf("%s: OK = %v, want %v (%s)", tc.name, c.OK, tc.ok, c.Detail)
		}
	}
}
