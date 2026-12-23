GO ?= go
BIN ?= ./bin
CMDS := server client proxy fleet wsserver wsfleet

CERT_DIR ?= var/certs
CA_FILE ?= $(CERT_DIR)/ca.pem
CERT_FILE ?= $(CERT_DIR)/server.pem
KEY_FILE ?= $(CERT_DIR)/server.key
UPLOAD_DIR ?= var/uploads
UPLOAD_MAX_BYTES ?= 1073741824

SERVER_ADDR ?= 127.0.0.1:4444
SERVER_METRICS_PLAIN_ADDR ?= 127.0.0.1:9103
PROXY_LISTEN ?= 127.0.0.1:4443
PROXY_UPSTREAM ?= 127.0.0.1:4444
PROXY_METRICS_ADDR ?= 127.0.0.1:9104
CLIENT_METRICS_ADDR ?= 127.0.0.1:9105
FLEET_METRICS_ADDR ?= 127.0.0.1:9106

SERVER_URL ?= https://127.0.0.1:4443
CLIENT_ID ?= client-local
# QUIC fleet: COUNT devices in one process, SITE_SIZE devices per site.
COUNT ?= 1000
SITE_SIZE ?= 50
FLEET_RAMP ?= 20s
ROLE ?=
PROFILE ?= passthrough
LOG_LEVEL ?= info
LOG_MAX_BYTES ?= 10485760
LOG_MAX_FILES ?= 3

STACK_RUN_DIR ?= var/run
STACK_LOG_DIR ?= var/logs

CLIENT_ROLE = $(or $(ROLE),poller)
SERVER_METRICS_URL ?= https://127.0.0.1:4444/metrics

# WebSocket fleet: wss:// + mutual TLS, one TCP connection per device.
WS_COUNT ?= 1000
WS_CLIENTS ?= $(WS_COUNT)
WS_CERT_DIR ?= var/certs/ws
WS_ADDR ?= 127.0.0.1:8443
WS_URL ?= wss://$(WS_ADDR)/ws
WS_SERVER_METRICS_ADDR ?= 127.0.0.1:9107
WS_FLEET_METRICS_ADDR ?= 127.0.0.1:9108
WS_RAMP ?= 10s
WS_DURATION ?= 60s
WS_CHURN ?= 0s
WS_SITE_SIZE ?= 50
WS_SITE_EVENT_EVERY ?= 30s
WS_TELEMETRY_INTERVAL ?= 1s
WS_COMMAND_RATE ?= 20
WS_BROADCAST_INTERVAL ?= 10s

COMPOSE ?= docker compose
COMPOSE_FILE ?= deploy/docker-compose.yml
PROM_PORT ?= 9090
GF_PORT ?= 3000
FLOW_PORT ?= 8090
PROM_RETENTION ?= 1d
PROM_RETENTION_SIZE ?= 1GB

.PHONY: all build $(CMDS) test vet fmt tidy clean help certs ws-certs compare compare-down compare-status compare-logs cmp-certs cmp-image run-server run-proxy run-client run-fleet run-wsserver run-wsfleet ws-sim ws-up ws-down demo verify metrics grafana grafana-down grafana-logs grafana-status observability observability-down up down restart status logs

all: build

build: $(CMDS)

$(CMDS):
	@mkdir -p $(BIN)
	$(GO) build -o $(BIN)/$@ ./cmd/$@

test:
	$(GO) test ./...

vet:
	$(GO) vet ./...

fmt:
	$(GO) fmt ./...

tidy:
	$(GO) mod tidy

clean:
	rm -rf $(BIN)

certs: server
	@mkdir -p $(CERT_DIR)
	$(BIN)/server --gen-certs --cert-dir $(CERT_DIR)

run-server: server certs
	$(BIN)/server \
		--addr $(SERVER_ADDR) \
		--cert-file $(CERT_FILE) \
		--key-file $(KEY_FILE) \
		--upload-dir $(UPLOAD_DIR) \
		--upload-max-bytes $(UPLOAD_MAX_BYTES) \
		--metrics-plain-addr $(SERVER_METRICS_PLAIN_ADDR) \
		--log-level $(LOG_LEVEL)

