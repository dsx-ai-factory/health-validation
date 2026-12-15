# 0003: Check definitions in YAML

| Field | Value |
| --- | --- |
| Status | Proposed |
| Authors | Wesley Graybill |
| Created | 2026-12-10 |
| Issue | Not yet opened; see the [design guide](index.md#propose-and-review). |
| Design review | Add when opened |
| Supersedes | None |

## Summary

Let consumers write health checks in YAML and load them into the stock binary
with `--checks` or the config's `check_files:`, without a custom build. A check
file reads the catalog's signals and, through a declarative signal layer, most
signals the stock collectors already read; a signal nothing collects still
needs a Go sensor and a custom binary. Built-in checks stay Go for now, and the
18 hand-written ones move to embedded YAML once the file format reaches beta and
declarative coverage has landed.
Reviewers need to agree on the decisions below, which range from trust defaults
and check ID namespaces to the file format, operator overrides, signal exposure
and packs, and on the order in
[Suggested shape and phasing](#suggested-shape-and-phasing).

A spike informed the design ([Implementation](#implementation)). Each decision
section says what is decided and what is still open. Counts and code references are as of `main` at `13ae34a9`.

## Feasibility

**Feasible, with no blocker in the check data model.** `health.CheckDefinition`
is already pure data (the extension guide says so, and `healthdump` already
serializes it). The spike loads YAML into the existing struct with no change to
it, and every one of the 165 built-in checks, including all 109 Xid checks and
the 38 DCGM health checks, survives YAML → parse → `Catalog.Register` as an
identical definition.

The real work is not expressing checks in YAML. It is the five places where the
current design assumes checks are compiled-in Go written by NVIDIA:

1. **Trust defaults.** `Provenance`'s zero value is `NVIDIA`, and the verdict's
   `nvidia_endorsed` comes from it. A file that omits `provenance` is reported
   NVIDIA-endorsed.
2. **Go logic keyed on check tables.** Xid and DCGM health compute coverage,
   per-check scoping, and one derived signal from Go tables, not from the
   registered checks. A YAML Xid check works, but `gpu_xid_unknown` still
   reports its code and its verdict shows every code's events.
3. **Failure isolation and static checking of rules.** A CEL runtime error in
   any one check fails the whole node's evaluation (exit 2, no verdict), and
   CEL variables are untyped, so most rule mistakes surface only at runtime.
4. **The file format becomes a public surface.** The spike decodes through the
   Go struct's JSON tags, which ties the file to Go field names and to today's
   mixed enum spellings.
5. **Checks read only what a Go measurement carries.** About 60 of collect's
   roughly 330 signals reach a catalog measurement. The rest, such as GPU
   temperature, ECC counters, clocks and node memory, need Go before any check,
   YAML or not, can read them.

Each has a contained fix, listed below. Two need model changes: a declarative
"what this check judges" field (item 2) before third-party Xid and DCGM checks
are first-class, designed in
[Decision: declarative coverage](#decision-declarative-coverage), and a
declarative way to expose collect signals to checks (item 5), decided in
[Decision: measurements and signals](#decision-measurements-and-signals).
Separately, operator overrides ([#272](https://github.com/dsx-ai-factory/health-validation/issues/272))
land first and shape the config side; see
[Decision: operator overrides (#272)](#decision-operator-overrides-272).
Built-in checks stay Go at first, held to the file format by a parity gate; see
[Decision: where built-in checks live](#decision-where-built-in-checks-live).

## What the spike shows

All of these pass under `go test` and `bazel test` (darwin; the Linux nogo
pass was not run).

| Test | What it shows |
| --- | --- |
| `catalog/checkfile` `TestBuiltinChecksRoundTrip` | All 165 built-ins export to YAML (about 4,600 lines expanded), parse, register, and match the Go definitions byte for byte as JSON. |
| `TestCompactXidMatchesBuiltin` | Hand-written YAML using anchors and merge keys (`<<: *xid_base`) reproduces Go-generated Xid checks exactly, one from each family: critical, critical with bespoke message, warning, NVLink5 Fatal/Nonfatal. |
| `TestPrivateCheckExtendsCatalog` | A private check reading built-in GPU signals registers beside the stock catalog and evaluates, with a custom remediation step. |
| `TestProvenance` | A file that omits `provenance` loads as `private`; `nvidia` and `community` are refused unless the loader is told the source is trusted. |
| `TestStrictErrorsNameTheLine` | Unknown fields at any depth and unsupported `apiVersion` are rejected, with `file:line` and the check ID. |
| `TestCustomXidCodeIsStillReportedUnknown` | **Hurdle:** a YAML check for Xid 999 fires, but `gpu_xid_unknown` also reports 999, and the custom check's `events` include other codes. |
| `TestCELRuntimeErrorFailsTheBatch` | **Hurdle:** `xid_counts[999] >= 1` (no `in` guard) registers, then fails `EvaluateAll` for the whole node with `no such key`. |
| `TestCELTypeErrorsSurfaceAtEvaluation` | **Hurdle:** `double < string` registers and fails only at evaluation. Mixed int/double comparison works. |
| `TestBuiltinRulesTypeCheck` | With CEL variables typed from the measurement structs (by reflection) and from each threshold's `ValueType`, all 265 built-in rules still type-check: typing would reject none of today's rules. |
| `TestTypedCELCatchesMistakesAtLoad` | The same typed environment rejects `double < string` and `string + int` at load, and still accepts `double < 600`. |
| `TestCheckIDNamespace` | A file must declare `metadata.namespace` and qualify every ID with it. The ID grammar, the 63-character cap, the reserved `nvidia` namespace, and dependency syntax are enforced at load. |
| `TestBuiltinIDsAreUnqualified` | No built-in ID carries a namespace, so no built-in can take a file check's ID. |
| `toolkit/app` `TestRunLoadsChecksFlag` | `health-validation run --checks acme.yaml` evaluates the file's checks in the stock binary. |
| `toolkit/app` `TestConfigCheckFilesAndOverrides` | `check_files:` in the config loads files relative to it, and `checks.<id>.<param>` overrides apply to them like any other check. The namespaced ID works as the config key and reaches the override audit's `CHECK_ID` whole. |
| `toolkit/app` `TestConfigDisablesNamespacedCheck` | `disabled_checks` accepts a namespaced ID. |

The CLI change is small because the seam already exists: `App.WithChecks`
queues definitions that `buildCatalog` registers after the built-ins, and
config overrides, `disabled_checks`, experimental opt-in, collection planning
(`RunnableChecks` → required signals → collect sources) and the override audit
all already treat those checks like built-ins. The spike only feeds parsed
files into the same list.

Of the decisions below, the spike has code only for the check ID namespace and
the reserved provenances; the rest are design only.

## What can and cannot move to YAML

| Piece | Today | In YAML? |
| --- | --- | --- |
| Check identity, classification, applicability (arch, context, cadence), required signals, thresholds and governance, rules (CEL), messages, recommended actions, dependencies | `CheckDefinition` fields | Yes, as is. |
| Measurement types (`Category`, entity identity) and computed signals (gated, split, aggregated, decoded) | Go structs per domain | No. |
| Signals a collect sensor already produces | A Go field and mapping row each | Yes, once exposed declaratively; see [Decision: measurements and signals](#decision-measurements-and-signals). A signal nothing collects still needs a Go sensor and a custom build, which this design accepts. |
| Collect sensors | Go | No. |
| Collect adapters | Go | Pass-through mapping becomes a generated default; computed signals stay Go. |
| Operator tuning: thresholds (also per architecture) and actions | Config (thresholds only today) | In the config, not in check files; see [Decision: operator overrides (#272)](#decision-operator-overrides-272). |
| Derived signals that need decoding (Xid 74 register groups, sub-Xid codes, Xid 154 recovery actions, DCGM code splits) | Go on the measurement | No; checks in YAML can read them. |
| Coverage and scoping for catch-all checks (Xid, DCGM) | Go tables | Needs a declarative field; see hurdle H2 and [Decision: declarative coverage](#decision-declarative-coverage). |
| `Category` values | Closed Go enum | No; a new category is a new measurement domain, which is Go anyway. |

## Hurdles

H1 to H10 are ordered by how much they affect the design; H11 and H12 came up
later. None blocks it.

### H1. Trust and defaults

`Provenance` zero value is `NVIDIA`, and `CheckVerdict.NVIDIAEndorsed =
cd.Provenance == health.NVIDIA`
([evaluate.go](../../catalog/internal/evaluation/evaluate.go)). YAML that
omits the field is NVIDIA-endorsed. Other zero values carry meaning too:
`MaturityLevel` defaults to `stable`, `SchedulingCadence` to `CONTINUOUS`,
`ConditionScope` to `NODE`.

The Go path deliberately passes provenance through (`TestWithChecksPreservesProvenance`):
compiled code is the consumer's own. A file read at runtime is a different trust
boundary. The spike's loader defaults omitted provenance to `private` and
refuses `nvidia` from any file but the binary's own. Decided: `community`
("NVIDIA-reviewed") is reserved the same way until a pack's review can be
verified. See [Decision: trust and integrity](#decision-trust-and-integrity).

### H2. Xid and DCGM logic keyed on Go tables

The engine itself is generic: the only Go logic keyed on a check ID is in
`catalog/xid` (and `dcgmhealth.IsCheck` in the `collect` subcommand), and the
[built-ins decision](#decision-where-built-in-checks-live) rules it out, so the
fix has to remove it rather than work around it. The generated families have
five couplings:

| Coupling | Where | Effect on a YAML check |
| --- | --- | --- |
| Catch-all coverage | `builtinCovered` (Xid), `covered(system, code)` (DCGM) from Go tables | A code a YAML check covers is also reported by `gpu_xid_unknown` / `dcgm_health_unknown_*`. |
| DCGM per-system maps hold listed codes only | `split` in `Set`, called by the toolkit adapter during collection | A YAML check on an unlisted DCGM code never sees it in `dcgm_<system>_codes`; it lands only in `dcgm_unknown_codes`. |
| Per-check event scoping | `checkScopes` map by check ID ([scope.go](../../catalog/xid/scope.go)) | A YAML check's `observed_values.events` holds every code's events. The code comments this as a known shortcut. |
| Derived value depends on check table | `subXidCodeCounts` counts only sub-components with Go sub-code checks (`hasSubXidCodeChecks`) | A YAML per-subcode check for a subtype the Go table does not list always sees zero. |
| Rule literals mirror Go decoder keys | Xid 74 group keys (`fabric_reset`, `ecc`, ...), Xid 154 action codes (`"0x1"`), sub-code labels (`"149.4"`) | Correct only while YAML rules and Go decoders agree; drift is caught only by tests. |

The fix is to make "what this check judges" a declared property of the check
rather than a Go table keyed by its ID, for example:

```yaml
- id: acme.gpu_xid_999
  category: xid
  covers:
    xid_codes: [999]
  ...
```

Coverage, scoping, and the sub-code derivation then read the registered
definitions. This is the same idea as
`xid.Accumulator{CoveredCodes: map[checkID][]code}` in
[#302](https://github.com/dsx-ai-factory/health-validation/pull/302), moved
from the accumulator's Go configuration into the check, where a file can carry
it. It works with
today's `DerivedSignaler` or with accumulators; see
[Decision: declarative coverage](#decision-declarative-coverage).

### H3. One bad rule takes down the node's verdict

`EvaluateBatch` returns on the first CEL evaluation error
([evaluate.go](../../catalog/internal/evaluation/evaluate.go), `evaluating %q: %w`),
which the CLI turns into exit 2 with no verdict. For built-ins that is a
reasonable fail-closed choice backed by tests. For a third-party file it means
any author's mistake removes every other check's result. The most common CEL
mistake, indexing a map without an `in` guard, cannot be caught at load time.

Decided: every check's evaluation error becomes an UNKNOWN verdict with
`monitor` for that check alone, with a strict mode that keeps today's abort for
CI. A CEL cost limit (`cel.CostLimit`, `cel.InterruptCheckFrequency`) stops a
pathological comprehension from stalling a run, and a rule that hits it takes
the same UNKNOWN path. See
[Decision: per-check error isolation](#decision-per-check-error-isolation).

### H4. Static checking of rules

`celeval` declares every variable `DynType`, so registration checks names and
parse errors only. A Go author has unit tests; a YAML author has the loader.
A typed CEL environment works. The spike derives CEL types from the
measurement structs by reflection (`int64` → int, `float64` → double,
`map[int64]int64` → map(int, int), structs → dyn) and from each threshold's
`ValueType`, with cross-type numeric comparisons on. All 265 built-in rules
type-check unchanged, and type mistakes now fail at load
(`TestBuiltinRulesTypeCheck`, `TestTypedCELCatchesMistakesAtLoad`). Only the
checker was tested; evaluation would keep today's runtime values. The same
validation could power an offline `health-validation checks lint` command.
Missing map keys remain runtime errors, so H3 still applies.

Related: `Catalog.CheckCoverage` (does any measurement type carry this check's
signals?) exists but runs only in tests. A YAML check that names a signal the
binary cannot collect is today a permanent `NO_APPLICABLE_MEASUREMENT` skip.
Run coverage at load time against the binary's measurement types and fail the
file instead. It has to run in the app, not the catalog: only the toolkit knows
which signals this binary's adapters feed, consumers' `WithCollectAdapters`
included. `CheckCoverage` already takes measurement types from its caller, so
this is wiring.

### H5. The file format is a new public surface

The spike decodes YAML → JSON → struct through `CheckDefinition`'s JSON tags.
That is the quickest proof, but in production it would make Go field names part
of the file contract, and it exposes today's enum spellings, which mix cases
(`severity: CRITICAL`, `scheduling_cadence: CONTINUOUS`, but
`maturity_level: stable`, `provenance: nvidia`, `category: xid`). It also routes
numbers through `float64` (an `int64` threshold above 2^53 would lose precision),
and `timeout` would be nanoseconds.

Decided: a dedicated versioned schema converted to `health.CheckDefinition`,
enum values accepted in any case, and a config that mirrors the check file and
gains an `apiVersion`. After 1.0, files and configs written for an older
version keep loading. See
[Decision: file format and compatibility](#decision-file-format-and-compatibility).

### H6. Empty and absent differ

The round trip caught this: `ib_port_state`'s `excluded_link_layers` defaults
to an empty list, and an absent `value` means "operator must supply one". The
schema and any exporter must keep `value: []` distinct from no `value`.

### H7. Check ID namespace

`Register` rejects a duplicate ID, which is the right fail-fast default (AICR
lets the later of two same-named files win silently; see
[what to avoid](#override-and-layering-what-aicr-does)). But a
built-in that NVIDIA adds later can then take an ID a deployed file already
uses, and after the upgrade every node carrying that file fails to start.
Decided: files and Go extensions namespace their IDs (`acme.gpu_clock_floor`)
and built-ins never do. See
[Decision: check ID namespace](#decision-check-id-namespace).

### H8. Signal reference for authors

YAML authors need the signal vocabulary (name, type, unit, per-entity or
node-wide, category, and for an exposed signal the collect signal it reads)
that Go authors get from `Signal*` constants. Generate it with the Check
Catalog reference pages, and feed it to the JSON Schema. `collect.Signal` has an
ID and a unit but no value type, so exposed signals need one; see
[Decision: measurements and signals](#decision-measurements-and-signals).

### H9. Built-ins moving to YAML

Possible (the round trip proves the data survives), but:

- The per-check factory functions (`gpu.GPUAveragePowerDraw()`, `xid.Checks()`,
  ...) are public catalog Go API. Removing them is breaking (pre-1.0, so allowed,
  but worth a changelog line), or they become thin wrappers over the embedded
  definitions.
- Compile-time references to `Signal*` constants are lost. Registration,
  typed CEL (H4) and the existing coverage test over the embedded files replace
  them.
- Generated reference docs read the registered catalog, so they are unaffected.

Decided: built-ins stay Go for now, with a parity gate and no Go logic keyed on
a check ID, and the 18 hand-written ones move once the schema reaches beta and
H2 has landed. See
[Decision: where built-in checks live](#decision-where-built-in-checks-live).

### H10. Shared packs

If files are shared between organizations, they become a supply-chain input that
decides node drains. Consider integrity (digest pinning, signatures), recording
the source pack and version on each verdict for audit, CEL cost limits (H3), and
yaml.v3's alias expansion limits for hostile input. Decided: four controls
ship with the loader (robustness limits, a digest on the verdict, a
permissions check and an optional digest pin), and signatures wait. See
[Decision: trust and integrity](#decision-trust-and-integrity). Each file
check's verdict records its pack, version, file and digest; see
[Decision: packs](#decision-packs).

### H11. Checks reach only a fraction of what collect reads

A check reads a catalog measurement's fields, and each field takes four pieces
of Go: a collect sensor, a mapping row, an adapter and the field itself. About
60 of collect's roughly 330 signals have them, so most of what the stock
sensors can already read (GPU temperature, ECC, clocks, node memory) is out of
reach of any check file. Decided: expose most collect signals declaratively,
collect them only on demand, and rename every catalog signal to one scheme. See
[Decision: measurements and signals](#decision-measurements-and-signals).

### H12. Operator overrides land first

[#272](https://github.com/dsx-ai-factory/health-validation/issues/272) extends
the config with per-architecture threshold overrides and per-check action
overrides, ahead of check files. Its config shapes become part of the same
public surface as the file format (H5), and its action override has to work
with rule-level actions and the catalog's drain rule. See
[Decision: operator overrides (#272)](#decision-operator-overrides-272).

## The Xid checks

The Xid set is generated from tables, so it is the stress test. Every generated
check, once expanded, is plain data, and YAML anchors reproduce the generator
output exactly (`TestCompactXidMatchesBuiltin`). The generator logic is the part
that does not move.

| Family | Checks | Generated from | Notes for YAML |
| --- | --- | --- | --- |
| Warning per-code | 50 | `warningClasses` | About 10 lines each with anchors. |
| Critical per-code | 27 | `criticalXids` | About 10 lines each; four carry bespoke messages. |
| NVLink5 Fatal/Nonfatal (144-150) | 7 | `nvlink5Xids` | Own thresholds and signals; merge keys are shallow, so the threshold map is restated. |
| NVLink5 per-subcode (`gpu_xid_149_*`) | 20 | Derived from `nvlink5DecodeTable` with a "resolves alike" rule | The list could be YAML, but which subcodes qualify is decided by Go logic over the decode table. A Go test can assert the YAML list matches it. The derived signal only counts subcomponents with checks (H2). |
| Bespoke: 45, 74, 154 | 3 | Hand-written generators over `nvlinkErrorGroups` and `recoverySteps` | 74 expands to 16 rules, 154 to 7. Rules mirror Go decoder keys (H2). The YAML is readable, arguably more so than the Go that builds it. |
| Catch-all: unknown, informational | 2 | `infoXids` list plus coverage | Rules are trivial; coverage is H2. |

Options for the built-in Xid set:

- **X1. Hand-maintained YAML with anchors.** About 1,300 lines (estimate)
  instead of the current Go. YAML is the source of truth, and Go tests assert
  consistency with the decode tables. Best if people who do not write Go
  maintain the Xid catalog, for instance when NVIDIA's public Xid catalog
  changes.
- **X2. Generated YAML, Go stays the source.** Commit the generated YAML with
  a staleness test, like `docs/reference`. It is reviewable and greppable and
  serves as a template for consumers, with no semantic risk. But there are two
  representations, and YAML is not authoritative.
- **X3. Keep the built-in Xid set in Go** and use YAML only for extensions. No
  churn. H2 still has to be fixed for custom Xid checks either way.

X3 holds for now. Option C later moves only the hand-written built-ins, and the
choice among X1, X2 and X3 for Xid and DCGM health is made at that point
([decision](#decision-where-built-in-checks-live)).

A further option, independent of these: once a check declares its codes (H2),
the engine could scope signals before evaluating rules, so every per-code check
shares one rule (`size(events) >= occurrences`). That is more compact, but it
changes evaluation semantics, and Xid 45's "accompanied by another Xid" rule
needs unscoped data.

A template or matrix construct in the file format (one entry expanded per code)
is possible but not recommended at first. Anchors cover the sharing, and an
embedded template language makes files hard to read and to validate before
they are expanded.

## Decision: declarative coverage

Decided: coverage is designed to work under either derivation mechanism,
today's `DerivedSignaler` or the accumulators that design 0002 proposes
([#318](https://github.com/dsx-ai-factory/health-validation/pull/318), with
draft implementation [#302](https://github.com/dsx-ai-factory/health-validation/pull/302);
both open),
so it does not wait on that choice. Also decided: a `covers` field owned by
domains, every registered check claims its codes, and overlap with a built-in
is additive. Expands H2.

### What coverage drives

| Use | Reads | Today |
| --- | --- | --- |
| Xid per-check scoping of `observed_values` | The check's own coverage | `checkScopes[req.CheckID]` |
| Xid catch-all counts (`unknown_xid_counts`, `informational_xid_counts`) | Every registered check's coverage | `builtinCovered` |
| Xid sub-code counts | Every registered check's coverage | `hasSubXidCodeChecks` over `nvlink5SubXidCodes` |
| DCGM per-system codes and `dcgm_unknown_codes` | Every registered check's coverage | `split` → `covered(system, code)`, inside `Set` |

The DCGM row is worse than double reporting. `split` keeps only listed codes in
each `dcgm_<system>_codes` map and moves the rest to `dcgm_unknown_codes`, so a
YAML check on an unlisted code never sees it in the system's map, the signal
every DCGM code check indexes. It also runs inside `Set`, which the toolkit
adapter calls during collection, before any check is known.

### The declaration

A `covers` field on `CheckDefinition`, and in files: a map from a coverage key
to a list of values, where each key belongs to a domain.

```yaml
- id: acme.gpu_xid_999
  category: xid
  covers:
    xid_codes: [999]
- id: acme.dcgm_health_pcie_999
  category: pcie
  covers:
    dcgm_pcie_codes: [999]
```

- Keys: `xid_codes`, `xid_subcodes` (`"149.4"`), and one `dcgm_<system>_codes`
  per DCGM system, named after the signal it narrows.
- The domain that owns a key validates its values at registration (format and
  range, not membership in a Go table, so a consumer can cover a subtype the
  decode table does not list). A key no domain owns is a registration error.
- Built-ins declare their coverage the same way. `checkScopes`,
  `builtinCovered` and DCGM's `covered` then derive from registered
  definitions, which removes the Go logic keyed on check IDs
  ([built-ins decision](#decision-where-built-in-checks-live)). The generators
  still use their tables to build the checks.
- The catch-alls declare nothing.
- The name follows `CoveredCodes` in #302 and avoids "claims", which already
  means a `WithCollect` caller's claim on signals.
- The Go type of the values (strings in a canonical spelling, or scalars) is
  decided with the schema.

### Which checks claim

Every registered check, whether or not it applies to the node: disabled,
architecture-skipped and experimental checks still claim their codes, as
today. A code outside a check's architectures is not expected on that node,
and disabling a check should not bring its code back as "unknown".

### Overlap with a built-in

Additive. A consumer's `acme.gpu_xid_79` and the built-in `gpu_xid_79` both
report; to replace the built-in, the operator disables it, and lint warns about
the overlap. Shadowing would be the silent replacement the
[namespace decision](#decision-check-id-namespace) exists to prevent. 0002
asks whether a consumer's declared codes should hide a code from the built-in
check or only from the catch-alls; this answers it the way #302 behaves today,
catch-alls only.

### Scoping reads the check's own declaration

`scope.Request` (internal) gains the check's `covers` beside its ID, and the
Xid scoper narrows events to them. A check without `covers` keeps seeing every
code, as today. This needs neither `Host` nor an accumulator, so it is the same
under both mechanisms.

### DCGM keeps every code

`Set` stops splitting: each `dcgm_<system>_codes` map holds every code DCGM
reported, and `dcgm_unknown_codes` is computed at evaluation from the coverage
index, leaving out the codes that repeat an Xid (`xidCodes`, a fixed mapping,
not keyed on a check). Built-in rules index one code each, so they behave the
same. A DCGM check's `observed_values` then shows the whole system's codes; a
DCGM scoper can narrow them later if that is noise.

### How the index reaches the derivation

The uses that read every registered check's coverage run inside a derivation.
The catalog builds one coverage index from the registered definitions, kept up
to date on each `Register`, and hands it over through whichever mechanism is in
place:

| | `DerivedSignaler` + `Host` (today) | Accumulators (0002, #302) |
| --- | --- | --- |
| Hand-over | A field on `health.Host`, which `DerivedSignals(host)` already receives | The catalog fills the index of each accumulator that declares coverage keys, through an optional interface; accumulators still see declarations, not checks |
| Validating keys | A separate registry of coverage keys, since nothing registers derivers | The accumulator that consumes a key is its registry |
| A declared key with no consumer | Caught only through that registry | Registration error, extending 0002's guardrail on derived signals |
| DCGM | DCGM measurements become `DerivedSignaler`s | A DCGM accumulator refines its three measurement types |
| Public surface added | A `Host` field and the key registry | The optional interface; `CoveredCodes` goes |
| Extra change | None | Replace `CoveredCodes` (below) |

Either way:

- The index belongs to one catalog, never a global: `serve` builds a catalog
  per request and tests build many.
- It changes signal values, not keys, so the derived-key stability rule and
  collection planning are unaffected.
- Single-check `Evaluate` receives it too, from the catalog's `Host` or from
  the accumulator.

Under the current mechanism this is the second fact on `Host`, after the
driver version, and a second registry beside the derivations. Under 0002 it
takes the place of `CoveredCodes`, which would have to go anyway: it is Go
configuration keyed by check ID, which the
[built-ins decision](#decision-a-now-c-later) rules out. If #302 merges with `CoveredCodes`, replacing
it is a pre-1.0 Go API break; if not, it can be dropped from #302.

### Still open

- The Go type of `covers` values.
- Whether DCGM checks need a scoper once their maps carry every code.
- The Xid section's idea of scoping events before rules run, so per-code
  checks share one rule. Deferred: it changes evaluation semantics.

## Decision: where built-in checks live

Decided: option A, with a parity gate and no Go logic keyed on a check ID, then
option C once the schema reaches beta and H2 has landed. See
[Decision](#decision-a-now-c-later). The choice is not binary: generated
families are about three quarters of the catalog (109 Xid and 38 DCGM health
checks, against 18 hand-written ones), so "built-ins in YAML" splits into all
or only the hand-written ones.

### Option A: YAML for extensions only

Built-in checks stay Go; files only add checks.

Pros:

- Least churn: only the loader, CLI and safety work (H1, H3, H4, H5); no
  built-in moves.
- Keeps compile-time safety: `Signal*` constants, typed threshold literals,
  rename refactoring, `go vet`.
- Generators keep their logic in one place: the sub-code checks derive from the
  NVLink5 decode table, and Xid 74's rules come from the same group table as its
  decoder.
- The file schema can start small and the Go model can change without
  migrating 165 checks.
- No API break. The per-check factory functions are in use:
  `agentkit/examples/scan-one-off-evaluate` selects built-ins with
  `gpu.GPUAveragePowerDraw()` and the like, and the domain tests call them.

Cons:

- Two authoring paths that drift apart unnoticed. H2 is already an instance:
  built-in Xid checks get scoping and catch-all coverage from Go tables a file
  cannot reach. If NVIDIA never uses the format, nobody finds its gaps first.
- The loader gets less exercise, so its bugs reach consumers. AICR's main
  structural lesson is one reader for built-in and user files.
- Consumers cannot read NVIDIA's checks in the format they write, as templates.

### Option B: all built-ins in embedded YAML

Built-in checks become files embedded in the binary (`go:embed`), loaded
through the same path as user files.

Pros:

- Dogfooding: whatever NVIDIA cannot express, neither can a consumer, so gaps
  like H2 are fixed rather than bypassed in Go.
- Readable rules: rules and messages are visible as written (Xid 154 reads
  better as YAML than as the Go that generates it), so domain experts can review
  check changes without reading Go.
- One schema to version and document, one JSON Schema.
- NVIDIA's catalog becomes the first pack, which makes the marketplace model
  consistent.

Cons:

- Errors move from compile time to test time. That is milder than it sounds:
  `catalog.New()` calls `MustRegister`, so a bad embedded file fails every test,
  and typed CEL with load-time coverage (H4) catches most of what the compiler
  did.
- The generated families do not move cleanly. Hand-maintaining them is about
  1,300 lines whose rule keys must match Go decoders in another file, with drift
  caught only by tests. Keeping the generators means two representations.
- The factory-function API needs a replacement (such as `catalog.Builtin(id)`)
  or wrappers.
- Every model change goes through the file schema. NVIDIA loses the ability to
  try a new `CheckDefinition` field in Go before committing to its file form.
- `serve` builds the catalog per request (`evaluateOnce` → `buildCatalog` →
  `catalog.New()`), so parsed definitions need caching. Minor.
- Churn with no user-visible feature.

### Option C: hybrid

The 18 hand-written built-ins move to YAML; Xid and DCGM health stay Go,
optionally with generated YAML committed beside them under a staleness test
(like `docs/reference`). Most of B's readability and dogfooding without
fighting the generators, at the cost of a catalog that lives in two forms by
family.

### The deciding question: do built-in checks ship separately from the binary?

If built-ins are files, NVIDIA could publish updated checks (new Xid codes,
for instance) without a binary release. That needs a pack to declare the binary
it requires, since signals and decoders live in the binary; load-time coverage
(H4) would enforce it. It also changes a verdict contract: `catalog_version` is
the module version compiled into the binary, so it identifies the check set
only while checks ship inside it. Separately shipped checks would need the
pack version on the verdict.

- If that decoupling is wanted, B or C is required.
- If checks always ship with the binary, moving them buys mostly readability
  and dogfooding, which a cheaper route gets most of.

### Decision: A now, C later

Built-in checks stay Go, under two rules that capture most of B's benefit:

1. **Parity gate.** A CI test that every built-in round-trips through the file
   format to an identical definition, so a built-in the format cannot express
   fails the build. `TestBuiltinChecksRoundTrip` already is this test. With the
   [dedicated schema](#a-dedicated-schema) it runs through the versioned
   converters, so it tests them too.
2. **No Go logic keyed on a check ID.** This forces H2's declarative coverage
   to exist for everyone, which is the real damage two authoring paths could
   do.

Move to C once the schema reaches beta and H2 has landed. Decide Xid and DCGM
health then (X1, X2 or X3 in [The Xid checks](#the-xid-checks)), by who
maintains those tables and whether separately shipped packs are wanted.

### What rule 2 costs today

Every piece of Go keyed on a check ID belongs to the generated families, and
all of it is H2 or next to it:

- **Xid scoping.** `ScopeObservedValues` in
  [`catalog/xid/scope.go`](../../catalog/xid/scope.go) switches on the
  check ID and looks it up in `checkScopes`.
- **Catch-all coverage.** `gpu_xid_unknown`, `gpu_xid_informational` and
  `dcgm_health_unknown_*` find what other checks cover in Go tables
  (`builtinCovered`, `covered(system, code)`).
- **Sub-code counts.** `subXidCodeCounts` counts only sub-components with Go
  sub-code checks.
- **The `collect` subcommand.** Only `run` and `serve` evaluate DCGM health
  checks, and `collect` leaves them out by testing each ID against
  `dcgmhealth.IsCheck`, a set of IDs
  ([`toolkit/app/app.go`](../../toolkit/app/app.go)). It can test the
  check's required signals instead.

The IDs the app writes on its own verdicts (`architecture_discovery`,
`collection_source_busy`) are not checks, and nothing branches on them. So
rule 2 costs nothing beyond H2's declarative coverage plus the `collect`
change.

### How it fits the other decisions

- **Compatibility after 1.0** does not bind built-ins, under A or C. They ship
  in the binary, so each release can rewrite them to the newest schema
  version. Only NVIDIA packs shipped outside the binary would have to keep
  loading in older versions.
- **Namespace and trust.** Built-ins stay unqualified with provenance `nvidia`
  under any option, and `nvidia` stays reserved for the binary's own
  definitions ([trust decision](#decision-trust-and-integrity)). NVIDIA packs
  outside the binary are revisited together with this decision.

### When to revisit

Bring C (or B) forward if either becomes true:

- Contributors who do not write Go (hardware experts, PMs) edit built-in checks
  or thresholds.
- Someone downstream wants NVIDIA check updates without a new binary. That also
  needs a pack version on the verdict, since `catalog_version` is the module
  version compiled into the binary.

## Decision: per-check error isolation

Decided: isolate every check's evaluation error as UNKNOWN with `monitor` and
its own remediation action, with a strict mode for CI and an evaluation-error
metric. See [Decision](#decision-unknown-with-monitor-for-every-check). Expands
H3.

### Today

Two errors can escape one check's evaluation: a CEL runtime error (missing map
key, a type mismatch not caught statically, division by zero, overflow, a
non-boolean result) and a threshold resolution error (rare, since overrides are
validated at config load). Either aborts the whole batch
([evaluate.go](../../catalog/internal/evaluation/evaluate.go),
`check %q rule %q: %w`): `run` exits 2 with empty stdout and publishes no
metrics, and `serve` returns a server error. Every other check's result is lost.

Two batch-level errors should stay fatal whatever is decided: an ambiguous
measurement (sensor wiring) and an accumulator fault (a Go bug).

### Why YAML makes it urgent

- File authors have no unit tests. Typed CEL (H4) moves type errors to load
  time, but errors that depend on the data (missing key, index out of range,
  division by zero) cannot be caught statically.
- Those errors are often deterministic across a fleet. The spike's
  `xid_counts[999] >= 1` fails on every healthy node, because healthy nodes are
  the ones without key 999. One pack bug removes every node's verdict at once.

### Question 1: what an isolated failure looks like

| Shape | Severity effect | Exit | Schema change | Problem |
| --- | --- | --- | --- | --- |
| Status quo: abort | none (no verdict) | 2 | none | One bad rule erases every result, fleet-wide. |
| UNKNOWN + drain (the collection-failure shape) | counts | 1 | none | Collection failures recommend `drain` because the cause is on the node. A definition bug is not, so this drains the fleet. |
| UNKNOWN + monitor + its own remediation action | counts | 1 | none: `remediation_actions` is an open string set on the wire | Every node reads UNKNOWN and exits 1 until the pack is fixed; consumers keying on exit code see a fleet "unhealthy". |
| Skip with a new reason (such as `EVALUATION_FAILED`) | excluded | 0 if the rest pass | new `SkipReason` value: verdict schema 0.8, proto enum, and `toolkit/verdictproto` rejects unknown enum values | Fails open: coverage silently shrinks, the "zero skipped checks means full coverage" misread. |

UNKNOWN with monitor is the honest shape. The node was not assessed for that
condition, and UNKNOWN already means "could not determine" here. It does not
recommend draining a node not known to be faulty, and the wire format is
unchanged. The skip avoids a fleet-wide alarm but hides lost coverage; the
choice is between fearing false alarms and fearing false negatives.

### Question 2: who gets isolation

- **Every check.** A partial verdict beats none, for built-ins too. A strict mode
  (for example `catalog.WithStrictEvaluation()`) keeps today's abort for CI and
  the catalog's own tests, so a built-in bug still fails the build. For
  consumers it is a behavior change: a node that exited 2 exits 1 with a partial
  verdict. Allowed pre-1.0; needs a changelog line.
- **Non-NVIDIA checks only.** Keeps today's behavior for the shipped catalog,
  but the same bug then behaves differently by author.
- **An operator setting** (`on_evaluation_error: unknown | skip`). Flexible, but
  config surface added early; a follow-up if both camps exist.

### Details for any shape

- Isolate per check and entity, matching `evaluateAgainst`: a rule that fails
  on one GPU must not hide the other GPUs' results.
- Do not count it as a dependency failure. Leaving `ObservedValues` nil does
  this already; a definition bug explains nothing about another check.
- The message names the rule, the CEL error, and ideally the source file and
  pack.
- Log a warning once per check per run and add a metric, so a deterministic
  bug shows as one check ID failing on every node.
- A CEL cost limit (`cel.CostLimit`), if added, takes the same path.

### Prevention

These reduce how often isolation matters:

1. Typed CEL (H4): type errors fail at load.
2. A lint rule flagging an unguarded map index (`m[k]` with no `k in m` or
   `has()` guard), found by walking the expression's AST.
3. Test cases shipped in a pack: sample measurements and expected verdicts, run
   by a `checks test` command. The strongest quality tool for shared packs; AICR
   ships Chainsaw tests for its checks, and OPA has `opa test`.

### Decision: UNKNOWN with monitor for every check

Isolate for every check, built-in or from a file, as UNKNOWN with `monitor` and
a distinct remediation action, with a strict mode for CI and an
evaluation-error metric. It keeps the fail-closed stance on health (an
unassessed node never reads as healthy), stops one rule from erasing the
verdict, never drains for a definition bug, and needs no schema change. The
cost is a fleet-wide exit 1 while a broken pack is deployed, which lint and
pack tests should make rare.

- **Strict mode.** An option such as `catalog.WithStrictEvaluation()` keeps
  today's abort. The catalog's own tests and `checks lint` / `checks test` run
  with it, so a built-in or pack bug still fails a build rather than reaching a
  node as UNKNOWN.
- **The action** is a new `RemediationAction` constant (name to be decided,
  such as `fix_check_definition`). It is an unqualified NVIDIA action, which
  fits the [proposed naming rule](#remediation-action-names-proposed).
- **Not a rule's verdict.** The engine produces it, not a rule, so #272's
  severity-keyed action overrides do not reach it. Like collection-failure
  actions, it is not overridable for now
  ([operator overrides](#collection-failure-actions)).
- **Grouping by author.** The metric's `check_id` attribute carries the
  namespace (`acme.…`), so a fleet dashboard groups evaluation failures by pack
  author without a new attribute.
- **Behavior change.** A node whose evaluation used to abort (exit 2, no
  verdict) now exits 1 with a partial verdict. Allowed before 1.0, with a
  changelog line.

Rejected: the skip shape (fails open, hides lost coverage, and needs a verdict
schema bump), isolation for non-NVIDIA checks only (the same bug behaves
differently by author), and an operator setting (config surface before anyone
asks for it; a follow-up if both camps appear).

## Decision: check ID namespace

Decided: option C, a required publisher namespace for every check that is not
built in, with `.` as the separator. Expands H7. The spike's loader enforces
it. Checks added from Go must use a namespace too
([below](#checks-added-from-go)).

### Today

- No ID grammar. `Register` rejects an empty ID, a duplicate, and a check that
  lists itself as a dependency. Other dependency IDs are not resolved, so a
  misspelled one is accepted silently.
- All 165 built-in IDs are lowercase snake_case, at most 56 characters. By first
  word: `gpu` 116, `dcgm` 38, `nvlink` 6, `rdma` 2, and `cpu`, `ib`, `numa` one
  each.
- No code reads meaning from an ID's shape. Xid scoping and coverage and
  `dcgmhealth.IsCheck` are exact-ID lookups, so a namespace breaks no hidden
  prefix rule.
- An ID is user-facing in the verdict JSON and proto (`check_id`), the
  `check_id` metric attribute, config keys (`checks.<id>`, `disabled_checks`,
  `experimental.checks`), the override audit (`CHECK_ID` and the message text),
  and `dependencies`. Renaming one after release breaks dashboards, alerts,
  configs and downstream systems keyed on it, so the scheme has to be fixed
  before packs are shared.

### Collisions, worst first

1. **NVIDIA adds a built-in with an ID a file already uses.** Only the binary
   changed, and every node carrying that file fails to start. It is
   fleet-wide, at upgrade, and the file's author is not the one paged.
2. **Two independently written packs pick the same ID.** Neither can be loaded
   with the other without editing one.
3. **A file reuses a current built-in ID.** Its author sees the error on the
   first run.
4. **The same pack is loaded twice.** The error is correct.

A Go extension can hit case 1 too, but its author meets it in CI when bumping
the module. A file's author meets it on nodes, after an upgrade they did not
make. That is why the namespace matters most for files, though Go checks need
it too ([below](#checks-added-from-go)).

### Options

| | Scheme | Stops case 1 | Stops case 2 | Cost |
| --- | --- | --- | --- | --- |
| A | Flat; a duplicate is a load error (today) | No | No | None |
| B | Reserve built-in prefixes (`gpu_`, `nvlink_`, `dcgm_`, ...) | Only for today's domains; a new one (`nvme_`) still collides | No | Users lose the natural names, and the list grows with every domain. |
| **C** | **Required publisher namespace, with a separator built-ins never use** | **Yes, by construction** | **Unless namespace and name both match** | Longer IDs; a separator to choose. |
| D | Rename namespaces at import (`--checks acme2=path`) | No | Yes | Config and metrics use a name the file does not contain. |
| E | Domain-name namespaces (`acme.com/gpu_x`) | Yes | Yes, globally | Long IDs. |

C works because built-in IDs never contain the separator. An ID with one is
never built-in, so no future built-in can collide with a file, and nothing but
NVIDIA's own namespace needs reserving. A `_` prefix (`acme_gpu_x`) looks like
C but behaves like B: a publisher namespace `nvme` and a later NVIDIA `nvme`
domain produce the same IDs.

D and E are deferred. D is an escape hatch for two packs that share a
namespace. E suits a marketplace with many publishers, but such a marketplace
can assign namespaces instead (Ansible Galaxy's model).

### The rules

As implemented in the spike (`checkfile.SplitID`, `TestCheckIDNamespace`):

- **Grammar.** `[<namespace>.]<name>`. The namespace is lowercase letters and
  digits, starting with a letter (`acmecorp`), with no hyphens, so it is also a
  valid CEL identifier and the same spelling namespaces consumers' signals
  ([signal names](#signal-names)); the name is lowercase snake_case; at
  most one separator; at most 63 characters, the length of a Kubernetes label
  value (the longest built-in is 56).
- **One namespace per document.** A document declares `metadata.namespace`,
  and every check ID in it must be `<namespace>.<name>`. The full ID is written
  on each check, so the file, the verdict, the config and the metrics all show
  the same string. Several files may share a namespace
  ([packs decision](#one-namespace-per-document)).
- **Unqualified means built-in.** Only a built-in may omit the namespace. A
  file never can, and from Go `Register` accepts an unqualified ID only if it
  is a built-in's ([below](#checks-added-from-go)).
  `TestBuiltinIDsAreUnqualified` keeps every built-in unqualified, and the
  round-trip parity test now also runs the grammar over every built-in.
- **Reserved.** `nvidia` is accepted only from a trusted source.
- **Dependencies** use full IDs; an unqualified one names a built-in. The spike
  checks their grammar. Production should also resolve them once every file has
  loaded and reject an unknown ID, which closes today's silent misspelling.

```yaml
apiVersion: health-validation/v1alpha1
kind: CheckSet
metadata:
  name: acme-gpu-extras
  namespace: acme
checks:
  - id: acme.gpu_power_limit_floor
    dependencies: [gpu_count]
    ...
```

A dotted ID works end to end in the stock CLI: as a config override key, in
`disabled_checks`, and as the audit's `CHECK_ID`
(`TestConfigCheckFilesAndOverrides`, `TestConfigDisablesNamespacedCheck`).

### How it fits the other decisions

- **Provenance (H1).** An unqualified ID is a built-in and so NVIDIA's. A file
  cannot register one, so it cannot claim `nvidia_endorsed`. A file's
  `provenance` could then be derived from the namespace rather than written.
- **Where built-ins live.** Built-ins keep unqualified IDs whether they stay Go
  or move to embedded files, which load as trusted.
- **Go `WithChecks`.** The grammar applies at `Register` to every check. Every
  built-in passes it, and of the 131 ID literals in the repo's Go code the six
  that fail are verdict-aggregation fixtures and the audit's newline test, none
  of them registered. Go checks take a namespace too
  ([below](#checks-added-from-go)): the extension guide's `gpu_clock_capped`
  becomes `acme.gpu_clock_capped`.
- **Config.** Overrides and disables name the full ID. A namespace also allows
  an optional pack-wide switch (`disabled_checks: [acme.*]`).
- **Promotion.** If NVIDIA adopts a pack check as a built-in, its ID changes
  (`acme.gpu_clock_floor` → `gpu_clock_floor`), a breaking rename for anyone
  keyed on it. An `aliases:` field could cover that later.
- **Squatting.** Nobody owns a namespace. Two publishers on one namespace
  collide only on identical IDs, and the load error names both files.

### Separator: `.`

Decided. Every place health-validation itself puts a check ID (verdict JSON and
proto, the `check_id` metric attribute, the audit's `CHECK_ID` field, YAML
config keys) accepts either `.` or `/`, so the choice turns on what happens
downstream:

| Where | `.` | `/` |
| --- | --- | --- |
| Kubernetes label or taint value | Valid | Invalid |
| Kubernetes label, annotation or taint key | Valid in the name part | Valid only as the key's one `prefix/name` |
| File names, URL paths | Fine | Impossible in a file name; needs encoding in a URL |
| Dotted-path tools (`helm --set`, Viper-style loaders) | Needs escaping | Fine |
| `yq`/`jq` path expressions | Needs quoting | Needs quoting |
| Domain-style namespaces later (`acme.com/...`) | Ambiguous | Natural |
| Precedent | Ansible Galaxy, OpenTelemetry | Kubernetes keys, Terraform, Docker |

A check ID copied into a Kubernetes label or taint value is a hard failure with
`/`; escaping a dot is only a nuisance. `.` also keeps the 63-character cap's
reason (the length of a Kubernetes label value). Consumers' signals use the
same separator, which CEL reads as a qualified name (`acme.gpu_fan_rpm`; see
[signal names](#signal-names)).

What follows from it:

- The override audit's message text should name the threshold separately
  rather than joining it with a dot (`acme.cpu_online_floor.min_online_cpus`
  is hard to read). The `CHECK_ID` and `THRESHOLD_NAME` fields are unaffected.
- Docs write a check ID in config paths as a quoted key
  (`checks."acme.gpu_clock_floor"`) where it would otherwise read as nesting.

### Checks added from Go

Decided: `Catalog.Register` accepts an unqualified ID only if it is a built-in
check's ID, so "unqualified means built-in" holds for Go as well as files.

- Without it, a consumer's unqualified Go check (`gpu_ecc_errors`) and a later
  built-in with the same ID collide at startup after an upgrade. That is loud,
  but the fix renames the consumer's check, breaking their config keys,
  dashboards and audit history.
- Enforcing it in `Register` covers every seam: `App.WithChecks` and direct
  `Register` calls alike. Building a `NewEmpty` catalog from chosen built-ins
  (`agentkit/examples/scan-one-off-evaluate`) keeps working, since those IDs
  are built-in. The check is a lookup in the built-in ID set, not logic keyed
  on a particular check ID.
- Cost: about 70 unqualified test IDs across about 40 test files move to a
  `test.` namespace, and a breaking-change changelog entry, before 1.0 while
  breaks are cheap. Design only; the spike enforces namespaces for files only.

Rejected: recommending the namespace without requiring it (the risk stays), and
requiring it only at `App.WithChecks` (direct `Register` callers stay open).

## Decision: measurements and signals

Decided: expose most collect signals to checks through a declarative layer,
collect each one only when a check that will run needs it, and rename every
catalog signal to one scheme in a single breaking change (allowed before 1.0).
Expands H11. Design only; the spike has no code for it. The first version's
scope and the open items are at the end.

### Today

A check's CEL variables are a catalog measurement's JSON-tagged fields plus its
derived signals, and measurements reach a check by category. A value gets there
through four pieces of Go:

1. a collect sensor that emits the observation (`collect/sensors`),
2. a row in `toolkit/observations/mapping.go`,
3. an adapter in `toolkit/internal/collectadapters`,
4. a field on the catalog measurement (`catalog/<domain>/measurement.go`).

The catalog cannot import collect, so the mapping lives in the toolkit.

Collect defines about 330 signals across 14 domains, and about 60 reach a
catalog measurement (counted from the signal definitions and the mapping table,
so approximate). GPU has 136 collect signals (50 memory, 41 NVLink, plus clocks,
temperatures and thermal limits) against 24 mapping rows. The stock backend
already gives every NVML and DCGM GPU signal exactly one built-in source, which
an adapter can request without registering a sensor
([backend_linux.go](../../toolkit/app/backend_linux.go)). Memory, disk,
host, FUSE, pstore and kmsg have collect sensors but no catalog measurement,
and the CLI does not wire them.

| Tier | Example | Today |
| --- | --- | --- |
| a. The catalog has the signal | enforced power limit | YAML works (the spike). |
| b. Collect produces it; the catalog does not carry it | GPU temperature, ECC counters, clocks, available memory | A Go field and mapping row (and an adapter for a new domain), then a release. |
| c. Nothing collects it | a vendor sysfs file | A Go sensor, adapter and measurement, and a custom binary. |

This decision is about tier b. Tier c stays Go and needs a custom binary.

### Collection stays lazy

The toolkit collects only what the checks that will run need, and that has to
hold however many signals are exposed:

1. `requiredFor` ([collect.go](../../toolkit/app/collect.go)) takes the union
   of the runnable checks' required signals per category. Disabled checks,
   experimental checks not enabled, and checks skipped for cadence,
   architecture or context contribute nothing.
2. `registerSources` keeps a collect signal only if it feeds a required catalog
   signal. An adapter left with none is not built.
3. A built-in source that owns no requested signal is never registered, so its
   hardware is untouched.
4. The runner calls `Measure` with `WithSignalID(<subset>)`, and the sensors
   honor it: NVML reads only the selected fields, and DCGM requests only the
   selected fields each cycle.
5. Registration is validated against every declared signal, so a wiring error
   does not depend on which checks run.

Exposing a signal therefore adds an adapter feed, not a request. An exposed
signal that no runnable check reads costs nothing. Caveats:

- The stock backend registers every DCGM metric when it builds the sensor, but
  registering only allows a metric to be watched. The hostengine watch starts
  on first read, one family at a time, and only for families with a requested
  signal (`ensureMetricWatch` in `collect/source/dcgm/metrics.go`). A family
  then stays watched for the session, so in `serve` it keeps sampling after the
  first request that needed it.
- The `collect` subcommand reads whole categories today, not required signals.
  With broad exposure that would be every exposed signal in a category, so it
  moves to required signals ([the `collect` subcommand](#the-collect-subcommand)).
- Xid, RDMA link flap and RDMA topology are collected all-or-nothing, by design.

### What the mapping layer does

A declarative row has to do these jobs, or leave them to Go:

| Job | Example | Declarative? |
| --- | --- | --- |
| Check the unit | watts on power draw | Yes |
| Handle a reported-unsupported value | count it as neutral, fail it, or use a stand-in value | Yes |
| Convert a value | pstate 32 becomes a collection error; Fabric Manager status becomes two booleans | A declared valid range, outside which a value is a collection error, covers pstate; other conversions only by moving the logic into CEL |
| Aggregate | per-link and per-peer NVLink readings become per-GPU counts | Hard; CEL over a list might |
| Key the entity | a GPU by UUID, or by source and slot; reject duplicates | Yes, by target kind |
| Fail a whole domain | one errored measurement naming every signal | Yes, generically |
| Gate on node facts | power draw becomes NOT_SUPPORTED on architectures that do not average it | No |
| Pick a source | DCGM or NVML for one signal | Already settled per signal in the backend |

### Options

- **M1. Catalog vocabulary only (today).** Checks name catalog signals, and
  NVIDIA adds measurement fields over time. Typed and stable, but every new
  signal waits for Go and a release.
- **M2. Declarative exposure in the toolkit (chosen).** A second file kind
  (`SignalSet`, name to be decided) declares, per signal, the collect signal it
  reads, its category, its unit, and how a reported-unsupported value is
  handled. Each row becomes an adapter feed, and the value lands in an
  extension map on the existing measurement. The catalog accepts extra signal
  names registered per category before evaluation, so `DerivedSignaler`'s rule
  that a type's key set never depends on its data still holds. NVIDIA ships a
  default `SignalSet` that exposes most of collect; consumers add rows for their
  own sensors' signals.
- **M3. Checks read collect observations directly.** The most flexible, but it
  makes collect's vocabulary the check contract, duplicates the measurement
  layer, and breaks the rule that catalog imports nothing. Rejected.

### Scope of the first version

Observations come in 15 target kinds; catalog measurements have node, GPU and
InfiniBand-port entities.

| Target | Examples | First version |
| --- | --- | --- |
| The entity itself: node, GPU, InfiniBand port | GPU temperature, ECC, clocks; node memory; host facts | Yes, as scalar values on the existing measurement. Covers most of the 136 GPU signals. |
| Part of an entity: NVLink endpoint, GPU pair, GPU process | per-link state | Later: list or map values aggregated in CEL, or Go as today. |
| A new entity kind: block device, mount, FUSE connection, process | disk usage | Later: needs a `Category`, a closed Go enum, so Go once per kind. |
| An event stream: journal, kernel record, pstore | | Stays Go: windowing and decoding, like Xid. |

The first version also:

- wires the remaining collect sensors (memory, disk, host, FUSE, pstore, kmsg)
  into `builtinCollect`, which costs nothing while no check requests them;
- adds a value type to collect's signal definitions. `collect.Signal` has an ID
  and a unit but no type, while the `collect.Sensor` contract already makes the
  sensor own value types; typed CEL (H4) and the signal reference (H8) need it;
- treats a reported-unsupported exposed signal as a collection failure (UNKNOWN
  for the checks that read it) unless its row says otherwise, so the default
  `SignalSet` can be generated, with exceptions written by hand;
- runs load-time coverage in the app, against the signals adapters feed (H4).

### Signal names

Decided: rename every catalog signal to one scheme in one breaking change,
before check files ship, so file authors never see the old names.

| Kind | Count today | Examples (old → new) | Rule |
| --- | --- | --- | --- |
| Pass-through: one collect signal, value unchanged | about 20 | `online_cpu_count` → `cpu_logical_online_count`; `enforced_power_limit_w` → `gpu_power_limit_enforced`; `hw_thermal_slowdown` → `gpu_clock_hardware_thermal_slowdown_active`; `ib_state` → `infiniband_state_name`; `max_link_width` → `pci_link_width_max` | Generated: the collect ID with `.` replaced by `_`. No unit suffix; collect guarantees an ID's unit never changes. |
| Computed: gated, split, aggregated, folded, decoded or derived | about 35, mostly Xid | `average_power_draw_w`, `fabric_registration_failed`, `inactive_count`, `xid_counts`, `events`, the PCIe `*_supported` flags | Written by hand, prefixed with the domain of their inputs (`gpu_nvlink_inactive_link_count`, `xid_events`). A test guarantees no computed name equals a generated one. |
| Identity | a handful | `gpu_id`, `pci_address`, `ib_device`, `ib_port` | Unchanged; they come from the observation's target. |

A computed value must not take its input's name. `gpu.power.draw` is a
one-second average on some architectures and instantaneous on others, and the
catalog's value is gated to the averaging ones. So the gated value gets a
computed name (for example `gpu_power_draw_average`), and the raw
`gpu_power_draw` is exposed beside it with that caveat documented.

**Pstate** stays a pass-through (decided). Its only conversion turns NVML's
"unknown" value 32 into a collection error, so its `SignalSet` row declares a
valid range (`valid: [0, 15]`), and a value outside it becomes a collection
error naming the value. Its name is generated (`gpu_performance_state`, from
`gpu.performance.state`) and its last Go mapping row goes. The range is a
generic row feature, so consumers can declare their own sensors' sentinels the
same way. The DCGM source already turns its generic blank and not-found values
into errors; a range is for sentinels specific to one signal.

**Consumers' signals** carry the publisher's namespace (decided), with the same
separator as check IDs. A consumer's collect IDs start with its namespace
(`acme.gpu.fan_rpm`), its `SignalSet` declares that namespace, and the CEL name
keeps the first dot: `acme.gpu_fan_rpm`. CEL resolves qualified names, so a
variable declared as `acme.gpu_fan_rpm` compiles, type-checks and sits beside
`gpu_fan_rpm` (probed against the repo's cel-go), and message placeholders
accept `${acme.gpu_fan_rpm}`. NVIDIA's names never contain a dot, so the two
cannot collide by construction, and one namespace spelling serves check IDs,
signals and packs. Namespaces therefore have no hyphens, which CEL would read
as subtraction ([the rules](#the-rules)). Rejected: a `__` separator
(`acme__gpu_fan_rpm`), a second spelling of the namespace.

With generated names, pass-through signals no longer need Go struct fields or
mapping rows. The default `SignalSet` supplies them, the Go mapping keeps only
computed signals, and the built-in checks become the first users of the generic
path. The `Signal*` constants can be generated from the same source.

What the rename breaks, for the changelog:

- check definitions: required signals, CEL and message placeholders (internal
  and mechanical; the round-trip test and typed CEL catch anything missed);
- the keys of a verdict's `observed_values`;
- the `collect` subcommand's measurement-shaped IDs (`<domain>.<field>`), and
  replay of older exports;
- Go API: `Signal*` constants, measurement JSON tags, and the catalog field
  names that consumers' `WithCollectAdapters` feeds refer to;
- the generated reference docs, which regenerate.

Threshold names stay as they are. They are config keys, and renaming them would
be a second config break with no gain in consistency.

### The `collect` subcommand

Decided: for the first version, `collect` reads what `run` would read and
writes collect's native observations; features for cross-node consistency work
are deferred.

`collect` ([#81](https://github.com/dsx-ai-factory/health-validation/pull/81))
exists for cross-node consistency checks. Each node's `collect`
writes an `ObservationBatch`; an external system gathers the batches from a
rack, domain or cluster, compares them to find outliers (misconfigured NICs,
dead links, a slower PCI bus), and feeds some of the data back to
`evaluate --input` ([#164](https://github.com/dsx-ai-factory/health-validation/pull/164),
open), which produces the node's verdict from a batch without touching
hardware. Review of #81 settled `ObservationBatch` as the saved contract, kept
free of the catalog's interpretations, and the `<domain>.<field>` export of
measurements from [#106](https://github.com/dsx-ai-factory/health-validation/pull/106)
was the interim shim until the migration to collect finished.
`observations.ToMeasurements` already reads native collect IDs as well as that
shape, and ignores any other signal.

The signal design forces two changes, and the first version makes only those:

- **Read what `run` reads.** `collect` plans from the required signals of the
  checks it would run (those the config lists, or all), instead of whole
  categories, which under `SignalSet` exposure would be every collect signal
  of a domain (136 for GPU, with DCGM watches to match). `evaluate` on the batch
  then gives the verdict `run` would have given.
- **Write native observations.** Signals exposed through a `SignalSet` live in
  no measurement field, and the rename changes the field names, so `collect`
  writes the bridge's observations under collect IDs, as #81 intended.
  `evaluate` rebuilds the computed signals (the gated power average, NVLink
  aggregation, Xid derivations) through the mapping a live run uses, and the
  external system compares raw readings rather than values shaped by policy.
  The batch must carry the GPU inventory for PCIe's GPU identity (the contract
  from [#95](https://github.com/dsx-ai-factory/health-validation/pull/95)); DCGM health still cannot be saved; batches in the
  `<domain>.<field>` shape stop loading, a pre-1.0 break the rename causes
  anyway.

`evaluate` takes `--checks` like `run`, so a node's verdict does not depend on
which command produced it.

Deferred until the consistency work needs them:

- **Extra signals for comparison.** Consistency work wants inventory, firmware,
  link speed and topology that no check reads; a config list of collect ID
  patterns (`collect: {signals: ["infiniband.*"]}`) would add them.
- **The check selection in the batch.** `evaluate` must use the config `collect`
  used, or checks report UNKNOWN for signals never collected. Recording the
  selection, as #164 records the architecture, would make a mismatch fail
  loudly.
- **Consistency results fed back.** The external system would append its
  results to the node's batch under its own namespace
  (`acme.infiniband_link_speed_outlier` on a port), and a pack would ship a
  `kind: SignalSet` declaring them, limited to the pack's namespace, beside the
  YAML checks that judge them, so the stock binary's `evaluate` reads them with
  no Go. In `run`, where nothing produces cross-node signals, those checks would
  be skipped as `SIGNAL_UNAVAILABLE_DEPLOYMENT_MODEL`. The namespaced signal
  names decided above keep this path open.

### Still open

1. **Demand.** There is no list of signals consumers have asked for, so the
   first version is sized by what the default `SignalSet` can expose rather
   than by requests.
2. **How consistency results come back**, when that work starts: as
   observations for NVHV checks to judge, or as the external system's own
   judgment.

## Decision: file format and compatibility

Decided: check files get a dedicated versioned schema, enum values are accepted
in any case, and the config mirrors the check file's layout and gains an
`apiVersion`. After 1.0, files and configs written for an older version keep
loading. Expands H5. Design only; the spike still decodes through the Go
struct's JSON tags.

### A dedicated schema

The spike decodes YAML to JSON to `health.CheckDefinition` through the struct's
JSON tags. In production that would:

- tie the file format to the Go struct, so a change to either changes both;
- turn every number into a float64 on the way: a threshold's `Value` and
  `PerArchitecture` entries are `any`, so an `int64` above 2^53 changes before
  validation sees it;
- expose internal fields such as `timeout`, a `time.Duration` (nanoseconds in
  JSON) that nothing in the catalog reads;
- leave `apiVersion` without meaning.

Instead, versioned types in `catalog/` (about five for `v1alpha1`: check set,
check, threshold, rule, action) are decoded straight from YAML and converted to
`health.CheckDefinition`, and back for export. Two small shared types, a
threshold value with optional `per_architecture` and an action, are what the
config imports; the toolkit may import the catalog. A JSON Schema generated from
the types serves editors, and a frozen-baseline test fails on an incompatible
change, as in AICR. `timeout` is left out. The schema keeps an empty list
distinct from an absent value (H6).

### Compatibility after 1.0

Dropping support for a schema version after 1.0 needs a major release, so the
default is that every version keeps loading:

- **Each version converts straight to `CheckDefinition`**, as Kubernetes
  versioned types do, with no chain through intermediate versions.
- **Defaults belong to the version.** If a later version changes a default, an
  older version's converter keeps applying the old one, so a file's meaning
  never changes while it still loads.
- **A frozen corpus per version.** Example files for every supported version
  must load to identical definitions, beside that version's frozen JSON Schema.
  The round-trip test becomes one test per version.
- **Only the newest version is written.** Export never produces an older
  format.
- **Pre-1.0 versions can go.** `v1alpha1` and any betas can be dropped before
  1.0 without a major release.

A file depends on more than its structure, so its vocabulary has to stay
compatible too: signal names, categories, architectures, remediation actions,
CEL functions, and what the loader accepts. After 1.0 each of these only grows,
or a rename keeps an alias (CEL can declare an old signal name as an alias of
the new one). It follows that:

- the signal rename and typed CEL (H4) land before 1.0;
- a validation rule added after 1.0 applies only to newer schema versions, or
  only warns on older ones; otherwise it rejects files that used to load.

### Enum spelling

Values are matched in any case, and stored and exported in the wire spelling,
in check files and the config alike. Decoding is case-sensitive today
(`unmarshalEnum` in `catalog/health/enum.go`), and the wire spelling is mixed:
UPPERCASE for severity, cadence, execution contexts, condition scope, execution
class and threshold types; lowercase for check category, provenance, maturity
and operational state. Accepting any case spares authors from remembering which
is which and costs nothing to keep forever, while the stored model and every
export keep one spelling. Architecture keys in `per_architecture` match the
same way, so `GB200` and `gb200` in one map is an error. A formatter can rewrite
hand-written files to the canonical spelling.

Rejected: exact spellings only (a trap for authors), a casing used only in
files (a second vocabulary to keep compatible forever), and changing the wire
(breaks the verdict JSON and proto for a cosmetic gain).

### Config layout

The config mirrors the check file and gains an `apiVersion` (names to be
decided):

```yaml
apiVersion: health-validation/v1alpha1
kind: Config
checks:
  gpu_power_limit:
    thresholds:
      expected_power_limit_w: {value: 1200, per_architecture: {GB300: 1400}}
  gpu_xid_144:
    recommended_action:
      CRITICAL: {operational_state: drain, remediation_actions: [reset_gpu, service_required]}
disabled_checks: [gpu_xid_13]
```

- A threshold value is a scalar or a list, or a mapping
  `{value, per_architecture}`. No threshold type is a map, so the forms cannot
  be confused.
- New per-check settings go beside `thresholds` after 1.0 without colliding
  with threshold names. A flat map with reserved keys would make every new
  setting a possible break, and so a major release.
- The config's `apiVersion` lets a later layout change go through per-version
  conversion like check files rather than a major release. The config still
  ships with the binary.
- Until 1.0, today's flat layout keeps loading with a deprecation warning that
  names the new path, and it is removed before 1.0. Proposed mechanism: a
  config without `apiVersion` is read in the old layout and one with it in the
  new layout, so no key has to be guessed.

Rejected: the flat map with a reserved `recommended_action` key, and a
separate `actions:` block, which keeps today's configs working but spreads one
check's tuning over several blocks.

## Decision: operator overrides (#272)

Decided in [#272](https://github.com/dsx-ai-factory/health-validation/issues/272):
extend the config with per-architecture threshold overrides and per-check
overrides of the operational state and ordered remediation actions. Decided
here: an action override replaces the actions of all of a check's rules, check
authors cannot lock their actions, an override cannot drain on WARNING or INFO,
and the override is keyed by severity (agreed at first glance; confirm when
#272 is designed). Collection-failure actions are not overridable for now
([below](#collection-failure-actions)). Design only; the spike has no code
for it.

### What #272 settled

- Per-architecture threshold overrides, so one config covers a mixed fleet.
- Per-check overrides of the operational state and the ordered remediation
  actions.
- Disabling checks stays. Defaults stay in code, fixed thresholds stay fixed,
  and overrides stay logged.
- Full check definitions in YAML remain a separate decision (this document).
- Out of scope: the proposal's `operator` field.

### How it fits check files

- **Two layers.** Check files define what is judged. The config tunes built-in
  and file checks alike. This is the split AICR's history recommends (see
  [Override and layering](#override-and-layering-what-aicr-does)), and #272
  completes the tuning layer.
- **It removes the main reason to copy a built-in.** Without action overrides,
  a different ladder for `gpu_xid_79` means copying it into a file as
  `acme.gpu_xid_79` and disabling the built-in, which then misses every NVIDIA
  fix. The rule for users: override a built-in to change what it recommends;
  write your own check (disable `gpu_power_limit`, add `acme.gpu_power_limit`)
  to change what it judges.

### Rule-level actions and drain

46 of 165 built-ins set actions on individual rules: all 35 DCGM health checks,
Xid 144 to 150, 154, 45 and 74, and `gpu_pcie_max_link`. A rule's action takes
precedence over the check's, so overriding only the check's action would leave
them unchanged. Two of #272's own examples, `gpu_xid_144` and `gpu_xid_45`, are
among them.

Replacing every rule's action runs into the catalog's rule that only CRITICAL
and UNKNOWN results may recommend drain. 45 built-ins mix WARNING or INFO rules
with CRITICAL or UNKNOWN ones (every NVLink5 Xid, 74, 154), so a whole-check
`drain` would put drain on a WARNING rule. `gpu_xid_45` has only INFO and
WARNING rules, so #272's `drain` example for it is invalid even today. Decided:
overrides keep the drain rule, so no override drains on a WARNING or INFO
result.

### Shape: keyed by severity

A verdict has one severity, the worst matched rule's, and one action: that
rule's own action if it has one, otherwise the check's
([evaluate.go](../../catalog/internal/evaluation/evaluate.go)). An override
keyed by severity replaces exactly what the verdict reports, keeps drain valid,
and removes a quiet tie-break: today, when several rules match at the top
severity, the first one listed wins.

```yaml
checks:
  gpu_xid_144:
    recommended_action:
      CRITICAL: {operational_state: drain, remediation_actions: [reset_gpu, service_required]}
      WARNING: {operational_state: monitor, remediation_actions: [acme.open_ticket]}
```

- **Scope.** Results of rule evaluation only. UNKNOWN verdicts the engine
  produces keep their own actions: collection failures (`check_collection`,
  `retry_collection`) and per-check evaluation errors (see
  [Decision: per-check error isolation](#decision-per-check-error-isolation)).
- **Validation at config load.** Each key is a severity the check's rules can
  produce, which catches typos and overrides that would never apply. `drain` is
  allowed only under CRITICAL or UNKNOWN. Action names follow the naming rule
  below.
- **Partial overrides.** Overriding CRITICAL leaves WARNING results as they
  are. There is no shorthand without a severity: it would fail validation on
  the 45 checks that mix severities.
- **No author lock.** The drain rule and the audit are the only limits.
- **Audit.** One journal entry per check and severity, with the original and
  the new action, like threshold overrides.

### One schema for files and config

The config's per-architecture map and action object are the check file's
`per_architecture` and `recommended_action`, from one schema, and the config's
layout mirrors the check file
([Decision: file format and compatibility](#decision-file-format-and-compatibility)),
so what an operator reads in a check file or the generated reference is what
they write.
Precedence is defined once and applies equally to built-in and file checks:
the config's per-architecture value, then the config's value, then the check's
per-architecture value, then the check's default. That is today's behavior
with one layer added: a config override already applies on top of the check's
per-architecture value
([thresholds.go](../../catalog/internal/evaluation/thresholds.go)). Each
per-architecture entry is coerced and bounds-checked like a value, FIXED
thresholds reject it too, and an unknown architecture key is an error rather
than a silent no-op. Threshold overrides already reach file checks
(`TestConfigCheckFilesAndOverrides`); action overrides must too.

### Remediation-action names (proposed)

Nothing validates action strings: `gpu_reset` for `reset_gpu` is accepted
silently, and #272 and packs will add custom actions. The check ID rule extends
naturally. An unqualified action must be one of the catalog's nine
`RemediationAction` constants (`service_required`, `reset_gpu`, `restart_app`,
`restart_os`, `update_swfw`, `stop_p2p_traffic`, `hold`, `retry_collection`,
`check_collection`), and a custom one is qualified (`acme.open_ticket`). That
catches typos, and a custom action cannot change meaning when NVIDIA adds one
with the same name. The wire format is unchanged: `remediation_actions` stays a
list of strings.

### Order

#272 does not depend on check files, so it lands first. Take its config shapes
from the shared schema so check files reuse them later.

### Collection-failure actions

Decided: not overridable for now. A check whose signals could not be collected
reports UNKNOWN with `drain` and `check_collection`, or `retry_collection` for
a timeout. The engine produces that verdict, not a rule, so severity-keyed
overrides do not reach it, and neither does the evaluation-error verdict
([error isolation](#decision-per-check-error-isolation)).

- The verdict already tells downstream that this is not a hardware fault;
  that is what `check_collection` and `retry_collection` are for. A downstream
  system that does not want to drain on collection failures (a DCGM hostengine
  down across a fleet makes every DCGM-backed GPU check recommend drain) can
  act on them. NVHV emits verdicts and downstream decides, and the fail-closed
  stance stays.
- If an operator asks, add one node-wide config setting (for example
  `collection_failure: {operational_state: monitor}`), audited like any other
  override, which the evaluation-error verdict follows too.

Rejected: letting severity-keyed overrides reach these verdicts, which would
conflate a rule's UNKNOWN with a collection failure.

## Decision: trust and integrity

Decided: `nvidia` and `community` provenance stay reserved for the binary's own
definitions, and the loader ships four integrity controls. Signatures wait
until a pack crosses an organization boundary or `community` needs proof.
Expands H1 and H10.

### Provenance

- A file's checks load as `private`. `nvidia` and `community` are refused
  unless the source is the binary itself. The Go path keeps passing provenance
  through: whoever compiles Go checks built the binary.
- `community` means "community-contributed, NVIDIA-reviewed", and nothing in a
  file can prove a review. No built-in uses it. Today it surfaces only in the
  reference docs and the override audit's `PROVENANCE` field; the verdict
  carries only `nvidia_endorsed`. Reserving it before 1.0 can be relaxed later
  without a break (a pack signed with an NVIDIA review key could declare it),
  while reserving it after 1.0 would reject files that used to load.
- The check compares values after case folding, since enum values are accepted
  in any case ([enum spelling](#enum-spelling)), so `NVIDIA` cannot get past it.
- NVIDIA packs outside the binary: not now. `nvidia` stays reserved for the
  binary's own definitions. Revisit with the question of shipping check updates
  without a binary ([built-ins decision](#decision-where-built-in-checks-live)),
  which would also need signing.

The spike implements the reservation (`TestProvenance`).

### Integrity

NVHV is node-local and never fetches anything: packs reach the node through an
image build, config management or a ConfigMap mount, and those own transport. A
check file in the same protected place as the config adds no power the config
lacks, since the config can already disable any check or set a threshold that
drains. What it adds is one more file to protect and one more way to drift: a
partial rollout that leaves two pack versions in the fleet, a pack in a
directory a workload can write, or a copy edited by hand on a few nodes.

The loader ships four controls (P1):

1. **Robustness, always on.** Size caps, strict decoding, the CEL cost limit
   (H3), `os.OpenRoot` for directories, and yaml.v3's alias-expansion limit
   (built into v3.0.1).
2. **A digest on the verdict.** The loader hashes each file, and the verdict
   records the hash with the check's source, so drift shows fleet-wide from
   verdicts alone. It travels in the verdict's `source`
   ([packs decision](#source-on-the-verdict)).
3. **A permissions check**, like sshd's `StrictModes`. A check file or
   directory that is group- or world-writable, or owned by a user other than
   root or the running user, is an error when running as root and a warning
   otherwise, so development setups keep working.
4. **An optional digest pin** in the config, such as
   `check_files: [{path: …, sha256: …}]`. A mismatch is a config error (exit 2)
   like any other. It makes the config the root of trust for its files and
   turns drift detection into enforcement. Each pack update then changes the
   config too, which is the point.

### Signatures, later

Signatures prove who published a pack. They wait until a pack crosses an
organization boundary, `community` needs proof, or NVIDIA ships packs outside
the binary. Within one organization, the digest pin and the permissions check
are enough. When signatures come:

- Signers map to namespaces (key K may sign `acme.*`). That proves who owns a
  namespace; the [namespace decision](#decision-check-id-namespace) makes IDs
  unique, not owned.
- Candidates are SSH signatures (`golang.org/x/crypto/ssh`, small) and
  Sigstore/cosign (keyless identities and a transparency log, verifiable
  offline from a bundle, but a large dependency tree in `SHIPPED_MODULES.txt`
  and `NOTICE`). Neither is a dependency today.

## Decision: packs

Decided: verdicts record where a file check came from, packs carry a version,
threshold presets stay in the operator's config for now, `--checks` and
`check_files:` accept directories, and the namespace rule is one per document.
Design only.

Today a file holds one or more YAML documents, each with
`metadata: {name, namespace, description}` and no version. `--checks` and
`check_files:` take files only, and a verdict does not say which file or pack a
check came from; `catalog_version` is the binary's module version.

### Source on the verdict

- Check files gain `metadata.version`, a string (semver recommended).
- Each check verdict gains an optional `source` object:
  `{pack, version, file, sha256}`. `pack` and `version` come from the
  document's metadata, `file` is the path as given in the config or flag, and
  `sha256` is the file's digest ([integrity](#integrity), control 2), the value
  to compare across a fleet. Built-ins leave it out; `catalog_version`
  identifies them.
- The change is additive but still bumps the verdict schema to 0.8, since
  before 1.0 every contract change bumps the minor version. The proto, the
  converter in `toolkit/verdictproto` and `node-verdict.schema.json` change
  with it. The override audit's journal record gains the same fields.
- Metrics stay as they are: the namespace in `check_id` already groups by
  publisher.

### Threshold presets

A pack does not ship threshold values for built-in checks. Presets live in the
operator's config, so every tuned value in the audit was set by the operator;
a pack can document the values it recommends.

If a real need appears (a vendor's chassis profile, say), add a narrow
`kind: Profile` with the config's `checks:` shape, as AICR does with its
owner-allowlisted overlay. It would layer under the operator's config (the
operator wins), keep the same governance (FIXED rejected, bounds enforced),
and be audited with its source; two profiles setting the same threshold would
be an error. The config mirroring the check file
([config layout](#config-layout)) makes it cheap to add later. Rejected:
`overrides:` inside check files, which mixes two kinds in one file.

### Loading directories

`--checks` and `check_files:` accept a directory as well as a file:

- Non-recursive; only `*.yaml` and `*.yml`; read in sorted order through
  `os.OpenRoot`, with the [permissions check](#integrity) applied to the
  directory too.
- Entries whose names start with `.` are skipped. A Kubernetes ConfigMap mount
  holds a `..data` symlink and timestamped directories beside the files, which
  would otherwise be read twice. Those links stay inside the root, so
  `os.OpenRoot` allows them.
- Order does not change results: duplicate IDs are an error and nothing
  replaces anything, so order only decides which error is reported first.
- A missing directory is an error, the usual sign of a failed mount. An empty
  one loads nothing and logs a warning.
- Digest pins name files, not directories.

### One namespace per document

A document's metadata (pack, namespace, version) applies to every check in it,
so every check ID in a document carries the document's namespace. The spike
enforces this per document, not per file: a file with several documents is
several files concatenated. With directories loading, the difference does not
matter in practice.

## Override and layering: what AICR does

[AICR](https://github.com/NVIDIA/aicr) (NVIDIA AI Cluster Runtime, Apache-2.0,
read at `7a909f33b`) is a Go CLI whose catalog of recipes, components, validators
and checks is YAML. Where its checks need logic they reuse an existing
declarative format (Kyverno Chainsaw tests) rather than inventing one, and
where they need code the YAML catalog only *registers* a container image. That
is the same split proposed here: CEL for logic, and Go plus a custom build for
new signals.

How it loads and layers:

- **One loader, embedded or external.** Every built-in file is in one
  `embed.FS` (`recipes/data.go`), read through a `DataProvider` interface. With
  `--data <dir>`, a `LayeredDataProvider` reads the external directory first and
  falls back to the embedded file (`pkg/recipe/provider.go`); `--external-only`
  drops the fallback. Built-ins therefore always exercise the path user files
  take. Each file's source (embedded, external, merged) is recorded and shown
  under `--debug`.
- **Layering by key, not by file.** The registry and validator catalog merge by
  `name`; any other external file at the same path replaces the embedded one
  whole. Overlays chain by `spec.base`, then mixins, then a selected profile,
  then CLI `--set`. Maps deep-merge; lists inside values are replaced; nil
  inherits and an explicit `[]` clears (`pkg/recipe/validation.go`).
- **The owner decides what others may change.** A mixin may set only the
  override paths the component's owner lists in `mixinSafeOverridePaths`, which is
  itself validated when the registry loads. A broader rule was tried and
  reverted as unsafe (AICR ADR-005). This is AICR's equivalent of
  `ThresholdCategory`.
- **Versioning.** Kubernetes-style `apiVersion`/`kind`, version strings in one
  package, additive-only changes within a version, unknown versions rejected
  before any merge (ADR-011), project version and file-format version as
  separate axes, and external data must be compatible with the binary and fails
  closed (ADR-022 §8). Two bugs led there: an external file whose header did not
  match was merged and restamped with the embedded header, and a single file
  passed with `-r` skipped the check. There is no conversion layer; users edit
  files on a bump.
- **Validation.** Load-time semantic checks: constraint paths are checked
  against the catalog of measurable paths, so a typo fails at load rather than
  evaluating silently, which is the equivalent of H4's coverage check. All files
  are staged and committed only if all pass. `aicr recipe validate` collects
  every diagnostic (`{file, field, severity, message}`, text or JSON) rather
  than stopping at the first. JSON Schemas are generated from the Go types, and
  a test diffs them against a frozen baseline, with intentional breaks listed
  in an exceptions file that itself fails when stale.

What to avoid, from AICR's own history:

- **Silent same-name replacement.** Within one layer the later overlay with a
  duplicate name silently wins; only the separate `validate` command reports it.
  Whole-object replacement silently drops fields the user did not copy, which
  its docs call out as the main footgun. And a user's copy of a built-in file
  silently keeps the old behavior after an upgrade.
- **Inconsistent strictness.** Some kinds decode with unknown-field rejection
  and some without, leaving typo holes in exactly the kind closest to check
  definitions (the validator catalog).

What that suggests here:

1. Ship built-in checks, once they move to YAML (option C), through the same
   loader as user files, from an `embed.FS`, and record each file check's
   source on its verdict ([packs decision](#source-on-the-verdict)).
2. A user file adds checks. It does not replace a built-in by matching its ID:
   that stays the duplicate-ID error `Register` gives today. If replacement is
   ever wanted, make it explicit (`replaces: <id>`) and not field-silent.
3. Keep operator tuning in the existing config overlay (`checks.<id>.<param>`,
   `disabled_checks`, `experimental`), which already enforces the owner's
   governance (fixed, default, adjustable with bounds), so files and overrides
   stay separate layers. #272 extends that overlay with per-architecture
   thresholds and action overrides (see
   [Decision: operator overrides (#272)](#decision-operator-overrides-272)). A
   pack that wants to ship tuned defaults for built-ins would be a separate,
   narrower kind (a threshold profile), not a check file; deferred until
   someone needs it ([packs decision](#threshold-presets)).
4. Fail closed on `apiVersion`/`kind` on every entry point, strict decoding for
   every kind, all files staged and registered only if all pass.
5. Add a `checks lint` command that collects all diagnostics with JSON output,
   and a generated JSON Schema with a frozen-baseline compatibility test.
6. Document list semantics (nil vs `[]`) once, and apply them the same way in
   files and overrides (see H6).
7. Read user directories defensively: `os.OpenRoot`, per-file size caps.

## Suggested shape and phasing

0. **Operator overrides (P0, #272).** Per-architecture threshold overrides and
   severity-keyed action overrides, audited
   ([decision](#decision-operator-overrides-272)), in the config's new layout
   under a config `apiVersion`, with the flat layout deprecated
   ([decision](#decision-file-format-and-compatibility)). Creates the shared
   threshold-value and action types in `catalog/`. Independent of check files.
1. **Loader and CLI (P1).** Versioned schema in `catalog/` (no toolkit
   dependency) with converters, a frozen corpus per version, and a generated
   JSON Schema with a frozen baseline; strict decoding with enums in any case;
   safe defaults with `nvidia` and `community` reserved (H1) and the four
   integrity controls (H10, [decision](#decision-trust-and-integrity)),
   load-time coverage in the app and typed CEL (H4), `--checks` and
   `check_files:` taking files or directories
   ([packs decision](#decision-packs)), `metadata.version` and a `source` on
   each file check's verdict (verdict schema 0.8),
   [namespaced IDs](#decision-check-id-namespace) (H7) with `Register`
   accepting unqualified IDs only for built-ins, and
   `health-validation checks lint|list`. Rename every catalog signal
   ([signal names](#signal-names)) before files ship. Keep the round-trip test,
   through the converters, as a parity gate over every built-in, and record "no
   Go logic keyed on a check ID" as a convention in `AGENTS.md`
   ([decision](#decision-where-built-in-checks-live)). Before third-party files
   are supported, isolate per-check evaluation errors as UNKNOWN with `monitor`,
   with a strict mode, a new remediation action and an evaluation-error metric
   ([decision](#decision-per-check-error-isolation), H3).
2. **Signal exposure (P2).** A default `SignalSet` for scalar signals on node,
   GPU and InfiniBand-port entities; value types in collect's signal
   definitions; the remaining collect sensors wired; `collect` reading what
   `run` reads and writing native collect observations
   ([decision](#the-collect-subcommand)); pass-through signals moved out of
   the Go measurement structs
   ([decision](#decision-measurements-and-signals)). It comes before P3
   because it widens what every check file can read.
3. **Declarative Xid and DCGM coverage (P3).** A `covers` field on the check
   (H2), with the scoper reading the check's own declaration, DCGM keeping
   every code, and a per-catalog coverage index handed to the derivations
   through `Host` or accumulators, whichever is in place
   ([decision](#decision-declarative-coverage)). This removes the Go logic
   keyed on check IDs, including `dcgmhealth.IsCheck` in the `collect`
   subcommand.
4. **Built-ins (P4).** Once the schema reaches beta and P3 has landed, move the
   18 hand-written built-ins to embedded YAML (`go:embed`, loaded as trusted),
   option C of the [decision](#decision-where-built-in-checks-live). The factory
   functions become wrappers or go (H9). Choose X1, X2 or X3 for Xid and DCGM
   health then.
5. **Packs (P5).** `SignalSet`s for consumers' own sensors. On demand: a
   threshold profile kind ([decision](#threshold-presets)), signatures mapped
   to namespaces once a pack crosses an organization boundary or `community`
   needs proof ([decision](#decision-trust-and-integrity)), and cross-node
   consistency support (extra signals in `collect`, the check selection in the
   batch, and `SignalSet`s declared in files for results fed back;
   [decision](#the-collect-subcommand)).

**Before 1.0.** These cannot change afterwards without a major release, so they
land first: the signal rename, typed CEL, the check ID grammar and namespaces
for Go checks, removal of the config's flat layout, and the first stable schema
version (`v1`).

## Open questions and references

- Does anyone downstream want NVIDIA check updates without a new binary? That
  would bring the move of built-ins to YAML forward. See
  [Decision: where built-in checks live](#decision-where-built-in-checks-live).
- How cross-node consistency results come back to a node's verdict, when that
  work starts: as observations for NVHV checks to judge, or as the external
  system's own judgment. See [the `collect` subcommand](#the-collect-subcommand).

References:

- [#272](https://github.com/dsx-ai-factory/health-validation/issues/272),
  operator overrides of thresholds and actions.
- Design 0002, accumulators for derived measurements
  ([#318](https://github.com/dsx-ai-factory/health-validation/pull/318)), and
  its draft implementation
  ([#302](https://github.com/dsx-ai-factory/health-validation/pull/302)).
- [#164](https://github.com/dsx-ai-factory/health-validation/pull/164),
  `evaluate --input`.
- [AICR](https://github.com/NVIDIA/aicr), prior art for a YAML catalog loaded
  by a Go CLI.

## Implementation

Nothing is implemented. The spike that informed this design is on the
`spike/yaml-check-definitions` branch. It loads check files in
[`catalog/checkfile`](https://github.com/dsx-ai-factory/health-validation/tree/spike/yaml-check-definitions/catalog/checkfile)
and wires them into the CLI in
[`toolkit/app/checkfiles.go`](https://github.com/dsx-ai-factory/health-validation/blob/spike/yaml-check-definitions/toolkit/app/checkfiles.go).
The tests this document names, such as `TestBuiltinChecksRoundTrip` and
`TestProvenance`, are there too. It is evidence for the design, not code
proposed for merge. Implementation follows
[Suggested shape and phasing](#suggested-shape-and-phasing), starting with
#272.
