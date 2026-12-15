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
	// RoleExcluded means the device is outside the east/west fabric or could not be identified.
	RoleExcluded DeviceRole = iota
	// RoleEastWest is a ConnectX port on the east/west fabric.
	RoleEastWest
	// RoleVirtualFunction is an SR-IOV VF: another view of a physical
	// function's link, not a link of its own.
	RoleVirtualFunction
	// RoleBoardUnknown is a ConnectX-7 or ConnectX-8 with no PSID to say
	// whether it is on the east/west fabric.
	RoleBoardUnknown
)

// ClassifyDevice identifies an HCA by hca_type. Only ConnectX-7 and ConnectX-8
// physical functions use the board PSID to distinguish north/south ports.
func ClassifyDevice(boardID, hcaType string) (DeviceRole, string) {
	// mlx5 reports "MT" followed by the decimal PCI device ID.
	hcaType = strings.TrimSpace(hcaType)
	switch hcaType {
	case "MT4129", "MT4131": // ConnectX-7 and ConnectX-8 physical functions.
		boardID = strings.TrimSpace(boardID)
		if boardID == "" {
			return RoleBoardUnknown, "board_id unknown for hca_type " + hcaType
		}
		if strings.HasPrefix(boardID, "MT_") || strings.HasPrefix(boardID, "NVD") {
			return RoleEastWest, "ConnectX east/west board (PSID " + boardID + ")"
		}
		return RoleExcluded, "north/south ConnectX board (PSID " + boardID + ")"
	case "MT4133":
		return RoleEastWest, "ConnectX-9 physical function (hca_type MT4133)"
	case "MT4126":
		return RoleVirtualFunction, "SR-IOV virtual function (hca_type MT4126)"
	case "":
		return RoleExcluded, "hca_type unknown"
	default:
		return RoleExcluded, fmt.Sprintf("unrecognized hca_type %q", hcaType)
	}
}
