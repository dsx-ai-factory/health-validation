# Feasibility: check definitions in YAML

Working notes from a spike, to feed a numbered design proposal. Not a
proposal; each decision section says whether it is open or decided.

| Field | Value |
| --- | --- |
| Status | Spike / feasibility |
| Created | 2026-12-10 |
| Branch | `worktree-spike+yaml-check-definitions` (based on `main` at `13ae34a9`) |
| Code | [`catalog/checkfile`](../../../catalog/checkfile), [`toolkit/app/checkfiles.go`](../../../toolkit/app/checkfiles.go) |

## Verdict

**Feasible, with no blocker in the check data model.** `health.CheckDefinition`
is already pure data (the extension guide says so, and `healthdump` already
serializes it). The spike loads YAML into the existing struct with no change to
it, and every one of the 165 built-in checks, including all 109 Xid checks and
the 38 DCGM health checks, survives YAML → parse → `Catalog.Register` as an
identical definition.

The real work is not expressing checks in YAML. It is the four places where the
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

Each has a contained fix, listed below. Item 2 is the one that needs a small
model change (a declarative "what this check judges" field) before third-party
Xid and DCGM checks are first-class.

## What the spike shows

All of these pass under `go test` and `bazel test` (darwin; the Linux nogo
pass was not run).

| Test | What it shows |
| --- | --- |
| `catalog/checkfile` `TestBuiltinChecksRoundTrip` | All 165 built-ins export to YAML (about 4,600 lines expanded), parse, register, and match the Go definitions byte for byte as JSON. |
| `TestCompactXidMatchesBuiltin` | Hand-written YAML using anchors and merge keys (`<<: *xid_base`) reproduces Go-generated Xid checks exactly, one from each family: critical, critical with bespoke message, warning, NVLink5 Fatal/Nonfatal. |
| `TestPrivateCheckExtendsCatalog` | A private check reading built-in GPU signals registers beside the stock catalog and evaluates, with a custom remediation step. |
| `TestProvenance` | A file that omits `provenance` loads as `private`; `nvidia` is refused unless the loader is told the source is trusted. |
| `TestStrictErrorsNameTheLine` | Unknown fields at any depth and unsupported `apiVersion` are rejected, with `file:line` and the check ID. |
| `TestCustomXidCodeIsStillReportedUnknown` | **Hurdle:** a YAML check for Xid 999 fires, but `gpu_xid_unknown` also reports 999, and the custom check's `events` include other codes. |
| `TestCELRuntimeErrorFailsTheBatch` | **Hurdle:** `xid_counts[999] >= 1` (no `in` guard) registers, then fails `EvaluateAll` for the whole node with `no such key`. |
| `TestCELTypeErrorsSurfaceAtEvaluation` | **Hurdle:** `double < string` registers and fails only at evaluation. Mixed int/double comparison works. |
| `TestBuiltinRulesTypeCheck` | With CEL variables typed from the measurement structs (by reflection) and from each threshold's `ValueType`, all 265 built-in rules still type-check: typing would reject none of today's rules. |
| `TestTypedCELCatchesMistakesAtLoad` | The same typed environment rejects `double < string` and `string + int` at load, and still accepts `double < 600`. |
| `toolkit/app` `TestRunLoadsChecksFlag` | `health-validation run --checks acme.yaml` evaluates the file's checks in the stock binary. |
| `TestCheckIDNamespace` | A file must declare `metadata.namespace` and qualify every ID with it. The ID grammar, the 63-character cap, the reserved `nvidia` namespace, and dependency syntax are enforced at load. |
| `TestBuiltinIDsAreUnqualified` | No built-in ID carries a namespace, so no built-in can take a file check's ID. |
| `toolkit/app` `TestConfigCheckFilesAndOverrides` | `check_files:` in the config loads files relative to it, and `checks.<id>.<param>` overrides apply to them like any other check. The namespaced ID works as the config key and reaches the override audit's `CHECK_ID` whole. |
| `toolkit/app` `TestConfigDisablesNamespacedCheck` | `disabled_checks` accepts a namespaced ID. |

