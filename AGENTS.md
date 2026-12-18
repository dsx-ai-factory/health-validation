# AGENTS.md

This file provides guidance to AI coding agents when working with code in this repository.

## Agent Scope

### Permitted without asking first

- Reading any file in the repository, running `bazel build`/`bazel test`/`go build`/`go test`, formatting (`bazel run //tools/format`), and regenerating `BUILD.bazel` files (`bazel run //tools/gazelle`).
- Editing tracked source, test, and doc files in a local branch or worktree.
- Creating a local branch and committing to it.

### Requires explicit human confirmation first

- Pushing a branch, opening a PR, or otherwise making a change visible outside your local checkout.
- Merging a PR, tagging a release, or anything that publishes an artifact (container image, binary, module version).
- Any destructive or hard-to-reverse git operation: force-push, `git reset --hard`, rewriting already-pushed history, deleting a branch or tag.
- Changing CI/CD configuration (`.github/workflows/`), branch protection, or repository settings.
- Modifying `LICENSE`, `SECURITY.md`, `GOVERNANCE.md`, or `CODE_OF_CONDUCT.md`.

### Out of scope

- Filing or responding to a security report — route to NVIDIA PSIRT per [`SECURITY.md`](SECURITY.md); do not investigate or fix a suspected vulnerability from an external report without a maintainer directing that work.
- Making governance decisions (adding/removing maintainers, changing decision-making process) — see [`GOVERNANCE.md`](GOVERNANCE.md).
- Deploying to or configuring infrastructure outside this repository (registries, package indexes, hosting).

### Secrets and credentials

- Never commit secrets, tokens, API keys, or credentials, including in test fixtures, config examples, or comments. If you find one already committed, treat it as compromised and flag it to a maintainer immediately rather than just deleting it (history retains it).
- This repository is public: assume anything pushed is public immediately and permanently, even after a force-push or squash. Do not push internal NVIDIA URLs, hostnames, tooling references, or unreleased hardware/product details — the PR template's checklist ([`.github/PULL_REQUEST_TEMPLATE.md`](.github/PULL_REQUEST_TEMPLATE.md)) has the exact item to self-check against.
- Do not read from or write to credential stores, `~/.netrc`, cloud provider config, or SSH keys as part of a task in this repository.

## Boundaries

### Capability boundaries

- Health Validation emits verdicts. It does not take action. `run` exits after writing JSON; `serve` returns one verdict per request over local HTTP/gRPC. What happens to the node is the downstream system's decision.
- Health Validation is node-local. Each run evaluates one node's measurements. There is no cross-node analysis, fleet correlation, or pattern detection.
- Health Validation is not a monitoring system. It evaluates on demand: once per `run` invocation or once per `serve` request. Agent mode retains backend/source objects but starts a fresh collection cycle for each request and releases its NVML instance after native calls finish; it does not cache verdicts, poll automatically, or stream signals continuously.
- Health Validation is not a host security boundary. It does not authenticate workload submitters, enforce tenant isolation, or attest to host compliance.

### Common operator misreads

- "Exit code reflects verdict severity." Only coarsely. The binary exits 0 for PASS/INFO/WARNING, 1 for CRITICAL/UNKNOWN, and 2 when it could not run to a verdict at all (config/backend/collection/audit/output failure). It does not distinguish CRITICAL from UNKNOWN, or INFO from WARNING — `overall_severity` in the JSON is still what callers must read for the precise level.
- "Zero skipped checks means full coverage." Skipped checks are excluded from `overall_severity`. Partial coverage from `SIGNAL_UNAVAILABLE_DEPLOYMENT_MODEL` skips does not surface in the top-level verdict. Inspect `skipped_checks`.
- "PASS means the node is healthy until the next run." The verdict is a point-in-time snapshot. Hardware state can change. Run before every job dispatch.
- "I can filter by scheduling cadence in the CLI." Optional `--cadence` (CONTINUOUS, PROLOG, MAINTENANCE) runs checks whose declared cadence covers that window and reports the others as cadence skips. Omit it to apply no cadence filter. Active checks require a separate opt-in.

### Known gaps and data accuracy notes

