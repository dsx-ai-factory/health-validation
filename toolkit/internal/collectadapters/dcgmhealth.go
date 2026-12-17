// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package collectadapters

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/dsx-ai-factory/health-validation/catalog/dcgmhealth"
	"github.com/dsx-ai-factory/health-validation/catalog/health"
	"github.com/dsx-ai-factory/health-validation/collect/observation"
	healthsignals "github.com/dsx-ai-factory/health-validation/collect/signals/dcgmhealth"
)

const (
	dcgmHealthSource = "dcgm_health"
	// dcgmGPUEntityKind is DCGM's entity kind for a GPU group.
	dcgmGPUEntityKind = 1
	// dcgmHealthWarmup is how long DCGM must have watched a group before an empty
	// result for a system that needs sample history counts as a PASS. DCGM's rate
	// checks compare the first sample of the last minute with the latest, so it
	// does not depend on the update interval.
	dcgmHealthWarmup = time.Minute
)

// healthSystems maps each DCGM health-system bit to the system it fills.
var healthSystems = []struct {
	system dcgmhealth.System
	bit    uint64
}{
	{dcgmhealth.SystemPCIe, healthsignals.SystemPCIe},
	{dcgmhealth.SystemNVLink, healthsignals.SystemNVLink},
	{dcgmhealth.SystemMemory, healthsignals.SystemMemory},
	{dcgmhealth.SystemInfoROM, healthsignals.SystemInfoROM},
	{dcgmhealth.SystemThermal, healthsignals.SystemThermal},
	{dcgmhealth.SystemPower, healthsignals.SystemPower},
	{dcgmhealth.SystemDriver, healthsignals.SystemDriver},
}

// DCGMHealth builds one measurement of category per GPU from the node-wide DCGM
// passive-health report, for the health systems whose checks live in category
// (GPU, NVLink or PCIe). The first minute of a group's watch is a grace period:
// a system that needs sample history (see [dcgmhealth.NeedsHistory]) with no
// fault reads as insufficient history, not as a PASS. So does a system the
// report's hostengine is too old to evaluate (see [dcgmhealth.Unevaluated]),
// as unevaluated. A failure on one GPU affects only that GPU's systems.
// A failure no GPU owns, such as one system's error or a fault on a non-GPU
// entity, is one separate source failure of the category and leaves every GPU's
// results alone. The error text carries the DCGM status.
func DCGMHealth(category health.Category) *dcgmHealthAdapter {
	return &dcgmHealthAdapter{category: category, name: dcgmHealthSource + "_" + category.String()}
}

type dcgmHealthAdapter struct {
	name     string
	category health.Category
}

func (a *dcgmHealthAdapter) Name() string { return a.name }

func (a *dcgmHealthAdapter) Category() health.Category { return a.category }

func (a *dcgmHealthAdapter) Signals() map[string][]string {
	return map[string][]string{healthsignals.Report.ID(): dcgmhealth.MeasurementSignals(a.category)}
}

func (a *dcgmHealthAdapter) Errored(err error) []health.Measurement {
	return []health.Measurement{a.sourceFailure(err)}
}

func (a *dcgmHealthAdapter) sourceFailure(err error) health.Measurement {
	m := dcgmhealth.Errored(a.category, dcgmHealthSource, "", err)
	m.SetEntityKey(health.SourceEntity(adapterSource(a.category) + "." + dcgmHealthSource))
	return m.Value()
}

func (a *dcgmHealthAdapter) Build(obs []*observation.Observation) []health.Measurement {
	var report *observation.DCGMHealthReport
	var observedAt time.Time
	for _, o := range obs {
		if o.GetSignalId() != healthsignals.Report.ID() {
			continue
		}
		switch {
		case o.GetCollectionError() != nil:
			f := failureOf(o.GetCollectionError())
			return a.Errored(failureError{msg: "DCGM health collection failed: " + f.detail, timeout: f.timeout})
		case o.GetNoValue() != nil:
			return a.Errored(fmt.Errorf("DCGM health has no value: %s", o.GetNoValue().GetDetail()))
		case o.GetValue().GetDcgmHealthReport() != nil:
			report = o.GetValue().GetDcgmHealthReport()
			observedAt = o.GetObservedAt().AsTime()
		}
	}
	if report == nil {
		return a.Errored(errors.New("no DCGM health report was collected"))
	}
	return a.build(report, observedAt)
}