The CLI change is small because the seam already exists: `App.WithChecks`
queues definitions that `buildCatalog` registers after the built-ins, and
config overrides, `disabled_checks`, experimental opt-in, collection planning
(`RunnableChecks` → required signals → collect sources) and the override audit
all already treat those checks like built-ins. The spike only feeds parsed
files into the same list.

## What can and cannot move to YAML

| Piece | Today | In YAML? |
| --- | --- | --- |
| Check identity, classification, applicability (arch, context, cadence), required signals, thresholds and governance, rules (CEL), messages, recommended actions, dependencies | `CheckDefinition` fields | Yes, as is. |
| Measurement types and their signals (struct fields, `Category`, entity identity) | Go structs per domain | No. A check can only name signals a measurement type in the binary carries; a new signal still needs Go and a custom build, as the proposal assumes. |
| Collect sensors and adapters | Go | No. |
| Derived signals that need decoding (Xid 74 register groups, sub-Xid codes, Xid 154 recovery actions, DCGM code splits) | Go on the measurement | No; checks in YAML can read them. |
| Coverage and scoping for catch-all checks (Xid, DCGM) | Go tables | Needs a declarative field; see hurdle H2. |
| `Category` values | Closed Go enum | No; a new category is a new measurement domain, which is Go anyway. |

## Hurdles

Ordered by how much they affect the design. None blocks it.

### H1. Trust and defaults

`Provenance` zero value is `NVIDIA`, and `CheckVerdict.NVIDIAEndorsed =
cd.Provenance == health.NVIDIA`
([evaluate.go](../../../catalog/internal/evaluation/evaluate.go)). YAML that
omits the field is NVIDIA-endorsed. Other zero values carry meaning too:
`MaturityLevel` defaults to `stable`, `SchedulingCadence` to `CONTINUOUS`,
`ConditionScope` to `NODE`.

The Go path deliberately passes provenance through (`TestWithChecksPreservesProvenance`):
compiled code is the consumer's own. A file read at runtime is a different trust
boundary. The spike's loader defaults omitted provenance to `private` and
refuses `nvidia` from any file but the binary's own. Decide also whether
`community` ("NVIDIA-reviewed") needs proof, such as a signature, once
packs are shared.

### H2. Xid and DCGM logic keyed on Go tables

The engine itself is generic: the only Go logic keyed on a check ID is in
`catalog/xid` (and `dcgmhealth.IsCheck` in the `collect` subcommand). But the
generated families have four couplings:

| Coupling | Where | Effect on a YAML check |
| --- | --- | --- |
| Catch-all coverage | `builtinCovered` (Xid), `covered(system, code)` (DCGM) from Go tables | A code a YAML check covers is also reported by `gpu_xid_unknown` / `dcgm_health_unknown_*`. |
| Per-check event scoping | `checkScopes` map by check ID ([scope.go](../../../catalog/xid/scope.go)) | A YAML check's `observed_values.events` holds every code's events. The code comments this as a known shortcut. |
| Derived value depends on check table | `subXidCodeCounts` counts only sub-components with Go sub-code checks (`hasSubXidCodeChecks`) | A YAML per-subcode check for a subtype the Go table does not list always sees zero. |
| Rule literals mirror Go decoder keys | Xid 74 group keys (`fabric_reset`, `ecc`, ...), Xid 154 action codes (`"0x1"`), sub-code labels (`"149.4"`) | Correct only while YAML rules and Go decoders agree; drift is caught only by tests. |

The fix is to make "what this check judges" a declared property of the check
rather than a Go table keyed by its ID, for example:

```yaml
- id: acme.gpu_xid_999
  category: xid
  covers:            # name to be decided
    xid_codes: [999]
  ...
```

