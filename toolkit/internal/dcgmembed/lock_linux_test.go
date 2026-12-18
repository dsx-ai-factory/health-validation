//go:build linux

// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package dcgmembed

import (
	"fmt"
	"os"
	"testing"
)

func TestLockExcludesSecondHolder(t *testing.T) {
	// A name of its own keeps the test off a live run's lock.
	name := fmt.Sprintf("@health-validation-dcgm-embedded-test-%d", os.Getpid())
	release, err := lockNamed(name)
	if err != nil {
		t.Fatalf("first Lock() error = %v", err)
	}
	if _, secondErr := lockNamed(name); secondErr == nil {
		t.Fatal("second Lock() succeeded while the first is held")
	}
	if err = release(); err != nil {
		t.Fatalf("release() error = %v", err)
	}
	release, err = lockNamed(name)
	if err != nil {
		t.Fatalf("Lock() after release error = %v", err)
	}
	if err = release(); err != nil {
		t.Fatalf("release() error = %v", err)
	}
}
