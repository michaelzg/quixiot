package wsserver

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/coder/websocket"

	"quixiot/internal/tlsutil"
	"quixiot/internal/wsproto"
)

type testServer struct {
	hub   *Hub
	url   string
	paths tlsutil.FleetPaths
	roots *x509.CertPool
	stop  func()
}

// quiet disables every hub-initiated message so tests read deterministically.
func quiet() Options {
	return Options{
		Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
		CommandRate:       -1,
		BroadcastInterval: -1,
		PingInterval:      -1,
		SummaryEvery:      -1,
	}
}

func startServer(t *testing.T, opts Options) *testServer {
	t.Helper()
	paths, _, err := tlsutil.EnsureFleetPKI(tlsutil.FleetPKIOptions{
		Dir:      t.TempDir(),
		SANs:     []string{"127.0.0.1"},
		Clients:  3,
		ValidFor: time.Hour * 48,
	})
	if err != nil {
		t.Fatal(err)
	}
	tlsConf, err := tlsutil.LoadMutualServerTLS(paths.Server, paths.ServerKey, paths.CA)
	if err != nil {
		t.Fatal(err)
	}
	roots, _ := tlsutil.LoadCertPool(paths.CA)

	hub := New(opts)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := hub.NewHTTPServer(tlsConf)
	go func() { _ = srv.ServeTLS(ln, "", "") }()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		hub.Run(ctx)
		close(done)
	}()
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		<-done
		_ = srv.Close()
	}
	t.Cleanup(stop)
	return &testServer{hub: hub, url: "wss://" + ln.Addr().String() + "/ws", paths: paths, roots: roots, stop: stop}
}

func (ts *testServer) dialTLS(ctx context.Context, conf *tls.Config) (*websocket.Conn, error) {
	conf.ServerName = "127.0.0.1"
	conn, _, err := websocket.Dial(ctx, ts.url, &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: &http.Transport{TLSClientConfig: conf, DisableKeepAlives: true}},
	})
	return conn, err
}