// failure is why DCGM data is missing. A timeout is kept apart from other
// causes so evaluation recommends retrying the collection, not checking it.
type failure struct {
	detail  string
	timeout bool
}

func failureOf(err *observation.CollectionError) failure {
	return failure{detail: describeCollectionError(err), timeout: err.GetCategory() == observation.CollectionErrorCategoryTimeout}
}

// failureError carries a failure's timeout flag into the measurement's errors.
type failureError struct {
	msg     string
	timeout bool
}

func (e failureError) Error() string { return e.msg }

func (e failureError) Is(target error) bool {
	return e.timeout && target == health.ErrCollectionTimeout
}

// nodeFailure is a failure naming health systems rather than one GPU.
type nodeFailure struct {
	failure
	systems uint64
}

// gpuHealth accumulates one GPU's results across the report's groups.
type gpuHealth struct {
	messages  map[uint64][]string
	worst     map[uint64]int64
	codes     map[uint64]map[int64]int64
	failures  map[uint64][]failure
	uuid      string
	pci       string
	slot      string
	requested uint64
	warming   uint64
}

func (a *dcgmHealthAdapter) build(report *observation.DCGMHealthReport, observedAt time.Time) []health.Measurement {
	gpus := make(map[string]*gpuHealth)
	var order []string
	var nodeFailures []nodeFailure

	for _, group := range report.GetGroupResults() {
		if group.GetEntityKind() != dcgmGPUEntityKind {
			continue
		}
		systems := group.GetSystems()
		warming := a.warmingSystems(group, observedAt)
		var members []string
		for _, entity := range group.GetEntityResults() {
			ref := entity.GetEntity().GetGpu()
			if ref == nil {
				nodeFailures = append(nodeFailures, nonGPUFailures(entity, systems)...)
				continue
			}
			key, slot := ref.GetUuid(), ref.GetBusId()
			if key == "" {
				// A GPU with no UUID is told apart by its local ID or address; with
				// neither, by position, so two of them never merge.
				key = "local:" + ref.GetSourceLocalId() + "|" + ref.GetBusId()
				slot = cmp.Or(ref.GetBusId(), ref.GetSourceLocalId())
				if slot == "" && ref.GetNative() != nil {
					key = fmt.Sprintf("native:%d", ref.GetNative().GetEntityId())
					slot = fmt.Sprintf("native-%d", ref.GetNative().GetEntityId())
				}
				if slot == "" {
					key, slot = fmt.Sprintf("unnamed:%d", len(order)), fmt.Sprintf("unnamed-%d", len(order))
				}
			}
			g := gpus[key]
			if g == nil {
				g = &gpuHealth{
					uuid: ref.GetUuid(), pci: ref.GetBusId(), slot: slot,
					messages: map[uint64][]string{}, worst: map[uint64]int64{}, codes: map[uint64]map[int64]int64{}, failures: map[uint64][]failure{},
				}
				gpus[key] = g
				order = append(order, key)
			}
			members = append(members, key)
			g.requested |= systems
			g.warming |= warming
			if entity.GroupMember != nil && !entity.GetGroupMember() {
				g.fail(systems, failure{detail: "GPU is not a member of the DCGM health group"})
			}
			for _, e := range entity.GetCollectionErrors() {
				g.fail(e.GetSystems(), failureOf(e.GetError()))
			}
			for _, incident := range entity.GetIncidents() {
				g.add(incident, systems)
			}
		}
		var groupFailures []failure
		if groupErr := group.GetCollectionError(); groupErr != nil {
			groupFailures = append(groupFailures, failureOf(groupErr))
		}
		if group.GetPossiblyTruncated() {
			groupFailures = append(groupFailures, failure{detail: "DCGM may have omitted incidents at its limit, so a system with none is not known to be healthy"})
		}
		for _, f := range groupFailures {
			for _, key := range members {
				gpus[key].fail(systems, f)
			}
			// A group that names no GPU has no one to blame, so it covers every GPU.
			if len(members) == 0 {
				nodeFailures = append(nodeFailures, nodeFailure{failure: f, systems: systems})
			}
		}
	}
	for system, systemErr := range report.GetSystemErrors() {
		nodeFailures = append(nodeFailures, nodeFailure{failure: failureOf(systemErr), systems: system})
	}

	// A failure no GPU owns is reported once, as a source failure of the
	// category, so every GPU keeps its own results and the gap stays visible
	// beside them.
	mine := a.systemBits()
	var unowned []string
	timeoutOnly := true
	for _, failure := range nodeFailures {
		if failure.systems&mine == 0 {
			continue
		}
		timeoutOnly = timeoutOnly && failure.timeout
		text := systemNames(failure.systems&mine) + ": " + failure.detail
		if !slices.Contains(unowned, text) {
			unowned = append(unowned, text)
		}
	}

	out := make([]health.Measurement, 0, len(order)+1)
	for _, key := range order {
		out = append(out, gpus[key].finish(a.category, report))
	}
	// One source failure however many errors there were: two measurements
	// under one source key would be ambiguous.
	if len(unowned) != 0 {
		out = append(out, a.sourceFailure(failureError{msg: "DCGM health incomplete for " + strings.Join(unowned, "; "), timeout: timeoutOnly}))
	}
	if len(out) == 0 {
		return a.Errored(errors.New("DCGM health report names no GPUs"))
	}
	return out
}

