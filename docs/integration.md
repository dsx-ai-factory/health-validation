# Integrating into a GPU cluster

You run a GPU cluster and want to use health-validation to gate and observe your
nodes. This guide takes you from "I want to use this" to "it's running in my
cluster": deploy it to nodes, run it at the right point in the workload
lifecycle, act on what it reports, collect results across the fleet, tune it for
your hardware, and add a check when the catalog lacks one.

## First, the mental model

health-validation is an **on-demand, node-local readiness gate**. Each evaluation
collects the current hardware/driver state of **one** node, evaluates it against
the check catalog, and produces one `NodeVerdict`. Choose either operating mode:

- `health-validation run` writes the verdict as JSON to stdout and exits.
- `health-validation serve` waits for HTTP or gRPC requests and returns a fresh
  verdict to each caller. It reuses backend objects and serializes
  collection, releasing its NVML instance between requests; it does not cache
  verdicts or schedule evaluations.

Neither mode streams measurements or performs cross-node correlation. See [Architecture](/health-validation/getting-started/architecture)
for the data flow. Two consequences shape everything below:

- **You choose when it runs.** There is no built-in scheduler. You wire it into
  your workload lifecycle (job prolog, pre-flight Job, timer).
- **You own fleet aggregation.** Each run reports one node; collecting and
  correlating verdicts across the fleet is your pipeline's job (see
  [Collecting results across the fleet](#collecting-results-across-the-fleet)).

The verdict is a **point-in-time snapshot** — hardware state changes, so run it
before every job dispatch (and, for conditions that arise mid-job like Xid
events or link degradation, periodically as well).

## 1. Deploy it to nodes

Build from source as a container image or a binary, depending on how your
nodes run workloads.

### Container image (Kubernetes, containerized runners)

Build the image from a source revision you have reviewed and selected for your
deployment. On a Linux build host, run these commands from the repository root:

```shell
bazel run --config=ci --platforms=//build/platforms:linux_amd64 \
  //toolkit/cmd/health-validation:health-validation.image.local_load
```

This builds and loads `health-validation:latest` into Docker. For ARM64 nodes,
use `//build/platforms:linux_arm64`. Build for the architecture of the nodes
where the image will run. The local `latest` tag refers to your own build.

For tarball export, version stamping, and builds from macOS, see the
[Developer Guide](developer.md#building-container-images-from-source).
For Kubernetes, tag and push your build to a registry you control, then use that
image reference in your manifests.

The image carries the CLI on an Ubuntu base — **not** the NVIDIA driver,
`journalctl`, or DCGM. Different check domains need different host resources mounted in;
running with the wrong flags makes the affected checks report an **error
verdict** (CRITICAL/UNKNOWN), so a misconfigured run is loud, never silently
wrong.

Use the provided wrapper, which bind-mounts the host's `journalctl` binary and
DCGM client library (`libdcgm.so.4`), with their shared-library dependencies,
as well as the journal resources, and runs on the host network:

```shell
scripts/health-validation-run.sh health-validation:latest \
  --node-id "$NODE_NAME"
```

This requires the host and container base OS to have compatible glibc ABIs.
For a uniform fleet that is normally the case. The following `docker run`
example also supplies the `rdma_topo` requirements, which the wrapper does not
provide. It assumes rootful Docker without user-namespace remapping:

```shell
docker run --rm \
  --gpus all \
  --network host \
  --pid host \
  --cap-add=SYS_ADMIN \
  -e NVIDIA_DRIVER_CAPABILITIES=utility \
  -e LD_LIBRARY_PATH=<directory of the host's libdcgm.so.4> \
  -v /run/log/journal:/run/log/journal:ro \
  -v /var/log/journal:/var/log/journal:ro \
  -v /etc/machine-id:/etc/machine-id:ro \
  --mount type=bind,source=/run/systemd/journal/socket,target=/run/systemd/journal/socket,readonly \
  -v /usr/bin/journalctl:/usr/bin/journalctl:ro \
  -v <journalctl ldd dependencies, one -v per .so, excluding libc/libpthread/libm> \
  -v <host libdcgm.so.4 path>:<same path>:ro \
  -v <libdcgm.so.4 ldd dependencies, as for journalctl> \
  -v <host-python3-binary>:/usr/bin/python3:ro \
  -v <host-python3-stdlib>:<same-path>:ro \
  -v <host-rdma_topo>:/usr/local/bin/rdma_topo:ro \
  health-validation:latest \
  run --node-id "$NODE_NAME" --execution-context OPERATOR_INFRA
```

- `--gpus all -e NVIDIA_DRIVER_CAPABILITIES=utility` gives NVML the GPUs and the
  `libnvidia-ml.so.1` it needs — required for `gpu_count` and `nvlink_*`. Keep
  it `all`: a scoped subset makes `gpu_count` fire CRITICAL on visibility, not
  health, and the hostengine, which sees every GPU on the node, would report
  GPUs that NVML in the container cannot.
- `--network host`, the `libdcgm.so.4` mounts, and `LD_LIBRARY_PATH` let the
  CLI load the DCGM client and reach the host's DCGM hostengine on
  `localhost` — required for `gpu_average_power_draw`, `gpu_power_limit`,
  `gpu_performance_state`, `gpu_sensor_throttle`, and `nvlink_fabric`. Without them
  those checks
  report a collection failure. The node must run `nv-hostengine`.
- `--pid host` lets `gpu_compute_apps` see compute processes that other
  containers or the host run. NVML omits processes outside the caller's PID
  namespace, so without it a leftover process passes unnoticed.
- The journal, machine-id, `journalctl`, and its shared-library mounts are
  required for both `gpu_xid_*` and `rdma_linkflap_fatal`; without them the
  journal-backed checks report a collection failure rather than a false PASS.
- The journald socket mount is needed when `run --config` overrides
  thresholds: each override is recorded in the host journal, and the run exits
  `2` if it cannot be. A read-only bind still lets the tool send entries.
  Leave it out when you pass no overrides; `collect` does not need it.
- The Python and `rdma_topo` mounts supply the check's runtime dependencies.
  `--cap-add=SYS_ADMIN` provides the required PCI configuration access.
  Use absolute paths for a compatible Python installation, and mount its
  shared-library dependencies as for `journalctl`. Missing dependencies result
  in a collection failure.

The wrapper includes the complete mount set for journal-backed checks;
`gpu_xid_*` and `rdma_linkflap_fatal` need a systemd journal on the host. The
Xid and link-flap reads run `journalctl --output=json --output-fields=MESSAGE`,
which needs systemd 236 or later; without a readable kernel journal for the
current boot, `gpu_xid_*` and `rdma_linkflap_fatal` return collection-failure
verdicts. Neither falls back to `/dev/kmsg`, whose ring buffer cannot show
that nothing was logged in the window.

The three `ib_fabric_*` checks read the host's InfiniBand sysfs by default on
B200, GB200, B300, GB300, and VR. If the deployment intentionally has no
RDMA devices, list the three fabric check IDs in `disabled_checks`.

`ib_port_state` is experimental, so it runs only once the config enables it (see
[Experimental checks](#experimental-checks) below). When it does, it reads
`/sys/class/infiniband`, which the container sees
through the host's sysfs without extra mounts, and examines every NVIDIA HCA
there (PCI vendor `0x15b3`), not only `mlx*`-named ones; other vendors' and
software RDMA devices are not checked. Selection reads each device's own
`device/vendor` file, which physical and SR-IOV virtual functions have; mlx5
scalable functions (auxiliary-bus subfunctions) carry no vendor file of their
own and are not checked, though their parent function is. Finding no ports is
a collection failure, not a skip: the check assumes the run sees the node's
RDMA devices, which holds on a bare-metal host, in a container or Kubernetes
worker on host sysfs, and in a VM with HCAs or SR-IOV VFs passed through. A
deployment without InfiniBand, or a tenant guest with no RDMA device assigned,
leaves the check unenabled, or lists it in `disabled_checks`. The three
`ib_fabric_*` checks run by default and report UNKNOWN when no port is found,
so that deployment lists them in `disabled_checks` as well.

The `rdma_topo` check requires access to the host PCI topology. To run it,
pass `--execution-context OPERATOR_INFRA` to `run` or `serve` (`collect` does not
filter by execution context). The check is skipped in the default `TENANT_GUEST`
context.

The `rdma_topo` sensor runs `rdma_topo check` with automatic mode detection.
It requires the tool on `PATH`, its Python runtime, and full read access to host
PCI configuration space (Linux requires `CAP_SYS_ADMIN` in the initial user
namespace, preserved when launching the tool). Missing PCI read permissions and
read failures reported by the tool are collection errors. Confirmed findings are
retained when collection fails; errors are reported separately. See the [upstream help](https://github.com/linux-rdma/rdma-core/blob/master/kernel-boot/rdma_topo).

### Static binary (bare metal, Slurm)

Build the binary from source. The NVML backend needs cgo and NVML, so build on
a Linux GPU host:

```shell
go build -o health-validation ./toolkit/cmd/health-validation
./health-validation run
```

See [Developer Guide](developer.md) for the canonical Bazel build (the
production artifact is built with `bazel build`, which pins the toolchain and
link flags).

The binary links NVML via cgo, so it is a Linux artifact and needs the NVIDIA
driver and `libnvidia-ml` on the host at runtime (and `journalctl` on
PATH for Xid checks). The GPU power, power-limit, pstate, and throttle checks,
and `nvlink_fabric`, read DCGM through the DCGM 4 client library
(`libdcgm.so.4`, from the DCGM package). `run` and `collect` connect to the
DCGM hostengine (`nv-hostengine`, listening on `localhost` unless
`HV_DCGM_ADDRESS` names another address). When none answers, they start DCGM
inside the process for that run instead, unless `dcgm_mode: standalone` is set
or the node shows signs of another engine (see [DCGM modes](#dcgm-modes)).
Embedded DCGM needs root with `CAP_SYS_PTRACE`, as a root shell on the host
has, because the checks before the start read PID 1's `/proc` entries.
`serve` always needs a running hostengine. If no DCGM is reachable or the
library is missing, those checks report a collection failure, never a PASS; the
binary does not fall back to NVML for them. To install DCGM 4 and start the
`nvidia-dcgm` service that runs `nv-hostengine`, follow NVIDIA's
[DCGM Getting Started guide](https://docs.nvidia.com/datacenter/dcgm/latest/user-guide/getting-started.html)
(supported platforms,
[installation](https://docs.nvidia.com/datacenter/dcgm/latest/user-guide/getting-started.html#installation),
and
[post-install](https://docs.nvidia.com/datacenter/dcgm/latest/user-guide/getting-started.html#post-install)
steps). For the DCGM and driver releases the checks need, see
[DCGM and driver compatibility](compatibility.md). For a hostengine run by the GPU Operator, see [DCGM modes](#dcgm-modes). Place the binary on each node (config-management, image bake, or a
shared mount) alongside any override config (below).

### Local verdict service

For a long-running process, use `health-validation serve`. The same image and
host resources described above apply. Keep GPU visibility, sysfs, and journal
access equivalent to `run`; a listening server alone does not prove that its
collectors can read the node. Start with:

```shell
health-validation serve --address 127.0.0.1:8080 --execution-context OPERATOR_INFRA
```

Then call `GET /verdict` or POST per-request overrides. Every produced verdict,
including CRITICAL and architecture-discovery failure, is a successful response.
Read `overall_severity`; process exit codes report only service startup/shutdown.
See [Agent mode](/health-validation/operating/agent-mode) for complete curl,
container, and systemd examples, deadline and concurrency behavior, and metrics
publication. A caller or scheduler still decides when to request a verdict.

## 2. Wire it into the workload lifecycle

`run` is one-shot; a scheduler decides *when*. Common integrations:

### Slurm — drain on a bad verdict

Gate dispatch in a **prolog** and re-check in an **epilog**. Exit `2` means the
tool couldn't run; exit `1` means a CRITICAL/UNKNOWN verdict, and the JSON on
stdout gives the reason:

```bash
#!/bin/bash
# /etc/slurm/prolog.d/health-validation.sh
node="$SLURMD_NODENAME"
verdict=$(/opt/health/health-validation run --node-id "$node" --config /etc/health/overrides.yaml)
code=$?

if [ "$code" -eq 2 ]; then
  echo "health-validation could not run" >&2
  exit 1                                    # fail the prolog
fi
if [ "$code" -ne 0 ]; then                  # CRITICAL / UNKNOWN
  sev=$(echo "$verdict" | jq -r '.overall_severity')
  scontrol update nodename="$node" state=drain reason="health-validation:$sev"
  exit 1
fi
# Optionally ship $verdict to your fleet sink here (see §4), then:
exit 0
```

`WARNING` exits `0` by default — if you want to drain on WARNING or on
partial coverage, inspect `overall_severity` / `skipped_checks` in the JSON
rather than trusting the exit code alone.

### Kubernetes — pre-flight Job or periodic DaemonSet

There is no Helm chart or operator yet; you assemble it from the image:

- **Pre-flight per node:** a `Job` (pinned to a node via `nodeSelector`/affinity)
  that runs the image with one of the journal access arrangements below; a
  non-zero exit fails the Job, which your admission/gating flow reads.
- **Periodic:** a `DaemonSet` (or per-node `CronJob`) that runs on a timer and
  writes the verdict to stdout, where your cluster logging picks it up. Reflect
  a bad verdict onto the node with a taint or a `NodeCondition` via your own
  controller/`node-problem-detector` custom plugin — health-validation reports;
  acting on the report is your controller's job.

The NVIDIA device-plugin allocation must expose all node GPUs to the pod for
`gpu_count` and `nvlink_*`. The pod also needs what the Docker wrapper adds for
the GPU checks:

- `hostNetwork: true`, so the CLI reaches the node's DCGM hostengine on
  `localhost` (`gpu_average_power_draw`, `gpu_power_limit`, `gpu_performance_state`,
  `gpu_sensor_throttle`).
- The host's `libdcgm.so.4`, and every non-glibc dependency reported by
  `ldd <host libdcgm.so.4 path>`, mounted read-only at the same paths, with
  `LD_LIBRARY_PATH` set to the library's directory. Pointing
  `LD_LIBRARY_PATH` into a host-root mount such as `/host` instead is safe
  only when that directory holds DCGM's libraries alone. DCGM packages
  install into the system library directory, where the loader would then
  take every library from the host, glibc included.
- `hostPID: true`, so `gpu_compute_apps` sees compute processes outside the
  pod.

Without the first two, the DCGM-backed checks report collection failures.
Journal-backed checks (`gpu_xid_*` and
`rdma_linkflap_fatal`) need one of these arrangements:

1. **Explicit read-only hostPaths (least host exposure).** Mount the host's
   journal directories, `/etc/machine-id`, `journalctl`, and every non-glibc
   dependency reported by `ldd $(command -v journalctl)` at the same paths in
   the container. With threshold overrides, also mount the journald socket
   `/run/systemd/journal/socket` (`hostPath` type `Socket`). This is the
   Kubernetes equivalent of
   `scripts/health-validation-run.sh`; it requires no change to the image. The
   dependency paths are host-specific, so this profile is described rather
   than represented by a portable manifest below.
2. **Read-only host root plus a `journalctl` chroot shim (simpler operations).**
   Mount the host root at `/host` read-only. Put an executable named
   `journalctl` ahead of `/usr/bin` in the container's `PATH` that contains:

   ```sh
   #!/bin/sh
   exec /usr/sbin/chroot /host /usr/bin/journalctl "$@"
   ```

   The health-validation binary continues to run in the container; only its
   `journalctl` child processes use the host filesystem. The shim must be
   supplied by a small image overlay or another executable volume: the stock
   image deliberately does not include `journalctl`. Run this pod as UID 0
   with `SYS_CHROOT`; the shim needs no `nsenter` or `privileged`. It covers
   only `journalctl`: the CLI still loads `libdcgm.so.4` through the mounts
   above.
   With threshold overrides, also mount `/run/systemd/journal/socket` as its
   own `hostPath` (type `Socket`) at the same path: the binary, not the shim,
   writes the audit entries.

Both options use `hostPath`, `hostNetwork`, and `hostPID`, which Kubernetes Pod
Security Baseline and Restricted policies prohibit. Keep every hostPath read-only, place this
workload only in an operator-approved namespace, and grant no broader host
access than needed. The chroot option exposes the whole host filesystem
read-only, so prefer explicit mounts where that policy boundary matters.

#### Security context and check coverage

An operator-approved namespace here means one allowed to use `hostPath`,
`hostNetwork`, and `hostPID`; it does **not** mean the pod needs `privileged: true`. The intended profiles are:

| Profile | Host access and security context | Checks with complete coverage |
| --- | --- | --- |
| Docker wrapper | Read-only journal, machine-id, `journalctl`, `libdcgm.so.4`, and their `ldd` dependencies; `LD_LIBRARY_PATH`; `--gpus all` and `NVIDIA_DRIVER_CAPABILITIES=utility`; host network and PID namespaces; no `--privileged` or extra capabilities. | All stock CLI checks except `rdma_topo`, provided the container sees all node GPUs and the node runs `nv-hostengine`. |
| Kubernetes explicit mounts | The same read-only paths and `LD_LIBRARY_PATH` as the wrapper. `hostNetwork: true`, `hostPID: true`, `runAsUser: 0`, `allowPrivilegeEscalation: false`, and `capabilities.drop: ["ALL"]`; no added capabilities or `privileged`. | All stock CLI checks except `rdma_topo`, provided the pod requests all node GPUs through the NVIDIA device plugin and the node runs `nv-hostengine`. |
| Kubernetes host-root chroot | Read-only `/` hostPath at `/host`, plus the shim above, plus the `libdcgm.so.4` mounts and `LD_LIBRARY_PATH` of the explicit profile. The same settings as explicit mounts, except add `SYS_CHROOT`. No `privileged`, `SYS_ADMIN`, or `nsenter`. | All stock CLI checks except `rdma_topo`, provided the pod requests all node GPUs through the NVIDIA device plugin and the node runs `nv-hostengine`. |
| GPU access but no usable host journal | GPU allocation only, or a journal mount/chroot that `journalctl` cannot read. | Checks outside the journal can run; `gpu_xid_*` and `rdma_linkflap_fatal` return collection-failure verdicts rather than PASS. |
| GPU access but no DCGM | No host network, no `libdcgm.so.4`, or no `nv-hostengine` on the node. | Checks outside DCGM can run; `gpu_average_power_draw`, `gpu_power_limit`, `gpu_performance_state`, `gpu_sensor_throttle`, and `nvlink_fabric` return collection-failure verdicts rather than PASS. |

The image runs as root by default. An explicitly non-root Docker user or pod
may be viable only when its host-mapped UID/GID has journal-read permission;
that setup is deployment-specific and should be validated before relying on
journal-backed checks. CPU/NUMA checks need no elevated privilege, but observe
the sysfs view supplied by the container runtime.

The following is a complete chroot-profile example. Replace the image, target
node, GPU count, and `libdcgm.so.4` path with values for your fleet. The GPU limit must equal the
node's full GPU count: a smaller allocation intentionally makes `gpu_count`
report CRITICAL.

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: health-validation-journalctl-shim
data:
  journalctl: |
    #!/bin/sh
    exec /usr/sbin/chroot /host /usr/bin/journalctl "$@"
---
apiVersion: batch/v1
kind: Job
metadata:
  name: health-validation-preflight
spec:
  backoffLimit: 0
  template:
    spec:
      nodeName: <target-node-name>
      restartPolicy: Never
      hostNetwork: true
      hostPID: true
      # Keep cluster DNS (e.g. for a metrics endpoint) on the host network.
      dnsPolicy: ClusterFirstWithHostNet
      containers:
        - name: health-validation
          image: <registry>/health-validation:<tag>
          args: ["run", "--node-id=$(NODE_NAME)"]
          env:
            - name: NODE_NAME
              valueFrom:
                fieldRef:
                  fieldPath: spec.nodeName
            - name: PATH
              value: /opt/host-journalctl:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
            - name: NVIDIA_DRIVER_CAPABILITIES
              value: utility
            - name: LD_LIBRARY_PATH
              value: <directory of the host's libdcgm.so.4>
          resources:
            limits:
              nvidia.com/gpu: <all-gpus-on-node>
          securityContext:
            runAsUser: 0
            allowPrivilegeEscalation: false
            capabilities:
              drop: ["ALL"]
              add: ["SYS_CHROOT"]
          volumeMounts:
            - name: host-root
              mountPath: /host
              readOnly: true
            - name: journalctl-shim
              mountPath: /opt/host-journalctl
              readOnly: true
            # Add one such mount per non-glibc `ldd` dependency of libdcgm.so.4.
            - name: libdcgm
              mountPath: <host libdcgm.so.4 path>
              readOnly: true
      volumes:
        - name: host-root
          hostPath:
            path: /
            type: Directory
        - name: journalctl-shim
          configMap:
            name: health-validation-journalctl-shim
            defaultMode: 0555
        - name: libdcgm
          hostPath:
            path: <host libdcgm.so.4 path>
            type: File
```

For periodic operation, use the same container, security context, environment,
host namespaces, and volumes in a `DaemonSet`, replace `nodeName` with a fleet `nodeSelector` or
affinity rule, and run the one-shot command in a loop:

```yaml
apiVersion: apps/v1
kind: DaemonSet
metadata:
  name: health-validation
spec:
  selector:
    matchLabels:
      app: health-validation
  template:
    metadata:
      labels:
        app: health-validation
    spec:
      hostNetwork: true
      hostPID: true
      dnsPolicy: ClusterFirstWithHostNet
      containers:
        - name: health-validation
          image: <registry>/health-validation:<tag>
          command: ["/bin/sh", "-c"]
          args:
            - |
              while true; do
                /health-validation run --node-id "$NODE_NAME"
                sleep 15m
              done
          # Copy env, resources, securityContext, and volumeMounts from the Job.
      # Copy volumes from the Job, then add nodeSelector/affinity and tolerations
      # appropriate for the nodes being validated.
```

### Standalone / timer

A `cron` entry or `systemd` timer running `health-validation run` and piping
stdout to your log shipper is a complete integration for non-scheduler fleets.

> **Cadence note.** Omit `--cadence` to apply no cadence filter. Active checks
> require `--include-active`. Pass `--cadence=CONTINUOUS|PROLOG|MAINTENANCE`
> to run checks whose declared cadence covers that window (Continuous
> ⊂ Prolog ⊂ Maintenance); checks outside it are reported as
> `CADENCE_MISMATCH` skips. A job-time run that must not evaluate Prolog checks
> uses `--cadence=CONTINUOUS`.

> **Execution context.** `run` defaults to `--execution-context=TENANT_GUEST`,
> which suits a tenant VM, container, or Kubernetes worker. On the host OS or a
> privileged control-plane VM, pass `--execution-context=OPERATOR_INFRA` so
> checks that need full hardware access are not skipped
> (`SIGNAL_UNAVAILABLE_DEPLOYMENT_MODEL`).

## 3. Read and act on the verdict

Two signals, coarse then precise.

**Exit code** (for shell gating): `0` = PASS/INFO/WARNING, `1` =
CRITICAL/UNKNOWN, `2` = the tool could not produce a verdict (config/backend/
collection/audit/output failure — stdout is empty, error on stderr). It does **not**
distinguish CRITICAL from UNKNOWN or INFO from WARNING.

**The JSON `NodeVerdict`** (for anything precise) — a versioned contract you can
validate against the published
[JSON Schema](https://github.com/dsx-ai-factory/health-validation/blob/main/catalog/health/node-verdict.schema.json):

- **`catalog_version`** — the catalog module compiled into the producer. Compare
  this with the version your integration expects when you need to confirm that
  a check-logic or default-threshold fix was present. Custom checks, overrides,
  and disabled checks do not change this value.
- **`overall_severity`** — the authoritative level, ordered `PASS` < `INFO` <
  `WARNING` < `UNKNOWN` < `CRITICAL`. Gate on this, not only the exit code.
- **`recommended_action`** — what to do. `NodeVerdict.recommended_action`
  contains the node-level remediation sequence selected from eligible failing
  checks, and each check result retains its own recommendation. The field
  is present **only when a node-level sequence is available** and
  **omitted entirely** otherwise, including for healthy verdicts and findings
  that require monitoring but no remediation. Treat its absence as "no
  node-level sequence" and inspect `check_results` for per-check monitor
  states before deciding what to do. When present it has the form
  `{operational_state, remediation_actions}`, for example
  `{"operational_state":"drain","remediation_actions":["reset_gpu","restart_os","service_required"]}`.
  - `operational_state` is the scheduling signal: `drain` removes the node
    from scheduling; `monitor` keeps it in service. Only `CRITICAL` and
    `UNKNOWN` results may recommend `drain`. Any severity may recommend
    `monitor`; CRITICAL and UNKNOWN verdicts still exit `1`. `ready`
    recommendations are omitted.
  - `remediation_actions` is an **ordered sequence** of remediation steps,
    which may accompany `drain` or `monitor`. Execution may require
    maintenance prerequisites. Feed the steps to your remediation engine
    in order. Its entries are an open string set, not a
    closed enum: this repo's checks use `reset_gpu`, `restart_os`,
    `service_required`, and others, and a custom catalog may add its own. Treat
    an unrecognized value as an opaque step, not an error.
  - Among eligible recommendations, the node-level sequence is selected by
    `drain` over `monitor`, then higher severity, then by comparing each
    sequence step's documented action rank in order. Remaining ties use
    check ID, then action names as a stability fallback for repeated check IDs.
    Actions absent from the ranking, including `hold`, `stop_p2p_traffic`, and custom
    actions, share the lowest rank. Walk `check_results` for the full
    remediation picture, and re-run the whole suite after every attempted
    step. See [Remediation Actions](/health-validation/operating/remediation)
    for the complete ordering and action catalog.
- **`affected_components`** / **`severity_by_domain`** — which domain failed, and
  which checks failed in it. Each check is listed once with the entities that
  failed it, so you route (GPU vs NVLink vs Xid) without re-parsing every result.
- **`check_results`** — per-check `severity`, `messages`, `observed_values`, and
  the resolved `thresholds` (with `overridden`), for the human-readable why.
- **`condition_scope`** (on each check result) — how far the detected condition
  reaches: `NODE`, `DOMAIN` (the NVLink domain shared with peer nodes), or
  `CLUSTER` (the network fabric beyond the node). Route escalation on this
  instead of inferring it from the check ID. A result whose measurement could
  not be collected reports `NODE`, so it never sends you off-node on no evidence.
  Entries in `skipped_checks` carry the declared value, so gate on `skipped`
  first.
- **`skipped_checks`** — checks that did **not** run, with a `skip_reason`
  (`THRESHOLD_UNCONFIGURED`, `CHECK_DISABLED`, `SENSOR_MISSING`, …).
  `SENSOR_MISSING` is the one to alert on: a whole domain reported nothing, so
  those checks were never assessed — distinct from `CHECK_DISABLED` or
  `SIGNAL_UNAVAILABLE_ARCHITECTURE`, which are deliberate. Skip *count* is not
  a coverage signal, since most skips are by design; if coverage matters to
  your gate, filter `skipped_checks` on `skip_reason`.

Set `--node-id` to your scheduler/inventory identifier (it defaults to the
hostname) so the verdict correlates with the rest of your fleet data.

## 4. Collecting results across the fleet

The tool is deliberately node-local — it does **not** aggregate. Fleet
visibility is a pipeline you build around it, and the design makes that easy:
every run emits one schema-stable JSON object carrying `catalog_version`,
`node_id`, `timestamp`, and `overall_severity`.

A workable pattern:

1. **Capture** stdout at the point of invocation — the Slurm prolog, the K8s
   Job/DaemonSet (container stdout), or the timer.
2. **Ship** it to a central sink: your cluster logging stack (Elasticsearch/
   Loki/Splunk), an object store keyed by `node_id`+`timestamp`, or a database.
   The JSON validates against the published schema, so ingestion and indexing
   are mechanical.
3. **Aggregate/query** there: index on `node_id`, `overall_severity`,
   `affected_components[].category`, and `check_results[].check_id` to answer
   "which nodes are draining and why," "which checks fire most across the
   fleet," and "how `skipped_checks` reasons trend."

Because a verdict is a point-in-time snapshot, store each run rather than
overwriting — the history is what turns per-node gating into fleet insight.

If you want to keep the raw node-local measurements and evaluate them
elsewhere, run `health-validation collect` instead of `run`. It emits the
sensor readings as an `ObservationBatch` (protojson) with no verdict, so ship
and store it the same way as a verdict. `collect` validates threshold overrides
in its config but applies none and records none; health-validation does not
record overrides applied when you evaluate the batch elsewhere.

### Pushing metrics to a collector

Shipping the JSON is the complete record; publishing metrics is the cheap
summary that feeds dashboards and alerts. Enable it in the config file:

```yaml
metrics:
  enabled: true
  endpoint: http://127.0.0.1:44318
```

The full metric set, the resource attributes, and the severity-ordinal encoding
are documented in the [README](https://github.com/dsx-ai-factory/health-validation/blob/main/README.md#publishing-metrics). Two properties
matter for integration: publishing never changes the verdict or the exit code —
a dead collector is a logged warning, not a failed health check — and the JSON
verdict is written to stdout before the push, so your capture step in the
pipeline above is unaffected by collector latency.

### Warnings on stderr

`run` and `collect` log one warning to stderr for each distinct source,
operation, and error category that times out or fails as a whole, such as an
unreachable hostengine, an unreadable journal, or unreadable CPU sysfs. One
source can log more than one line when different operations fail. A node-wide
sensor reports every failure on the node, so one failed read there, such as the
NUMA node count, also warns while the other CPU reads succeed:

```
level=WARN msg="collect source failed; degrading to errored observations" sensor=gpu.dcgm source=dcgm operation=... category=... error=...
```

A timeout logs `collect source timed out; degrading to errored observations`.
`sensor` is the collect sensor and `source` the library or reader that failed.
The verdict carries the same failure on every check that source feeds, so the
warning is for diagnosis; alert on the verdict. Errors on individual GPUs are
not logged, even when one error repeats on every GPU, such as a failed DCGM
field watch; only the verdict reports them.

#### Publishing metrics from a container

The wrapper, the `docker run` invocation, and the Kubernetes profiles above use
host networking so the CLI can reach the DCGM hostengine, so
`http://127.0.0.1:44318` reaches a collector listening on the node's loopback.
A Kubernetes collector reached by a service DNS name also works, provided the
pod keeps `dnsPolicy: ClusterFirstWithHostNet`.

Without host networking (for example, a run where the DCGM-backed checks are
disabled), `127.0.0.1` inside the container is the *container's* own loopback:
the collector never receives anything, and the only symptom is a warning line
on stderr. Then either:

1. **Point at a routable address.** If the collector listens on a node IP or a
   cluster service, use that. In Kubernetes this is usually a collector
   DaemonSet reached through `status.hostIP` or a service DNS name.
2. **Publish to the host gateway.** Add
   `--add-host=host.docker.internal:host-gateway` to the run invocation and set
   `endpoint: http://host.docker.internal:44318`. The collector must be
   listening on an address reachable from the bridge network, not only on
   `127.0.0.1`.

## 5. Tune thresholds for your fleet (overrides)

Most checks carry thresholds you can override per node-class with a YAML config,
passed via `--config` (or mounted into the container). Each `checks.<id>.<param>`
becomes a threshold override, coerced to the threshold's declared type:

```yaml
# /etc/health/overrides.yaml
checks:
  gpu_count:
    expected_gpu_count: 8          # your node class has 8 GPUs
```

Governance rules:

- **Default thresholds** are overridable (e.g. `expected_gpu_count`).
- **Required-override** thresholds have no usable default: until you supply one,
  the check **skips** with `skip_reason: THRESHOLD_UNCONFIGURED`. Configure these
  per node-class.
- **Fixed thresholds** can never be overridden; an attempt is rejected.

Maintain one config per node-class (GB200 vs H100, expected GPU counts) and
select it at invocation. To turn a check off entirely, list it under `disabled_checks:` in the config
(or use `catalog.WithDisabledChecks` when embedding the library). It then
appears in `skipped_checks` with `skip_reason: CHECK_DISABLED`.

### Experimental checks

Checks with `maturity_level: experimental` are off by default and are reported
as skipped with `skip_reason: CHECK_DISABLED`, with a `skip_detail` that says they
are experimental. Turn them on
in the config with `experimental.enabled: true` (all of them) or by naming them
under `experimental.checks:`. They then count toward `overall_severity` and the
exit code like any other check. `enabled: true` also covers experimental checks a
later release adds, so name the checks if an upgrade should never start running
a new one. When embedding the library, use `catalog.WithExperimentalChecks` or
`catalog.WithAllExperimentalChecks`.

### Audit trail for overrides

Each `health-validation run` records every threshold override from its config
in the host's systemd journal, one entry per override, before it runs the
checks. That includes overrides on disabled or skipped checks. Nothing is
written when the config has no overrides, when the config is invalid, or when
the architecture cannot be discovered, and `collect` writes nothing. Entries
stay if the run later exits `2`. If an entry cannot be written, or a value
contains a newline, the run exits `2` with nothing on stdout.

`health-validation serve` records its configured overrides once before opening
the listener, without GPU discovery. Its audit `ORIGINAL_VALUE` uses the
architecture-independent catalog default (`null` when no such default exists).
Architecture-specific originals remain in each verdict's
`thresholds[].original_value`. An audit failure exits `2`; driver availability
is evaluated on each request and does not prevent the service from starting.

Each entry carries:

| Field | Value |
| --- | --- |
| `CHECK_ID`, `THRESHOLD_NAME` | The overridden threshold. |
| `ORIGINAL_VALUE` | For `run`, the catalog value for the node's architecture; for `serve`, the architecture-independent default. JSON `null` when no such default exists. |
| `OVERRIDE_VALUE` | The value from the config, as JSON. |
| `PROVENANCE` | Who authored the check: `nvidia` for built-ins. |
| `PRIORITY` | `5` (notice). |
| `__REALTIME_TIMESTAMP` | When journald received the entry; set by journald, not the tool. |

Read them with:

```shell
journalctl MESSAGE_ID=e5a478e586994730854b18982d557053 -o json
journalctl -t health-validation
```

Entries carry no run or verdict ID, so matching them to a verdict by host
(`_HOSTNAME`) and time is approximate when runs overlap or a failed run left
entries.

health-validation only sends entries to journald's socket and never opens the
journal files for writing, so it cannot alter or remove an entry once written.
This does not protect entries from host root. To detect tampering, enable
Forward Secure Sealing with `journalctl --setup-keys`, keep the verification key
it prints off the host, and check with `journalctl --verify --verify-key=KEY`.
journald can also drop an entry after accepting it, for example under rate
limiting or when its storage is full.

## 6. Add a check the catalog doesn't have

A check is **data**, not code: a `CheckDefinition` with required signals, a CEL
rule, threshold governance, and a recommended action, evaluated by a generic
engine. Two paths:

- **Contribute it upstream** (it belongs in the shared catalog): add signals to
  the domain measurement, write the `CheckDefinition` factory, and register it in
  `builtinChecks()`. The full flow — classification, CEL pattern, tests, and the
  build gates — is in [`AGENTS.md`](https://github.com/dsx-ai-factory/health-validation/blob/main/AGENTS.md) ("Adding a check" / "Adding a
  sensor for a new domain"). Contributions are not yet open externally; see
  [`CONTRIBUTING.md`](https://github.com/dsx-ai-factory/health-validation/blob/main/CONTRIBUTING.md).
- **Keep it private** (proprietary thresholds or signals you won't upstream):
  import the `catalog`/`health` packages, author your `CheckDefinition`s with
  `Provenance: health.Private`, and register them alongside the built-ins without
  forking. The catalog routes a measurement to your check when they share a
  `Category` and the measurement carries the check's `RequiredSignals`; validate
  that coupling in tests with `catalog.CheckSignalUniqueness` and
  `Catalog.CheckCoverage`. [Extending the Catalog](/health-validation/operating/extending) is the full
  walkthrough — measurement, signals, the private `CheckDefinition`, wiring a
  backend, and tests.

Either way, the durable surface is the **catalog** (check definitions and the
evaluation engine) and the collection seams (`WithCollect`,
`WithCollectAdapters`, `WithChecks`, `GPUAdapter`, `CollectAdapter`,
`collect.Sensor`) and the `app.New`, `App.Run`, and `App.Close` lifecycle they
need; the rest of the toolkit's collection wiring is a reference
implementation and may change. See the
[compatibility policy](https://github.com/dsx-ai-factory/health-validation/blob/main/RELEASE.md#compatibility).

## Shared raw collection library

Use the `github.com/dsx-ai-factory/health-validation/collect`
module when you need raw observations rather than a catalog verdict.
`collect.Sensor` keeps the same `ID`, `Signals`, and `Measure(ctx, ...OpOption)`
interface. The packages below collect and normalize source data; they do not
apply thresholds, infer health, remediate, write an event database, or schedule
future collection. `agentkit/server` can serve registered sensors without
coupling them to the toolkit's check catalog.

### Families and constructors

Package paths in this table are relative to `…/health-validation/collect/`.
Several families share the NVML sensor and its caller-owned instance.

| Family | Raw data | Constructor |
| --- | --- | --- |
| GPU inventory and telemetry | Structured GPU inventory; temperature, power, framebuffer memory, utilization, clocks, and device metadata | `sensors/nvml.New(inst)`; request inventory with `collect.WithGPUInventory()` |
| GPU memory reliability | ECC modes and counts by location and lifetime; row-remapper counts and native status | `sensors/nvml.New(inst)` |
| NVLink and fabric | Link count and common speed; per-link state, error counters, speed, and capability results; P2P status per ordered GPU pair; fabric state, status, identity, and health fields | `sensors/nvml.New(inst)` |
| GPU processes | Compute-process membership, process count, framebuffer use, and host process name/state | `sensors/nvml.New(inst)` or explicit diagnostic options with `NewWithOptions` |
| Linux processes | Current process state, name, boot/start identity, and visible process totals/state counts | `sensors/process.New(fsys)` |
| Host memory, CPU, and resources | Memory and BPF JIT bytes; CPU topology, cumulative mode times and load; kernel file handles, visible descriptors, and task counters | `sensors/memory.New(fsys)`, `sensors/cpu.New(fsys)`, `sensors/host.New(fsys)` |
| Block devices and filesystems | Block identity, metadata, size and parents; mount metadata and eligible filesystem capacity | `sensors/disk.New(fsys, ...source/disk.Option)` |
| FUSE | Connection waiting/background/congestion counts and mount correlation | `sensors/fuse.New(fsys, ...source/fuse.Option)` |
| PCI | PCI address, vendor/device/class identity, driver, bound module, raw ACS, and current/maximum link speed, width, and generation | `sensors/pci.New(fsys)` |
| `rdma_topo` | ACS and IOMMU group findings and invocation evidence | `sensors/rdmatopo.New(nil)` |
| Persistent crash records | Live and archived pstore paths, text or base64 content, hashes, and root provenance | `sensors/pstore.New(fsys)` or `NewWithRoots(fsys, roots...)` |

GPM profiling is a separate, opt-in NVML sensor:
`sensors/nvml.NewGPM(inst, sampleDuration, metricIDs...)`. The duration must be
**greater than 100 milliseconds**. It takes two native samples and retains
`sample_started_at` and `sample_ended_at`; its percentage signals are not DCGM
profiling ratios. Do not add it to routine collection unless the sampling cost
and interval are appropriate for your application. The existing DCGM,
InfiniBand, and kernel-message sensors remain separate source adapters.
GPM holds the process-wide NVML gate across both samples, the configured wait,
and sample cleanup to prevent shutdown from invalidating live samples. Serialize
it with ordinary NVML collection, `Refresh`, and `Shutdown`, including calls on
another instance in the same process. Overlapping source calls return `ErrInUse`,
which sensors report as unavailable observations. A collection timeout does not
release the gate before native work and frees finish.
Clock-event queries use the legacy throttle-reason API before driver 535.
`gpu.memory.frame_buffer.used_ratio` matches DCGM's `Used / (Total - Reserved)`
definition; legacy NVML and unified-memory fallbacks that do not report reserved
memory emit unsupported rather than `Used / Total`.
Chassis serial is reported only from platform-info version 2. The pinned NVML
binding requests version 1, so that field currently reports unsupported rather
than presenting rack GUID bytes as a chassis serial.

### DCGM modes

The DCGM release a library caller needs depends on which signals it requests;
see [DCGM and driver compatibility](compatibility.md#the-collect-library-and-extended-catalogs).

`source/dcgm` has two constructors. Each returns the same `*dcgm.Source`, so
the DCGM sensor emits the same signals in both modes:

- `NewStandaloneSource(StandaloneOptions{...})` connects to a running
  `nv-hostengine`. `Endpoints` lists addresses in order of preference, each
  with `IsSocket` set when it is a Unix socket path; each new connection uses
  the first that answers. An empty list defaults to `localhost`. The `Address`
  and `IsSocket` options are deprecated and become a one-entry list. It never
  starts DCGM itself. When no hostengine answers, DCGM retries the connect for
  about 5 seconds per address and then reports `DCGM_ST_CONNECTION_NOT_VALID`.
  That retry runs inside the first source call, so the collection timeout must
  cover it for every address in the list.
- `NewEmbeddedSource(EmbeddedOptions{...})` starts DCGM inside the process on
  its first collection and shuts it down on `Close`. It never checks for
  another DCGM engine on the node; the caller must.

The source never picks a mode or falls back from standalone to embedded. That
choice belongs to the caller. Use embedded sources only in short-lived,
one-shot processes; a
long-running agent should use a standalone hostengine. NVIDIA recommends one
hostengine per node, because two hostengines managing the same GPUs keep
separate state and can issue conflicting watches
([nv-hostengine reference](https://docs.nvidia.com/datacenter/dcgm/latest/reference/command-line-reference/nv-hostengine.html#host-engine-state-and-restarts)).

DCGM also reports `DCGM_ST_CONNECTION_NOT_VALID` for a hostengine that is running
but unreachable, so a failed connect does not prove that no engine runs. The
`agentkit/examples/scan-one-off-evaluate` example uses standalone mode by
default. With `--dcgm-mode=embedded`, it checks for another engine first and
exits with an error, without starting DCGM, when the process runs outside the
host PID namespace, when it cannot read `/proc/1/comm`, or when an
`nv-hostengine`, `dcgm-exporter`, or `dcgmi` process is running. A non-root run cannot read
`/proc/1/comm` when `/proc` is mounted with any `hidepid` value, unless it has
`CAP_SYS_PTRACE` or, for `hidepid=1` or `2`, belongs to the mount's `gid=`
group. `dcgm-exporter` embeds DCGM unless it is given a remote hostengine
(`DCGM_REMOTE_HOSTENGINE_INFO` or `-r`), and `dcgmi diag` can start an embedded
engine. `--dcgm-address` and `--dcgm-socket` apply only to standalone mode;
combining them with `--dcgm-mode=embedded` is an error.

With `dcgm.enabled` set (the Helm chart default is off), the GPU Operator runs
`nv-hostengine` in the `nvidia-dcgm` DaemonSet and points `dcgm-exporter` at
it. That pod has its own network namespace unless `dcgm.hostNetwork` is set, so
`localhost:5555` on the host does not reach it. Standalone mode with the default
address reports `DCGM_ST_CONNECTION_NOT_VALID`, and embedded mode refuses
because the check finds the pod's `nv-hostengine`. Use standalone mode with
`--dcgm-address` set to an address that reaches the pod, such as its pod IP.

The `health-validation` CLI connects to `localhost` by default. Set
`HV_DCGM_ADDRESS` to an ordered, comma-separated list of hostengine addresses,
each a `host:port`, `unix:<path>`, or `unix://<path>`. Every new connection, at startup and after a
lost connection, tries them in order and uses the first that answers. This
covers the GPU Operator's service name changing between modes, for example
`HV_DCGM_ADDRESS=nvidia-dcgm:5555,nvidia-dcgm-dra:5555`. A single address works
as before. An invalid list fails every DCGM-backed check with an error naming
the variable. `scan-one-off-evaluate` takes the same list in `--dcgm-address`;
`--dcgm-socket` still marks a single plain address as a socket but cannot be
combined with a list or a `unix:` entry.

When no hostengine answers, `run` and `collect` start DCGM inside the process
for that run and stop it when the command ends. They do so only when all of
these hold, and otherwise report the failed connect as before:

- `dcgm_mode` is `auto`, the default. `dcgm_mode: standalone` turns the
  fallback off.
- `HV_DCGM_ADDRESS` is not set. A configured hostengine that does not answer is
  a failure.
- No `nvidia-dcgm.service`, `dcgm.service`, or `cuda-dcgm.service` unit is
  enabled on the host, in `/etc`, `/run`, `/usr/lib`, or `/lib` under
  `systemd/system`, read through `/proc/1/root`. Such a node expects its own
  hostengine, which may be stopped or still starting. A unit directory that
  cannot be read also refuses.
- The engine check above passes. It runs again after the start, in case a
  hostengine came up at the same time.
- No other `health-validation` run holds embedded DCGM. Runs share a lock, the
  abstract unix socket `@health-validation-dcgm-embedded`, so overlapping runs
  cannot both start an engine. The lock reaches only runs in the same network
  namespace, so a run outside the host network namespace, or one that cannot
  read PID 1's, refuses.
- `__DCGM_DBG_FILE` is not `-`.
- The process can read PID 1's `/proc/1/root` and `/proc/1/ns/net`. When PID 1
  holds every capability, as systemd does, that takes `CAP_SYS_PTRACE`. The
  container profiles above drop it, so they refuse and need `nv-hostengine` on
  the node.

Every check that reads DCGM then carries the message `collected through
embedded DCGM: no DCGM hostengine answered`. When the fallback did not give a
working engine, it carries one that says so instead: `embedded DCGM not
started: REASON`, `embedded DCGM failed to start: REASON`, `embedded DCGM
started, then stopped: REASON`, or `embedded DCGM is still in its first native
call: REASON`. A check that could not collect adds the message to its
`measurement unavailable: ` entry instead, so it keeps one message. Published
metrics carry the resource attribute `health_validation.dcgm_mode`: `embedded`,
or `standalone` when the run opened a hostengine session, even one that did not
answer. A run that opened no DCGM session leaves it out. `collect` output has no
verdict, so it only logs the choice on stderr. The connect retry, the checks,
and the embedded start all run inside one collection call, so keep
`collection_timeout_seconds` at 30 or more. `serve` keeps its DCGM source for
the life of the process, so it never starts embedded DCGM. Embedded DCGM inside
a container is untested.

The check cannot see DCGM embedded in any other process. The example has no
lock, so do not overlap its one-shot runs on a node. When PID 1 holds every
capability, a run that can read it under `hidepid` sees every process: root is in
the mount's default `gid=0` group for `hidepid=1` or `2`, and `hidepid=4` shows
PID 1 only to a run with `CAP_SYS_PTRACE`.

Every mode loads `libdcgm.so.4`, which the `health-validation` container image
does not include. In standalone mode, the loaded `libdcgm.so.4` must be the same
DCGM version as the hostengine; otherwise every call fails with "API version
mismatch". Embedded mode also loads `libnvidia-ml.so.1` into the process;
standalone mode does not. If NVML does not load, embedded DCGM still starts but manages no GPUs, so the DCGM
sensor reports every signal as no value with reason `NO_TARGETS` ("No GPUs
detected") and the cause appears only in the DCGM log. Keep one DCGM source
open per process: sources share one DCGM connection and its field watches, so
closing one stops the field updates the others read. A process runs DCGM in one
mode, and a source of the other mode reports `NOT_CONFIGURED`. A collection timeout
stops the wait, not the native call. Until it returns, later source calls
return `ErrInUse`, which sensors report as unavailable observations, and
`Close` returns `ErrInUse` instead of waiting. A DCGM start that fails after
loading `libdcgm.so.4` keeps the library loaded until the process exits; DCGM
stays initialized until a later source starts and closes as the last open DCGM
source. A failed embedded start reports `DCGM_ST_INIT_ERROR`. libdcgm writes the
cause to the DCGM log when it can write that file, and prints some causes to
stderr as well.

Embedded DCGM writes ERROR-level logs to `/var/log/nv-hostengine.log`. Set
`__DCGM_DBG_FILE` to another path and `__DCGM_DBG_LVL` to change the level. A
run that cannot write the file loses these logs without an error. Do not set
`__DCGM_DBG_FILE` to `-`, which sends DCGM logs to stdout, where the example
writes its JSON. The CLI refuses embedded DCGM when it is set.

### Register and collect

Register only the sources your service needs, before it handles requests:

```go
import (
    "github.com/dsx-ai-factory/health-validation/agentkit/server"
    "github.com/dsx-ai-factory/health-validation/collect/sensors/cpu"
    "github.com/dsx-ai-factory/health-validation/collect/sensors/host"
    "github.com/dsx-ai-factory/health-validation/collect/sensors/memory"
)

func rawServer() *server.Server {
    service := server.New()
    service.Register(cpu.New(nil), memory.New(nil), host.New(nil))
    return service
}
```

For direct calls, `collect.WithSignalID(ids...)` selects canonical definitions.
An unknown ID is an error; `collect.WithSignalID()` selects nothing and does no
source I/O. `collect.WithCycle(cycle)` supplies collection identity, start time,
and the collection timeout. Direct calls on file-backed sensors do not require
an explicit cycle. Native calls and
blocking acquisitions retain their own admission gates: a timeout stops the
wait, not an active kernel or cgo call. Reuse the source and sensor; do not
create replacements to bypass a gate. Close a caller-owned NVML instance only
after its outstanding calls finish.
The agentkit server and one-shot collection example request GPU inventory from
the ordinary NVML and DCGM sensors and retain both source-labelled snapshots
in the returned batch. Other sensors do not receive the inventory option.

### Identity, values, and outcomes

Canonical definitions live in `collect/signals`; source adapters and sensors
reuse them. Observations use typed targets rather than names encoded into
opaque JSON values:

- `ProcessRef`: boot ID, PID, and process start ticks; PID alone is not identity.
- `GpuProcessRef`: a `GpuRef` and a `ProcessRef`.
- `BlockDeviceRef`: kernel major and minor numbers.
- `MountRef`: boot-scoped mount namespace and kernel mount ID, not the mount path alone.
- `PCIRef`: PCI address, including domain, bus, device, and function.
- `FuseConnectionRef`: boot ID and connection ID.
- `PstoreRecordRef`: record path and SHA-256 of the bytes read.

These extend the existing node, GPU, NVLink endpoint, ordered GPU-pair,
InfiniBand, and kernel-record targets. Inventory remains structured in
`ObservationBatch.inventory`; inspect each GPU entry's `field_errors` before
treating an absent attribute as unattempted or unsupported.

Unsigned counts and byte values use `Value.uint_value`, exposed in Go as
`observation.Value_UintValue`. Protobuf JSON encodes `uint64` values as decimal
**strings**, for example `{"uintValue":"18446744073709551615"}`. Preserve the
string or parse it with an unsigned 64-bit integer type. A JSON number or
JavaScript `Number` can lose precision. Units remain part of each canonical
definition; do not assume every memory or clock signal uses the same unit.

Inspect the outcome before reading the value. `CollectionError` distinguishes
permission, parse, timeout, unsupported, and source failures. `NoValue` records
successful collection with no target or no supported value. Neither outcome
is a healthy zero. In particular, denied `/proc/vmallocinfo` reads are failures,
and NVML unavailable-memory sentinels are not byte measurements.

### Process and filesystem exposure

Process names use `/proc/<pid>/comm` by default. Full command lines are an
explicit GPU-process diagnostic option:
`nvml.WithProcessCmdlineDiagnostics(true)` with `nvml.NewWithOptions`.
Command lines can contain credentials or other sensitive arguments; restrict
access and retention before enabling them. Reads are bounded, report
truncation, and can still block in the kernel. No sensor reads process
`environ`. Process collection reports current membership and state, not
historical per-process utilization. CPU activity reports cumulative mode
seconds, not percentages synthesized from earlier runs. `/proc/stat` requires
the original user, nice, system, and idle fields; a truncated aggregate row
reports a parse error. Later mode fields are kernel-dependent: an absent
selected field reports unsupported, while a present malformed field reports
a parse error independently of other selected fields.
Non-UTF-8 process names or command-line bytes report a parse error instead of
making the batch unencodable. Diagnostic truncation preserves complete UTF-8
characters within the byte limit.

File-backed constructors accept an `fs.FS`; `nil` means `os.DirFS("/")`.
An injected filesystem must expose paths relative to that root, such as
`proc/meminfo` or `sys/class/block`. A container's root, PID view, and mount
namespace are not automatically the host's. Align those views explicitly;
otherwise process counts and mount identity describe the visible namespace.
Kernel file handles count file descriptions; descriptor totals count visible
per-process descriptor entries, which can reference the same description.

Disk capacity is separate from filesystem metadata. An injected `fs.FS` does
not implicitly call live-host `statfs`. Supply `source/disk.WithHostRoot(root)`
or an explicit `WithStatfs` callback for capacity. When the native capacity root
is not `/`, you must also supply `source/disk.WithMountPID(pid)`. This option
selects `proc/<pid>/mountinfo` and `proc/<pid>/ns/mnt` in the supplied filesystem.
Verify that the selected process uses the same mount view as the capacity root.
PID 1 is not automatically the host process; the collector makes no such assumption.
Without an explicit PID, metadata uses `proc/self`, and alternate-root native
capacity returns an unsupported acquisition error rather than mixing views.
The `WithStatfs` caller owns identity alignment with the injected mount records;
the collector does not compare synthetic records with live-host mount IDs.

The default mount namespace combines the boot ID with the selected process's
mount-namespace inode. Use `WithNamespace` for a view that cannot provide those
identities, with equivalent boot/reuse scope. FUSE accepts its own
`source/fuse.WithMountPID(pid)` and `source/fuse.WithNamespace` options for
correlation. Keep mount metadata, namespace identity, and capacity in one view.

On Linux, native capacity checks the opened descriptor's `STATX_MNT_ID` against
the enumerated mount ID before calling `Fstatfs` on that same descriptor. A
replacement or mismatched mount view returns an unavailable acquisition error,
without attaching capacity to the old target. If the kernel or platform cannot
provide this identity, native capacity returns an unsupported error. Injected
capacity callbacks remain usable on other platforms.

Capacity acquisition permits only known local filesystem types. It skips
autofs, FUSE, network filesystems, unknown types, and stacked mounts with an
ambiguous path; their metadata can still be collected. Native capacity paths
are confined to the configured root. The statfs gate remains held until a
timed-out syscall finishes. FUSE collection reads the control filesystem and
mount metadata; it does not probe files inside a FUSE mount or write `abort`.
Ramfs has no capacity accounting and is skipped. A native filesystem reporting
zero capacity blocks returns an unsupported outcome, not a zero-byte capacity.
Disk text and archived pstore paths that are not valid UTF-8 report parse errors.

PCI addresses retain domain-qualified identity, including four- to eight-digit
domains used by VMD devices. ACS traversal preserves raw registers and follows
placeholder capabilities without interpreting them as health policy.

FUSE correlation uses the kernel `dev_t` identity, `(major << 20) | minor`,
so both anonymous-device FUSE mounts and block-device `fuseblk` mounts match
their control connections. Bind mounts remain separate correlations. A connection
with no mounts in the selected view returns an empty string for each correlation
list. `NO_TARGETS` is source-scoped and means no visible control connections.

Pstore scans `sys/fs/pstore` and `var/lib/systemd/pstore` by default, with
bounded record reads and no deletion. `NewWithRoots` accepts other relative
record directories. Its observation timestamp is the **scan time**, not the
crash time; a persistent record can come from an earlier boot. Use its content
and path/hash identity without inventing a crash timestamp.

---

For the JSON contract, see
[`catalog/health/node-verdict.schema.json`](https://github.com/dsx-ai-factory/health-validation/blob/main/catalog/health/node-verdict.schema.json);
for build/publish mechanics, [Developer Guide](developer.md); for the design,
[Architecture](/health-validation/getting-started/architecture).
