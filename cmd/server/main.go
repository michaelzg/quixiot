// Package main is the quixiot server binary.
//
// --transport quic (the default) serves HTTP/3 and WebTransport on UDP.
// --transport h2 or h1 serves the same endpoints over TLS on TCP, for the
// TCP twin that measures head-of-line blocking against QUIC (see
// internal/server/tcp.go). --netem-profile shapes the server's own egress
// with tc netem, inside the compare containers.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"quixiot/internal/client"
	"quixiot/internal/config"
	"quixiot/internal/logging"
	"quixiot/internal/metrics"
	"quixiot/internal/netem"
	quixserver "quixiot/internal/server"
	"quixiot/internal/sysutil"
	"quixiot/internal/tlsutil"
)

const buildVersion = "dev"

type serverConfig struct {
	Addr             string `yaml:"addr"`
	Transport        string `yaml:"transport"`
	NetemProfile     string `yaml:"netem_profile"`
	NetemSubnet      string `yaml:"netem_subnet"`
	NetemScale       int    `yaml:"netem_scale"`
	CertFile         string `yaml:"cert_file"`
	KeyFile          string `yaml:"key_file"`
	CAFile           string `yaml:"ca_file"`
	UploadDir        string `yaml:"upload_dir"`
	UploadMaxBytes   int64  `yaml:"upload_max_bytes"`
	MetricsPlainAddr string `yaml:"metrics_plain_addr"`
	LogLevel         string `yaml:"log_level"`
	LogFile          string `yaml:"log_file"`
	LogMaxBytes      int64  `yaml:"log_max_bytes"`
	LogMaxFiles      int    `yaml:"log_max_files"`
}

