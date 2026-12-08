// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package collectadapters

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/dsx-ai-factory/health-validation/catalog"
	"github.com/dsx-ai-factory/health-validation/catalog/dcgmhealth"
	"github.com/dsx-ai-factory/health-validation/catalog/health"
	"github.com/dsx-ai-factory/health-validation/collect/observation"
	healthsignals "github.com/dsx-ai-factory/health-validation/collect/signals/dcgmhealth"
)

const allGPUSystems = healthsignals.GPUSystems

func gpuEntity(uuid, bus string, incidents ...*observation.DCGMHealthIncident) *observation.DCGMHealthEntityResult {
	return &observation.DCGMHealthEntityResult{
		Entity:    &observation.ObservationTarget{Kind: &observation.ObservationTarget_GPU{Gpu: &observation.GPURef{Uuid: uuid, BusId: bus}}},
		Incidents: incidents,
	}
}

func incident(system uint64, result observation.DCGMHealthResult, message string) *observation.DCGMHealthIncident {
	return &observation.DCGMHealthIncident{System: system, NativeHealth: &result, Message: message}
}

// withCode sets the DCGM error code an incident carries.
func withCode(i *observation.DCGMHealthIncident, code uint64) *observation.DCGMHealthIncident {
	i.ErrorCode = code
	return i
}

func gpuGroup(entities ...*observation.DCGMHealthEntityResult) *observation.DCGMHealthGroupResult {
	return &observation.DCGMHealthGroupResult{EntityKind: 1, Systems: allGPUSystems, EntityResults: entities}
}

func report(groups ...*observation.DCGMHealthGroupResult) *observation.DCGMHealthReport {
	return &observation.DCGMHealthReport{RequestedSystems: allGPUSystems, GroupResults: groups}
}

func reportObservation(r *observation.DCGMHealthReport) *observation.Observation {
	return &observation.Observation{
		SignalId: healthsignals.Report.ID(), Source: "dcgm", Target: observation.NodeTarget(""),
		ObservedAt: timestamppb.New(time.Unix(1, 0)),
		Outcome:    &observation.Observation_Value{Value: &observation.Value{Kind: &observation.Value_DCGMHealthReport{DcgmHealthReport: r}}},
	}
}

// signalValues reads a measurement's fields by their json signal names, the way
// evaluation does, so tests read every category's measurement alike.
func signalValues(m health.Measurement) map[string]any {
	v := reflect.Indirect(reflect.ValueOf(m))
	out := map[string]any{}
	for i := range v.NumField() {
		if tag, _, _ := strings.Cut(v.Type().Field(i).Tag.Get("json"), ","); tag != "" {
			out[tag] = v.Field(i).Interface()
		}
	}
	return out
}

func buildFor(t *testing.T, category health.Category, obs ...*observation.Observation) []health.Measurement {
	t.Helper()
	return DCGMHealth(category).Build(obs)
}

// build returns the GPU category's measurements.
func build(t *testing.T, obs ...*observation.Observation) []health.Measurement {
	t.Helper()
	return buildFor(t, health.GPU, obs...)
}

func byGPU(t *testing.T, ms []health.Measurement, uuid string) health.Measurement {
	t.Helper()
	for _, m := range ms {
		if signalValues(m)[dcgmhealth.SignalGPUID] == uuid {
			return m
		}
	}
	t.Fatalf("no measurement for %s in %+v", uuid, ms)
	return nil
}

func failedSignals(m health.Measurement) []string {
	var out []string
	for _, e := range m.Errors() {
		out = append(out, e.FailedSignals()...)
	}
	slices.Sort(out)
	return out
}

func errorText(m health.Measurement) string {
	var parts []string
	for _, e := range m.Errors() {
		parts = append(parts, e.Err().Error())
	}
	return strings.Join(parts, "; ")
}

// sourceFailures returns the source-level failures among ms.
func sourceFailures(ms []health.Measurement) []health.Measurement {
	return slices.DeleteFunc(slices.Clone(ms), func(m health.Measurement) bool { return !keyOf(m).SourceLevel() })
}

// gpuMeasurements returns the per-GPU measurements among ms.
func gpuMeasurements(ms []health.Measurement) []health.Measurement {
	return slices.DeleteFunc(slices.Clone(ms), func(m health.Measurement) bool { return keyOf(m).SourceLevel() })
}

func sorted(s []string) []string { slices.Sort(s); return s }

func keyOf(m health.Measurement) health.EntityKey { return m.(health.EntityKeyed).EntityKey() }

func TestDCGMHealthAdapterMetadata(t *testing.T) {
	want := map[health.Category]string{health.GPU: "dcgm_health_gpu", health.NVLink: "dcgm_health_nvlink", health.PCIe: "dcgm_health_pcie"}
	for category, name := range want {
		a := DCGMHealth(category)
		if a.Name() != name || a.Category() != category {
			t.Errorf("adapter = (%q, %v), want (%s, %v)", a.Name(), a.Category(), name, category)
		}
		feeds := a.Signals()
		if got := feeds[healthsignals.Report.ID()]; !slices.Equal(got, dcgmhealth.MeasurementSignals(category)) || len(feeds) != 1 {
			t.Errorf("%s feeds = %v, want the report feeding every %s signal", name, feeds, category)
		}
	}
}

func TestDCGMHealthPassesEveryGPUWithNoIncidents(t *testing.T) {
	r := reportObservation(report(gpuGroup(gpuEntity("GPU-A", "0000:19:00.0"), gpuEntity("GPU-B", "0000:1a:00.0"))))
	for _, category := range dcgmhealth.Categories() {
		got := buildFor(t, category, r)
		if len(got) != 2 {
			t.Fatalf("%s measurements = %d, want one per GPU", category, len(got))
		}
		for _, m := range got {
			for name, value := range signalValues(m) {
				switch v := value.(type) {
				case int64:
					if v != 0 {
						t.Errorf("%s %s = %d, want PASS", category, name, v)
					}
				case string:
					if name != dcgmhealth.SignalGPUID && name != dcgmhealth.SignalPCIAddress && v != "" {
						t.Errorf("%s %s = %q, want no incidents", category, name, v)
					}
				}
			}
			if len(m.Errors()) != 0 {
				t.Errorf("%s errors = %v, want none", category, m.Errors())
			}
		}
		if pci := signalValues(byGPU(t, got, "GPU-A"))[dcgmhealth.SignalPCIAddress]; pci != "0000:19:00.0" {
			t.Errorf("%s PCI address = %v, want 0000:19:00.0", category, pci)
		}
	}
}

