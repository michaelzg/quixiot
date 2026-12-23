package main

import (
	"context"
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

	"github.com/prometheus/client_golang/prometheus"

	"quixiot/internal/client"
	"quixiot/internal/config"
	"quixiot/internal/logging"
	"quixiot/internal/metrics"
	"quixiot/internal/roles"
)

type clientConfig struct {
	ServerURL         string        `yaml:"server_url"`
	CAFile            string        `yaml:"ca_file"`
	Transport         string        `yaml:"transport"`
	ClientID          string        `yaml:"client_id"`
	Role              string        `yaml:"role"`
	PollInterval      time.Duration `yaml:"poll_interval"`
	UploadInterval    time.Duration `yaml:"upload_interval"`
	UploadSize        int64         `yaml:"upload_size"`
	TelemetryInterval time.Duration `yaml:"telemetry_interval"`
	CommandInterval   time.Duration `yaml:"command_interval"`
	PubSubPayloadSize int           `yaml:"pubsub_payload_size"`
	TelemetryTopic    string        `yaml:"telemetry_topic"`
	CommandTopic      string        `yaml:"command_topic"`
	SubscribeTopics   string        `yaml:"subscribe_topics"`
	MetricsAddr       string        `yaml:"metrics_addr"`
	LogLevel          string        `yaml:"log_level"`
	LogFile           string        `yaml:"log_file"`
	LogMaxBytes       int64         `yaml:"log_max_bytes"`
	LogMaxFiles       int           `yaml:"log_max_files"`
}

