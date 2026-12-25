// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package dcgmhealth_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/dsx-ai-factory/health-validation/catalog"
	"github.com/dsx-ai-factory/health-validation/catalog/dcgmhealth"
	"github.com/dsx-ai-factory/health-validation/catalog/health"
	"github.com/dsx-ai-factory/health-validation/catalog/nvlink"
)

func newCatalog(arch string) *catalog.Catalog {
	return catalog.New(
		catalog.WithArchitecture(arch),
		catalog.WithExecutionContext(health.OperatorInfra),
		catalog.WithAllExperimentalChecks(),
	)
}

// reading is one GPU's result for one system, with the error code behind it.
type reading struct {
	text   string
	result int64
	code   int64
}

// gpuMeasurements returns the measurement each category needs for one GPU, with
// the readings applied to their systems.
func gpuMeasurements(uuid, pci string, readings map[dcgmhealth.System]reading) []dcgmhealth.Measurement {
	var out []dcgmhealth.Measurement
	for _, c := range dcgmhealth.Categories() {
		m := dcgmhealth.New(c, uuid, pci)
		for system, r := range readings {
			codes := map[int64]int64{}
			if r.code != 0 {
				codes[r.code] = r.result
			}
			m.Set(system, r.result, codes, r.text)
		}
		out = append(out, m)
	}
	return out
}

func evaluate(t *testing.T, arch string, ms ...dcgmhealth.Measurement) health.NodeVerdict {
	t.Helper()
	measurements := make([]health.Measurement, len(ms))
	for i, m := range ms {
		measurements[i] = m.Value()
	}
	nv, err := newCatalog(arch).EvaluateAll(measurements...)
	if err != nil {
		t.Fatalf("EvaluateAll: %v", err)
	}
	return nv
}

func verdictsFor(t *testing.T, arch, checkID string, ms ...dcgmhealth.Measurement) []health.CheckVerdict {
	t.Helper()
	var out []health.CheckVerdict
	for _, v := range evaluate(t, arch, ms...).CheckResults {
		if v.CheckID == checkID {
			out = append(out, v)
		}
	}
	return out
}

// checkIDs returns the IDs of a code's checks and the architecture each runs on:
// NVLink codes have a node-scoped check and a shared-fabric one.
func checkIDs(c dcgmhealth.CodeInfo) map[string]string {
	id := "dcgm_health_" + c.Name
	if c.System == dcgmhealth.SystemNVLink {
		return map[string]string{id: "H100", id + "_shared_fabric": "GB200"}
	}
	return map[string]string{id: "GB200"}
}

func TestChecksCoverEveryCodeOnceInItsCategory(t *testing.T) {
	categories := map[dcgmhealth.System]health.Category{
		dcgmhealth.SystemPCIe: health.PCIe, dcgmhealth.SystemNVLink: health.NVLink,
		dcgmhealth.SystemMemory: health.GPU, dcgmhealth.SystemInfoROM: health.GPU,
		dcgmhealth.SystemThermal: health.GPU, dcgmhealth.SystemPower: health.GPU, dcgmhealth.SystemDriver: health.GPU,
	}
	got := map[string]health.CheckDefinition{}
	for _, cd := range dcgmhealth.Checks() {
		if _, dup := got[cd.ID]; dup {
			t.Errorf("check %s is defined twice", cd.ID)
		}
		got[cd.ID] = cd
		if cd.MaturityLevel != health.Experimental {
			t.Errorf("%s maturity = %v, want experimental", cd.ID, cd.MaturityLevel)
		}
	}
	want := 3
	for _, c := range dcgmhealth.CodeTable() {
		for id := range checkIDs(c) {
			want++
			if got[id].Category != categories[c.System] {
				t.Errorf("%s category = %v, want %v", id, got[id].Category, categories[c.System])
			}
		}
	}
	if len(got) != want {
		t.Errorf("checks = %d, want one per code (two for NVLink) and a catch-all per category = %d", len(got), want)
	}
	for id, category := range map[string]health.Category{"dcgm_health_unknown_gpu": health.GPU, "dcgm_health_unknown_nvlink": health.NVLink, "dcgm_health_unknown_pcie": health.PCIe} {
		if got[id].Category != category {
			t.Errorf("%s category = %v, want %v", id, got[id].Category, category)
		}
	}
}