func TestDCGMHealthMapsIncidentsToSystems(t *testing.T) {
	r := reportObservation(report(gpuGroup(
		gpuEntity("GPU-A", "0000:19:00.0",
			withCode(incident(healthsignals.SystemMemory, observation.DCGMHealthResultWarn, "pending retirement"), 6),
			withCode(incident(healthsignals.SystemMemory, observation.DCGMHealthResultWarn, "row remap failed"), 80),
			withCode(incident(healthsignals.SystemMemory, observation.DCGMHealthResultFail, "row remap failed"), 80),
			withCode(incident(healthsignals.SystemMemory, observation.DCGMHealthResultFail, "row remap failed"), 80),
			withCode(incident(healthsignals.SystemPCIe, observation.DCGMHealthResultWarn, "replay"), 3),
			withCode(incident(healthsignals.SystemNVLink, observation.DCGMHealthResultFail, "link"), 14),
			withCode(incident(healthsignals.SystemInfoROM, observation.DCGMHealthResultWarn, "rom"), 9),
			withCode(incident(healthsignals.SystemThermal, observation.DCGMHealthResultFail, "hot"), 42),
			withCode(incident(healthsignals.SystemPower, observation.DCGMHealthResultWarn, "watts"), 12),
			withCode(incident(healthsignals.SystemDriver, observation.DCGMHealthResultFail, "reset"), 125),
		),
		gpuEntity("GPU-B", "0000:1a:00.0"),
	)))
	want := map[string]any{
		dcgmhealth.SignalMemoryResult: dcgmhealth.ResultFail, dcgmhealth.SignalMemoryIncidents: "pending retirement\nrow remap failed",
		dcgmhealth.SignalPCIeResult: dcgmhealth.ResultWarn, dcgmhealth.SignalPCIeIncidents: "replay",
		dcgmhealth.SignalNVLinkResult: dcgmhealth.ResultFail, dcgmhealth.SignalNVLinkIncidents: "link",
		dcgmhealth.SignalInfoROMResult: dcgmhealth.ResultWarn, dcgmhealth.SignalInfoROMIncidents: "rom",
		dcgmhealth.SignalThermalResult: dcgmhealth.ResultFail, dcgmhealth.SignalThermalIncidents: "hot",
		dcgmhealth.SignalPowerResult: dcgmhealth.ResultWarn, dcgmhealth.SignalPowerIncidents: "watts",
		dcgmhealth.SignalDriverResult: dcgmhealth.ResultFail, dcgmhealth.SignalDriverIncidents: "reset",
		dcgmhealth.SignalMemoryCodes: map[int64]int64{6: dcgmhealth.ResultWarn, 80: dcgmhealth.ResultFail}, dcgmhealth.SignalPCIeCodes: map[int64]int64{3: dcgmhealth.ResultWarn},
		dcgmhealth.SignalNVLinkCodes: map[int64]int64{14: dcgmhealth.ResultFail}, dcgmhealth.SignalInfoROMCodes: map[int64]int64{9: dcgmhealth.ResultWarn},
		dcgmhealth.SignalThermalCodes: map[int64]int64{42: dcgmhealth.ResultFail}, dcgmhealth.SignalPowerCodes: map[int64]int64{12: dcgmhealth.ResultWarn},
		dcgmhealth.SignalDriverCodes: map[int64]int64{125: dcgmhealth.ResultFail}, dcgmhealth.SignalUnknownCodes: map[int64]int64{},
	}
	for _, category := range dcgmhealth.Categories() {
		got := buildFor(t, category, r)
		a := byGPU(t, got, "GPU-A")
		if len(a.Errors()) != 0 {
			t.Fatalf("%s unexpected errors: %v", category, a.Errors())
		}
		values := signalValues(a)
		for _, system := range dcgmhealth.SystemsFor(category) {
			for _, signal := range dcgmhealth.SystemSignals(system) {
				if !reflect.DeepEqual(values[signal], want[signal]) {
					t.Errorf("%s %s = %v, want %v", category, signal, values[signal], want[signal])
				}
			}
		}
		for name, value := range signalValues(byGPU(t, got, "GPU-B")) {
			if v, ok := value.(int64); ok && v != 0 {
				t.Errorf("%s GPU-B %s = %d, want unaffected by GPU-A's incidents", category, name, v)
			}
		}
	}
}

func TestDCGMHealthGroupWideIncidentAppliesToEverySystem(t *testing.T) {
	r := reportObservation(report(gpuGroup(
		gpuEntity("GPU-A", "0000:19:00.0", incident(healthsignals.SystemAll, observation.DCGMHealthResultWarn, "all")),
	)))
	for _, category := range dcgmhealth.Categories() {
		values := signalValues(buildFor(t, category, r)[0])
		for _, system := range dcgmhealth.SystemsFor(category) {
			if got := values["dcgm_"+string(system)+"_result"]; got != dcgmhealth.ResultWarn {
				t.Errorf("%s %s = %v, want WARN", category, system, got)
			}
		}
	}
}

func TestDCGMHealthEntityErrorAffectsOnlyThatGPUAndSystem(t *testing.T) {
	bad := gpuEntity("GPU-A", "0000:19:00.0")
	bad.CollectionErrors = []*observation.DCGMHealthEntityError{{
		Systems: healthsignals.SystemThermal,
		Error:   &observation.CollectionError{Operation: "HealthCheck", SourceError: "DCGM_ST_NOT_SUPPORTED", Detail: "thermal watch"},
	}}
	r := reportObservation(report(gpuGroup(bad, gpuEntity("GPU-B", "0000:1a:00.0"))))
	got := buildFor(t, health.GPU, r)
	a, b := byGPU(t, got, "GPU-A"), byGPU(t, got, "GPU-B")
	if want := sorted(dcgmhealth.SystemSignals(dcgmhealth.SystemThermal)); !slices.Equal(failedSignals(a), want) {
		t.Errorf("GPU-A failed signals = %v, want %v", failedSignals(a), want)
	}
	for _, want := range []string{"DCGM_ST_NOT_SUPPORTED", "HealthCheck", "0000:19:00.0", "GPU-A"} {
		if !strings.Contains(errorText(a), want) {
			t.Errorf("error %q missing %q", errorText(a), want)
		}
	}
	if len(b.Errors()) != 0 {
		t.Errorf("GPU-B errors = %v, want none", b.Errors())
	}
	for _, category := range []health.Category{health.NVLink, health.PCIe} {
		if m := byGPU(t, buildFor(t, category, r), "GPU-A"); len(m.Errors()) != 0 {
			t.Errorf("%s measurement errors = %v, want a thermal failure to stay in the GPU category", category, m.Errors())
		}
	}
}

