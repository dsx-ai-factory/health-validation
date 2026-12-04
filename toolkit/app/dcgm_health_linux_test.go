// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build linux && !android

package app

import (
	"slices"
	"testing"
	"time"

	"github.com/dsx-ai-factory/health-validation/collect/signals/dcgmhealth"
	dcgmsource "github.com/dsx-ai-factory/health-validation/collect/source/dcgm"
)

func TestHostBackendDCGMSensorDeclaresHealthReport(t *testing.T) {
	host := newHostBackend().(*nvmlHost)
	if !slices.Contains(host.dcgm.Signals().IDs(), dcgmhealth.Report.ID()) {
		t.Fatal("host DCGM sensor does not declare the health report signal")
	}
	host.setDCGMHealthWatch(&dcgmsource.HealthWatchOptions{UpdateInterval: 5 * time.Second})
	sensor, cleanup, _, err := host.dcgm.open()
	if err != nil {
		t.Fatalf("open with a valid health interval: %v", err)
	}
	if !slices.Contains(sensor.Signals().IDs(), dcgmhealth.Report.ID()) {
		t.Error("opened sensor does not declare the health report signal")
	}
	if err := cleanup(); err != nil {
		t.Errorf("cleanup: %v", err)
	}
}

func TestHostBackendRejectsInvalidHealthSampling(t *testing.T) {
	host := newHostBackend().(*nvmlHost)
	host.setDCGMHealthWatch(&dcgmsource.HealthWatchOptions{UpdateInterval: 1500 * time.Nanosecond})
	if _, _, _, err := host.dcgm.open(); err == nil {
		t.Error("open accepted a health interval that is not whole microseconds")
	}
}