// Each check reads only its own code, and every result, PASS included, carries
// the GPU's UUID and PCI address in its observed values.
func TestEachCheckMapsItsCode(t *testing.T) {
	cases := []struct {
		name   string
		result int64
		want   health.Severity
	}{
		{"pass", dcgmhealth.ResultPass, health.Pass},
		{"warn", dcgmhealth.ResultWarn, health.Warning},
		{"fail", dcgmhealth.ResultFail, health.Critical},
	}
	table := dcgmhealth.CodeTable()
	for _, c := range table {
		other := int64(0)
		for _, o := range table {
			if o.System == c.System && o.Number != c.Number {
				other = o.Number
				break
			}
		}
		for id, arch := range checkIDs(c) {
			for _, tc := range cases {
				t.Run(id+"/"+tc.name, func(t *testing.T) {
					faulty := gpuMeasurements("GPU-A", "0000:19:00.0", map[dcgmhealth.System]reading{c.System: {"incident text", tc.result, c.Number}})
					healthy := gpuMeasurements("GPU-B", "0000:1a:00.0", nil)
					got := verdictsFor(t, arch, id, append(faulty, healthy...)...)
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
					// Another code of the same system does not fire this check.
					if tc.result != dcgmhealth.ResultPass && other != 0 {
						ms := gpuMeasurements("GPU-A", "0000:19:00.0", map[dcgmhealth.System]reading{c.System: {"other", tc.result, other}})
						if got := verdictsFor(t, arch, id, ms...); len(got) != 1 || got[0].Severity != health.Pass {
							t.Errorf("with code %d reported, %s = %+v, want PASS", other, id, got)
						}
					}
				})
			}
		}
	}
}

func TestFailureMessageNamesGPUCodeAndIncident(t *testing.T) {
	ms := gpuMeasurements("GPU-A", "0000:19:00.0", map[dcgmhealth.System]reading{dcgmhealth.SystemMemory: {"row remap failure", dcgmhealth.ResultFail, 80}})
	got := verdictsFor(t, "GB200", "dcgm_health_row_remap_failure", ms...)
	if len(got) != 1 || len(got[0].Messages) != 1 {
		t.Fatalf("verdicts = %+v, want one with one message", got)
	}
	for _, want := range []string{"GPU-A", "0000:19:00.0", "row remap failure", "DCGM_FR_ROW_REMAP_FAILURE (80)"} {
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
	ms := gpuMeasurements("GPU-A", "0000:19:00.0", map[dcgmhealth.System]reading{dcgmhealth.SystemPower: {"", dcgmhealth.ResultWarn, 12}})
	got := verdictsFor(t, "GB200", "dcgm_health_clocks_event_power", ms...)
	if len(got) != 1 || len(got[0].Messages) != 1 {
		t.Fatalf("verdicts = %+v, want one with one message", got)
	}
	if got[0].RecommendedAction.OperationalState != health.OperationalMonitor {
		t.Errorf("WARN action = %v, want monitor", got[0].RecommendedAction.OperationalState)
	}
}

// The driver recovery codes recommend what gpu_xid_154 does for the same
// request, because the Xid may fall outside the journal window.
func TestDriverRecoveryCodesStartWithTheXid154Step(t *testing.T) {
	for code, tc := range map[int64]struct {
		check string
		first health.RemediationAction
	}{
		125: {"dcgm_health_gpu_recovery_reset", health.RemediationActionResetGPU},
		126: {"dcgm_health_gpu_recovery_reboot", health.RemediationActionRestartOS},
		127: {"dcgm_health_gpu_recovery_drain_p2p", health.RemediationActionStopP2PTraffic},
		128: {"dcgm_health_gpu_recovery_drain_reset", health.RemediationActionResetGPU},
	} {
		ms := gpuMeasurements("GPU-A", "0000:19:00.0", map[dcgmhealth.System]reading{dcgmhealth.SystemDriver: {"requested", dcgmhealth.ResultFail, code}})
		got := verdictsFor(t, "GB200", tc.check, ms...)
		if len(got) != 1 || got[0].Severity != health.Critical || got[0].RecommendedAction.RemediationActions[0] != tc.first {
			t.Errorf("%s = %+v, want CRITICAL starting with %s", tc.check, got, tc.first)
		}
	}
}

// A failure of one system fails that system's checks and the catch-all, which
// reads codes from every system, but not the checks of the others.
func TestSystemErrorAffectsOnlyThatSystemsChecks(t *testing.T) {
	ms := gpuMeasurements("GPU-A", "0000:19:00.0", nil)
	for _, m := range ms {
		if m.Category() == health.GPU {
			m.AddError(errors.New("DCGM_ST_NOT_SUPPORTED"), dcgmhealth.SystemSignals(dcgmhealth.SystemThermal)...)
		}
	}
	for _, id := range []string{"dcgm_health_temp_violation", "dcgm_health_unknown_gpu"} {
		got := verdictsFor(t, "GB200", id, ms...)
		if len(got) != 1 || got[0].Severity != health.Unknown || !strings.Contains(strings.Join(got[0].Messages, " "), "DCGM_ST_NOT_SUPPORTED") {
			t.Errorf("%s = %+v, want UNKNOWN naming the DCGM status", id, got)
		}
	}
	power := verdictsFor(t, "GB200", "dcgm_health_clocks_event_power", ms...)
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
		if !slices.Contains(cd.Architectures, "GB200") {
			continue
		}
		got := verdictsFor(t, "GB200", cd.ID, ms...)
		if len(got) != 1 || got[0].Severity != health.Unknown {
			t.Errorf("%s = %+v, want UNKNOWN", cd.ID, got)
		}
	}
}

