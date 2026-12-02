// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package dcgmhealth_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/dsx-ai-factory/health-validation/catalog"
	"github.com/dsx-ai-factory/health-validation/catalog/dcgmhealth"
	"github.com/dsx-ai-factory/health-validation/catalog/health"
	"github.com/dsx-ai-factory/health-validation/catalog/nvlink"
)

func newCatalog(opts ...catalog.Option) *catalog.Catalog {
	return catalog.New(append([]catalog.Option{
		catalog.WithArchitecture("GB200"),
		catalog.WithExecutionContext(health.OperatorInfra),
		catalog.WithAllExperimentalChecks(),
	}, opts...)...)
}

// reading is one GPU's result for one system.
type reading struct {
	text   string
	result int64
}

// gpuMeasurements returns the measurement each category needs for one GPU, with
// the readings applied to their systems.
func gpuMeasurements(uuid, pci string, readings map[dcgmhealth.System]reading) []dcgmhealth.Measurement {
	var out []dcgmhealth.Measurement
	for _, c := range dcgmhealth.Categories() {
		m := dcgmhealth.New(c, uuid, pci)
		for system, r := range readings {
			m.Set(system, r.result, r.text)
		}
		out = append(out, m)
	}
	return out
}

func evaluate(t *testing.T, cat *catalog.Catalog, ms ...dcgmhealth.Measurement) health.NodeVerdict {
	t.Helper()
	measurements := make([]health.Measurement, len(ms))
	for i, m := range ms {
		measurements[i] = m.Value()
	}
	nv, err := cat.EvaluateAll(measurements...)
	if err != nil {
		t.Fatalf("EvaluateAll: %v", err)
	}
	return nv
}

func verdictsFor(t *testing.T, checkID string, ms ...dcgmhealth.Measurement) []health.CheckVerdict {
	t.Helper()
	var out []health.CheckVerdict
	for _, v := range evaluate(t, newCatalog(), ms...).CheckResults {
		if v.CheckID == checkID {
			out = append(out, v)
		}
	}
	return out
}

