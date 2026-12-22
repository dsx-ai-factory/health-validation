// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package xid_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/dsx-ai-factory/health-validation/catalog"
	"github.com/dsx-ai-factory/health-validation/catalog/health"
	"github.com/dsx-ai-factory/health-validation/catalog/internal/scope"
	"github.com/dsx-ai-factory/health-validation/catalog/xid"
)

func xidCatalog(t *testing.T, opts ...catalog.Option) *catalog.Catalog {
	return xidCatalogFor(t, "GB200", opts...)
}

func xidCatalogFor(t *testing.T, architecture string, opts ...catalog.Option) *catalog.Catalog {
	t.Helper()
	defaults := []catalog.Option{
		catalog.WithArchitecture(architecture),
		catalog.WithExecutionContext(health.OperatorInfra),
	}
	cat := catalog.NewEmpty(append(defaults, opts...)...)
	for _, cd := range xid.Checks() {
		cat.MustRegister(cd)
	}
	return cat
}

func thresholdOverride(checkID, thresholdName string, value int64) catalog.Option {
	return catalog.WithOverrides(catalog.NewOverrideSet(catalog.Override{
		CheckID:       checkID,
		ThresholdName: thresholdName,
		Value:         value,
	}))
}

func occurrencesOverride(checkID string, occurrences int64) catalog.Option {
	return thresholdOverride(checkID, "occurrences", occurrences)
}

// measurementFor builds an XidMeasurement directly from raw Xid codes —
// the catalog-native way, with no dmesg parsing. Parsing "NVRM: Xid …"
// log lines is the toolkit's concern (toolkit/xid.ParseXid) and is tested
// there; the catalog only needs the aggregated XidCounts/EventCount.
func measurementFor(codes ...int64) xid.XidMeasurement {
	m := xid.XidMeasurement{Since: "boot"}
	for _, code := range codes {
		m.Events = append(m.Events, xid.XidEvent{PCIAddress: "0000:01:00", XidCode: code, Pid: 1, ProcessName: "app"})
		if m.XidCounts == nil {
			m.XidCounts = make(map[int64]int64)
		}
		m.XidCounts[code]++
		m.EventCount++
	}
	return m
}

func evalXid(t *testing.T, codes ...int64) health.NodeVerdict {
	return evalXidFor(t, "GB200", codes...)
}

func evalXidFor(t *testing.T, architecture string, codes ...int64) health.NodeVerdict {
	t.Helper()
	nv, err := xidCatalogFor(t, architecture).EvaluateAll(measurementFor(codes...))
	if err != nil {
		t.Fatalf("EvaluateAll: %v", err)
	}
	return nv
}

func TestXidErrors_ArchitectureCoverage(t *testing.T) {
	tests := []struct {
		name          string
		checkID       string
		architectures []string
	}{
		{name: "all generations", checkID: "gpu_xid_46", architectures: []string{"A100", "H100", "H200", "B200", "B300", "GB200", "GB300", "VR"}},
		{name: "HGX and PCIe baseboards, not Grace", checkID: "gpu_xid_54", architectures: []string{"A100", "H100", "H200", "B200", "B300"}},
		{name: "Hopper only", checkID: "gpu_xid_136", architectures: []string{"H100", "H200"}},
		{name: "Hopper, Blackwell and Rubin", checkID: "gpu_xid_110", architectures: []string{"H100", "H200", "B200", "B300", "GB200", "GB300", "VR"}},
		{name: "GB-x00 and Rubin, not HGX", checkID: "gpu_xid_142", architectures: []string{"GB200", "GB300", "VR"}},
		{name: "NVLink5 is Blackwell and Rubin only", checkID: "gpu_xid_144", architectures: []string{"B200", "B300", "GB200", "GB300", "VR"}},
		{name: "common warning", checkID: "gpu_xid_8", architectures: []string{"A100", "H100", "H200", "B200", "B300", "GB200", "GB300", "VR"}},
		{name: "Ampere and Hopper warning", checkID: "gpu_xid_80", architectures: []string{"A100", "H100", "H200"}},
		{name: "Hopper, Blackwell and Rubin warning", checkID: "gpu_xid_96", architectures: []string{"H100", "H200", "B200", "B300", "GB200", "GB300", "VR"}},
		{name: "Blackwell and Rubin warning", checkID: "gpu_xid_126", architectures: []string{"B200", "B300", "GB200", "GB300", "VR"}},
		{name: "Blackwell and Rubin, channel retirement", checkID: "gpu_xid_160", architectures: []string{"B200", "B300", "GB200", "GB300", "VR"}},
		{name: "Blackwell and Rubin, channel retirement failure", checkID: "gpu_xid_161", architectures: []string{"B200", "B300", "GB200", "GB300", "VR"}},
		{name: "all generations, DRAM error", checkID: "gpu_xid_171", architectures: []string{"A100", "H100", "H200", "B200", "B300", "GB200", "GB300", "VR"}},
		{name: "GB-x00 and Rubin, C2C link failure", checkID: "gpu_xid_173", architectures: []string{"GB200", "GB300", "VR"}},
		{name: "all generations, memory subsystem error", checkID: "gpu_xid_175", architectures: []string{"A100", "H100", "H200", "B200", "B300", "GB200", "GB300", "VR"}},
		{name: "GB-x00 and Rubin, containment", checkID: "gpu_xid_179", architectures: []string{"GB200", "GB300", "VR"}},
		{name: "GB-x00 and Rubin, C2C training", checkID: "gpu_xid_181", architectures: []string{"GB200", "GB300", "VR"}},
		{name: "all generations, bad TSG", checkID: "gpu_xid_184", architectures: []string{"A100", "H100", "H200", "B200", "B300", "GB200", "GB300", "VR"}},
		{name: "informational all generations", checkID: "gpu_xid_154", architectures: []string{"A100", "H100", "H200", "B200", "B300", "GB200", "GB300", "VR"}},
	}

	definitions := make(map[string]health.CheckDefinition)
	for _, def := range xid.Checks() {
		definitions[def.ID] = def
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			def, ok := definitions[tt.checkID]
			if !ok {
				t.Fatalf("check %q not found", tt.checkID)
			}
			if !slices.Equal(def.Architectures, tt.architectures) {
				t.Errorf("Architectures = %v, want %v", def.Architectures, tt.architectures)
			}
		})
	}
}

func TestXidErrors_AllChecksHaveOccurrencesThreshold(t *testing.T) {
	for _, def := range xid.Checks() {
		spec, ok := def.Thresholds["occurrences"]
		if !ok {
			t.Errorf("%s: missing occurrences threshold", def.ID)
			continue
		}
		if spec.Value != int64(1) {
			t.Errorf("%s: occurrences default = %v, want 1", def.ID, spec.Value)
		}
		if spec.ValueType != health.ThresholdInt64 {
			t.Errorf("%s: occurrences value type = %v, want ThresholdInt64", def.ID, spec.ValueType)
		}
		if spec.Category != health.DefaultThreshold {
			t.Errorf("%s: occurrences category = %v, want DefaultThreshold", def.ID, spec.Category)
		}
		if spec.Unit != "count" {
			t.Errorf("%s: occurrences unit = %q, want count", def.ID, spec.Unit)
		}
	}
}

func TestXidErrors_OccurrencesOverride(t *testing.T) {
	tests := []struct {
		name         string
		checkID      string
		code         int64
		wantSeverity health.Severity
	}{
		{name: "critical", checkID: "gpu_xid_79", code: 79, wantSeverity: health.Critical},
		{name: "warning", checkID: "gpu_xid_8", code: 8, wantSeverity: health.Warning},
		{name: "xid 45 alone", checkID: "gpu_xid_45", code: 45, wantSeverity: health.Warning},
		{name: "unreadable recovery action", checkID: "gpu_xid_154", code: 154, wantSeverity: health.Warning},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cat := xidCatalog(t, occurrencesOverride(tt.checkID, 2))
			for _, tc := range []struct {
				name string
				m    xid.XidMeasurement
				want health.Severity
			}{
				{name: "below threshold", m: measurementFor(tt.code), want: health.Pass},
				{name: "at threshold", m: measurementFor(tt.code, tt.code), want: tt.wantSeverity},
			} {
				t.Run(tc.name, func(t *testing.T) {
					v, err := cat.Evaluate(tt.checkID, tc.m)
					if err != nil {
						t.Fatal(err)
					}
					if v.Severity != tc.want {
						t.Errorf("Severity = %v, want %v", v.Severity, tc.want)
					}
					resolved := v.Thresholds["occurrences"]
					if resolved.Value != int64(2) || resolved.OriginalValue != int64(1) || !resolved.Overridden {
						t.Errorf("resolved occurrences = %+v, want overridden 2 from default 1", resolved)
					}
				})
			}
		})
	}
}

