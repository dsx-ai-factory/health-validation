// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package collectadapters

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/dsx-ai-factory/health-validation/catalog/health"
	"github.com/dsx-ai-factory/health-validation/catalog/infiniband"
	"github.com/dsx-ai-factory/health-validation/collect"
	"github.com/dsx-ai-factory/health-validation/collect/observation"
	ibsignals "github.com/dsx-ai-factory/health-validation/collect/signals/infiniband"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// deviceIdentityObservations reports one HCA's board ID and hca_type.
func deviceIdentityObservations(device, boardID, hcaType string) []*observation.Observation {
	return []*observation.Observation{
		deviceObservation(ibsignals.BoardID, device, stringValue(boardID)),
		deviceObservation(ibsignals.HCAType, device, stringValue(hcaType)),
	}
}

func deviceObservation(s collect.Signal, device string, value *observation.Value) *observation.Observation {
	o := &observation.Observation{
		SignalId:   s.ID(),
		Source:     "infiniband.sysfs",
		Target:     observation.InfiniBandDeviceTarget(device),
		ObservedAt: timestamppb.Now(),
		Unit:       s.Unit(),
	}
	if value != nil {
		o.Outcome = &observation.Observation_Value{Value: value}
	} else {
		o.Outcome = &observation.Observation_CollectionError{CollectionError: &observation.CollectionError{Category: observation.CollectionErrorCategoryPermissionDenied, Operation: device + "/board_id"}}
	}
	return o
}

// downPortObservations is portObservations for a port that never trained.
func downPortObservations(device string, port uint32, linkLayer string, rate float64) []*observation.Observation {
	return []*observation.Observation{
		portObservation(ibsignals.StateName, device, port, stringValue("DOWN")),
		portObservation(ibsignals.PhysicalStateName, device, port, stringValue("Disabled")),
		portObservation(ibsignals.RateGbps, device, port, doubleValue(rate)),
		portObservation(ibsignals.LinkLayer, device, port, stringValue(linkLayer)),
	}
}

func fourGPUs() (int64, error) { return 4, nil }

// A GB200 tray: four NVIDIA-branded rails, an OEM north/south NIC with one
// port down, and a VF of a rail. Only the rails are east/west.
func TestFabricClassifiesByIdentity(t *testing.T) {
	var obs []*observation.Observation
	for _, rail := range []string{"mlx5_0", "mlx5_1", "mlx5_3", "mlx5_4"} {
		obs = slices.Concat(obs, deviceIdentityObservations(rail, "NVD0000000054", "MT4129"), portObservations(rail, 1, "InfiniBand", 400))
	}
	obs = slices.Concat(obs,
		deviceIdentityObservations("mlx5_2", "DEL0000000042", "MT4129"), portObservations("mlx5_2", 1, "Ethernet", 200),
		deviceIdentityObservations("mlx5_5", "DEL0000000042", "MT4129"), downPortObservations("mlx5_5", 1, "Ethernet", 200),
		deviceIdentityObservations("mlx5_6", "NVD0000000054", "MT4126"), portObservations("mlx5_6", 1, "InfiniBand", 400),
	)
	fabric := oneOf[infiniband.FabricMeasurement](t, InfiniBand(fourGPUs).Build(obs))
	if len(fabric.Errors()) != 0 {
		t.Fatalf("errors = %v", fabric.Errors())
	}
	want := []string{"mlx5_0/1", "mlx5_1/1", "mlx5_3/1", "mlx5_4/1"}
	if !slices.Equal(fabric.Ports, want) || !slices.Equal(fabric.ActivePorts, want) || len(fabric.DownPorts) != 0 {
		t.Errorf("ports=%v active=%v down=%v, want the four rails up", fabric.Ports, fabric.ActivePorts, fabric.DownPorts)
	}
	if fabric.ActiveGbps != 1600 || fabric.GPUCount != 4 || fabric.ActiveGbpsPerGPU != 400 {
		t.Errorf("bandwidth = %v Gb/s, %v per GPU over %d, want 1600, 400 over 4", fabric.ActiveGbps, fabric.ActiveGbpsPerGPU, fabric.GPUCount)
	}
	if !slices.Equal(fabric.LinkLayers, []string{"InfiniBand"}) || fabric.PortBoardIDs["mlx5_0/1"] != "NVD0000000054" {
		t.Errorf("link layers %v, board IDs %v", fabric.LinkLayers, fabric.PortBoardIDs)
	}
	for device, reason := range map[string]string{"mlx5_2": "OEM", "mlx5_5": "OEM", "mlx5_6": "virtual function"} {
		if !strings.Contains(fabric.ExcludedDevices[device], reason) {
			t.Errorf("excluded[%s] = %q, want a reason mentioning %q", device, fabric.ExcludedDevices[device], reason)
		}
	}
	if len(fabric.ExcludedDevices) != 3 {
		t.Errorf("excluded = %v, want exactly the three non-rail devices", fabric.ExcludedDevices)
	}
}

