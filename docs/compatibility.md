# DCGM and driver compatibility

Health Validation reads part of its GPU domain from a DCGM hostengine and the
rest from NVML. This page says which DCGM releases and NVIDIA driver branches
the checks depend on, what happens on a release that is too old, and which
combinations have actually been validated.

The requirements below come from this repository's code and from NVIDIA's DCGM
and datacenter-driver documentation. They are not a tested guarantee: see
[Validated combinations](#validated-combinations).

## What needs DCGM

| Check | Reads from DCGM | Everything else |
|---|---|---|
| `gpu_average_power_draw`, `gpu_power_limit`, `gpu_performance_state`, `gpu_sensor_throttle` | Board power, requested and enforced power limits, performance state, clock event reasons | |
| `nvlink_fabric` | Fabric Manager status | NVLink links, P2P, and fabric health come from NVML |
| `dcgm_health_*` (experimental) | DCGM's passive-health report | |
| Every other check | Nothing | NVML, sysfs, or the system journal |

With the hostengine unreachable or `libdcgm.so.4` missing, the DCGM-backed
checks report a collection failure (UNKNOWN), never a PASS, and the binary does
not fall back to NVML for them. See
[Integrating into a GPU cluster](integration.md#1-deploy-it-to-nodes) for
installing DCGM 4.

## Two versions matter

A DCGM deployment has two components with separate versions:

- **The client library**, `libdcgm.so.4`, loaded into the Health Validation
  process. Health Validation links NVIDIA's `go-dcgm` bindings, which load this
  library by its `.so.4` name. DCGM 3 and earlier cannot be used.
- **The hostengine**, `nv-hostengine`, which may be a different release (a
  hostengine run by the GPU Operator, or on another host reached through
  `HV_DCGM_ADDRESS`).

Field availability and health-watch behavior are properties of the
**hostengine**. A recent client library does not make an older hostengine
evaluate something it does not support.

## Minimum DCGM release

Health Validation does not yet check either version at startup, so a release
that is too old shows up as per-signal collection errors, not as a single clear
message. [Issue #417](https://github.com/dsx-ai-factory/health-validation/issues/417)
tracks evaluated prerequisites, including a minimum hostengine version, and
[issue #354](https://github.com/dsx-ai-factory/health-validation/issues/354)
tracks reporting a missing DCGM 4 installation as a skip instead of a
collection failure.

What the code requires today:

| Requirement | DCGM release | Notes |
|---|---|---|
| DCGM 4 client library | any 4.x | `libdcgm.so.4` |
| Field IDs read by the five stock DCGM-backed checks | 4.0.0 or later | Verified by comparing each field ID against NVIDIA's `dcgm_fields.h` at 4.0.0, 4.1.1, 4.2.3, 4.3.1, 4.4.2, 4.5.0, 4.5.3, 4.6.0 and 4.7.0. This shows the IDs exist; it does not show the hostengine populates them for every GPU model. |
| `dcgm_health_gpu_recovery_*` checks | 4.5.0 | Earlier hostengines accept the driver health watch without evaluating it, so these checks read PASS without having looked. |
| `HV_DCGM_ADDRESS` entries | any 4.x | `host:port` and `unix:<path>` use the older connect call. Library callers that pass a `tcp://`, `unix://` or `vsock://` connection string need 4.5.0. |

Newer fields are isolated so that an older hostengine rejecting one fails only
that group of signals, not the stock checks:

| Signal group | Field | First DCGM release with the field ID |
|---|---|---|
| Fabric health mask | `DCGM_FI_DEV_FABRIC_HEALTH_MASK` (174) | 4.4.0 |
| Extended NVLink error counters | `DCGM_FI_DEV_NVLINK_EFFECTIVE_*` (1218, 1219) | 4.2.3 (4.1.1 lacks it; 4.2.0–4.2.2 not checked) |
| C2C link replay errors | `DCGM_FI_DEV_C2C_LINK_REPLAY_ERROR_TOTAL` (1401) | 4.2.3 (4.2.0–4.2.2 not checked) |
| Compute utilization | `DCGM_FI_DEV_GPU_UTIL_RATIO` (1613) | 4.7.0 (4.6.1 lacks it) |

None of these groups feeds a stock check's verdict; they appear in `collect`
output.

## GPU architecture support

DCGM only reports a GPU it recognizes. The table gives the first DCGM release
whose release notes name the architecture. A hostengine older than the listed
release may not report that hardware at all.

| Architecture | First release naming it | Source |
|---|---|---|
| A100, H100, H200 | 4.0.0 | DCGM 4 supports all datacenter GPUs from Kepler on |
| B200 | 4.1.1 | Individual SKUs were added through 4.5.3 |
| B300 | 4.4.0 | |
| GB300 | 4.4.0 | Some SKUs in 4.4.2 |
| GB200 | not determined | The release notes reviewed do not name a first release |
| Vera Rubin (VR) | 4.8.0 | PCI IDs listed in 4.8.0. 4.6.0 expanded NVLink coverage for Rubin-class link counts |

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

NVIDIA lists only long term support and production branches. The NVML-backed
checks follow whichever driver the node runs.

## Validated combinations

No DCGM release and driver branch pairing has been recorded as validated for
Health Validation yet. Until it is, treat the tables above as the requirements
the code and NVIDIA's documentation imply, not as a support commitment.

A validation entry should record the DCGM hostengine release (`dcgmi --version`),
the client library release, the driver version (`nvidia-smi`), the GPU model,
the Health Validation release, and the result of `health-validation run` on the
node, including any `skipped_checks` and UNKNOWN results.

| DCGM hostengine | Driver | GPU | Health Validation | Result |
|---|---|---|---|---|
| | | | | |

## Related

- [Integrating into a GPU cluster](integration.md): installing DCGM 4 and
  running the hostengine.
- [DCGM modes](integration.md#dcgm-modes): standalone and embedded sources for
  library callers.
- [FAQ](faq.md): reading `skipped_checks` and collection failures.
