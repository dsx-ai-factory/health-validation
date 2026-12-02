// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build linux && !android

package app

import (
	"slices"
	"strings"
	"testing"

	gpusignals "github.com/dsx-ai-factory/health-validation/collect/signals/gpu"
	dcgmsource "github.com/dsx-ai-factory/health-validation/collect/source/dcgm"
)

// The shared NVML sensor offers every NVML signal DCGM does not supply: the
// stock CLI's process and NVLink signals, and others such as ECC that only a
// caller adapter requests.
func TestNVMLGPUSignalsAreNVMLMinusDCGM(t *testing.T) {
	ids := nvmlGPUSignals.IDs()
	for _, id := range slices.Concat(dcgmGPUSignals, dcgmNVLinkSignals).IDs() {
		if slices.Contains(ids, id) {
			t.Errorf("%s is declared by both the DCGM and NVML built-ins", id)
		}
	}
	for _, id := range append(slices.Concat(processGPUSignals, nvmlNVLinkSignals).IDs(), gpusignals.ECCDoubleBitVolatileTotal.ID(), gpusignals.RowRemapPending.ID()) {
		if !slices.Contains(ids, id) {
			t.Errorf("NVML built-in does not declare %s", id)
		}
	}
}

func TestDCGMStandaloneOptionsReadsAddressList(t *testing.T) {
	t.Setenv(envDCGMAddress, "a:1, unix:/run/dcgm.sock")
	options, err := dcgmStandaloneOptions()
	want := []dcgmsource.Endpoint{{Address: "a:1"}, {Address: "/run/dcgm.sock", IsSocket: true}}
	if err != nil || !slices.Equal(options.Endpoints, want) || !options.LiveMetrics {
		t.Fatalf("dcgmStandaloneOptions() = %+v, %v; want endpoints %v and live metrics", options, err, want)
	}
}

func TestDCGMStandaloneOptionsUnsetUsesDefaultAddress(t *testing.T) {
	t.Setenv(envDCGMAddress, "")
	options, err := dcgmStandaloneOptions()
	if err != nil || len(options.Endpoints) != 0 {
		t.Fatalf("dcgmStandaloneOptions() = %+v, %v; want no endpoints", options, err)
	}
}

func TestHostBackendRejectsInvalidDCGMAddress(t *testing.T) {
	t.Setenv(envDCGMAddress, "a:1,,b:1")
	host := newHostBackend().(*nvmlHost)
	if _, _, _, err := host.dcgm.open(); err == nil || !strings.Contains(err.Error(), envDCGMAddress) {
		t.Fatalf("open() error = %v, want one naming %s", err, envDCGMAddress)
	}
}