run-proxy: proxy
	$(BIN)/proxy \
		--listen $(PROXY_LISTEN) \
		--upstream $(PROXY_UPSTREAM) \
		--profile $(PROFILE) \
		--metrics-addr $(PROXY_METRICS_ADDR) \
		--log-level $(LOG_LEVEL)

run-client: client certs
	$(BIN)/client \
		--server-url $(SERVER_URL) \
		--ca-file $(CA_FILE) \
		--client-id $(CLIENT_ID) \
		--role $(CLIENT_ROLE) \
		--metrics-addr "$(CLIENT_METRICS_ADDR)" \
		--log-level $(LOG_LEVEL)

# COUNT devices as goroutines in one process, each with its own QUIC
# connection through the proxy. Metrics for the whole fleet on FLEET_METRICS_ADDR.
run-fleet: fleet certs
	$(BIN)/fleet \
		--server-url $(SERVER_URL) \
		--ca-file $(CA_FILE) \
		--count $(COUNT) \
		--site-size $(SITE_SIZE) \
		--ramp $(FLEET_RAMP) \
		--metrics-addr $(FLEET_METRICS_ADDR) \
		--log-level $(LOG_LEVEL)

# --- WebSocket fleet (wss:// + mutual TLS) ---

# Create or extend the fleet PKI: one CA, a server leaf, and one client cert
# per device (CN client00001 ... ). Idempotent: existing valid certs are kept,
# so this only signs what is missing. Rotate everything with
# `$(BIN)/wsserver --gen-certs --force-certs --cert-dir $(WS_CERT_DIR)`.
ws-certs: wsserver
	$(BIN)/wsserver --gen-certs --cert-dir $(WS_CERT_DIR) --clients $(WS_CLIENTS) --log-level warn

run-wsserver: wsserver ws-certs
	$(BIN)/wsserver \
		--addr $(WS_ADDR) \
		--cert-dir $(WS_CERT_DIR) \
		--metrics-addr $(WS_SERVER_METRICS_ADDR) \
		--site-size $(WS_SITE_SIZE) \
		--telemetry-interval $(WS_TELEMETRY_INTERVAL) \
		--command-rate $(WS_COMMAND_RATE) \
		--broadcast-interval $(WS_BROADCAST_INTERVAL) \
		--log-level $(LOG_LEVEL)

# Runs until Ctrl-C; progress lines on stdout, final report on exit.
run-wsfleet: wsfleet ws-certs
	$(BIN)/wsfleet \
		--server-url $(WS_URL) \
		--cert-dir $(WS_CERT_DIR) \
		--count $(WS_COUNT) \
		--ramp $(WS_RAMP) \
		--site-event-every $(WS_SITE_EVENT_EVERY) \
		--churn-every $(WS_CHURN) \
		--metrics-addr $(WS_FLEET_METRICS_ADDR) \
		--log-level $(LOG_LEVEL)

# One shot: server in the background, WS_COUNT devices for WS_DURATION, the
# fleet report (exit 1 if a check fails), then the server's own tally.
ws-sim: wsserver wsfleet ws-certs
	BIN=$(BIN) WS_COUNT=$(WS_COUNT) WS_CERT_DIR=$(WS_CERT_DIR) WS_ADDR=$(WS_ADDR) \
	WS_SERVER_METRICS_ADDR=$(WS_SERVER_METRICS_ADDR) WS_FLEET_METRICS_ADDR=$(WS_FLEET_METRICS_ADDR) \
	WS_RAMP=$(WS_RAMP) WS_DURATION=$(WS_DURATION) WS_CHURN=$(WS_CHURN) WS_SITE_SIZE=$(WS_SITE_SIZE) \
	WS_SITE_EVENT_EVERY=$(WS_SITE_EVENT_EVERY) WS_TELEMETRY_INTERVAL=$(WS_TELEMETRY_INTERVAL) \
	WS_COMMAND_RATE=$(WS_COMMAND_RATE) WS_BROADCAST_INTERVAL=$(WS_BROADCAST_INTERVAL) \
	LOG_DIR=$(STACK_LOG_DIR) LOG_LEVEL=$(LOG_LEVEL) \
		./scripts/ws-sim.sh

