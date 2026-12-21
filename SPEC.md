# anycastd — Architecture Specification

## 1. Introduction

`anycastd` is a compact daemon that announces and withdraws virtual (anycast)
addresses over BGP based on the health of the services running behind them.
It implements L3 load balancing without a dedicated, stateful control plane:
when a service on a node is healthy, its prefixes are announced to configured
BGP peers; when the service becomes unhealthy, the prefixes are withdrawn so
traffic is steered to another node.

The daemon is written in Go and uses [GoBGP](https://github.com/osrg/gobgp)
(v3 or v4, selectable via the config `engine` field) as its embedded BGP
engine. The module path is `github.com/runityru/anycastd`.

### Goals

* Announce anycast prefixes only while a service is healthy.
* Withdraw announced prefixes promptly when checks start failing.
* Rely on service-level health checks written in pure Go (no shelling out).
* Expose Prometheus metrics so operators can observe announcements and peers.
* Follow [12-factor](https://12factor.net) principles as far as a structured
  YAML/JSON configuration file allows.

## 2. High-Level Architecture

The daemon is composed of several packages. Startup and wiring happen in
`cmd/anycastd/main.go`; the functional building blocks live in dedicated
packages.

```text
+--------------------------------------------------------------+
| cmd/anycastd/main.go                                          |
|   - envconfig (CONFIG_PATH, LOG_LEVEL)                        |
|   - loads config, wires errgroup, signals                     |
|   - builds driver spec, starts BGP driver, starts services    |
+--------------------------------------------------------------+
        |                     |                    |
        v                     v                    v
+-------------+       +-------------+       +--------------+
|  announcer  |       |  checkers   |       |   service    |
|  (BGP)      |       |  (health)   |       |  (orchestr.) |
|  + gobgpv3  |       |  registry   |       |  metrics     |
|  + gobgpv4  |       |             |       |              |
+-------------+       +-------------+       +--------------+
```

### Deployment view

Each node runs one `anycastd` instance next to the service it protects. The
embedded GoBGP speaker peers with the upstream routers and announces the anycast
prefixes only while the local checks pass; routers then ECMP traffic over the
nodes that currently announce the prefix.

```mermaid
flowchart LR
    client([Clients]) -->|"VIP traffic"| routers

    subgraph routers["BGP peers (routers)"]
        r1["Router 1"]
        r2["Router 2"]
    end

    subgraph node["Node (one anycastd per node)"]
        direction TB
        subgraph proc["anycastd process"]
            svc["service loops"] --> ann["announcer"] --> gobgp["GoBGP v3 / v4"]
            svc --> chk["checkers"]
            metrics["HTTP /metrics"]
        end
        local["Local service (VIP on dummy0)"]
        chk -. "probe" .-> local
    end

    gobgp <== "BGP TCP 179 / BFD UDP 3784,4784" ==> r1 & r2
    routers -->|"only if prefix announced"| local
    prom[("Prometheus")] -->|"scrape"| metrics
```

Control flow per node: `checkers` → `service` (strategy + hysteresis) →
`announcer` (`AddPath` / `DeletePath`) → GoBGP → BGP `UPDATE` to peers.

### Components

* **`cmd/anycastd`** — entry point. Reads environment variables, loads and
  validates the configuration file, builds the engine-agnostic
  `announcer.DriverSpec` from the announcer config, constructs and starts the
  BGP driver selected by the config `engine` field via `newGoBGPDriver`
  (`gobgpv3.NewDriver` or `gobgpv4.NewDriver` + `Serve`/`Start`), builds one
  `service.Service` per configured service, and (optionally) starts the metrics
  HTTP server and the GoBGP metrics poller.
* **`announcer`** — defines the version-agnostic contracts (`Driver`,
  `BGPServer`, `PeerStateSource`, `ServerLifecycle`, `PeerManager`, `DriverSpec`
  / `PeerSpec`, `PeerState`) and the `Announcer` interface, plus an
  implementation that iterates over configured prefixes, calling `AddPath` /
  `DeletePath` for each. Also hosts the GoBGP peer/session metrics poller.
* **`announcer/gobgpv3`** — the full GoBGP v3 implementation of
  `announcer.Driver`. Exports `NewDriver`, `NewAdapter`, and
  `NewPeerStateSource`, wrapping a `*server.BgpServer` and isolating all
  GoBGP-specific types behind the version-agnostic contracts.
* **`announcer/gobgpv4`** — the GoBGP v4 adapter. The same version-agnostic
  `announcer.Driver` contract implemented over a GoBGP v4 `*server.BgpServer`.
  Both engines coexist in the one binary, selected by the config `engine` field.
* **`checkers`** — a registry of health check implementations, keyed by
  `kind`, with `Register` / `MustRegister` / `NewCheckerByKind`. Each checker
  implements the `Checker` interface.
* **`service`** — the orchestration layer. Runs the check loop for a service,
  applies a strategy over the check results, decides whether the service is up
  or down, and drives the announcer accordingly. Also owns the core metrics.
* **`config`** — YAML/JSON configuration model with validation.

## 3. Configuration

### 3.1 Environment variables

The process itself is configured via two environment variables, read through
`kelseyhightower/envconfig`; everything else comes from the configuration file
(see §3.2). There are **no command-line flags**.

| Variable      | Type        | Default        | Description                       |
| ------------- | ----------- | -------------- | --------------------------------- |
| `CONFIG_PATH` | `string`    | `/config.yaml` | Path to the YAML/JSON config file |
| `LOG_LEVEL`   | `log.Level` | `WARN`         | Logging verbosity (logrus levels) |

Log output uses a logrus `TextFormatter` with `FullTimestamp = true`.

### 3.2 Configuration file

The file is selected by `CONFIG_PATH` and may be **YAML** (`.yml` / `.yaml`) or
**JSON** (`.json`). Any other extension is rejected. YAML is converted to JSON
via an intermediate representation and then parsed with the same JSON decoding
path. The file is parsed and validated by `config.NewFromFile`, which returns
an error on any validation failure.

Top-level structure:

```yaml
announcer:
  engine: gobgpv4 # required, "gobgpv3" or "gobgpv4"; no default (bfd requires gobgpv4)
  router_id: 10.3.3.3 # required, IPv4
  local_address: 10.0.0.1 # optional, IPv4
  local_address6: 2001:db8::1 # optional, IPv6
  local_asn: 65999 # required, uint32
  routes: # required, list of CIDR prefixes
    - 10.0.0.128/32
    - 2001:db8:1::/48
  bfd: # optional, BFD to each peer (GoBGP v4 only)
    enabled: true # default false
    port: 3784 # default 3784 for all peers; set 4784 explicitly for multihop; range 1..65535
    min_tx_interval: 300ms # default GoBGP 1s; floor 50ms (ms in config, µs on the wire)
    min_rx_interval: 300ms # default GoBGP 1s; floor 50ms
    multiplier: 3 # default 3; range 1..255
  peers: # required, at least one
    - name: some_router_1
      remote_address: 10.0.0.252
      remote_asn: 65000
services: # required, at least one
  - name: http
    check_interval: 10s # required
    strategy: at_least_one # optional, default "at_least_one"
    strategy_options: {} # optional, JSON blob
    announce_threshold: 1 # optional, default 1 (announce after N consecutive healthy ticks)
    denounce_threshold: 1 # optional, default 1 (denounce after M consecutive failing ticks)
    checks: # required, at least one
      - kind: http_2xx # required
        spec: { ... } # required, JSON blob
        group: "" # optional
metrics:
  enabled: true # required
  address: 127.0.0.1:9090 # required
```

### 3.3 `announcer`

| Field            | Type       | Required | Validation                                                                                  |
| ---------------- | ---------- | -------- | ------------------------------------------------------------------------------------------- |
| `engine`         | `string`   | yes      | Required, no default. `gobgpv3` or `gobgpv4`; any other value is a config error             |
| `router_id`      | `string`   | yes      | IPv4 address                                                                                |
| `local_address`  | `string`   | no       | IPv4, must be a valid _session_ address (see below)                                         |
| `local_address6` | `string`   | no       | IPv6, must be a valid _session_ address (see below)                                         |
| `local_asn`      | `uint32`   | yes      | Local AS number                                                                             |
| `routes`         | `[]string` | yes      | Each entry a valid CIDR; IPv4 route requires an IPv4 peer, IPv6 route requires an IPv6 peer |
| `peers`          | `[]Peer`   | yes      | At least one peer; multihop peers need a local address                                      |
| `bfd`            | `BFD`      | no       | Optional BFD block; **GoBGP v4 only** (see §3.4.1)                                          |

> **Breaking schema change (deliberate).** The `engine` field is **required** and
> has **no default** — omitting it, or setting any value other than `gobgpv3` or
> `gobgpv4`, is a config error (fail-closed); there is no implicit fallback
> engine. The field is a **selector** for the BGP backend. Both the GoBGP v3 and
> GoBGP v4 backends are implemented and supported; the daemon refuses to start
> with any other value (see §4.1).

**Session-address validation** (`isSessionAddress`): the address must be a
valid IP, must **not** be an IPv6 link-local address, must **not** carry a
zone, and must **not** be an IPv4-mapped IPv6 address. GoBGP mishandles these
cases: IPv6 link-local addresses need a zone, a zone yields a `::` next hop,
and an IPv4-mapped IPv6 address is treated as IPv4.

**`LocalAddressFor(peer)`** returns the local address of the peer's address
family (`local_address` for IPv4 peers, `local_address6` for IPv6 peers), or
`""` when the value is unset or **unspecified**. The empty string tells GoBGP
to use the kernel route-lookup source address for the session.

### 3.4 `peer`

| Field             | Type     | Required | Validation                                                                        |
| ----------------- | -------- | -------- | --------------------------------------------------------------------------------- |
| `name`            | `string` | yes      | Peer name                                                                         |
| `remote_address`  | `string` | yes      | Valid session address (not IPv6 link-local, no zone, not 4-in-6, not unspecified) |
| `remote_asn`      | `uint32` | yes      | Remote AS number                                                                  |
| `enable_multihop` | `bool`   | no       | Enable eBGP multihop                                                              |
| `multihop_ttl`    | `uint32` | no       | `>= 1` when `enable_multihop` is true; otherwise unvalidated                      |

An IPv6 peer (`remote_address` parses as IPv6) selects the IPv6 local address.
When `enable_multihop` is set and no local address is available, an IPv6 peer
requires `local_address6`; an IPv4 peer requires `local_address`.

### 3.4.1 `bfd`

`announcer.bfd` enables Bidirectional Forwarding Detection (BFD) for fast
failure detection towards **each** configured BGP peer. A BFD session is
established to each peer's `remote_address`; for multihop peers (derived
automatically from `peer.enable_multihop`) BFD runs in multihop mode.

> **GoBGP v4 only (fail-closed).** BFD is supported exclusively by the GoBGP v4
> backend. Setting `enabled: true` with `engine: gobgpv3` is a **config error**;
> there is no implicit fallback.

| Field              | Type            | Required | Default            | Validation                                                                                                                               |
| ------------------ | --------------- | -------- | ------------------ | ---------------------------------------------------------------------------------------------------------------------------------------- |
| `enabled`          | `bool`          | no       | `false`            | Master switch for BFD                                                                                                                    |
| `port`             | `uint16`        | no       | `3784`             | Destination UDP port sent to the peer; default `3784` for **all** peers; set `4784` explicitly for multihop (RFC 5883); range `1..65535` |
| `min_tx_interval`  | `time.Duration` | no       | GoBGP `1s`         | Minimum transmit interval; floor `50ms`                                                                                                  |
| `min_rx_interval`  | `time.Duration` | no       | GoBGP `1s`         | Minimum receive interval; floor `50ms`                                                                                                   |
| `multiplier`       | `uint32`        | no       | `3`                | Detection multiplier; range `1..255` (max `255`)                                                                                         |

**Multihop is not set inside `bfd`** — it is derived automatically from the
peer's `enable_multihop`.

**`port` semantics.** `announcer.bfd.port` is the **destination** port that
anycastd sends BFD packets **to the peer**. The default is **`3784` for all
peers, including multihop** — GoBGP v4 does not switch the destination port
based on `enable_multihop`. For a multihop peer talking to an
RFC 5883-compatible router that listens on `4784`, set `port: 4784` explicitly;
do not rely on a default. The GoBGP receiving socket listens on **both `3784`
and `4784`**, so inbound packets are accepted on either. The setting is
**global for all peers** — a different port cannot be used for single-hop and
multihop peers at the same time.

**Units.** In configuration, `min_tx_interval` / `min_rx_interval` are Go
durations expressed in **milliseconds** (e.g. `300ms`). On the wire and in the
GoBGP API, BFD uses **microseconds** per RFC 5880. The local detection time is
roughly `min_rx_interval × multiplier` (e.g. 300ms × 3 ≈ 900ms failover); the
exact value negotiated with the peer also depends on the peer's own timers
(RFC 5880).

**Validation scope:** the range/floor checks above apply **only when
`enabled: true`**; a disabled `bfd` block accepts any values. `min_tx_interval`
and `min_rx_interval` also have a **maximum of 4294967295 µs (~71.6 minutes)**,
which guarantees that the conversion to the GoBGP `uint32` microsecond field is
safe.

### 3.5 `service`

| Field                | Type            | Required                         | Notes                                                                                                                                                              |
| -------------------- | --------------- | -------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `name`               | `string`        | yes                              | Service name (used in metrics labels)                                                                                                                              |
| `check_interval`     | `time.Duration` | yes                              | Interval between check rounds                                                                                                                                      |
| `strategy`           | `string`        | no                               | One of `all`, `at_least_one`, `all_in_group`, `at_least_n_percentage`; default `at_least_one`                                                                      |
| `strategy_options`   | JSON blob       | only for `at_least_n_percentage` | Parameters of the strategy (`n` for `at_least_n_percentage`); ignored by the others. Missing options for `at_least_n_percentage` abort startup (JSON decode error) |
| `announce_threshold` | `int`           | no                               | Announce after N consecutive healthy ticks; default `1` (immediate); `>= 1`                                                                                        |
| `denounce_threshold` | `int`           | no                               | Denounce after M consecutive failing ticks; default `1` (immediate); `>= 1`                                                                                        |
| `checks`             | `[]Check`       | yes                              | At least one check                                                                                                                                                 |

**Anti-flap (attempt tracker):** `announce_threshold` and `denounce_threshold`
implement anti-flap hysteresis on the announce/denounce lifecycle. The service
is announced only after `announce_threshold` consecutive healthy ticks and
withdrawn only after `denounce_threshold` consecutive failing ticks; a streak
resets when the sign flips. Both default to `1` (a zero value in the config is
treated as the default), which preserves the legacy immediate behaviour. The
two thresholds are **independent** — any positive values are accepted,
including `announce_threshold > denounce_threshold`, which yields a
fast-withdraw (fail-closed) configuration where a failing service is withdrawn
quicker than it is re-announced.

**Failover latency:** the time to withdraw a prefix after a real outage is
`denounce_threshold × check_interval`, and the time to re-announce after
recovery is `announce_threshold × check_interval`. A large `denounce_threshold`
delays withdrawal, so traffic keeps flowing to a dead node until the window
elapses — set it consciously. `anycastd_service_up` reflects the **raw** health
check every tick (unaffected by thresholds), so it may diverge from the actual
announced/withdrawn state while a streak is below its threshold.

**Strategies** (implemented in `service/strategy.go`, type
`Strategy func([]CheckResult) (bool, error)` where the returned `bool` means
_service is down_):

* `all` — service is down only if **every** check failed.
* `at_least_one` (default) — service is down if **any** check failed.
* `all_in_group` — service is down if **every** check in any group failed;
  checks are grouped by their `group` field. Checks with an empty `group`
  value are all aggregated into a single (empty) group.
* `at_least_n_percentage` — service is down if the ratio of failed checks
  exceeds `n` (parsed from `strategy_options` JSON `{"n": <float>}`).

### 3.6 `check`

| Field   | Type      | Required | Notes                                          |
| ------- | --------- | -------- | ---------------------------------------------- |
| `kind`  | `string`  | yes      | Registered checker kind                        |
| `spec`  | JSON blob | yes      | Checker-specific configuration                 |
| `group` | `string`  | no       | Group name used by the `all_in_group` strategy |

### 3.7 `metrics`

| Field     | Type     | Required | Notes                                                             |
| --------- | -------- | -------- | ----------------------------------------------------------------- |
| `enabled` | `bool`   | yes      | Whether to start the metrics HTTP server and GoBGP metrics poller |
| `address` | `string` | yes      | `host:port` for the Prometheus `/metrics` endpoint                |

**Current validation behaviour:** both fields use `validation.Required`, and the
ozzo validator treats `false` as blank. The whole `metrics` block is therefore
mandatory, `address` is required even when metrics are off, and `enabled: false`
(or omitting it) is rejected as "cannot be blank". In practice metrics are
always enabled through the configuration file.

## 4. Data Flows

### 4.1 Startup (cmd/anycastd/main.go)

1. Register a signal context for `SIGINT` / `SIGTERM`.
2. Read `CONFIG_PATH` / `LOG_LEVEL` via `envconfig.MustProcess`.
3. Load and validate the configuration (`config.NewFromFile`).
4. Configure logrus (level + `TextFormatter{FullTimestamp: true}`), right after
   the configuration is loaded and before any driver is built.
5. Create a cancellable `runCtx` (child of the signal context) and an `errgroup`
   on top of it. `runCtx` drives the service loops and the GoBGP metrics poller
   and is cancelled first in `shutdown()` so those loops stop before any prefix
   is withdrawn.
6. Build the engine-agnostic `announcer.DriverSpec` with
   `driverSpec(cfg.Announcer)` (resolves each peer's local address through
   `LocalAddressFor`).
7. **Engine selector:** `cfg.Announcer.Engine` selects the GoBGP backend —
   `gobgpv3` or `gobgpv4`. `newGoBGPDriver(engine, spec, *log.Logger)` returns
   the matching driver or aborts on an unknown engine. Config validation already
   restricts the selector to those two values, so the check is defense-in-depth.
8. Run `driver.Serve()` on its **own goroutine, outside the cancellable
   errgroup** (both engines' `Serve()` loops block and do not return until the
   server is stopped, so they must not be in the group that must finish during
   shutdown). `Serve` is terminated by `driver.Stop()` in `shutdown()`; a
   non-nil `Serve` error is a fatal trigger that stops the process so the
   prefixes are withdrawn.
9. `driver.Start(ctx, spec)` — starts the global instance with the configured
   `RouterId`, `Asn`, and `ListenPort: -1` (GoBGP does not listen for incoming
   BGP connections: sessions are outbound-only; anycastd starts no gRPC
   server), registers peer-state logging, and applies each configured peer.
10. Create the core service metrics (`service.NewMetrics(appVersion)`), then
    build **all** services first (`buildServices`): for each service, build the
    checkers from the registry, create an `announcer.New` with the driver (a
    `BGPServer`) and the configured routes, and resolve the strategy. Building
    has no side effects; only afterwards is each `service.New(...)` started
    with `g.Go(svc.Run)`.
11. If metrics are enabled:
    * build an `http.Server` with explicit timeouts (`ReadHeaderTimeout: 10s`,
      `ReadTimeout: 10s`, `WriteTimeout: 30s`, `IdleTimeout: 120s`) whose mux
      serves the Prometheus handler on `/metrics` only, run via
      `ListenAndServe` on its own goroutine (shut down explicitly during
      shutdown),
    * on GoBGP v4, register the driver's FSM-timings collector,
    * create and run `announcer.NewMetricsRepository(driver, ...)` (GoBGP
      metrics poller, reading peer state through the driver's `PeerStateSource`).
12. Run `g.Wait()` on its own goroutine; on a non-nil error treat it as a
    shutdown trigger. The main flow then blocks on the root context until a
    termination signal arrives, at which point `shutdown()` runs.

### 4.1.1 Shutdown (cmd/anycastd/shutdown.go)

`shutdown()` tears down in a fixed order that is critical for anycast traffic.
Every blocking step is bounded by `shutdownTimeout` (10 s) and uses a fresh
context derived from `context.Background()`, never the already-cancelled signal
context:

1. `cancelRun()` stops the health-check loops and the metrics poller, and the
   errgroup is awaited, so nothing can re-announce a prefix after it has been
   withdrawn. If the loops do not exit within the timeout (or exit with an
   error) a warning is logged and shutdown **continues**; it never aborts.
2. Every announcer `Denounce`s its prefixes over the still-established BGP
   sessions (immediate UPDATE withdrawal via `DeletePath`).
3. The metrics HTTP server is shut down.
4. `driver.Stop()` stops the BGP engine, closing the peer sessions and, on
   GoBGP v4, tearing down BFD.

### 4.2 Announce / denounce lifecycle (service)

The `service.Service.Run` loop ticks every `check_interval` and runs one
`run` pass:

1. For each configured check, run it through `metrics.MeasureCall`, which times
   the call and records `anycastd_check_duration_seconds{service,check}`. A
   check that returns an error is recorded as **failed**.
2. Feed the collected `CheckResult` list to the strategy. The strategy returns
   `serviceDown` (bool).
3. Record `anycastd_service_up{service}` as `1`/`0` — this reflects the **raw**
   strategy result every tick, regardless of anti-flap thresholds.
4. Feed `serviceDown` to the attempt tracker (`service.AttemptTracker`). It
   tracks consecutive healthy/failing streaks and returns one of `none`,
   `announce`, or `denounce` (once a streak is at or above its threshold, the
   decision is repeated on **every** tick; the `announced` flag in step 5 makes
   the side effect idempotent and gives retry on failure):
   * `announce` only after `announce_threshold` consecutive healthy ticks;
   * `denounce` only after `denounce_threshold` consecutive failing ticks;
   * a streak resets when the sign flips; on cold start a healthy service
     announces on its first tick.
5. On `announce`, if the announcer was not previously announced, call
   `announcer.Announce(ctx)` and set `announced`; on `denounce`, if it was
   announced, call `announcer.Denounce(ctx)` and clear the flag.

This is **stateful**: prefixes are only re-announced/withdrawn on a hysteresis
transition, not on every tick. `anycastd_service_up` (step 3) records the raw
health every tick and may therefore diverge from the actual announced state
while a streak is below its threshold. `anycastd_service_announced` (updated
after step 5) records the **effective** BGP announce state: `1` only when the
prefix is locally confirmed announced (`announced` set) **and** at least one BGP
peer session is ESTABLISHED, `0` otherwise. When a peer-state source is wired
(the real driver), the gauge therefore drops to `0` if every peer session is
down even while the service is locally announced; with no source it equals the
locally-confirmed state. A failed `ListPeers` is logged and treated as
established (no flapping). A failed announce/denounce side effect leaves the
value unchanged until the next successful retry. The announce/denounce side
effect fires at most once per transition; on a failed side effect the internal
`announced` flag is not changed so the transition is retried on the next tick.

The gauge is recomputed once per service `check_interval`, so it can lag a
peer-state change by up to one interval; `anycastd_gobgp_peer_session_state`
(polled every 1 s) is the timely indicator of live sessions. A failed
`ListPeers` is treated as established (fail-open, to avoid flapping), which can
briefly over-report announced if peer listing fails.

### 4.3 Announce / denounce mechanics (announcer)

`announcer.Announce(ctx)` iterates over all configured prefixes and calls
`BGPServer.AddPath(ctx, prefix)` for each. `Denounce` does the same with
`DeletePath`. The engine's adapter (`gobgpv3` or `gobgpv4`) builds the
engine-native path for each prefix and calls the GoBGP server's `AddPath` /
`DeletePath` (see §5 and §5.1).

## 5. BGP Behavior (gobgpv3 driver)

`announcer/gobgpv3` provides the full GoBGP v3 `Driver`. `NewDriver` returns an
`announcer.Driver` (ServerLifecycle + PeerManager + PeerStateSource + BGPServer);
`NewAdapter(*server.BgpServer)` returns an `announcer.BGPServer`, and
`NewPeerStateSource` an `announcer.PeerStateSource`.

For each prefix, `newPath` (in `announcer/gobgpv3/adapter.go`):

* Parses the prefix with `netip.ParsePrefix`.
* Selects the address family by the address type:
  * IPv4 → `AFI_IP`, next hop `0.0.0.0` (`netip.IPv4Unspecified()`),
  * IPv6 → `AFI_IP6`, next hop `::` (`netip.IPv6Unspecified()`).
* Builds the NLRI as an `IPAddressPrefix` with the prefix address and length.
* Attaches path attributes:
  * `OriginAttribute{Origin: 0}` (IGP origin),
  * `NextHopAttribute{NextHop: <unspecified>}`.
* Returns a `api.Path` with `Family: {Afi, Safi: SAFI_UNICAST}`.

The **unspecified next hop** is intentional: GoBGP replaces it with each
session's local address when advertising to a peer, so one path object serves
all peers of a family. Dual-stack is supported: a prefix is announced in the
address family of its own address, and a session's local address (from
`LocalAddressFor`) is used as the source.

**Peer configuration** (`newPeer` in `announcer/gobgpv3/driver.go`) builds a
GoBGP `api.Peer` from an `announcer.PeerSpec` with:

* `PeerConf{NeighborAddress, PeerAsn}` — no authentication fields are set.
* `EbgpMultihop{Enabled, MultihopTtl}`.
* `Transport{LocalAddress}` from `PeerSpec.LocalAddress` (already resolved by
  `Announcer.LocalAddressFor`).
* `Timers.Config{ConnectRetry: 5}` — GoBGP's default 120 s retry is too slow
  for a tentative IPv6 bind waiting for duplicate-address detection (DAD).

### 5.1 BGP Behavior (gobgpv4 adapter)

`gobgpv4.NewAdapter(*server.BgpServer)` returns an `announcer.BGPServer` with
the same semantics as v3, over GoBGP v4's native (`apiutil.Path`) API:

* **AddPath** builds a `apiutil.Path` with `Family` set to `bgp.RF_IPv4_UC` or
  `bgp.RF_IPv6_UC` (GoBGP v4 requires an explicit family), a `bgp.NewIPAddrPrefix`
  NLRI, and the attributes `NewPathAttributeOrigin(0)` plus
  `NewPathAttributeNextHop(0.0.0.0)` / `(::)` for the unspecified next hop. It
  returns `resp[0].Error` when the server reports an error for the path.
* **DeletePath** builds a `apiutil.Path` with `Withdrawal: true` and **no**
  next-hop attribute. GoBGP v4 requires `Withdrawal` to be set on a delete
  (otherwise it rejects the path with `nexthop not found`), and a withdrawal
  path must not carry the next-hop attribute.
* **Peer state** (`gobgpv4.NewPeerStateSource(srv, *log.Logger)`) maps v4
  `*api.Peer` → `announcer.PeerState`, **normalizing `AdminState` and `Type`**
  because v4 reserves 0 for `UNSPECIFIED` and numbers `UP=1, DOWN=2, PFX_CT=3`
  for `AdminState` and `INTERNAL=1, EXTERNAL=2` for `Type`, whereas the
  engine-agnostic encoding is 0=up, 1=down, 2=pfx_ct (unknown → 0/up) for
  `AdminState` and 0=internal, 1=external (unknown → 0/internal) for `Type`.
  As in v3, `ListPeers` logs and **skips a single peer that fails to map**
  rather than failing the whole call, so one bad peer does not freeze the
  metrics for the remaining peers.
* **Driver** (`gobgpv4.NewDriver(spec, *log.Logger)`) mirrors the v3 driver:
  `Serve` / `Start` (start global, `WatchEvent` with
  `WatchEventMessageCallbacks{OnPeerUpdate}` + `server.WatchPeer()`, logging on
  `PEER_EVENT_STATE`, then apply peers) / `Stop` / `AddPeer`. It takes the same
  logrus `*log.Logger` as v3 and bridges it onto GoBGP v4's `*slog.Logger`
  (`server.LoggerOption`).

Both engines implement the identical engine-agnostic `announcer.Driver`
and are selected by the config `engine` field; v3 and v4 link into the same
binary (see the coexist test).

#### BFD (GoBGP v4 only)

When `announcer.bfd.enabled` is `true`, the GoBGP v4 driver configures a BFD
session to **each** peer's `remote_address` (`ListBfdPeer` is used to observe
session state). Multihop mode is derived automatically from
`peer.enable_multihop`. **BFD is v4-only**: with `engine: gobgpv3` and
`bfd.enabled: true` config validation fails (fail-closed).