// The source reads one health group per GPU, so a group's error belongs to that
// group's GPU alone.
func TestDCGMHealthGroupErrorFailsOnlyItsOwnGPU(t *testing.T) {
	bad := gpuGroup(gpuEntity("GPU-A", "0000:19:00.0"))
	bad.Systems = healthsignals.SystemPCIe
	bad.CollectionError = &observation.CollectionError{SourceError: "DCGM_ST_TIMEOUT"}
	good := gpuGroup(gpuEntity("GPU-B", "0000:1a:00.0"))
	good.Systems = healthsignals.SystemPCIe
	got := buildFor(t, health.PCIe, reportObservation(report(bad, good)))
	if len(got) != 2 {
		t.Fatalf("measurements = %d, want one per GPU", len(got))
	}
	if a := byGPU(t, got, "GPU-A"); !strings.Contains(errorText(a), "DCGM_ST_TIMEOUT") {
		t.Errorf("GPU-A error = %q, want the DCGM status", errorText(a))
	}
	if b := byGPU(t, got, "GPU-B"); len(b.Errors()) != 0 {
		t.Errorf("GPU-B errors = %v, want none: its own group read fine", b.Errors())
	}
}

// A group error that names no GPU is one source failure of the categories
// that carry its systems; every GPU keeps its own results untouched.
func TestDCGMHealthGroupErrorWithoutGPUIsOneSourceFailure(t *testing.T) {
	empty := &observation.DCGMHealthGroupResult{EntityKind: 1, Systems: healthsignals.SystemPower, CollectionError: &observation.CollectionError{SourceError: "DCGM_ST_TIMEOUT"}}
	r := reportObservation(report(gpuGroup(gpuEntity("GPU-A", "0000:19:00.0",
		incident(healthsignals.SystemMemory, observation.DCGMHealthResultFail, "row remap failed"))), empty))
	got := buildFor(t, health.GPU, r)
	if len(got) != 2 {
		t.Fatalf("measurements = %+v, want GPU-A and one source failure", got)
	}
	a := gpuMeasurements(got)[0]
	if len(a.Errors()) != 0 {
		t.Errorf("GPU-A errors = %v, want none: the gap is not its own", a.Errors())
	}
	if values := signalValues(a); values[dcgmhealth.SignalMemoryResult] != dcgmhealth.ResultFail {
		t.Errorf("memory result = %v, want its FAIL kept", values[dcgmhealth.SignalMemoryResult])
	}
	if text := errorText(sourceFailures(got)[0]); !strings.Contains(text, "power") || !strings.Contains(text, "DCGM_ST_TIMEOUT") {
		t.Errorf("source failure = %q, want the power system and the DCGM status", text)
	}
	if other := buildFor(t, health.PCIe, r); len(sourceFailures(other)) != 0 {
		t.Errorf("PCIe measurements = %+v, want no source failure: power is not a PCIe system", other)
	}
}

// A system error is one source failure and leaves every GPU's results alone.
func TestDCGMHealthSystemErrorKeepsEveryGPUsResults(t *testing.T) {
	r := report(gpuGroup(gpuEntity("GPU-A", "0000:19:00.0", incident(healthsignals.SystemThermal, observation.DCGMHealthResultWarn, "hot"))))
	r.SystemErrors = map[uint64]*observation.CollectionError{healthsignals.SystemPower: {SourceError: "DCGM_ST_GENERIC_ERROR"}}
	got := buildFor(t, health.GPU, reportObservation(r))
	a := gpuMeasurements(got)[0]
	if len(a.Errors()) != 0 {
		t.Errorf("GPU-A errors = %v, want none", a.Errors())
	}
	if values := signalValues(a); values[dcgmhealth.SignalThermalResult] != dcgmhealth.ResultWarn {
		t.Errorf("thermal result = %v, want its WARN kept", values[dcgmhealth.SignalThermalResult])
	}
	if sf := sourceFailures(got); len(sf) != 1 || !strings.Contains(errorText(sf[0]), "DCGM_ST_GENERIC_ERROR") {
		t.Errorf("source failures = %+v, want one naming the DCGM status", sf)
	}
}

// A GPU whose setup failed is known only by DCGM's native index; its failure
// must name that index.
func TestDCGMHealthNativeOnlyGPUIsNamedByIndex(t *testing.T) {
	native := &observation.ObservationTarget{Kind: &observation.ObservationTarget_GPU{Gpu: &observation.GPURef{
		Native: &observation.NativeEntityRef{Source: "dcgm", EntityKind: 1, EntityId: 3},
	}}}
	group := gpuGroup(&observation.DCGMHealthEntityResult{Entity: native})
	group.CollectionError = &observation.CollectionError{SourceError: "DCGM_ST_CONNECTION_NOT_VALID"}
	got := build(t, reportObservation(report(group)))
	if len(got) != 1 || keyOf(got[0]) != health.ProvisionalEntity("dcgm", "native-3") || !strings.Contains(errorText(got[0]), "native-3") {
		t.Fatalf("measurements = %+v (%q), want a provisional failure naming native-3", got, errorText(got[0]))
	}
	for _, want := range []string{"UUID unavailable", "DCGM_ST_CONNECTION_NOT_VALID"} {
		if !strings.Contains(errorText(got[0]), want) {
			t.Errorf("error %q missing %q: the DCGM status must survive a missing UUID", errorText(got[0]), want)
		}
	}
	if !slices.Equal(failedSignals(got[0]), sorted(dcgmhealth.MeasurementSignals(health.GPU))) {
		t.Errorf("failed signals = %v, want every signal", failedSignals(got[0]))
	}
}

func TestDCGMHealthSystemErrorIsReportedOnceForManyGPUs(t *testing.T) {
	r := report(gpuGroup(gpuEntity("GPU-A", "0000:19:00.0"), gpuEntity("GPU-B", "0000:1a:00.0")))
	r.SystemErrors = map[uint64]*observation.CollectionError{healthsignals.SystemPower: {SourceError: "DCGM_ST_GENERIC_ERROR", Detail: "discovery"}}
	got := buildFor(t, health.GPU, reportObservation(r))
	if len(gpuMeasurements(got)) != 2 || len(sourceFailures(got)) != 1 {
		t.Errorf("measurements = %+v, want two GPUs and one source failure", got)
	}
}