// A down rail is listed and contributes nothing; a BlueField is left out
// whatever its PSID; link layers are collected across the set.
func TestFabricDownRailAndBlueField(t *testing.T) {
	obs := slices.Concat(
		deviceIdentityObservations("mlx5_0", "MT_0000000838", "MT4129"), portObservations("mlx5_0", 1, "Ethernet", 400),
		deviceIdentityObservations("mlx5_1", "MT_0000000838", "MT4129"), downPortObservations("mlx5_1", 1, "Ethernet", 400),
		deviceIdentityObservations("mlx5_2", "MT_0000000838", "MT4129"), portObservations("mlx5_2", 1, "InfiniBand", 400),
		deviceIdentityObservations("mlx5_8", "MT_0000000884", "MT41692"), portObservations("mlx5_8", 1, "Ethernet", 200),
	)
	fabric := oneOf[infiniband.FabricMeasurement](t, InfiniBand(fourGPUs).Build(obs))
	if len(fabric.Errors()) != 0 {
		t.Fatalf("errors = %v", fabric.Errors())
	}
	if !slices.Equal(fabric.DownPorts, []string{"mlx5_1/1"}) || !slices.Equal(fabric.ActivePorts, []string{"mlx5_0/1", "mlx5_2/1"}) || fabric.ActiveGbps != 800 || fabric.ActiveGbpsPerGPU != 200 {
		t.Errorf("down=%v active=%v gbps=%v per GPU=%v", fabric.DownPorts, fabric.ActivePorts, fabric.ActiveGbps, fabric.ActiveGbpsPerGPU)
	}
	if !slices.Equal(fabric.LinkLayers, []string{"Ethernet", "InfiniBand"}) || fabric.PortStates["mlx5_1/1"] != "DOWN" {
		t.Errorf("link layers %v, states %v", fabric.LinkLayers, fabric.PortStates)
	}
	if !strings.Contains(fabric.ExcludedDevices["mlx5_8"], "BlueField-3") {
		t.Errorf("excluded = %v, want the BlueField out", fabric.ExcludedDevices)
	}
}