func TestChecksCoverEverySystemOnceInItsCategory(t *testing.T) {
	want := map[string]health.Category{
		"dcgm_health_pcie": health.PCIe, "dcgm_health_nvlink": health.NVLink,
		"dcgm_health_memory": health.GPU, "dcgm_health_inforom": health.GPU,
		"dcgm_health_thermal": health.GPU, "dcgm_health_power": health.GPU, "dcgm_health_driver": health.GPU,
	}
	got := map[string]health.Category{}
	for _, cd := range dcgmhealth.Checks() {
		got[cd.ID] = cd.Category
		if cd.MaturityLevel != health.Experimental {
			t.Errorf("%s maturity = %v, want experimental", cd.ID, cd.MaturityLevel)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("checks = %v, want %v", got, want)
	}
	for id, category := range want {
		if got[id] != category {
			t.Errorf("%s category = %v, want %v", id, got[id], category)
		}
	}
}

// Each check reads only its own system, and every result, PASS included, carries
// the GPU's UUID and PCI address in its observed values.
func TestEachCheckMapsItsSystem(t *testing.T) {
	cases := []struct {
		name   string
		result int64
		want   health.Severity
	}{
		{"pass", dcgmhealth.ResultPass, health.Pass},
		{"warn", dcgmhealth.ResultWarn, health.Warning},
		{"fail", dcgmhealth.ResultFail, health.Critical},
	}
	for _, cd := range dcgmhealth.Checks() {
		system := dcgmhealth.System(strings.TrimPrefix(cd.ID, "dcgm_health_"))
		for _, tc := range cases {
			t.Run(cd.ID+"/"+tc.name, func(t *testing.T) {
				faulty := gpuMeasurements("GPU-A", "0000:19:00.0", map[dcgmhealth.System]reading{system: {"incident text", tc.result}})
				healthy := gpuMeasurements("GPU-B", "0000:1a:00.0", nil)
				got := verdictsFor(t, cd.ID, append(faulty, healthy...)...)
				if len(got) != 2 {
					t.Fatalf("verdicts = %d, want one per GPU", len(got))
				}
				for _, v := range got {
					uuid, _ := v.ObservedValues[dcgmhealth.SignalGPUID].(string)
					pci, _ := v.ObservedValues[dcgmhealth.SignalPCIAddress].(string)
					wantPCI := map[string]string{"GPU-A": "0000:19:00.0", "GPU-B": "0000:1a:00.0"}[uuid]
					if wantPCI == "" || pci != wantPCI {
						t.Errorf("observed identity = (%q, %q), want a GPU with its own PCI address", uuid, pci)
					}
					want := health.Pass
					if uuid == "GPU-A" {
						want = tc.want
					}
					if v.Severity != want {
						t.Errorf("%s severity = %v, want %v", uuid, v.Severity, want)
					}
				}
			})
		}
	}
}

func TestFailureMessageNamesGPUAndIncident(t *testing.T) {
	ms := gpuMeasurements("GPU-A", "0000:19:00.0", map[dcgmhealth.System]reading{dcgmhealth.SystemMemory: {"row remap failure", dcgmhealth.ResultFail}})
	got := verdictsFor(t, "dcgm_health_memory", ms...)
	if len(got) != 1 || len(got[0].Messages) != 1 {
		t.Fatalf("verdicts = %+v, want one with one message", got)
	}
	for _, want := range []string{"GPU-A", "0000:19:00.0", "row remap failure"} {
		if !strings.Contains(got[0].Messages[0], want) {
			t.Errorf("message %q missing %q", got[0].Messages[0], want)
		}
	}
	if !slices.Equal(got[0].AffectedEntities, []string{"GPU-A"}) {
		t.Errorf("affected entities = %v, want [GPU-A]", got[0].AffectedEntities)
	}
	if got[0].RecommendedAction.OperationalState != health.OperationalDrain {
		t.Errorf("FAIL action = %v, want drain", got[0].RecommendedAction.OperationalState)
	}
}

func TestWarnRecommendsMonitorOnly(t *testing.T) {
	ms := gpuMeasurements("GPU-A", "0000:19:00.0", map[dcgmhealth.System]reading{dcgmhealth.SystemPower: {"", dcgmhealth.ResultWarn}})
	got := verdictsFor(t, "dcgm_health_power", ms...)
	if len(got) != 1 || len(got[0].Messages) != 1 {
		t.Fatalf("verdicts = %+v, want one with one message", got)
	}
	if got[0].RecommendedAction.OperationalState != health.OperationalMonitor {
		t.Errorf("WARN action = %v, want monitor", got[0].RecommendedAction.OperationalState)
	}
}

// A failure of one system fails only that system's check; the rest read the
// fields the adapter did fill.
func TestSystemErrorAffectsOnlyThatCheck(t *testing.T) {
	ms := gpuMeasurements("GPU-A", "0000:19:00.0", nil)
	for _, m := range ms {
		if m.Category() == health.GPU {
			m.AddError(errors.New("DCGM_ST_NOT_SUPPORTED"), dcgmhealth.SystemSignals(dcgmhealth.SystemThermal)...)
		}
	}
	thermal := verdictsFor(t, "dcgm_health_thermal", ms...)
	if len(thermal) != 1 || thermal[0].Severity != health.Unknown || !strings.Contains(strings.Join(thermal[0].Messages, " "), "DCGM_ST_NOT_SUPPORTED") {
		t.Errorf("thermal = %+v, want UNKNOWN naming the DCGM status", thermal)
	}
	power := verdictsFor(t, "dcgm_health_power", ms...)
	if len(power) != 1 || power[0].Severity != health.Pass {
		t.Errorf("power = %+v, want PASS", power)
	}
}

func TestErroredGPUFailsEveryCheckInEveryCategory(t *testing.T) {
	var ms []dcgmhealth.Measurement
	for _, c := range dcgmhealth.Categories() {
		ms = append(ms, dcgmhealth.Errored(c, "GPU-A", "0000:19:00.0", errors.New("DCGM_ST_CONNECTION_NOT_VALID")))
	}
	for _, cd := range dcgmhealth.Checks() {
		got := verdictsFor(t, cd.ID, ms...)
		if len(got) != 1 || got[0].Severity != health.Unknown {
			t.Errorf("%s = %+v, want UNKNOWN", cd.ID, got)
		}
	}
}

func TestEntityKey(t *testing.T) {
	for _, c := range dcgmhealth.Categories() {
		if got := dcgmhealth.New(c, "GPU-A", "").Value().(health.EntityKeyed).EntityKey(); got != health.VerifiedEntity("GPU-A") {
			t.Errorf("%s UUID key = %v, want verified", c, got)
		}
		if got := dcgmhealth.New(c, "", "0000:19:00.0").Value().(health.EntityKeyed).EntityKey(); got != health.ProvisionalEntity("dcgm", "0000:19:00.0") {
			t.Errorf("%s PCI-only key = %v, want provisional", c, got)
		}
		if got := dcgmhealth.New(c, "", "").Value().(health.EntityKeyed).EntityKey(); !got.Unidentified() {
			t.Errorf("%s empty key = %v, want unidentified", c, got)
		}
		m := dcgmhealth.New(c, "dcgm", "")
		m.SetEntityKey(health.SourceEntity("collect.gpu"))
		if got := m.Value().(health.EntityKeyed).EntityKey(); !got.SourceLevel() {
			t.Errorf("%s source key = %v, want source-level", c, got)
		}
		if got := m.Value().(health.EntityIdentifier).EntityID(); got != "dcgm" {
			t.Errorf("%s entity ID = %q, want dcgm", c, got)
		}
	}
}

func TestCategoriesAndSignals(t *testing.T) {
	if dcgmhealth.New(health.Node, "", "") != nil {
		t.Error("New returned a measurement for a category with no DCGM system")
	}
	want := map[health.Category][]dcgmhealth.System{
		health.GPU:    {dcgmhealth.SystemMemory, dcgmhealth.SystemInfoROM, dcgmhealth.SystemThermal, dcgmhealth.SystemPower, dcgmhealth.SystemDriver},
		health.NVLink: {dcgmhealth.SystemNVLink},
		health.PCIe:   {dcgmhealth.SystemPCIe},
	}
	for category, systems := range want {
		if got := dcgmhealth.SystemsFor(category); !slices.Equal(got, systems) {
			t.Errorf("%s systems = %v, want %v", category, got, systems)
		}
		if got, want := len(dcgmhealth.MeasurementSignals(category)), 2+2*len(systems); got != want {
			t.Errorf("%s signals = %d, want %d", category, got, want)
		}
	}
	if dcgmhealth.SystemSignals("unknown") != nil {
		t.Error("SystemSignals returned signals for an unknown system")
	}
	a := dcgmhealth.MeasurementSignals(health.GPU)
	a[0] = "changed"
	if dcgmhealth.MeasurementSignals(health.GPU)[0] == "changed" {
		t.Error("MeasurementSignals shares its backing array")
	}
}

// Set ignores a system the measurement's category does not carry.
func TestSetIgnoresForeignSystem(t *testing.T) {
	for _, c := range dcgmhealth.Categories() {
		m := dcgmhealth.New(c, "GPU-A", "")
		for _, system := range []dcgmhealth.System{dcgmhealth.SystemPCIe, dcgmhealth.SystemNVLink, dcgmhealth.SystemMemory} {
			if !slices.Contains(dcgmhealth.SystemsFor(c), system) {
				m.Set(system, dcgmhealth.ResultFail, "x")
			}
		}
		for _, v := range evaluate(t, newCatalog(), m).CheckResults {
			if v.Severity != health.Pass {
				t.Errorf("%s: %s = %v after a foreign Set, want PASS", c, v.CheckID, v.Severity)
			}
		}
	}
}

func TestChecksSkippedUnlessExperimentalEnabled(t *testing.T) {
	cat := catalog.New(catalog.WithArchitecture("GB200"), catalog.WithExecutionContext(health.OperatorInfra))
	skipped := 0
	for _, v := range evaluate(t, cat, gpuMeasurements("GPU-A", "0000:19:00.0", nil)...).SkippedChecks {
		if strings.HasPrefix(v.CheckID, "dcgm_health_") && v.SkipReason == health.CheckDisabled {
			skipped++
		}
	}
	if skipped != 7 {
		t.Errorf("disabled DCGM health checks = %d, want 7", skipped)
	}
}

// DCGM reports the route-unhealthy flag nvlink_fabric_health handles, so its
// NVLink check follows that check's shared-fabric policy, which ends in hold
// rather than service_required.
func TestNVLinkCheckFollowsSharedFabricPolicy(t *testing.T) {
	fabric := nvlink.NVLinkFabricHealth()
	for _, cd := range dcgmhealth.Checks() {
		if cd.ID != "dcgm_health_nvlink" {
			if cd.ConditionScope != health.NodeScope || !slices.Contains(cd.Architectures, "H100") {
				t.Errorf("%s: scope %v and architectures %v, want the node-scoped generic policy", cd.ID, cd.ConditionScope, cd.Architectures)
			}
			continue
		}
		if cd.ConditionScope != fabric.ConditionScope || !slices.Equal(cd.Architectures, fabric.Architectures) || !cd.RecommendedAction.Equal(fabric.RecommendedAction) {
			t.Errorf("%s: scope %v, architectures %v, action %v; want nvlink_fabric_health's %v, %v, %v",
				cd.ID, cd.ConditionScope, cd.Architectures, cd.RecommendedAction, fabric.ConditionScope, fabric.Architectures, fabric.RecommendedAction)
		}
	}
}

// A system that needs sample history reads an adapter's insufficient-history
// result as INFO with no drain, and a reported fault still wins.
func TestInsufficientHistoryIsInfoWithoutDrain(t *testing.T) {
	for _, tc := range []struct {
		system  dcgmhealth.System
		checkID string
	}{
		{dcgmhealth.SystemPCIe, "dcgm_health_pcie"},
		{dcgmhealth.SystemThermal, "dcgm_health_thermal"},
		{dcgmhealth.SystemPower, "dcgm_health_power"},
	} {
		if !dcgmhealth.NeedsHistory(tc.system) {
			t.Errorf("NeedsHistory(%s) = false, want true", tc.system)
		}
		warming := gpuMeasurements("GPU-A", "0000:19:00.0", map[dcgmhealth.System]reading{tc.system: {"", dcgmhealth.ResultInsufficientHistory}})
		got := verdictsFor(t, tc.checkID, warming...)
		if len(got) != 1 || got[0].Severity != health.Info || got[0].RecommendedAction.OperationalState == health.OperationalDrain {
			t.Fatalf("%s verdicts = %+v, want one INFO that does not drain", tc.checkID, got)
		}
		if !strings.Contains(got[0].Messages[0], "warm-up grace period") || !strings.Contains(got[0].Messages[0], "GPU-A") {
			t.Errorf("%s message = %q, want the GPU and the reason", tc.checkID, got[0].Messages[0])
		}
		faulted := gpuMeasurements("GPU-A", "0000:19:00.0", map[dcgmhealth.System]reading{tc.system: {"bad", dcgmhealth.ResultFail}})
		if got := verdictsFor(t, tc.checkID, faulted...); got[0].Severity != health.Critical {
			t.Errorf("%s with a FAIL = %v, want CRITICAL", tc.checkID, got[0].Severity)
		}
	}
	for _, system := range []dcgmhealth.System{dcgmhealth.SystemNVLink, dcgmhealth.SystemMemory, dcgmhealth.SystemInfoROM, dcgmhealth.SystemDriver, "unknown"} {
		if dcgmhealth.NeedsHistory(system) {
			t.Errorf("NeedsHistory(%s) = true, want false", system)
		}
	}
}

func TestIsCheck(t *testing.T) {
	for _, cd := range dcgmhealth.Checks() {
		if !dcgmhealth.IsCheck(cd.ID) {
			t.Errorf("IsCheck(%s) = false, want true", cd.ID)
		}
	}
	for _, id := range []string{"gpu_count", "dcgm_health_unknown", ""} {
		if dcgmhealth.IsCheck(id) {
			t.Errorf("IsCheck(%q) = true, want false", id)
		}
	}
}