// A code no check covers is reported by the category's catch-all with its
// number, so a newer hostengine's code never reads as a PASS. A covered code and
// a code the Xid checks already report do not trigger it.
func TestCatchAllReportsCodesNoCheckCovers(t *testing.T) {
	for _, tc := range []struct {
		system dcgmhealth.System
		id     string
		code   int64
	}{
		{dcgmhealth.SystemMemory, "dcgm_health_unknown_gpu", 999},
		{dcgmhealth.SystemDriver, "dcgm_health_unknown_gpu", 33},
		{dcgmhealth.SystemNVLink, "dcgm_health_unknown_nvlink", 998},
		{dcgmhealth.SystemPCIe, "dcgm_health_unknown_pcie", 997},
	} {
		for _, result := range []int64{dcgmhealth.ResultWarn, dcgmhealth.ResultFail} {
			ms := gpuMeasurements("GPU-A", "0000:19:00.0", map[dcgmhealth.System]reading{tc.system: {"new code", result, tc.code}})
			got := verdictsFor(t, "GB200", tc.id, ms...)
			if len(got) != 1 || got[0].Severity != health.Warning || !strings.Contains(got[0].Messages[0], fmt.Sprint(tc.code)) {
				t.Errorf("%s with code %d = %+v, want WARNING naming the code", tc.id, tc.code, got)
			}
		}
	}

	// Code 3 is covered for PCIe but not for memory, so memory reporting it is unknown.
	ms := gpuMeasurements("GPU-A", "0000:19:00.0", map[dcgmhealth.System]reading{dcgmhealth.SystemMemory: {"x", dcgmhealth.ResultFail, 3}})
	if got := verdictsFor(t, "GB200", "dcgm_health_unknown_gpu", ms...); got[0].Severity != health.Warning {
		t.Errorf("a code covered only for another system = %v, want WARNING", got[0].Severity)
	}
	for _, covered := range []struct {
		system dcgmhealth.System
		code   int64
	}{{dcgmhealth.SystemMemory, 80}, {dcgmhealth.SystemDriver, 126}, {dcgmhealth.SystemMemory, 81}, {dcgmhealth.SystemThermal, 120}} {
		ms := gpuMeasurements("GPU-A", "0000:19:00.0", map[dcgmhealth.System]reading{covered.system: {"x", dcgmhealth.ResultFail, covered.code}})
		if got := verdictsFor(t, "GB200", "dcgm_health_unknown_gpu", ms...); got[0].Severity != health.Pass {
			t.Errorf("code %d for %s = %v in the catch-all, want PASS: a check or the Xid checks report it", covered.code, covered.system, got[0].Severity)
		}
	}
	if !dcgmhealth.XidCode(81) || dcgmhealth.XidCode(80) {
		t.Error("XidCode must be true for Xid duplicates only")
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
		if got, want := len(dcgmhealth.MeasurementSignals(category)), 3+3*len(systems); got != want {
			t.Errorf("%s signals = %d, want %d", category, got, want)
		}
	}
	if dcgmhealth.SystemSignals("unknown") != nil {
		t.Error("SystemSignals returned signals for an unknown system")
	}
	if !slices.Contains(dcgmhealth.SystemSignals(dcgmhealth.SystemMemory), dcgmhealth.SignalUnknownCodes) {
		t.Error("a system's failure must also fail the unknown-code signal")
	}
}