func TestDCGMHealthErrorsWithNoGPUsBecomeSourceFailuresInTheirCategory(t *testing.T) {
	group := gpuGroup()
	group.Systems = healthsignals.SystemPCIe
	group.CollectionError = &observation.CollectionError{SourceError: "DCGM_ST_CONNECTION_NOT_VALID"}
	r := report(group)
	r.SystemErrors = map[uint64]*observation.CollectionError{healthsignals.SystemPower: {SourceError: "DCGM_ST_GENERIC_ERROR"}}
	obs := reportObservation(r)

	gpu := buildFor(t, health.GPU, obs)
	if len(gpu) != 1 || !keyOf(gpu[0]).SourceLevel() || !strings.Contains(errorText(gpu[0]), "DCGM_ST_GENERIC_ERROR") {
		t.Errorf("GPU measurements = %+v, want one source failure for the power error", gpu)
	}
	pcie := buildFor(t, health.PCIe, obs)
	if len(pcie) != 1 || !keyOf(pcie[0]).SourceLevel() || !strings.Contains(errorText(pcie[0]), "DCGM_ST_CONNECTION_NOT_VALID") {
		t.Errorf("PCIe measurements = %+v, want one source failure for the group error", pcie)
	}
	if nvlink := buildFor(t, health.NVLink, obs); len(nvlink) != 1 || !strings.Contains(errorText(nvlink[0]), "names no GPUs") {
		t.Errorf("NVLink measurements = %+v, want only the no-GPUs failure, as neither error covers its system", nvlink)
	}
}

func TestDCGMHealthUnreadableIncidentFailsItsSystem(t *testing.T) {
	unknown := observation.DCGMHealthResult(99)
	r := reportObservation(report(gpuGroup(gpuEntity("GPU-A", "0000:19:00.0",
		&observation.DCGMHealthIncident{System: healthsignals.SystemMemory, NativeHealth: &unknown, Message: "future"},
		&observation.DCGMHealthIncident{System: healthsignals.SystemThermal, Message: "no result"},
	))))
	m := buildFor(t, health.GPU, r)[0]
	if len(m.Errors()) != 2 || !strings.Contains(errorText(m), "unrecognized health result 99") || !strings.Contains(errorText(m), "no native health result") {
		t.Errorf("errors = %q, want an unrecognized-result and a missing-result failure", errorText(m))
	}
}

func TestDCGMHealthUnverifiedMembershipFailsGroupSystems(t *testing.T) {
	entity := gpuEntity("GPU-A", "0000:19:00.0")
	entity.GroupMember = proto.Bool(false)
	r := reportObservation(report(gpuGroup(entity)))
	for _, category := range dcgmhealth.Categories() {
		m := buildFor(t, category, r)[0]
		if len(m.Errors()) != len(dcgmhealth.SystemsFor(category)) || !strings.Contains(errorText(m), "not a member") {
			t.Errorf("%s errors = %q, want a membership failure on each of its systems", category, errorText(m))
		}
	}
}

func TestDCGMHealthMissingUUIDFailsEverySignal(t *testing.T) {
	r := reportObservation(report(gpuGroup(gpuEntity("", "0000:19:00.0"))))
	for _, category := range dcgmhealth.Categories() {
		m := buildFor(t, category, r)[0]
		if !slices.Equal(failedSignals(m), sorted(dcgmhealth.MeasurementSignals(category))) {
			t.Errorf("%s failed signals = %v, want every signal", category, failedSignals(m))
		}
		if !strings.Contains(errorText(m), "UUID unavailable") || keyOf(m) != health.ProvisionalEntity("dcgm", "0000:19:00.0") {
			t.Errorf("%s measurement = %+v (%q), want a provisional failure", category, m, errorText(m))
		}
	}
}

func TestDCGMHealthUnrequestedSystemIsNotAPass(t *testing.T) {
	r := report(gpuGroup(gpuEntity("GPU-A", "0000:19:00.0")))
	r.RequestedSystems = healthsignals.SystemPCIe
	if m := buildFor(t, health.PCIe, reportObservation(r))[0]; len(m.Errors()) != 0 {
		t.Errorf("PCIe errors = %v, want none: it was requested", m.Errors())
	}
	m := buildFor(t, health.GPU, reportObservation(r))[0]
	if len(m.Errors()) != 5 || !strings.Contains(errorText(m), "system not reported by DCGM") {
		t.Errorf("GPU errors = %q, want the five unrequested systems failed", errorText(m))
	}
}

func TestDCGMHealthIgnoresNonGPUGroupsAndTargets(t *testing.T) {
	switchGroup := &observation.DCGMHealthGroupResult{EntityKind: 3, Systems: healthsignals.NVSwitchSystems, EntityResults: []*observation.DCGMHealthEntityResult{
		{Entity: &observation.ObservationTarget{Kind: &observation.ObservationTarget_NVSwitch{NvSwitch: &observation.NVSwitchRef{Uuid: "SW-1"}}}},
	}}
	nonGPU := gpuGroup(&observation.DCGMHealthEntityResult{Entity: observation.NodeTarget("n")}, gpuEntity("GPU-A", "0000:19:00.0"))
	got := build(t, reportObservation(report(switchGroup, nonGPU)))
	if len(got) != 1 || signalValues(got[0])[dcgmhealth.SignalGPUID] != "GPU-A" {
		t.Errorf("measurements = %+v, want only GPU-A", got)
	}
}

func TestDCGMHealthKeepsGPUWithoutUUIDByLocalID(t *testing.T) {
	entity := &observation.DCGMHealthEntityResult{Entity: observation.GPUSourceLocalTarget("3")}
	got := build(t, reportObservation(report(gpuGroup(entity))))
	if len(got) != 1 || signalValues(got[0])[dcgmhealth.SignalGPUID] != "" || len(got[0].Errors()) == 0 {
		t.Errorf("measurements = %+v, want one failed GPU with no UUID", got)
	}
}

func TestDCGMHealthSourceLevelOutcomes(t *testing.T) {
	failure := observation.NewCollectionErrorObservation(healthsignals.Report.ID(), nil, "dcgm", "health", observation.NodeTarget(""), nil,
		&observation.CollectionError{SourceError: "DCGM_ST_CONNECTION_NOT_VALID", Detail: "hostengine gone", Category: observation.CollectionErrorCategoryUnavailable})
	noValue := observation.NewNoValueObservation(healthsignals.Report.ID(), nil, "dcgm", observation.NodeTarget(""), nil,
		&observation.NoValue{Reason: observation.NoValueReasonNoTargets, Detail: "No targets detected"})
	for name, tc := range map[string]struct {
		want string
		obs  []*observation.Observation
	}{
		"collection error": {"DCGM_ST_CONNECTION_NOT_VALID", []*observation.Observation{failure}},
		"no value":         {"No targets detected", []*observation.Observation{noValue}},
		"no observation":   {"no DCGM health report", nil},
		"empty report":     {"names no GPUs", []*observation.Observation{reportObservation(report())}},
		"unrelated signal": {"no DCGM health report", []*observation.Observation{{SignalId: "other"}}},
	} {
		t.Run(name, func(t *testing.T) {
			for _, category := range dcgmhealth.Categories() {
				got := buildFor(t, category, tc.obs...)
				if len(got) != 1 || !keyOf(got[0]).SourceLevel() {
					t.Fatalf("%s measurements = %+v, want one source-level failure", category, got)
				}
				if !slices.Equal(failedSignals(got[0]), sorted(dcgmhealth.MeasurementSignals(category))) || !strings.Contains(errorText(got[0]), tc.want) {
					t.Errorf("%s error = %q, want every signal failed and %q", category, errorText(got[0]), tc.want)
				}
			}
		})
	}
}