# Background WebSocket hub + fleet, the counterpart of `up` for the QUIC side.
# PIDs in $(STACK_RUN_DIR), logs in $(STACK_LOG_DIR). WS_CHURN=2s adds chaos.
ws-up: wsserver wsfleet ws-certs
	@mkdir -p $(STACK_RUN_DIR) $(STACK_LOG_DIR)
	@if [ -f $(STACK_RUN_DIR)/wsserver.pid ] && kill -0 $$(cat $(STACK_RUN_DIR)/wsserver.pid) 2>/dev/null; then \
		echo "ws-up: hub already running (pid $$(cat $(STACK_RUN_DIR)/wsserver.pid)); run 'make ws-down' first" >&2; \
		exit 1; \
	fi
	@nohup $(BIN)/wsserver \
		--addr $(WS_ADDR) \
		--cert-dir $(WS_CERT_DIR) \
		--metrics-addr $(WS_SERVER_METRICS_ADDR) \
		--site-size $(WS_SITE_SIZE) \
		--telemetry-interval $(WS_TELEMETRY_INTERVAL) \
		--command-rate $(WS_COMMAND_RATE) \
		--broadcast-interval $(WS_BROADCAST_INTERVAL) \
		--log-level $(LOG_LEVEL) \
		--log-file $(STACK_LOG_DIR)/wsserver.log \
		--log-max-bytes $(LOG_MAX_BYTES) \
		--log-max-files $(LOG_MAX_FILES) \
		>/dev/null 2>&1 & echo $$! > $(STACK_RUN_DIR)/wsserver.pid
	@sleep 1
	@nohup $(BIN)/wsfleet \
		--server-url $(WS_URL) \
		--cert-dir $(WS_CERT_DIR) \
		--count $(WS_COUNT) \
		--ramp $(WS_RAMP) \
		--site-event-every $(WS_SITE_EVENT_EVERY) \
		--churn-every $(WS_CHURN) \
		--metrics-addr $(WS_FLEET_METRICS_ADDR) \
		--report-every 0 \
		--log-level $(LOG_LEVEL) \
		--log-file $(STACK_LOG_DIR)/wsfleet.log \
		--log-max-bytes $(LOG_MAX_BYTES) \
		--log-max-files $(LOG_MAX_FILES) \
		>/dev/null 2>&1 & echo $$! > $(STACK_RUN_DIR)/wsfleet.pid
	@echo "ws-up: $(WS_COUNT) WebSocket devices in sites of $(WS_SITE_SIZE), churn=$(WS_CHURN)"
	@echo "  hub   pid: $$(cat $(STACK_RUN_DIR)/wsserver.pid)   log: $(STACK_LOG_DIR)/wsserver.log"
	@echo "  fleet pid: $$(cat $(STACK_RUN_DIR)/wsfleet.pid)   log: $(STACK_LOG_DIR)/wsfleet.log"

ws-down:
	@for name in wsfleet wsserver; do \
		pidfile=$(STACK_RUN_DIR)/$$name.pid; \
		if [ -f $$pidfile ]; then \
			pid=$$(cat $$pidfile); \
			if [ -n "$$pid" ] && kill -0 $$pid 2>/dev/null; then \
				echo "ws-down: stopping $$name (pid $$pid)"; \
				kill -INT $$pid 2>/dev/null || true; \
			fi; \
			rm -f $$pidfile; \
		fi; \
	done

demo: build certs
	./scripts/demo.sh

verify: build certs
	./scripts/verify.sh

metrics: certs
	@echo "[server]"
	$(GO) run ./scripts/quixiotctl.go h3get --url $(SERVER_METRICS_URL) --ca-file $(CA_FILE)
	@echo
	@echo "[proxy]"
	curl -fsS http://$(PROXY_METRICS_ADDR)/metrics

# --- TCP twin: QUIC vs HTTP/2 vs HTTP/1.1 under identical tc netem ---

