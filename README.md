# quixiot

QuixIoT is a Go proof of concept for running a realistic IoT workload over HTTP/3 + QUIC across a deliberately lossy UDP link.

It exercises three paths on one transport stack:

1. WebTransport pubsub for telemetry datagrams and command streams
2. HTTP/3 streaming uploads with SHA-256 verification
3. HTTP/3 polling for `/state` and `/config/{clientID}`

The repo also includes a profile-driven UDP proxy, Prometheus metrics, a 1000-device fleet that runs in one process, and demo / verification scripts.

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

Launch the full fleet through the proxy: 1000 devices in one process, in sites of 50, each holding one QUIC connection that carries its polls, uploads, telemetry datagrams and command streams:

```sh
make run-server
PROFILE=cellular-3g make run-proxy
make run-fleet                       # COUNT=1000 SITE_SIZE=50 FLEET_RAMP=20s
```

## Metrics

Every binary exposes Prometheus metrics on a plain HTTP endpoint so a single Prometheus instance can scrape the whole stack:

| Component | Default address | Flag |
| --- | --- | --- |
| server (mirror of the in-band `/metrics`) | `127.0.0.1:9103` | `--metrics-plain-addr` |
| proxy | `127.0.0.1:9104` | `--metrics-addr` |
| client (standalone) | none unless set | `--metrics-addr` |
| fleet (all QUIC devices) | `127.0.0.1:9106` | `--metrics-addr` |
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
make up PROFILE=flaky                # server + proxy + 1000 QUIC devices
make up PROFILE=cellular-3g COUNT=200   # another profile, a smaller fleet
make ws-up                           # the 1000-device WebSocket fleet, in the background
make ws-down                         # stop it
make status                          # RUNNING / stopped per component, and anything broken
make logs                            # tail -F server + proxy + fleet
make restart PROFILE=satellite       # swap profiles without losing Prometheus history
make down                            # SIGINT everything and wait until it has stopped
```

`make up` is storage-bounded by default: uploaded payloads in `var/uploads`
are pruned to 1 GiB (`UPLOAD_MAX_BYTES=1073741824`), oldest first, and each
process log keeps three 10 MiB files (`LOG_MAX_FILES=3`,
`LOG_MAX_BYTES=10485760`). The server lists the upload directory once, at
start-up, and tracks it in memory from then on, so give each server its own.

#### When something is broken

Lossy profiles are meant to lose packets, so loss alone is never a problem.
[`deploy/prometheus-rules.yml`](deploy/prometheus-rules.yml) says what is:

- **DevicesOffline**: the server has pubsub sessions for fewer than 90% of the fleet for 2 minutes. This is counted at the server, because a device can believe it is connected after its session has died.
- **WorkFailing**: more than 10% of polls, uploads or published messages fail for a minute. A request that gets no answer within `--request-timeout` (60 s) counts as failed.

Firing alerts appear at the top of the live page, in `make status`, and at
<http://127.0.0.1:9090/alerts>.

Prefer to run a single component in the foreground (e.g. to watch server logs inline)? The existing `run-server`, `run-proxy`, `run-client`, `run-fleet` targets still work.

Open Grafana at <http://127.0.0.1:3000/d/quixiot-overview> (admin / admin; anonymous viewer is also enabled; `GF_PORT` moves it). The **QUIC fleet** dashboard follows the same order as the live page, one point per row:

1. **At a glance**: devices connected, connections, reconnects, packet loss, poll time p99, telemetry arriving
2. **How traffic flows**: a data-driven Canvas diagram of the 1000-device fleet → impairment proxy → QUIC server → workloads. The proxy box puts each configured profile setting (`quixiot_proxy_profile_setting`) next to what the proxy observed itself doing; links after the proxy are coloured by observed loss
3. **The network does what the profile says**: packets dropped vs configured, the delay the proxy added, packet rates, duplicates and reorders, bandwidth per device vs the cap
4. **The connections hold**: devices connected by site, round trip for every device, handshakes vs reconnects
5. **Lost packets cost time, not answers**: poll time for every poll, poll and upload p50/p99, requests and failures, upload throughput, server request time
6. **Datagrams are never resent**: share of telemetry (datagrams) and commands (streams) that arrive, against the expected (1 − p)², publish-to-arrival latency per surface, message rates, server drops
7. **QUIC against TCP**: a placeholder for a TCP fleet
8. **Proxy internals** and a collapsed **Glossary**

The only variable is `direction`. Percentiles are interpolated from histogram buckets, 10–30% wide above 10 ms, so read them as accurate to about that, not to the millisecond. Metrics carry no per-device labels: the fleet is one Prometheus target, and sites are the finest breakdown. The **WebSocket fleet** dashboard (<http://127.0.0.1:3000/d/quixiot-ws>) is described [below](#websocket-fleet-1000-mutual-tls-connections).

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

`make grafana` also starts a small nginx container serving `deploy/flow/index.html` at <http://127.0.0.1:8090/> (`FLOW_PORT` overrides the port). It is a newspaper-style explainer drawn with D3 from live Prometheus data. Every figure shows a whole fleet, and each section makes one point before the next begins:

- **The QUIC fleet**: a headline written from the current numbers, and a figure that draws all 1000 devices as squares, one row per site, sending packets through the proxy to the server. The share of dots that falls into the "dropped" pile is the observed loss; squares blink red when a device reconnects
- **The network does what the profile says**: configured vs observed for every impairment setting, bandwidth per device. Duplicates and reorders are shares of the packets that were not dropped, because the proxy rolls for them after the drop
- **Lost packets cost time, not answers**: a histogram of every poll's duration, with two round trips, the median and the slowest 1% marked
- **Datagrams are never resent**: the share of telemetry (datagrams) and commands (streams) that arrive, against the expected (1 − p)², and what resending costs streams in latency
- **A second fleet: 1000 devices on WebSockets**, when `make ws-up` is running: every device, its site, reconnects, each message type's rate and latency, and what one TCP + TLS 1.3 + WebSocket connect costs
- **What TCP does with the same packets**, when `make compare` is running: the three transports' connections side by side with the loss netem applied to each, the measured distribution of poll and command latency for QUIC, HTTP/2 and HTTP/1.1 with uploads running and paused (the page's old Monte Carlo model as dashed lines), and the tradeoffs from the same run (datagrams lost for good, HTTP/1.1's extra connections and handshakes, upload throughput, resends). See [The TCP twin](#the-tcp-twin-quic-vs-http2-vs-http11-under-the-same-loss)
- **What QUIC costs**: blocked UDP, CPU, keepalives, visibility for network tools

nginx forwards `/api/v1/` to Prometheus, so the page needs no CORS setup. To open the file without the container, serve `deploy/flow/` with any static server and add `?prom=http://127.0.0.1:9090`; Prometheus allows cross-origin reads by default.