func TestDescribeCollectionError(t *testing.T) {
	if got := describeCollectionError(&observation.CollectionError{}); got != "unknown DCGM error" {
		t.Errorf("empty error = %q", got)
	}
	if got := describeCollectionError(&observation.CollectionError{Operation: "op", SourceError: "ST", Detail: "d"}); got != "op: ST: d" {
		t.Errorf("full error = %q", got)
	}
}

// The adapters' measurements must route to the checks in their own categories,
// so a real evaluation names each GPU by UUID and PCI address on its PASS and
// failing results.
func TestDCGMHealthEvaluatesEndToEnd(t *testing.T) {
	r := reportObservation(report(gpuGroup(
		gpuEntity("GPU-A", "0000:19:00.0",
			withCode(incident(healthsignals.SystemMemory, observation.DCGMHealthResultFail, "row remap failed"), 80),
			withCode(incident(healthsignals.SystemNVLink, observation.DCGMHealthResultWarn, "crc"), 14),
			withCode(incident(healthsignals.SystemPCIe, observation.DCGMHealthResultFail, "replay"), 3),
			withCode(incident(healthsignals.SystemPower, observation.DCGMHealthResultFail, "a code from a newer DCGM"), 999)),
		gpuEntity("GPU-B", "0000:1a:00.0"),
	)))
	var measurements []health.Measurement
	for _, category := range dcgmhealth.Categories() {
		measurements = append(measurements, buildFor(t, category, r)...)
	}
	nv, err := catalog.New(catalog.WithArchitecture("GB200"), catalog.WithExecutionContext(health.OperatorInfra), catalog.WithAllExperimentalChecks()).EvaluateAll(measurements...)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]health.Severity{
		"dcgm_health_row_remap_failure": health.Critical, "dcgm_health_nvlink_down_shared_fabric": health.Warning, "dcgm_health_pci_replay_rate": health.Critical,
		"dcgm_health_temp_violation": health.Pass, "dcgm_health_unknown_gpu": health.Warning,
	}
	for checkID, severity := range want {
		got := map[string]health.Severity{}
		for _, v := range nv.CheckResults {
			if v.CheckID == checkID {
				got[v.ObservedValues[dcgmhealth.SignalGPUID].(string)+"|"+v.ObservedValues[dcgmhealth.SignalPCIAddress].(string)] = v.Severity
			}
		}
		if len(got) != 2 || got["GPU-A|0000:19:00.0"] != severity || got["GPU-B|0000:1a:00.0"] != health.Pass {
			t.Errorf("%s results = %v, want GPU-A %v and GPU-B PASS", checkID, got, severity)
		}
	}
}

// Several errors with no GPU to blame still make one source failure per
// category: two measurements under one source key would be ambiguous.
func TestDCGMHealthManySourceErrorsMakeOneMeasurement(t *testing.T) {
	r := report()
	r.SystemErrors = map[uint64]*observation.CollectionError{
		healthsignals.SystemPower:   {SourceError: "DCGM_ST_GENERIC_ERROR"},
		healthsignals.SystemThermal: {SourceError: "DCGM_ST_TIMEOUT"},
	}
	got := buildFor(t, health.GPU, reportObservation(r))
	if len(got) != 1 || !strings.Contains(errorText(got[0]), "DCGM_ST_GENERIC_ERROR") || !strings.Contains(errorText(got[0]), "DCGM_ST_TIMEOUT") {
		t.Fatalf("measurements = %+v, want one failure naming both statuses", got)
	}
	if _, err := catalog.New(catalog.WithArchitecture("GB200"), catalog.WithExecutionContext(health.OperatorInfra), catalog.WithAllExperimentalChecks()).EvaluateAll(got...); err != nil {
		t.Errorf("EvaluateAll rejected the source failure: %v", err)
	}
}

// GPUs the report cannot name by UUID must still evaluate: each gets its own
// provisional key, never an unidentified one two of them would share.
func TestDCGMHealthUnnamedGPUsStayDistinct(t *testing.T) {
	entities := []*observation.DCGMHealthEntityResult{
		{Entity: observation.GPUSourceLocalTarget("3")},
		{Entity: observation.GPUSourceLocalTarget("4")},
		{Entity: &observation.ObservationTarget{Kind: &observation.ObservationTarget_GPU{Gpu: &observation.GPURef{}}}},
		{Entity: &observation.ObservationTarget{Kind: &observation.ObservationTarget_GPU{Gpu: &observation.GPURef{}}}},
	}
	got := build(t, reportObservation(report(gpuGroup(entities...))))
	if len(got) != 4 {
		t.Fatalf("measurements = %d, want 4 distinct GPUs", len(got))
	}
	keys := map[health.EntityKey]bool{}
	for _, m := range got {
		keys[keyOf(m)] = true
	}
	if len(keys) != 4 {
		t.Errorf("distinct entity keys = %d, want 4", len(keys))
	}
	if _, err := catalog.New(catalog.WithArchitecture("GB200"), catalog.WithExecutionContext(health.OperatorInfra), catalog.WithAllExperimentalChecks()).EvaluateAll(got...); err != nil {
		t.Errorf("EvaluateAll rejected unnamed GPUs: %v", err)
	}
}

func TestDCGMHealthDeduplicatesRepeatedMessages(t *testing.T) {
	got := build(t, reportObservation(report(gpuGroup(gpuEntity("GPU-A", "0000:19:00.0",
		incident(healthsignals.SystemMemory, observation.DCGMHealthResultFail, "a"),
		incident(healthsignals.SystemMemory, observation.DCGMHealthResultWarn, "b"),
		incident(healthsignals.SystemMemory, observation.DCGMHealthResultFail, "a"),
	)))))
	if text := signalValues(got[0])[dcgmhealth.SignalMemoryIncidents]; text != "a\nb" {
		t.Errorf("incidents = %q, want each distinct message once", text)
	}
}