- **Catalog is early.** Coverage is whatever is registered in `catalog/checks.go` (CPU (count, NUMA), GPU power/state/limit/throttle/compute-apps, NVLink (active, fabric, fabric-health, bandwidth/count/speed, capabilities, P2P), node GPU count, PCIe maximum link capabilities, InfiniBand RDMA link flap and per-port state, XID, DCGM passive health, …). Do not describe coverage beyond that file. The InfiniBand category carries three measurement types with disjoint signals: `rdma_linkflap_fatal` is fed by the `collect/sensors/linkflap` journal sensor, `ib_port_state` by the `collect/sensors/infiniband` sysfs sensor through the collect bridge (`infiniband.PortMeasurement`, one per port, RoCE ports included), and the `ib_fabric_*` checks by `infiniband.FabricMeasurement`, one per node, which the InfiniBand collect adapter builds from the port measurements plus each device's `hca_type` (`toolkit/internal/collectadapters/fabric.go`). For ConnectX-7 (MT4129) and ConnectX-8 (MT4131) physical functions, the fabric checks include boards with a PSID starting with `MT_` or `NVD`. Other nonempty PSIDs identify north/south boards. An empty PSID excludes the device, and a PSID that could not be read makes the fabric checks UNKNOWN. ConnectX-9 (MT4133) is included regardless of PSID. The collector follows an SR-IOV VF’s `device/physfn` link to its parent PCI function and discovers the parent’s RDMA devices. The fabric checks use the parent’s identity, port states, and negotiated rates. A recognized VF (MT4126) with no visible parent, or a parent without an accessible RDMA device, makes the fabric checks UNKNOWN. Physical devices with missing or unrecognized `hca_type` are excluded. Names, link state, and link layer play no part in classification. For Ethernet the sensor reads the parent PF’s netdevs and netdevs on sibling PFs in the same PCI slot that share its `phys_switch_id`. It identifies uplinks by `phys_port_name`. It uses RDMA port state and rate when a GID maps the uplink, or netdev carrier and speed otherwise. Either way the uplink is labeled `<device>/<phys_port_name>`, so an `excluded_ports` entry does not depend on the mapping. The fabric adapter deduplicates by the owning function’s domain-qualified PCI address and physical port name for Ethernet, or PCI address and RDMA port number for native InfiniBand. Resolved VFs are recorded in `fabric_vf_parents`. A port whose label is listed in the config's `infiniband.fabric_excluded_ports` is dropped here, before any aggregation, so all three fabric checks ignore it whatever its state. It sums the negotiated rates of those active ports. The GPU count for the per-GPU average comes from the cycle's GPU inventory through a closure: `run` and `serve` reuse the snapshot discovery took, and `collect`, which skips discovery, reads it if no other domain has. It counts every enumerated GPU, including one whose handle could not be opened. This is a toolkit aggregation; design 0002 (accumulators) is the proposed catalog-side home for it. The `ib_fabric_*` checks declare B200, B300, GB200, GB300, and VR, the same list as `rdma_linkflap_fatal`. `ib_port_state` declares the same list. The three fabric checks run by default. The separate `ib_port_state` check is experimental. When it is enabled, finding no ports (no device, or a missing or unreadable `/sys/class/infiniband`) is a collection failure that reports the port check UNKNOWN, since the same emptiness comes from a missing driver; deployments without InfiniBand leave it off or list it in `disabled_checks`. The three default-on fabric checks report UNKNOWN on the same emptiness, so such a deployment lists them in `disabled_checks` too. A consumer that brings additional InfiniBand measurements registers its own collect sensor and adapter with `WithCollect` and `WithCollectAdapters`.
- **Experimental checks are off by default.** A check whose `MaturityLevel` is `Experimental` (the zero value is `Stable`) is skipped as `CHECK_DISABLED`, with a `skip_detail` naming the cause, unless the config sets `experimental.enabled` (all of them) or lists its ID under `experimental.checks` (`catalog.WithAllExperimentalChecks` / `catalog.WithExperimentalChecks` in the library). The gate is the catalog's measurement-independent skip step, so `RunnableChecks` leaves a disabled experimental check out and `run`/`serve` collect nothing for it (`collect` gathers passive signals across selected categories for replay and omits fields required exclusively by active checks), and it never affects `overall_severity` or the exit code. `disabled_checks` wins over enabling, and a Stable ID under `experimental.checks` is accepted so a check that graduates keeps working. A check that does not apply to the node (cadence, architecture, execution context) reports that reason whether or not it is enabled; only an applicable check is skipped as experimental. The `ib_port_state` and DCGM passive-health checks are experimental.
- **CLI cadence default is unfiltered.** Checks declare `SchedulingCadence`. Pass `--cadence` (or set cadence in `EvaluationOptions` / `CollectionOptions`) to apply the nested Continuous ⊂ Prolog ⊂ Maintenance window. Checks outside the window are reported as `CADENCE_MISMATCH` skips. Omit it to apply no cadence filter, so eligible Prolog checks still run. Cadence is per evaluation so one constructed catalog can serve Continuous and Prolog windows. Cluster YAML is thresholds/disables/timeout only — not the run window.
- **The exit policy lives only in `toolkit/app`.** The catalog library has no exit-code method. `exitCodeForVerdict` plus the `exitOK`/`exitUnhealthy`/`exitError` constants map PASS/INFO/WARNING→0, CRITICAL/UNKNOWN→1, tool/runtime error→2. WARNING→0 is deliberate and noted as eventually-configurable.
- **OUT_OF_BAND context is defined but not used** by any registered check. The enum value exists in the codebase; no current check declares it as a valid context.
- **The CLI's GPU checks and `nvlink_fabric` need DCGM.** Power, power-limit, pstate, throttle, and Fabric Manager status signals come from a DCGM hostengine already running on the node (`localhost` unless `HV_DCGM_ADDRESS` lists other addresses), through the DCGM 4 client library (`libdcgm.so.4`). With either missing, those checks fail closed with a collection error; there is no fallback to NVML. Compute processes and the rest of the NVLink domain come from NVML.
- **NVML collection is Linux-only.** `collect/source/nvml` is gated on `//go:build linux` and requires cgo. The catalog and direct evaluation path work on any platform.

- **PCIe supports both operator and guest contexts.** `gpu_pcie_max_link` reads maximum capabilities from PCI sysfs. Missing readings or GPU bus IDs report UNKNOWN. The exported signals are `pcie.max_link_width` and `pcie.max_link_generation`; unsupported capabilities use `NoValue` / `NOT_SUPPORTED` and retain INFO on replay when supported capabilities pass.

### Taxonomy: current checks by domain and severity

