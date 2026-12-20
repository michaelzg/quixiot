#!/usr/bin/env bash
# One-shot WebSocket fleet simulation.
#
# Starts bin/wsserver in the background, runs bin/wsfleet in the foreground for
# WS_DURATION (WS_COUNT devices, each its own TCP + mutual-TLS WebSocket),
# prints the fleet report, then stops the server and prints its own tally so
# the two sides can be compared. Exits with the fleet's status: non-zero when
# a report check fails.
#
# Usually run via `make ws-sim`, which builds the binaries and the PKI first.
set -euo pipefail

cd "$(dirname "$0")/.."

BIN=${BIN:-./bin}
WS_COUNT=${WS_COUNT:-1000}
WS_CERT_DIR=${WS_CERT_DIR:-var/certs/ws}
WS_ADDR=${WS_ADDR:-127.0.0.1:8443}
WS_SERVER_METRICS_ADDR=${WS_SERVER_METRICS_ADDR:-127.0.0.1:9107}
WS_FLEET_METRICS_ADDR=${WS_FLEET_METRICS_ADDR:-127.0.0.1:9108}
WS_RAMP=${WS_RAMP:-10s}
WS_DURATION=${WS_DURATION:-60s}
WS_CHURN=${WS_CHURN:-0s}
WS_SITE_SIZE=${WS_SITE_SIZE:-50}
WS_SITE_EVENT_EVERY=${WS_SITE_EVENT_EVERY:-30s}
WS_TELEMETRY_INTERVAL=${WS_TELEMETRY_INTERVAL:-1s}
WS_COMMAND_RATE=${WS_COMMAND_RATE:-20}
WS_BROADCAST_INTERVAL=${WS_BROADCAST_INTERVAL:-10s}
LOG_DIR=${LOG_DIR:-var/logs}
LOG_LEVEL=${LOG_LEVEL:-info}

for bin in wsserver wsfleet; do
  if [[ ! -x "$BIN/$bin" ]]; then
    echo "ws-sim: $BIN/$bin not found; run 'make ws-sim' (or 'make build ws-certs')" >&2
    exit 1
  fi
done

mkdir -p "$LOG_DIR"
SERVER_LOG="$LOG_DIR/wsserver.log"
FLEET_LOG="$LOG_DIR/wsfleet.log"
: >"$SERVER_LOG"
: >"$FLEET_LOG"

"$BIN/wsserver" \
  --addr "$WS_ADDR" \
  --cert-dir "$WS_CERT_DIR" \
  --metrics-addr "$WS_SERVER_METRICS_ADDR" \
  --site-size "$WS_SITE_SIZE" \
  --telemetry-interval "$WS_TELEMETRY_INTERVAL" \
  --command-rate "$WS_COMMAND_RATE" \
  --broadcast-interval "$WS_BROADCAST_INTERVAL" \
  --log-level "$LOG_LEVEL" \
  --log-file "$SERVER_LOG" &
SERVER_PID=$!

stop_server() {
  if kill -0 "$SERVER_PID" 2>/dev/null; then
    kill -INT "$SERVER_PID" 2>/dev/null || true
    wait "$SERVER_PID" 2>/dev/null || true
  fi
}
trap stop_server EXIT

# Wait for the listener via the server's own log line. A bare TCP probe of the
# TLS port would show up as a failed handshake in the server's metrics.
for _ in $(seq 1 100); do
  if grep -q '"ws server listening"' "$SERVER_LOG" 2>/dev/null; then
    break
  fi
  if ! kill -0 "$SERVER_PID" 2>/dev/null; then
    echo "ws-sim: wsserver exited during start-up; last log lines:" >&2
    tail -n 5 "$SERVER_LOG" >&2
    exit 1
  fi
  sleep 0.1
done

echo "ws-sim: $WS_COUNT devices -> wss://$WS_ADDR/ws for $WS_DURATION (ramp $WS_RAMP, churn ${WS_CHURN})"
echo "ws-sim: metrics  server http://$WS_SERVER_METRICS_ADDR/metrics  fleet http://$WS_FLEET_METRICS_ADDR/metrics"
echo "ws-sim: logs     $SERVER_LOG  $FLEET_LOG"
echo

set +e
"$BIN/wsfleet" \
  --server-url "wss://$WS_ADDR/ws" \
  --cert-dir "$WS_CERT_DIR" \
  --count "$WS_COUNT" \
  --ramp "$WS_RAMP" \
  --duration "$WS_DURATION" \
  --site-event-every "$WS_SITE_EVENT_EVERY" \
  --churn-every "$WS_CHURN" \
  --metrics-addr "$WS_FLEET_METRICS_ADDR" \
  --log-level "$LOG_LEVEL" \
  --log-file "$FLEET_LOG"
FLEET_STATUS=$?
set -e

stop_server
trap - EXIT

echo
echo "Server tally (wsserver's own counters; compare with the fleet report above)"
echo "────────────────────────────────────────────────────────────────────────"
grep '"ws server final"' "$SERVER_LOG" | tail -n 1 |
  sed -e 's/.*"msg":"ws server final",//' -e 's/[{}"]//g' |
  tr ',' '\n' |
  awk -F: '{ printf "  %-22s %s\n", $1, $2 }'

exit "$FLEET_STATUS"