// Set ignores a system the measurement's category does not carry.
func TestSetIgnoresForeignSystem(t *testing.T) {
	for _, c := range dcgmhealth.Categories() {
		m := dcgmhealth.New(c, "GPU-A", "")
		for _, system := range []dcgmhealth.System{dcgmhealth.SystemPCIe, dcgmhealth.SystemNVLink, dcgmhealth.SystemMemory} {
			if !slices.Contains(dcgmhealth.SystemsFor(c), system) {
				m.Set(system, dcgmhealth.ResultFail, map[int64]int64{999: dcgmhealth.ResultFail}, "x")
			}
		}
		for _, v := range evaluate(t, "GB200", m).CheckResults {
			if v.Severity != health.Pass {
				t.Errorf("%s: %s = %v after a foreign Set, want PASS", c, v.CheckID, v.Severity)
			}
		}
	}
}

func TestChecksSkippedUnlessExperimentalEnabled(t *testing.T) {
	cat := catalog.New(catalog.WithArchitecture("GB200"), catalog.WithExecutionContext(health.OperatorInfra))
	measurements := gpuMeasurements("GPU-A", "0000:19:00.0", nil)
	ms := make([]health.Measurement, len(measurements))
	for i, m := range measurements {
		ms[i] = m.Value()
	}
	nv, err := cat.EvaluateAll(ms...)
	if err != nil {
		t.Fatal(err)
	}
	skipped, want := 0, 0
	for _, v := range nv.SkippedChecks {
		if dcgmhealth.IsCheck(v.CheckID) && v.SkipReason == health.CheckDisabled {
			skipped++
		}
	}
	for _, cd := range dcgmhealth.Checks() {
		if slices.Contains(cd.Architectures, "GB200") {
			want++
		}
	}
	if skipped != want {
		t.Errorf("disabled DCGM health checks = %d, want the %d that apply to GB200", skipped, want)
	}
}

// DCGM reports the route-unhealthy flag nvlink_fabric_health handles, so on
// shared-fabric architectures the NVLink checks follow that check's policy,
// which ends in hold rather than service_required. Everywhere else NVLink is
// node-scoped like the other DCGM checks.
func TestNVLinkChecksFollowSharedFabricPolicyOnSharedFabric(t *testing.T) {
	fabric := nvlink.NVLinkFabricHealth()
	shared, node := 0, 0
	for _, cd := range dcgmhealth.Checks() {
		switch {
		case cd.Category == health.NVLink && strings.HasSuffix(cd.ID, "_shared_fabric"):
			shared++
			if cd.ConditionScope != fabric.ConditionScope || !slices.Equal(cd.Architectures, fabric.Architectures) || !cd.RecommendedAction.Equal(fabric.RecommendedAction) {
				t.Errorf("%s: scope %v, architectures %v, action %v; want nvlink_fabric_health's %v, %v, %v",
					cd.ID, cd.ConditionScope, cd.Architectures, cd.RecommendedAction, fabric.ConditionScope, fabric.Architectures, fabric.RecommendedAction)
			}
		case cd.Category == health.NVLink && !strings.HasPrefix(cd.ID, "dcgm_health_unknown"):
			node++
			if slices.Contains(cd.Architectures, "GB200") || !slices.Contains(cd.Architectures, "H100") || !slices.Contains(cd.Architectures, "B300") {
				t.Errorf("%s architectures = %v, want those with no shared fabric", cd.ID, cd.Architectures)
			}
			if cd.ConditionScope != health.NodeScope || !cd.RecommendedAction.Equal(health.GenericDrain()) {
				t.Errorf("%s: scope %v, action %v, want node scope and the generic drain", cd.ID, cd.ConditionScope, cd.RecommendedAction)
			}
		case cd.ConditionScope != health.NodeScope:
			t.Errorf("%s scope = %v, want node scope", cd.ID, cd.ConditionScope)
		}
	}
	if shared != 6 || node != 6 {
		t.Errorf("NVLink code checks = %d node and %d shared-fabric, want 6 of each", node, shared)
	}
}

