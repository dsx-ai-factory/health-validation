// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package xid_test

import (
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/dsx-ai-factory/health-validation/catalog/health"
	"github.com/dsx-ai-factory/health-validation/catalog/xid"
)

// xid154LinkedFaults maps the Xid 154-linked codes #421 names, other than 177,
// to an architecture each applies to.
var xid154LinkedFaults = map[int64]string{175: "GB200", 179: "GB200", 180: "VR"}

// xid154LinkageFixture evaluates code on one GPU, alone and followed by an
// Xid 154 on the same GPU requesting Drain P2P. Neither check defers to the
// other: the code's check keeps its reset, gpu_xid_154 reports the drain, and
// the node takes the code's reset, because stop_p2p_traffic has no node-level
// rank.
func xid154LinkageFixture(code int64, architecture string) func(*testing.T) {
	return func(t *testing.T) {
		const gpu, pci = "GPU-0", "0000:01:00"
		reset := resetAndServiceForTest()
		fault := xid.XidEvent{PCIAddress: pci, XidCode: code, Sequence: 1}
		request := recoveryEvent(pci, "0x0", "None", "0x3", "Drain P2P")
		request.Sequence = 2

		tests := []struct {
			name            string
			events          []xid.XidEvent
			want154Action   health.RecommendedAction
			want154Severity health.Severity
		}{
			{name: "alone", events: []xid.XidEvent{fault}, want154Severity: health.Pass},
			{
				name:            "with Xid 154 requesting Drain P2P",
				events:          []xid.XidEvent{fault, request},
				want154Action:   health.Drain(health.RemediationActionStopP2PTraffic, health.RemediationActionResetGPU, health.RemediationActionServiceRequired),
				want154Severity: health.Critical,
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				m := onGPU(xid.XidMeasurement{Since: "boot", XidCounts: map[int64]int64{}, Events: tt.events, EventCount: int64(len(tt.events))}, gpu, pci)
				for _, ev := range tt.events {
					m.XidCounts[ev.XidCode]++
				}
				nv, err := xidCatalogFor(t, architecture).EvaluateAll(m)
				if err != nil {
					t.Fatalf("EvaluateAll: %v", err)
				}
				checkID := fmt.Sprintf("gpu_xid_%d", code)
				v, ok := checkResult(nv, checkID)
				if !ok {
					t.Fatalf("%s verdict not found", checkID)
				}
				if v.Severity != health.Critical || !v.RecommendedAction.Equal(reset) || !slices.Equal(v.AffectedEntities, []string{gpu}) {
					t.Errorf("%s = %v %v on %v, want CRITICAL %v on [%s]", checkID, v.Severity, v.RecommendedAction, v.AffectedEntities, reset, gpu)
				}
				v154, ok := checkResult(nv, "gpu_xid_154")
				if !ok {
					t.Fatal("gpu_xid_154 verdict not found")
				}
				if v154.Severity != tt.want154Severity || !v154.RecommendedAction.Equal(tt.want154Action) {
					t.Errorf("gpu_xid_154 = %v %v, want %v %v", v154.Severity, v154.RecommendedAction, tt.want154Severity, tt.want154Action)
				}
				if tt.want154Severity > health.Pass && !slices.Equal(v154.AffectedEntities, []string{gpu}) {
					t.Errorf("gpu_xid_154 names %v, want [%s]", v154.AffectedEntities, gpu)
				}
				if !nv.RecommendedAction.Equal(reset) {
					t.Errorf("node RecommendedAction = %v, want %v", nv.RecommendedAction, reset)
				}
			})
		}
	}
}

func TestXid154Linkage(t *testing.T) {
	for _, code := range slices.Sorted(maps.Keys(xid154LinkedFaults)) {
		t.Run(fmt.Sprintf("Xid %d", code), xid154LinkageFixture(code, xid154LinkedFaults[code]))
	}
}