# Six containers (quixiot-cmp-{quic,h2,h1}-{server,fleet}), one server and
# one fleet per transport, all shaped by the same netem profile. COUNT and
# PROFILE apply here too, with compare's own defaults (6 devices, flaky) when
# not given on the command line. Uploads run for the first half of every
# CMP_UPLOAD_CYCLE and pause for the second: the head-of-line control.
CMP_COMPOSE_FILE ?= deploy/compare/docker-compose.yml
CMP_CERT_DIR ?= var/certs/cmp
CMP_BIN ?= $(BIN)/linux
CMP_IMAGE ?= quixiot-cmp:local
CMP_ARCH ?= $(shell docker version --format '{{.Server.Arch}}' 2>/dev/null || echo arm64)
CMP_PROFILE = $(if $(filter command line environment,$(origin PROFILE)),$(PROFILE),flaky)
CMP_COUNT = $(if $(filter command line environment,$(origin COUNT)),$(COUNT),6)
CMP_POLL ?= 2s
CMP_COMMAND ?= 2s
CMP_TELEMETRY ?= 1s
CMP_UPLOAD_INTERVAL ?= 20s
CMP_UPLOAD_SIZE ?= 65536
CMP_UPLOAD_CYCLE ?= 10m
CMP_ENV = PROFILE=$(CMP_PROFILE) COUNT=$(CMP_COUNT) CMP_IMAGE=$(CMP_IMAGE) CMP_CERT_DIR=$(abspath $(CMP_CERT_DIR)) \
	CMP_POLL=$(CMP_POLL) CMP_COMMAND=$(CMP_COMMAND) CMP_TELEMETRY=$(CMP_TELEMETRY) \
	CMP_UPLOAD_INTERVAL=$(CMP_UPLOAD_INTERVAL) CMP_UPLOAD_SIZE=$(CMP_UPLOAD_SIZE) CMP_UPLOAD_CYCLE=$(CMP_UPLOAD_CYCLE) \
	LOG_LEVEL=$(LOG_LEVEL)

# A CA and server leaf valid for the three servers' fixed data-network IPs.
cmp-certs: server
	@if [ ! -f $(CMP_CERT_DIR)/server.pem ]; then \
		mkdir -p $(CMP_CERT_DIR) && \
		$(BIN)/server --gen-certs --cert-dir $(CMP_CERT_DIR) \
			--sans 10.231.1.10,10.231.2.10,10.231.3.10,localhost,127.0.0.1 --log-level warn; \
	fi

# Linux binaries for the Docker VM's architecture, baked into a small image.
cmp-image:
	@mkdir -p $(CMP_BIN)
	CGO_ENABLED=0 GOOS=linux GOARCH=$(CMP_ARCH) $(GO) build -o $(CMP_BIN)/server ./cmd/server
	CGO_ENABLED=0 GOOS=linux GOARCH=$(CMP_ARCH) $(GO) build -o $(CMP_BIN)/fleet ./cmd/fleet
	docker build -q -t $(CMP_IMAGE) -f deploy/compare/Dockerfile $(CMP_BIN)

compare: cmp-certs cmp-image
	$(CMP_ENV) $(COMPOSE) -f $(CMP_COMPOSE_FILE) up -d --force-recreate
	@echo
	@echo "compare: profile=$(CMP_PROFILE), $(CMP_COUNT) devices per transport (quic, h2, h1)"
	@echo "  uploads on for the first half of every $(CMP_UPLOAD_CYCLE), off for the second (the control)"
	@echo "  metrics: 127.0.0.1:9121-9126, scraped by Prometheus as job quixiot-cmp"
	@echo "  page:    http://127.0.0.1:$(FLOW_PORT)/#tcp  (needs 'make grafana')"
	@echo "  stop:    make compare-down"

compare-down:
	$(CMP_ENV) $(COMPOSE) -f $(CMP_COMPOSE_FILE) down --remove-orphans