func defaults() clientConfig {
	return clientConfig{
		ServerURL:         "https://localhost:4444",
		CAFile:            "var/certs/ca.pem",
		Transport:         metrics.TransportQUIC,
		ClientID:          "client-local",
		Role:              "poller",
		PollInterval:      5 * time.Second,
		UploadInterval:    30 * time.Second,
		UploadSize:        1 << 20,
		TelemetryInterval: 2 * time.Second,
		CommandInterval:   7 * time.Second,
		PubSubPayloadSize: 256,
		MetricsAddr:       "",
		LogLevel:          "info",
		LogMaxBytes:       logging.DefaultFileMaxBytes,
		LogMaxFiles:       logging.DefaultFileMaxFiles,
	}
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("client", flag.ContinueOnError)
	def := defaults()

	cfgPath := fs.String("config", "", "YAML config file (optional)")
	serverURL := fs.String("server-url", def.ServerURL, "server base URL")
	caFile := fs.String("ca-file", def.CAFile, "CA certificate PEM path")
	transport := fs.String("transport", def.Transport, "transport: quic (HTTP/3 + WebTransport), h2 (one TLS TCP connection) or h1 (three TLS TCP connections)")
	clientID := fs.String("client-id", def.ClientID, "logical client ID")
	role := fs.String("role", def.Role, "client role: poller|uploader|publisher|subscriber|mixed")
	pollInterval := fs.Duration("poll-interval", def.PollInterval, "poll interval for role=poller")
	uploadInterval := fs.Duration("upload-interval", def.UploadInterval, "upload interval for role=uploader")
	uploadSize := fs.Int64("upload-size", def.UploadSize, "upload size in bytes for role=uploader")
	telemetryInterval := fs.Duration("telemetry-interval", def.TelemetryInterval, "telemetry publish interval for role=publisher")
	commandInterval := fs.Duration("command-interval", def.CommandInterval, "command publish interval for role=publisher")
	pubsubPayloadSize := fs.Int("pubsub-payload-size", def.PubSubPayloadSize, "pubsub payload size in bytes for role=publisher")
	telemetryTopic := fs.String("telemetry-topic", def.TelemetryTopic, "override telemetry topic for pubsub roles")
	commandTopic := fs.String("command-topic", def.CommandTopic, "override command topic for pubsub roles")
	subscribeTopics := fs.String("subscribe-topics", def.SubscribeTopics, "comma-separated topic list for role=subscriber (defaults to telemetry+command topics)")
	metricsAddr := fs.String("metrics-addr", def.MetricsAddr, "Prometheus metrics listen address")
	logLevel := fs.String("log-level", def.LogLevel, "log level: debug|info|warn|error")
	logFile := fs.String("log-file", def.LogFile, "write JSON logs to a rotating file instead of stderr")
	logMaxBytes := fs.Int64("log-max-bytes", def.LogMaxBytes, "max bytes per log file when --log-file is set")
	logMaxFiles := fs.Int("log-max-files", def.LogMaxFiles, "max retained log files including the active file")

	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg := def
	if err := config.LoadFile(*cfgPath, &cfg); err != nil {
		return err
	}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "server-url":
			cfg.ServerURL = *serverURL
		case "ca-file":
			cfg.CAFile = *caFile
		case "transport":
			cfg.Transport = *transport
		case "client-id":
			cfg.ClientID = *clientID
		case "role":
			cfg.Role = *role
		case "poll-interval":
			cfg.PollInterval = *pollInterval
		case "upload-interval":
			cfg.UploadInterval = *uploadInterval
		case "upload-size":
			cfg.UploadSize = *uploadSize
		case "telemetry-interval":
			cfg.TelemetryInterval = *telemetryInterval
		case "command-interval":
			cfg.CommandInterval = *commandInterval
		case "pubsub-payload-size":
			cfg.PubSubPayloadSize = *pubsubPayloadSize
		case "telemetry-topic":
			cfg.TelemetryTopic = *telemetryTopic
		case "command-topic":
			cfg.CommandTopic = *commandTopic
		case "subscribe-topics":
			cfg.SubscribeTopics = *subscribeTopics
		case "metrics-addr":
			cfg.MetricsAddr = *metricsAddr
		case "log-level":
			cfg.LogLevel = *logLevel
		case "log-file":
			cfg.LogFile = *logFile
		case "log-max-bytes":
			cfg.LogMaxBytes = *logMaxBytes
		case "log-max-files":
			cfg.LogMaxFiles = *logMaxFiles
		}
	})

	log, err := logging.New(logging.Options{
		Level:    cfg.LogLevel,
		File:     cfg.LogFile,
		MaxBytes: cfg.LogMaxBytes,
		MaxFiles: cfg.LogMaxFiles,
	})
	if err != nil {
		return err
	}
	logging.SetDefault(log)

	switch cfg.Role {
	case "poller":
	case "uploader":
	case "publisher":
	case "subscriber":
	case "mixed":
	default:
		return fmt.Errorf("client: unsupported role %q", cfg.Role)
	}

	transportName, err := client.ParseTransport(cfg.Transport)
	if err != nil {
		return err
	}
	clientMetrics := metrics.NewClient(transportName)
	c, err := client.New(client.Options{
		BaseURL:   cfg.ServerURL,
		CAFile:    cfg.CAFile,
		Transport: transportName,
		Logger:    log,
		Metrics:   clientMetrics,
	})
	if err != nil {
		return err
	}
	defer c.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := startMetricsServer(ctx, cfg.MetricsAddr, clientMetrics.Registry, log); err != nil {
		return err
	}

	switch cfg.Role {
	case "poller":
		log.Info("starting poller",
			"server_url", cfg.ServerURL,
			"client_id", cfg.ClientID,
			"poll_interval", cfg.PollInterval.String(),
		)
		poller := roles.Poller{
			Client:   c,
			ClientID: cfg.ClientID,
			Interval: cfg.PollInterval,
			Logger:   log,
			Metrics:  clientMetrics,
		}
		return poller.Run(ctx)
	case "uploader":
		log.Info("starting uploader",
			"server_url", cfg.ServerURL,
			"client_id", cfg.ClientID,
			"upload_interval", cfg.UploadInterval.String(),
			"upload_size", cfg.UploadSize,
		)
		uploader := roles.Uploader{
			Client:   c,
			ClientID: cfg.ClientID,
			Interval: cfg.UploadInterval,
			Size:     cfg.UploadSize,
			Logger:   log,
			Metrics:  clientMetrics,
		}
		return uploader.Run(ctx)
	case "publisher":
		deviceCfg, err := c.GetConfig(ctx, cfg.ClientID)
		if err != nil {
			return fmt.Errorf("client: get config for publisher: %w", err)
		}
		ps, err := c.ConnectPubSub(ctx, cfg.ClientID)
		if err != nil {
			return err
		}
		defer ps.Close()

		telemetry := firstNonEmpty(cfg.TelemetryTopic, deviceCfg.TelemetryTopic)
		command := firstNonEmpty(cfg.CommandTopic, deviceCfg.CommandTopic)
		log.Info("starting publisher",
			"server_url", cfg.ServerURL,
			"client_id", cfg.ClientID,
			"telemetry_topic", telemetry,
			"command_topic", command,
			"telemetry_interval", cfg.TelemetryInterval.String(),
			"command_interval", cfg.CommandInterval.String(),
			"payload_size", cfg.PubSubPayloadSize,
		)
		publisher := roles.Publisher{
			Session:           ps,
			ClientID:          cfg.ClientID,
			TelemetryTopic:    telemetry,
			CommandTopic:      command,
			TelemetryInterval: cfg.TelemetryInterval,
			CommandInterval:   cfg.CommandInterval,
			PayloadSize:       cfg.PubSubPayloadSize,
			Logger:            log,
			Metrics:           clientMetrics,
		}
		return publisher.Run(ctx)
	case "subscriber":
		deviceCfg, err := c.GetConfig(ctx, cfg.ClientID)
		if err != nil {
			return fmt.Errorf("client: get config for subscriber: %w", err)
		}
		ps, err := c.ConnectPubSub(ctx, cfg.ClientID)
		if err != nil {
			return err
		}
		defer ps.Close()

		topics := splitList(cfg.SubscribeTopics)
		if len(topics) == 0 {
			topics = []string{
				firstNonEmpty(cfg.TelemetryTopic, deviceCfg.TelemetryTopic),
				firstNonEmpty(cfg.CommandTopic, deviceCfg.CommandTopic),
			}
		}
		log.Info("starting subscriber",
			"server_url", cfg.ServerURL,
			"client_id", cfg.ClientID,
			"topics", topics,
		)
		subscriber := roles.Subscriber{
			Session: ps,
			Topics:  topics,
			Logger:  log,
			Metrics: clientMetrics,
		}
		return subscriber.Run(ctx)
	case "mixed":
		deviceCfg, err := c.GetConfig(ctx, cfg.ClientID)
		if err != nil {
			return fmt.Errorf("client: get config for mixed role: %w", err)
		}
		ps, err := c.ConnectPubSub(ctx, cfg.ClientID)
		if err != nil {
			return err
		}
		defer ps.Close()

		telemetry := firstNonEmpty(cfg.TelemetryTopic, deviceCfg.TelemetryTopic)
		command := firstNonEmpty(cfg.CommandTopic, deviceCfg.CommandTopic)
		topics := splitList(cfg.SubscribeTopics)
		if len(topics) == 0 {
			topics = []string{telemetry, command}
		}
		log.Info("starting mixed role",
			"server_url", cfg.ServerURL,
			"client_id", cfg.ClientID,
			"telemetry_topic", telemetry,
			"command_topic", command,
			"topics", topics,
		)
		mixed := roles.Mixed{
			Poller: roles.Poller{
				Client:   c,
				ClientID: cfg.ClientID,
				Interval: cfg.PollInterval,
				Logger:   log,
				Metrics:  clientMetrics,
			},
			Uploader: roles.Uploader{
				Client:   c,
				ClientID: cfg.ClientID,
				Interval: cfg.UploadInterval,
				Size:     cfg.UploadSize,
				Logger:   log,
				Metrics:  clientMetrics,
			},
			Publisher: roles.Publisher{
				Session:           ps,
				ClientID:          cfg.ClientID,
				TelemetryTopic:    telemetry,
				CommandTopic:      command,
				TelemetryInterval: cfg.TelemetryInterval,
				CommandInterval:   cfg.CommandInterval,
				PayloadSize:       cfg.PubSubPayloadSize,
				Logger:            log,
				Metrics:           clientMetrics,
			},
			Subscriber: roles.Subscriber{
				Session: ps,
				Topics:  topics,
				Logger:  log,
				Metrics: clientMetrics,
			},
		}
		return mixed.Run(ctx)
	default:
		return fmt.Errorf("client: unsupported role %q", cfg.Role)
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func splitList(raw string) []string {
	var out []string
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item != "" {
			out = append(out, item)
		}
	}
	return out
}

func startMetricsServer(ctx context.Context, addr string, reg *prometheus.Registry, log *slog.Logger) error {
	if addr == "" {
		return nil
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("client: listen metrics %q: %w", addr, err)
	}
	srv := &http.Server{
		Handler: metrics.Handler(reg),
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Error("client metrics server failed", "addr", addr, "error", err)
		}
	}()
	return nil
}
