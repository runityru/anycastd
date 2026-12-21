# anycastd

[![Verify](https://github.com/runityru/anycastd/actions/workflows/verify.yml/badge.svg?branch=master)](https://github.com/runityru/anycastd/actions/workflows/verify.yml)
[![Go Report Card](https://goreportcard.com/badge/github.com/runityru/anycastd)](https://goreportcard.com/report/github.com/runityru/anycastd)
[![Go Reference](https://pkg.go.dev/badge/github.com/runityru/anycastd.svg)](https://pkg.go.dev/github.com/runityru/anycastd)
[![Latest release](https://img.shields.io/github/v/release/runityru/anycastd)](https://github.com/runityru/anycastd/releases/latest)
[![Container image](https://img.shields.io/badge/ghcr.io-runityru%2Fanycastd-blue?logo=docker)](https://github.com/runityru/anycastd/pkgs/container/anycastd)

anycastd is aimed to bring new age approaches to classic applications by allowing
to announce virtual addresses via BGP w/ service-level checks.

Let's imagine you're going to create your own DNS/HTTP/whatever else service
so how to utilize L3 load balancing and remove announce when something goes
wrong on particular node? anycastd is exactly for that! No bunch of dedicated
services and stateful control on BGP routes and no semi-tested Python scripts
anymore!

## How it works

### The idea

Several nodes serve the **same virtual IP** (the *anycast* address, e.g.
`10.0.0.128/32`). Each node runs anycastd next to the real service (DNS, HTTP,
...). anycastd continuously health-checks the local service and:

* **healthy** → the node announces the VIP prefix to its upstream routers via BGP;
* **unhealthy** → the prefix is withdrawn, so routers stop sending traffic to
  this node and ECMP spreads it over the remaining healthy nodes.

No external controller and no shell scripts: the BGP speaker (GoBGP) is
embedded in the daemon, and all checks are written in pure Go.

### Deployment view

```mermaid
flowchart LR
    client([Clients]) -->|"traffic to VIP 10.0.0.128"| r1 & r2

    subgraph network["Network (BGP fabric)"]
        r1["Router 1<br/>AS 65000"]
        r2["Router 2<br/>AS 65000"]
    end

    subgraph nodeA["Node A (healthy)"]
        direction TB
        anycastdA["anycastd<br/>AS 65999<br/>embedded GoBGP"]
        svcA["Local service<br/>(DNS / HTTP / ...)<br/>VIP on dummy0"]
        anycastdA -. "health checks" .-> svcA
    end

    subgraph nodeB["Node B (unhealthy)"]
        direction TB
        anycastdB["anycastd<br/>AS 65999<br/>embedded GoBGP"]
        svcB["Local service<br/>(failing)"]
        anycastdB -. "health checks ✗" .-> svcB
    end

    anycastdA == "eBGP: ANNOUNCE 10.0.0.128/32" ==> r1
    anycastdA == "eBGP: ANNOUNCE 10.0.0.128/32" ==> r2
    anycastdB -. "prefix WITHDRAWN" .-> r1
    anycastdB -. "prefix WITHDRAWN" .-> r2

    r1 -->|"forward to healthy node only"| svcA
    r2 --> svcA

    prom[("Prometheus")] -->|"scrape :9090/metrics"| anycastdA
    prom -->|"scrape :9090/metrics"| anycastdB
```

Network requirements: TCP `179` towards the BGP peers (and UDP `3784`/`4784`
when [BFD](#bfd) is enabled). See the [Quick start](#quick-start) to run it.

### Internal architecture

```mermaid
flowchart TB
    cfg[/"config.yaml<br/>(CONFIG_PATH)"/] --> main

    subgraph anycastd["anycastd process"]
        main["cmd/anycastd<br/>wiring + signals"]

        subgraph svc["service (one per configured service)"]
            loop["check loop<br/>every check_interval"]
            strat["strategy<br/>all / at_least_one /<br/>all_in_group / at_least_n_percentage"]
            hyst["AttemptTracker<br/>announce_threshold /<br/>denounce_threshold"]
            loop --> strat --> hyst
        end

        subgraph chk["checkers (registry)"]
            c1["dns_lookup"]
            c2["http_2xx"]
            c3["tls_certificate"]
            c4["assigned_address"]
            c5["icmp_ping"]
            c6["tftp_rrq"]
            c7["ntpq"]
        end

        ann["announcer<br/>AddPath / DeletePath<br/>per route"]
        drv["BGP driver<br/>gobgpv3 or gobgpv4<br/>(config: engine)"]
        poll["metrics poller<br/>(peer / BFD state)"]
        http["HTTP :9090<br/>/metrics"]

        main --> svc
        main --> drv
        main --> http
        loop -->|"Check(ctx)"| chk
        hyst -->|"Announce / Denounce"| ann
        ann --> drv
        drv --> poll --> http
        svc --> http
        chk --> http
    end

    drv <==>|"BGP (TCP 179)<br/>+ BFD (UDP 3784/4784)"| peers(["BGP peers / routers"])
    chk -->|"probe"| target(["Local service"])
    http --> prom[("Prometheus")]
```

| Package | Role |
| ------- | ---- |
| `cmd/anycastd` | Reads env vars, loads the config, builds and starts everything |
| `config` | YAML/JSON model and validation |
| `checkers` | Checker interface + registry; one subpackage per `kind` |
| `service` | Check loop, strategy, anti-flap hysteresis, core metrics |
| `announcer` | Version-agnostic BGP contracts, route add/withdraw, metrics poller |
| `announcer/gobgpv3`, `announcer/gobgpv4` | The two GoBGP-backed driver implementations |

### Lifecycle of an announcement

```mermaid
sequenceDiagram
    autonumber
    participant S as service loop
    participant C as checkers
    participant T as AttemptTracker
    participant A as announcer
    participant B as GoBGP
    participant R as BGP peers

    loop every check_interval
        S->>C: run every check (timed)
        C-->>S: ok / error per check
        S->>S: strategy → serviceDown?
        Note over S: anycastd_service_up = raw result
        S->>T: serviceDown
        alt N healthy ticks (announce_threshold)
            T-->>S: announce
            S->>A: Announce()
            A->>B: AddPath(prefix) per route
            B->>R: BGP UPDATE (advertise)
        else M failing ticks (denounce_threshold)
            T-->>S: denounce
            S->>A: Denounce()
            A->>B: DeletePath(prefix) per route
            B->>R: BGP UPDATE (withdraw)
        else streak below threshold
            T-->>S: none (no transition)
        end
    end
```

The announced state as seen from the service can be summarised as:

```mermaid
stateDiagram-v2
    [*] --> Withdrawn
    Withdrawn --> Announced: announce_threshold consecutive healthy ticks (immediately on cold start)
    Announced --> Withdrawn: denounce_threshold consecutive failing ticks
    Announced --> Announced: healthy tick or failing streak below threshold
    Withdrawn --> Withdrawn: failing tick or healthy streak below threshold
```

On a cold start a healthy service is announced on its first tick (one
`check_interval` after start) **whatever the `announce_threshold`**: the
threshold only gates re-announcement after a failing tick. On shutdown
(`SIGINT`/`SIGTERM`) or a fatal BGP engine error, anycastd first withdraws all
prefixes (an explicit BGP UPDATE withdrawal), then stops the BGP engine, which
closes the sessions (and BFD on GoBGP v4). Each step is bounded by a 10 s
timeout, so peers drop the routes right away instead of waiting for a session
timeout.

## Quick start

1. Pick the anycast prefix(es) and assign the address locally, typically on a
   dummy interface so the service can bind to it:

   ```sh
   ip link add dummy0 type dummy && ip link set dummy0 up
   ip addr add 10.0.0.128/32 dev dummy0
   ```

2. Write a minimal `config.yaml` (full reference [below](#configuration-file)):

   ```yaml
   announcer:
     engine: gobgpv4
     router_id: 10.3.3.3
     local_address: 10.0.0.1
     local_asn: 65999
     routes:
       - 10.0.0.128/32
     peers:
       - name: router_1
         remote_address: 10.0.0.252
         remote_asn: 65000
   services:
     - name: http
       check_interval: 10s
       checks:
         - kind: http_2xx
           spec:
             url: http://10.0.0.128:8080/healthz
             tries: 3
             interval: 100ms
             timeout: 2s
   metrics:
     enabled: true
     address: 127.0.0.1:9090
   ```

   The example uses a single HTTP check, but a service can combine several
   checks to decide whether the node should attract traffic. Pure Go, no shell
   commands; details in [Available checks](#available-checks):

   | You want to verify... | Use |
   | --------------------- | --- |
   | The application answers (web/API) | [`http_2xx`](#http_2xx) |
   | A DNS server resolves names | [`dns_lookup`](#dns_lookup) |
   | A PXE/TFTP server serves a file (optionally with a given SHA-256) | [`tftp_rrq`](#tftp_rrq) |
   | The anycast VIP is really configured on the host/interface | [`assigned_address`](#assigned_address) |
   | A TLS certificate is valid and not about to expire | [`tls_certificate`](#tls_certificate) |
   | The clock is in sync with an NTP server | [`ntpq`](#ntpq) |
   | A gateway or dependency is reachable | [`icmp_ping`](#icmp_ping) |

   Combine several checks per service and choose how their results are merged
   with a [strategy](#strategies) (e.g. withdraw if *any* check fails, or only
   if *all* do).

   **Optional: faster failover with BFD.** If the node or its link dies, the
   routers only notice after the BGP hold timer expires (often tens of seconds).
   Enabling [BFD](#bfd) lets them detect it in about a second:

   ```yaml
   announcer:
     engine: gobgpv4          # BFD is GoBGP v4 only
     local_address: 10.0.0.1  # required for the BFD session to come up
     bfd:
       enabled: true
       min_tx_interval: 300ms
       min_rx_interval: 300ms
       multiplier: 3          # detection in ~900ms
   ```

   BFD must also be enabled on the router side, and UDP `3784` (`4784` for
   multihop) must be reachable. It is **unauthenticated**, like BGP here. BFD
   protects against node/link failure; service failures are still handled by
   the checks above.

3. Get the binary or the image. Pick one:

   * **Container image**, published to the GitHub Container Registry
     ([`ghcr.io/runityru/anycastd`](https://github.com/runityru/anycastd/pkgs/container/anycastd)):

     ```sh
     docker pull ghcr.io/runityru/anycastd:latest
     ```

   * **Pre-built binary** of the
     [latest release](https://github.com/runityru/anycastd/releases/latest)
     (Linux `amd64` / `arm64`, statically linked). Download the binary matching
     your architecture from the release assets, make it executable and check it
     against the published
     [`checksums.txt`](https://github.com/runityru/anycastd/releases/latest/download/checksums.txt)
     (SHA-256):

     ```sh
     sha256sum --ignore-missing -c checksums.txt
     chmod +x anycastd*
     ```

   * **Build from source** (Go `1.27.2`, see `go.mod`):

     ```sh
     go build -o anycastd ./cmd/anycastd
     ```

   * **Same build as the release** (needs [GoReleaser](https://goreleaser.com);
     builds into `dist/` with the version and timestamp embedded):

     ```sh
     make build                # snapshot build, binaries in dist/
     make container-image      # multi-arch (amd64+arm64) image, needs docker buildx
     make test                 # unit tests; `make lint` for the static analysis
     ```

     `make container-image` reuses the binaries produced by `make build`, so
     run `make build` first. `IMAGE`, `TAGS` and `PLATFORMS` can be overridden,
     and `make container-image push=true` pushes the image.

4. Run it. anycastd is a compact daemon: run the Go binary under systemd, or
   use the container image (docker/podman/...), published alongside the
   binaries:

   ```sh
   CONFIG_PATH=./config.yaml LOG_LEVEL=INFO ./anycastd
   # or
   docker run --network host -v $PWD/config.yaml:/config.yaml ghcr.io/runityru/anycastd
   ```

5. Verify: the Prometheus endpoint lets SREs see why a route was withdrawn
   (see [Metrics](#metrics)):
   `curl -s 127.0.0.1:9090/metrics | grep anycastd_service_` — then
   check on the router that the peer is `Established` and receives the prefix.
   Stop the local service and watch the prefix being withdrawn after
   `denounce_threshold × check_interval`.

> The router side must accept the BGP session and ECMP the prefix across the
> nodes; anycastd only controls the announce/withdraw side.

## Configuration

anycastd aims to follow [12factor](https://12factor.net) principles however
it's not always possible to encode complex data structures into environment
variables. So configuration is split in two:

* a **configuration file** (YAML or JSON) describing *what* to announce, *where*
  and *which checks* to run;
* two **environment variables** for the process itself.

| Section | What it configures |
| ------- | ------------------ |
| [Environment](#environment) | Config file path and log level |
| [Configuration file](#configuration-file) | File format and a complete example |
| [announcer](#announcer) | BGP engine, identity, announced routes |
| [peers](#peers) | Upstream routers to peer with |
| [BFD](#bfd) | Fast failure detection towards peers (GoBGP v4) |
| [services](#services) | Health-check loops, strategies, anti-flap thresholds |
| [Available checks](#available-checks) | The health checks (`kind` + `spec`) usable in a service |
| [Hysteresis](#hysteresis-anti-flap) | Delay announce/withdraw to avoid flapping |
| [metrics](#metrics-endpoint) | Prometheus endpoint |
| [GoBGP engine & security](#gobgp-engine--security-notice) | v3 vs v4, known CVE |

### Environment

| Variable | Default | Description |
| -------- | ------- | ----------- |
| `CONFIG_PATH` | `/config.yaml` | Path to the configuration file (`.yaml`, `.yml` or `.json`) |
| `LOG_LEVEL` | `WARN` | Logging verbosity: `TRACE`, `DEBUG`, `INFO`, `WARN` (`WARNING` also accepted), `ERROR`, `FATAL`, `PANIC` |

There are no command-line flags.

Example:

```sh
CONFIG_PATH=/etc/anycastd/config.yaml LOG_LEVEL=INFO anycastd
```

### Configuration file

Configuration file contains service configuration, i.e. how to announce,
where to announce, checks to perform before announce. JSON and YAML formats
for the same data structure are supported. Example:

```yaml
---
announcer:
  engine: gobgpv4 # BGP engine: "gobgpv3" or "gobgpv4" (bfd below requires gobgpv4)
  router_id: 10.3.3.3
  local_address: 10.0.0.1
  local_address6: 2001:db8::1
  local_asn: 65999
  routes:
    - 10.0.0.128/32
    - 2001:db8:1::/48
  bfd: # BFD to each peer (GoBGP v4 only). Intervals are in milliseconds (ms).
    enabled: true
    port: 3784 # default 3784 for all peers; set 4784 explicitly for multihop
    min_tx_interval: 300ms # default GoBGP 1s; floor 50ms
    min_rx_interval: 300ms # default GoBGP 1s; floor 50ms
    multiplier: 3 # default 3; range 1..255
  peers:
    - name: some_router_1
      remote_address: 10.0.0.252
      remote_asn: 65000
    - name: some_router_2
      remote_address: 10.0.0.253
      remote_asn: 65000
      enable_multihop: true
      multihop_ttl: 3
    - name: some_router_3
      remote_address: 2001:db8::252
      remote_asn: 65000
services:
  - name: http
    check_interval: 10s
    announce_threshold: 1 # optional, default 1 (announce after N consecutive healthy ticks)
    denounce_threshold: 1 # optional, default 1 (denounce after M consecutive failing ticks)
    checks:
      - kind: dns_lookup
        spec:
          query: google.com
          resolver: 127.0.0.1:53
          tries: 3
          interval: 100ms
          timeout: 3s
      - kind: http_2xx
        spec:
          url: http://127.0.0.1:8080/test-path
          method: GET
          headers:
            Host: example.com
          payload: ping
          tries: 3
          interval: 100ms
          timeout: 2s
      - kind: tls_certificate
        spec:
          local:
            path: /etc/ssl/pki/cert.pem
          common_name: Test certificate
          dns_names:
            - site.example.org
          ip_addresses:
            - 127.0.0.1
          issuer: Test Issuer
      - kind: assigned_address
        spec:
          interface: dummy0
          ipv4: 33.22.11.0
      - kind: icmp_ping
        spec:
          static:
            host: google.com
          tries: 3
          interval: 100ms
          timeout: 5s
      - kind: tftp_rrq
        spec:
          url: tftp://127.0.0.1:69/lpxelinux.0
          tries: 3
          interval: 100ms
          timeout: 5s
      - kind: ntpq
        spec:
          server: 0.ru.pool.ntp.org
          src_addr: 192.168.0.1
          tries: 3
          offset_threshold: 125ms
          interval: 100ms
          timeout: 5s
metrics:
  enabled: true
  address: 127.0.0.1:9090
```

### announcer

Identity of this node in BGP and the prefixes it announces.

| Field | Required | Description |
| ----- | -------- | ----------- |
| `engine` | yes | BGP engine: `gobgpv3` or `gobgpv4` (no default; any other value is a config error). See [engine & security](#gobgp-engine--security-notice) |
| `router_id` | yes | BGP router ID (IPv4 format) |
| `local_asn` | yes | Local AS number |
| `local_address` | no | Local IPv4 address used for BGP sessions |
| `local_address6` | no | Local IPv6 address used for BGP sessions |
| `routes` | yes | CIDR prefixes announced while services are healthy |
| `peers` | yes | At least one [peer](#peers) |
| `bfd` | no | [BFD](#bfd) settings (GoBGP v4 only) |

Rules worth knowing:

* An IPv4 route needs at least one IPv4 peer; an IPv6 route needs an IPv6 peer.
* `local_address` / `local_address6` must be a plain session address: no IPv6
  link-local, no zone, no IPv4-mapped IPv6 address.
* When unset (or unspecified), GoBGP picks the source address from the kernel
  routing table. Set it explicitly for multihop peers and when using BFD.
* All services share the same `routes`: a prefix is announced when a service
  declares itself healthy and withdrawn when it does not.

Example:

```yaml
announcer:
  engine: gobgpv4
  router_id: 10.3.3.3
  local_asn: 65999
  local_address: 10.0.0.1
  local_address6: 2001:db8::1
  routes:
    - 10.0.0.128/32
    - 2001:db8:1::/48
  peers: [...]   # see below
```

### peers

| Field | Required | Description |
| ----- | -------- | ----------- |
| `name` | yes | Peer name (for logs and metrics) |
| `remote_address` | yes | Peer IP, IPv4 or IPv6 (same restrictions as local addresses, and not unspecified) |
| `remote_asn` | yes | Remote AS number |
| `enable_multihop` | no | Enable eBGP multihop |
| `multihop_ttl` | with multihop | TTL, `>= 1` when `enable_multihop` is true |

An IPv6 `remote_address` selects `local_address6`, an IPv4 one `local_address`.
A multihop peer requires the matching local address.

```yaml
peers:
  - name: tor_1                 # directly connected router
    remote_address: 10.0.0.252
    remote_asn: 65000
  - name: core_1                # router several hops away
    remote_address: 10.9.0.1
    remote_asn: 65000
    enable_multihop: true
    multihop_ttl: 3
  - name: tor_1_v6              # IPv6 session
    remote_address: 2001:db8::252
    remote_asn: 65000
```

### BFD

`announcer.bfd` enables Bidirectional Forwarding Detection (BFD) for fast
failure detection towards each BGP peer. BFD is **GoBGP v4 only**: enabling it
with `engine: gobgpv3` is a config error (fail-closed). A BFD session is
established to each peer's `remote_address`; for multihop peers (derived
automatically from `peer.enable_multihop`) BFD runs in multihop mode.

| Field              | Type       | Default            | Notes                                                                                                                                    |
| ------------------ | ---------- | ------------------ | ---------------------------------------------------------------------------------------------------------------------------------------- |
| `enabled`          | `bool`     | `false`            | Master switch for BFD                                                                                                                    |
| `port`             | `uint16`   | `3784`             | Destination UDP port sent to the peer; default `3784` for **all** peers; set `4784` explicitly for multihop (RFC 5883); range `1..65535` |
| `min_tx_interval`  | `duration` | GoBGP `1s`         | Minimum transmit interval. Config is in **milliseconds** (e.g. `300ms`); floor `50ms`                                                    |
| `min_rx_interval`  | `duration` | GoBGP `1s`         | Minimum receive interval. Config is in **milliseconds** (e.g. `300ms`); floor `50ms`                                                     |
| `multiplier`       | `uint32`   | `3`                | Detection multiplier; range `1..255` (max `255`)                                                                                         |

Multihop is **not** configured inside `bfd` — it is derived from the peer's
`enable_multihop` automatically.

Example:

```yaml
announcer:
  engine: gobgpv4        # BFD requires GoBGP v4
  local_address: 10.0.0.1  # recommended with BFD
  bfd:
    enabled: true
    min_tx_interval: 300ms
    min_rx_interval: 300ms
    multiplier: 3        # ~900ms detection time
  peers:
    - name: tor_1
      remote_address: 10.0.0.252
      remote_asn: 65000
```

**`port` semantics**: `announcer.bfd.port` is the **destination** port that
anycastd sends BFD packets **to the peer**. The default is **`3784` for all
peers, including multihop** — GoBGP v4 does not switch the destination port
based on `enable_multihop`. For a multihop peer talking to an
RFC 5883-compatible router that listens on `4784`, you must set
`port: 4784` explicitly; do not rely on a default. The GoBGP receiving socket
listens on **both `3784` and `4784`**, so inbound packets are accepted on
either. The setting is **global for all peers** — a different port cannot be
used for single-hop and multihop peers at the same time.

**Peer local address**: a BFD session can only be established when the peer has
a valid local address at `AddPeer` time. Operators enabling BFD should therefore
set the peer's `local_address` (IPv4) / `local_address6` (IPv6) explicitly.

**Units**: configuration values are durations expressed in milliseconds (e.g.
`300ms`); on the wire and in the GoBGP API BFD uses **microseconds**
(RFC 5880). The local detection time is roughly `min_rx_interval × multiplier`
(300ms × 3 ≈ 900ms failover); the exact value negotiated with the peer also
depends on the peer's own timers (RFC 5880).

**Behavior on BFD-down**: GoBGP performs a hard reset of the peer whose BFD
session went down. The prefix is simply not delivered to that peer; all other
peers keep receiving it. anycastd does **not** withdraw the announcement.

**Environment requirements**: BFD needs UDP `3784` (single-hop) / `4784`
(multihop) in both directions plus ephemeral ports `49152–65535`. **No root is
required** (ports are > 1024 and the container runs as `USER 65534`). BFD must
be enabled on **both** sides to come up. Like BGP, BFD is **not
authenticated**.

### services

Each entry is an independent check loop. At every `check_interval` the checks
run, a [strategy](#strategies) decides whether the service is healthy, and the
[hysteresis](#hysteresis-anti-flap) thresholds decide when to announce or
withdraw.

| Field | Required | Default | Description |
| ----- | -------- | ------- | ----------- |
| `name` | yes | - | Service name, used as the `service` metric label |
| `check_interval` | yes | - | Time between two rounds of checks |
| `checks` | yes | - | List of `{kind, spec, group?}`, see [Available checks](#available-checks) |
| `strategy` | no | `at_least_one` | How check results are combined |
| `strategy_options` | only for `at_least_n_percentage` | - | Strategy parameters (e.g. `{"n": 0.5}`); ignored by the other strategies |
| `announce_threshold` | no | `1` | Consecutive healthy ticks before announcing |
| `denounce_threshold` | no | `1` | Consecutive failing ticks before withdrawing |

Example:

```yaml
services:
  - name: dns
    check_interval: 10s
    strategy: all_in_group     # optional
    announce_threshold: 3      # optional
    denounce_threshold: 2      # optional
    checks:
      - kind: dns_lookup
        group: resolver
        spec: { query: example.com, resolver: 127.0.0.1:53, tries: 3, interval: 100ms, timeout: 3s }
      - kind: assigned_address
        group: vip
        spec: { interface: dummy0, ipv4: 10.0.0.128 }
```

#### Strategies

A strategy turns the list of individual check results into a single
"service is down" decision (implemented in `service/strategy.go`):

| Strategy | Service is considered **down** when... |
| -------- | -------------------------------------- |
| `at_least_one` (default) | **any** check failed |
| `all` | **every** check failed |
| `all_in_group` | every check of **any** group failed (checks are grouped by their `group` field; checks without `group` form one group) |
| `at_least_n_percentage` | the ratio of failed checks exceeds `n` (from `strategy_options`: `{"n": <float>}`) |

Example (down when more than half of the checks fail):

```yaml
services:
  - name: web
    check_interval: 10s
    strategy: at_least_n_percentage
    strategy_options: { n: 0.5 }
    checks: [...]
```

### Available checks

Check (implemented via Checker interface) is core concept in anycastd, allows
writing well-tested piece of code to enable or disable announce. In anycastd
most of checks could be written without any shell invocations i.e. in pure Go
which is a preferable way. That's why there's no exec command check ;)

For now the following checks are available:

| Kind | Purpose | Metrics |
| ---- | ------- | ------- |
| [`assigned_address`](#assigned_address) | Ensures the IPv4 address is assigned on this host (optionally on a given interface) | common only: [`anycastd_check_duration_seconds`](#checks) |
| [`dns_lookup`](#dns_lookup) | Performs a DNS lookup against a resolver | common only: [`anycastd_check_duration_seconds`](#checks) |
| [`http_2xx`](#http_2xx) | Performs an HTTP request and expects a 2xx code | common only: [`anycastd_check_duration_seconds`](#checks) |
| [`icmp_ping`](#icmp_ping) | Pings a host | common: [`anycastd_check_duration_seconds`](#checks); specific: [RTT, loss, packet counters](#icmp_ping-check) |
| [`ntpq`](#ntpq) | Checks the local clock offset against a remote NTP server | common: [`anycastd_check_duration_seconds`](#checks); specific: [clock offset, NTP RTT](#ntpq-check) |
| [`tftp_rrq`](#tftp_rrq) | Performs a TFTP read request (optionally verifying a SHA-256) | common only: [`anycastd_check_duration_seconds`](#checks) |
| [`tls_certificate`](#tls_certificate) | Validates a TLS certificate and exposes its expiry | common: [`anycastd_check_duration_seconds`](#checks); specific: [time before expiry](#tls_certificate-check) |

#### About the Metrics column

* **Common metric (all checks).** Every check, whatever its kind, is timed by
  the service loop and reported in
  [`anycastd_check_duration_seconds{service,check}`](#checks). It tells you how
  long a check takes (a slow check is often the first sign of trouble), but not
  by itself whether it passed: the overall result is
  [`anycastd_service_up`](#service), and the failing check is logged at
  `WARN` (the default log level). The `check` label is the check **kind**, so
  two checks of the same kind in one service share a series.
* **Specific metrics (`icmp_ping`, `ntpq`, `tls_certificate`).** These three
  checks measure a **continuous value** that is worth graphing and alerting on
  *before* it makes the check fail, so they export it on top of the pass/fail
  result:
  * `icmp_ping`: round-trip time, packet loss and packet counters, to spot a
    degrading link before packets are lost for good;
  * `ntpq`: clock offset and NTP round-trip time, to see the drift growing
    towards `offset_threshold`;
  * `tls_certificate`: time left before expiry, to renew the certificate well
    before the check starts failing.
* **Checks without specific metrics** (`assigned_address`, `dns_lookup`,
  `http_2xx`, `tftp_rrq`) are essentially pass/fail probes: there is no
  natural value to expose beyond their duration.

Every check is configured as an entry of a service's `checks` list:

```yaml
checks:
  - kind: <kind>   # one of the kinds above
    group: web     # optional, only used by the all_in_group strategy
    spec: { ... }  # checker-specific, documented below
```

Most checks that take `tries`, `interval` and `timeout` (all required) retry
the probe up to `tries` times, waiting `interval` between attempts, and fail
only if no attempt succeeds. `icmp_ping` is the exception: it sends `tries`
pings and fails if **any** of them is lost. `interval` and `timeout` are Go
durations (`100ms`, `3s`, ...).

#### assigned_address

Succeeds when the IPv4 address is assigned on the host. Useful to make sure the
anycast VIP is actually configured (e.g. on `dummy0`) before announcing it.

| Field | Required | Description |
| ----- | -------- | ----------- |
| `ipv4` | yes | IPv4 address that must be assigned locally |
| `interface` | no | If set, the address must be assigned on this interface |

```yaml
- kind: assigned_address
  spec:
    interface: dummy0
    ipv4: 10.0.0.128
```

#### dns_lookup

Resolves `query` through a specific resolver, e.g. a local DNS server being
protected by the anycast address.

| Field | Required | Description |
| ----- | -------- | ----------- |
| `query` | yes | DNS name to resolve |
| `resolver` | yes | Resolver as `host:port` |
| `tries`, `interval`, `timeout` | yes | Retry parameters |

```yaml
- kind: dns_lookup
  spec:
    query: example.com
    resolver: 127.0.0.1:53
    tries: 3
    interval: 100ms
    timeout: 3s
```

#### http_2xx

Sends an HTTP request and expects a `2xx` response.

| Field | Required | Description |
| ----- | -------- | ----------- |
| `url` | yes | Target URL |
| `method` | yes | HTTP method (`GET`, `POST`, ...) |
| `headers` | no | Map of extra request headers (use `Host` to set the virtual host) |
| `payload` | no | Request body |
| `tries`, `interval`, `timeout` | yes | Retry parameters |

```yaml
- kind: http_2xx
  spec:
    url: http://127.0.0.1:8080/healthz
    method: GET
    headers:
      Host: example.com
    tries: 3
    interval: 100ms
    timeout: 2s
```

#### icmp_ping

Sends `tries` ICMP echo requests, `interval` apart, and fails if any packet is
lost (unlike the other checks, it does not retry until one attempt succeeds).
Exposes RTT/loss metrics, see
[icmp_ping metrics](#icmp_ping-check).

| Field | Required | Description |
| ----- | -------- | ----------- |
| `static.host` | yes | Host name or IP to ping |
| `tries` | yes | Number of pings sent |
| `interval` | yes | Delay between two pings |
| `timeout` | yes | Overall timeout of the ping run |

```yaml
- kind: icmp_ping
  spec:
    static:
      host: 10.0.0.252
    tries: 3
    interval: 100ms
    timeout: 5s
```

#### ntpq

Compares the local clock with a remote NTP server, sending from `src_addr`.
A verified offset above `offset_threshold` fails the check; an unverified or
missing reply does **not** (only a verified failure withdraws the route): it
stops the retries, logs a warning and increments
`anycastd_check_ntp_unverified_total`. This is why `ntpq` does not follow the
generic "retry until success" rule.
Exposes offset/RTT metrics, see [ntpq metrics](#ntpq-check).

| Field | Required | Description |
| ----- | -------- | ----------- |
| `server` | yes | NTP server host or IP |
| `src_addr` | yes | Source IP (its family must match an IP-literal `server`) |
| `offset_threshold` | yes | Maximum accepted clock offset |
| `tries`, `interval`, `timeout` | yes | Retry parameters |

```yaml
- kind: ntpq
  spec:
    server: 0.pool.ntp.org
    src_addr: 192.168.0.1
    tries: 3
    offset_threshold: 125ms
    interval: 100ms
    timeout: 5s
```

#### tftp_rrq

Performs a TFTP read request (RRQ), e.g. for a PXE boot server.

| Field | Required | Description |
| ----- | -------- | ----------- |
| `url` | yes | `tftp://host:port/file` to fetch |
| `expected_sha256` | no | 64-character **lowercase** hex digest the downloaded file must match |
| `tries`, `interval`, `timeout` | yes | Retry parameters |

```yaml
- kind: tftp_rrq
  spec:
    url: tftp://127.0.0.1:69/lpxelinux.0
    tries: 3
    interval: 100ms
    timeout: 5s
```

#### tls_certificate

Validates a TLS certificate and exposes its remaining validity, see
[tls_certificate metrics](#tls_certificate-check).

| Field | Required | Description |
| ----- | -------- | ----------- |
| `local.path` | `local` or `remote` (at least one; if both are set, `local` is used and `remote` ignored) | Path to a certificate file on disk |
| `remote.host` | see above | `host:port` of a TLS server to inspect |
| `remote.insecure` | no | Skip TLS verification of the remote server (anycastd still checks the expiry) |
| `common_name` | no | Expected subject common name (CN) |
| `dns_names` | no | DNS names the certificate must contain (exact match, no wildcard expansion) |
| `ip_addresses` | no | IP addresses the certificate must contain (compared in canonical text form) |
| `issuer` | no | Expected issuer common name (CN). An expired certificate always fails the check |

```yaml
- kind: tls_certificate
  spec:
    local:
      path: /etc/ssl/pki/cert.pem
    dns_names:
      - site.example.org
```

### Hysteresis (anti-flap)

By default anycastd announces/withdraws a prefix immediately whenever the
service health flips. For a briefly wavering check this causes BGP route
flapping (repeated UPDATEs, and on the wire a route that flickers). Per-service
`announce_threshold` / `denounce_threshold` implement **anti-flap hysteresis**:

* the service is announced only after `announce_threshold` **consecutive**
  healthy ticks (except on a cold start, where a healthy service is announced
  on its first tick), and withdrawn only after `denounce_threshold`
  **consecutive** failing ticks;
* a streak resets when the sign flips (one healthy tick cancels the failing
  streak and vice versa);
* both default to `1` (immediate, the legacy behaviour); a zero value in the
  config is treated as the default.

Example (withdraw after 2 failing ticks, re-announce after 5 healthy ticks):

```yaml
services:
  - name: http
    check_interval: 5s
    announce_threshold: 5   # recovery: 5 x 5s = 25s
    denounce_threshold: 2   # outage:   2 x 5s = 10s
    checks: [...]
```

The thresholds are independent — any positive values are allowed. Setting
`denounce_threshold` smaller than `announce_threshold` yields a fast-withdraw
(fail-closed) configuration: a failing service is withdrawn quicker than a
recovering one is re-announced.

**Note on failover latency:** the time to withdraw after a real outage is
`denounce_threshold × check_interval`, and to re-announce after recovery is
`announce_threshold × check_interval`. A large `denounce_threshold` delays
withdrawal, so traffic keeps flowing to a dead node until the window elapses —
set it consciously. `anycastd_service_up` always reflects the **raw** health
every tick (unaffected by thresholds) and may diverge from the actual
announced state while a streak is below its threshold.

### metrics endpoint

| Field | Required | Description |
| ----- | -------- | ----------- |
| `enabled` | yes | Start the Prometheus HTTP server and the GoBGP metrics poller. Must currently be `true`: `false` (or omitting it) fails config validation |
| `address` | yes | `host:port` to listen on; metrics are served on `/metrics`. Required even if `enabled` were `false` |

Example:

```yaml
metrics:
  enabled: true
  address: 127.0.0.1:9090
```

The endpoint has **no TLS and no authentication**: bind it to a loopback or
management address. See [Metrics](#metrics) for the exposed series.

### GoBGP engine & security notice

anycastd can run on **GoBGP v3** (`engine: gobgpv3`) or **GoBGP v4**
(`engine: gobgpv4`), selected in the config:

```yaml
announcer:
  engine: gobgpv4   # recommended; "gobgpv3" is affected by CVE-2026-30405
```

Operators should be aware of the following security considerations:

* **GoBGP v4** (pinned `v4.12.0`) is **not** affected by
  [CVE-2026-30405](https://github.com/osrg/gobgp/security/advisories/GHSA-4p9m-8gc4-rw2h)
  / [GO-2026-4736](https://vuln.go.dev/). The fix landed in v4.4.0
  (commits `f12b8fb`, `583080a`) and is present in the pinned version.
* **GoBGP v3** (pinned `v3.37.0`) **is affected** by CVE-2026-30405 and has
  **no fixed version** — the fix was **not** backported to the v3 line. The
  vulnerability is a remote, unauthenticated denial of service: a
  malformed BGP `UPDATE` carrying a `NEXT_HOP` attribute shorter than 4 bytes
  (with a session configured to treat errors as withdrawals) can panic the
  `fsmHandler.recvMessageloop` and crash the daemon. anycastd is a BGP
  speaker and accepts `UPDATE`s from its configured peers, so a malicious or
  compromised peer could take the process down.

**Recommendations:**

* Prefer `engine: gobgpv4`. It is not only free of this CVE but also the only
  engine that supports BFD (see above). Migrate any `gobgpv3` deployments to
  `gobgpv4`.
* If `gobgpv3` must be used, narrow the attack surface: restrict BGP peering
  (TCP 179) to trusted peer addresses only (host ACL/firewall, network
  policies) and run the daemon under a supervisor that restarts it on crash.
* Note: `govulncheck` may report `Fixed in: N/A` for **both** engines. This is
  an artifact of the Go vulnerability database entry `GO-2026-4736` (affected
  range declared with no `fixed` event) and does **not** mean the v4 fix is
  missing — the v4.12.0 source contains both patches.

## Metrics

anycastd exposes a Prometheus endpoint (`metrics.address`, path `/metrics`) so
that SREs can see *why* a route was announced or withdrawn. All metrics use the
`anycastd_` prefix.

| Section | Question it answers |
| ------- | ------------------- |
| [Application](#application) | Is the daemon alive? |
| [Service](#service) | Is my service healthy, and is its prefix really announced? |
| [Checks](#checks) | Which check fails, and how long does it take? |
| [Checker-specific metrics](#checker-specific-metrics) | Extra details from `tls_certificate`, `icmp_ping`, `ntpq` |
| [GoBGP](#gobgp) | State of BGP/BFD sessions and exchanged routes |

**Debugging a withdrawn prefix:** check `anycastd_service_up` (raw health) and
`anycastd_service_announced` (effective state), then
`anycastd_check_duration_seconds` to spot slow/failing checks, then
`anycastd_gobgp_peer_session_state` to verify that sessions are `6` (established).

Example alert rules:

```yaml
- alert: AnycastServiceDown
  expr: anycastd_service_up == 0
  for: 1m
- alert: AnycastNotAnnounced
  expr: anycastd_service_announced == 0
  for: 2m
- alert: AnycastBgpSessionDown
  expr: anycastd_gobgp_peer_session_state != 6
  for: 1m
```

### Application

| Metric name | Labels  | Type  | Description                                    |
| ----------- | ------- | ----- | ---------------------------------------------- |
| anycastd_up | version | gauge | Application liveness status (must always be 1) |

### Service

Service could provide their metrics in order to aggregate current statuses.

| Metric name                | Labels  | Type  | Description                                                                            |
| -------------------------- | ------- | ----- | -------------------------------------------------------------------------------------- |
| anycastd_service_up        | service | gauge | Service liveness status based on checks                                                |
| anycastd_service_announced | service | gauge | Effective announce state (`1` iff locally announced AND ≥1 peer ESTABLISHED, else `0`) |

### Checks

Check running engine provides the following metrics.

| Metric name                     | Labels         | Type  | Description                            |
| ------------------------------- | -------------- | ----- | -------------------------------------- |
| anycastd_check_duration_seconds | service, check | gauge | Duration of check execution in seconds |

### Checker-specific metrics

Some checkers provide their own metrics in addition to the common check metrics:

#### tls_certificate check

| Metric name                             | Labels      | Type  | Description                                                                                                                                               |
| --------------------------------------- | ----------- | ----- | --------------------------------------------------------------------------------------------------------------------------------------------------------- |
| anycastd_certificate_expires_in_seconds | check, path | gauge | Seconds since the certificate `NotAfter`: **negative while valid** (minus the remaining time), positive once expired. `path` is empty for `remote` checks |

#### icmp_ping check

| Metric name                                      | Labels      | Type    | Description                                |
| ------------------------------------------------ | ----------- | ------- | ------------------------------------------ |
| anycastd_check_avg_rtt_seconds                   | check, host | gauge   | Avg RTT of ICMP checks                     |
| anycastd_check_loss_percent                      | check, host | gauge   | Percent of packet loss                     |
| anycastd_check_max_rtt_seconds                   | check, host | gauge   | Max RTT of ICMP checks                     |
| anycastd_check_min_rtt_seconds                   | check, host | gauge   | Min RTT of ICMP checks                     |
| anycastd_check_packets_received_duplicates_total | check, host | counter | Total amount of duplicate packets received |
| anycastd_check_packets_received_total            | check, host | counter | Total amount of packets received           |
| anycastd_check_packets_sent_total                | check, host | counter | Total amount of packets sent               |
| anycastd_check_std_dev_rtt_seconds               | check, host | gauge   | Standard deviation RTT of ICMP checks      |

#### ntpq check

| Metric name                            | Labels                | Type    | Description                                                                   |
| -------------------------------------- | --------------------- | ------- | ----------------------------------------------------------------------------- |
| anycastd_check_last_ntp_offset_seconds | check, host, src_addr | gauge   | The estimated offset of the local system clock relative to the server's clock |
| anycastd_check_last_ntp_rtt_seconds    | check, host, src_addr | gauge   | An estimate of the round-trip-time delay between the client and the server    |
| anycastd_check_ntp_packets_sent_total  | check, host, src_addr | counter | Total amount of ntp packets sent                                              |
| anycastd_check_ntp_unverified_total    | check, host, src_addr | counter | Total amount of checks that could not verify the local clock                  |

### GoBGP

GoBGP provides details about peers, sessions and announced routes. Peer data is
polled from the BGP engine (every second) and remapped into the
`anycastd_gobgp_*` series. Most series carry the `router_id` and `peer` labels.

| Group | What it tells you |
| ----- | ----------------- |
| [Peers & sessions](#peers--sessions) | Is the BGP session up? Since when? Is it flapping? |
| [Routes](#routes) | How many routes are exchanged with each peer |
| [BFD](#bfd-metrics) | State and statistics of BFD sessions (GoBGP v4, BFD enabled) |
| [Messages](#bgp-messages) | BGP message counters sent to / received from each peer |
| [FSM timings](#fsm-timings) | Internal GoBGP v4 event-loop latencies |

#### Peers & sessions

| Metric name | Labels | Type | Description |
| ----------- | ------ | ---- | ----------- |
| anycastd_gobgp_peer_admin_state | router_id, peer | gauge | Peer state 0=up, 1=down, 2=pfx_ct |
| anycastd_gobgp_peer_asn | router_id, peer | gauge | AS number of the peer |
| anycastd_gobgp_peer_count | router_id | gauge | Total amount of peers configured for the GoBGP instance |
| anycastd_gobgp_peer_flops_count | router_id, peer | gauge | Peer flops count |
| anycastd_gobgp_peer_local_asn | router_id, peer | gauge | AS number presented to the peer by this router |
| anycastd_gobgp_peer_out_queue_count | router_id, peer | gauge | Peer outgoing messages queue |
| anycastd_gobgp_peer_password_set_flag | router_id, peer | gauge | Whether the peer have peer password set flag set |
| anycastd_gobgp_peer_remove_private_flag | router_id, peer | gauge | Whether the peer have remove private flag set |
| anycastd_gobgp_peer_send_community_flag | router_id, peer | gauge | Whether the peer have send community flag set |
| anycastd_gobgp_peer_session_state | router_id, peer | gauge | Peer session state 0=unknown, 1=idle, 2=connect, 3=active, 4=opensent, 5=openconfirm, 6=established |
| anycastd_gobgp_peer_type | router_id, peer | gauge | Peer type 0=internal, 1=external |
| anycastd_gobgp_peer_uptime_seconds | router_id, peer | gauge | Unix time in seconds at which the BGP session with the peer last came up |

#### Routes

| Metric name | Labels | Type | Description |
| ----------- | ------ | ---- | ----------- |
| anycastd_gobgp_peer_routes_accepted | router_id, peer | gauge | Number of routes accepted from the peer, summed across address families |
| anycastd_gobgp_peer_routes_advertised | router_id, peer | gauge | Number of routes advertised to the peer, summed across address families |
| anycastd_gobgp_peer_routes_received | router_id, peer | gauge | Number of routes received from the peer, summed across address families |

Route counters are summed across all address families of the peer.

#### BFD metrics

| Metric name | Labels | Type | Description |
| ----------- | ------ | ---- | ----------- |
| anycastd_gobgp_peer_bfd_failure_transitions | router_id, peer | gauge | Number of BFD session failure transitions (monotonic; present only when BFD is enabled, GoBGP v4) |
| anycastd_gobgp_peer_bfd_last_failure_time_seconds | router_id, peer | gauge | Unix time in seconds of the last BFD failure (present only when BFD is enabled, GoBGP v4) |
| anycastd_gobgp_peer_bfd_packets_received | router_id, peer | gauge | Number of BFD packets received (monotonic; present only when BFD is enabled, GoBGP v4) |
| anycastd_gobgp_peer_bfd_packets_transmitted | router_id, peer | gauge | Number of BFD packets transmitted (monotonic; present only when BFD is enabled, GoBGP v4) |
| anycastd_gobgp_peer_bfd_remote_diagnostic_code | router_id, peer | gauge | Remote BFD diagnostic code (RFC 5880; present only when BFD is enabled, GoBGP v4) |
| anycastd_gobgp_peer_bfd_remote_state | router_id, peer | gauge | Remote BFD session state of the peer 0=down, 1=up (present only when BFD is enabled, GoBGP v4) |
| anycastd_gobgp_peer_bfd_state | router_id, peer | gauge | BFD session state of the peer 0=down, 1=up (present only when BFD is enabled, GoBGP v4) |

All `peer_bfd_*` series, including `anycastd_gobgp_peer_bfd_state`, are present
**only for peers with BFD enabled** (GoBGP v4). See [BFD](#bfd) for the
configuration.

#### BGP messages

| Metric name | Labels | Type | Description |
| ----------- | ------ | ---- | ----------- |
| anycastd_gobgp_received_messages_keepalive | router_id, peer | gauge | Number of Keepalive messages received from the peer |
| anycastd_gobgp_received_messages_notification | router_id, peer | gauge | Number of Notification messages received from the peer |
| anycastd_gobgp_received_messages_open | router_id, peer | gauge | Number of Open messages received from the peer |
| anycastd_gobgp_received_messages_refresh | router_id, peer | gauge | Number of Refresh messages received from the peer |
| anycastd_gobgp_received_messages_total | router_id, peer | gauge | Total number of messages received from the peer |
| anycastd_gobgp_received_messages_update | router_id, peer | gauge | Number of Update messages received from the peer |
| anycastd_gobgp_received_messages_withdraw_prefix | router_id, peer | gauge | Number of Withdraw Prefix messages received from the peer |
| anycastd_gobgp_received_messages_withdraw_update | router_id, peer | gauge | Number of Withdraw Update messages received from the peer |
| anycastd_gobgp_sent_messages_keepalive | router_id, peer | gauge | Number of Keepalive messages sent to the peer |
| anycastd_gobgp_sent_messages_notification | router_id, peer | gauge | Number of Notification messages sent to the peer |
| anycastd_gobgp_sent_messages_open | router_id, peer | gauge | Number of Open messages sent to the peer |
| anycastd_gobgp_sent_messages_refresh | router_id, peer | gauge | Number of Refresh messages sent to the peer |
| anycastd_gobgp_sent_messages_total | router_id, peer | gauge | Total number of messages sent to the peer |
| anycastd_gobgp_sent_messages_update | router_id, peer | gauge | Number of Update messages sent to the peer |
| anycastd_gobgp_sent_messages_withdraw_prefix | router_id, peer | gauge | Number of Withdraw Prefix messages sent to the peer |
| anycastd_gobgp_sent_messages_withdraw_update | router_id, peer | gauge | Number of Withdraw Update messages sent to the peer |

#### FSM timings

| Metric name | Labels | Type | Description |
| ----------- | ------ | ---- | ----------- |
| anycastd_gobgp_fsm_accept_timing_seconds | - | histogram | Histogram of GoBGP FSM accept operation timings, in seconds |
| anycastd_gobgp_fsm_accept_wait_seconds | - | histogram | Histogram of GoBGP FSM accept channel wait delays, in seconds |
| anycastd_gobgp_fsm_event_timing_seconds | - | histogram | Histogram of GoBGP FSM event operation timings, in seconds |
| anycastd_gobgp_fsm_event_wait_seconds | - | histogram | Histogram of GoBGP FSM event channel wait delays, in seconds |
| anycastd_gobgp_fsm_message_timing_seconds | - | histogram | Histogram of GoBGP FSM message operation timings, in seconds |
| anycastd_gobgp_fsm_message_wait_seconds | - | histogram | Histogram of GoBGP FSM message channel wait delays, in seconds |
| anycastd_gobgp_fsm_mgmt_op_timing_seconds | - | histogram | Histogram of GoBGP FSM mgmt_op operation timings, in seconds |
| anycastd_gobgp_fsm_mgmt_op_wait_seconds | - | histogram | Histogram of GoBGP FSM mgmt_op channel wait delays, in seconds |

The `anycastd_gobgp_fsm_*` histograms above are provided **only by the GoBGP v4
engine**. They are collected by a custom Prometheus collector
(`announcer/gobgpv4/fsm_metrics.go`) that is wired into the GoBGP v4 server via
`server.TimingHookOption`, so the `_timing_seconds` histograms reflect real FSM
operation timings and the `_wait_seconds` histograms reflect real channel-wait
delays (rather than staying at zero). GoBGP's native `bgp_*` and `fsm_loop_*`
collectors are intentionally **not** registered — peer data is remapped into the
`anycastd_gobgp_*` series above, and FSM timings are exposed under the `anycastd`
namespace.