func TestXidErrors_WarningArchitectureMatrix(t *testing.T) {
	tests := []struct {
		architectures []string
		codes         []int64
	}{
		{
			architectures: []string{"A100", "H100", "H200", "B200", "B300", "GB200", "GB300", "VR"},
			codes:         []int64{8, 11, 13, 25, 31, 32, 39, 40, 41, 45, 60, 68, 69, 70, 71, 72, 75, 76, 77, 78, 82, 83, 84, 85, 86, 88, 89, 94, 183},
		},
		{architectures: []string{"A100", "H100", "H200"}, codes: []int64{80}},
		{architectures: []string{"H100", "H200", "B200", "B300", "GB200", "GB300", "VR"}, codes: []int64{96, 97, 98, 99, 100, 101, 102, 103, 104, 105}},
		{architectures: []string{"B200", "B300", "GB200", "GB300", "VR"}, codes: []int64{126, 127, 128, 129, 130, 131, 132, 133, 134, 135, 139}},
	}

	definitions := make(map[string]health.CheckDefinition)
	for _, def := range xid.Checks() {
		definitions[def.ID] = def
	}
	for _, tt := range tests {
		for _, code := range tt.codes {
			id := fmt.Sprintf("gpu_xid_%d", code)
			def, ok := definitions[id]
			if !ok {
				t.Errorf("check %q not found", id)
				continue
			}
			if !slices.Equal(def.Architectures, tt.architectures) {
				t.Errorf("%s Architectures = %v, want %v", id, def.Architectures, tt.architectures)
			}
		}
	}
}

func TestXidErrors_BlackwellWarningSkipsOnHopper(t *testing.T) {
	nv := evalXidFor(t, "H100", 126)
	for _, v := range nv.SkippedChecks {
		if v.CheckID != "gpu_xid_126" {
			continue
		}
		if v.SkipReason != health.ArchitectureUnsupported {
			t.Errorf("SkipReason = %v, want %v", v.SkipReason, health.ArchitectureUnsupported)
		}
		return
	}
	t.Fatal("gpu_xid_126 architecture skip not found")
}

func TestXidErrors_NewArchitectureSpecificChecks(t *testing.T) {
	tests := []struct {
		name         string
		architecture string
		checkID      string
		wantAction   health.RecommendedAction
		code         int64
		wantSeverity health.Severity
	}{
		{name: "Xid 54 on A100", architecture: "A100", checkID: "gpu_xid_54", code: 54, wantSeverity: health.Critical, wantAction: health.Drain(health.RemediationActionServiceRequired)},
		{name: "Xid 80 on H200", architecture: "H200", checkID: "gpu_xid_80", code: 80, wantSeverity: health.Warning, wantAction: health.MonitorWith(health.RemediationActionRestartApp)},
		{name: "Xid 136 on H100", architecture: "H100", checkID: "gpu_xid_136", code: 136, wantSeverity: health.Critical, wantAction: resetAndServiceForTest()},
		{name: "Xid 160 on B200", architecture: "B200", checkID: "gpu_xid_160", code: 160, wantSeverity: health.Critical, wantAction: resetAndServiceForTest()},
		{name: "Xid 161 on GB300", architecture: "GB300", checkID: "gpu_xid_161", code: 161, wantSeverity: health.Critical, wantAction: health.Drain(health.RemediationActionServiceRequired)},
		{name: "Xid 166 on GB200", architecture: "GB200", checkID: "gpu_xid_166", code: 166, wantSeverity: health.Critical, wantAction: resetAndServiceForTest()},
		{name: "Xid 167 on H100", architecture: "H100", checkID: "gpu_xid_167", code: 167, wantSeverity: health.Critical, wantAction: resetAndServiceForTest()},
		{name: "Xid 168 on A100", architecture: "A100", checkID: "gpu_xid_168", code: 168, wantSeverity: health.Critical, wantAction: health.Drain(health.RemediationActionServiceRequired)},
		{name: "Xid 169 on H200", architecture: "H200", checkID: "gpu_xid_169", code: 169, wantSeverity: health.Critical, wantAction: resetAndServiceForTest()},
		{name: "Xid 170 on GB300", architecture: "GB300", checkID: "gpu_xid_170", code: 170, wantSeverity: health.Warning, wantAction: health.MonitorWith(health.RemediationActionRestartApp)},
		{name: "Xid 171 on A100", architecture: "A100", checkID: "gpu_xid_171", code: 171, wantSeverity: health.Critical, wantAction: resetAndServiceForTest()},
		{name: "Xid 173 on GB200", architecture: "GB200", checkID: "gpu_xid_173", code: 173, wantSeverity: health.Critical, wantAction: health.Drain(health.RemediationActionServiceRequired)},
		{name: "Xid 175 on H100", architecture: "H100", checkID: "gpu_xid_175", code: 175, wantSeverity: health.Critical, wantAction: resetAndServiceForTest()},
		{name: "Xid 177 on VR", architecture: "VR", checkID: "gpu_xid_177", code: 177, wantSeverity: health.Critical, wantAction: resetAndServiceForTest()},
		{name: "Xid 179 on VR", architecture: "VR", checkID: "gpu_xid_179", code: 179, wantSeverity: health.Critical, wantAction: resetAndServiceForTest()},
		{name: "Xid 180 on VR", architecture: "VR", checkID: "gpu_xid_180", code: 180, wantSeverity: health.Critical, wantAction: resetAndServiceForTest()},
		{name: "Xid 181 on GB300", architecture: "GB300", checkID: "gpu_xid_181", code: 181, wantSeverity: health.Critical, wantAction: resetAndServiceForTest()},
		{name: "Xid 182 on VR", architecture: "VR", checkID: "gpu_xid_182", code: 182, wantSeverity: health.Critical, wantAction: health.Drain(health.RemediationActionServiceRequired)},
		{name: "Xid 183 on A100", architecture: "A100", checkID: "gpu_xid_183", code: 183, wantSeverity: health.Warning, wantAction: health.MonitorWith(health.RemediationActionRestartApp)},
		{name: "Xid 184 on H200", architecture: "H200", checkID: "gpu_xid_184", code: 184, wantSeverity: health.Critical, wantAction: resetAndServiceForTest()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v, ok := checkResult(evalXidFor(t, tt.architecture, tt.code), tt.checkID)
			if !ok {
				t.Fatalf("%s verdict not found", tt.checkID)
			}
			if v.Severity != tt.wantSeverity {
				t.Errorf("Severity = %v, want %v", v.Severity, tt.wantSeverity)
			}
			if !v.RecommendedAction.Equal(tt.wantAction) {
				t.Errorf("RecommendedAction = %v, want %v", v.RecommendedAction, tt.wantAction)
			}
		})
	}
}

func resetAndServiceForTest() health.RecommendedAction {
	return health.Drain(health.RemediationActionResetGPU, health.RemediationActionServiceRequired)
}

func TestXidErrors_SeverityByBucket(t *testing.T) {
	tests := []struct {
		name string
		code int64
		want health.Severity
	}{
		{"reset_gpu (46)", 46, health.Critical},
		{"fell off bus (79)", 79, health.Critical},
		{"memory remapping failure (64)", 64, health.Critical},
		{"double bit ECC error (48)", 48, health.Critical},
		{"app fault (11)", 11, health.Warning},
		{"graphics engine exception (13)", 13, health.Warning},
		{"memory page fault (31)", 31, health.Warning},
		{"vgpu start (78)", 78, health.Warning},
		{"preemptive removal (45)", 45, health.Warning},
		{"key rotation (151)", 151, health.Critical},
		{"recovery action changed, transition unreadable (154)", 154, health.Warning},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			nv := evalXid(t, tc.code)
			if nv.OverallSeverity != tc.want {
				t.Errorf("code %d: OverallSeverity = %v, want %v", tc.code, nv.OverallSeverity, tc.want)
			}
		})
	}
}