compare-status:
	@$(CMP_ENV) $(COMPOSE) -f $(CMP_COMPOSE_FILE) ps
	@for port in 9122 9124 9126; do \
		curl -fsS http://127.0.0.1:$$port/metrics 2>/dev/null | \
			awk -v p=$$port '/^quixiot_fleet_devices_connected /{c=$$2} /^quixiot_fleet_uploads_enabled /{u=$$2} END{printf "  fleet :%s connected=%s uploads_enabled=%s\n", p, c, u}'; \
	done

compare-logs:
	$(CMP_ENV) $(COMPOSE) -f $(CMP_COMPOSE_FILE) logs -f --tail=50

# --- Observability stack (Prometheus + Grafana via docker compose) ---

# Bring up the Grafana + Prometheus stack. Components keep running on the host
# so Prometheus reaches them via host.docker.internal:<port>. Override
# PROM_RETENTION (default 1d) or PROM_RETENTION_SIZE (default 1GB) to extend history.
grafana:
	PROM_PORT=$(PROM_PORT) GF_PORT=$(GF_PORT) FLOW_PORT=$(FLOW_PORT) PROM_RETENTION=$(PROM_RETENTION) PROM_RETENTION_SIZE=$(PROM_RETENTION_SIZE) \
		$(COMPOSE) -f $(COMPOSE_FILE) up -d
	@echo
	@echo "Grafana:    http://127.0.0.1:$(GF_PORT)/d/quixiot-overview (admin/admin)"
	@echo "Prometheus: http://127.0.0.1:$(PROM_PORT)/targets"
	@echo "Live flow:  http://127.0.0.1:$(FLOW_PORT)/  (system diagram fed by Prometheus)"
	@echo "Retention:  $(PROM_RETENTION), $(PROM_RETENTION_SIZE)  (override with PROM_RETENTION=... PROM_RETENTION_SIZE=...)"

grafana-down:
	$(COMPOSE) -f $(COMPOSE_FILE) down

grafana-logs:
	$(COMPOSE) -f $(COMPOSE_FILE) logs -f --tail=100

grafana-status:
	$(COMPOSE) -f $(COMPOSE_FILE) ps

# Convenience: alias bundle for the full observability stack.
observability: grafana
observability-down: grafana-down

# --- QuixIoT workload (server + proxy + fleet, background) ---

