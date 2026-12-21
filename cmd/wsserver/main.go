// Command wsserver is the wss:// hub for the simulated WebSocket fleet.
//
// Every device connects over its own TCP + TLS 1.3 connection and must present
// a client certificate issued by the fleet CA; its identity is the certificate
// CN (client00001, ...). --gen-certs creates or extends that PKI and exits.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"quixiot/internal/logging"
	"quixiot/internal/metrics"
	"quixiot/internal/sysutil"
	"quixiot/internal/tlsutil"
	"quixiot/internal/wsserver"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runContext(ctx, args)
}

// runContext is run with the shutdown signal as a context, so tests can stop
// the server without signalling the test process.
func runContext(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("wsserver", flag.ContinueOnError)

	addr := fs.String("addr", "127.0.0.1:8443", "wss:// listen address (TCP)")
	certDir := fs.String("cert-dir", "var/certs/ws", "fleet PKI directory (ca.pem, server.pem, clients/...)")
	metricsAddr := fs.String("metrics-addr", "127.0.0.1:9107", "Prometheus metrics listen address (plain HTTP, empty disables)")
	siteSize := fs.Int("site-size", 50, "devices per site; site events fan out to the other members")
	telemetryInterval := fs.Duration("telemetry-interval", time.Second, "telemetry cadence advertised to devices in the welcome")
	commandRate := fs.Float64("command-rate", 20, "fleet-wide server-initiated commands per second (0 disables)")
	commandMix := fs.String("command-mix", "read_sensor=50,locate=25,set_interval=24,reboot=1", "relative weights of server commands (reboot makes a device drop and redial)")
	commandTimeout := fs.Duration("command-timeout", 10*time.Second, "how long to wait for a command result")
	broadcastInterval := fs.Duration("broadcast-interval", 10*time.Second, "fleet-wide broadcast period (0 disables)")
	pingInterval := fs.Duration("ping-interval", 15*time.Second, "per-session WebSocket ping period (0 disables)")
	sendQueue := fs.Int("send-queue", 256, "per-session outbound queue length; overflow is dropped and counted")
	summaryEvery := fs.Duration("summary-every", 10*time.Second, "summary log period (0 disables)")
	logLevel := fs.String("log-level", "info", "log level: debug|info|warn|error")
	logFile := fs.String("log-file", "", "write JSON logs to a rotating file instead of stderr")
	logMaxBytes := fs.Int64("log-max-bytes", logging.DefaultFileMaxBytes, "max bytes per log file when --log-file is set")
	logMaxFiles := fs.Int("log-max-files", logging.DefaultFileMaxFiles, "max retained log files including the active file")

	genCerts := fs.Bool("gen-certs", false, "create or extend the fleet PKI in --cert-dir and exit")
	clients := fs.Int("clients", 1000, "with --gen-certs: device certs client00001..clientNNNNN to ensure")
	sans := fs.String("sans", "127.0.0.1,localhost,::1", "with --gen-certs: comma-separated server SANs")
	validFor := fs.Duration("cert-valid-for", 365*24*time.Hour, "with --gen-certs: validity of newly issued leaves (a new CA gets 10x, capped 10y)")
	forceCerts := fs.Bool("force-certs", false, "with --gen-certs: discard the existing CA and reissue everything")

	if err := fs.Parse(args); err != nil {
		return err
	}

	log, err := logging.New(logging.Options{
		Level:    *logLevel,
		File:     *logFile,
		MaxBytes: *logMaxBytes,
		MaxFiles: *logMaxFiles,
	})
	if err != nil {
		return err
	}
	logging.SetDefault(log)

	if *genCerts {
		start := time.Now()
		paths, report, err := tlsutil.EnsureFleetPKI(tlsutil.FleetPKIOptions{
			Dir:      *certDir,
			SANs:     splitList(*sans),
			Clients:  *clients,
			ValidFor: *validFor,
			Force:    *forceCerts,
		})
		if err != nil {
			return err
		}
		first, last := "-", "-"
		if *clients > 0 {
			first, last = tlsutil.ClientCN(1), tlsutil.ClientCN(*clients)
		}
		log.Info("fleet pki ready",
			"dir", paths.Dir,
			"ca", paths.CA,
			"ca_created", report.CACreated,
			"server", paths.Server,
			"server_issued", report.ServerIssued,
			"client_dir", paths.ClientDir,
			"clients", *clients,
			"first", first,
			"last", last,
			"clients_issued", report.ClientsIssued,
			"clients_reused", report.ClientsReused,
			"took", time.Since(start).Round(time.Millisecond).String(),
		)
		return nil
	}

	mix, err := wsserver.ParseCommandMix(*commandMix)
	if err != nil {
		return err
	}
	paths := tlsutil.FleetPathsIn(*certDir)
	tlsConf, err := tlsutil.LoadMutualServerTLS(paths.Server, paths.ServerKey, paths.CA)
	if err != nil {
		return fmt.Errorf("wsserver: %w (generate the fleet PKI with `make ws-certs`)", err)
	}

	// Flags use 0 for "off"; hub Options use 0 for "default" and <0 for "off".
	off := func(d time.Duration) time.Duration {
		if d == 0 {
			return -1
		}
		return d
	}
	rate := *commandRate
	if rate == 0 {
		rate = -1
	}
	serverMetrics := metrics.NewWSServer()
	hub := wsserver.New(wsserver.Options{
		Logger:            log,
		Metrics:           serverMetrics,
		SiteSize:          *siteSize,
		TelemetryInterval: *telemetryInterval,
		CommandRate:       rate,
		CommandMix:        mix,
		CommandTimeout:    *commandTimeout,
		BroadcastInterval: off(*broadcastInterval),
		PingInterval:      off(*pingInterval),
		SendQueue:         *sendQueue,
		SummaryEvery:      off(*summaryEvery),
	})

	if err := metrics.ServePlain(ctx, *metricsAddr, serverMetrics.Registry, log); err != nil {
		return err
	}
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		return fmt.Errorf("wsserver: listen %s: %w", *addr, err)
	}
	srv := hub.NewHTTPServer(tlsConf)
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.ServeTLS(ln, "", "") }()

	nofile, _ := sysutil.OpenFileLimit()
	log.Info("ws server listening",
		"url", "wss://"+ln.Addr().String()+"/ws",
		"cert_dir", *certDir,
		"client_auth", "require-and-verify (fleet CA)",
		"metrics_addr", *metricsAddr,
		"site_size", *siteSize,
		"telemetry_interval", telemetryInterval.String(),
		"command_rate", *commandRate,
		"command_mix", *commandMix,
		"broadcast_interval", broadcastInterval.String(),
		"ping_interval", pingInterval.String(),
		"open_file_limit", nofile,
	)

	// The hub gets its own context so shutdown can be ordered: stop
	// accepting first, then tell devices to go away. The other way round, a
	// device redials at once into a server that is leaving and burns a full
	// TLS handshake on a 503.
	hubCtx, stopHub := context.WithCancel(context.Background())
	defer stopHub()
	hubDone := make(chan struct{})
	go func() {
		hub.Run(hubCtx) // returns after closing every session
		close(hubDone)
	}()

	select {
	case <-ctx.Done():
	case err := <-serveErr:
		stopHub()
		<-hubDone
		return fmt.Errorf("wsserver: serve: %w", err)
	}
	// Shutdown closes the listener at once; it neither waits for nor closes
	// hijacked (WebSocket) connections, which the hub then closes itself.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Warn("ws server shutdown", "error", err)
	}
	stopHub()
	<-hubDone
	logFinal(log, hub.Stats())
	return nil
}

func logFinal(log *slog.Logger, s wsserver.Stats) {
	log.Info("ws server final",
		"accepted", s.Accepted,
		"replaced", s.Replaced,
		"forbidden", s.Forbidden,
		"tls_failures", s.TLSFailures,
		"messages_in", s.MessagesIn,
		"messages_out", s.MessagesOut,
		"bytes_in", s.BytesIn,
		"bytes_out", s.BytesOut,
		"telemetry", s.Telemetry,
		"telemetry_gaps", s.TelemetryGaps,
		"commands_sent", s.CommandsSent,
		"commands_ok", s.CommandsOK,
		"commands_err", s.CommandsErr,
		"commands_timed_out", s.CommandsTimedOut,
		"commands_abandoned", s.CommandsAbandoned,
		"site_events_in", s.SiteEventsIn,
		"site_relays", s.SiteRelays,
		"broadcasts", s.Broadcasts,
		"broadcast_deliveries", s.BroadcastDeliveries,
		"pings", s.Pings,
		"send_drops", s.SendDrops,
	)
}

func splitList(s string) []string {
	var out []string
	for _, tok := range strings.Split(s, ",") {
		if tok = strings.TrimSpace(tok); tok != "" {
			out = append(out, tok)
		}
	}
	return out
}