// Each unreadable input fails the signals it would have decided, and only
// those.
func TestFabricFailsWhatItCouldNotRead(t *testing.T) {
	rail := slices.Concat(deviceIdentityObservations("mlx5_0", "MT_0000000838", "MT4129"), portObservations("mlx5_0", 1, "InfiniBand", 400))
	identity := slices.DeleteFunc(infiniband.FabricMeasurementSignals(), func(s string) bool { return s == infiniband.SignalFabricGPUCount })
	for _, tc := range []struct {
		name     string
		message  string
		gpuCount GPUCounter
		obs      []*observation.Observation
		failed   []string
		ports    []string
	}{
		{
			name: "board ID unreadable",
			obs: slices.Concat(rail,
				[]*observation.Observation{deviceObservation(ibsignals.BoardID, "mlx5_1", nil), deviceObservation(ibsignals.HCAType, "mlx5_1", stringValue("MT4129"))},
				portObservations("mlx5_1", 1, "InfiniBand", 400)),
			gpuCount: fourGPUs, failed: identity, ports: []string{"mlx5_0/1"}, message: "mlx5_1 cannot be classified",
		},
		{
			name:     "identity not collected",
			obs:      slices.Concat(rail, portObservations("mlx5_1", 1, "InfiniBand", 400)),
			gpuCount: fourGPUs, failed: identity, ports: []string{"mlx5_0/1"}, message: "not collected",
		},
		{
			name:     "east/west device without ports",
			obs:      slices.Concat(rail, deviceIdentityObservations("mlx5_1", "MT_0000000838", "MT4129")),
			gpuCount: fourGPUs, failed: identity, ports: []string{"mlx5_0/1"}, message: "no port was observed",
		},
		{
			name: "port state unreadable",
			obs: slices.Concat(rail, deviceIdentityObservations("mlx5_1", "MT_0000000838", "MT4129"),
				[]*observation.Observation{
					failedPort(ibsignals.StateName, "mlx5_1", 1),
					portObservation(ibsignals.PhysicalStateName, "mlx5_1", 1, stringValue("LinkUp")),
					portObservation(ibsignals.RateGbps, "mlx5_1", 1, doubleValue(400)),
					portObservation(ibsignals.LinkLayer, "mlx5_1", 1, stringValue("InfiniBand")),
				}),
			gpuCount: fourGPUs, ports: []string{"mlx5_0/1", "mlx5_1/1"},
			failed:  []string{infiniband.SignalFabricActivePorts, infiniband.SignalFabricDownPorts, infiniband.SignalFabricActiveGbps, infiniband.SignalFabricActiveGbpsPerGPU},
			message: "port mlx5_1/1: ib_state",
		},
		{
			name: "port rate unreadable",
			obs: slices.Concat(rail, deviceIdentityObservations("mlx5_1", "MT_0000000838", "MT4129"),
				[]*observation.Observation{
					portObservation(ibsignals.StateName, "mlx5_1", 1, stringValue("ACTIVE")),
					portObservation(ibsignals.PhysicalStateName, "mlx5_1", 1, stringValue("LinkUp")),
					failedPort(ibsignals.RateGbps, "mlx5_1", 1),
					portObservation(ibsignals.LinkLayer, "mlx5_1", 1, stringValue("InfiniBand")),
				}),
			gpuCount: fourGPUs, ports: []string{"mlx5_0/1", "mlx5_1/1"},
			failed:  []string{infiniband.SignalFabricPortRatesGbps, infiniband.SignalFabricActiveGbps, infiniband.SignalFabricActiveGbpsPerGPU},
			message: "port mlx5_1/1: ib_rate_gbps",
		},
		{
			name:     "unknown link layer",
			obs:      slices.Concat(rail, deviceIdentityObservations("mlx5_1", "MT_0000000838", "MT4129"), portObservations("mlx5_1", 1, "Unknown", 400)),
			gpuCount: fourGPUs, ports: []string{"mlx5_0/1", "mlx5_1/1"},
			failed:  []string{infiniband.SignalFabricPortLinkLayers, infiniband.SignalFabricLinkLayers},
			message: `link layer "Unknown"`,
		},
		{
			name:     "BlueField only",
			obs:      slices.Concat(deviceIdentityObservations("mlx5_0", "MT_0000000884", "MT41692"), portObservations("mlx5_0", 1, "Ethernet", 400)),
			gpuCount: fourGPUs, failed: identity, ports: []string{}, message: "BlueField",
		},
		{
			name: "GPU count unavailable",
			obs:  rail, gpuCount: func() (int64, error) { return 0, errors.New("inventory failed") },
			failed:  []string{infiniband.SignalFabricGPUCount, infiniband.SignalFabricActiveGbpsPerGPU},
			ports:   []string{"mlx5_0/1"},
			message: "inventory failed",
		},
		{
			name: "no GPU count source",
			obs:  rail, gpuCount: nil,
			failed: []string{infiniband.SignalFabricGPUCount, infiniband.SignalFabricActiveGbpsPerGPU},
			ports:  []string{"mlx5_0/1"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fabric := oneOf[infiniband.FabricMeasurement](t, InfiniBand(tc.gpuCount).Build(tc.obs))
			got := failed(fabric)
			slices.Sort(got)
			want := slices.Clone(tc.failed)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Errorf("failed signals = %v, want %v", got, want)
			}
			if !slices.Equal(fabric.Ports, tc.ports) {
				t.Errorf("ports = %v, want %v", fabric.Ports, tc.ports)
			}
			if tc.message != "" && !strings.Contains(errorText(fabric), tc.message) {
				t.Errorf("errors %q, want one mentioning %q", errorText(fabric), tc.message)
			}
		})
	}
}

// A source that read no port at all leaves the whole set unknown, and so
// does a domain-wide failure.
func TestFabricWholeSourceFailure(t *testing.T) {
	fabric := oneOf[infiniband.FabricMeasurement](t, InfiniBand(fourGPUs).Build([]*observation.Observation{sourceFailure()}))
	if got := failed(fabric); len(got) != len(infiniband.FabricMeasurementSignals()) {
		t.Errorf("failed = %v, want every fabric signal", got)
	}
	fabric = oneOf[infiniband.FabricMeasurement](t, InfiniBand(fourGPUs).Errored(errors.New("cycle timed out")))
	if got := failed(fabric); len(got) != len(infiniband.FabricMeasurementSignals()) || !strings.Contains(errorText(fabric), "cycle timed out") {
		t.Errorf("failed = %v (%s), want every fabric signal with the cause", got, errorText(fabric))
	}
}

func failedPort(s collect.Signal, device string, port uint32) *observation.Observation {
	o := portObservation(s, device, port, nil)
	o.Outcome = &observation.Observation_CollectionError{CollectionError: &observation.CollectionError{Category: observation.CollectionErrorCategoryPermissionDenied}}
	return o
}

func errorText(m health.Measurement) string {
	var out []string
	for _, e := range m.Errors() {
		out = append(out, e.Err().Error())
	}
	return strings.Join(out, "; ")
}