# Bring up the workload in the background: server, proxy on PROFILE, and a
# fleet of COUNT devices. PIDs land in $(STACK_RUN_DIR); logs in $(STACK_LOG_DIR).
# Pairs with `make grafana` — the Grafana dashboard renders live once both are up.
# Storage is bounded by default: uploads are pruned at $(UPLOAD_MAX_BYTES) bytes
# and each process log keeps $(LOG_MAX_FILES) x $(LOG_MAX_BYTES)-byte files.
# Overrides: PROFILE, COUNT, SITE_SIZE, LOG_LEVEL, UPLOAD_MAX_BYTES, LOG_MAX_BYTES, etc.
up: build certs
	@mkdir -p $(STACK_RUN_DIR) $(STACK_LOG_DIR) $(UPLOAD_DIR)
	@if [ -f $(STACK_RUN_DIR)/server.pid ] && kill -0 $$(cat $(STACK_RUN_DIR)/server.pid) 2>/dev/null; then \
		echo "up: server already running (pid $$(cat $(STACK_RUN_DIR)/server.pid)); run 'make down' first" >&2; \
		exit 1; \
	fi
	@rm -f $(STACK_RUN_DIR)/server.pid $(STACK_RUN_DIR)/proxy.pid $(STACK_RUN_DIR)/fleet.pid
	@nohup $(BIN)/server \
		--addr $(SERVER_ADDR) \
		--cert-file $(CERT_FILE) \
		--key-file $(KEY_FILE) \
		--upload-dir $(UPLOAD_DIR) \
		--upload-max-bytes $(UPLOAD_MAX_BYTES) \
		--metrics-plain-addr $(SERVER_METRICS_PLAIN_ADDR) \
		--log-level $(LOG_LEVEL) \
		--log-file $(STACK_LOG_DIR)/server.log \
		--log-max-bytes $(LOG_MAX_BYTES) \
		--log-max-files $(LOG_MAX_FILES) \
		>/dev/null 2>&1 & echo $$! > $(STACK_RUN_DIR)/server.pid
	@sleep 1
	@nohup $(BIN)/proxy \
		--listen $(PROXY_LISTEN) \
		--upstream $(PROXY_UPSTREAM) \
		--profile $(PROFILE) \
		--metrics-addr $(PROXY_METRICS_ADDR) \
		--log-level $(LOG_LEVEL) \
		--log-file $(STACK_LOG_DIR)/proxy.log \
		--log-max-bytes $(LOG_MAX_BYTES) \
		--log-max-files $(LOG_MAX_FILES) \
		>/dev/null 2>&1 & echo $$! > $(STACK_RUN_DIR)/proxy.pid
	@sleep 1
	@nohup $(BIN)/fleet \
		--server-url $(SERVER_URL) \
		--ca-file $(CA_FILE) \
		--count $(COUNT) \
		--site-size $(SITE_SIZE) \
		--ramp $(FLEET_RAMP) \
		--metrics-addr $(FLEET_METRICS_ADDR) \
		--log-level $(LOG_LEVEL) \
		--log-file $(STACK_LOG_DIR)/fleet.log \
		--log-max-bytes $(LOG_MAX_BYTES) \
		--log-max-files $(LOG_MAX_FILES) \
		>/dev/null 2>&1 & echo $$! > $(STACK_RUN_DIR)/fleet.pid
	@sleep 2
	@echo "up: profile=$(PROFILE) devices=$(COUNT) in sites of $(SITE_SIZE), ramping up over $(FLEET_RAMP)"
	@echo "  server pid: $$(cat $(STACK_RUN_DIR)/server.pid)   log: $(STACK_LOG_DIR)/server.log"
	@echo "  proxy  pid: $$(cat $(STACK_RUN_DIR)/proxy.pid)   log: $(STACK_LOG_DIR)/proxy.log"
	@echo "  fleet  pid: $$(cat $(STACK_RUN_DIR)/fleet.pid)   log: $(STACK_LOG_DIR)/fleet.log"
	@echo "  caps: uploads=$(UPLOAD_MAX_BYTES) bytes, logs=$(LOG_MAX_FILES)x$(LOG_MAX_BYTES) bytes per process"
	@echo "  grafana:    http://127.0.0.1:$(GF_PORT)/d/quixiot-overview  (run 'make grafana' first if needed)"

# Stop the workload: SIGINT for an orderly QUIC close, then wait until the
# processes are gone, so `make restart` finds the ports free. A shutdown that
# hangs gets a SIGTERM after STOP_WAIT seconds, which ends it.
STOP_WAIT ?= 15
down:
	@pids=""; for name in fleet proxy server; do \
		pidfile=$(STACK_RUN_DIR)/$$name.pid; \
		if [ -f $$pidfile ]; then \
			pid=$$(cat $$pidfile); \
			if [ -n "$$pid" ] && kill -0 $$pid 2>/dev/null; then \
				echo "down: stopping $$name (pid $$pid)"; \
				kill -INT $$pid 2>/dev/null || true; \
				pids="$$pids $$pid"; \
			fi; \
			rm -f $$pidfile; \
		fi; \
	done; \
	alive() { for pid in $$pids; do if kill -0 $$pid 2>/dev/null; then printf ' %s' $$pid; fi; done; }; \
	n=0; while [ -n "$$(alive)" ] && [ $$n -lt $(STOP_WAIT) ]; do sleep 1; n=$$((n+1)); done; \
	for pid in $$(alive); do \
		echo "down: pid $$pid is still running after $(STOP_WAIT)s, sending SIGTERM"; \
		kill -TERM $$pid 2>/dev/null || true; \
	done; \
	n=0; while [ -n "$$(alive)" ] && [ $$n -lt 5 ]; do sleep 1; n=$$((n+1)); done; \
	if [ -n "$$(alive)" ]; then echo "down: could not stop pid$$(alive)" >&2; exit 1; fi
	@echo "down: done"

restart: down up

