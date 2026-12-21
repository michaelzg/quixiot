# quixiot

QuixIoT is a Go proof of concept for running a realistic IoT workload over HTTP/3 + QUIC across a deliberately lossy UDP link.

It exercises three paths on one transport stack:

1. WebTransport pubsub for telemetry datagrams and command streams
2. HTTP/3 streaming uploads with SHA-256 verification
3. HTTP/3 polling for `/state` and `/config/{clientID}`

The repo also includes a profile-driven UDP proxy, Prometheus metrics, a fleet launcher, and demo / verification scripts.

For contrast, it also ships a [WebSocket fleet](#websocket-fleet-1000-mutual-tls-connections): 1000 simulated devices, each holding its own `wss://` connection (TCP + TLS 1.3 with a per-device client certificate) to one hub.

## Requirements

- Go 1.26.2 (`toolchain go1.26.2` is set in `go.mod`)
- `tmux` for `scripts/demo.sh`
- `curl` for proxy/client metrics scraping in `scripts/verify.sh`
- `shasum` or `sha256sum` for upload verification

For larger local runs, increasing the UDP socket buffer helps:

```sh
# macOS
sudo sysctl -w kern.ipc.maxsockbuf=8388608

# Linux
sudo sysctl -w net.core.rmem_max=8388608
sudo sysctl -w net.core.wmem_max=8388608
```

The demo script attempts a best-effort sysctl update and prints a reminder if it cannot apply it.

## Quick Start

Build everything and generate local certs:

```sh
make build
make certs
```

Run the server directly:

```sh
make run-server
```

In another terminal, talk to it without the proxy:

```sh
SERVER_URL=https://127.0.0.1:4444 ROLE=poller make run-client
```

Run through the impairment proxy:

```sh
make run-server
PROFILE=wifi-good make run-proxy
ROLE=mixed make run-client
```

Launch a small fleet through the proxy:

```sh
make run-server
PROFILE=cellular-3g make run-proxy
COUNT=10 ROLE=mixed make run-fleet
```

## Metrics

Every binary exposes Prometheus metrics on a plain HTTP endpoint so a single Prometheus instance can scrape the whole stack:

| Component | Default address | Flag |
| --- | --- | --- |
| server (mirror of the in-band `/metrics`) | `127.0.0.1:9103` | `--metrics-plain-addr` |
| proxy | `127.0.0.1:9104` | `--metrics-addr` |
| client (standalone) | none unless set | `--metrics-addr` |
| fleet child `i` | `127.0.0.1:9200+i` | `--metrics-port-base` |
| wsserver (WebSocket hub) | `127.0.0.1:9107` | `--metrics-addr` |
| wsfleet (all WebSocket devices) | `127.0.0.1:9108` | `--metrics-addr` |

The server *also* serves the same registry over HTTP/3 at `https://127.0.0.1:4444/metrics` for in-band debugging. The plain endpoint exists because Prometheus does not speak HTTP/3.

If your local `curl` build does not support HTTP/3, use the helper or the Makefile shortcut:

```sh
go run ./scripts/quixiotctl.go h3get \
  --url https://127.0.0.1:4444/metrics \
  --ca-file var/certs/ca.pem

make metrics
```

## Grafana Dashboard

A docker-compose stack ships Prometheus + Grafana with the QuixIoT dashboard pre-provisioned. Components run on the host (so they keep their HTTP/3 sockets) and Prometheus reaches them through `host.docker.internal`.

Start the observability stack (containers):

```sh
make grafana                    # default 1 day retention
PROM_RETENTION=24h PROM_RETENTION_SIZE=2GB make grafana # override
```

Start the workload (quixiot binaries, background):

```sh
make up                              # server + cellular-3g proxy + 10 mixed clients
PROFILE=flaky COUNT=20 make up       # override profile / size
make status                          # RUNNING / stopped per component
make logs                            # tail -F server + proxy + fleet
make restart PROFILE=satellite       # swap profiles without losing Prometheus history
make down                            # SIGINT everything
```

`make up` is storage-bounded by default: uploaded payloads in `var/uploads`
are pruned to 1 GiB (`UPLOAD_MAX_BYTES=1073741824`), and each process log keeps
three 10 MiB files (`LOG_MAX_FILES=3`, `LOG_MAX_BYTES=10485760`). Fleet child
logs are written separately under `var/logs/clients/` so they cannot inflate
`fleet.log`.

Prefer to run a single component in the foreground (e.g. to watch server logs inline)? The existing `run-server`, `run-proxy`, `run-client`, `run-fleet` targets still work.

Open Grafana at <http://127.0.0.1:3000/d/quixiot-overview> (admin / admin; anonymous viewer is also enabled). The dashboard opens with a live system diagram, then six rows:

0. **How traffic flows** — a data-driven Canvas diagram: device fleet → impairment proxy → QUIC server → workloads, with Prometheus scrapes dashed. The proxy box puts each configured profile setting (`quixiot_proxy_profile_setting`) next to what the proxy observed itself doing. Links after the proxy are coloured by observed loss and sized by how much of the bandwidth cap is in use.
1. **At a glance** — active QUIC connections, pubsub subscribers, proxy sessions, reconnects, drop rate, throughput
2. **Network impairment** — drop rate by direction, enforced delay heatmap, packet rates, drops/dupes/reorders
3. **QUIC resilience** — handshake duration heatmap, RTT per client, cumulative handshakes vs reconnects
4. **WebTransport pubsub** — datagrams in/out by topic, datagram round-trip loss, publish-to-receive latency p50/p95/p99
5. **HTTP/3 workload** — request rate by path, latency percentiles, upload bytes/sec, upload duration heatmap
6. **Proxy detail** — bytes/sec by direction, sessions over time, enforced delay percentiles

Variables: `client_id`, `topic`, and `direction` filter every panel.

Prometheus is also bounded by time and size (`PROM_RETENTION=1d`,
`PROM_RETENTION_SIZE=1GB` by default). Tear it down (data volumes survive —
drop them with `docker volume rm deploy_prom-data deploy_grafana-data` if you
want a clean slate):

```sh
make grafana-down
make grafana-logs    # tail compose logs
make grafana-status  # ps for the two containers
```

### Live system diagram (shareable page)

`make grafana` also starts a small nginx container serving `deploy/flow/index.html` at <http://127.0.0.1:8090/> (`FLOW_PORT` overrides the port). It is a newspaper-style explainer of the same system, drawn with D3 from live Prometheus data:

- a headline and summary written from the current numbers (profile, configured vs observed loss, reconnects)
- a flow diagram where dots move at the packet rate the proxy sees; the share that falls into the "dropped" pile is the observed drop ratio, and the time a dot spends crossing the proxy follows the observed median delay
- a "What TCP would do with the same packets" section that makes two points about QUIC versus HTTP/2 over TCP, plus its costs:
  - head-of-line blocking: one lost upload packet over a shared TCP connection holds up the state polls and pubsub messages behind it, while QUIC holds up only the upload. A model run with the live loss rate, delay and upload rate shows how often each would happen
  - handshakes: a sequence diagram scaled to the live round trip, showing TCP + TLS 1.3 needing one more round trip than QUIC before the first answer
  - tradeoffs: blocked UDP and the need for a fallback, datagrams that are never resent, CPU cost, keepalives, and lost visibility for network tools
  
  QuixIoT only runs QUIC, so every TCP number is modeled rather than measured. The model gives both protocols the same packet losses and resend delay, and the page says so.
- a second diagram for the [WebSocket fleet](#websocket-fleet-1000-mutual-tls-connections), when it is running. It draws every device as a square, one row per site. Outlined squares are the devices each site is missing, and squares blink red at the rate the fleet reports reconnects. Next to the hub are each message type's rate and median latency, and a waterfall of what one TCP + TLS 1.3 + WebSocket connect costs. A paragraph ties it to the TCP section below: on a clean local link nothing waits, but behind the QUIC fleet's proxy every connect would cost three round trips and a lost packet would hold up its whole connection
- a configured-vs-observed chart for every impairment setting (loss, delay, duplicates, reorders, bandwidth)

nginx forwards `/api/v1/` to Prometheus, so the page needs no CORS setup. To open the file without the container, serve `deploy/flow/` with any static server and add `?prom=http://127.0.0.1:9090`; Prometheus allows cross-origin reads by default.

Prometheus targets page: <http://127.0.0.1:9090/targets>. The fleet rewrites `deploy/targets/clients.json` on every start, and Prometheus's file_sd refreshes it every 5 s — so per-client breakdowns appear within a few seconds of `make run-fleet`.

## Demo And Verification

Launch the four-pane tmux demo:

```sh
./scripts/demo.sh
```

By default it starts:

- server on `127.0.0.1:4444`
- proxy on `127.0.0.1:4443` with `cellular-3g`
- fleet with `10` mixed-role clients
- a live metrics pane for server and proxy counters

Run the scripted verification sweep:

```sh
./scripts/verify.sh
```

Defaults:

- 30 seconds per profile
- profiles: `wifi-good`, `cellular-lte`, `cellular-3g`, `satellite`, `flaky`
- one mixed-role client through the proxy with client metrics enabled

Useful overrides:

```sh
DURATION_SECONDS=10 PROFILES="wifi-good flaky" ./scripts/verify.sh
COUNT=25 PROFILE=flaky ./scripts/demo.sh
```

## WebSocket Fleet (1000 mutual-TLS connections)

A second, independent workload: `wsserver` is a `wss://` hub and `wsfleet` simulates 1000 IoT devices. Each device holds **its own** WebSocket, so the run has 1000 TCP connections, 1000 TLS 1.3 handshakes, and 1000 client certificates. The QUIC side of quixiot goes the other way and coalesces a client's workloads onto one connection.

```sh
make ws-sim                          # 1000 devices for 60s, then a pass/fail report
make ws-sim WS_DURATION=90s WS_CHURN=2s   # drop a random device's TCP connection every 2s
make ws-sim WS_COUNT=200 WS_TELEMETRY_INTERVAL=250ms   # smaller fleet, 4x the telemetry rate
```

Or run the two sides separately (the fleet runs until Ctrl-C and prints the report on exit):

```sh
make run-wsserver
make run-wsfleet WS_CHURN=2s
```

### Certificates: one CA, one cert per device

`make ws-certs` (a dependency of the targets above) runs `wsserver --gen-certs`, which keeps a small device CA in `var/certs/ws/`:

```text
var/certs/ws/ca.pem, ca.key            fleet CA (ECDSA P-256), reused across runs
var/certs/ws/server.pem, server.key    hub leaf, ServerAuth, SANs 127.0.0.1 / localhost / ::1
var/certs/ws/clients/client00001.pem   one leaf per device, ClientAuth, CN = device identity
            ...       client01000.pem
```

Issuance is idempotent. A second run verifies every existing cert against the CA and signs only what is missing or invalid, so `make ws-certs WS_CLIENTS=2000` adds 1000 certs without touching the first 1000. To start over with a new CA, run `bin/wsserver --gen-certs --force-certs --cert-dir var/certs/ws`.

The hub requires and verifies a client certificate (`tls.RequireAndVerifyClientCert`, TLS 1.3 only). It also rejects any CN that is not `clientNNNNN` during the handshake. A device's identity, and from it the device's site, comes from the verified certificate, never from a message field. The hub also stamps `from` on relayed events, so one device cannot speak for another. Devices trust only the fleet CA, and reconnects reuse a TLS session ticket (the `tls resumed` line in the report).

### What the devices and hub say to each other

| Interaction | Direction | Measured |
| --- | --- | --- |
| telemetry → ack | device → hub → device | ack round trip (device side), sequence gaps (hub side) |
| command → command_result | hub → device → hub | `read_sensor` / `locate` / `set_interval` / `reboot`, round trip at the hub |
| site event fan-out | device → hub → the other devices at its site (50 per site) | publish → peer receive latency |
| broadcast | hub → every device | send → receive latency, fan-out time |
| ping / pong | hub → device | heartbeat round trip; a missed pong ends the session |

`set_interval` changes a device's telemetry rate. `reboot` (1% of commands by default, about one device every 5s) makes it close cleanly and redial 1–3s later, so the server itself causes some churn. `WS_CHURN` adds abrupt drops with no close frame. Devices reconnect with jittered exponential backoff. When the same identity connects twice, the newer session replaces the older one.

Each session's hub writer drains a bounded queue. When a device can't keep up, its messages are dropped and counted rather than blocking the reader, the broadcaster, or the device's site peers.

### Reading the report

`wsfleet` prints a progress line every 5s and a report at the end. Then `ws-sim` prints the hub's own tally so the two sides can be compared. On a laptop, 1000 devices produce about 1k messages/s upstream and 2.5–3k/s downstream, with sub-millisecond median round trips. The run exits non-zero if a check fails: every device connected at once, ≥ 99% of telemetry acknowledged, site events delivered, and no protocol errors. Readings lost because churn deliberately cut a session are listed separately and not counted against the 99%.

Under churn, the sender's and receiver's counts can differ by a few messages. A successful write only means the kernel accepted the bytes, and a device that drops its socket loses whatever was still in flight. That gap is why the protocol has acks.

Metrics carry no per-device labels: 1000 devices are two Prometheus targets (`quixiot-ws-server`, `quixiot-ws-fleet`), not 1000. With `make grafana` running, open the **QuixIoT — WebSocket fleet** dashboard at <http://127.0.0.1:3000/d/quixiot-ws>. Its first row is a live Canvas diagram: devices → hub → message types, with rates, latencies, reconnects and the median cost of each connect step. The [live page](#live-system-diagram-shareable-page) draws the same fleet in D3.

Knobs (Make variable → flag): `WS_COUNT` (`--count`), `WS_RAMP` (`--ramp`), `WS_DURATION`, `WS_CHURN` (`--churn-every`), `WS_SITE_SIZE`, `WS_SITE_EVENT_EVERY`, `WS_TELEMETRY_INTERVAL`, `WS_COMMAND_RATE`, `WS_BROADCAST_INTERVAL`. See `bin/wsserver -h` for more, such as `--command-mix`, `--ping-interval`, and `--send-queue`. To go past one process, split the ID space with `wsfleet --first-device 1001 --count 1000`. Each device needs one file descriptor on each side; Go raises the soft limit to the hard limit at start-up, and `wsfleet` warns if it is still too low.

## Make Targets

- `make build`: build `bin/server`, `bin/client`, `bin/proxy`, `bin/fleet`, `bin/wsserver`, `bin/wsfleet`
- `make certs`: generate the local CA and server leaf
- `make run-server`: run the server with local certs (plain metrics on `127.0.0.1:9103`)
- `make run-proxy PROFILE=cellular-lte`: run the proxy (metrics on `127.0.0.1:9104`)
- `make run-client ROLE=mixed`: run one client through the proxy (set `CLIENT_METRICS_ADDR=` empty to disable scraping)
- `make run-fleet COUNT=50 ROLE=mixed`: run a fleet through the proxy (per-child metrics from `127.0.0.1:9200`+)
- `make up UPLOAD_MAX_BYTES=536870912 LOG_MAX_BYTES=5242880`: start the background stack with tighter upload/log caps
- `make metrics`: print server and proxy metrics
- `make verify`: run `scripts/verify.sh`
- `make demo`: run `scripts/demo.sh`
- `make grafana`: start the docker-compose Prometheus + Grafana stack (`PROM_RETENTION=1d` default)
- `make grafana-down`: stop the observability stack
- `make grafana-logs` / `make grafana-status`: tail logs / show container status
- `make up`: start server + proxy (`PROFILE`) + fleet (`COUNT` × `ROLE`) in the background with bounded upload/log storage
- `make down`: stop the background workload
- `make restart`: down, then up (useful for swapping `PROFILE`)
- `make status` / `make logs`: component state / `tail -F` over all three logs
- `make ws-certs WS_CLIENTS=1000`: create or extend the WebSocket fleet PKI (CA + server + one cert per device)
- `make run-wsserver` / `make run-wsfleet WS_COUNT=1000`: run the WebSocket hub / device fleet in the foreground
- `make ws-sim WS_DURATION=60s WS_CHURN=2s`: one-shot WebSocket fleet run with a pass/fail report

## Expected Behavior

| Profile | What You Should See |
| --- | --- |
| `wifi-good` | Low latency, almost no drops, fast uploads, stable pubsub |
| `cellular-lte` | Mild latency and occasional drops, but steady uploads and polling |
| `cellular-3g` | Noticeable latency and slower uploads, pubsub still keeps flowing |
| `satellite` | High RTT dominates request latency, but connections stay established |
| `flaky` | Most stressful profile; retries and loss recovery are visible, but the workload still completes |

The verification script checks:

- client reconnects stay near zero
- proxy drop rate tracks the configured profile within roughly one standard deviation
- every uploaded file matches the deterministic SHA-256 the client intended to send

## Repo Layout

```text
cmd/{server,client,proxy,fleet}    binaries (HTTP/3 + QUIC stack)
cmd/{wsserver,wsfleet}             WebSocket hub + 1000-device fleet (wss://, mutual TLS)
internal/                          implementation packages
configs/                           proxy impairment profiles
scripts/                           demo, verify, and helper tooling
deploy/                            docker-compose, prometheus.yml, Grafana provisioning + dashboards
testdata/                          fixture area
var/{certs,uploads,logs,run}/       runtime artifacts (gitignored)
```

`plan.md` is a gitignored progress tracker for the phase-by-phase implementation history.
