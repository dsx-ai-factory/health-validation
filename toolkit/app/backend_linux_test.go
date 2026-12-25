// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build linux && !android

package app

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dsx-ai-factory/health-validation/catalog/health"
	"github.com/dsx-ai-factory/health-validation/collect"
	dcgmsensor "github.com/dsx-ai-factory/health-validation/collect/sensors/dcgm"
	gpusignals "github.com/dsx-ai-factory/health-validation/collect/signals/gpu"
	dcgmsource "github.com/dsx-ai-factory/health-validation/collect/source/dcgm"
	"github.com/dsx-ai-factory/health-validation/toolkit/observations"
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
	if _, err := host.dcgm.open(context.Background(), nil); err == nil || !strings.Contains(err.Error(), envDCGMAddress) {
		t.Fatalf("open() error = %v, want one naming %s", err, envDCGMAddress)
	}
}

// Each DCGM metric has exactly one built-in producer, and the metrics only DCGM
// reads come from the DCGM sensor.
func TestHostSensorsDeclareDCGMMetrics(t *testing.T) {
	owners := make(map[string]string)
	for _, sensor := range newHostBackend().gpuSensors() {
		for _, id := range sensor.Signals().IDs() {
			if previous := owners[id]; previous != "" {
				t.Fatalf("%s declared by both %s and %s", id, previous, sensor.ID())
			}
			owners[id] = sensor.ID()
		}
	}
	for _, id := range dcgmsensor.MetricSignals().IDs() {
		if owners[id] == "" {
			t.Errorf("no built-in producer for %s", id)
		}
	}
	for _, id := range []string{gpusignals.PCIeReplayCount.ID(), gpusignals.NVLinkEffectiveErrorCount.ID()} {
		if owners[id] != dcgmsensor.ID {
			t.Errorf("%s producer = %q, want %q", id, owners[id], dcgmsensor.ID)
		}
	}
}

type dcgmCounterMeasurement struct {
	GPUID string `json:"gpu_id"`
	observations.Entity
	PCIeReplays  int64 `json:"pcie_replays"`
	NVLinkErrors int64 `json:"nvlink_errors"`
}

func (dcgmCounterMeasurement) Category() health.Category { return health.GPU }
func (m dcgmCounterMeasurement) EntityID() string        { return m.GPUID }

// A caller adapter reads DCGM-only counters from the built-in DCGM sensor
// without registering a sensor of its own.
func TestGPUAdapterReadsDCGMOnlySignalsFromBuiltinDCGM(t *testing.T) {
	host := newHostBackend().(*nvmlHost)
	dcgm := &recordingSensor{id: dcgmsensor.ID, signals: host.dcgm.signals}
	host.dcgm.open = func(context.Context, *collect.Cycle) (dcgmSession, error) {
		return dcgmSession{dcgmOpened: dcgmOpened{sensor: dcgm, close: func() error { return nil }, closed: func() bool { return false }}, mode: dcgmModeStandalone}, nil
	}
	ids := []string{gpusignals.PCIeReplayCount.ID(), gpusignals.NVLinkEffectiveErrorCount.ID()}
	adapter, err := GPUAdapter[dcgmCounterMeasurement]("dcgm-counters", map[string]string{
		ids[0]: "pcie_replays",
		ids[1]: "nvlink_errors",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New().WithCollectAdapters(adapter).collectSensors(time.Second, host.gpuSensors(), nil, nil); err != nil {
		t.Fatalf("registration: %v", err)
	}
	if len(dcgm.selected) != 1 {
		t.Fatalf("DCGM sensor measured %d times, want once: %v", len(dcgm.selected), dcgm.selected)
	}
	requested := slices.Sorted(slices.Values(dcgm.selected[0]))
	slices.Sort(ids)
	if !slices.Equal(requested, ids) {
		t.Fatalf("DCGM sensor was asked for %v, want %v", requested, ids)
	}
}
