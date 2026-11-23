// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package infiniband_test

import (
	"strings"
	"testing"

	"github.com/dsx-ai-factory/health-validation/catalog/infiniband"
)

// hca_type settles a VF or BlueField before the PSID is consulted, and a
// missing PSID is unknown.
func TestClassifyDevice(t *testing.T) {
	for _, tc := range []struct {
		name, boardID, hcaType, reason string
		role                           infiniband.DeviceRole
	}{
		{name: "NVIDIA ConnectX-7 (MT_)", boardID: "MT_0000000838", hcaType: "MT4129", role: infiniband.RoleEastWest, reason: "MT_0000000838"},
		{name: "GB200 mezzanine (NVD)", boardID: "NVD0000000054", hcaType: "MT4129", role: infiniband.RoleEastWest, reason: "NVD0000000054"},
		{name: "ConnectX-8 (MT_)", boardID: "MT_0000001234", hcaType: "MT4131", role: infiniband.RoleEastWest},
		{name: "OEM-branded ConnectX-7", boardID: "DEL0000000042", hcaType: "MT4129", role: infiniband.RoleNorthSouth, reason: "DEL0000000042"},
		{name: "BlueField-3 with NVIDIA PSID", boardID: "MT_0000000884", hcaType: "MT41692", role: infiniband.RoleBlueField, reason: "BlueField-3"},
		{name: "BlueField-2", boardID: "MT_0000000702", hcaType: "MT41686", role: infiniband.RoleBlueField, reason: "BlueField-2"},
		{name: "virtual function of an NVIDIA board", boardID: "MT_0000001234", hcaType: "MT4126", role: infiniband.RoleVirtualFunction, reason: "virtual function"},
		{name: "no PSID", boardID: "", hcaType: "MT4129", role: infiniband.RoleUnknown, reason: "unknown"},
		{name: "no PSID or hca_type", role: infiniband.RoleUnknown},
		{name: "whitespace trimmed", boardID: " MT_0000000838\n", hcaType: "MT4129\n", role: infiniband.RoleEastWest},
		{name: "lowercase prefix is not NVIDIA's", boardID: "mt_0000000838", hcaType: "MT4129", role: infiniband.RoleNorthSouth},
	} {
		t.Run(tc.name, func(t *testing.T) {
			role, reason := infiniband.ClassifyDevice(tc.boardID, tc.hcaType)
			if role != tc.role {
				t.Errorf("role = %v, want %v (reason %q)", role, tc.role, reason)
			}
			if reason == "" || !strings.Contains(reason, tc.reason) {
				t.Errorf("reason = %q, want one containing %q", reason, tc.reason)
			}
		})
	}
}