func TestXidErrors_WarningActionByBucket(t *testing.T) {
	tests := []struct {
		name string
		want health.RecommendedAction
		code int64
	}{
		{"app fault (13)", health.MonitorWith(health.RemediationActionRestartApp), 13},
		{"memory page fault (31)", health.MonitorWith(health.RemediationActionRestartApp), 31},
		{"vgpu start (78)", health.MonitorWith(health.RemediationActionUpdateSWFW), 78},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v, ok := checkResult(evalXid(t, tc.code), fmt.Sprintf("gpu_xid_%d", tc.code))
			if !ok {
				t.Fatalf("gpu_xid_%d verdict not found", tc.code)
			}
			if !v.RecommendedAction.Equal(tc.want) {
				t.Errorf("code %d: RecommendedAction = %v, want %v", tc.code, v.RecommendedAction, tc.want)
			}
			wantCode := fmt.Sprintf("Xid %d", tc.code)
			if len(v.Messages) != 1 || !strings.Contains(v.Messages[0], wantCode) {
				t.Errorf("code %d: Messages = %q, want one message containing %q", tc.code, v.Messages, wantCode)
			}
		})
	}
}

func TestXidErrors_Xid45Workflow(t *testing.T) {
	tests := []struct {
		name         string
		message      string
		codes        []int64
		action       health.RecommendedAction
		wantSeverity health.Severity
	}{
		{
			name:         "alone",
			codes:        []int64{45},
			wantSeverity: health.Warning,
			action:       health.MonitorWith(health.RemediationActionRestartApp),
			message:      "GPU Xid 45 occurred alone; restart the application. If Xid 45 recurs with no other Xid, report the issue.",
		},
		{
			name:         "with another Xid",
			codes:        []int64{45, 46},
			wantSeverity: health.Info,
			action:       health.NoAction,
			message:      "GPU Xid 45 accompanied another Xid; no Xid 45-specific remediation is needed. Follow the accompanying Xid's guidance.",
		},
		{
			name:         "with an Xid that has no check",
			codes:        []int64{45, 137},
			wantSeverity: health.Info,
			action:       health.NoAction,
			message:      "GPU Xid 45 accompanied another Xid; no Xid 45-specific remediation is needed. Follow the accompanying Xid's guidance.",
		},
		{
			name:         "Xid 154 does not count as a companion",
			codes:        []int64{45, 154},
			wantSeverity: health.Warning,
			action:       health.MonitorWith(health.RemediationActionRestartApp),
			message:      "GPU Xid 45 occurred alone; restart the application. If Xid 45 recurs with no other Xid, report the issue.",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v, ok := checkResult(evalXid(t, tt.codes...), "gpu_xid_45")
			if !ok {
				t.Fatal("gpu_xid_45 verdict not found")
			}
			if v.Severity != tt.wantSeverity {
				t.Errorf("Severity = %v, want %v", v.Severity, tt.wantSeverity)
			}
			if !v.RecommendedAction.Equal(tt.action) {
				t.Errorf("RecommendedAction = %v, want %v", v.RecommendedAction, tt.action)
			}
			if len(v.Messages) != 1 || v.Messages[0] != tt.message {
				t.Errorf("Messages = %q, want [%q]", v.Messages, tt.message)
			}
		})
	}
}

func TestXidErrors_Xid151IsCritical(t *testing.T) {
	v, ok := checkResult(evalXid(t, 151), "gpu_xid_151")
	if !ok {
		t.Fatalf("gpu_xid_151 verdict not found")
	}
	if v.Severity != health.Critical {
		t.Errorf("Severity = %v, want %v", v.Severity, health.Critical)
	}
	want := health.Drain(health.RemediationActionRestartOS, health.RemediationActionServiceRequired)
	if !v.RecommendedAction.Equal(want) {
		t.Errorf("RecommendedAction = %v, want %v", v.RecommendedAction, want)
	}
	wantMessage := "GPU Xid 151 (key rotation error) detected. Restart the affected VM; contact the operator if the error persists."
	if len(v.Messages) != 1 || v.Messages[0] != wantMessage {
		t.Errorf("Messages = %q, want [%q]", v.Messages, wantMessage)
	}
}

// nvlink5MeasurementFor builds an XidMeasurement for one NVLink5-family
// event (144-150), the way toolkit/xid.ParseXid would after decoding the
// extended Fatal/Nonfatal log format.
func nvlink5MeasurementFor(code int64, fatal bool) xid.XidMeasurement {
	m := xid.XidMeasurement{
		Since:     "boot",
		XidCounts: map[int64]int64{code: 1},
		Events: []xid.XidEvent{{
			PCIAddress: "0000:01:00",
			XidCode:    code,
			NVLink5:    &xid.NVLink5Detail{SubComponent: "NETIR_LINK_EVT", Fatal: fatal, Link: 8},
		}},
		EventCount: 1,
	}
	if fatal {
		m.FatalXidCounts = map[int64]int64{code: 1}
	}
	return m
}

func TestXidErrors_NVLink5_FatalIsCritical(t *testing.T) {
	nv, err := xidCatalog(t).EvaluateAll(nvlink5MeasurementFor(146, true))
	if err != nil {
		t.Fatalf("EvaluateAll: %v", err)
	}
	if nv.OverallSeverity != health.Critical {
		t.Errorf("OverallSeverity = %v, want CRITICAL", nv.OverallSeverity)
	}
	v, ok := checkResult(nv, "gpu_xid_146")
	if !ok {
		t.Fatalf("gpu_xid_146 verdict not found")
	}
	if v.Severity != health.Critical {
		t.Errorf("gpu_xid_146 severity = %v, want CRITICAL", v.Severity)
	}
	if want := health.Drain(health.RemediationActionResetGPU, health.RemediationActionServiceRequired); !v.RecommendedAction.Equal(want) {
		t.Errorf("RecommendedAction = %v, want %v", v.RecommendedAction, want)
	}
}

// TestXidErrors_NVLink5_UnmatchedNonfatalIsWarning pins a Nonfatal
// occurrence the decode table has no row for: no row says to ignore it,
// so it reports WARNING with monitor rather than the INFO a confirmed
// IGNORE gets.
func TestXidErrors_NVLink5_UnmatchedNonfatalIsWarning(t *testing.T) {
	nv, err := xidCatalog(t).EvaluateAll(nvlink5MeasurementFor(146, false))
	if err != nil {
		t.Fatalf("EvaluateAll: %v", err)
	}
	v, ok := checkResult(nv, "gpu_xid_146")
	if !ok {
		t.Fatalf("gpu_xid_146 verdict not found")
	}
	if v.Severity != health.Warning {
		t.Errorf("gpu_xid_146 severity = %v, want WARNING", v.Severity)
	}
	if !v.RecommendedAction.Equal(health.Monitor) {
		t.Errorf("RecommendedAction = %v, want monitor", v.RecommendedAction)
	}
}

// TestXidErrors_NVLink5_ConfirmedIgnoreIsInfoNoAction is the other half:
// a row the table resolves to IGNORE costs the node nothing. Xid 148
// NVLPW_CTRL is disambiguated by ErrorStatus alone, so it matches without
// a driver version.
func TestXidErrors_NVLink5_ConfirmedIgnoreIsInfoNoAction(t *testing.T) {
	m := nvlink5MeasurementFor(148, false)
	m.Events[0].NVLink5 = &xid.NVLink5Detail{SubComponent: "NVLPW_CTRL", ErrorStatus: "0x80000000", Link: 8}
	nv, err := xidCatalog(t).EvaluateAll(m)
	if err != nil {
		t.Fatalf("EvaluateAll: %v", err)
	}
	if nv.OverallSeverity != health.Info {
		t.Errorf("OverallSeverity = %v, want INFO", nv.OverallSeverity)
	}
	v, ok := checkResult(nv, "gpu_xid_148")
	if !ok {
		t.Fatalf("gpu_xid_148 verdict not found")
	}
	if v.Severity != health.Info || !v.RecommendedAction.Equal(health.NoAction) {
		t.Errorf("gpu_xid_148 = %v %v, want INFO with no action", v.Severity, v.RecommendedAction)
	}
}