Coverage, scoping, and the sub-code derivation then read the registered
definitions. This is the same idea as `xid.Accumulator{CoveredCodes:
map[checkID][]code}` on `spike/xid-accumulator-v2`, moved from the accumulator's
Go configuration into the check, where a file can carry it. It should land
with or after the accumulator work, since both change who owns coverage.

### H3. One bad rule takes down the node's verdict

`EvaluateBatch` returns on the first CEL evaluation error
([evaluate.go](../../../catalog/internal/evaluation/evaluate.go), `evaluating %q: %w`),
which the CLI turns into exit 2 with no verdict. For built-ins that is a
reasonable fail-closed choice backed by tests. For a third-party file it means
any author's mistake removes every other check's result. The most common CEL
mistake, indexing a map without an `in` guard, cannot be caught at load time.

Options: report a per-check evaluation error as an UNKNOWN verdict naming the
check (for all checks, or only non-NVIDIA ones), and bound CEL cost
(`cel.CostLimit`, `cel.InterruptCheckFrequency`) so a pathological
comprehension cannot stall a run. Weighed in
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
file instead.

### H5. The file format is a new public surface

The spike decodes YAML → JSON → struct through `CheckDefinition`'s JSON tags.
That is the quickest proof, but in production it would make Go field names part
of the file contract, and it exposes today's enum spellings, which mix cases
(`severity: CRITICAL`, `scheduling_cadence: CONTINUOUS`, but
`maturity_level: stable`, `provenance: nvidia`, `category: xid`). It also routes
numbers through `float64` (an `int64` threshold above 2^53 would lose precision),
and `timeout` would be nanoseconds.

Recommend a dedicated versioned schema (`apiVersion: .../v1alpha1`, `kind:
CheckSet`) converted to `health.CheckDefinition`, in the style of Kubernetes
versioned types, so the Go struct and the file can evolve separately. AICR's
policy is a ready model: file-format version separate from the release version,
additive-only within a version, and unknown versions rejected (see below). It would
accept enums case-insensitively and durations as strings, and generate a JSON
Schema for editor completion.

### H6. Empty and absent differ

The round trip caught this: `ib_port_state`'s `excluded_link_layers` defaults
to an empty list, and an absent `value` means "operator must supply one". The
schema and any exporter must keep `value: []` distinct from no `value`.

### H7. Check ID namespace