// A fault on an entity that is no GPU, such as an IMEX domain, is reported once
// as a source failure however many GPUs there are, never left as a PASS, and
// every GPU keeps its own results.
func TestDCGMHealthNonGPUEntityFaultsAreReportedOnce(t *testing.T) {
	domain := &observation.DCGMHealthEntityResult{
		Entity:           observation.NodeTarget("n"),
		CollectionErrors: []*observation.DCGMHealthEntityError{{Systems: healthsignals.SystemDriver, Error: &observation.CollectionError{SourceError: "DCGM_ST_NOT_SUPPORTED"}}},
		Incidents: []*observation.DCGMHealthIncident{
			incident(healthsignals.SystemPower, observation.DCGMHealthResultFail, "IMEX domain down"),
			incident(healthsignals.SystemAll, observation.DCGMHealthResultWarn, "IMEX domain degraded"),
			incident(healthsignals.SystemThermal, observation.DCGMHealthResultPass, "fine"),
			{System: healthsignals.SystemMemory, Message: "no native result"},
		},
	}
	again := &observation.DCGMHealthEntityResult{Entity: observation.NodeTarget("n"), Incidents: domain.Incidents[:1]}
	got := build(t, reportObservation(report(gpuGroup(domain, again, gpuEntity("GPU-A", "0000:19:00.0"), gpuEntity("GPU-B", "0000:1a:00.0")))))
	if len(gpuMeasurements(got)) != 2 {
		t.Fatalf("measurements = %+v, want both GPUs", got)
	}
	for _, m := range gpuMeasurements(got) {
		if len(m.Errors()) != 0 {
			t.Errorf("%v errors = %v, want none: the domain fault is not a GPU's", signalValues(m)[dcgmhealth.SignalGPUID], m.Errors())
		}
	}
	sf := sourceFailures(got)
	if len(sf) != 1 {
		t.Fatalf("source failures = %d, want one", len(sf))
	}
	text := errorText(sf[0])
	for _, want := range []string{"DCGM_ST_NOT_SUPPORTED", "IMEX domain down", "IMEX domain degraded", "no native result"} {
		if !strings.Contains(text, want) {
			t.Errorf("source failure %q missing %q", text, want)
		}
	}
	if strings.Count(text, "IMEX domain down") != 1 || strings.Contains(text, "fine") {
		t.Errorf("source failure %q, want the repeated incident once and the PASS left out", text)
	}
}

// A GPU keeps the fault it reported, WARN or FAIL, when the report is also
// missing data; the gap is its own source failure, so the run still reads as
// incomplete.
func TestDCGMHealthFaultSurvivesIncompleteReport(t *testing.T) {
	r := report(gpuGroup(
		gpuEntity("GPU-A", "0000:19:00.0", incident(healthsignals.SystemMemory, observation.DCGMHealthResultFail, "row remap failed")),
		gpuEntity("GPU-B", "0000:1a:00.0", incident(healthsignals.SystemMemory, observation.DCGMHealthResultWarn, "pending retirement")),
	))
	r.SystemErrors = map[uint64]*observation.CollectionError{healthsignals.SystemMemory: {SourceError: "DCGM_ST_TIMEOUT"}}
	got := build(t, reportObservation(r))

	for uuid, want := range map[string]int64{"GPU-A": dcgmhealth.ResultFail, "GPU-B": dcgmhealth.ResultWarn} {
		m := byGPU(t, got, uuid)
		if v := signalValues(m)[dcgmhealth.SignalMemoryResult]; v != want || len(m.Errors()) != 0 {
			t.Errorf("%s memory result = %v with errors %v, want %d and none", uuid, v, m.Errors(), want)
		}
	}
	if sf := sourceFailures(got); len(sf) != 1 || !strings.Contains(errorText(sf[0]), "memory") || !strings.Contains(errorText(sf[0]), "DCGM_ST_TIMEOUT") {
		t.Errorf("source failures = %+v, want one naming memory and the DCGM status", sf)
	}
}

// A GPU with no UUID cannot carry values, but a fault DCGM reported for it must
// still reach the operator through the error text.
func TestDCGMHealthMissingUUIDKeepsReportedFault(t *testing.T) {
	r := reportObservation(report(gpuGroup(gpuEntity("", "0000:19:00.0",
		incident(healthsignals.SystemMemory, observation.DCGMHealthResultFail, "row remap failed"),
		incident(healthsignals.SystemPCIe, observation.DCGMHealthResultWarn, "replay rate high")))))
	if text := errorText(buildFor(t, health.GPU, r)[0]); !strings.Contains(text, "memory health result 20: row remap failed") || strings.Contains(text, "replay rate") {
		t.Errorf("GPU error = %q, want the memory fault and not the PCIe one", text)
	}
	if text := errorText(buildFor(t, health.PCIe, r)[0]); !strings.Contains(text, "pcie health result 10: replay rate high") {
		t.Errorf("PCIe error = %q, want the PCIe fault", text)
	}
}

// A fault on a GPU whose own read of that system also failed is kept, with the
// gap named beside it.
func TestDCGMHealthFaultKeepsItsOwnGPUsReadError(t *testing.T) {
	entity := gpuEntity("GPU-A", "0000:19:00.0", incident(healthsignals.SystemMemory, observation.DCGMHealthResultFail, "row remap failed"))
	entity.CollectionErrors = []*observation.DCGMHealthEntityError{{Systems: healthsignals.SystemMemory, Error: &observation.CollectionError{SourceError: "DCGM_ST_TIMEOUT"}}}
	a := signalValues(byGPU(t, build(t, reportObservation(report(gpuGroup(entity)))), "GPU-A"))
	text, _ := a[dcgmhealth.SignalMemoryIncidents].(string)
	if a[dcgmhealth.SignalMemoryResult] != dcgmhealth.ResultFail || !strings.Contains(text, "row remap failed") || !strings.Contains(text, "DCGM data incomplete") || !strings.Contains(text, "DCGM_ST_TIMEOUT") {
		t.Errorf("memory = %v %q, want the FAIL with its own read error noted", a[dcgmhealth.SignalMemoryResult], text)
	}
}

// warmingReport is a report of one GPU whose group was watched since 'since',
// read at second 100.
func warmingReport(since int64, entity *observation.DCGMHealthEntityResult) *observation.Observation {
	group := gpuGroup(entity)
	group.MonitoredSince = timestamppb.New(time.Unix(since, 0))
	o := reportObservation(report(group))
	o.ObservedAt = timestamppb.New(time.Unix(100, 0))
	return o
}