// TestXidErrors_NVLink5_ConfirmedAndUnconfirmedResetsCountTogether pins
// both kinds of reset against one occurrences threshold: they are the
// same outcome, and splitting them would let two resets pass at 2.
func TestXidErrors_NVLink5_ConfirmedAndUnconfirmedResetsCountTogether(t *testing.T) {
	cat := xidCatalog(t, thresholdOverride("gpu_xid_144", "occurrences", 2))
	confirmed := xid.XidEvent{
		PCIAddress: "0000:01:00",
		XidCode:    144,
		NVLink5:    &xid.NVLink5Detail{SubComponent: "SAW_MVB", ErrorStatus: "0x00000002", Fatal: true, Link: 8},
	}
	unconfirmed := xid.XidEvent{
		PCIAddress: "0000:01:00",
		XidCode:    144,
		NVLink5:    &xid.NVLink5Detail{SubComponent: "UNKNOWN_FUTURE_SUBCODE", ErrorStatus: "0x12345678", Fatal: true, Link: 8},
	}
	const confirmedMsg, unconfirmedMsg = "resolves this occurrence to a GPU reset", "does not confirm a reset"
	for _, tt := range []struct {
		name     string
		events   []xid.XidEvent
		messages []string
		want     health.Severity
	}{
		{name: "one confirmed and one unconfirmed", events: []xid.XidEvent{confirmed, unconfirmed}, want: health.Critical, messages: []string{confirmedMsg, unconfirmedMsg}},
		{name: "two unconfirmed", events: []xid.XidEvent{unconfirmed, unconfirmed}, want: health.Critical, messages: []string{unconfirmedMsg}},
		{name: "one confirmed", events: []xid.XidEvent{confirmed}, want: health.Pass},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := int64(len(tt.events))
			m := xid.XidMeasurement{
				Since:          "boot",
				XidCounts:      map[int64]int64{144: n},
				FatalXidCounts: map[int64]int64{144: n},
				Events:         tt.events,
				EventCount:     n,
			}
			v, err := cat.Evaluate("gpu_xid_144", m)
			if err != nil {
				t.Fatal(err)
			}
			if v.Severity != tt.want {
				t.Fatalf("severity = %v %q, want %v", v.Severity, v.Messages, tt.want)
			}
			if len(v.Messages) != len(tt.messages) {
				t.Fatalf("Messages = %q, want %d", v.Messages, len(tt.messages))
			}
			for i, want := range tt.messages {
				if !strings.Contains(v.Messages[i], want) {
					t.Errorf("Messages[%d] = %q, want it to contain %q", i, v.Messages[i], want)
				}
			}
		})
	}
}

// TestXidErrors_NVLink5_LinkFatalParentIsUnconfirmed pins the Xid 149
// parent and subtype checks for a Link-Fatal 149.4 with no driver
// version: the parent cannot place it in a row and says so (WARNING), and
// the subtype keeps its reset.
func TestXidErrors_NVLink5_LinkFatalParentIsUnconfirmed(t *testing.T) {
	m := nvlink5SubXidCodeMeasurementFor("149.4", false)
	m.Events[0].NVLink5.LinkFatal = true
	nv, err := xidCatalog(t).EvaluateAll(m)
	if err != nil {
		t.Fatalf("EvaluateAll: %v", err)
	}
	parent, ok := checkResult(nv, "gpu_xid_149")
	if !ok {
		t.Fatalf("gpu_xid_149 verdict not found")
	}
	if parent.Severity != health.Warning || len(parent.Messages) != 1 || !strings.Contains(parent.Messages[0], "no confirmed entry") {
		t.Errorf("gpu_xid_149 = %v %q, want WARNING saying the table has no confirmed entry", parent.Severity, parent.Messages)
	}
	subtype, ok := checkResult(nv, "gpu_xid_149_4")
	if !ok {
		t.Fatalf("gpu_xid_149_4 verdict not found")
	}
	if subtype.Severity != health.Critical {
		t.Errorf("gpu_xid_149_4 severity = %v, want CRITICAL", subtype.Severity)
	}
}

// TestXidErrors_NVLink5_OccurrencesGatesEachBucket pins the occurrences
// threshold on the resolution rules: a bucket fires once this code has
// resolved to it at least that many times.
func TestXidErrors_NVLink5_OccurrencesGatesEachBucket(t *testing.T) {
	cat := xidCatalog(t, thresholdOverride("gpu_xid_149", "occurrences", 2))

	once := nvlink5MeasurementFor(149, true)
	v, err := cat.Evaluate("gpu_xid_149", once)
	if err != nil {
		t.Fatal(err)
	}
	if v.Severity != health.Pass {
		t.Errorf("one occurrence with occurrences=2: severity = %v, want PASS", v.Severity)
	}

	twice := nvlink5MeasurementFor(149, true)
	twice.Events = append(twice.Events, twice.Events[0])
	twice.XidCounts[149], twice.FatalXidCounts[149], twice.EventCount = 2, 2, 2
	v, err = cat.Evaluate("gpu_xid_149", twice)
	if err != nil {
		t.Fatal(err)
	}
	if v.Severity != health.Critical {
		t.Errorf("two occurrences with occurrences=2: severity = %v, want CRITICAL", v.Severity)
	}
}

// intrInfoForSubXidCode builds an IntrInfo register value whose
// fault-subtype bits (IntrInfo[25:20]) encode subcode's digit, e.g.
// "149.4" -> "0x00400000", so a test measurement carries the raw field
// a sensor would and sub_xid_code_counts is derived from it.
func intrInfoForSubXidCode(subcode string) string {
	_, digit, _ := strings.Cut(subcode, ".")
	v, err := strconv.ParseUint(digit, 16, 8)
	if err != nil {
		panic("intrInfoForSubXidCode: bad subcode " + subcode)
	}
	return fmt.Sprintf("0x%08x", v<<20)
}

// nvlink5SubXidCodeMeasurementFor builds an XidMeasurement for one Xid 149
// NETIR_LINK_EVT/NETIR_LINK_DOWN event carrying the given subcode, the way
// toolkit/xid.ParseXid would after decoding the extended log format.
func nvlink5SubXidCodeMeasurementFor(subcode string, fatal bool) xid.XidMeasurement {
	m := xid.XidMeasurement{
		Since:     "boot",
		XidCounts: map[int64]int64{149: 1},
		Events: []xid.XidEvent{{
			PCIAddress: "0000:01:00",
			XidCode:    149,
			NVLink5: &xid.NVLink5Detail{
				SubComponent: "NETIR_LINK_EVT",
				IntrInfo:     intrInfoForSubXidCode(subcode),
				Fatal:        fatal,
				Link:         8,
			},
		}},
		EventCount: 1,
	}
	if fatal {
		m.FatalXidCounts = map[int64]int64{149: 1}
	}
	return m
}

func TestXidErrors_NVLink5SubXidCode_Critical(t *testing.T) {
	nv, err := xidCatalog(t).EvaluateAll(nvlink5SubXidCodeMeasurementFor("149.4", true))
	if err != nil {
		t.Fatalf("EvaluateAll: %v", err)
	}
	v, ok := checkResult(nv, "gpu_xid_149_4")
	if !ok {
		t.Fatalf("gpu_xid_149_4 verdict not found")
	}
	if v.Severity != health.Critical {
		t.Errorf("gpu_xid_149_4 severity = %v, want CRITICAL", v.Severity)
	}
	if want := health.Drain(health.RemediationActionResetGPU, health.RemediationActionServiceRequired); !v.RecommendedAction.Equal(want) {
		t.Errorf("RecommendedAction = %v, want %v", v.RecommendedAction, want)
	}
}

