//go:build !linux

// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package dcgmembed

// Lock is a no-op off linux, where the CLI has no DCGM backend.
func Lock() (release func() error, err error) {
	return func() error { return nil }, nil
}