| Check ID | Category | CRITICAL triggers | WARNING triggers |
|---|---|---|---|
| `cpu_count` | cpu | Any kernel-possible logical CPU is not online | None |
| `numa_node_count` | cpu | Online NUMA node count ≠ `expected_numa_node_count` | None |
| `gpu_average_power_draw` | gpu | One-second average power draw is outside the configured range | None |
| `gpu_power_limit` | gpu | Current or enforced power limit ≠ expected (arch default or override) | None |
| `gpu_performance_state` | gpu | GPU pstate outside `max_performance_pstate`–`min_performance_pstate` | None |
| `gpu_sensor_throttle` | gpu | Any hardware/thermal/power-brake slowdown reason asserted | None |
| `gpu_compute_apps` | gpu | Any compute (CUDA) process still holds the GPU | None |
| `gpu_count` | node | GPU count ≠ `expected_gpu_count` | None |
| `nvlink_active` | nvlink | Inactive NVLink count exceeds `max_inactive_nvlinks` | None |
| `nvlink_fabric_health` | nvlink | Any fabric-health bit asserted (degraded BW, route recovery/unhealthy, access-timeout recovery) | None |
| `nvlink_fabric` | nvlink | NVLink fabric not fully registered / fabric state unhealthy | None |
| `nvlink_bandwidth_count_speed` | nvlink | NVLink count ≠ `expected_link_count` or per-link speed below `expected_speed_mbytes_per_sec` | None |
| `nvlink_capabilities` | nvlink | A required NVLink capability (P2P, sysmem access/atomics, SLI, link) is unsupported | None |
| `nvlink_p2p` | nvlink | Unhealthy P2P peer count exceeds `max_unhealthy_p2p_peers` | None |
| `gpu_pcie_max_link` | pcie | Supported maximum width ≠ expected or maximum generation below the configured minimum | None |
| `rdma_linkflap_fatal` | infiniband | Count of mlx5 RDMA link outages (down→up ≥ `min_outage_seconds`) reaches `fatal_flap_threshold` | None |
| `ib_port_state` | infiniband | A port whose link layer is not in `excluded_link_layers` (empty by default, so InfiniBand and Ethernet alike) and that is not named in `excluded_ports` (`mlx5_5/1` or `mlx5_5`, empty by default) has logical state ≠ `expected_ib_state` (ACTIVE) or physical state ≠ `expected_ib_physical_state` (LinkUp). Experimental: reports nothing unless enabled in the config | None |
| `ib_fabric_link_layer` | infiniband | East/west ports report more than one link layer, or no east/west port was identified | None |
| `ib_fabric_ports` | infiniband | An east/west port (a ConnectX-9 port, or a ConnectX-7/-8 physical port with a PSID starting with `MT_` or `NVD`) not named in `excluded_ports` is not ACTIVE/LinkUp, or no east/west port was identified. | None |
| `ib_fabric_bandwidth_per_gpu` | infiniband | Active east/west bandwidth per GPU is below `min_fabric_gbps_per_gpu`, which defaults to 400 Gb/s on B200 and GB200, 800 Gb/s on B300 and GB300, or 1600 Gb/s on VR. | None |
| `dcgm_health_<system>` | gpu, nvlink, pcie | A GPU's DCGM passive-health result is FAIL for that system (`pcie`, `nvlink`, `memory`, `inforom`, `thermal`, `power`, `driver`); experimental, off unless enabled | The DCGM result is WARN |
| `gpu_xid_<code>` | xid | A critical-class Xid code is seen on a GPU in the system journal within the collection window | A warning-class Xid code is seen on a GPU in the system journal within the collection window |
| `gpu_xid_144`..`gpu_xid_150` | xid | An NVLink5 occurrence's decode-table row resolves to a GPU reset; or it is Fatal with no confirmed row, or the driver version needed to confirm its row is unknown, or a Fatal count has no event to decode (an unconfirmed reset). Confirmed and unconfirmed resets share the `occurrences` threshold | Its line could not be decoded, a non-Fatal count has no event to decode, a non-Fatal occurrence (Nonfatal or Link-Fatal) has no confirmed row, or (Xid 145 only) its row defers to an Xid 154 and the GPU's latest readable Xid 154 requests no mapped action. A row that defers to a 154 requesting one is INFO; `gpu_xid_154` reports the action |
| `gpu_xid_149_<hex>` | xid | An Xid 149 NETIR_LINK_EVT/NETIR_LINK_DOWN subtype on a GPU whose decode-table resolution is a GPU reset | None (INFO for a subtype the table resolves to IGNORE) |
| `gpu_xid_74` | xid | Ampere (A100): any Xid 74. Hopper (H100/H200): ECC/parity reports on one link reach `ecc_occurrences` (default 3), or repeat-class reports reach `repeat_occurrences` (default 2); link-hardware, unexpected or fabric-reset bits; secondary/signal-integrity bits unless accompanied by fabric-reset, ECC/parity, link-hardware, repeat-class or unexpected bits in the same report. Hopper CRITICAL rules recommend service_required | Hopper: ECC/parity or repeat-class reports below their per-link threshold, or unreadable/undocumented register dumps. None on A100 |
| `gpu_xid_154` | xid | The driver requested a GPU reset, reboot, or P2P drain for a GPU | The driver requested an action the catalog does not map, or an Xid 154's transition could not be read |
| `gpu_xid_informational` | xid | None | A logged Xid code NVIDIA's catalog marks Unused, IGNORE or gives no resolution, and no registered check covers (INFO, no action) |
| `gpu_xid_unknown` | xid | None | A logged Xid code no registered check covers and NVIDIA's catalog does not list (monitor, no drain) |

---

## Development

### Commands