Prometheus targets page: <http://127.0.0.1:9090/targets>. The stack scrapes five targets: server, proxy and QUIC fleet (`quixiot-fleet`), plus the WebSocket hub and fleet, and the six compare containers (`quixiot-cmp`) when they run. The page and the Grafana dashboard name their jobs, so the compare fleets never add into the host fleet's numbers.

## The TCP twin: QUIC vs HTTP/2 vs HTTP/1.1 under the same loss

Every QUIC device sends its polls (HTTP/3), uploads (HTTP/3) and pubsub (WebTransport) over one connection. The twin runs the same devices and the same work over TCP, so the page can show measured head-of-line blocking instead of a model:

```bash
make compare PROFILE=flaky COUNT=6     # six containers: quixiot-cmp-{quic,h2,h1}-{server,fleet}
make compare-status                    # containers, devices connected, uploads on or paused
make compare-down
```

`--transport` on `cmd/server`, `cmd/client` and `cmd/fleet` picks the stack. The roles, wire format, upload handler and broker are shared:

| `--transport` | Connections per device | Polls and uploads | Pubsub |
| --- | --- | --- | --- |
| `quic` (default) | 1 QUIC | HTTP/3 streams | WebTransport streams and datagrams |
| `h2` | 1 TCP + TLS 1.3 | HTTP/2 streams | a full-duplex HTTP/2 stream (`POST /pubsub`) on the same connection |
| `h1` | 3 TCP + TLS 1.3 | one HTTP/1.1 keep-alive connection each | a WebSocket (RFC 6455) on its own connection |