// Until DCGM has sampled for a minute, a history-dependent system with no fault
// is not a PASS, a system that needs no history still is, and a reported fault
// still wins.
func TestDCGMHealthWarmingSystemsAreNotAPass(t *testing.T) {
	clean := gpuEntity("GPU-A", "0000:19:00.0")
	values := signalValues(build(t, warmingReport(50, clean))[0])
	for _, signal := range []string{dcgmhealth.SignalThermalResult, dcgmhealth.SignalPowerResult} {
		if values[signal] != dcgmhealth.ResultInsufficientHistory {
			t.Errorf("%s = %v, want insufficient history", signal, values[signal])
		}
	}
	for _, signal := range []string{dcgmhealth.SignalMemoryResult, dcgmhealth.SignalInfoROMResult, dcgmhealth.SignalDriverResult} {
		if values[signal] != dcgmhealth.ResultPass {
			t.Errorf("%s = %v, want PASS: it needs no history", signal, values[signal])
		}
	}

	faulted := gpuEntity("GPU-A", "0000:19:00.0", incident(healthsignals.SystemPower, observation.DCGMHealthResultWarn, "near limit"))
	if v := signalValues(build(t, warmingReport(50, faulted))[0])[dcgmhealth.SignalPowerResult]; v != dcgmhealth.ResultWarn {
		t.Errorf("power result = %v, want the reported WARN", v)
	}
	for category, signal := range map[health.Category]string{health.PCIe: dcgmhealth.SignalPCIeResult, health.NVLink: dcgmhealth.SignalNVLinkResult} {
		if got := signalValues(buildFor(t, category, warmingReport(50, clean))[0])[signal]; got != dcgmhealth.ResultInsufficientHistory {
			t.Errorf("%s = %v, want insufficient history", signal, got)
		}
	}
}

// The grace period is a minute whatever the update interval, and a group with
// no start time is not warming: nothing says how long it was watched.
func TestDCGMHealthWarmedUpOrUnknownHistoryIsAPass(t *testing.T) {
	clean := gpuEntity("GPU-A", "0000:19:00.0")
	noStart := reportObservation(report(gpuGroup(clean)))
	noStart.ObservedAt = timestamppb.New(time.Unix(100, 0))
	for name, obs := range map[string]*observation.Observation{
		"watched for a minute": warmingReport(40, clean),
		"no start time":        noStart,
	} {
		if v := signalValues(build(t, obs)[0])[dcgmhealth.SignalThermalResult]; v != dcgmhealth.ResultPass {
			t.Errorf("%s: thermal result = %v, want PASS", name, v)
		}
	}
	if v := signalValues(build(t, warmingReport(41, clean))[0])[dcgmhealth.SignalThermalResult]; v != dcgmhealth.ResultInsufficientHistory {
		t.Errorf("watched for 59s: thermal result = %v, want insufficient history", v)
	}
}

// hostengineReport is a report of one GPU read from a hostengine of version.
func hostengineReport(version string, entity *observation.DCGMHealthEntityResult) *observation.Observation {
	r := report(gpuGroup(entity))
	r.HostengineVersion = version
	return reportObservation(r)
}

// A hostengine older than DCGM 4.5.0 accepts the driver watch without
// evaluating it, so there a driver system with no incident is not a PASS. The
// other systems still are, a version that cannot be read keeps the PASS, and a
// reported fault still wins.
func TestDCGMHealthDriverOnOldHostengineIsNotAPass(t *testing.T) {
	clean := gpuEntity("GPU-A", "0000:19:00.0")
	old := build(t, hostengineReport("4.4.2", clean))[0]
	values := signalValues(old)
	if values[dcgmhealth.SignalDriverResult] != dcgmhealth.ResultUnevaluated {
		t.Errorf("driver result = %v, want unevaluated", values[dcgmhealth.SignalDriverResult])
	}
	if text, _ := values[dcgmhealth.SignalDriverIncidents].(string); !strings.Contains(text, "DCGM 4.4.2") {
		t.Errorf("driver incidents = %q, want the hostengine version", text)
	}
	if values[dcgmhealth.SignalMemoryResult] != dcgmhealth.ResultPass || len(old.Errors()) != 0 {
		t.Errorf("memory result = %v and errors = %v, want PASS and none", values[dcgmhealth.SignalMemoryResult], old.Errors())
	}
	for _, version := range []string{"4.5.0", "4.10.0", "", "unknown"} {
		if v := signalValues(build(t, hostengineReport(version, clean))[0])[dcgmhealth.SignalDriverResult]; v != dcgmhealth.ResultPass {
			t.Errorf("hostengine %q: driver result = %v, want PASS", version, v)
		}
	}
	faulted := gpuEntity("GPU-A", "0000:19:00.0", withCode(incident(healthsignals.SystemDriver, observation.DCGMHealthResultFail, "reboot requested"), 126))
	if v := signalValues(build(t, hostengineReport("4.4.2", faulted))[0])[dcgmhealth.SignalDriverResult]; v != dcgmhealth.ResultFail {
		t.Errorf("driver result with a FAIL = %v, want the reported FAIL", v)
	}
}

// End to end, the driver recovery checks on an old hostengine report INFO
// without a drain instead of PASS, and the other checks are unaffected.
func TestDCGMHealthDriverOnOldHostengineEvaluatesToInfo(t *testing.T) {
	nv, err := catalog.New(catalog.WithArchitecture("GB200"), catalog.WithExecutionContext(health.OperatorInfra), catalog.WithAllExperimentalChecks()).
		EvaluateAll(build(t, hostengineReport("4.4.2", gpuEntity("GPU-A", "0000:19:00.0")))...)
	if err != nil {
		t.Fatal(err)
	}
	recovery := 0
	for _, v := range nv.CheckResults {
		switch {
		case strings.HasPrefix(v.CheckID, "dcgm_health_gpu_recovery_"):
			recovery++
			if v.Severity != health.Info || v.RecommendedAction.OperationalState == health.OperationalDrain {
				t.Errorf("%s = %v with %v, want INFO without a drain", v.CheckID, v.Severity, v.RecommendedAction.OperationalState)
			}
		case v.CheckID == "dcgm_health_row_remap_failure" || v.CheckID == "dcgm_health_unknown_gpu":
			if v.Severity != health.Pass {
				t.Errorf("%s = %v, want PASS", v.CheckID, v.Severity)
			}
		}
	}
	if recovery != 5 {
		t.Errorf("driver recovery results = %d, want 5", recovery)
	}
}