// warmingSystems returns the systems of group that need sample history and have
// been watched for less than the warm-up. A group with no watch start time is
// not warming: nothing says how long it has been watched.
func (a *dcgmHealthAdapter) warmingSystems(group *observation.DCGMHealthGroupResult, observedAt time.Time) uint64 {
	since := group.GetMonitoredSince()
	if since == nil || observedAt.Sub(since.AsTime()) >= dcgmHealthWarmup {
		return 0
	}
	var bits uint64
	for _, s := range healthSystems {
		if dcgmhealth.NeedsHistory(s.system) {
			bits |= s.bit
		}
	}
	return group.GetSystems() & bits
}

// nonGPUFailures turns the errors and faults of an entity that is no GPU, such
// as an IMEX domain, into failures: no GPU owns them, so they cover the
// systems they name on every GPU.
func nonGPUFailures(entity *observation.DCGMHealthEntityResult, groupSystems uint64) []nodeFailure {
	var failures []nodeFailure
	for _, e := range entity.GetCollectionErrors() {
		failures = append(failures, nodeFailure{failure: failureOf(e.GetError()), systems: e.GetSystems()})
	}
	for _, incident := range entity.GetIncidents() {
		if incident.NativeHealth != nil && int64(incident.GetNativeHealth()) == dcgmhealth.ResultPass {
			continue
		}
		systems := incident.GetSystem()
		if systems == healthsignals.SystemAll {
			systems = groupSystems
		}
		failures = append(failures, nodeFailure{failure: failure{detail: "DCGM reported a fault on a non-GPU entity: " + incident.GetMessage()}, systems: systems})
	}
	return failures
}

// systemNames lists the systems whose bits are set.
func systemNames(bits uint64) string {
	var names []string
	for _, s := range healthSystems {
		if bits&s.bit != 0 {
			names = append(names, string(s.system))
		}
	}
	return strings.Join(names, ", ")
}

// systemBits is the union of the health-system bits this adapter's category carries.
func (a *dcgmHealthAdapter) systemBits() uint64 {
	var bits uint64
	for _, s := range healthSystems {
		if slices.Contains(dcgmhealth.SystemsFor(a.category), s.system) {
			bits |= s.bit
		}
	}
	return bits
}

func (g *gpuHealth) add(incident *observation.DCGMHealthIncident, groupSystems uint64) {
	systems := incident.GetSystem()
	if systems == healthsignals.SystemAll {
		systems = groupSystems
	}
	if incident.NativeHealth == nil {
		g.fail(systems, failure{detail: "DCGM incident has no native health result: " + incident.GetMessage()})
		return
	}
	result := int64(incident.GetNativeHealth())
	if result != dcgmhealth.ResultWarn && result != dcgmhealth.ResultFail && result != dcgmhealth.ResultPass {
		g.fail(systems, failure{detail: fmt.Sprintf("DCGM incident has unrecognized health result %d: %s", result, incident.GetMessage())})
		return
	}
	for _, s := range healthSystems {
		if systems&s.bit == 0 {
			continue
		}
		g.worst[s.bit] = max(g.worst[s.bit], result)
		if result > dcgmhealth.ResultPass {
			if g.codes[s.bit] == nil {
				g.codes[s.bit] = map[int64]int64{}
			}
			g.codes[s.bit][int64(incident.GetErrorCode())] = max(g.codes[s.bit][int64(incident.GetErrorCode())], result)
		}
		if !slices.Contains(g.messages[s.bit], incident.GetMessage()) {
			g.messages[s.bit] = append(g.messages[s.bit], incident.GetMessage())
		}
	}
}

