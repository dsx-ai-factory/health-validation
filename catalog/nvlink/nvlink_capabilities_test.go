// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nvlink_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/dsx-ai-factory/health-validation/catalog"
	"github.com/dsx-ai-factory/health-validation/catalog/health"
	"github.com/dsx-ai-factory/health-validation/catalog/nvlink"
)

// healthyCapabilities reports every required NVLink capability as
// supported on the GPU. The healthy direction is all-true, so each field
// must be set explicitly.
func healthyCapabilities() nvlink.NVLinkMeasurement {
	return nvlink.NVLinkMeasurement{
		GPUID:                        "GPU-0",
		AllLinksSupportP2P:           true,
		AllLinksSupportSysmemAccess:  true,
		AllLinksSupportP2PAtomics:    true,
		AllLinksSupportSysmemAtomics: true,
		AllLinksSupportSLI:           true,
		AllLinksSupportLink:          true,
	}
}

func TestNVLinkCapabilities(t *testing.T) {
	tests := []struct {
		cat              func() *catalog.Catalog
		measurement      func() nvlink.NVLinkMeasurement
		name             string
		wantMessageParts []string
		wantAction       health.RecommendedAction
		wantSeverity     health.Severity
		wantSkipReason   health.SkipReason
		wantSkipped      bool
	}{
		{
			name:         "healthy",
			cat:          func() *catalog.Catalog { return fabricCatalog() },
			measurement:  healthyCapabilities,
			wantSeverity: health.Pass,
		},
		{
			name:         "healthy on VR",
			cat:          func() *catalog.Catalog { return fabricCatalog(catalog.WithArchitecture("VR")) },
			measurement:  healthyCapabilities,
			wantSeverity: health.Pass,
		},
		{
			// B200 and other data-center GPUs report SLI unsupported on
			// healthy, full-speed links.
			name: "SLI unsupported is not graded",
			cat:  func() *catalog.Catalog { return fabricCatalog() },
			measurement: func() nvlink.NVLinkMeasurement {
				m := healthyCapabilities()
				m.AllLinksSupportSLI = false
				return m
			},
			wantSeverity: health.Pass,
		},
		{
			name: "P2P unsupported on VR",
			cat:  func() *catalog.Catalog { return fabricCatalog(catalog.WithArchitecture("VR")) },
			measurement: func() nvlink.NVLinkMeasurement {
				m := healthyCapabilities()
				m.AllLinksSupportP2P = false
				return m
			},
			wantSeverity:     health.Critical,
			wantMessageParts: []string{"GPU-0", "P2P"},
		},
		{
			name: "skipped on wrong architecture",
			cat: func() *catalog.Catalog {
				return catalog.New(
					catalog.WithArchitecture("H100"),
					catalog.WithExecutionContext(health.OperatorInfra),
				)
			},
			measurement:    healthyCapabilities,
			wantSkipped:    true,
			wantSkipReason: health.ArchitectureUnsupported,
		},
		{
			// A GPU whose capability state could not be collected propagates
			// to Unknown regardless of the rules, since the data the check
			// needs is unavailable.
			name: "errored GPU reports unknown",
			cat:  func() *catalog.Catalog { return fabricCatalog() },
			measurement: func() nvlink.NVLinkMeasurement {
				return nvlink.ErroredNVLink("GPU-0", errors.New("nvml capability query failed"), nvlink.SignalAllLinksSupportP2P)
			},
			wantSeverity:     health.Unknown,
			wantAction:       health.Drain(health.RemediationActionCheckCollection),
			wantMessageParts: []string{"measurement unavailable"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v, err := tt.cat().Evaluate("nvlink_capabilities", tt.measurement())
			if err != nil {
				t.Fatal(err)
			}
			if v.Skipped != tt.wantSkipped || v.SkipReason != tt.wantSkipReason {
				t.Fatalf("skipped=%v reason=%v, want skipped=%v reason=%v", v.Skipped, v.SkipReason, tt.wantSkipped, tt.wantSkipReason)
			}
			if tt.wantSkipped {
				return
			}
			if v.Severity != tt.wantSeverity {
				t.Fatalf("severity = %v, want %v", v.Severity, tt.wantSeverity)
			}
			if !tt.wantAction.IsZero() && !v.RecommendedAction.Equal(tt.wantAction) {
				t.Errorf("RecommendedAction = %v, want %v", v.RecommendedAction, tt.wantAction)
			}
			msg := strings.Join(v.Messages, " ")
			for _, want := range tt.wantMessageParts {
				if !strings.Contains(msg, want) {
					t.Errorf("Messages = %q, want %q interpolated", v.Messages, want)
				}
			}
		})
	}
}

