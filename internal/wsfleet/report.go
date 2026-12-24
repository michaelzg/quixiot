package wsfleet

import (
	"crypto/tls"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"quixiot/internal/tlsutil"
)

// Report summarizes a fleet run.
type Report struct {
	Devices           int
	Elapsed           time.Duration
	PeakConnected     int
	AllConnectedAfter time.Duration // zero if the fleet was never fully connected
	NeverConnected    int
	Sessions          uint64

	DialFailures map[string]uint64
	Reconnects   map[string]uint64
	ChurnDrops   uint64

	MessagesTx, MessagesRx uint64
	BytesTx, BytesRx       uint64

	TelemetrySent, TelemetryAcked, TelemetryUnacked uint64
	// TelemetryUnackedBy splits TelemetryUnacked by how the session ended;
	// TelemetryChurnLost is its "churn" share, cut on purpose by the fleet.
	TelemetryUnackedBy             map[string]uint64
	TelemetryChurnLost             uint64
	Commands                       map[string]uint64
	SiteEventsSent, SiteEventsRecv uint64
	BroadcastsRecv                 uint64
	ErrorsRecv, InvalidRecv        uint64

	TelemetryRTT     LatencySummary
	SiteEventLatency LatencySummary
	BroadcastLatency LatencySummary
	ConnectTotal     LatencySummary
	TCPConnect       LatencySummary
	TLSFull          LatencySummary
	TLSResumed       LatencySummary
	Upgrade          LatencySummary

	Checks []Check
}

// Check is one pass/fail assertion about the run.
type Check struct {
	Name   string
	OK     bool
	Detail string
}

// Passed reports whether every check passed.
func (r Report) Passed() bool {
	for _, c := range r.Checks {
		if !c.OK {
			return false
		}
	}
	return true
}

func (f *Fleet) report(elapsed time.Duration) Report {
	s := &f.stats
	r := Report{
		Devices:            len(f.devices),
		Elapsed:            elapsed,
		PeakConnected:      int(s.peakConnected.Load()),
		Sessions:           s.sessions.Load(),
		DialFailures:       s.dialFailures.Snapshot(),
		Reconnects:         s.reconnects.Snapshot(),
		ChurnDrops:         s.churnDrops.Load(),
		MessagesTx:         s.msgsTx.Load(),
		MessagesRx:         s.msgsRx.Load(),
		BytesTx:            s.bytesTx.Load(),
		BytesRx:            s.bytesRx.Load(),
		TelemetrySent:      s.telemetrySent.Load(),
		TelemetryAcked:     s.telemetryAcked.Load(),
		TelemetryUnacked:   s.telemetryUnacked.Load(),
		TelemetryUnackedBy: s.telemetryUnackedBy.Snapshot(),
		Commands:           s.commands.Snapshot(),
		SiteEventsSent:     s.siteEventsSent.Load(),
		SiteEventsRecv:     s.siteEventsRecv.Load(),
		BroadcastsRecv:     s.broadcastsRecv.Load(),
		ErrorsRecv:         s.errorsRecv.Load(),
		InvalidRecv:        s.invalidRecv.Load(),
		TelemetryRTT:       s.telemetryRTT.Snapshot().Summary(),
		SiteEventLatency:   s.siteLatency.Snapshot().Summary(),
		BroadcastLatency:   s.broadcastLatency.Snapshot().Summary(),
		ConnectTotal:       s.connectTotal.Snapshot().Summary(),
		TCPConnect:         s.tcpConnect.Snapshot().Summary(),
		TLSFull:            s.tlsFull.Snapshot().Summary(),
		TLSResumed:         s.tlsResumed.Snapshot().Summary(),
		Upgrade:            s.upgrade.Snapshot().Summary(),
	}
	if after := s.allConnectedAfter.Load(); after > 0 {
		r.AllConnectedAfter = time.Duration(after)
	}
	for _, d := range f.devices {
		if d.sessions.Load() == 0 {
			r.NeverConnected++
		}
	}

	r.Checks = append(r.Checks, Check{
		Name:   "every device held a session at once",
		OK:     r.PeakConnected == r.Devices,
		Detail: fmt.Sprintf("peak %d/%d, never connected %d", r.PeakConnected, r.Devices, r.NeverConnected),
	})
	r.TelemetryChurnLost = r.TelemetryUnackedBy["churn"]
	// Readings in flight when churn cut a session are lost by design (there
	// is no retransmit), so they are reported but not held against the hub.
	// Every other session ends with a bounded wait for its acks, so a hub
	// that stops acking still fails here.
	expected := r.TelemetrySent - r.TelemetryChurnLost
	ackRatio := 1.0
	if expected > 0 {
		ackRatio = float64(r.TelemetryAcked) / float64(expected)
	}
	detail := fmt.Sprintf("%d/%d acked (%.3f%%)", r.TelemetryAcked, expected, ackRatio*100)
	if n := r.TelemetryUnackedBy["shutdown"]; n > 0 {
		detail += fmt.Sprintf(", %d still awaiting an ack when the fleet stopped (%s grace)", n, drainTimeout)
	}
	if r.TelemetryChurnLost > 0 {
		detail += fmt.Sprintf(", %d more lost when churn cut a session", r.TelemetryChurnLost)
	}
	r.Checks = append(r.Checks, Check{
		Name:   "telemetry acknowledged (>= 99%)",
		OK:     expected > 0 && ackRatio >= 0.99,
		Detail: detail,
	})
	if r.SiteEventsSent > 0 {
		r.Checks = append(r.Checks, Check{
			Name:   "site events relayed to peers",
			OK:     r.SiteEventsRecv > 0,
			Detail: fmt.Sprintf("%d published, %d peer deliveries", r.SiteEventsSent, r.SiteEventsRecv),
		})
	}
	r.Checks = append(r.Checks, Check{
		Name:   "no protocol errors from the server",
		OK:     r.ErrorsRecv == 0 && r.InvalidRecv == 0,
		Detail: fmt.Sprintf("%d error messages, %d undecodable", r.ErrorsRecv, r.InvalidRecv),
	})
	return r
}