The observed BFD state is surfaced per peer through the `anycastd_gobgp_peer_bfd_*`
metrics (see §7.2), which — in addition to the local session state — expose the
remote session state, failure transitions, transmitted/received packet counters,
the remote RFC 5880 diagnostic code, and the last failure time. All BFD series
are present only when BFD is enabled for the peer.

* **Behavior on BFD-down**: GoBGP performs a hard reset of the peer whose BFD
  session went down. The prefix is simply not delivered to that peer; all other
  peers keep receiving it. anycastd does **not** withdraw the announcement.
* **Peer local address**: a BFD session can only be established when the peer
  has a valid local address at `AddPeer` time, so operators enabling BFD should
  set the peer's `local_address` (IPv4) / `local_address6` (IPv6) explicitly.
* **Units**: config uses milliseconds (`300ms`); GoBGP/the wire use microseconds
  per RFC 5880. Local detection time is roughly `min_rx_interval × multiplier`.
* **Root is not required**: BFD sends to UDP port `3784` by default (for all
  peers; set `announcer.bfd.port: 4784` explicitly for RFC 5883 multihop peers)
  and GoBGP listens on both `3784` and `4784`; both are `> 1024`, and the
  container runs as non-root `USER 65534`.
  BFD must be enabled on **both** sides to come up.