func TestXidErrors_NVLink5SubXidCode_IgnoreIsInfo(t *testing.T) {
	// Subcode 149.26 is one of the two rows (with 149.28) whose
	// decode-table resolution is IGNORE rather than RESET_GPU.
	nv, err := xidCatalog(t).EvaluateAll(nvlink5SubXidCodeMeasurementFor("149.26", false))
	if err != nil {
		t.Fatalf("EvaluateAll: %v", err)
	}
	v, ok := checkResult(nv, "gpu_xid_149_26")
	if !ok {
		t.Fatalf("gpu_xid_149_26 verdict not found")
	}
	if v.Severity != health.Info {
		t.Errorf("gpu_xid_149_26 severity = %v, want INFO", v.Severity)
	}
	if !v.RecommendedAction.Equal(health.NoAction) {
		t.Errorf("RecommendedAction = %v, want NoAction", v.RecommendedAction)
	}
}

func TestXidErrors_NVLink5SubXidCode_OccurrencesOverride(t *testing.T) {
	m := nvlink5SubXidCodeMeasurementFor("149.4", true)
	cat := xidCatalog(t, occurrencesOverride("gpu_xid_149_4", 2))

	nv, err := cat.EvaluateAll(m)
	if err != nil {
		t.Fatal(err)
	}
	v, ok := checkResult(nv, "gpu_xid_149_4")
	if !ok {
		t.Fatal("gpu_xid_149_4 verdict not found")
	}
	if v.Severity != health.Pass {
		t.Errorf("one occurrence severity = %v, want PASS", v.Severity)
	}

	m.Events = append(m.Events, m.Events[0])
	m.XidCounts[149] = 2
	m.FatalXidCounts[149] = 2
	m.EventCount = 2
	nv, err = cat.EvaluateAll(m)
	if err != nil {
		t.Fatal(err)
	}
	v, ok = checkResult(nv, "gpu_xid_149_4")
	if !ok {
		t.Fatal("gpu_xid_149_4 verdict not found")
	}
	if v.Severity != health.Critical {
		t.Errorf("two occurrences severity = %v, want CRITICAL", v.Severity)
	}
}

func TestXidErrors_NVLink5SubXidCode_AdditiveWithBaseline(t *testing.T) {
	// A "149.4" Fatal event fires both the per-subcode check and the
	// code-level gpu_xid_149 check: subcode checks are additive, not a
	// replacement.
	nv, err := xidCatalog(t).EvaluateAll(nvlink5SubXidCodeMeasurementFor("149.4", true))
	if err != nil {
		t.Fatalf("EvaluateAll: %v", err)
	}
	for _, id := range []string{"gpu_xid_149", "gpu_xid_149_4"} {
		v, ok := checkResult(nv, id)
		if !ok {
			t.Fatalf("%s verdict not found", id)
		}
		if v.Severity != health.Critical {
			t.Errorf("%s severity = %v, want CRITICAL", id, v.Severity)
		}
	}
}

// TestXidErrors_NVLink5SubXidCode_OnlyItsOwnDigit pins that a subcode
// check fires for its own digit alone, and not at all for a sub-component
// it was not built from.
func TestXidErrors_NVLink5SubXidCode_OnlyItsOwnDigit(t *testing.T) {
	ber := nvlink5SubXidCodeMeasurementFor("149.4", true)
	ber.Events[0].NVLink5.SubComponent = "NETIR_BER_EVENT"

	tests := []struct {
		name string
		want string
		m    xid.XidMeasurement
	}{
		{name: "149.4 fires only gpu_xid_149_4", m: nvlink5SubXidCodeMeasurementFor("149.4", true), want: "gpu_xid_149_4"},
		{name: "unchecked digit fires none", m: nvlink5SubXidCodeMeasurementFor("149.0", true)},
		{name: "other sub-component fires none", m: ber},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nv, err := xidCatalog(t).EvaluateAll(tt.m)
			if err != nil {
				t.Fatalf("EvaluateAll: %v", err)
			}
			for _, v := range nv.CheckResults {
				if !strings.HasPrefix(v.CheckID, "gpu_xid_149_") || v.CheckID == tt.want {
					continue
				}
				if v.Severity != health.Pass {
					t.Errorf("%s severity = %v, want PASS", v.CheckID, v.Severity)
				}
			}
		})
	}
}

func checkResult(nv health.NodeVerdict, checkID string) (health.CheckVerdict, bool) {
	for _, v := range nv.CheckResults {
		if v.CheckID == checkID {
			return v, true
		}
	}
	return health.CheckVerdict{}, false
}

func TestXidErrors_InfoCode_ReportedAsInfo(t *testing.T) {
	// Xid 63 (memory remapping event) has immediate action IGNORE and is
	// not in any bucket, so only gpu_xid_informational reports it, at INFO.
	nv := evalXid(t, 63)
	if nv.OverallSeverity != health.Info {
		t.Errorf("info code 63: OverallSeverity = %v, want INFO", nv.OverallSeverity)
	}
}

func TestXidErrors_NoEvents_Pass(t *testing.T) {
	nv := evalXid(t)
	if nv.OverallSeverity != health.Pass {
		t.Errorf("clean boot: OverallSeverity = %v, want PASS", nv.OverallSeverity)
	}
}

func TestXidErrors_WorstSeverityWins(t *testing.T) {
	// An app fault (WARNING) alongside a reset-class fault (CRITICAL)
	// aggregates to CRITICAL.
	nv := evalXid(t, 11, 79)
	if nv.OverallSeverity != health.Critical {
		t.Errorf("OverallSeverity = %v, want CRITICAL", nv.OverallSeverity)
	}
}

func TestXidErrors_EveryCheckReportsItsOwnEvents(t *testing.T) {
	// No check is on code 9999, so every built-in check scopes away each
	// signal it reports; a check the measurement did not recognise would
	// get them back unchanged. Like evaluation, each check is given only
	// its required signals.
	foreign := map[string]any{
		xid.SignalEvents:           []xid.XidEvent{{PCIAddress: "0000:01:00", XidCode: 9999}},
		xid.SignalXidCounts:        map[int64]int64{9999: 1},
		xid.SignalFatalXidCounts:   map[int64]int64{9999: 1},
		xid.SignalSubXidCodeCounts: map[string]int64{"9999.1": 1},
	}
	for _, cd := range xid.Checks() {
		if !slices.Contains(cd.RequiredSignals, xid.SignalEvents) {
			t.Errorf("%s RequiredSignals = %v, want %s included", cd.ID, cd.RequiredSignals, xid.SignalEvents)
		}
		if cd.ID == "gpu_xid_unknown" || cd.ID == "gpu_xid_informational" {
			continue // their own events are the codes no check is on; see catch_all_test.go
		}
		observed := map[string]any{}
		for _, name := range cd.RequiredSignals {
			observed[name] = foreign[name]
		}
		scoped := xid.XidMeasurement{}.ScopeObservedValues(scope.Request{CheckID: cd.ID, Observed: observed})
		for name, value := range scoped {
			if got, err := json.Marshal(value); err != nil || string(got) != "null" {
				t.Errorf("%s %s = %s, want null", cd.ID, name, got)
			}
		}
	}
}