func defaults() serverConfig {
	return serverConfig{
		Addr:             ":4444",
		Transport:        metrics.TransportQUIC,
		NetemScale:       1,
		CertFile:         "var/certs/server.pem",
		KeyFile:          "var/certs/server.key",
		CAFile:           "var/certs/ca.pem",
		UploadDir:        "var/uploads",
		UploadMaxBytes:   quixserver.DefaultUploadMaxBytes,
		MetricsPlainAddr: "127.0.0.1:9103",
		LogLevel:         "info",
		LogMaxBytes:      logging.DefaultFileMaxBytes,
		LogMaxFiles:      logging.DefaultFileMaxFiles,
	}
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("server", flag.ContinueOnError)
	def := defaults()

	cfgPath := fs.String("config", "", "YAML config file (optional)")
	addr := fs.String("addr", def.Addr, "listen address (host:port)")
	transport := fs.String("transport", def.Transport, "transport: quic (HTTP/3 on UDP), h2 or h1 (TLS on TCP)")
	netemProfile := fs.String("netem-profile", def.NetemProfile, "shape this host's egress (the to_client direction) with tc netem using this proxy profile (Linux, needs NET_ADMIN)")
	netemSubnet := fs.String("netem-subnet", def.NetemSubnet, "with --netem-profile: shape the interface whose address is in this CIDR")
	netemScale := fs.Int("netem-scale", def.NetemScale, "with --netem-profile: devices sharing the interface; netem's rate is the profile's per-device bandwidth times this")
	certFile := fs.String("cert-file", def.CertFile, "server leaf certificate PEM")
	keyFile := fs.String("key-file", def.KeyFile, "server leaf private key PEM")
	caFile := fs.String("ca-file", def.CAFile, "CA certificate PEM path")
	uploadDir := fs.String("upload-dir", def.UploadDir, "sandboxed upload directory")
	uploadMaxBytes := fs.Int64("upload-max-bytes", def.UploadMaxBytes, "max retained upload bytes; 0 uses the safe default")
	metricsPlainAddr := fs.String("metrics-plain-addr", def.MetricsPlainAddr, "Prometheus metrics listen address (plain HTTP, empty disables)")
	logLevel := fs.String("log-level", def.LogLevel, "log level: debug|info|warn|error")
	logFile := fs.String("log-file", def.LogFile, "write JSON logs to a rotating file instead of stderr")
	logMaxBytes := fs.Int64("log-max-bytes", def.LogMaxBytes, "max bytes per log file when --log-file is set")
	logMaxFiles := fs.Int("log-max-files", def.LogMaxFiles, "max retained log files including the active file")

	genCerts := fs.Bool("gen-certs", false, "create the local CA + server leaf in --cert-dir if missing or invalid, and exit")
	forceCerts := fs.Bool("force-certs", false, "with --gen-certs: replace existing certs with a new CA + leaf")
	certDir := fs.String("cert-dir", "var/certs", "output directory for --gen-certs")
	validFor := fs.Duration("cert-valid-for", 365*24*time.Hour, "server leaf validity (CA gets 10x, capped 10y)")
	sans := fs.String("sans", "127.0.0.1,localhost,::1", "comma-separated SANs for --gen-certs")

	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg := def
	if err := config.LoadFile(*cfgPath, &cfg); err != nil {
		return err
	}
	// Explicit flags win over YAML (flag.Visit only sees flags the user set).
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "addr":
			cfg.Addr = *addr
		case "transport":
			cfg.Transport = *transport
		case "netem-profile":
			cfg.NetemProfile = *netemProfile
		case "netem-subnet":
			cfg.NetemSubnet = *netemSubnet
		case "netem-scale":
			cfg.NetemScale = *netemScale
		case "cert-file":
			cfg.CertFile = *certFile
		case "key-file":
			cfg.KeyFile = *keyFile
		case "ca-file":
			cfg.CAFile = *caFile
		case "upload-dir":
			cfg.UploadDir = *uploadDir
		case "upload-max-bytes":
			cfg.UploadMaxBytes = *uploadMaxBytes
		case "metrics-plain-addr":
			cfg.MetricsPlainAddr = *metricsPlainAddr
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

	if *genCerts {
		sanList := splitSANs(*sans)
		var paths tlsutil.Paths
		var err error
		generated := true
		if *forceCerts {
			paths, err = tlsutil.GenerateLocal(*certDir, sanList, *validFor)
		} else {
			paths, generated, err = tlsutil.EnsureLocal(*certDir, sanList, *validFor)
		}
		if err != nil {
			return err
		}
		if !generated {
			log.Info("kept existing certs", "dir", *certDir, "ca", paths.CA, "server", paths.Server)
			return nil
		}
		log.Info("generated certs",
			"dir", *certDir,
			"ca", paths.CA,
			"ca_key", paths.CAKey,
			"server", paths.Server,
			"server_key", paths.ServerKey,
			"sans", sanList,
			"valid_for", validFor.String(),
		)
		return nil
	}

	transportName, err := client.ParseTransport(cfg.Transport)
	if err != nil {
		return fmt.Errorf("server: %w", err)
	}
	tlsConf, err := tlsutil.LoadServerTLS(cfg.CertFile, cfg.KeyFile)
	if err != nil {
		return err
	}

	ctx, stop := sysutil.SignalContext(context.Background())
	defer stop()

	serverMetrics := metrics.NewServer()
	// Shape before listening: the GSO cap netem needs only reaches sockets
	// created after it.
	if cfg.NetemProfile != "" {
		undo, err := netem.ApplyProfile(ctx, netem.ProfileOptions{
			Profile: cfg.NetemProfile, Subnet: cfg.NetemSubnet, Scale: cfg.NetemScale,
			Direction: netem.ToClient, Transport: transportName,
			Registry: serverMetrics.Registry, Logger: log,
		})
		if err != nil {
			return err
		}
		defer undo()
	}

	type server interface {
		Serve(context.Context) error
		Close() error
	}
	var srv server
	var listenAddr string
	if transportName == metrics.TransportQUIC {
		pc, err := net.ListenPacket("udp", cfg.Addr)
		if err != nil {
			return fmt.Errorf("server: listen %s: %w", cfg.Addr, err)
		}
		defer pc.Close()
		listenAddr = pc.LocalAddr().String()
		srv, err = quixserver.New(quixserver.Options{
			PacketConn:     pc,
			TLSConfig:      tlsConf,
			Logger:         log,
			Version:        buildVersion,
			UploadDir:      cfg.UploadDir,
			UploadMaxBytes: cfg.UploadMaxBytes,
			Metrics:        serverMetrics,
		})
		if err != nil {
			return err
		}
	} else {
		ln, err := net.Listen("tcp", cfg.Addr)
		if err != nil {
			return fmt.Errorf("server: listen %s: %w", cfg.Addr, err)
		}
		defer ln.Close()
		listenAddr = ln.Addr().String()
		srv, err = quixserver.NewTCP(quixserver.TCPOptions{
			Listener:       ln,
			TLSConfig:      tlsConf,
			Transport:      transportName,
			Logger:         log,
			Version:        buildVersion,
			UploadDir:      cfg.UploadDir,
			UploadMaxBytes: cfg.UploadMaxBytes,
			Metrics:        serverMetrics,
		})
		if err != nil {
			return err
		}
	}
	defer srv.Close()

	if err := servePlainMetrics(ctx, cfg.MetricsPlainAddr, serverMetrics.Registry, log); err != nil {
		return err
	}

	log.Info("server listening",
		"addr", listenAddr,
		"transport", transportName,
		"cert_file", cfg.CertFile,
		"key_file", cfg.KeyFile,
		"upload_dir", cfg.UploadDir,
		"upload_max_bytes", cfg.UploadMaxBytes,
		"metrics_plain_addr", cfg.MetricsPlainAddr,
	)
	return srv.Serve(ctx)
}

// servePlainMetrics exposes the same Prometheus registry over plain HTTP so
// Prometheus (which doesn't speak HTTP/3) can scrape the server.
func servePlainMetrics(ctx context.Context, addr string, reg *prometheus.Registry, log *slog.Logger) error {
	if addr == "" {
		return nil
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("server: listen plain metrics %q: %w", addr, err)
	}
	srv := &http.Server{Handler: metrics.Handler(reg)}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Error("server plain metrics endpoint failed", "addr", addr, "error", err)
		}
	}()
	return nil
}

func splitSANs(s string) []string {
	var out []string
	for _, tok := range strings.Split(s, ",") {
		if tok = strings.TrimSpace(tok); tok != "" {
			out = append(out, tok)
		}
	}
	return out
}