## 6. Checkers

Checkers implement the `Checker` interface:

```go
type Checker interface {
    Kind() string
    Check(ctx context.Context) error
}
```

They are registered into the package-level `registry` (a
`map[string]func(json.RawMessage) (Checker, error)` guarded by an `RWMutex`)
via `checkers.Register` / `checkers.MustRegister` in
each package's `init()`, and constructed at runtime by `checkers.NewCheckerByKind`.
New checkers are wired into the binary by blank-importing their package in
`cmd/anycastd/main.go`.

The seven built-in checkers are:

| Kind               | Purpose                                                                                                                   | Metrics (see §7) |
| ------------------ | ------------------------------------------------------------------------------------------------------------------------- | ---------------- |
| `assigned_address` | Ensures the IPv4 address is assigned, optionally on a named interface (`interface`, `ipv4`)                               | —                |
| `dns_lookup`       | Performs a DNS lookup for `query` against `resolver` (`tries`, `interval`, `timeout`)                                     | —                |
| `http_2xx`         | Performs an HTTP request and expects a 2xx status (`url`, `method`, `headers`, `payload`, `tries`, `interval`, `timeout`) | —                |
| `icmp_ping`        | Pings `static.host` (`tries`, `interval`, `timeout`); fails on packet loss                                                | Yes              |
| `ntpq`             | Checks the local clock offset against a remote NTP server from `src_addr` (`offset_threshold`)                            | Yes              |
| `tftp_rrq`         | Performs a TFTP read request (RRQ) to `url`; optionally validates `expected_sha256`                                       | —                |
| `tls_certificate`  | Validates a TLS certificate (local file or remote host) and exposes expiry via metrics                                    | Yes              |