`Register` rejects a duplicate ID, which is the right fail-fast default (AICR
lets the later of two same-named files win silently and regrets it). But a
built-in that NVIDIA adds later can then take an ID a deployed file already
uses, and after the upgrade every node carrying that file fails to start.
Decided: files namespace their IDs (`acme.gpu_clock_floor`) and built-ins never
do. See [Decision: check ID namespace](#decision-check-id-namespace).

### H8. Signal reference for authors

YAML authors need the signal vocabulary (name, type, unit, per-entity or
node-wide, category) that Go authors get from `Signal*` constants. Generate it
with the Check Catalog reference pages, and feed it to the JSON Schema.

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

Whether to move them at all is weighed in
[Decision: where built-in checks live](#decision-where-built-in-checks-live).

### H10. Shared packs

If files are shared between organizations, they become a supply-chain input that
decides node drains. Consider integrity (digest pinning, signatures), recording
the source pack and version on each verdict for audit, CEL cost limits (H3), and
yaml.v3's alias expansion limits for hostile input.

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

A further option, independent of these: once a check declares its codes (H2),
the engine could scope signals before evaluating rules, so every per-code check
shares one rule (`size(events) >= occurrences`). That is more compact, but it
changes evaluation semantics, and Xid 45's "accompanied by another Xid" rule
needs unscoped data.

A template or matrix construct in the file format (one entry expanded per code)
is possible but not recommended at first. Anchors cover the sharing, and an
embedded template language is the part of Helm everyone regrets.

## Decision: where built-in checks live

Open; recommendation below. The choice is not binary: generated families are
about three quarters of the catalog (109 Xid and 38 DCGM health checks, against
18 hand-written ones), so "built-ins in YAML" splits into all or only the
hand-written ones.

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

### Recommendation

Start with A, plus two rules that capture most of B's benefit:

1. **Parity gate.** A CI test that every built-in round-trips through the file
   format to an identical definition, so a built-in the format cannot express
   fails the build. `TestBuiltinChecksRoundTrip` already is this test.
2. **No Go-only shortcuts.** No Go logic keyed on a check ID. This forces H2's
   declarative coverage to exist for everyone, which is the real damage two
   authoring paths could do.

Move to C once the schema reaches beta and H2 has landed. Decide Xid and DCGM
health then, by who maintains those tables and whether separately shipped
packs are wanted.

### Questions that settle it

- Will contributors who do not write Go (hardware experts, PMs) edit built-in
  checks or thresholds?
- Does anyone downstream want NVIDIA check updates without a new binary?

## Decision: per-check error isolation

Open; recommendation below. Expands H3.

### Today

Two errors can escape one check's evaluation: a CEL runtime error (missing map
key, a type mismatch not caught statically, division by zero, overflow, a
non-boolean result) and a threshold resolution error (rare, since overrides are
validated at config load). Either aborts the whole batch
([evaluate.go](../../../catalog/internal/evaluation/evaluate.go),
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

### Recommendation

Isolate for every check, as UNKNOWN with `monitor` and a distinct remediation
action (name to be decided, such as `fix_check_definition`), with a strict mode
for CI and an evaluation-error metric. It keeps the fail-closed stance on
health (an unassessed node never reads as healthy), stops one rule from erasing
the verdict, never drains for a definition bug, and needs no schema change.
The cost is a fleet-wide exit 1 while a broken pack is deployed, which lint and
pack tests should make rare.

### Question that settles it

Is a fleet-wide UNKNOWN worse, in consumers' eyes, than silently lost coverage?
If so, choose the skip shape and accept the schema bump.

## Decision: check ID namespace

Decided: option C, a required publisher namespace for every check that is not
built in. Expands H7. The spike's loader enforces it; the separator and three
smaller points are still open (below).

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
make. That is why the namespace matters most for files.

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

- **Grammar.** `[<namespace>.]<name>`. The namespace is lowercase letters,
  digits and inner hyphens (`acme-corp`); the name is lowercase snake_case; at
  most one separator; at most 63 characters, the length of a Kubernetes label
  value (the longest built-in is 56).
- **One namespace per file.** A file declares `metadata.namespace`, and every
  check ID in it must be `<namespace>.<name>`. The full ID is written on each
  check, so the file, the verdict, the config and the metrics all show the same
  string. Several files may share a namespace.
- **Unqualified means built-in.** Only a trusted source (the binary's embedded
  files) may omit the namespace. `TestBuiltinIDsAreUnqualified` keeps every
  built-in unqualified, and the round-trip parity test now also runs the
  grammar over every built-in.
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
- **Where built-ins live.** Embedded files are trusted and keep unqualified IDs.
- **Go `WithChecks`.** The grammar should apply at `Register` to every check.
  Every built-in passes it, and of the 131 ID literals in the repo's Go code
  the six that fail are verdict-aggregation fixtures and the audit's newline
  test, none of them registered. The namespace should be recommended for Go
  extensions, not required: the extension guide's `gpu_clock_capped` becomes
  `acme.gpu_clock_capped`. Go authors already meet a collision in CI.
- **Config.** Overrides and disables name the full ID. A namespace also allows
  an optional pack-wide switch (`disabled_checks: [acme.*]`).
- **Promotion.** If NVIDIA adopts a pack check as a built-in, its ID changes
  (`acme.gpu_clock_floor` → `gpu_clock_floor`), a breaking rename for anyone
  keyed on it. An `aliases:` field could cover that later.
- **Squatting.** Nobody owns a namespace. Two publishers on one namespace
  collide only on identical IDs, and the load error names both files.

### Still open

1. **Separator.** The spike uses `.`, which follows Ansible Galaxy and
   OpenTelemetry naming and is valid in a Kubernetes label value. It clashes
   with dotted paths: the audit's message text reads
   `acme.cpu_online_floor.min_online_cpus` (the `CHECK_ID` field is
   unaffected), docs write `checks.<id>.<param>`, and tools such as `yq` and
   `helm --set` split keys on dots. `/` avoids those but is not valid in a
   Kubernetes label value. Settle it by asking downstream consumers whether any
   copies `check_id` into a restricted alphabet (labels, annotations, metric
   names, file names); the same answer keeps or drops the 63-character cap.
2. **Go path.** Recommend the namespace until 1.0, or require it now, while
   pre-1.0 breaks are cheap.
3. **One namespace per file.** The spike's rule. Relax it only if a real pack
   needs several.
4. **NVIDIA packs outside the binary.** If NVIDIA publishes checks outside the
   binary, an `nvidia.` pack needs a trust mechanism such as signing, beyond
   the namespace. If not, `nvidia` stays reserved for trusted sources.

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

1. Ship built-in checks (if they move to YAML) through the same loader as user
   files, from an `embed.FS`, and record each check's source (built-in, or file
   and pack) for debug output and possibly the verdict.
2. A user file adds checks. It does not replace a built-in by matching its ID:
   that stays the duplicate-ID error `Register` gives today. If replacement is
   ever wanted, make it explicit (`replaces: <id>`) and not field-silent.
3. Keep operator tuning in the existing config overlay (`checks.<id>.<param>`,
   `disabled_checks`, `experimental`), which already enforces the owner's
   governance (fixed, default, adjustable with bounds), so files and overrides
   stay separate layers. A pack that wants to ship tuned defaults for built-ins
   would be a separate, narrower kind (a threshold profile), not a check file.
4. Fail closed on `apiVersion`/`kind` on every entry point, strict decoding for
   every kind, all files staged and registered only if all pass.
5. Add a `checks validate` (lint) command that collects all diagnostics with
   JSON output, and a generated JSON Schema with a frozen-baseline compatibility
   test.
6. Document list semantics (nil vs `[]`) once, and apply them the same way in
   files and overrides (see H6).
7. Read user directories defensively: `os.OpenRoot`, per-file size caps.

## Suggested shape and phasing

1. **Loader and CLI (P1).** Versioned schema in `catalog/` (no toolkit
   dependency), strict decoding, safe defaults (H1), load-time coverage and typed
   CEL (H4), `--checks` (files or directories, repeatable), `check_files:` in
   config, [namespaced IDs](#decision-check-id-namespace) (H7), and
   `health-validation checks lint|list`. Keep the round-trip test as a parity
   gate over every built-in. Before third-party files are supported, settle
   [per-check error isolation](#decision-per-check-error-isolation) (H3).
2. **Declarative Xid and DCGM coverage (P2).** Make what a check judges a field
   on the check (H2), with or after the accumulator work.
3. **Built-ins (P3).** Per the [decision](#decision-where-built-in-checks-live):
   if adopted, move the 18 hand-written built-ins to embedded YAML (`go:embed`,
   loaded as trusted); for Xid and DCGM choose X1, X2 or X3.
4. **Packs (P4).** Distribution and integrity (H10), pack metadata on verdicts,
   override profiles.

## Open questions

- Should NVHV's own checks move to YAML at all, or only the extension path?
  See [Decision: where built-in checks live](#decision-where-built-in-checks-live).
- Per-check evaluation errors: UNKNOWN or skip, and for which checks? See
  [Decision: per-check error isolation](#decision-per-check-error-isolation).
- Check ID separator (`.` or `/`), and whether Go extensions must use a
  namespace. See [Decision: check ID namespace](#decision-check-id-namespace).
- Does a shared pack need `community` provenance and a signature?
- Should a pack be able to ship threshold presets for built-in checks, or only
  new checks? (AICR's answer for its equivalent is a narrow, owner-allowlisted
  overlay kind.)
- Load directories (`--checks dir/`) as AICR's `--data` does, or only named
  files?