func TestXidErrors_VerdictScopesAndGroupsEvents(t *testing.T) {
	// One line for each kind of check, with the Xid 13 SM exception logged
	// twice. Each verdict reports only its own events and counts, with the
	// repeated line grouped; a check with nothing of its own reports null.
	unit := xid.XidEvent{
		PCIAddress: "0000:89:00", XidCode: 13, GPC: new(int64(1)), TPC: new(int64(3)), SM: new(int64(0)),
		Message: "NVRM: Xid (PCI:0000:89:00): 13, Graphics SM Warp Exception on (GPC 1, TPC 3, SM 0): Out Of Range Address",
	}
	esr := xid.XidEvent{
		PCIAddress: "0000:89:00", XidCode: 13,
		Message: "NVRM: Xid (PCI:0000:89:00): 13, Graphics Exception: ESR 0x54e730=0xc12000e 0x54e734=0x24",
	}
	ecc := xid.XidEvent{
		PCIAddress: "0000:8a:00", XidCode: 48, Pid: 1234, ProcessName: "python3",
		Message: "NVRM: Xid (PCI:0000:8a:00): 48, pid=1234, name=python3, An uncorrectable double bit error (DBE) has been detected on GPU in the framebuffer at partition 0, subpartition 0.",
	}
	link := xid.XidEvent{
		PCIAddress: "0018:01:00", XidCode: 149,
		NVLink5: &xid.NVLink5Detail{SubComponent: "NETIR_LINK_EVT", IntrInfo: intrInfoForSubXidCode("149.4"), Fatal: true, Link: 8},
		Message: "NVRM: Xid (PCI:0018:01:00): 149, NETIR_LINK_EVT Fatal XC0 i0 Link 08 (" + intrInfoForSubXidCode("149.4") + ")",
	}
	recovery := xid.XidEvent{
		PCIAddress: "0000:89:00", XidCode: 154,
		RecoveryAction: &xid.RecoveryAction{FromCode: "0x0", FromName: "None", ToCode: "0x1", ToName: "GPU Reset Required"},
		Message:        "NVRM: Xid (PCI:0000:89:00): 154, GPU recovery action changed from 0x0 (None) to 0x1 (GPU Reset Required)",
	}
	m := xid.XidMeasurement{
		Since:          "boot",
		XidCounts:      map[int64]int64{13: 3, 48: 1, 149: 1, 154: 1},
		FatalXidCounts: map[int64]int64{149: 1},
		Events:         []xid.XidEvent{unit, esr, unit, ecc, link, recovery},
		EventCount:     6,
	}
	nv, err := xidCatalog(t).EvaluateAll(m)
	if err != nil {
		t.Fatalf("EvaluateAll: %v", err)
	}
	grouped := func(e xid.XidEvent, count int64) xid.XidEvent {
		e.Count = count
		return e
	}
	tests := []struct {
		want    map[string]any
		checkID string
	}{
		{checkID: "gpu_xid_13", want: map[string]any{
			"events":     []xid.XidEvent{grouped(unit, 2), grouped(esr, 1)},
			"xid_counts": map[int64]int64{13: 3},
		}},
		{checkID: "gpu_xid_48", want: map[string]any{
			"events":     []xid.XidEvent{grouped(ecc, 1)},
			"xid_counts": map[int64]int64{48: 1},
		}},
		{checkID: "gpu_xid_149", want: map[string]any{
			"events":                    []xid.XidEvent{grouped(link, 1)},
			"nvlink5_resolution_counts": map[string]int64{"149.RESET_GPU_UNCONFIRMED": 1},
		}},
		{checkID: "gpu_xid_149_4", want: map[string]any{
			"events":              []xid.XidEvent{grouped(link, 1)},
			"sub_xid_code_counts": map[string]int64{"149.4": 1},
		}},
		{checkID: "gpu_xid_154", want: map[string]any{
			"events":                 []xid.XidEvent{grouped(recovery, 1)},
			"recovery_action_counts": map[string]int64{"0x1": 1},
		}},
		{checkID: "gpu_xid_79", want: map[string]any{"events": nil, "xid_counts": nil}},
	}
	for _, test := range tests {
		v, ok := checkResult(nv, test.checkID)
		if !ok {
			t.Errorf("%s verdict not found", test.checkID)
			continue
		}
		got, err := json.Marshal(v.ObservedValues)
		if err != nil {
			t.Fatalf("marshal %s observed values: %v", test.checkID, err)
		}
		// Every Xid check reports the GPU's identity; this measurement has none.
		test.want["gpu_id"], test.want["pci_address"] = "", ""
		want, err := json.Marshal(test.want)
		if err != nil {
			t.Fatalf("marshal %s want: %v", test.checkID, err)
		}
		if string(got) != string(want) {
			t.Errorf("%s observed values =\n%s\nwant\n%s", test.checkID, got, want)
		}
	}
}

func TestXidErrors_EvaluatesRawEventsBeforeScoping(t *testing.T) {
	const checkID = "gpu_xid_13"
	cat := catalog.NewEmpty(catalog.WithArchitecture("GB200"))
	cat.MustRegister(health.CheckDefinition{
		ID:              checkID,
		Category:        health.Xid,
		RequiredSignals: []string{xid.SignalEvents},
		Rules:           []health.Rule{{Expression: "size(events) == 3", Severity: health.Warning}},
	})
	m := measurementFor(13, 13, 48)
	m.Events[0].Message = "NVRM: Xid (PCI:0000:01:00): 13, Graphics SM Warp Exception"
	m.Events[1].Message = m.Events[0].Message

	v, err := cat.Evaluate(checkID, m)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if v.Severity != health.Warning {
		t.Errorf("severity = %v, want WARNING from three events", v.Severity)
	}
	want := m.Events[0]
	want.Count = 2
	got, ok := v.ObservedValues[xid.SignalEvents].([]xid.XidEvent)
	if !ok || !slices.Equal(got, []xid.XidEvent{want}) {
		t.Errorf("observed events = %+v, want [%+v]", got, want)
	}
}

func TestXidErrors_PerCodeCriticalCheck(t *testing.T) {
	// Xid 79 fires its own gpu_xid_79 check (CRITICAL, restart+escalate); every
	// other Xid check runs against the same measurement but passes.
	nv := evalXid(t, 79)

	var critical []health.CheckVerdict
	for _, v := range nv.CheckResults {
		if v.Severity == health.Critical {
			critical = append(critical, v)
		}
	}
	if len(critical) != 1 {
		t.Fatalf("got %d CRITICAL verdicts, want 1 (only gpu_xid_79)", len(critical))
	}
	if critical[0].CheckID != "gpu_xid_79" {
		t.Errorf("CheckID = %q, want gpu_xid_79", critical[0].CheckID)
	}
	if want := health.Drain(health.RemediationActionRestartOS, health.RemediationActionServiceRequired); !critical[0].RecommendedAction.Equal(want) {
		t.Errorf("RecommendedAction = %v, want %v", critical[0].RecommendedAction, want)
	}
	want := "GPU Xid 79 detected: GPU has fallen off the bus and is inaccessible over PCIe. Restart the host. Review system and kernel PCI event logs; contact support for further investigation."
	if len(critical[0].Messages) != 1 || critical[0].Messages[0] != want {
		t.Errorf("Messages = %q, want [%q]", critical[0].Messages, want)
	}
}

func TestXidErrors_Xid78VGPUStartError(t *testing.T) {
	v, ok := checkResult(evalXid(t, 78), "gpu_xid_78")
	if !ok {
		t.Fatalf("gpu_xid_78 verdict not found")
	}
	if v.Severity != health.Warning {
		t.Errorf("Severity = %v, want WARNING", v.Severity)
	}
	if want := health.MonitorWith(health.RemediationActionUpdateSWFW); !v.RecommendedAction.Equal(want) {
		t.Errorf("RecommendedAction = %v, want %v", v.RecommendedAction, want)
	}
	want := "GPU Xid 78 (vGPU start error) detected: the guest driver is incompatible with the host vGPU Manager, or the vGPU type is not supported for the guest OS or GPU. Install a compatible guest driver, update the host vGPU Manager, or assign a supported vGPU type."
	if len(v.Messages) != 1 || v.Messages[0] != want {
		t.Errorf("Messages = %q, want [%q]", v.Messages, want)
	}
}

func TestXidErrors_CHINonDataError_ResetsGPU(t *testing.T) {
	v, ok := checkResult(evalXid(t, 159), "gpu_xid_159")
	if !ok {
		t.Fatalf("gpu_xid_159 verdict not found")
	}
	if v.Severity != health.Critical {
		t.Errorf("Severity = %v, want CRITICAL", v.Severity)
	}
	if want := health.Drain(health.RemediationActionResetGPU, health.RemediationActionServiceRequired); !v.RecommendedAction.Equal(want) {
		t.Errorf("RecommendedAction = %v, want %v", v.RecommendedAction, want)
	}
	want := "GPU Xid 159 detected: CHI non-data error. NVIDIA's CHECK_UVM guidance is to reset the GPU if UVM or vGPU is in use; otherwise ignore the error. Health Validation cannot determine whether either was in use when this error occurred, so it recommends a GPU reset as a conservative default."
	if len(v.Messages) != 1 || v.Messages[0] != want {
		t.Errorf("Messages = %q, want [%q]", v.Messages, want)
	}
}