### `tls_certificate` spec

* `local: {path}` or `remote: {host, insecure}` — at least one is required;
  if both are set, `local` is used and `remote` is ignored.
* `common_name`, `dns_names`, `ip_addresses`, `issuer` — optional expectations
  checked against the server certificate.

### `icmp_ping` spec

* `static: {host}` — the target host.
* `tries`, `interval`, `timeout`.

### `ntpq` spec

* `server` (host or IP), `src_addr` (source IP; family must match an IP-literal
  server).
* `tries`, `offset_threshold`, `interval`, `timeout`.
* A verified offset exceeding the threshold withdraws the route; an unverified
  or missing reply leaves the route announced (only a verified failure
  withdraws).

## 7. Prometheus Metrics

All metrics use the `anycastd` namespace. Core gauges are registered in
`service/metrics.go`; GoBGP peer metrics in `announcer/metrics.go`; checker
metrics in their respective packages. There is no authentication or TLS on the
metrics endpoint.

### 7.1 Core metrics (service)

| Metric                            | Type  | Labels             | Description                                                                            |
| --------------------------------- | ----- | ------------------ | -------------------------------------------------------------------------------------- |
| `anycastd_up`                     | gauge | `version`          | Application liveness status (always `1` while running)                                 |
| `anycastd_service_up`             | gauge | `service`          | Service liveness status based on checks (`1`/`0`)                                      |
| `anycastd_service_announced`      | gauge | `service`          | Effective announce state (`1` iff locally announced AND ≥1 peer ESTABLISHED, else `0`) |
| `anycastd_check_duration_seconds` | gauge | `service`, `check` | Duration of the last check execution in seconds                                        |