// Each capability has its own rule, so dropping any one capability on the
// GPU must fail Critical with a message naming the GPU and the specific
// capability.
func TestNVLinkCapabilities_CapabilityUnsupported(t *testing.T) {
	cases := []struct {
		name    string
		clear   func(*nvlink.NVLinkMeasurement)
		wantMsg string
	}{
		{"p2p", func(m *nvlink.NVLinkMeasurement) { m.AllLinksSupportP2P = false }, "do not support P2P."},
		{"sysmem_access", func(m *nvlink.NVLinkMeasurement) { m.AllLinksSupportSysmemAccess = false }, "system memory access"},
		{"p2p_atomics", func(m *nvlink.NVLinkMeasurement) { m.AllLinksSupportP2PAtomics = false }, "P2P atomics"},
		{"sysmem_atomics", func(m *nvlink.NVLinkMeasurement) { m.AllLinksSupportSysmemAtomics = false }, "system memory atomics"},
		{"link", func(m *nvlink.NVLinkMeasurement) { m.AllLinksSupportLink = false }, "Link capability"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cat := fabricCatalog()
			m := healthyCapabilities()
			tc.clear(&m)

			v, err := cat.Evaluate("nvlink_capabilities", m)
			if err != nil {
				t.Fatal(err)
			}
			if v.Severity != health.Critical {
				t.Errorf("severity = %v, want CRITICAL (%s unsupported)", v.Severity, tc.name)
			}
			msg := strings.Join(v.Messages, " ")
			if !strings.Contains(msg, "GPU-0") || !strings.Contains(msg, tc.wantMsg) {
				t.Errorf("Messages = %q, want %q and gpu_id interpolated", v.Messages, tc.wantMsg)
			}
			if !v.RecommendedAction.Equal(health.GenericDrain()) {
				t.Errorf("RecommendedAction = %v, want Drain/retest_hardware", v.RecommendedAction)
			}
		})
	}
}

// Each capability's require_<capability> threshold decides whether it is
// graded. Turning one off lets that capability be unsupported without
// failing the check; turning require_sli on grades SLI like the others.
func TestNVLinkCapabilities_RequireOverrides(t *testing.T) {
	cases := []struct {
		name         string
		clear        func(*nvlink.NVLinkMeasurement)
		require      bool
		wantSeverity health.Severity
	}{
		{"p2p", func(m *nvlink.NVLinkMeasurement) { m.AllLinksSupportP2P = false }, false, health.Pass},
		{"sysmem_access", func(m *nvlink.NVLinkMeasurement) { m.AllLinksSupportSysmemAccess = false }, false, health.Pass},
		{"p2p_atomics", func(m *nvlink.NVLinkMeasurement) { m.AllLinksSupportP2PAtomics = false }, false, health.Pass},
		{"sysmem_atomics", func(m *nvlink.NVLinkMeasurement) { m.AllLinksSupportSysmemAtomics = false }, false, health.Pass},
		{"link", func(m *nvlink.NVLinkMeasurement) { m.AllLinksSupportLink = false }, false, health.Pass},
		{"sli", func(m *nvlink.NVLinkMeasurement) { m.AllLinksSupportSLI = false }, true, health.Critical},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cat := fabricCatalog(catalog.WithOverrides(catalog.NewOverrideSet(catalog.Override{
				CheckID:       "nvlink_capabilities",
				ThresholdName: "require_" + tc.name,
				Value:         tc.require,
			})))
			m := healthyCapabilities()
			tc.clear(&m)

			v, err := cat.Evaluate("nvlink_capabilities", m)
			if err != nil {
				t.Fatal(err)
			}
			if v.Severity != tc.wantSeverity {
				t.Errorf("severity = %v, want %v (require_%s=%v, %s unsupported)", v.Severity, tc.wantSeverity, tc.name, tc.require, tc.name)
			}
		})
	}
}

// Evaluate requires WithArchitecture; omitting it is an error, not a
// filter-off pass against the base threshold Value.
func TestNVLinkCapabilities_NoArchitectureErrors(t *testing.T) {
	cat := catalog.New(catalog.WithExecutionContext(health.OperatorInfra))

	_, err := cat.Evaluate("nvlink_capabilities", healthyCapabilities())
	if !errors.Is(err, catalog.ErrArchitectureUnset) {
		t.Fatalf("Evaluate error = %v, want ErrArchitectureUnset", err)
	}
}

// EvaluateAll is the batch path Collect uses; it evaluates an NVLink
// measurement against the NVLink check set only. This check declares a
// cross-category Dependency on the Node-category gpu_count, which once
// panicked on the nil lookup when that id reached the evaluation order.
// It now resolves, and a Node dependency absent from an NVLink-only run is
// simply an inactive edge. This guards both against the full builtin
// catalog.
func TestNVLinkCapabilities_EvaluateAllBatchPath(t *testing.T) {
	cat := catalog.New(
		catalog.WithArchitecture("GB200"),
		catalog.WithExecutionContext(health.OperatorInfra),
	)

	// Healthy across every NVLink check (fabric, bandwidth/count/speed,
	// capabilities) so the only signal under test is that the batch path
	// completes without panicking.
	m := healthyCapabilities()
	m.LinkCount = 18
	m.SpeedMBytesPerSec = 53125

	nv, err := cat.EvaluateAll(m)
	if err != nil {
		t.Fatalf("EvaluateAll: %v", err)
	}
	if nv.OverallSeverity == health.Critical {
		t.Errorf("OverallSeverity = CRITICAL, want non-Critical for a fully healthy NVLink measurement")
	}
}