Pubsub over h2 is not a WebSocket: Go 1.26's server accepts RFC 8441 extended CONNECT only with `GODEBUG=http2xconnect=1`, and its client refuses to send the `:protocol` pseudo-header at all. The h2 devices instead hold one long request whose body and response both stream, framed exactly like the WebTransport stream.

**Impairment.** The proxy only handles UDP, so all three transports run in Docker behind Linux `tc netem`, set from the same profiles (`internal/netem`): each container shapes its own egress on its data network, the fleet the `to_server` direction and the server `to_client`. Loss maps to `loss random`, `Latency + U[0, Jitter]` to `delay (Latency + Jitter/2) ± Jitter/2`, and the per-device bandwidth times `COUNT` to `rate` (netem shapes the whole container). Duplicates and reordering are left out. GSO is capped at one segment and `QUIC_GO_DISABLE_GSO=true`, so netem drops single packets for every transport. The netem counters come out as `quixiot_netem_{sent,dropped}_packets_total{transport,direction}`, so Prometheus shows the loss each transport actually got.

**Control.** Uploads run for the first half of every `CMP_UPLOAD_CYCLE` (default `10m`) and pause for the second, on the wall clock so the three fleets switch together. Poll and pubsub latencies carry `uploads="on|off"`; a sample counts as `off` only if no upload of its device was in flight at any point during it.

**Metrics.** Client histograms carry `transport="quic|h2|h1"`, with buckets every ~12% between 10 ms and 2 s. From `TCP_INFO` (Linux): `quixiot_client_tcp_retransmits_total`, `_segments_out_total`, smoothed RTT in `quixiot_client_rtt_seconds{conn}`, `quixiot_client_tcp_bytes_in_flight`, `_cwnd_segments` and `_notsent_bytes` per connection role, and the server's `quixiot_server_tcp_*`. QUIC's counterpart is `quixiot_client_quic_packets_{lost,sent}_total`.

The schedule defaults to a poll and a command every 2 s, telemetry every 1 s, and a 64 KiB upload every 20 s per device (`CMP_POLL`, `CMP_COMMAND`, `CMP_TELEMETRY`, `CMP_UPLOAD_INTERVAL`, `CMP_UPLOAD_SIZE`), the same for every transport. Metrics are published on `127.0.0.1:9121`–`9126` and scraped as job `quixiot-cmp`. Images build from the local `nginx:1.27-alpine` with `iproute2` added, so nothing new is pulled.

## Demo And Verification

Launch the four-pane tmux demo:

```sh
./scripts/demo.sh
```

By default it starts:

- server on `127.0.0.1:4444`
- proxy on `127.0.0.1:4443` with `cellular-3g`
- the 1000-device QUIC fleet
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
COUNT=200 PROFILE=flaky ./scripts/demo.sh
```

## WebSocket Fleet (1000 mutual-TLS connections)

A second, independent workload: `wsserver` is a `wss://` hub and `wsfleet` simulates 1000 IoT devices. Each device holds **its own** WebSocket, so the run has 1000 TCP connections, 1000 TLS 1.3 handshakes, and 1000 client certificates.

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

Or keep it running in the background for Grafana and the live page: `make ws-up` (`WS_CHURN=2s make ws-up` to add churn) and `make ws-down`.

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

`wsfleet` prints a progress line every 5s and a report at the end. Then `ws-sim` prints the hub's own tally so the two sides can be compared. On a laptop, 1000 devices produce about 1k messages/s upstream and 2.5–3k/s downstream, with sub-millisecond median round trips. The run exits non-zero if a check fails: every device connected at once, ≥ 99% of telemetry acknowledged, at least one site event delivered, and no protocol errors. Readings lost because churn deliberately cut a session are listed separately and not counted against the 99%.

Under churn, the sender's and receiver's counts can differ by a few messages. A successful write only means the kernel accepted the bytes, and a device that drops its socket loses whatever was still in flight. That gap is why the protocol has acks.

Metrics carry no per-device labels: 1000 devices are two Prometheus targets (`quixiot-ws-server`, `quixiot-ws-fleet`), not 1000. With `make grafana` running, open the **QuixIoT — WebSocket fleet** dashboard at <http://127.0.0.1:3000/d/quixiot-ws>. Its first row is a live Canvas diagram: devices → hub → message types, with rates, latencies, reconnects and the median cost of each connect step. The [live page](#live-system-diagram-shareable-page) draws the same fleet in D3.

