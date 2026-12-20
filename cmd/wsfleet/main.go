// Command wsfleet runs a fleet of simulated devices against cmd/wsserver.
//
// Every device is a goroutine with its own client certificate and its own
// TCP + TLS connection; see internal/wsfleet. Progress lines and the final
// report go to stdout, JSON logs to stderr (or --log-file).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"quixiot/internal/logging"
	"quixiot/internal/metrics"
	"quixiot/internal/sysutil"
	"quixiot/internal/wsfleet"
)

// errChecksFailed makes a timed run usable as a pass/fail gate.
var errChecksFailed = errors.New("wsfleet: report checks failed")

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("wsfleet", flag.ContinueOnError)

	serverURL := fs.String("server-url", "wss://127.0.0.1:8443/ws", "wss:// endpoint of cmd/wsserver")
	certDir := fs.String("cert-dir", "var/certs/ws", "fleet PKI directory (ca.pem, clients/clientNNNNN.pem|.key)")
	count := fs.Int("count", 1000, "number of devices (one WebSocket each)")
	firstDevice := fs.Int("first-device", 1, "first device number, to split IDs across fleet processes")
	ramp := fs.Duration("ramp", 10*time.Second, "spread device start-up over this long (0 = all at once)")
	siteEventEvery := fs.Duration("site-event-every", 30*time.Second, "mean time between site events per device (0 disables)")
	churnEvery := fs.Duration("churn-every", 0, "abruptly drop one random connected device this often (0 disables)")
	duration := fs.Duration("duration", 0, "stop after this long and exit non-zero if report checks fail (0 = until Ctrl-C)")
	reportEvery := fs.Duration("report-every", 5*time.Second, "progress line period (0 disables)")
	metricsAddr := fs.String("metrics-addr", "127.0.0.1:9108", "Prometheus metrics listen address (plain HTTP, empty disables)")
	logLevel := fs.String("log-level", "info", "log level: debug|info|warn|error")
	logFile := fs.String("log-file", "", "write JSON logs to a rotating file instead of stderr")
	logMaxBytes := fs.Int64("log-max-bytes", logging.DefaultFileMaxBytes, "max bytes per log file when --log-file is set")
	logMaxFiles := fs.Int("log-max-files", logging.DefaultFileMaxFiles, "max retained log files including the active file")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if *count <= 0 {
		return fmt.Errorf("wsfleet: count must be positive")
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

	// Each device needs one socket; leave headroom for the metrics listener,
	// in-flight redials, and the runtime.
	if limit, ok := sysutil.OpenFileLimit(); ok && limit < uint64(*count)+64 {
		log.Warn("open file limit is below the fleet size; some devices will fail to dial",
			"limit", limit, "devices", *count, "hint", "raise it with `ulimit -n`")
	}

	report := *reportEvery
	if report == 0 {
		report = -1
	}
	fleetMetrics := metrics.NewWSFleet()
	fleet, err := wsfleet.New(wsfleet.Options{
		URL:            *serverURL,
		CertDir:        *certDir,
		Count:          *count,
		FirstDevice:    *firstDevice,
		Ramp:           *ramp,
		SiteEventEvery: *siteEventEvery,
		ChurnEvery:     *churnEvery,
		Duration:       *duration,
		ReportEvery:    report,
		Logger:         log,
		Metrics:        fleetMetrics,
		Out:            os.Stdout,
	})
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := metrics.ServePlain(ctx, *metricsAddr, fleetMetrics.Registry, log); err != nil {
		return err
	}

	r := fleet.Run(ctx)
	r.Print(os.Stdout)
	if *duration > 0 && !r.Passed() {
		return errChecksFailed
	}
	return nil
}