// A group DCGM may have cut off at its incident limit cannot show a system
// healthy by having no incident, but a fault that did come back still counts.
func TestDCGMHealthTruncatedGroupIsNotAPass(t *testing.T) {
	entity := gpuEntity("GPU-A", "0000:19:00.0", incident(healthsignals.SystemMemory, observation.DCGMHealthResultFail, "row remap failed"))
	group := gpuGroup(entity)
	group.PossiblyTruncated = true
	a := byGPU(t, build(t, reportObservation(report(group))), "GPU-A")
	values := signalValues(a)
	if values[dcgmhealth.SignalMemoryResult] != dcgmhealth.ResultFail {
		t.Errorf("memory result = %v, want the FAIL that was returned", values[dcgmhealth.SignalMemoryResult])
	}
	if got := failedSignals(a); !slices.Contains(got, dcgmhealth.SignalThermalResult) || slices.Contains(got, dcgmhealth.SignalMemoryResult) {
		t.Errorf("failed signals = %v, want the systems with no incident and not the memory fault", got)
	}
	if text := errorText(a); !strings.Contains(text, "omitted incidents") {
		t.Errorf("error = %q, want the truncation named", text)
	}

	empty := gpuGroup()
	empty.PossiblyTruncated = true
	got := build(t, reportObservation(report(gpuGroup(gpuEntity("GPU-B", "0000:1a:00.0")), empty)))
	if sf := sourceFailures(got); len(sf) != 1 || !strings.Contains(errorText(sf[0]), "omitted incidents") {
		t.Errorf("source failures = %+v, want one for the truncated group that names no GPU", sf)
	}
}

func timeoutError(source string) *observation.CollectionError {
	return &observation.CollectionError{SourceError: source, Category: observation.CollectionErrorCategoryTimeout}
}

// remediations returns, for each UNKNOWN verdict an evaluation of obs gives,
// the remediation actions it recommends, keyed by check.
func remediations(t *testing.T, obs *observation.Observation) map[string][]health.RemediationAction {
	t.Helper()
	var measurements []health.Measurement
	for _, category := range dcgmhealth.Categories() {
		measurements = append(measurements, buildFor(t, category, obs)...)
	}
	nv, err := catalog.New(catalog.WithArchitecture("GB200"), catalog.WithExecutionContext(health.OperatorInfra), catalog.WithAllExperimentalChecks()).EvaluateAll(measurements...)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]health.RemediationAction{}
	for _, v := range nv.CheckResults {
		if v.Severity == health.Unknown && strings.HasPrefix(v.CheckID, "dcgm_health_") {
			out[v.CheckID] = append(out[v.CheckID], v.RecommendedAction.RemediationActions...)
		}
	}
	return out
}

// A collection that only timed out is worth retrying; one with any other
// cause needs its collection checked. Every path that reports a failure must
// keep the difference.
func TestDCGMHealthTimeoutOnlyFailuresRecommendRetry(t *testing.T) {
	retry := []health.RemediationAction{health.RemediationActionRetryCollection}
	check := []health.RemediationAction{health.RemediationActionCheckCollection}
	memberErr := gpuEntity("GPU-A", "0000:19:00.0")
	memberErr.CollectionErrors = []*observation.DCGMHealthEntityError{{Systems: healthsignals.SystemMemory, Error: timeoutError("DCGM_ST_TIMEOUT")}}
	groupErr := gpuGroup(gpuEntity("GPU-A", "0000:19:00.0"))
	groupErr.Systems = healthsignals.SystemMemory
	groupErr.CollectionError = timeoutError("DCGM_ST_TIMEOUT")
	noMembers := gpuGroup()
	noMembers.Systems = healthsignals.SystemMemory
	noMembers.CollectionError = timeoutError("DCGM_ST_TIMEOUT")
	systemErr := report(gpuGroup(gpuEntity("GPU-A", "0000:19:00.0")))
	systemErr.SystemErrors = map[uint64]*observation.CollectionError{healthsignals.SystemMemory: timeoutError("DCGM_ST_TIMEOUT")}
	mixed := report(gpuGroup(gpuEntity("GPU-A", "0000:19:00.0")))
	mixed.SystemErrors = map[uint64]*observation.CollectionError{
		healthsignals.SystemMemory: timeoutError("DCGM_ST_TIMEOUT"), healthsignals.SystemPower: {SourceError: "DCGM_ST_GENERIC_ERROR"},
	}
	noUUIDTimeout := gpuEntity("", "0000:19:00.0")
	noUUIDTimeout.CollectionErrors = []*observation.DCGMHealthEntityError{{Systems: healthsignals.SystemMemory, Error: timeoutError("DCGM_ST_TIMEOUT")}}
	noUUIDMixed := gpuEntity("", "0000:19:00.0")
	noUUIDMixed.CollectionErrors = []*observation.DCGMHealthEntityError{
		{Systems: healthsignals.SystemMemory, Error: timeoutError("DCGM_ST_TIMEOUT")},
		{Systems: healthsignals.SystemMemory, Error: &observation.CollectionError{SourceError: "DCGM_ST_GENERIC_ERROR"}},
	}
	wholeReport := reportObservation(nil)
	wholeReport.Outcome = &observation.Observation_CollectionError{CollectionError: timeoutError("DCGM_ST_TIMEOUT")}
	wholeReportOther := reportObservation(nil)
	wholeReportOther.Outcome = &observation.Observation_CollectionError{CollectionError: &observation.CollectionError{SourceError: "DCGM_ST_GENERIC_ERROR"}}

	for name, tc := range map[string]struct {
		obs  *observation.Observation
		want []health.RemediationAction
	}{
		"whole report timed out":          {wholeReport, retry},
		"whole report failed otherwise":   {wholeReportOther, check},
		"a GPU's own read timed out":      {reportObservation(report(gpuGroup(memberErr))), retry},
		"a GPU's group timed out":         {reportObservation(report(groupErr)), retry},
		"a group naming no GPU timed out": {reportObservation(report(gpuGroup(gpuEntity("GPU-A", "0000:19:00.0")), noMembers)), retry},
		"a system error timed out":        {reportObservation(systemErr), retry},
		"timeouts mixed with another":     {reportObservation(mixed), check},
		"a GPU with no UUID timed out":    {reportObservation(report(gpuGroup(noUUIDTimeout))), retry},
		"no UUID, timeout and another":    {reportObservation(report(gpuGroup(noUUIDMixed))), check},
	} {
		// The memory check is the one every case's failure touches; a group
		// that read only memory leaves the other systems unreported for a
		// different reason.
		if got := remediations(t, tc.obs)["dcgm_health_row_remap_failure"]; !slices.Equal(got, tc.want) {
			t.Errorf("%s: dcgm_health_row_remap_failure recommends %v, want %v", name, got, tc.want)
		}
	}
}