### 7.2 GoBGP metrics (announcer)

Registered with namespace `anycastd`, subsystem `gobgp`. All are gauges, with
the exception of the `anycastd_gobgp_fsm_*` histograms described below. Labels:
`peer_count` uses `router_id`; the peer metrics use `router_id, peer`; the
`anycastd_gobgp_fsm_*` histograms carry **no labels**. They are polled every
**1 second** by `announcer.NewMetricsRepository(...).Run`.

| Metric name                                         | Labels            |
| --------------------------------------------------- | ----------------- |
| `anycastd_gobgp_fsm_accept_timing_seconds`          | `(none)`          |
| `anycastd_gobgp_fsm_accept_wait_seconds`            | `(none)`          |
| `anycastd_gobgp_fsm_event_timing_seconds`           | `(none)`          |
| `anycastd_gobgp_fsm_event_wait_seconds`             | `(none)`          |
| `anycastd_gobgp_fsm_message_timing_seconds`         | `(none)`          |
| `anycastd_gobgp_fsm_message_wait_seconds`           | `(none)`          |
| `anycastd_gobgp_fsm_mgmt_op_timing_seconds`         | `(none)`          |
| `anycastd_gobgp_fsm_mgmt_op_wait_seconds`           | `(none)`          |
| `anycastd_gobgp_peer_admin_state`                   | `router_id, peer` |
| `anycastd_gobgp_peer_asn`                           | `router_id, peer` |
| `anycastd_gobgp_peer_bfd_failure_transitions`       | `router_id, peer` |
| `anycastd_gobgp_peer_bfd_last_failure_time_seconds` | `router_id, peer` |
| `anycastd_gobgp_peer_bfd_packets_received`          | `router_id, peer` |
| `anycastd_gobgp_peer_bfd_packets_transmitted`       | `router_id, peer` |
| `anycastd_gobgp_peer_bfd_remote_diagnostic_code`    | `router_id, peer` |
| `anycastd_gobgp_peer_bfd_remote_state`              | `router_id, peer` |
| `anycastd_gobgp_peer_bfd_state`                     | `router_id, peer` |
| `anycastd_gobgp_peer_count`                         | `router_id`       |
| `anycastd_gobgp_peer_flops_count`                   | `router_id, peer` |
| `anycastd_gobgp_peer_local_asn`                     | `router_id, peer` |
| `anycastd_gobgp_peer_out_queue_count`               | `router_id, peer` |
| `anycastd_gobgp_peer_password_set_flag`             | `router_id, peer` |
| `anycastd_gobgp_peer_remove_private_flag`           | `router_id, peer` |
| `anycastd_gobgp_peer_routes_accepted`               | `router_id, peer` |
| `anycastd_gobgp_peer_routes_advertised`             | `router_id, peer` |
| `anycastd_gobgp_peer_routes_received`               | `router_id, peer` |
| `anycastd_gobgp_peer_send_community_flag`           | `router_id, peer` |
| `anycastd_gobgp_peer_session_state`                 | `router_id, peer` |
| `anycastd_gobgp_peer_type`                          | `router_id, peer` |
| `anycastd_gobgp_peer_uptime_seconds`                | `router_id, peer` |
| `anycastd_gobgp_received_messages_keepalive`        | `router_id, peer` |
| `anycastd_gobgp_received_messages_notification`     | `router_id, peer` |
| `anycastd_gobgp_received_messages_open`             | `router_id, peer` |
| `anycastd_gobgp_received_messages_refresh`          | `router_id, peer` |
| `anycastd_gobgp_received_messages_total`            | `router_id, peer` |
| `anycastd_gobgp_received_messages_update`           | `router_id, peer` |
| `anycastd_gobgp_received_messages_withdraw_prefix`  | `router_id, peer` |
| `anycastd_gobgp_received_messages_withdraw_update`  | `router_id, peer` |
| `anycastd_gobgp_sent_messages_keepalive`            | `router_id, peer` |
| `anycastd_gobgp_sent_messages_notification`         | `router_id, peer` |
| `anycastd_gobgp_sent_messages_open`                 | `router_id, peer` |
| `anycastd_gobgp_sent_messages_refresh`              | `router_id, peer` |
| `anycastd_gobgp_sent_messages_total`                | `router_id, peer` |
| `anycastd_gobgp_sent_messages_update`               | `router_id, peer` |
| `anycastd_gobgp_sent_messages_withdraw_prefix`      | `router_id, peer` |
| `anycastd_gobgp_sent_messages_withdraw_update`      | `router_id, peer` |

