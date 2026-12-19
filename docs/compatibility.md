# DCGM and driver compatibility

Health Validation reads part of its GPU domain from DCGM and the rest from
NVML. This page says which DCGM releases and NVIDIA driver branches
the checks depend on, and separates what the `health-validation` binary needs
from what the `collect` library and a catalog extension can need.

The requirements below come from this repository's code and from NVIDIA's DCGM
and datacenter-driver documentation. Support is defined by the requirements
documented on this page; Health Validation does not publish a matrix of tested
DCGM and driver combinations.

## Two audiences, two requirements

DCGM requirements differ between the `health-validation` binary and the
`collect` library it is built on. DCGM watches a group of fields (a "signal
family") only when a signal in that group is requested, so the DCGM release a
deployment needs depends on which signals the program asks for.

### The `health-validation` binary

The stock binary, built from this repository with the built-in catalog and no
extensions, requests these DCGM signals and no others:

| Check | DCGM signals requested | Signal family |
|---|---|---|
| `gpu_average_power_draw`, `gpu_power_limit` | Board power draw, requested and enforced power limits | `power` |
| `gpu_performance_state` | Performance state | `power` |
| `gpu_sensor_throttle` | Hardware, thermal and power-brake slowdown (from clock event reasons) | `throttle` |
| `nvlink_fabric` | Fabric Manager status | `fabric` |
| `dcgm_health_*` (experimental, off by default) | DCGM's passive-health report, a separate DCGM API | not a field watch |

Every other check reads NVML, sysfs, or the system journal. NVLink link, P2P
and fabric-health state come from NVML, not DCGM.

Every field in the three families above has an ID in DCGM 4.0.0 or later, so
**the stock binary needs DCGM 4.x**: `libdcgm.so.4` on the node, and a
hostengine to talk to or the embedded fallback below. Two additions apply:

- the experimental `dcgm_health_gpu_recovery_*` checks need **4.5.0** when you
  enable them, and
- the GPU architecture must be known to the DCGM release that answers (see
  [GPU architecture support](#gpu-architecture-support)).

`run` and `collect` connect to a hostengine first. When none answers, they start
DCGM inside the process for that run, from the same `libdcgm.so.4`, unless the
config sets `dcgm_mode: standalone`, `HV_DCGM_ADDRESS` is set, or the node shows
signs of its own engine. So the release that matters for a one-shot run on a
node without a hostengine is the installed `libdcgm.so.4`. `serve` never starts
embedded DCGM and always needs a running hostengine. The conditions are in
[DCGM modes](integration.md#dcgm-modes).

With no DCGM reachable, or `libdcgm.so.4` missing, the DCGM-backed checks report
a collection failure (UNKNOWN), never a PASS, and the binary does not fall back
to NVML for them. Every check that reads DCGM says in its message when it ran on
embedded DCGM or why embedded DCGM was not started.

### The `collect` library and extended catalogs

`collect/sensors/dcgm` exposes more signals than the binary requests. A caller
that adds an adapter or a check reading one of them makes DCGM watch that
signal's family, and inherits that family's minimum release:

| Signal family | Signals | Minimum DCGM release |
|---|---|---|
| `power`, `throttle`, `utilization`, `memory`, `inforom`, `pcie`, `nvlink`, `fabric` | Power, clocks, violation durations, copy utilization, framebuffer, ECC, row remapping, InfoROM, PCIe replays, NVLink throughput and DL error counters, Fabric Manager status | 4.0.0 |
| `thermal` | Temperatures, slowdown threshold, margin | 4.1.1 (`DCGM_FI_DEV_GPU_TEMP_MARGIN_CELSIUS`) |
| `nvlink_errors` | Effective and symbol BER, effective errors, and the other 12xx counters | 4.2.3 |
| `c2c` | NVLink-C2C replay errors | 4.2.3 |
| `fabric_health` | Fabric health mask (field 174) | 4.4.x (absent in 4.3.1, present in 4.4.2) |
| `compute_utilization` | GPU compute utilization ratio (field 1613) | 4.7.0 |

Release numbers come from comparing field IDs against NVIDIA's
`dcgm_fields.h` at 4.0.0, 4.1.1, 4.2.3, 4.3.1, 4.4.2, 4.5.0, 4.5.3, 4.6.0 and
4.7.0, and from DCGM's release notes. An ID being present shows the hostengine
recognizes the field; it does not show it reports data for every GPU model.

Each family is watched on its own, so an older hostengine rejecting one family
fails only that family's signals and leaves the others intact. A library caller
should still declare the highest minimum among the families it requests, and a
catalog extension that needs a newer family needs that release on every node it
runs on, even though the stock binary does not.

The same applies to connecting: library callers that pass a `tcp://`,
`unix://` or `vsock://` connection string need **4.5.0**. The binary's
`HV_DCGM_ADDRESS` entries (`host:port`, `unix:<path>` and `unix://<path>`) use
the older connect call and work on any 4.x hostengine.

## Two versions matter

A DCGM deployment has two components with separate versions:

- **The client library**, `libdcgm.so.4`, loaded into the Health Validation
  process. Health Validation links NVIDIA's `go-dcgm` bindings, which load this
  library by its `.so.4` name. DCGM 3 and earlier cannot be used.
- **The hostengine**, `nv-hostengine`, which NVIDIA describes as a thin wrapper
  around the same library.

Health Validation is also compiled against NVIDIA's `go-dcgm` bindings, at the
version pinned in this repository's `go.mod`. That version is build-time only:
it does not need to match the hostengine or the client library. A binary that
builds on this library should use the pinned version.

When DCGM is installed from NVIDIA's packages on the node, both come from one
installation and match. In embedded mode (`run` and `collect` with no hostengine
answering) there is no separate hostengine: the engine runs inside the process
from the same `libdcgm.so.4`, so the two cannot differ. They can differ when:

- the GPU Operator runs the hostengine in the `nvidia-dcgm` pod, at the release
  of the operator's image, while the Health Validation process loads
  `libdcgm.so.4` from a host mount or its own image;
- a container uses the host's `libdcgm.so.4` (as the wrapper script does) but
  the hostengine runs elsewhere; or
- `HV_DCGM_ADDRESS` names a hostengine on another host or pod.

Field availability and health-watch behavior are properties of the
**hostengine**, so a recent client library does not make an older hostengine
evaluate something it does not support. NVIDIA tolerates some client and
hostengine skew, and DCGM 4.7.0 added safeguards against memory errors with
mismatched pairs, but it advises upgrading clients and the hostengine together.

## Enforcement today

Health Validation does not yet check either version at startup, so a release
that is too old shows up as per-signal collection errors, not as a single clear
message. Likewise, a node with no usable DCGM reports a collection failure
(UNKNOWN) for the DCGM-backed checks, not a skip. That means `libdcgm.so.4` is
missing, or no hostengine answers and the embedded fallback is refused or
unavailable (always the case for `serve`). Inspect each check's error details to
tell a missing or too-old DCGM from a hardware fault.

## GPU architecture support

DCGM only reports a GPU it recognizes. The table gives the first DCGM release
whose release notes name the architecture. A hostengine older than the listed
release may not report that hardware at all.

| Architecture | First release naming it | Source |
|---|---|---|
| A100, H100, H200 | 4.0.0 | DCGM 4 supports all datacenter GPUs from Kepler on |
| B200 | 4.1.1 | Individual SKUs were added through 4.5.3 |
| B300 | 4.4.0 | |
| GB200 | 4.2.0 | Listed as "B200 (devId 2941)"; NVIDIA's driver names device ID `0x2941` GB200. NVLink 5 monitoring starts in 4.0.0, and 4.7.0 removed NVLink bit-error-rate diagnostic thresholds that failed healthy GB200 systems |
| GB300 | 4.4.0 | Some SKUs in 4.4.2 |
| Vera Rubin (VR) | 4.8.0 | PCI IDs listed in 4.8.0. 4.6.0 expanded NVLink coverage for Rubin-class link counts |

Sources: [DCGM release notes](https://docs.nvidia.com/datacenter/dcgm/latest/release-notes/changelog.html)
(per-release device and platform additions) and DCGM's
[supported platforms](https://docs.nvidia.com/datacenter/dcgm/latest/user-guide/getting-started.html#supported-platforms).
NVIDIA's [CUDA and architecture matrix](https://docs.nvidia.com/datacenter/tesla/drivers/cuda-toolkit-driver-and-architecture-matrix.html)
lists which driver branch last supports each GPU architecture.
The device ID to product name mapping comes from the
[open GPU kernel modules name table](https://github.com/NVIDIA/open-gpu-kernel-modules/blob/main/src/nvidia/generated/g_nv_name_released.h),
and DCGM's diagnostic SKU configuration
([`diag-skus.yaml.in`](https://github.com/NVIDIA/DCGM/blob/master/nvvs/diag-skus.yaml.in))
shows which device IDs a release recognizes. The 4.2.0 entry is the first
release whose notes or SKU configuration name `0x2941`; it is absent from the
4.1.1 SKU configuration. DCGM may enumerate and monitor a GPU through NVML
before it lists the device in its diagnostic configuration, so treat these
releases as when support is documented, not as a tested lower bound.

## Driver compatibility

NVIDIA does not publish a table pairing DCGM releases with driver versions. What
NVIDIA does state:

- DCGM is tested and designed to run with **NVIDIA datacenter drivers**.
  Other drivers, such as a developer driver, "could result in missing
  functionality."
- DCGM needs driver **R450 or later**.
- Each DCGM release is validated against the driver branches that are active
  when it is released.
- Install the DCGM package whose `-cuda<N>` suffix matches the CUDA major
  version of the installed driver (`nvidia-smi -q | grep 'CUDA Version'`). The
  `-cuda13` packages pair with driver 580 and later.
- On NVSwitch systems the Fabric Manager, NSCQ (Hopper and earlier) or NVSDM
  (Blackwell and later) package must match the driver **major** version. This
  affects `nvlink_fabric`.

Datacenter driver branches, from NVIDIA's lifecycle documentation as of
December 2026:

| Branch | Designation | End of life |
|---|---|---|
| R580 | Long term support | June 2028 |
| R595 | Production | March 2027 |
| R620 | Long term support | September 2029 |

Sources: DCGM's
[Getting Started guide](https://docs.nvidia.com/datacenter/dcgm/latest/user-guide/getting-started.html)
(datacenter drivers, R450 floor, `-cuda<N>` package choice, Fabric Manager,
NSCQ and NVSDM pairing), DCGM's
[product lifecycle policy](https://github.com/NVIDIA/DCGM/blob/master/docs/support_EOL.md)
(validation against active driver branches), and NVIDIA's
[supported drivers and CUDA toolkit versions](https://docs.nvidia.com/datacenter/tesla/drivers/supported-drivers-and-cuda-toolkit-versions.html)
(branch designations and end-of-life dates, which change over time).

NVIDIA lists only long term support and production branches. The NVML-backed
checks follow whichever driver the node runs.

## Related

- [Integrating into a GPU cluster](integration.md): installing DCGM 4 and
  running the hostengine.
- [DCGM modes](integration.md#dcgm-modes): standalone and embedded DCGM, and
  when the CLI starts embedded DCGM itself.
- [FAQ](faq.md): reading `skipped_checks` and collection failures.