// A system that needs sample history reads an adapter's insufficient-history
// result as INFO with no drain, and a reported fault still wins.
func TestInsufficientHistoryIsInfoWithoutDrain(t *testing.T) {
	for _, tc := range []struct {
		system dcgmhealth.System
		arch   string
		check  string
		code   int64
	}{
		{dcgmhealth.SystemPCIe, "GB200", "dcgm_health_pci_replay_rate", 3},
		{dcgmhealth.SystemNVLink, "H100", "dcgm_health_nvlink_down", 14},
		{dcgmhealth.SystemNVLink, "GB200", "dcgm_health_nvlink_down_shared_fabric", 14},
		{dcgmhealth.SystemThermal, "GB200", "dcgm_health_temp_violation", 42},
		{dcgmhealth.SystemPower, "GB200", "dcgm_health_clocks_event_power", 12},
	} {
		if !dcgmhealth.NeedsHistory(tc.system) {
			t.Errorf("NeedsHistory(%s) = false, want true", tc.system)
		}
		warming := gpuMeasurements("GPU-A", "0000:19:00.0", map[dcgmhealth.System]reading{tc.system: {"", dcgmhealth.ResultInsufficientHistory, 0}})
		got := verdictsFor(t, tc.arch, tc.check, warming...)
		if len(got) != 1 || got[0].Severity != health.Info || got[0].RecommendedAction.OperationalState == health.OperationalDrain {
			t.Fatalf("%s verdicts = %+v, want one INFO that does not drain", tc.check, got)
		}
		if !strings.Contains(got[0].Messages[0], "warm-up grace period") || !strings.Contains(got[0].Messages[0], "GPU-A") {
			t.Errorf("%s message = %q, want the GPU and the reason", tc.check, got[0].Messages[0])
		}
		faulted := gpuMeasurements("GPU-A", "0000:19:00.0", map[dcgmhealth.System]reading{tc.system: {"bad", dcgmhealth.ResultFail, tc.code}})
		if got := verdictsFor(t, tc.arch, tc.check, faulted...); got[0].Severity != health.Critical {
			t.Errorf("%s with a FAIL = %v, want CRITICAL", tc.check, got[0].Severity)
		}
	}
	for _, system := range []dcgmhealth.System{dcgmhealth.SystemMemory, dcgmhealth.SystemInfoROM, dcgmhealth.SystemDriver, "unknown"} {
		if dcgmhealth.NeedsHistory(system) {
			t.Errorf("NeedsHistory(%s) = true, want false", system)
		}
	}
}

