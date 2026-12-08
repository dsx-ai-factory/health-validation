# Extending the catalog with private checks

This guide is for **downstream consumers** who want to run their own hardware
health checks — proprietary thresholds, vendor-specific conditions, signals the
public catalog does not carry — *on top of* health-validation, without
forking it.

The pattern is: keep your consumer code in its own module that imports this one,
register your check definitions with the catalog, and supply the signals they
read. The snippets below are self-contained; nothing here requires changes to
health-validation itself.

## What is stable, and what is not

> [!IMPORTANT]
> **Build against the catalog and the collection seams.**
>
> - The **catalog** — the `catalog/health` vocabulary (`CheckDefinition`,
>   `Rule`, `ThresholdSpec`, the `Measurement` interface, the enums) and the
>   `catalog` registry/evaluation engine — is the extension surface. Your check
>   definitions are data written against it.
> - The **collection seams** — `WithCollect`, `WithCollectAdapters`, `WithChecks`,
>   and `GPUAdapter` in `toolkit/app`, the `app.New`, `App.Run`, and `App.Close`
>   lifecycle they need, and `collect.Sensor`, its signal IDs, and the
>   `CollectAdapter` interface — are guaranteed under the
>   [compatibility policy](https://github.com/dsx-ai-factory/health-validation/blob/main/RELEASE.md#compatibility).
> - The rest of the **toolkit** collection wiring (the collect bridge, the
>   built-in adapters, the `toolkit.Collect` pipeline, and the rest of the
>   `app.App` builder) is a **reference implementation and may change.**

Put your *judgment* (what condition is unhealthy, at what threshold, with what
remediation) in check definitions, and read signals through the guaranteed
seams. Keep any other dependence on the collection wiring thin and localized
so it is cheap to follow when it changes.

## A check is data

A check is a `health.CheckDefinition` — no code, no hardware dependency. The
engine evaluates its CEL `Rules` against signal values a measurement supplies.

```go
package mychecks

import "github.com/dsx-ai-factory/health-validation/catalog/health"

func GPUClockCapped() health.CheckDefinition {
	return health.CheckDefinition{
		ID:          "gpu_clock_capped",
		Name:        "GPU Clock Capped",
		Description: "Flags a GPU whose sustained clock is pinned below the expected floor.",
		Category:    health.GPU,

		// The signals this check uses in its rule and message.
		RequiredSignals: []string{"gpu_id", "sm_clock_mhz"},

		ExecutionContexts: []health.ExecutionContext{health.OperatorInfra},
		Architectures:     []string{"H100", "GB200"},

		// Your checks stay yours: the engine honors this classification as
		// written. Use health.Private, the closest provenance for a definition
		// authored outside the public catalog; it excludes your checks from
		// canonical-only filters.
		Provenance: health.Private,

		// Operator-tunable threshold. FixedThreshold values cannot be overridden.
		// ValueType is mandatory; ValueMin/ValueMax are optional inclusive
		// bounds that an override must also satisfy.
		Thresholds: map[string]health.ThresholdSpec{
			"min_sm_clock_mhz": {
				Value:       int64(1200),
				ValueType:   health.ThresholdInt64,
				ValueMin:    int64(1),
				Category:    health.DefaultThreshold,
				Description: "Minimum acceptable sustained SM clock.",
				Unit:        "MHz",
			},
		},

		Rules: []health.Rule{
			{
				Expression:        "sm_clock_mhz < min_sm_clock_mhz",
				Severity:          health.Critical,
				Message:           "GPU ${gpu_id}: SM clock ${sm_clock_mhz} MHz below floor ${min_sm_clock_mhz} MHz.",
				RecommendedAction: health.GenericDrain(),
			},
		},
	}
}
```

Fields worth knowing:

- **`Category`** and **`RequiredSignals`** determine which measurements reach
  the check. Declare every signal the rules or messages use and any signals
  you want to collect and report alongside the result. Registration rejects
  an empty list or a blank name.
- **`Rules`** use CEL expressions with inputs from `RequiredSignals` and the
  check's thresholds. `Catalog.Register` compiles each expression against
  those names. Registration rejects invalid CEL, undeclared references, and
  result types that cannot yield a boolean. Dynamic result types are allowed.
  The evaluator checks that the actual result is boolean. The verdict takes
  the highest severity among matching rules. Every `${name}` placeholder in
  a message must name a required signal or threshold.
- **`Thresholds`** are operator-tunable by default. `FixedThreshold` values can
  never be overridden; `RequiredOverride` means the check skips until a fleet
  supplies a value. Every threshold must declare a **`ValueType`** — CEL
  comparisons are type-sensitive, so the type is declared rather than inferred
  from whichever value happens to be present, and registration rejects a
  threshold without one. `ValueType` also types operator overrides, including
  on a threshold whose only values live in `PerArchitecture`. **`ValueMin`** and
  **`ValueMax`** are optional inclusive bounds, legal on the numeric types
  only. A threshold name must differ from every name in `RequiredSignals`.
  When renaming a threshold, update the rules, messages, and operator
  overrides that use it. See [thresholds](#thresholds-types-and-bounds).
- **`RecommendedAction`**'s `RemediationActions` is an open `[]RemediationAction`
  (a string type, not a closed enum): use the `health.RemediationAction*`
  constants for steps NVIDIA's own catalog uses, or supply your own string for
  a remediation step specific to your extension. A downstream remediation
  engine should treat an unrecognized value as an opaque step, not an error.
- **`Provenance`**, `MaturityLevel`, and the other classification fields are
  passed through untouched. Use `health.Private`.
- **`ConditionScope`** records how far the detected condition reaches: `NodeScope`,
  `DomainScope`, or `ClusterScope`. It is `NodeScope` when omitted, so an existing
  check keeps its current meaning without change. Unlike the fields above it is
  not passed through untouched: a collection-failure verdict reports
  `NodeScope` whatever the check declares.

## Routing: how a measurement reaches your check

The engine feeds a measurement to a check when **both** hold:

1. they share a `Category`, and
2. the measurement's schema carries **every** one of the check's
   `RequiredSignals`.

Your check is then evaluated once per matching measurement (so a per-GPU check
yields one verdict per GPU). If no supplied measurement carries its required
signals, the check is skipped `NO_APPLICABLE_MEASUREMENT`. If its whole category
supplied no measurement, the check is skipped `SENSOR_MISSING`. Registration
declares that the sensor is expected. A completed run reports a result or a skip
for every registered check.

So a private check only does something if **some measurement in its category
carries its signals.** That is the real work of extending: getting your signals
onto a measurement.

Two invariants keep routing unambiguous. Enforce both in your tests:

- **Signal names are unique within a category.** Two measurement types in the
  same category must not share a signal name, or a check could match the wrong
  one. Assert with `catalog.CheckSignalUniqueness(measurements...)`.
- **Every check has a provider.** A check whose signals no measurement carries
  can never run. Assert with `cat.CheckCoverage(measurements...)`.

```go
if err := catalog.CheckSignalUniqueness(mygpu.Measurement{}, /* … */); err != nil {
	t.Fatal(err)
}
if err := cat.CheckCoverage(mygpu.Measurement{}, /* … */); err != nil {
	t.Fatal(err)
}
```

### One measurement per check and entity

A check may receive at most one measurement per entity. If two measurements
that feed the same check describe the same entity, evaluation returns a
`health.AmbiguousMeasurementError` (matching `health.ErrAmbiguousMeasurement`)
naming the check and entity, and produces no verdict. The CLI exits `2`. The
engine never picks one provider over another, so two providers for one GPU, or
one provider emitting a GPU twice, is a wiring fault to fix. This applies even
when the two measurements are different Go types.

A measurement's entity is its `health.EntityKey`:

| Your measurement | Key |
|---|---|
| Implements `health.EntityKeyed` | Whatever `EntityKey()` returns |
| Implements only `health.EntityIdentifier` | `health.VerifiedEntity(EntityID())`, or unidentified when the ID is empty (see below) |
| Implements neither (host-wide) | `health.NodeEntity()`: one per run, whatever node ID the producer recorded |

Implement `EntityIdentifier` on any type that describes one of several like
entities. If you don't, every instance is keyed as the node, and two of them
are rejected as duplicates. Implement `EntityKeyed` when your ID is not a
stable hardware identity:

- `health.ProvisionalEntity(source, slot)` is for an entity whose identity
  lookup failed, named by the slot its source enumerated. Both values are
  required, and NVML's slot 0 and DCGM's slot 0 are different keys. A
  provisional measurement must report a collection failure on every check it
  feeds, because nothing ties its values to a verified GPU.
- `health.SourceEntity(source)` is for a whole-source failure that names no
  entity. The same rule applies.

An unidentified key (an empty `EntityID()`, or a zero `health.EntityKey`) is
allowed only for a collection failure:

- **Allowed:** an unidentified measurement whose errors fail a signal the check
  reads, such as a GPU whose UUID lookup failed. The check reports UNKNOWN as a
  collection failure. Two of them feeding one check are still rejected, since
  nothing tells them apart.
- **Rejected:** an unidentified measurement carrying values the check reads,
  even from the only provider. Nothing shows it isn't a GPU another provider
  also reports, as when an ID-less `nvidia-smi` path is left running beside
  NVML. Set an ID or implement `EntityKeyed`.

The built-in `gpu.GPUMeasurement`, `nvlink.NVLinkMeasurement`, and
`infiniband.PortMeasurement` take a key through `SetEntityKey`. Without one, a
non-empty `GPUID` (or, for a port, a non-empty `EntityID()`) is treated as
verified and an empty one as unidentified.

## Thresholds: types and bounds

Each threshold declares the Go type of its values. CEL is type-sensitive, and a
threshold can legitimately carry no `Value` at all — a per-architecture default
lives only in `PerArchitecture`, and a `RequiredOverride` threshold has no value
until a fleet supplies one. So the type is declared rather than inferred from
whichever value is present:

| `ValueType` | Go type | Accepts bounds |
|---|---|---|
| `health.ThresholdInt64` | `int64` | yes |
| `health.ThresholdFloat64` | `float64` | yes |
| `health.ThresholdBool` | `bool` | no |
| `health.ThresholdString` | `string` | no |
| `health.ThresholdStringList` | `[]string` | no |

Registration rejects a threshold that declares no type, and normalizes every
value to the declared one. That normalization is what lets you write the plain
literal `1200` rather than `int64(1200)` and still have CEL compare an `int64`.
An operator override is coerced the same way, so a YAML integer lands on a
`float64` threshold as a `float64`. A value that cannot convert without loss —
`3.5` for an `int64` threshold, or any string for a numeric one — is an error,
not a silent truncation.

`ValueMin` and `ValueMax` are optional inclusive bounds, independently settable,
and legal only on the two numeric types. They apply to the declared default,
every `PerArchitecture` entry, and any override.

Bound a threshold when an out-of-range value is unambiguously a mistake rather
than an unusual policy. A value compared for equality is the clear case: a GPU
performance state is bounded `0`–`15` because NVML defines no others, and a
negative expected count would make the rule fire on every node. **An upper-bound
tolerance is the opposite case** — setting one very high is how an operator asks
not to be alerted, so those declare a floor and no ceiling. Leaving `ValueMax`
unset is a deliberate choice, not an oversight.

An `AdjustableThreshold` must declare at least one bound. That category promises
operators a documented tunable range; without a bound it is indistinguishable
from `DefaultThreshold`.

## Getting your signals collected

Your checks read a measurement type you define: a struct whose `json`-tagged
fields are exactly your checks' `RequiredSignals`. A per-GPU type also carries
a `gpu_id` field, an `EntityID` method returning it, and embeds
`observations.Entity` by value, which records the GPU's identity and any
collection failures:

```go
type ClockMeasurement struct {
	GPUID string `json:"gpu_id"`
	observations.Entity
	SMClockMHz int64 `json:"sm_clock_mhz"`
}

func (ClockMeasurement) Category() health.Category { return health.GPU }
func (m ClockMeasurement) EntityID() string        { return m.GPUID }
```

`app.GPUAdapter` fills one per GPU from collect signals, given which signal
sets which field:

```go
clock, err := app.GPUAdapter[mygpu.ClockMeasurement]("clock", map[string]string{
	gpusignals.SMClock.ID(): "sm_clock_mhz",
})
```

The adapter groups observations by GPU and fails a field that could not be
read, or that nothing reported, so a check never passes on a value that was
not collected. It is registered alongside the built-ins, which keep running.
It sees only the GPUs your signals report: a GPU that no source reports at all
gets no measurement, so your checks have no result for it.

Your measurement can also read a signal the built-in checks use, such as the
GPU performance state, so one check can combine it with yours. Give it a field
name of your own (`pstate`, mapped from `gpusignals.PerformanceState.ID()`):
registration rejects a field the built-in GPU measurement already reports, such
as `gpu_pstate`, because both measurements would describe the same GPU. Your
copy is the raw signal value; built-in conversions, such as the P0–P15 range
check on the performance state, apply only to the built-in field.

Where the signal comes from depends on what reads it:

- **A signal the built-in GPU sources read** (ECC, row remapping, temperature,
  clocks, utilization, performance state, …): nothing more. The built-in GPU
  sensors supply it from the sessions health-validation already holds, and only
  when a check that will run needs it. Power draw and limits, performance state,
  the hardware slowdown signals, and the metrics only DCGM reads (PCIe replays,
  NVLink error counters, violation durations, …) come from DCGM, with no NVML
  fallback when DCGM cannot read them; the rest come from NVML.
- **Any other signal:** register a collect sensor that produces it, claiming
  the signal IDs it supplies:
  `a.WithCollect(mysensor.New(), mysignals.All().IDs()...)`.

The same `WithCollect` call replaces a built-in source for the signals it
claims. Each signal has one source, and the claim names it, so a later release
that adds built-in sources never changes which sensor feeds your checks.

## Registering and running your checks

The app builder is the entry point. `WithChecks` registers your definitions
alongside the built-ins (declared classification honored; a duplicate ID
fails), and `WithCollectAdapters` registers the adapters that feed them:

```go
func main() {
	clock, err := app.GPUAdapter[mygpu.ClockMeasurement]("clock", map[string]string{
		gpusignals.SMClock.ID(): "sm_clock_mhz",
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	a := app.New().WithChecks(mychecks.All()...).WithCollectAdapters(clock)
	code := a.Run(os.Args[1:], os.Stdout, os.Stderr)
	_ = a.Close() // Run leaves the GPU sources open for another run
	os.Exit(code)
}
```

`WithChecks` queues definitions for registration when the app builds the
catalog. A registration error makes `run` and `collect` exit `2` before they
collect check signals, and makes `serve` exit `2` before it starts listening.
`run` discovers GPU architecture before it builds the catalog. If two sensors
claim the same signal, `run` and `collect` also exit `2`.
The example handles `GPUAdapter` errors, such as an unknown measurement field,
before it calls `Run`.

If you do not want the node runner at all, use the catalog directly — the most
stable path:

```go
cat := catalog.New(
	catalog.WithArchitecture("GB200"),
	catalog.WithExecutionContext(health.OperatorInfra),
	catalog.WithOverrides(catalog.NewOverrideSet(catalog.Override{
		CheckID: "gpu_clock_capped", ThresholdName: "min_sm_clock_mhz", Value: int64(1400),
	})),
)
if err := cat.Register(mychecks.GPUClockCapped()); err != nil {
	log.Fatal(err)
}
verdict, err := cat.EvaluateAll(measurements...) // measurements you produced yourself
```

## A recommended consumer layout

Keep your module thin and mirror the public per-domain structure. For a private
GPU vertical, that is roughly:

| File | Role |
|---|---|
| <nobr>`gpu/measurement.go`</nobr> | Your measurement type (`Category() == health.GPU`) whose `json`-tagged fields are exactly your checks' `RequiredSignals`. |
| <nobr>`gpu/*.go`</nobr> | One `health.CheckDefinition` per condition. |
| <nobr>`gpu/checks.go`</nobr> | An `All()` that returns every definition, passed to `app.WithChecks`, and the signal-to-field map passed to `app.GPUAdapter`. |
| `main.go` | Wires `WithChecks` and `WithCollectAdapters`. |

None of this is platform-specific: off Linux the built-in GPU sensors report
your signals as unavailable, so the binary still builds and `version` runs.
health-validation owns the NVML session, device enumeration, and the built-in
sensors; your module owns only its measurement, its checks, and the map
between them.

## Testing your extension

- Unit-test each check with `catalog.NewEmpty()`, `Register`, then `Evaluate`
  (single check) or `EvaluateAll` (batch) against measurements you construct
  directly — no hardware needed.
- Assert `CheckSignalUniqueness` and `CheckCoverage` over your full
  measurement-plus-check set, so a renamed signal or a check with no provider
  fails a test rather than silently never running.

See [Architecture](/health-validation/getting-started/architecture) for package roles and the evaluation data
flow.