status:
	@for name in server proxy fleet wsserver wsfleet; do \
		pidfile=$(STACK_RUN_DIR)/$$name.pid; \
		if [ -f $$pidfile ] && kill -0 $$(cat $$pidfile) 2>/dev/null; then \
			printf "  %-9s RUNNING   pid=%s\n" $$name $$(cat $$pidfile); \
		else \
			printf "  %-9s stopped\n" $$name; \
		fi; \
	done
	@connected=$$(curl -fsS http://$(FLEET_METRICS_ADDR)/metrics 2>/dev/null | awk '/^quixiot_fleet_devices_connected /{print $$2}'); \
	wsconnected=$$(curl -fsS http://$(WS_FLEET_METRICS_ADDR)/metrics 2>/dev/null | awk '/^quixiot_ws_fleet_devices_connected /{print $$2}'); \
	printf "  QUIC devices connected: %s, WebSocket devices connected: %s\n" "$${connected:-0}" "$${wsconnected:-0}"
	@curl -fsS -m 5 http://127.0.0.1:$(PROM_PORT)/api/v1/alerts 2>/dev/null | tr '{' '\n' | grep '"state":"firing"' | sed -nE 's/^"summary":"([^"]*)".*/  BROKEN: \1/p' | sort -u

# Follow all three logs together. Ctrl-C to exit.
logs:
	@tail -n 40 -F $(STACK_LOG_DIR)/server.log $(STACK_LOG_DIR)/proxy.log $(STACK_LOG_DIR)/fleet.log

help:
	@echo "Targets:"
	@echo "  build            build all cmd binaries into $(BIN)/ (incl. wsserver, wsfleet)"
	@echo "  test             go test ./..."
	@echo "  vet              go vet ./..."
	@echo "  fmt              go fmt ./..."
	@echo "  tidy             go mod tidy"
	@echo "  clean            remove $(BIN)"
	@echo "  certs            generate local CA and server leaf into $(CERT_DIR)/"
	@echo "  run-server       run the HTTP/3 + WebTransport server (plain metrics on $(SERVER_METRICS_PLAIN_ADDR))"
	@echo "  run-proxy        run the UDP impairment proxy (PROFILE=...)"
	@echo "  run-client       run one simulated device (ROLE=...) through SERVER_URL"
	@echo "  run-fleet        run COUNT=$(COUNT) QUIC devices in one process through SERVER_URL (metrics on $(FLEET_METRICS_ADDR))"
	@echo "  ws-certs         create/extend the WebSocket fleet PKI: CA + server + WS_CLIENTS device certs (client00001..)"
	@echo "  run-wsserver     run the wss:// hub with mutual TLS on $(WS_ADDR) (metrics on $(WS_SERVER_METRICS_ADDR))"
	@echo "  run-wsfleet      run WS_COUNT=$(WS_COUNT) simulated devices, one WebSocket each, until Ctrl-C"
	@echo "  ws-sim           server + fleet for WS_DURATION=$(WS_DURATION), print report (WS_CHURN=2s adds chaos)"
	@echo "  ws-up / ws-down  start / stop the WebSocket hub + fleet in the background"
	@echo "  demo             launch the tmux demo"
	@echo "  verify           run the scripted profile verification sweep"
	@echo "  metrics          print server and proxy metrics"
	@echo "  grafana          start Prometheus + Grafana + live flow page via docker compose (PROM_RETENTION=$(PROM_RETENTION))"
	@echo "  grafana-down     stop the docker compose stack"
	@echo "  grafana-logs     tail compose logs"
	@echo "  grafana-status   show compose container status"
	@echo "  up               start server + proxy (PROFILE=$(PROFILE)) + fleet (COUNT=$(COUNT)) in background with bounded logs/uploads"
	@echo "  down             stop the background workload (SIGINT) and wait for it"
	@echo "  restart          down then up"
	@echo "  status           show running/stopped state per component, connected devices and firing alerts"
	@echo "  logs             tail -F server + proxy + fleet logs"
	@echo "  compare          QUIC vs h2 vs h1 fleets in Docker behind one tc netem profile (PROFILE=flaky COUNT=6)"
	@echo "  compare-down     stop and remove the quixiot-cmp-* containers"
	@echo "  compare-status   show the compare containers and their fleets' state"
