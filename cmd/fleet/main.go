// Command fleet runs a fleet of simulated QUIC devices against cmd/server,
// normally through cmd/proxy.
//
// Every device is a goroutine with its own QUIC connection (and UDP socket),
// so the proxy impairs each device's link separately; see internal/fleet.
// All devices share one metrics registry: a thousand devices are one
// Prometheus target, and the client_* series add up across the fleet.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"quixiot/internal/fleet"
	"quixiot/internal/logging"
	"quixiot/internal/metrics"
	"quixiot/internal/sysutil"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("fleet", flag.ContinueOnError)
	def := fleet.Defaults()

	serverURL := fs.String("server-url", def.ServerURL, "HTTP/3 server base URL (point it at the proxy)")
	caFile := fs.String("ca-file", def.CAFile, "CA certificate PEM path")
	count := fs.Int("count", def.Count, "number of devices (one QUIC connection each)")
	firstDevice := fs.Int("first-device", def.FirstDevice, "first device number, to split IDs across fleet processes")
	siteSize := fs.Int("site-size", def.SiteSize, "devices per site")
	ramp := fs.Duration("ramp", def.Ramp, "spread device start-up over this long (0 = all at once)")
	pollInterval := fs.Duration("poll-interval", def.PollInterval, "time between state polls per device")
	uploadInterval := fs.Duration("upload-interval", def.UploadInterval, "time between uploads per device")
	uploadSize := fs.Int64("upload-size", def.UploadSize, "bytes per upload")
	telemetryInterval := fs.Duration("telemetry-interval", def.TelemetryInterval, "time between telemetry datagrams per device")
	commandInterval := fs.Duration("command-interval", def.CommandInterval, "time between command messages per device")
	payloadSize := fs.Int("pubsub-payload-size", def.PayloadSize, "bytes per pubsub message")
	retryMin := fs.Duration("retry-min", def.RetryMin, "first wait before a device redials")
	retryMax := fs.Duration("retry-max", def.RetryMax, "longest wait before a device redials")
	metricsAddr := fs.String("metrics-addr", "127.0.0.1:9106", "Prometheus metrics listen address (plain HTTP, empty disables)")
	logLevel := fs.String("log-level", "info", "log level: debug|info|warn|error")
	deviceLogs := fs.Bool("device-logs", false, "also log every device's role events (noisy at fleet scale)")
	logFile := fs.String("log-file", "", "write JSON logs to a rotating file instead of stderr")
	logMaxBytes := fs.Int64("log-max-bytes", logging.DefaultFileMaxBytes, "max bytes per log file when --log-file is set")
	logMaxFiles := fs.Int("log-max-files", logging.DefaultFileMaxFiles, "max retained log files including the active file")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if *count <= 0 {
		return fmt.Errorf("fleet: count must be positive")
	}
	if *ramp < 0 {
		return fmt.Errorf("fleet: ramp must be non-negative")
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

	// Each device holds one UDP socket; leave headroom for redials and the runtime.
	if limit, ok := sysutil.OpenFileLimit(); ok && limit < uint64(*count)+64 {
		log.Warn("open file limit is below the fleet size; some devices will fail to dial",
			"limit", limit, "devices", *count, "hint", "raise it with `ulimit -n`")
	}

	clientMetrics := metrics.NewClient()
	cfg := def
	cfg.ServerURL, cfg.CAFile = *serverURL, *caFile
	cfg.Count, cfg.FirstDevice, cfg.SiteSize, cfg.Ramp = *count, *firstDevice, *siteSize, *ramp
	cfg.PollInterval, cfg.UploadInterval, cfg.UploadSize = *pollInterval, *uploadInterval, *uploadSize
	cfg.TelemetryInterval, cfg.CommandInterval, cfg.PayloadSize = *telemetryInterval, *commandInterval, *payloadSize
	cfg.RetryMin, cfg.RetryMax = *retryMin, *retryMax
	cfg.Logger = log
	if *deviceLogs {
		cfg.DeviceLogger = log
	}
	cfg.Metrics = clientMetrics
	cfg.Fleet = metrics.NewFleet(clientMetrics.Registry)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := metrics.ServePlain(ctx, *metricsAddr, clientMetrics.Registry, log); err != nil {
		return err
	}
	log.Info("fleet starting", "devices", *count, "sites", (*count+*siteSize-1) / *siteSize,
		"server_url", *serverURL, "ramp", ramp.String(), "metrics_addr", *metricsAddr)
	return fleet.Run(ctx, cfg)
}