func (g *gpuHealth) fail(systems uint64, f failure) {
	for _, s := range healthSystems {
		if systems&s.bit != 0 {
			g.failures[s.bit] = append(g.failures[s.bit], f)
		}
	}
}

func (g *gpuHealth) describe(f failure) error {
	return failureError{msg: fmt.Sprintf("DCGM health unavailable for GPU %s (PCI %s): %s", cmp.Or(g.uuid, g.slot), g.pci, f.detail), timeout: f.timeout}
}

// finish builds the measurement for category. A system the report did not cover
// fails, so it reads UNKNOWN and never a silent PASS.
func (g *gpuHealth) finish(category health.Category, report *observation.DCGMHealthReport) health.Measurement {
	m := dcgmhealth.New(category, g.uuid, g.pci)
	if g.uuid == "" {
		details := []string{"GPU UUID unavailable"}
		timeout, failed := true, false
		for _, s := range healthSystems {
			if slices.Contains(dcgmhealth.SystemsFor(category), s.system) {
				for _, f := range g.failures[s.bit] {
					timeout, failed = timeout && f.timeout, true
					if !slices.Contains(details, f.detail) {
						details = append(details, f.detail)
					}
				}
				// A provisional key carries no values, so a reported fault
				// travels in the error text.
				if g.worst[s.bit] > dcgmhealth.ResultPass {
					details = append(details, fmt.Sprintf("DCGM reported %s health result %d: %s", s.system, g.worst[s.bit], strings.Join(g.messages[s.bit], "; ")))
				}
			}
		}
		m.AddError(g.describe(failure{detail: strings.Join(details, "; "), timeout: timeout && failed}), dcgmhealth.MeasurementSignals(category)...)
		m.SetEntityKey(health.ProvisionalEntity("dcgm", g.slot))
		return m.Value()
	}
	for _, s := range healthSystems {
		if !slices.Contains(dcgmhealth.SystemsFor(category), s.system) {
			continue
		}
		signals := dcgmhealth.SystemSignals(s.system)
		failures := g.failures[s.bit]
		switch {
		case g.worst[s.bit] > dcgmhealth.ResultPass:
			// A fault DCGM did report outranks data it could not read: the check
			// is at least that severe, and the gap is named beside the fault.
			notes := slices.Clone(g.messages[s.bit])
			for _, f := range failures {
				notes = append(notes, "DCGM data incomplete: "+f.detail)
			}
			m.Set(s.system, g.worst[s.bit], g.codes[s.bit], strings.Join(notes, "\n"))
		case len(failures) != 0:
			for _, f := range failures {
				m.AddError(g.describe(f), signals...)
			}
		case report.GetRequestedSystems()&s.bit == 0 || g.requested&s.bit == 0:
			m.AddError(g.describe(failure{detail: "system not reported by DCGM"}), signals...)
		default:
			// With no fault to report, a system that needs history it has not
			// had yet is not a PASS.
			result, notes := g.worst[s.bit], g.messages[s.bit]
			if result == dcgmhealth.ResultPass && g.warming&s.bit != 0 {
				result = dcgmhealth.ResultInsufficientHistory
			}
			// Nor is one the hostengine accepts a watch for without evaluating it.
			if version := report.GetHostengineVersion(); result == dcgmhealth.ResultPass && dcgmhealth.Unevaluated(s.system, version) {
				result = dcgmhealth.ResultUnevaluated
				notes = append(slices.Clone(notes), "The hostengine runs DCGM "+version+".")
			}
			m.Set(s.system, result, g.codes[s.bit], strings.Join(notes, "\n"))
		}
	}
	return m.Value()
}

// describeCollectionError renders a collect error with the DCGM status it carries.
func describeCollectionError(err *observation.CollectionError) string {
	parts := make([]string, 0, 3)
	for _, p := range []string{err.GetOperation(), err.GetSourceError(), err.GetDetail()} {
		if p != "" {
			parts = append(parts, p)
		}
	}
	if len(parts) == 0 {
		return "unknown DCGM error"
	}
	return strings.Join(parts, ": ")
}
