//go:build linux

// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package dcgmembed

import "testing"

func TestLockExcludesSecondHolder(t *testing.T) {
	release, err := Lock()
	if err != nil {
		t.Fatalf("first Lock() error = %v", err)
	}
	if _, secondErr := Lock(); secondErr == nil {
		t.Fatal("second Lock() succeeded while the first is held")
	}
	if err = release(); err != nil {
		t.Fatalf("release() error = %v", err)
	}
	release, err = Lock()
	if err != nil {
		t.Fatalf("Lock() after release error = %v", err)
	}
	if err = release(); err != nil {
		t.Fatalf("release() error = %v", err)
	}
}
