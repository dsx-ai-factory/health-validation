// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"slices"
	"testing"

	"github.com/dsx-ai-factory/health-validation/catalog"
	"github.com/dsx-ai-factory/health-validation/catalog/health"
	"github.com/dsx-ai-factory/health-validation/collect"
	dcgmhealthsignals "github.com/dsx-ai-factory/health-validation/collect/signals/dcgmhealth"
	gpusignals "github.com/dsx-ai-factory/health-validation/collect/signals/gpu"
)

func TestAnnotateDCGMModeTagsDCGMFedChecks(t *testing.T) {
	cat := catalog.New()
	dcgmFed := []string{"gpu_power_limit", "gpu_sensor_throttle", "nvlink_fabric", "dcgm_health_row_remap_failure"}
	notDCGM := []string{"gpu_compute_apps", "nvlink_active", "cpu_count", "gpu_xid_79"}
	verdictFor := func() health.NodeVerdict {
		var verdict health.NodeVerdict
		for _, id := range slices.Concat(dcgmFed, notDCGM) {
			verdict.CheckResults = append(verdict.CheckResults, health.CheckVerdict{CheckID: id, Messages: []string{"existing"}})
		}
		verdict.SkippedChecks = []health.CheckVerdict{{CheckID: "gpu_power_state"}}
		return verdict
	}
	for _, test := range []struct {
		name, mode, refusal, want string
	}{
		{name: "embedded", mode: dcgmModeEmbedded, want: "collected through embedded DCGM: no DCGM hostengine answered"},
		{name: "refused", mode: dcgmModeStandalone, refusal: "embedded DCGM not started: dcgm-exporter is running (pid 13)", want: "embedded DCGM not started: dcgm-exporter is running (pid 13)"},
		{name: "standalone"},
	} {
		t.Run(test.name, func(t *testing.T) {
			verdict := verdictFor()
			annotateDCGMMode(&verdict, cat, test.mode, test.refusal, nil)
			for _, result := range verdict.CheckResults {
				want := []string{"existing"}
				if test.want != "" && slices.Contains(dcgmFed, result.CheckID) {
					want = append(want, test.want)
				}
				if !slices.Equal(result.Messages, want) {
					t.Errorf("%s messages = %q, want %q", result.CheckID, result.Messages, want)
				}
			}
			if len(verdict.SkippedChecks[0].Messages) != 0 {
				t.Errorf("skipped check messages = %q, want none", verdict.SkippedChecks[0].Messages)
			}
		})
	}
}

func TestAnnotateDCGMModeSkipsClaimedSignals(t *testing.T) {
	cat := catalog.New()
	var verdict health.NodeVerdict
	for _, id := range []string{"gpu_power_limit", "gpu_sensor_throttle", "nvlink_fabric", "dcgm_health_row_remap_failure"} {
		verdict.CheckResults = append(verdict.CheckResults, health.CheckVerdict{CheckID: id})
	}
	claims := slices.Concat(dcgmhealthsignals.All(), dcgmNVLinkSignals, collect.Signals{
		gpusignals.PowerLimitRequested, gpusignals.PowerLimitEnforced,
	}).IDs()
	annotateDCGMMode(&verdict, cat, dcgmModeEmbedded, "", []collectSource{{claims: claims}})
	for _, result := range verdict.CheckResults {
		want := 0
		if result.CheckID == "gpu_sensor_throttle" {
			want = 1
		}
		if len(result.Messages) != want {
			t.Errorf("%s messages = %q, want %d", result.CheckID, result.Messages, want)
		}
	}
}

func TestAnnotateDCGMModeKeepsOneCollectionFailureMessage(t *testing.T) {
	verdict := health.NodeVerdict{CheckResults: []health.CheckVerdict{{
		CheckID:  "gpu_power_limit",
		Messages: []string{"measurement unavailable: DCGM hostengine did not answer"},
	}}}
	refusal := "embedded DCGM not started: nvidia-dcgm.service is enabled"
	annotateDCGMMode(&verdict, catalog.New(), dcgmModeStandalone, refusal, nil)
	want := []string{"measurement unavailable: DCGM hostengine did not answer; " + refusal}
	if got := verdict.CheckResults[0].Messages; !slices.Equal(got, want) {
		t.Fatalf("messages = %q, want %q", got, want)
	}
}