// Print writes a human-readable report.
func (r Report) Print(w io.Writer) {
	secs := max(r.Elapsed.Seconds(), 0.001)
	fmt.Fprintln(w)
	fmt.Fprintf(w, "WebSocket fleet report — %d devices, %.1fs\n", r.Devices, r.Elapsed.Seconds())
	fmt.Fprintln(w, strings.Repeat("─", 72))

	all := "never"
	if r.AllConnectedAfter > 0 {
		all = fmtDur(r.AllConnectedAfter)
	}
	fmt.Fprintf(w, "connections   peak %d/%d   all connected after %s   sessions %d   churn drops %d\n",
		r.PeakConnected, r.Devices, all, r.Sessions, r.ChurnDrops)
	fmt.Fprintf(w, "              reconnects %s   dial failures %s\n", fmtCounts(r.Reconnects), fmtCounts(r.DialFailures))
	fmt.Fprintf(w, "connect       %s\n", fmtLatency("total", r.ConnectTotal))
	fmt.Fprintf(w, "              %s\n", fmtLatency("tcp", r.TCPConnect))
	fmt.Fprintf(w, "              %s\n", fmtLatency("tls full", r.TLSFull))
	fmt.Fprintf(w, "              %s\n", fmtLatency("tls resumed", r.TLSResumed))
	fmt.Fprintf(w, "              %s\n", fmtLatency("http upgrade", r.Upgrade))
	fmt.Fprintf(w, "messages      tx %d (%.0f/s, %s)   rx %d (%.0f/s, %s)\n",
		r.MessagesTx, float64(r.MessagesTx)/secs, fmtBytes(r.BytesTx),
		r.MessagesRx, float64(r.MessagesRx)/secs, fmtBytes(r.BytesRx))
	fmt.Fprintf(w, "telemetry     sent %d   acked %d   unacked-at-close %d",
		r.TelemetrySent, r.TelemetryAcked, r.TelemetryUnacked)
	if len(r.TelemetryUnackedBy) > 0 {
		fmt.Fprintf(w, " (%s)", fmtCounts(r.TelemetryUnackedBy))
	}
	fmt.Fprintln(w)
	fmt.Fprintf(w, "              %s\n", fmtLatency("ack rtt", r.TelemetryRTT))
	fmt.Fprintf(w, "commands      %s\n", fmtCounts(r.Commands))
	fmt.Fprintf(w, "site events   published %d   peer deliveries %d\n", r.SiteEventsSent, r.SiteEventsRecv)
	fmt.Fprintf(w, "              %s\n", fmtLatency("publish->peer", r.SiteEventLatency))
	fmt.Fprintf(w, "broadcasts    received %d\n", r.BroadcastsRecv)
	fmt.Fprintf(w, "              %s\n", fmtLatency("server->device", r.BroadcastLatency))
	fmt.Fprintln(w, strings.Repeat("─", 72))
	for _, c := range r.Checks {
		mark := "PASS"
		if !c.OK {
			mark = "FAIL"
		}
		fmt.Fprintf(w, "%s  %-38s %s\n", mark, c.Name, c.Detail)
	}
}

func loadClientPair(paths tlsutil.FleetPaths, n int) (tls.Certificate, error) {
	certFile, keyFile := paths.Client(n)
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("wsfleet: load identity %s: %w (issue more device certs with `make ws-certs WS_CLIENTS=%d`)",
			tlsutil.ClientCN(n), err, n)
	}
	return cert, nil
}

func fmtLatency(label string, s LatencySummary) string {
	if s.Count == 0 {
		return fmt.Sprintf("%-15s n=0", label)
	}
	return fmt.Sprintf("%-15s n=%-7d p50 %-8s p90 %-8s p99 %-8s max %s",
		label, s.Count, fmtDur(s.P50), fmtDur(s.P90), fmtDur(s.P99), fmtDur(s.Max))
}

func fmtCounts(m map[string]uint64) string {
	if len(m) == 0 {
		return "none"
	}
	keys := slices.Sorted(maps.Keys(m))
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s=%d", k, m[k])
	}
	return strings.Join(parts, " ")
}

func fmtDur(d time.Duration) string {
	switch {
	case d <= 0:
		return "-"
	case d < time.Millisecond:
		return fmt.Sprintf("%.2fms", float64(d)/float64(time.Millisecond))
	case d < time.Second:
		return fmt.Sprintf("%.1fms", float64(d)/float64(time.Millisecond))
	default:
		return fmt.Sprintf("%.2fs", d.Seconds())
	}
}

func fmtBytes(n uint64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.2f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}