```shell
# Build
bazel build //...

# Test
bazel test //...
bazel test //catalog/...          # single package
bazel test //catalog/... --test_output=streamed  # with output

# Format (gofumpt for Go, buildifier for Starlark)
bazel run //tools/format

# Check formatting without modifying
bazel test //tools/format:test

# Sync BUILD files after adding/removing Go files or imports
bazel run //tools/gazelle

# Go mod tidy — run this whenever go.mod changes OR a new import is added.
# The repo is one module (a single go.mod and go.sum at the root). CI gates on
# `mod tidy -diff` and fails if go.sum would drift (e.g. a transitive testify
# dep pulls in davecgh/go-spew, pmezard/go-difflib, or gopkg.in/yaml.v3).
# Commit go.sum alongside go.mod.
bazel run //tools/go -- mod tidy
bazel run //tools/go -- mod tidy -diff   # verify: exit 0 + no output = CI will pass

# Run from a Linux VM or container to catch linux-only build-tag failures
# (nogo, PIE linking, etc.) that never execute on darwin.
bazel test --config=ci --platforms=//build/platforms:linux_amd64 \
  //collect/source/nvml:nvml_test

# Build the operator CLI for every supported target platform. It links NVML
# via cgo, so it is a linux-only artifact; CI builds both arches (build-only,
# no publish). On darwin the native toolchain cannot link it — use a Linux VM
# or container.
bazel build --config=ci --platforms=//build/platforms:linux_amd64 //toolkit/cmd/health-validation:health-validation
bazel build --config=ci --platforms=//build/platforms:linux_arm64 //toolkit/cmd/health-validation:health-validation

# Copy a Linux binary built directly in a Linux environment into ./bin
# (gitignored — keep local artifacts out of the repo root).
bazel build --config=ci --platforms=//build/platforms:linux_amd64 \
  //toolkit/cmd/health-validation:health-validation
mkdir -p bin
cp -L bazel-bin/toolkit/cmd/health-validation/health-validation_/health-validation ./bin/health-validation-linux-amd64

# Iterate on the platform-agnostic CLI logic locally on darwin (the NVML
# backend stubs out off-linux, so `run` can't collect, but flag parsing,
# config loading/validation, and the mock-backed tests all work):
go test ./toolkit/cmd/health-validation
```

The repo uses Bazel exclusively — do not use `go build` or `go test` directly for anything other than quick local iteration. See [docs/developer.md](docs/developer.md) for the full CI, publishing, and container workflow.

