// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package gpu_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/dsx-ai-factory/health-validation/catalog"
	"github.com/dsx-ai-factory/health-validation/catalog/gpu"
	"github.com/dsx-ai-factory/health-validation/catalog/health"
)

// pcieLink builds a GPUMeasurement with the given negotiated and maximum
// PCIe link generation and width.
func pcieLink(generation, generationMax, width, widthMax int64) gpu.GPUMeasurement {
	return gpu.GPUMeasurement{
		GPUID:                 "GPU-0",
		PCIeLinkGeneration:    generation,
		PCIeLinkGenerationMax: generationMax,
		PCIeLinkWidth:         width,
		PCIeLinkWidthMax:      widthMax,
	}
}

// The Gen1 and Gen5 rows are the links measured on an HGX B300 whose GPUs
// support Gen6 x16.
func TestGPUPCIeLink_Scenarios(t *testing.T) {
	tests := []struct {
		name             string
		wantMessageParts []string
		measurement      gpu.GPUMeasurement
		deficit          int64
		wantSeverity     health.Severity
	}{
		{name: "link at maximum", measurement: pcieLink(6, 6, 16, 16), wantSeverity: health.Pass},
		{
			name: "generation one below maximum", measurement: pcieLink(5, 6, 16, 16),
			wantSeverity: health.Critical, wantMessageParts: []string{"GPU-0", "Gen5", "Gen6"},
		},
		{
			name: "generation at Gen1", measurement: pcieLink(1, 6, 16, 16),
			wantSeverity: health.Critical, wantMessageParts: []string{"Gen1", "Gen6"},
		},
		{name: "deficit within the allowed one generation", measurement: pcieLink(5, 6, 16, 16), deficit: 1, wantSeverity: health.Pass},
		{
			name: "deficit beyond the allowed one generation", measurement: pcieLink(1, 6, 16, 16), deficit: 1,
			wantSeverity: health.Critical, wantMessageParts: []string{"Gen1", "allowed deficit 1"},
		},
		{
			name: "narrower link", measurement: pcieLink(6, 6, 8, 16),
			wantSeverity: health.Critical, wantMessageParts: []string{"x8", "x16"},
		},
		{
			name: "narrower link is not excused by the generation deficit", measurement: pcieLink(6, 6, 8, 16), deficit: 5,
			wantSeverity: health.Critical, wantMessageParts: []string{"x8", "x16"},
		},
		{
			name: "device reports no link", measurement: pcieLink(0, 0, 0, 0),
			wantSeverity: health.Info, wantMessageParts: []string{"reports no PCIe link"},
		},
		{
			name: "device reports no negotiated generation", measurement: pcieLink(0, 6, 16, 16),
			wantSeverity: health.Info, wantMessageParts: []string{"reports no PCIe link"},
		},
		// A partial reading is not judged: neither half alone drains the node.
		{
			name: "downgraded generation without a width", measurement: pcieLink(1, 6, 0, 16),
			wantSeverity: health.Info, wantMessageParts: []string{"reports no PCIe link"},
		},
		{
			name: "narrower link without a generation", measurement: pcieLink(0, 6, 8, 16),
			wantSeverity: health.Info, wantMessageParts: []string{"reports no PCIe link"},
		},
		{
			name: "narrower link without a maximum generation", measurement: pcieLink(6, 0, 8, 16),
			wantSeverity: health.Info, wantMessageParts: []string{"reports no PCIe link"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cat := catalog.New(
				catalog.WithArchitecture("B300"),
				catalog.WithExecutionContext(health.TenantGuest),
				catalog.WithExperimentalChecks("gpu_pcie_link"),
				catalog.WithOverrides(catalog.NewOverrideSet(catalog.Override{
					CheckID:       "gpu_pcie_link",
					ThresholdName: "max_pcie_generation_deficit",
					Value:         tc.deficit,
				})),
			)
			v, err := cat.Evaluate("gpu_pcie_link", tc.measurement)
			if err != nil {
				t.Fatalf("Evaluate: %v", err)
			}
			if v.Severity != tc.wantSeverity {
				t.Errorf("Severity = %v, want %v (messages %q)", v.Severity, tc.wantSeverity, v.Messages)
			}
			joined := strings.Join(v.Messages, "\n")
			for _, part := range tc.wantMessageParts {
				if !strings.Contains(joined, part) {
					t.Errorf("messages %q do not contain %q", joined, part)
				}
			}
		})
	}
}

// A GPU whose link could not be read fails as a collection failure instead
// of being judged on zero values.
func TestGPUPCIeLink_CollectionFailure(t *testing.T) {
	cat := catalog.New(
		catalog.WithArchitecture("B300"),
		catalog.WithExecutionContext(health.OperatorInfra),
		catalog.WithExperimentalChecks("gpu_pcie_link"),
	)
	m := gpu.GPUMeasurement{GPUID: "GPU-0"}
	m.AddError(errors.New("dcgm PCIe link query failed"), gpu.SignalPCIeLinkGeneration, gpu.SignalPCIeLinkWidth)
	v, err := cat.Evaluate("gpu_pcie_link", m)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if v.Severity != health.Unknown {
		t.Errorf("Severity = %v, want UNKNOWN", v.Severity)
	}
}

// The check is experimental: without the opt-in it is skipped, even on a
// link that would fail.
func TestGPUPCIeLink_OffUnlessEnabled(t *testing.T) {
	cat := catalog.New(catalog.WithArchitecture("B300"), catalog.WithExecutionContext(health.TenantGuest))
	v, err := cat.Evaluate("gpu_pcie_link", pcieLink(1, 6, 16, 16))
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if !v.Skipped || v.SkipReason != health.CheckDisabled {
		t.Errorf("Skipped = %v, SkipReason = %v, want skipped with CHECK_DISABLED", v.Skipped, v.SkipReason)
	}
}

// Only the failing results recommend a drain; a device with no link to judge
// recommends nothing.
func TestGPUPCIeLink_RecommendedActions(t *testing.T) {
	cat := catalog.New(
		catalog.WithArchitecture("B300"),
		catalog.WithExecutionContext(health.TenantGuest),
		catalog.WithExperimentalChecks("gpu_pcie_link"),
	)
	for _, tc := range []struct {
		name        string
		want        health.RecommendedAction
		measurement gpu.GPUMeasurement
	}{
		{name: "downgraded generation", measurement: pcieLink(1, 6, 16, 16), want: health.GenericDrain()},
		{name: "narrower link", measurement: pcieLink(6, 6, 8, 16), want: health.GenericDrain()},
		{name: "no link reported", measurement: pcieLink(0, 0, 0, 0), want: health.NoAction},
		{name: "downgraded generation without a width", measurement: pcieLink(1, 6, 0, 16), want: health.NoAction},
		{name: "narrower link without a generation", measurement: pcieLink(0, 6, 8, 16), want: health.NoAction},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, err := cat.Evaluate("gpu_pcie_link", tc.measurement)
			if err != nil {
				t.Fatalf("Evaluate: %v", err)
			}
			if !v.RecommendedAction.Equal(tc.want) {
				t.Errorf("RecommendedAction = %+v, want %+v", v.RecommendedAction, tc.want)
			}
		})
	}
}