Knobs (Make variable → flag): `WS_COUNT` (`--count`), `WS_RAMP` (`--ramp`), `WS_DURATION`, `WS_CHURN` (`--churn-every`), `WS_SITE_SIZE`, `WS_SITE_EVENT_EVERY`, `WS_TELEMETRY_INTERVAL`, `WS_COMMAND_RATE`, `WS_BROADCAST_INTERVAL`. See `bin/wsserver -h` for more, such as `--command-mix`, `--ping-interval`, and `--send-queue`. To go past one process, split the ID space with `wsfleet --first-device 1001 --count 1000`. Each device needs one file descriptor on each side; Go raises the soft limit to the hard limit at start-up, and `wsfleet` warns if it is still too low.

## Make Targets

- `make build`: build `bin/server`, `bin/client`, `bin/proxy`, `bin/fleet`, `bin/wsserver`, `bin/wsfleet`
- `make certs`: generate the local CA and server leaf, or keep them if they are still valid (`bin/server --gen-certs --force-certs` starts over)
- `make run-server`: run the server with local certs (plain metrics on `127.0.0.1:9103`)
- `make run-proxy PROFILE=cellular-lte`: run the proxy (metrics on `127.0.0.1:9104`)
- `make run-client ROLE=mixed`: run one device through the proxy, for debugging (metrics on `127.0.0.1:9105`, not scraped, so dashboards show only the fleet)
- `make run-fleet COUNT=1000 SITE_SIZE=50`: run the QUIC fleet in one process through the proxy (metrics on `127.0.0.1:9106`)
- `make up UPLOAD_MAX_BYTES=536870912 LOG_MAX_BYTES=5242880`: start the background stack with tighter upload/log caps
- `make metrics`: print server and proxy metrics
- `make verify`: run `scripts/verify.sh`
- `make demo`: run `scripts/demo.sh`
- `make grafana`: start the docker-compose Prometheus + Grafana stack (`PROM_RETENTION=1d` default)
- `make grafana-down`: stop the observability stack
- `make grafana-logs` / `make grafana-status`: tail logs / show container status
- `make up`: start server + proxy (`PROFILE`) + QUIC fleet (`COUNT`, `SITE_SIZE`, `FLEET_RAMP`) in the background with bounded upload/log storage
- `make down`: stop the background workload and wait for it; a shutdown that hangs is ended after `STOP_WAIT=15` seconds
- `make restart`: down, then up (useful for swapping `PROFILE`)
- `make status` / `make logs`: component state, devices connected and firing alerts / `tail -F` over the logs
- `make ws-certs WS_CLIENTS=1000`: create or extend the WebSocket fleet PKI (CA + server + one cert per device)
- `make run-wsserver` / `make run-wsfleet WS_COUNT=1000`: run the WebSocket hub / device fleet in the foreground
- `make ws-sim WS_DURATION=60s WS_CHURN=2s`: one-shot WebSocket fleet run with a pass/fail report
- `make ws-up` / `make ws-down`: start / stop the WebSocket hub and fleet in the background
- `make compare PROFILE=flaky COUNT=6` / `make compare-down`: start / remove the TCP twin (QUIC, HTTP/2 and HTTP/1.1 fleets in Docker behind tc netem)
- `make compare-status` / `make compare-logs`: the compare containers and their fleets / their logs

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
cmd/{server,client,proxy,fleet}    binaries (HTTP/3 + QUIC stack; fleet runs 1000 devices in one process)
cmd/{wsserver,wsfleet}             WebSocket hub + 1000-device fleet (wss://, mutual TLS)
internal/                          implementation packages
configs/                           proxy impairment profiles
scripts/                           demo, verify, and helper tooling
deploy/                            docker-compose, prometheus.yml and alert rules, Grafana provisioning + dashboards
testdata/                          fixture area
var/{certs,uploads,logs,run}/       runtime artifacts (gitignored)
```

`plan.md` is a gitignored progress tracker for the phase-by-phase implementation history.
