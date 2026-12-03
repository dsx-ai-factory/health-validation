// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package dcgmhealth

// CodeInfo is the part of a code the external tests read.
type CodeInfo struct {
	Name   string
	System System
	Number int64
}

// CodeTable lists the codes that have a check.
func CodeTable() []CodeInfo {
	out := make([]CodeInfo, len(codes))
	for i, c := range codes {
		out[i] = CodeInfo{Name: c.name, System: c.system, Number: c.number}
	}
	return out
}

// XidCode reports whether the Xid checks already report number.
func XidCode(number int64) bool { return xidCodes[number] }
