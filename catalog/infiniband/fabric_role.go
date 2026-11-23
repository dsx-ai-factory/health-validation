// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package infiniband

import (
	"fmt"
	"strings"
)

// DeviceRole is where an NVIDIA RDMA device sits in the node's network.
type DeviceRole int

const (
	// RoleUnknown means the device's identity could not be read.
	RoleUnknown DeviceRole = iota
	// RoleEastWest is a ConnectX port on the compute fabric.
	RoleEastWest
	// RoleNorthSouth is a front-end, storage, or management NIC.
	RoleNorthSouth
	// RoleBlueField is a BlueField DPU, used only north/south in the
	// reference architectures, whatever its PSID.
	RoleBlueField
	// RoleVirtualFunction is an SR-IOV VF: another view of a physical
	// function's link, not a link of its own.
	RoleVirtualFunction
)

var deviceRoleNames = map[DeviceRole]string{
	RoleUnknown:         "unknown",
	RoleEastWest:        "east/west",
	RoleNorthSouth:      "north/south",
	RoleBlueField:       "BlueField",
	RoleVirtualFunction: "virtual function",
}

func (r DeviceRole) String() string {
	if name, ok := deviceRoleNames[r]; ok {
		return name
	}
	return fmt.Sprintf("DeviceRole(%d)", int(r))
}

// EastWestPSIDPrefixes are the board ID (PSID) vendor codes of
// NVIDIA-branded ConnectX boards. The reference architectures build the
// compute fabric from these and attach north/south through OEM-branded or
// BlueField boards.
var EastWestPSIDPrefixes = []string{"MT_", "NVD"}

// hcaTypesByRole are the hca_type values that place a device regardless of
// PSID. mlx5 writes hca_type as "MT" plus the decimal PCI device ID.
var hcaTypesByRole = map[string]struct {
	reason string
	role   DeviceRole
}{
	// 0x101e, the mlx5 virtual-function device ID shared by every generation.
	"MT4126": {"SR-IOV virtual function (hca_type MT4126)", RoleVirtualFunction},
	// 0xa2d6 and 0xa2dc, BlueField-2 and BlueField-3 in NIC or DPU mode.
	"MT41686": {"BlueField-2 (hca_type MT41686)", RoleBlueField},
	"MT41692": {"BlueField-3 (hca_type MT41692)", RoleBlueField},
	// FIXME: Slava: a BlueField-4 used north/south on Vera Rubin presents a
	// ConnectX-9 identity; add its device ID (or a PSID rule) once known.
}

// ClassifyDevice places one NVIDIA RDMA device from its sysfs identity:
// hca_type first (virtual function or BlueField), then the PSID prefix
// (NVIDIA-branded east/west, OEM-branded north/south). The reason is a
// short phrase for the verdict. A device that neither settles is
// RoleUnknown, so the caller reports it instead of dropping or counting it.
func ClassifyDevice(boardID, hcaType string) (DeviceRole, string) {
	if entry, ok := hcaTypesByRole[strings.TrimSpace(hcaType)]; ok {
		return entry.role, entry.reason
	}
	boardID = strings.TrimSpace(boardID)
	if boardID == "" {
		return RoleUnknown, "board ID unknown"
	}
	for _, prefix := range EastWestPSIDPrefixes {
		if strings.HasPrefix(boardID, prefix) {
			return RoleEastWest, fmt.Sprintf("NVIDIA-branded ConnectX (PSID %s)", boardID)
		}
	}
	return RoleNorthSouth, fmt.Sprintf("OEM-branded board (PSID %s)", boardID)
}