// TestXidErrors_MessagesCarryGuidance pins the messages that carry NVIDIA
// guidance the recommended action cannot express.
func TestXidErrors_MessagesCarryGuidance(t *testing.T) {
	tests := []struct {
		message string
		code    int64
	}{
		{code: 161, message: "GPU Xid 161 detected: channel retirement failure. Return the system to the provider for troubleshooting."},
		{code: 171, message: "GPU Xid 171 detected: uncorrectable DRAM error. Reset the GPU; if Xid 63 or 64 was also logged, move the affected workloads off the GPU before the reset."},
		{code: 183, message: "GPU Xid 183 detected: GSP firmware could not allocate internal memory. This is firmware memory pressure, not an application exhausting GPU memory, and does not by itself need a GPU reset. Restart the application whose operation failed."},
		{code: 184, message: "GPU Xid 184 detected: bad TSG runlist error. New GPU contexts cannot be created until the GPU is reset."},
	}
	for _, tt := range tests {
		checkID := fmt.Sprintf("gpu_xid_%d", tt.code)
		t.Run(checkID, func(t *testing.T) {
			v, ok := checkResult(evalXid(t, tt.code), checkID)
			if !ok {
				t.Fatalf("%s verdict not found", checkID)
			}
			if len(v.Messages) != 1 || v.Messages[0] != tt.message {
				t.Errorf("Messages = %q, want [%q]", v.Messages, tt.message)
			}
		})
	}
}

func TestXidErrors_AllChecksRequireGPUIdentity(t *testing.T) {
	for _, def := range xid.Checks() {
		if len(def.RequiredSignals) < 2 || !slices.Equal(def.RequiredSignals[:2], []string{xid.SignalGPUID, xid.SignalPCIAddress}) {
			t.Errorf("%s: RequiredSignals = %v, want gpu_id and pci_address first", def.ID, def.RequiredSignals)
		}
	}
}

// resultsFor returns checkID's results keyed by the entity each names, or by
// the GPU ID in observed_values for a PASS result, which names none.
func resultsFor(nv health.NodeVerdict, checkID string) map[string]health.CheckVerdict {
	out := make(map[string]health.CheckVerdict)
	for _, v := range nv.CheckResults {
		if v.CheckID != checkID {
			continue
		}
		key, _ := v.ObservedValues[xid.SignalGPUID].(string)
		if len(v.AffectedEntities) > 0 {
			key = v.AffectedEntities[0]
		}
		out[key] = v
	}
	return out
}

func onGPU(m xid.XidMeasurement, gpuID, pci string) xid.XidMeasurement {
	m.GPUID, m.PCIAddress = gpuID, pci
	return m
}

func TestXidErrors_OccurrencesCountPerGPU(t *testing.T) {
	cat := xidCatalog(t, occurrencesOverride("gpu_xid_79", 2))

	t.Run("one each", func(t *testing.T) {
		nv, err := cat.EvaluateAll(onGPU(measurementFor(79), "GPU-a", "0000:01:00"), onGPU(measurementFor(79), "GPU-b", "0000:02:00"))
		if err != nil {
			t.Fatalf("EvaluateAll: %v", err)
		}
		results := resultsFor(nv, "gpu_xid_79")
		if len(results) != 2 {
			t.Fatalf("got gpu_xid_79 results %v, want one per GPU", results)
		}
		for gpu, v := range results {
			if v.Severity != health.Pass {
				t.Errorf("%s: gpu_xid_79 = %v, want PASS: one occurrence per GPU is below 2", gpu, v.Severity)
			}
		}
	})

	t.Run("two on one GPU", func(t *testing.T) {
		nv, err := cat.EvaluateAll(onGPU(measurementFor(79, 79), "GPU-a", "0000:01:00"))
		if err != nil {
			t.Fatalf("EvaluateAll: %v", err)
		}
		v, ok := resultsFor(nv, "gpu_xid_79")["GPU-a"]
		if !ok || v.Severity != health.Critical || !slices.Equal(v.AffectedEntities, []string{"GPU-a"}) {
			t.Errorf("gpu_xid_79 = %+v, want CRITICAL naming GPU-a", v)
		}
	})
}

// A reset-class 149 on one GPU and an IGNORE-class 149 on another are two
// findings, not one node result carrying both messages.
func TestXidErrors_NVLink5PerGPU(t *testing.T) {
	nv, err := xidCatalog(t).EvaluateAll(
		onGPU(nvlink5SubXidCodeMeasurementFor("149.4", true), "GPU-a", "0018:01:00"),
		onGPU(nvlink5MeasurementFor(149, false), "GPU-b", "0019:01:00"),
	)
	if err != nil {
		t.Fatalf("EvaluateAll: %v", err)
	}
	results := resultsFor(nv, "gpu_xid_149")
	if v := results["GPU-a"]; v.Severity != health.Critical || len(v.Messages) != 1 || !slices.Equal(v.AffectedEntities, []string{"GPU-a"}) {
		t.Errorf("GPU-a gpu_xid_149 = %v %q %v, want CRITICAL with one message naming GPU-a", v.Severity, v.Messages, v.AffectedEntities)
	}
	if v := results["GPU-b"]; v.Severity != health.Warning || len(v.Messages) != 1 || !strings.Contains(v.Messages[0], "no confirmed entry") {
		t.Errorf("GPU-b gpu_xid_149 = %v %q, want WARNING with only the unconfirmed message", v.Severity, v.Messages)
	}
	subCode := resultsFor(nv, "gpu_xid_149_4")
	if subCode["GPU-a"].Severity != health.Critical || subCode["GPU-b"].Severity != health.Pass {
		t.Errorf("gpu_xid_149_4 = GPU-a %v, GPU-b %v; want CRITICAL, PASS", subCode["GPU-a"].Severity, subCode["GPU-b"].Severity)
	}
}

// HGX B300 is Blackwell with NVLink 5 to the baseboard NVSwitches, so the
// per-code critical checks and the NVLink5 (144-150) checks run there.
func TestXidErrors_B300(t *testing.T) {
	tests := []struct {
		name        string
		checkID     string
		measurement xid.XidMeasurement
	}{
		{name: "Xid 79 is critical", checkID: "gpu_xid_79", measurement: measurementFor(79)},
		{name: "Fatal NVLink5 Xid 146 is critical", checkID: "gpu_xid_146", measurement: nvlink5MeasurementFor(146, true)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nv, err := xidCatalogFor(t, "B300").EvaluateAll(tt.measurement)
			if err != nil {
				t.Fatalf("EvaluateAll: %v", err)
			}
			v, ok := checkResult(nv, tt.checkID)
			if !ok {
				t.Fatalf("%s verdict not found", tt.checkID)
			}
			if v.Skipped {
				t.Fatalf("%s skipped (%v), want evaluated on B300", tt.checkID, v.SkipReason)
			}
			if v.Severity != health.Critical {
				t.Errorf("%s severity = %v, want CRITICAL", tt.checkID, v.Severity)
			}
		})
	}
}

// vrOnlyChecks are the codes NVIDIA's Xid catalog lists only for Rubin.
var vrOnlyChecks = []string{"gpu_xid_177", "gpu_xid_180", "gpu_xid_182"}

// NVIDIA's Xid catalog marks every Xid that applies to GB-x00 as
// applying to Rubin too, so VR runs the checks GB300 runs, plus the
// Rubin-only ones in vrOnlyChecks.
func TestXidErrors_VRFollowsGB300(t *testing.T) {
	for _, def := range xid.Checks() {
		gb300 := slices.Contains(def.Architectures, "GB300")
		vr := slices.Contains(def.Architectures, "VR")
		if slices.Contains(vrOnlyChecks, def.ID) {
			if !vr || gb300 || len(def.Architectures) != 1 {
				t.Errorf("%s: architectures = %v, want only VR", def.ID, def.Architectures)
			}
			continue
		}
		if vr != gb300 {
			t.Errorf("%s: VR listed = %v, GB300 listed = %v; want the same", def.ID, vr, gb300)
		}
	}
}

