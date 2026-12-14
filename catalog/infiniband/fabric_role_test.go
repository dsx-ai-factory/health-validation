// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package infiniband_test

import (
	"strings"
	"testing"

	"github.com/dsx-ai-factory/health-validation/catalog/infiniband"
)

func TestClassifyDevice(t *testing.T) {
	for _, tc := range []struct {
		name, boardID, hcaType, reason string
		role                           infiniband.DeviceRole
	}{
		{name: "ConnectX-7 MT", boardID: " MT_123 ", hcaType: "MT4129\n", role: infiniband.RoleEastWest},
		{name: "ConnectX-7 NVD", boardID: "NVD123", hcaType: "MT4129", role: infiniband.RoleEastWest},
		{name: "ConnectX-7 OEM", boardID: "OEM123", hcaType: "MT4129", role: infiniband.RoleExcluded, reason: "north/south"},
		{name: "ConnectX-7 missing PSID", hcaType: "MT4129", role: infiniband.RoleBoardUnknown, reason: "board_id"},
		{name: "ConnectX-8 MT", boardID: "MT_123", hcaType: "MT4131", role: infiniband.RoleEastWest},
		{name: "ConnectX-8 NVD", boardID: "NVD123", hcaType: "MT4131", role: infiniband.RoleEastWest},
		{name: "ConnectX-8 OEM", boardID: "OEM123", hcaType: "MT4131", role: infiniband.RoleExcluded, reason: "north/south"},
		{name: "ConnectX-8 missing PSID", hcaType: "MT4131", role: infiniband.RoleBoardUnknown, reason: "board_id"},
		{name: "ConnectX-9 missing PSID", hcaType: "MT4133", role: infiniband.RoleEastWest},
		{name: "ConnectX-9 OEM", boardID: "OEM123", hcaType: "MT4133", role: infiniband.RoleEastWest},
		{name: "virtual function", hcaType: "MT4126", role: infiniband.RoleVirtualFunction, reason: "virtual function"},
		{name: "unsupported", boardID: "MT_123", hcaType: "MT41692", role: infiniband.RoleExcluded, reason: "MT41692"},
		{name: "missing hca_type", boardID: "NVD123", hcaType: " \n", role: infiniband.RoleExcluded, reason: "hca_type"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			role, reason := infiniband.ClassifyDevice(tc.boardID, tc.hcaType)
			if role != tc.role {
				t.Errorf("role = %d, want %d (reason %q)", role, tc.role, reason)
			}
			if reason == "" || !strings.Contains(reason, tc.reason) {
				t.Errorf("reason = %q, want one containing %q", reason, tc.reason)
			}
		})
	}
}
