# AGENTS.md

Guidance for developers and AI agents working in this repository. Keep this
file and `SPEC.md` in **English** — this is a project rule.

## Project overview

`anycastd` is a Go daemon that announces / withdraws anycast (virtual) address
prefixes over BGP based on service health checks. The embedded BGP engine is
GoBGP (v3 or v4, selectable via the config `engine` field). See `SPEC.md` for
the full architecture.

* Module path: `github.com/runityru/anycastd`
* Go version: `1.27.2` (CI uses `1.27.x`)
* The `Makefile` is the single interface for build/test/lint/container tasks.

## Repository layout

```text
cmd/anycastd/           entry point (env, config load, wiring, driver construction/start, services)
config/                 YAML/JSON configuration model + validation (ozzo)
announcer/              version-agnostic contracts (Driver, BGPServer, PeerStateSource, DriverSpec/PeerSpec), metrics poller
announcer/gobgpv3/      full GoBGP v3 Driver implementation (NewDriver/NewAdapter/NewPeerStateSource)
announcer/gobgpv4/      full GoBGP v4 Driver implementation (NewDriver/NewAdapter/NewPeerStateSource)
checkers/               checker interface + registry; each checker is a subpackage
service/                orchestration: check loop, strategies, core metrics
```

## Build, test, lint

Use the `Makefile` (single interface, modeled on mcp-netbox) for all common
tasks:

```sh
make build             # build the binary
make test              # run all unit tests
make lint              # run golangci-lint + gosec + govulncheck + arch checks
make container-image   # build the multi-arch (amd64+arm64) container image
```

`make lint` runs the sub-targets `lint-golangci`, `lint-gosec`, `lint-vuln`,
and `arch`. CI runs the same Makefile targets, so keep them in sync when
adding/removing targets.

## How checkers work

* A checker implements the `checkers.Checker` interface:

  ```go
  type Checker interface {
      Kind() string
      Check(ctx context.Context) error
  }
  ```

* Checkers are registered into a package-level registry
  (`map[string]func(json.RawMessage) (Checker, error)`, guarded by an
  `RWMutex`) via `checkers.Register` / `checkers.MustRegister`, normally in the
  checker package's `init()`.
* Construction goes through `checkers.NewCheckerByKind(kind, specJSON)`.
* To add a **new checker**:
  1. Create a package under `checkers/<name>/` (e.g. `checkers/mycheck/`).
  2. Define a `spec` struct with JSON tags and an `ozzo` `Validate()` method.
  3. Implement `Kind()` (a `const checkName = "<kind>"`) and `Check(ctx)`.
  4. Provide `NewFromSpec(in json.RawMessage) (checkers.Checker, error)`.
  5. Call `checkers.MustRegister(checkName, NewFromSpec)` in `init()`.
  6. Register any checker metrics with `prometheus.MustRegister(...)` in
     `init()`, using namespace `anycastd`.
  7. Blank-import the new package in `cmd/anycastd/main.go`
     (`_ "github.com/runityru/anycastd/checkers/mycheck"`).
  8. Declare the package in `.go-arch-lint.yml`: a `components` entry
     (`checkers/<name>: {in: checkers/<name>}`) and a `deps` entry with
     `mayDependOn: [checkers]`. Otherwise `make arch` fails with
     "not attached to any component in archfile".
  9. Add a YAML example to `README.md` and document the checker + its metrics
     in `README.md` and `SPEC.md`.

## Mocks and testing

* Interfaces are mocked with **hand-written `testify/mock` mocks**. There is
  **no `mockgen`** and no generated mocks.
* Examples: `checkers/mock.go`, `announcer/mock.go`, `announcer/gobgp_mock.go`.
* The GoBGP adapters are tested against a real in-memory `server.BgpServer` pair
  (`announcer/gobgpv3/adapter_test.go` and `announcer/gobgpv4/adapter_test.go`),
  covering IPv4/IPv6 × eBGP/iBGP.
* Write unit tests next to the code (`*_test.go`). Testability is achieved by
  injecting functions (e.g. `pingerFn`, `queryFn`, `interfaceCollector`).

## Configuration notes (quick reference)

* Only three environment variables: `CONFIG_PATH` (default `/config.yaml`),
  `LOG_LEVEL` (default `WARN`) and `LOG_FORMAT` (`text` default, or `json`).
  No CLI flags.
* Config file is YAML or JSON; parsed/validated by `config.NewFromFile`.
* The `engine` field is a required BGP-engine selector: `gobgpv3` or `gobgpv4`
  (no default).
* Peer `remote_address` validation (`isSessionAddress`) rejects IPv6 link-local
  addresses, zone-scoped addresses, and IPv4-mapped IPv6 addresses.
* IPv4 routes require an IPv4 peer; IPv6 routes require an IPv6 peer.
* Multihop peers require the matching local address
  (`local_address` for IPv4, `local_address6` for IPv6).
* `LocalAddressFor(peer)` returns `""` for an unset/unspecified local address,
  letting GoBGP use the kernel route-lookup source.
* `announcer.bfd` (per-announcer) enables BFD to each peer. **GoBGP v4 only**;
  `enabled: true` with `engine: gobgpv3` is a config error (fail-closed).
  Multihop mode is derived from `peer.enable_multihop` (not set inside `bfd`).
* Per-service `announce_threshold` / `denounce_threshold` (`int`, JSON)
  implement anti-flap hysteresis on announce/denounce. Both default to `1`
  (immediate, legacy behaviour); `0` means unset → default `1`; any positive
  values are accepted (independent, so `denounce_threshold <
  announce_threshold` is a valid fast-withdraw configuration). Implemented by
  `service.AttemptTracker`.

## Security constraints (do not silently change)

* Peer authentication is **not** supported (no password/MD5/TLS in `config.Peer`).
* BFD (when enabled) uses UDP `3784` (single-hop) / `4784` (multihop) and is
  **not authenticated** (like BGP). No root is required (ports `> 1024`).
* The metrics endpoint has **no TLS/auth** and is served by an `http.Server`
  with explicit timeouts (`ReadHeaderTimeout: 10s`, `ReadTimeout: 10s`,
  `WriteTimeout: 30s`, `IdleTimeout: 120s`), not `http.ListenAndServe(addr, nil)`.
* GoBGP is started with `ListenPort: -1` (no external gRPC listener).
* The container runs as non-root `USER 65534:65534` in the Dockerfile.
* CI runs security linters (`gosec`, `govulncheck`) as non-failing steps. If you
  add auth, TLS, timeouts, or security tooling, document it in `SPEC.md`.

## Documentation rules

* `SPEC.md` and `AGENTS.md` are always in **English**.
* `README.md` example config, metric tables, and checker list must stay in
  sync with the code and with `SPEC.md`.
* Any metric added/removed/renamed must be reflected in `README.md` and
  `SPEC.md` (full `anycastd_` names and types).