func TestXidErrors_VR(t *testing.T) {
	tests := []struct {
		name         string
		checkID      string
		measurement  xid.XidMeasurement
		wantSeverity health.Severity
		wantSkipped  bool
	}{
		{name: "Xid 79 is critical", checkID: "gpu_xid_79", measurement: measurementFor(79), wantSeverity: health.Critical},
		{name: "Fatal NVLink5 Xid 146 is critical", checkID: "gpu_xid_146", measurement: nvlink5MeasurementFor(146, true), wantSeverity: health.Critical},
		{name: "unmatched Nonfatal NVLink5 Xid 146 is a warning", checkID: "gpu_xid_146", measurement: nvlink5MeasurementFor(146, false), wantSeverity: health.Warning},
		{name: "Xid 13 is a warning", checkID: "gpu_xid_13", measurement: measurementFor(13), wantSeverity: health.Warning},
		{name: "a code no check covers is unknown", checkID: unknownID, measurement: measurementFor(9999), wantSeverity: health.Warning},
		{name: "an informational code is info", checkID: informationalID, measurement: measurementFor(14), wantSeverity: health.Info},
		{name: "HGX-only Xid 54 is skipped", checkID: "gpu_xid_54", measurement: measurementFor(54), wantSkipped: true},
		{name: "Hopper-only Xid 136 is skipped", checkID: "gpu_xid_136", measurement: measurementFor(136), wantSkipped: true},
		{name: "Xid 177 is critical", checkID: "gpu_xid_177", measurement: measurementFor(177), wantSeverity: health.Critical},
		{name: "Xid 180 is critical", checkID: "gpu_xid_180", measurement: measurementFor(180), wantSeverity: health.Critical},
		{name: "Xid 182 is critical", checkID: "gpu_xid_182", measurement: measurementFor(182), wantSeverity: health.Critical},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nv, err := xidCatalogFor(t, "VR").EvaluateAll(tt.measurement)
			if err != nil {
				t.Fatalf("EvaluateAll: %v", err)
			}
			if tt.wantSkipped {
				for _, v := range nv.SkippedChecks {
					if v.CheckID == tt.checkID && v.SkipReason == health.ArchitectureUnsupported {
						return
					}
				}
				t.Fatalf("%s not skipped for an unsupported architecture on VR", tt.checkID)
			}
			v, ok := checkResult(nv, tt.checkID)
			if !ok {
				t.Fatalf("%s verdict not found", tt.checkID)
			}
			if v.Skipped {
				t.Fatalf("%s skipped (%v), want evaluated on VR", tt.checkID, v.SkipReason)
			}
			if v.Severity != tt.wantSeverity {
				t.Errorf("%s severity = %v, want %v", tt.checkID, v.Severity, tt.wantSeverity)
			}
		})
	}
}

// The Rubin-only Xids have their own checks now, so on GB300 they skip
// rather than fall to gpu_xid_unknown; the catalog lists them for Rubin only.
func TestXidErrors_VROnlyCodesSkipOnGB300(t *testing.T) {
	for _, code := range []int64{177, 180, 182} {
		nv, err := xidCatalogFor(t, "GB300").EvaluateAll(measurementFor(code))
		if err != nil {
			t.Fatalf("EvaluateAll: %v", err)
		}
		checkID := fmt.Sprintf("gpu_xid_%d", code)
		skipped := false
		for _, v := range nv.SkippedChecks {
			if v.CheckID == checkID && v.SkipReason == health.ArchitectureUnsupported {
				skipped = true
			}
		}
		if !skipped {
			t.Errorf("%s not skipped on GB300", checkID)
		}
		if v, ok := checkResult(nv, unknownID); ok && v.Severity != health.Pass {
			t.Errorf("Xid %d on GB300: %s severity = %v, want PASS", code, unknownID, v.Severity)
		}
	}
}

// These Xids have their own checks. On a GPU the catalog does not list
// for the code, the check skips and neither the informational nor the
// unknown check reports it.
func TestXidErrors_ActionedCodesLeaveInformational(t *testing.T) {
	tests := []struct {
		architecture string
		code         int64
		wantSkipped  bool
		warning      bool
	}{
		{architecture: "H100", code: 160, wantSkipped: true},
		{architecture: "A100", code: 161, wantSkipped: true},
		{architecture: "GB300", code: 166},
		{architecture: "H100", code: 166, wantSkipped: true},
		{architecture: "VR", code: 167},
		{architecture: "A100", code: 167, wantSkipped: true},
		{architecture: "B200", code: 168},
		{architecture: "A100", code: 169, wantSkipped: true},
		{architecture: "VR", code: 170, warning: true},
		{architecture: "H100", code: 170, wantSkipped: true},
		{architecture: "A100", code: 171},
		{architecture: "B200", code: 173, wantSkipped: true},
		{architecture: "VR", code: 175},
		{architecture: "B300", code: 179, wantSkipped: true},
		{architecture: "H200", code: 181, wantSkipped: true},
		{architecture: "VR", code: 183, warning: true},
		{architecture: "GB300", code: 184},
	}
	for _, tt := range tests {
		checkID := fmt.Sprintf("gpu_xid_%d", tt.code)
		t.Run(fmt.Sprintf("Xid %d on %s", tt.code, tt.architecture), func(t *testing.T) {
			nv, err := xidCatalogFor(t, tt.architecture).EvaluateAll(measurementFor(tt.code))
			if err != nil {
				t.Fatalf("EvaluateAll: %v", err)
			}
			skipped := false
			for _, v := range nv.SkippedChecks {
				if v.CheckID == checkID && v.SkipReason == health.ArchitectureUnsupported {
					skipped = true
				}
			}
			if skipped != tt.wantSkipped {
				t.Errorf("%s skipped = %v, want %v", checkID, skipped, tt.wantSkipped)
			}
			if !tt.wantSkipped {
				want := health.Critical
				if tt.warning {
					want = health.Warning
				}
				if v, ok := checkResult(nv, checkID); !ok || v.Severity != want {
					t.Errorf("%s = %+v, want %v", checkID, v, want)
				}
			}
			for _, id := range []string{informationalID, unknownID} {
				if v, ok := checkResult(nv, id); ok && v.Severity != health.Pass {
					t.Errorf("%s severity = %v, want PASS", id, v.Severity)
				}
			}
		})
	}
}

// TestXidErrors_NVLink5_OneOccurrenceOneMessage pins that one occurrence
// resolves to one bucket. Rules are not first-match-wins: every rule
// whose expression matches contributes its message, so an occurrence
// counted under two buckets would report two contradictory findings.
// Severity alone would not show it.
func TestXidErrors_NVLink5_OneOccurrenceOneMessage(t *testing.T) {
	nv, err := xidCatalog(t).EvaluateAll(nvlink5MeasurementFor(146, true))
	if err != nil {
		t.Fatalf("EvaluateAll: %v", err)
	}
	v, ok := checkResult(nv, "gpu_xid_146")
	if !ok {
		t.Fatalf("gpu_xid_146 verdict not found")
	}

	if len(v.Messages) != 1 {
		t.Errorf("Messages = %q, want exactly one", v.Messages)
	}
}

// TestXidErrors_NVLink5_NonfatalStillReports is the other half of not
// escalating: the event must still appear in the verdict. Dropping the
// rule entirely would silence it, leaving no record that the fault
// occurred at all.
func TestXidErrors_NVLink5_NonfatalStillReports(t *testing.T) {
	nv, err := xidCatalog(t).EvaluateAll(nvlink5MeasurementFor(146, false))
	if err != nil {
		t.Fatalf("EvaluateAll: %v", err)
	}
	v, ok := checkResult(nv, "gpu_xid_146")
	if !ok {
		t.Fatalf("gpu_xid_146 verdict not found")
	}

	if v.Severity != health.Warning {
		t.Errorf("Severity = %v, want WARNING", v.Severity)
	}
	if len(v.Messages) != 1 || !strings.Contains(v.Messages[0], "no confirmed entry") {
		t.Errorf("Messages = %q, want one message saying the table has no confirmed entry", v.Messages)
	}
}