// A hostengine that predates the driver system accepts its watch without
// evaluating it. The adapter's unevaluated result reads as INFO with no drain,
// naming the release the system needs, and a reported fault still wins.
func TestUnevaluatedSystemIsInfoWithoutDrain(t *testing.T) {
	checked := 0
	for _, c := range dcgmhealth.CodeTable() {
		if c.System != dcgmhealth.SystemDriver {
			continue
		}
		checked++
		check := "dcgm_health_" + c.Name
		unevaluated := gpuMeasurements("GPU-A", "0000:19:00.0", map[dcgmhealth.System]reading{dcgmhealth.SystemDriver: {"The hostengine runs DCGM 4.4.2.", dcgmhealth.ResultUnevaluated, 0}})
		got := verdictsFor(t, "GB200", check, unevaluated...)
		if len(got) != 1 || got[0].Severity != health.Info || got[0].RecommendedAction.OperationalState == health.OperationalDrain {
			t.Fatalf("%s verdicts = %+v, want one INFO that does not drain", check, got)
		}
		for _, want := range []string{"GPU-A", "DCGM 4.5.0 or later", "DCGM 4.4.2"} {
			if !strings.Contains(got[0].Messages[0], want) {
				t.Errorf("%s message %q missing %q", check, got[0].Messages[0], want)
			}
		}
		faulted := gpuMeasurements("GPU-A", "0000:19:00.0", map[dcgmhealth.System]reading{dcgmhealth.SystemDriver: {"requested", dcgmhealth.ResultFail, c.Number}})
		if got := verdictsFor(t, "GB200", check, faulted...); len(got) != 1 || got[0].Severity != health.Critical {
			t.Errorf("%s with a FAIL = %+v, want CRITICAL", check, got)
		}
	}
	if checked != 5 {
		t.Errorf("driver checks = %d, want 5", checked)
	}
}

// Only a hostengine known to predate a system's first evaluating release
// leaves it unevaluated: a version that cannot be read is not taken as too old.
func TestUnevaluated(t *testing.T) {
	for _, tc := range []struct {
		system  dcgmhealth.System
		version string
		want    bool
	}{
		{dcgmhealth.SystemDriver, "4.4.2", true},
		{dcgmhealth.SystemDriver, "3.3.9", true},
		{dcgmhealth.SystemDriver, "4.4.2-1", true},
		{dcgmhealth.SystemDriver, "4.5.0", false},
		{dcgmhealth.SystemDriver, "4.10.0", false},
		{dcgmhealth.SystemDriver, "5.0.0", false},
		{dcgmhealth.SystemDriver, "", false},
		{dcgmhealth.SystemDriver, "4.4", false},
		{dcgmhealth.SystemDriver, "unknown", false},
		{dcgmhealth.SystemMemory, "3.0.0", false},
		{"unknown", "3.0.0", false},
	} {
		if got := dcgmhealth.Unevaluated(tc.system, tc.version); got != tc.want {
			t.Errorf("Unevaluated(%s, %q) = %v, want %v", tc.system, tc.version, got, tc.want)
		}
	}
}

// The description names the release its INFO rule names, and says the INFO
// needs the hostengine's version, since one that cannot be read keeps PASS.
func TestUnevaluatedSystemDescriptionMatchesItsRule(t *testing.T) {
	checked := 0
	for _, cd := range dcgmhealth.Checks() {
		for _, r := range cd.Rules {
			if !strings.HasSuffix(r.Expression, fmt.Sprintf(" == %d", dcgmhealth.ResultUnevaluated)) {
				continue
			}
			checked++
			_, rest, _ := strings.Cut(r.Message, "needs DCGM ")
			release, _, ok := strings.Cut(rest, " or later")
			if !ok || release == "" {
				t.Fatalf("%s INFO message %q names no release", cd.ID, r.Message)
			}
			for _, want := range []string{"Needs DCGM " + release + " or later", "when the hostengine's version is known"} {
				if !strings.Contains(cd.Description, want) {
					t.Errorf("%s description %q missing %q", cd.ID, cd.Description, want)
				}
			}
		}
	}
	if checked != 5 {
		t.Errorf("checks with an unevaluated rule = %d, want 5", checked)
	}
}

func TestIsCheck(t *testing.T) {
	for _, cd := range dcgmhealth.Checks() {
		if !dcgmhealth.IsCheck(cd.ID) {
			t.Errorf("IsCheck(%s) = false, want true", cd.ID)
		}
	}
	for _, id := range []string{"gpu_count", "dcgm_health_unknown", "dcgm_health_memory", ""} {
		if dcgmhealth.IsCheck(id) {
			t.Errorf("IsCheck(%q) = true, want false", id)
		}
	}
}