// dial connects as device n and consumes the welcome.
func (ts *testServer) dial(t *testing.T, n int) (*websocket.Conn, *wsproto.Welcome) {
	t.Helper()
	certFile, keyFile := ts.paths.Client(n)
	conf, err := tlsutil.LoadClientIdentityTLS(ts.paths.CA, certFile, keyFile)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := ts.dialTLS(ctx, conf)
	if err != nil {
		t.Fatalf("dial device %d: %v", n, err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	msg := read(t, conn)
	if msg.Type != wsproto.TypeWelcome {
		t.Fatalf("first message = %q, want welcome", msg.Type)
	}
	return conn, msg.Welcome
}

func read(t *testing.T, conn *websocket.Conn) wsproto.Message {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	msg, err := wsproto.Decode(data)
	if err != nil {
		t.Fatalf("decode %s: %v", data, err)
	}
	return msg
}

func readType(t *testing.T, conn *websocket.Conn, want wsproto.Type) wsproto.Message {
	t.Helper()
	for {
		if msg := read(t, conn); msg.Type == want {
			return msg
		}
	}
}

func write(t *testing.T, conn *websocket.Conn, msg wsproto.Message) {
	t.Helper()
	data, err := wsproto.Encode(msg)
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(context.Background(), websocket.MessageText, data); err != nil {
		t.Fatalf("write: %v", err)
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func reading() *wsproto.Reading { return &wsproto.Reading{TempC: 21, Humidity: 40, BatteryPct: 90} }

func TestWelcomeCarriesCertificateIdentity(t *testing.T) {
	opts := quiet()
	opts.SiteSize = 2
	opts.TelemetryInterval = 750 * time.Millisecond
	ts := startServer(t, opts)

	_, w1 := ts.dial(t, 1)
	_, w3 := ts.dial(t, 3)
	if w1.ClientID != "client00001" || w1.Site != "site001" || w1.TelemetryIntervalMS != 750 {
		t.Fatalf("welcome 1 = %+v", w1)
	}
	if w3.ClientID != "client00003" || w3.Site != "site002" || w3.SitePeers != 0 {
		t.Fatalf("welcome 3 = %+v", w3)
	}
	eventually(t, "two active sessions", func() bool { return ts.hub.Active() == 2 })
}

// A restarted fleet numbers readings from 1 again; gaps after that must still
// be counted rather than hidden behind the old, higher sequence.
func TestTelemetryGapsCountedAfterFleetRestart(t *testing.T) {
	h := New(quiet())
	defer h.Close()
	s := &session{id: "client00001", ctx: context.Background(), send: make(chan outbound, 16)}
	for _, id := range []uint64{1, 2, 3, 100, 1, 2, 5} { // gaps: 96, then 2
		h.onTelemetry(s, wsproto.Message{Type: wsproto.TypeTelemetry, ID: id})
	}
	if got := h.Stats().TelemetryGaps; got != 98 {
		t.Fatalf("gaps = %d, want 98", got)
	}
}

func TestTelemetryIsAckedAndGapsCounted(t *testing.T) {
	ts := startServer(t, quiet())
	conn, _ := ts.dial(t, 1)

	for _, id := range []uint64{1, 2, 5} {
		write(t, conn, wsproto.Message{Type: wsproto.TypeTelemetry, ID: id, SentAt: 123, Reading: reading()})
		ack := readType(t, conn, wsproto.TypeAck)
		if ack.ID != id || ack.SentAt != 123 {
			t.Fatalf("ack = %+v, want id %d echoing sent_at", ack, id)
		}
	}
	if got := ts.hub.Stats().TelemetryGaps; got != 2 {
		t.Fatalf("gaps = %d, want 2 (ids 3 and 4 never arrived)", got)
	}
}

func TestSiteEventsRelayToPeersWithServerStampedSender(t *testing.T) {
	opts := quiet()
	opts.SiteSize = 2 // devices 1,2 -> site001; device 3 -> site002
	ts := startServer(t, opts)
	c1, _ := ts.dial(t, 1)
	c2, _ := ts.dial(t, 2)
	c3, _ := ts.dial(t, 3)

	// Device 1 tries to speak for device 2 and for another site.
	write(t, c1, wsproto.Message{
		Type: wsproto.TypeSiteEvent, ID: 7, From: "client00002", Site: "site002", SentAt: 99,
		Event: &wsproto.Event{Kind: "motion"},
	})
	got := readType(t, c2, wsproto.TypeSiteEvent)
	if got.From != "client00001" || got.Site != "site001" || got.ID != 7 || got.SentAt != 99 || got.Event.Kind != "motion" {
		t.Fatalf("relayed event = %+v", got)
	}

	// Neither the sender nor the other site hears it. A telemetry round trip
	// on each proves their queues were drained past any stray event.
	for _, c := range []*websocket.Conn{c1, c3} {
		write(t, c, wsproto.Message{Type: wsproto.TypeTelemetry, ID: 1, Reading: reading()})
		if msg := read(t, c); msg.Type != wsproto.TypeAck {
			t.Fatalf("expected only an ack, got %+v", msg)
		}
	}
	if s := ts.hub.Stats(); s.SiteEventsIn != 1 || s.SiteRelays != 1 {
		t.Fatalf("stats = %+v", s)
	}
}

func TestCommandsRoundTrip(t *testing.T) {
	opts := quiet()
	opts.CommandRate = 200
	ts := startServer(t, opts)
	conn, _ := ts.dial(t, 1)

	for range 3 {
		cmd := readType(t, conn, wsproto.TypeCommand)
		write(t, conn, wsproto.Message{
			Type: wsproto.TypeCommandResult, ID: cmd.ID,
			Result: &wsproto.CommandResult{OK: true},
		})
	}
	eventually(t, "3 command results", func() bool { return ts.hub.Stats().CommandsOK >= 3 })
}

func TestBroadcastReachesEveryDevice(t *testing.T) {
	opts := quiet()
	opts.BroadcastInterval = 50 * time.Millisecond
	ts := startServer(t, opts)
	conns := make([]*websocket.Conn, 0, 3)
	for n := 1; n <= 3; n++ {
		c, _ := ts.dial(t, n)
		conns = append(conns, c)
	}
	for _, c := range conns {
		if msg := readType(t, c, wsproto.TypeBroadcast); msg.Text == "" || msg.SentAt == 0 {
			t.Fatalf("broadcast = %+v", msg)
		}
	}
}

func TestNewerSessionReplacesOlder(t *testing.T) {
	ts := startServer(t, quiet())
	old, _ := ts.dial(t, 1)
	_, _ = ts.dial(t, 1)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, err := old.Read(ctx)
	if got := websocket.CloseStatus(err); got != websocket.StatusPolicyViolation {
		t.Fatalf("old session close status = %v (%v), want policy violation", got, err)
	}
	eventually(t, "one live session", func() bool { return ts.hub.Active() == 1 })
	if got := ts.hub.Stats().Replaced; got != 1 {
		t.Fatalf("replaced = %d, want 1", got)
	}
}

func TestInvalidMessagesGetAnErrorButKeepTheSession(t *testing.T) {
	ts := startServer(t, quiet())
	conn, _ := ts.dial(t, 1)

	if err := conn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"telemetry"}`)); err != nil {
		t.Fatal(err)
	}
	if msg := read(t, conn); msg.Type != wsproto.TypeError {
		t.Fatalf("want error, got %+v", msg)
	}
	// Devices may not send server-only types.
	write(t, conn, wsproto.Message{Type: wsproto.TypeBroadcast, Text: "hi everyone"})
	if msg := read(t, conn); msg.Type != wsproto.TypeError {
		t.Fatalf("want error, got %+v", msg)
	}
	write(t, conn, wsproto.Message{Type: wsproto.TypeTelemetry, ID: 1, Reading: reading()})
	if msg := read(t, conn); msg.Type != wsproto.TypeAck {
		t.Fatalf("session should survive bad input, got %+v", msg)
	}
}

func TestHandshakeRejectsClientsWithoutADeviceCertificate(t *testing.T) {
	ts := startServer(t, quiet())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	anon := &tls.Config{RootCAs: ts.roots, NextProtos: []string{tlsutil.ALPNHTTP1}, MinVersion: tls.VersionTLS13}
	if _, err := ts.dialTLS(ctx, anon); err == nil {
		t.Fatal("dial without a client certificate succeeded")
	}
	eventually(t, "a counted TLS failure", func() bool { return ts.hub.Stats().TLSFailures >= 1 })
	if s := ts.hub.Stats(); s.Accepted != 0 {
		t.Fatalf("accepted = %d, want 0", s.Accepted)
	}
}

func TestShutdownSendsGoingAway(t *testing.T) {
	ts := startServer(t, quiet())
	conn, _ := ts.dial(t, 1)

	readErr := make(chan error, 1)
	go func() {
		_, _, err := conn.Read(context.Background())
		readErr <- err
	}()
	ts.stop()
	select {
	case err := <-readErr:
		if got := websocket.CloseStatus(err); got != websocket.StatusGoingAway {
			t.Fatalf("close status = %v (%v), want going away", got, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("device never saw the shutdown")
	}
	if ts.hub.Active() != 0 {
		t.Fatalf("active = %d after shutdown", ts.hub.Active())
	}
}

func TestDisconnectReasonCoversEveryCause(t *testing.T) {
	for _, err := range []error{errPeerClosed, errConnectionLost, errPingTimeout, errWriteFailed, errReplaced, errShutdown} {
		if disconnectReason(err) == "other" {
			t.Errorf("%v maps to other", err)
		}
	}
	if got := disconnectReason(errors.New("x")); got != "other" {
		t.Errorf("unknown cause = %q", got)
	}
}

func TestSiteFor(t *testing.T) {
	cases := []struct {
		n, size int
		want    string
	}{
		{1, 50, "site001"}, {50, 50, "site001"}, {51, 50, "site002"}, {1000, 50, "site020"}, {7, 0, "site007"},
	}
	for _, c := range cases {
		if got := SiteFor(c.n, c.size); got != c.want {
			t.Errorf("SiteFor(%d, %d) = %q, want %q", c.n, c.size, got, c.want)
		}
	}
}

func TestParseCommandMix(t *testing.T) {
	mix, err := ParseCommandMix("read_sensor=3, reboot=1 ,locate=0")
	if err != nil {
		t.Fatal(err)
	}
	if len(mix) != 3 || mixTotal(mix) != 4 || mix[1].Name != wsproto.CommandReboot {
		t.Fatalf("mix = %+v", mix)
	}
	for _, bad := range []string{"", "reboot", "reboot=x", "reboot=-1", "dance=3", "locate=0"} {
		if _, err := ParseCommandMix(bad); err == nil {
			t.Errorf("ParseCommandMix(%q) accepted", bad)
		}
	}
	// Only positively weighted commands are ever picked.
	h := New(Options{CommandMix: []CommandWeight{{wsproto.CommandLocate, 0}, {wsproto.CommandReboot, 1}}})
	for range 200 {
		if got := h.pickCommand().Name; got != wsproto.CommandReboot {
			t.Fatalf("picked %q from a reboot-only mix", got)
		}
	}
}

// TestWelcomeIsAlwaysFirst reconnects repeatedly while the hub floods
// commands and broadcasts: nothing may reach a session ahead of its welcome
// (dial fails the test if the first message is anything else).
func TestWelcomeIsAlwaysFirst(t *testing.T) {
	opts := quiet()
	opts.CommandRate = 20000
	opts.BroadcastInterval = time.Millisecond
	ts := startServer(t, opts)
	for range 40 {
		for n := 1; n <= 3; n++ {
			conn, _ := ts.dial(t, n)
			_ = conn.CloseNow()
		}
	}
}