**Verifying linux-only code on darwin.** `//go:build linux` files are excluded from the host Bazel build on darwin, so local `bazel test //...` compiles them to empty stubs and nogo/link-time issues never surface. Run `bazel test --config=ci --platforms=//build/platforms:linux_amd64 <target>` from a Linux VM or container to exercise them before pushing. See [docs/developer.md](docs/developer.md#build-a-linux-image-from-macos) for a macOS container recipe.

### Architecture

This repo is a **hardware health check catalog and evaluation engine** for NVIDIA GPU nodes. It encodes operational judgment about GPU health conditions and produces structured verdicts consumed by automation.

#### Module layout

The repo is **one Go module** (`github.com/dsx-ai-factory/health-validation`) with a single `go.mod`, a single `go.sum`, and one version: a `vX.Y.Z` tag releases everything. Import paths are the module path plus the directory, so every package below is imported as `github.com/dsx-ai-factory/health-validation/<dir>`. A dependency pin therefore changes the versions linked into every binary built from the repo.

- **`catalog/`** — the check catalog and evaluation engine. Self-contained: `health/` (shared vocabulary), `internal/{celeval,evaluation}/`, the `catalog` package at the directory root, the per-domain check packages (`cpu/`, `gpu/`, `node/`, `nvlink/`, `xid/`), and the catalog-only codegen/dump binaries under `cmd/`. No dependency on the toolkit.
- **`toolkit/`** — the collect bridge and adapters, and the `health-validation` operator CLI (`cmd/health-validation/`). **Depends on `catalog/`, `collect/`, and `agentkit/`.**
- **`collect/`** — raw collection library (sensors and sources); no dependency on the catalog or toolkit.
- **`agentkit/`** — experimental (v0) transports and examples. `server` serves the raw Check API; `verdictserver` serves the verdict proto API. Transport packages must remain independently usable and must not import catalog or toolkit.
- **`proto/health/v1/`** — verdict wire contract (`health.verdict.v1`), with generated Go under `proto/go/health/v1/`. Raw observations retain their separate `collect/proto` contract.

The dependency direction is strict: `catalog → (nothing)`, `collect → (nothing)`, `toolkit → catalog, collect, agentkit`. Never add a catalog import of toolkit; keep catalog usable without the toolkit's dependencies. Bazel enforces most of this through the package groups in `build/visibility/`: a `catalog` or `collect` target cannot depend on `toolkit`, and a `catalog` target cannot depend on `collect`. `collect → catalog` is not blocked by visibility, and plain `go build` ignores it, so keep to the rule there. Tests are bound by the same rule: a catalog test that needs sensor-style input builds its measurement structs directly rather than importing the toolkit.

#### Package roles

**`catalog/health/`** — shared vocabulary, no logic. Defines all domain types: `CheckDefinition`, `Rule`, `CheckVerdict`, `NodeVerdict`, the `Measurement` interface, `ErroredMeasurement`, enums (`Severity`, `Category`, etc.), and threshold governance types. No domain-specific measurement structs live here; they sit alongside their checks in `catalog/<domain>/`. Everything else imports this; it has no internal imports.

**`catalog/`** — check registry and evaluation entry point. `Catalog` is a thread-safe registry that holds check definitions and exposes `EvaluateAll(measurements...)` plus per-run configuration through `EvaluateAllWithOptions`. Built-in checks are registered in `checks.go` via `builtinChecks()`. Per-domain subpackages hold both the typed measurement struct and the matching `CheckDefinition` factories — e.g. `catalog/node/` contains `node.NodeMeasurement` plus `node.GPUCount()`, `catalog/nvlink/` contains `nvlink.NVLinkMeasurement` plus `nvlink.NVLinkActive()`, `nvlink.NVLinkFabricHealth()` and the other NVLink checks, and `catalog/xid/` contains `xid.XidMeasurement` plus the XID check factory.

**`catalog/internal/celeval/`** — evaluates CEL expressions from check `Rule` definitions against signal values and resolved thresholds using `google/cel-go`.

**`catalog/internal/evaluation/`** — orchestrates a single check evaluation: filters by architecture/context, resolves threshold overrides, calls CEL, returns `CheckVerdict`.

**`toolkit/`** — integration layer for consumers. Defines `Sensor`, `Collect()` (runs sensors → evaluates catalog → node verdict), the collect bridge that turns collect sensors into toolkit sensors (`internal/collectbridge`, `internal/collectadapters`, `observations`).

#### Data flow

```
collect.Sensor.Measure() → ObservationBatch       (once per cycle, toolkit/internal/collectbridge)
  → collect adapter → []Measurement                (toolkit/internal/collectadapters, toolkit/observations)
  → Catalog.EvaluateAll()
    → For each Measurement, find matching checks by Category
      → evaluation.Engine: check prerequisites, resolve thresholds, run CEL rules
        → CheckVerdict
  → AggregateNodeVerdict() → NodeVerdict
```

The binary's exit code is a coarse health signal set by `toolkit/app`: 0 for PASS/INFO/WARNING, 1 for CRITICAL/UNKNOWN, 2 when the tool could not run to a verdict (config/backend/collection/audit/output failure). The precise level lives in `overall_severity` in the JSON. The catalog library has no exit-code method; the policy lives only in `toolkit/app`.

#### Adding a check

1. Define signals on the relevant measurement struct in `catalog/<domain>/measurement.go` (e.g. add a field + `Signal*` constant to `gpu.GPUMeasurement`).
2. Write a `CheckDefinition` factory in the same `catalog/<domain>/` package. Name every signal its rules read in `RequiredSignals`; registration rejects an empty list. Every threshold needs a `ValueType`, plus `ValueMin`/`ValueMax` where an out-of-range value is unambiguously a mistake (see "Threshold types and bounds"). Add `Dependencies` only when another check explains this one's collection failures.
3. Register it in `catalog/checks.go` via `builtinChecks()` so `catalog.New()` and the stock CLI run it. Declare `SchedulingCadence` on the check. Declare its `ExecutionClass`. Use distinct signals for active diagnostics so passive checks do not cause their collection.
4. Regenerate the reference docs with `bazel run //docs:reference_update`. The Check Catalog and Verdict Schema pages under `docs/reference/` are generated from `catalog/` and committed; `//docs:reference_update_test` fails when they are stale. A new check category also needs an entry in `docs/index.yml`.

#### Sensors vs. backends

- **Collect sensor** — implements `collect.Sensor` (in `collect/sensors/`) and reports raw observations for the signals it declares. It knows nothing about checks.
- **Adapter** — a `CollectAdapter` that assembles one catalog domain's measurements from observations. Built-in adapters live in `toolkit/internal/collectadapters`, mapped by `toolkit/observations`. The bridge in `toolkit/internal/collectbridge` runs each source once per cycle and exposes each adapter as a `toolkit.Sensor` for `Collect`.

`App.WithCollect(sensor, signalIDs...)` replaces a built-in source for the signals it claims; `App.WithCollectAdapters` adds caller adapters. The bridge (`toolkit/internal/collectbridge`) runs each source once per collection cycle and logs one warning per distinct source, operation, and error category that times out or fails as a whole, or for any failed read of a node-wide sensor such as CPU sysfs (not for errors on individual GPUs).

#### Adding a sensor for a new domain

1. Define the typed measurement struct (with `Category()` returning the new `health.Category` value, signal constants, a `MeasurementSignals()` function that returns a copy of the signal list, and an `ErroredXxx` helper that defaults to every signal) in `catalog/<domain>/measurement.go`.
   If the domain has several like entities rather than being host-wide, also implement `health.EntityIdentifier` (`EntityID() string`) on it. The evaluation engine copies that value into a non-PASS verdict's `AffectedEntities`, which is what feeds the JSON verdict's `affected_components[].checks[].entities` and the `health_validation.check.affected_entities` metric. Omit it and a failing per-entity check cannot say which entity failed. It also keys duplicate detection: evaluation rejects two measurements feeding one check for the same `health.EntityKey` (`ErrAmbiguousMeasurement`, CLI exit 2), a type without `EntityIdentifier` is keyed as the node, so two instances collide, and an empty `EntityID()` is accepted only on a collection failure (values without an identity are rejected). When the ID is not a verified hardware identity (a source-local slot, a whole-source failure), also implement `health.EntityKeyed` with `ProvisionalEntity(source, slot)` or `SourceEntity(source)`. GPU, NVLink, and InfiniBand port measurements take one via `SetEntityKey`.
2. Define the collect signals in `collect/signals/<domain>` and a `collect.Sensor` that reports them in `collect/sensors/<domain>`.
3. Map the signals to the measurement's fields in `toolkit/observations/mapping.go` and add a built-in adapter in `toolkit/internal/collectadapters`.
4. Register the sensor and adapter in `builtinCollect` (`toolkit/app/collect.go`). App tests replace a built-in source with an in-memory `collect.Sensor` claimed through `WithCollect`; see `toolkit/app/fixture_test.go`.

#### Adding a data source for an existing domain

Implement `collect.Sensor` for the signals the source can report, in whichever package its dependencies require (a build-tagged subpackage for cgo sources, like `collect/source/nvml`). A consumer swaps it in with `WithCollect(sensor, signalIDs...)`; making it the stock CLI's default means registering it in `builtinCollect` instead of the source it replaces.

#### The operator CLI (`toolkit/cmd/health-validation`)

`toolkit/cmd/health-validation` is the operator-facing binary (`health-validation [--verbose] run [--node-id <id>] [--config <path>] [--cadence CONTINUOUS|PROLOG|MAINTENANCE] [--execution-context OPERATOR_INFRA|TENANT_GUEST|OUT_OF_BAND] [--xid-from <unix-seconds>] [--xid-to <unix-seconds>]`); `collect` (measurements without evaluation) and `version` subcommands also exist. It loads an optional YAML config, builds the catalog, runs the GPU (DCGM, and NVML for compute processes), NVLink (DCGM for fabric registration, and NVML for links, P2P, and fabric health), Node GPU inventory, PCIe, CPU, Xid, RDMA link-flap, and InfiniBand port collect sensors through the collect bridge, through `toolkit.CollectWithOptions`, and prints the `NodeVerdict` as JSON. Collect-backed sources are read only for the signals runnable checks require, so the CLI reads InfiniBand sysfs when a fabric or port check will run. The CLI selects devices under `/sys/class/infiniband` by PCI vendor (`0x15b3`, via `collect/source/infiniband.WithVendors`) rather than by collect's GPUd-parity `mlx*` name default, so a DOWN port on a renamed NVIDIA HCA is still reported while other vendors' and software RDMA devices are left alone; an mlx5 scalable function, whose vendor file lives on its parent, is skipped with them. `node_id` defaults to the hostname reported by the operating system without DNS canonicalization; `--node-id` overrides it. The config parameterizes and disables checks: each `checks.<id>.<param>` becomes a `catalog.Override` (config values are coerced to each `ThresholdSpec`'s declared Go type because CEL is type-sensitive), and each entry in the `disabled_checks` list becomes a `catalog.WithDisabledChecks` ID. Experimental checks run only if `experimental.enabled` is true (`catalog.WithAllExperimentalChecks`) or the check is listed under `experimental.checks` (`catalog.WithExperimentalChecks`); those IDs are validated like `disabled_checks`. Optional `--cadence CONTINUOUS|PROLOG|MAINTENANCE` is passed through `CollectionOptions` / `EvaluationOptions`; checks outside that window are cadence skips. Omit it and every registered passive check is evaluated; active checks also need `--include-active`. Cadence is not stored on the catalog and is not a YAML config field. Both check IDs and cadence names are validated, so a typo'd ID or cadence is an error rather than a silently-still-running check. `run` records every validated override in the systemd journal (`toolkit/app/override_audit.go`) before collecting, and exits 2 with empty stdout if it cannot; `collect` records none. Architecture discovery that finds NVML busy with an earlier call in the same process reports UNKNOWN with `retry_collection` instead of CRITICAL with reset/restart/escalate. `main` closes the host sources after `Run` returns, so one `App` can run more than once. It is the repo's first production binary and first cgo binary.

The config's `metrics:` block optionally pushes the verdict to an OTLP/HTTP endpoint through `toolkit/otelmetrics` (see the README for the metric set). Three invariants hold that path together and should not be relaxed: publishing runs **after** the verdict is written to stdout (even when that write fails) and every failure is logged and swallowed, so a collector outage cannot change a node's health or the exit code; the publisher uses a `ManualReader` and exports exactly once, because a `PeriodicReader` also flushes on `Shutdown` and would double-publish every run; and exporter retries are disabled, so `metrics.timeout_seconds` is the real ceiling rather than one attempt's. The config is loaded before architecture detection so the discovery-failure verdict — the outcome most worth alerting on — is published too.
The logic lives in `toolkit/app/`; `toolkit/cmd/health-validation/main.go` is a thin shim over `app.New().Run(...)`. The backend is wired through a **platform split** so the command stays buildable and unit-testable everywhere:

- `toolkit/app/backend_linux.go` (`//go:build linux && !android`) — `newHostBackend()` returns the cgo host backend: the collect NVML and DCGM sources and the shared GPU inventory.
- `toolkit/app/backend_other.go` (`//go:build !linux || android`) — `newHostBackend()` returns a stub whose GPU inventory cannot open.
- `toolkit/app/app.go` / `toolkit/app/config.go` stay platform-agnostic; tests replace `App.host` with a fake and claim the CPU and Xid signals from in-memory collect sensors, so they run without hardware or cgo.

Consequence: on darwin `go build ./toolkit/cmd/health-validation` succeeds (stub backend) and `go test ./toolkit/app` passes, but `health-validation run` exits `1` with a CRITICAL `architecture_discovery` verdict — there is no data source off-linux. Follow this split for any future production binary that depends on a build-tagged backend.

When adding a direct third-party dep here (this is how `gopkg.in/yaml.v3` arrived), run `bazel run //tools/gazelle` and `bazel run //tools/go -- mod tidy`. Both run natively on darwin now that the `-z,lazy` linkopt is scoped to linux builds (see PIE + lazy binding below). The new external repo must also be added to `use_repo(go_deps, …)` in `third_party/go.MODULE.bazel` (gazelle's repo name for `gopkg.in/yaml.v3` is `in_gopkg_yaml_v3`, target `:yaml_v3`).

If the dep ends up linked into the CLI, `toolkit/cmd/health-validation/SHIPPED_MODULES.txt` changes too. Regenerate it with `bazel run //toolkit/cmd/health-validation:shipped_modules_update`, then run `bazel run //tools:check_notice -- --write` so `NOTICE` keeps up (without `--write` it only verifies). `//toolkit/cmd/health-validation:shipped_modules_cross_check` also checks the recorded list against the module set the Bazel graph says is linked, which catches a module that is linked but absent from the embedded list.

### Agent mode (`health-validation serve`)

`serve --address 127.0.0.1:8080` exposes `VerdictService.Evaluate` and
`GET/POST /verdict` on one plaintext TCP port. The listener accepts only numeric loopback IPs.
`toolkit/app/evaluation.go` is the shared `run`/`serve` core: architecture discovery,
check selection, collection, and aggregation run once per request. Configuration
and host backends are process-lifetime state. `serve` accepts the same node,
cadence, execution-context, config, and Xid journal flags as `run`; API request
fields opt into active diagnostics with `include_active` and override node/cadence/context defaults and node-wide Xid time bounds
(`xid_from` / `xid_to`, timestamps at microsecond precision, window `(from, to]`) for that request only. Config is
loaded at startup; restart to reload it.

Agent collection is serialized. The transport admits at most 32 in-flight
requests across HTTP and gRPC by default; overload returns HTTP 429 / gRPC
RESOURCE_EXHAUSTED without collection or metrics publication. Slots remain held
through response delivery and metrics publication. `collection_timeout_seconds` bounds each source
call. `--request-timeout` separately bounds admission and evaluation, including
waiting for admission (default 2m), but excludes HTTP request decoding and
response writing. It must exceed the source timeout; allow time for sequential
sources and verdict production. Client cancellation propagates through
the collection bridge. `collect.WithCallTracking` tracks underlying
calls that outlive watchdogs; admission stays closed until those calls return,
so a timed-out native call cannot overlap the next collection. After tracking
finishes, agent mode releases NVML before reopening admission. Successful
release clears the cached instance, sensor, and inventory reader; the next
request opens fresh handles so idle serve does not block GPU resets. Client
cancellation alone keeps later callers waiting; each source's watchdog continues
independently until its callback returns. Once a source watchdog expires,
queued and new callers receive an UNKNOWN `collection_source_busy` verdict naming unfinished
sources and their call start times, with `retry_collection`. Preserve that
lifetime boundary when changing cancellation or shutdown handling.

Every produced verdict, including a CRITICAL discovery-failure verdict, is a
successful response. Invalid requests use gRPC INVALID_ARGUMENT / HTTP 400;
request deadlines use DEADLINE_EXCEEDED / HTTP 504; inability to produce a
verdict uses a server error. `serve` returns exit 0 for clean shutdown and 2 for
startup/server failure, independently of per-request verdict severity. A
liveness-only signal (`GET /healthz` and `grpc.health.v1`, failing once a source
call exceeds `--stuck-call-deadline`) bypasses admission and the in-flight
limit; no readiness endpoint is promised in v1.

The converter lives in `toolkit/verdictproto`; catalog must not import proto.
The wire contract mirrors the current schema **0.8**, including ordered
remediation sequences. Use `proto/verdictjson` for canonical HTTP JSON so
required empty containers and zero-valued enums/bools match one-shot JSON.
Dynamic `google.protobuf.Value` numbers that change numeric meaning through
double conversion are rejected rather than silently rounded. Unknown enum
values fail conversion.
Metrics publish best-effort only after a successful response is written and
retain the ManualReader/export-once/no-retry/timeout invariants of `run`.
See [docs/agent-mode.md](docs/agent-mode.md) for the operating contract and test
matrix. Keep agentkit experimental (v0); readiness remains a separate follow-up (liveness is not readiness).

### Conventions

**Comments** — Keep comments sparse and concise. Explain why a non-obvious constraint or decision exists; do not narrate code, restate names, or add boilerplate. Keep required Go doc comments factual and brief, and shorten or remove redundant comments when editing nearby code.

**Changelog** — `feat`, `fix`, `perf`, and `!` PRs need an entry under `## [Unreleased]` in `CHANGELOG.md` that links the PR (`/pull/<number>)`), checked by `.github/workflows/changelog.yml` through `tools/check_changelog.py`. Section meanings and exemptions are in [`CONTRIBUTING.md`](CONTRIBUTING.md#changelog). Use `!` and Breaking Changes only for a change to a public surface (the verdict JSON, CLI, check IDs, configuration, catalog Go API, or collection seams; see [`RELEASE.md`](RELEASE.md#compatibility)); list a PR's other changes under Changes, Features, or Fixes. When you add an entry, you have the PR number only after the PR exists.

**Commit and PR titles** — Conventional Commits (`type(scope): subject`), checked on every pull request by the `commit-lint` check. Only the PR title is checked; it is the subject that lands on `main`, and individual commit subjects are unconstrained. A leading capital is allowed (`fix: RDMA link-flap`); title-case and all-caps subjects are not. Any title whose first word is `Revert` or `revert` skips the check entirely. Rules live in `commitlint.config.js`, the type list and examples in `CONTRIBUTING.md`.

**Threshold governance** — `ThresholdCategory` controls whether operators can override a threshold: `DefaultThreshold` (overridable), `FixedThreshold` (never overridable, enforced at `OverrideSet` construction), `AdjustableThreshold` (overridable within bounds). Violations return `FixedThresholdError`.

**Threshold types and bounds** — every `ThresholdSpec` must declare a `ValueType` (`ThresholdInt64`, `ThresholdFloat64`, `ThresholdBool`, `ThresholdString`, `ThresholdStringList`); registration rejects one that does not. The type is declared rather than inferred because CEL is type-sensitive and a threshold may carry no `Value` at all (per-architecture-only, or `RequiredOverride`). `Catalog.Register` normalizes `Value`, each `PerArchitecture` entry, and the bounds to the declared type, and override resolution does the same for overrides, so a bare `1200` or a YAML integer reaches CEL as the declared type. A lossy conversion is an error, not a truncation.

`ValueMin`/`ValueMax` are optional inclusive bounds, independently settable, legal only on the numeric types, and applied to defaults, per-architecture values, and overrides alike; violations return `ThresholdValueError`. An `AdjustableThreshold` must declare at least one bound, since that category's promise of a tunable range is otherwise indistinguishable from `DefaultThreshold`. Bound a threshold only where an out-of-range value is unambiguously a mistake — upper-bound *tolerances* (`max_inactive_nvlinks`, `max_power_w`, …) deliberately carry a floor and no ceiling, because setting one very high is how an operator opts out of the alert.

**Enum handling** — all enums use the generic `marshalEnum[T]` / `unmarshalEnum[T]` helpers in `catalog/health/enum.go`. Follow the same pattern for new enums.

**Built-in collect sources** — `WithCollect` callers claim signals explicitly, so adding a built-in collect source or a signal to one is not a breaking change. When a built-in source starts producing a signal it did not before, note it under CHANGELOG Features, naming the source and signal, so a caller that replaces that source with claims can add the new signal; otherwise the built-in supplies it and the domain is read from both.

**Check dependencies** — `Dependencies` declares that another check's observed Critical or Unknown rule result explains this one's inability to collect. It is not a prerequisite relation: checks never read each other's results, so a dependency that did not run has no effect, and a dependent whose signals are readable always evaluates. Its only effect is naming the cause on a verdict for an entity this check could not read at all, which requires the collection errors to cover every signal the measurement carries. A dependent may declare architectures its dependency lacks, so the built-in edges only take effect on GB200/GB300 where `gpu_count` applies.

**BUILD files** — Gazelle manages `BUILD.bazel` files. After adding or removing `.go` files or changing imports, run `bazel run //tools/gazelle` to regenerate. Do not hand-edit dep lists that Gazelle owns.

**Example tests** — every `agentkit/examples/*` program keeps a `main_test.go` that runs its wiring (signal selection, sensor and catalog construction) without hardware under `bazel test //...`. Examples only fail at runtime against real sources, so CI's compile check alone misses a signal or check the example's sensors reject.

**PIE + lazy binding** — the repo sets `--@rules_go//go/config:linkmode=pie` and the hermetic LLVM toolchain hardcodes `-Wl,-z,relro,-z,now` into every link. Two adjustments keep this workable:

- `.bazel/golang.bazelrc` adds `--linkopt=-Wl,-z,lazy` under `build:ci` and `build:linux` (not globally). `-Wl,-z,now` would force `BIND_NOW` and require every dynamic symbol to resolve at load time; lld's last-wins rule for `-z now/lazy` means the trailing `-z,lazy` restores `BIND_LAZY`. `-z,relro` still applies (Partial RELRO), and cgo libraries with optional runtime deps (e.g. go-nvml expecting `libnvidia-ml.so.1` to be dlopen'd lazily) can now load on hosts that don't have those deps — critical for running the nvml tests on GPU-less CI. `-z` is an ELF-only flag that macOS's `ld64.lld` rejects, so the linkopt is **scoped to linux builds** (every linux build goes through `--config=ci`; native linux hosts pick it up via `build:linux`). Native darwin builds match neither config, so host tools like `bazel run //tools/gazelle` and `bazel run //tools/go -- mod tidy` link and run cleanly on macOS. (PIE linkmode routes even pure-Go tool binaries through the external C linker, which is why a *global* `-z,lazy` previously broke every darwin link.)
- `third_party/rules_go/0001-no-pie-in-normal-linkmode.patch` appends `-no-pie` to `extldflags` when rules_go is in `LINKMODE_NORMAL`. The hermetic clang driver defaults to `-pie`, but Go's compiler emits non-PIC object code in normal linkmode, and lld rejects the combination. This is needed for tool binaries built in normal linkmode (e.g. nogo, go_test helpers); PIE-linkmode production binaries are unaffected. The condition is on `go.mode.linkmode`, which isn't exposed to bazelrc, so it has to live in a rules_go patch.
- `third_party/rules_go/0002-no-coverage-in-go-link.patch` stops rules_go from adding `--coverage` to `extldflags` under `bazel coverage`. The flag makes clang link its profile runtime, which the hermetic LLVM toolchain does not ship, so every external Go link fails. The repo has no C code to instrument, and the flag is only added in coverage builds, so other builds are unchanged.

**Struct field alignment** — nogo's `fieldalignment` analyzer gates CI. When defining a new struct (production or test), order fields largest-first to reduce padding: pointer/slice/string/map → uint64/int64 → nested structs at their real size → uint32/int32 (and named enum types built on them) → uint16/int16 → uint8/bool. **But largest-first only minimizes _padding_.** nogo *also* enforces a second metric — pointer-scan bytes (the leading span the GC must scan for pointers) — which can require a small pointer-bearing field (a `string`, pointer, or slice header) placed *before* a larger pointer-heavy nested struct, i.e. the opposite of largest-first. When two orderings tie on size, this is what nogo flags, so treat largest-first as a starting point, not a guarantee.

The standalone tool is a convenient first pass but is **not authoritative** — it tracks a newer x/tools than the pinned nogo and can accept an ordering CI rejects (a plain darwin `bazel test` has likewise passed while CI's linux nogo failed on the same struct).

**Build it with the repo's Go toolchain, or it can't analyze this code.** The tool embeds the `go/types` of whatever Go built it; a binary built with an older Go rejects this module outright with `package requires newer Go version go1.27 (application built with go1.25)` and analyzes nothing. `go install` builds in x/tools' own module context, so it uses your default toolchain, not the repo's — pin it with `GOTOOLCHAIN` (matching the `go` directive in `go.mod`):

```shell
GOTOOLCHAIN=go1.27.5 go install golang.org/x/tools/go/analysis/passes/fieldalignment/cmd/fieldalignment@latest
~/go/bin/fieldalignment -fix ./...
```

The CI-equivalent check runs on Linux: `bazel test --config=ci --platforms=//build/platforms:linux_amd64 <target>` — run it on the **test** target holding the struct, since a struct in a `_test.go` file is only analyzed when its `go_test` builds (an image or library build won't catch it).

For `//go:build linux`-tagged files that also pull in cgo (e.g. `collect/source/nvml/`), local checking on darwin is not reliable — darwin's clang can't cross-compile linux cgo, so nogo never runs against these files locally and the tool errors out. When CI's nogo step rejects a struct in such a file, it prints a unified-diff patch in the failure log; apply it verbatim with `patch -p1 <<'EOF' … EOF` or by hand.