`peer_password_set_flag` is set from `PeerState.PasswordSet` (mapped from the
GoBGP peer's `AuthPassword`); because anycastd does not configure peer
authentication (see §8), it is normally `0`.

The `peer_routes_{received,accepted,advertised}` counters are **summed across
all address families** for the peer; `peer_uptime_seconds` is the unix time at
which the BGP session with the peer last came up; `peer_asn` / `peer_local_asn`
report the remote and local AS numbers.

The `anycastd_gobgp_peer_bfd_*` series are emitted **only when BFD is enabled**
for a peer (GoBGP v4), matching the semantics of `anycastd_gobgp_peer_bfd_state`
(`1` = up, `0` = down, read via GoBGP `ListBfdPeer`). The BFD state now carries
richer fields per peer:

* `peer_bfd_remote_state` — remote session state (`0` = down, `1` = up);
* `peer_bfd_failure_transitions` — monotonic count of BFD failure transitions
  (snapshot, so no `_total` suffix);
* `peer_bfd_packets_transmitted` / `peer_bfd_packets_received` — monotonic
  packet counter snapshots;
* `peer_bfd_remote_diagnostic_code` — RFC 5880 diagnostic code;
* `peer_bfd_last_failure_time_seconds` — unix time of the last BFD failure.

In addition to the remapped `anycastd_gobgp_*` gauges, the GoBGP FSM-loop
timings are exposed as 8 histograms under the `anycastd` namespace / `gobgp`
subsystem: `anycastd_gobgp_fsm_{mgmt_op,accept,event,message}_{timing_seconds,wait_seconds}`.
The `_timing_seconds` histograms measure how long each FSM operation takes; the
`_wait_seconds` histograms measure the channel-wait delay between an FSM event
and its handling. These are collected by a custom Prometheus collector
(`announcer/gobgpv4/fsm_metrics.go`) wired into the **GoBGP v4** server via
`server.TimingHookOption`, so they reflect real FSM timings rather than staying
at zero, and are provided **only by the `gobgpv4` engine**. GoBGP's native
`bgp_*` and `fsm_loop_*` collectors are intentionally **not** registered — peer
data is remapped into the `anycastd_gobgp_*` series above and FSM timings are
exposed under the `anycastd` namespace.

### 7.3 Checker metrics

**`tls_certificate`:**

| Metric                                    | Type  | Labels          | Description                                                                                                                                               |
| ----------------------------------------- | ----- | --------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `anycastd_certificate_expires_in_seconds` | gauge | `check`, `path` | Seconds since the certificate `NotAfter`: **negative while valid** (minus the remaining time), positive once expired; `path` is empty for `remote` checks |

**`icmp_ping`:**

| Metric                                             | Type    | Labels          | Description                           |
| -------------------------------------------------- | ------- | --------------- | ------------------------------------- |
| `anycastd_check_max_rtt_seconds`                   | gauge   | `check`, `host` | Max RTT of ICMP checks                |
| `anycastd_check_min_rtt_seconds`                   | gauge   | `check`, `host` | Min RTT of ICMP checks                |
| `anycastd_check_avg_rtt_seconds`                   | gauge   | `check`, `host` | Average RTT of ICMP checks            |
| `anycastd_check_std_dev_rtt_seconds`               | gauge   | `check`, `host` | Standard deviation RTT of ICMP checks |
| `anycastd_check_loss_percent`                      | gauge   | `check`, `host` | Percent of packet loss                |
| `anycastd_check_packets_sent_total`                | counter | `check`, `host` | Total packets sent                    |
| `anycastd_check_packets_received_total`            | counter | `check`, `host` | Total packets received                |
| `anycastd_check_packets_received_duplicates_total` | counter | `check`, `host` | Total duplicate packets received      |

**`ntpq`:**

| Metric                                   | Type    | Labels                      | Description                                         |
| ---------------------------------------- | ------- | --------------------------- | --------------------------------------------------- |
| `anycastd_check_last_ntp_offset_seconds` | gauge   | `check`, `host`, `src_addr` | Estimated local clock offset relative to server     |
| `anycastd_check_last_ntp_rtt_seconds`    | gauge   | `check`, `host`, `src_addr` | Estimated round-trip time between client and server |
| `anycastd_check_ntp_packets_sent_total`  | counter | `check`, `host`, `src_addr` | Total NTP packets sent                              |
| `anycastd_check_ntp_unverified_total`    | counter | `check`, `host`, `src_addr` | Total checks that could not verify the clock        |

## 8. Security Model

The security posture is **honest and limited by design**:

* **No peer authentication.** `config.Peer` has no password/MD5/TLS field, and
  `newPeer` (in `announcer/gobgpv3/driver.go`) does not populate
  `PeerConf.Auth`. The
  `anycastd_gobgp_peer_password_set_flag` metric merely _reads_ the flag from
  GoBGP and does not enable anything. BGP sessions are unauthenticated; secure
  the control plane at the network layer (e.g. ACLs / isolated network).
* **BFD is not authenticated either.** Like BGP, BFD sessions carry no
  authentication. BFD uses UDP `3784` (default destination port; `4784` if
  configured for multihop) in both directions plus ephemeral ports
  `49152–65535`. No root is required (ports are `> 1024`, container runs as
  non-root); BFD must be enabled on both sides to come up.
* **TLS exists only as a health check** (`tls_certificate`), not as transport
  security for the daemon's own endpoints. Note that `tls_certificate` accepts
  `remote.insecure: true`, which **disables server-certificate verification**
  for that check — treat it as security-relevant and use it only for
  testing/internal targets.
* **Open metrics endpoint.** The metrics HTTP server is started as an
  `http.Server` with explicit timeouts (`ReadHeaderTimeout: 10s`,
  `ReadTimeout: 10s`, `WriteTimeout: 30s`, `IdleTimeout: 120s`) — **no TLS, no
  authentication**. Bind it to a loopback or protected interface.
* **Configuration contains no secrets.** Only `CONFIG_PATH` and `LOG_LEVEL`
  are read from the environment; the config file holds no credentials.
* **No gRPC server, no incoming BGP listener.** anycastd starts no gRPC
  server (GoBGP is driven in-process) and starts GoBGP with `ListenPort: -1`,
  so it does not listen for incoming BGP connections on TCP/179: sessions are
  outbound-only.
* **Container runs as non-root.** The `Dockerfile` sets `USER 65534:65534`
  (nobody), so the process does not run as root inside the scratch container.
* **CI runs security linters as non-failing steps.** The `verify` / `release`
  workflows run hadolint, markdownlint, golangci-lint, gosec and govulncheck,
  unit tests, and a goreleaser snapshot / Docker build. gosec and govulncheck
  report findings but do not gate the pipeline (no fail-fast on security
  findings).

## 9. Build, Testing and CI/CD

### 9.1 Module and Go version

* Module: `github.com/runityru/anycastd`
* `go 1.27.2`
* Key dependencies:
  * `github.com/osrg/gobgp/v3 v3.37.0`
  * `github.com/osrg/gobgp/v4 v4.12.0`
  * `github.com/prometheus/client_golang v1.25.0`
  * `github.com/sirupsen/logrus v1.10.2`
  * `github.com/kelseyhightower/envconfig v1.4.0`
  * `github.com/go-ozzo/ozzo-validation/v4 v4.5.0`
  * `github.com/stretchr/testify v1.12.1`
  * `github.com/teran/go-time v0.0.2`, `github.com/teran/go-ptr v1.1.0`
  * `gopkg.in/yaml.v3 v3.0.1`, `golang.org/x/sync`, `google.golang.org/protobuf`

### 9.2 Build / test commands

```sh
make build             # GoReleaser build (snapshot by default; SNAPSHOT=false for a release)
make container-image   # multi-arch image from the dist/ binaries (run make build first)
make test              # run all unit tests
make lint              # golangci-lint + gosec + govulncheck + arch checks
```

All common tasks go through the `Makefile` (the single interface, modeled on
mcp-netbox); CI invokes the same Makefile targets.

### 9.3 Release build (.goreleaser.yaml)

* goreleaser config `version: 2`.
* Single build `anycastd` from `./cmd/anycastd`, binary name `anycastd`.
* `CGO_ENABLED=0`.
* Target `linux` for `amd64` and `arm64`.
* `ldflags`: `-s -w -X main.appVersion={{.Version}} -X main.buildTimestamp={{.Date}}`.
* Archive format `binary`; SHA-256 `checksums.txt`.

### 9.4 Container image (Dockerfile)

* Multi-arch build: `amd64` and `arm64`.
* Build stage from `alpine:3.24.1` to fetch `ca-certificates`.
* Final image is `scratch`; only `/etc/ssl/cert.pem`, `/etc/passwd` (the
  `nobody` entry) and the static binary `/anycastd` are copied in. The Go binary
  is not built in the Dockerfile: it copies the `anycastd-linux-${TARGETARCH}`
  binaries produced by `make build` / `make container-image`.
* `ENTRYPOINT ["/anycastd"]`; runs as non-root `USER 65534:65534`.
* Three static OCI labels are set (source, description, licenses).

### 9.5 CI/CD workflows

* **`verify.yml`** (workflow `verify`) — on push to `master` and on pull
  requests: `hadolint`, `markdownlint`, `lint` (`make lint-golangci arch`:
  golangci-lint + go-arch-lint, gating), `security`
  (`make lint-gosec lint-vuln`, `continue-on-error`, so non-gating),
  `unittests` (`make test`) and `build` (`make build`, a GoReleaser snapshot,
  then `make container-image` without push, platforms `amd64` + `arm64`).
  Go `1.27.x`.
* **`master.yml`** — on every push to `master`: builds and **publishes** the
  multi-arch image to GHCR (`ghcr.io/runityru/anycastd`) tagged
  `master-<sha>`, `master-<timestamp>`, and `master-<sha>-<timestamp>`.
* **`release.yml`** — on tags `v*`: the same checks (hadolint, markdownlint,
  lint, non-gating security, unit tests), then (needing all but `security`)
  `make build SNAPSHOT=false` (GoReleaser release) and
  `make container-image push=true`, which **pushes** the multi-arch image to
  GHCR (`ghcr.io/runityru/anycastd`) tagged `latest`, `<version>` (the tag
  without the leading `v`), `<version>-<timestamp>`, `<version>-<sha>` and
  `<version>-<sha>-<timestamp>`.

## 10. Testing Approach

* Unit tests live next to the code (`*_test.go`).
* Interfaces are mocked with **hand-written `testify/mock` mocks** (e.g.
  `checkers/mock.go`, `announcer/mock.go`, `announcer/gobgp_mock.go`) — there is
  **no `mockgen`**.
* The GoBGP adapter is tested against a real in-memory `server.BgpServer` pair
  (`adapter_test.go`), asserting the next hop received by a peer BGP server for
  both IPv4 and IPv6, eBGP and iBGP.
