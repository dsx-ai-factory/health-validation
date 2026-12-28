// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package collectadapters

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/dsx-ai-factory/health-validation/catalog/infiniband"
	"github.com/dsx-ai-factory/health-validation/collect"
	"github.com/dsx-ai-factory/health-validation/collect/observation"
	ibsignals "github.com/dsx-ai-factory/health-validation/collect/signals/infiniband"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// deviceIdentityObservations reports one HCA and the physical port selected by the sensor.
func deviceIdentityObservations(device, boardID, hcaType, pciAddress string) []*observation.Observation {
	return []*observation.Observation{
		deviceObservation(ibsignals.BoardID, device, stringValue(boardID)),
		deviceObservation(ibsignals.HCAType, device, stringValue(hcaType)),
		portObservation(ibsignals.PhysicalPort, device, 1, stringValue(pciAddress)),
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
		o.Outcome = &observation.Observation_CollectionError{CollectionError: &observation.CollectionError{Category: observation.CollectionErrorCategoryPermissionDenied, Operation: "read"}}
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

// Each HCA reports its own observations. Two names for the same physical
// port contribute one rate, even when the reports arrive in reverse order.
func TestFabricDeduplicatesPhysicalPorts(t *testing.T) {
	const bdf = "0001:af:00.1"
	const aliasBDF = "00000001:AF:00.1"
	obs := slices.Concat(
		deviceIdentityObservations("rdma0", "MT_123", "MT4129", aliasBDF), portObservations("rdma0", 1, "InfiniBand", 400),
		[]*observation.Observation{portObservation(ibsignals.PhysicalPort, "rdma0", 2, stringValue(aliasBDF))}, portObservations("rdma0", 2, "InfiniBand", 200),
		deviceIdentityObservations("mlx5_0", "MT_123", "MT4129", bdf), portObservations("mlx5_0", 1, "InfiniBand", 400),
		deviceIdentityObservations("mlx5_1", "MT_123", "MT4129", "0002:af:00.1"), portObservations("mlx5_1", 1, "InfiniBand", 100),
	)
	fabric := oneOf[infiniband.FabricMeasurement](t, InfiniBand(fourGPUs).Build(obs))
	want := []string{"mlx5_0/1", "mlx5_1/1", "rdma0/2"}
	if len(fabric.Errors()) != 0 || !slices.Equal(fabric.ActivePorts, want) || fabric.ActiveGbps != 700 || fabric.ActiveGbpsPerGPU != 175 {
		t.Fatalf("ports=%v bandwidth=%v Gb/s (%v per GPU) errors=%v, want %v and 700 Gb/s (175 per GPU)", fabric.ActivePorts, fabric.ActiveGbps, fabric.ActiveGbpsPerGPU, fabric.Errors(), want)
	}
}

// A port named in the exclusion list is left out of the fabric whether it is
// up, down, or on another link layer.
func TestFabricExcludesListedPorts(t *testing.T) {
	obs := slices.Concat(
		deviceIdentityObservations("mlx5_0", "MT_0000000838", "MT4129", "0000:17:00.0"), portObservations("mlx5_0", 1, "InfiniBand", 400),
		deviceIdentityObservations("mlx5_1", "MT_0000000838", "MT4129", "0000:17:00.1"), downPortObservations("mlx5_1", 1, "InfiniBand", 400),
		deviceIdentityObservations("mlx5_2", "DEL0000000042", "MT4133", "0000:01:02.0"), portObservations("mlx5_2", 1, "Ethernet", 200),
		// An excluded device's unreadable PSID does not fail the fabric.
		[]*observation.Observation{deviceObservation(ibsignals.BoardID, "mlx5_9", nil), deviceObservation(ibsignals.HCAType, "mlx5_9", stringValue("MT4129"))},
	)
	measurements := InfiniBand(fourGPUs, "mlx5_1/1", "mlx5_2", "mlx5_9").Build(obs)
	if port := oneOf[infiniband.PortMeasurement](t, measurements); port.Device != "mlx5_0" {
		t.Errorf("port measurement for %s, want only mlx5_0", port.EntityID())
	}
	fabric := oneOf[infiniband.FabricMeasurement](t, measurements)
	if len(fabric.Errors()) != 0 {
		t.Fatalf("errors = %v", fabric.Errors())
	}
	if !slices.Equal(fabric.Ports, []string{"mlx5_0/1"}) || len(fabric.DownPorts) != 0 || !slices.Equal(fabric.LinkLayers, []string{"InfiniBand"}) || !slices.Equal(fabric.HCATypes, []string{"MT4129"}) || fabric.ActiveGbps != 400 {
		t.Errorf("ports=%v down=%v link layers=%v HCA types=%v bandwidth=%v, want only the active MT4129 mlx5_0/1 at 400 Gb/s", fabric.Ports, fabric.DownPorts, fabric.LinkLayers, fabric.HCATypes, fabric.ActiveGbps)
	}
	for _, port := range []string{"mlx5_1/1", "mlx5_2/1"} {
		if fabric.ExcludedDevices[port] == "" {
			t.Errorf("excluded devices = %v, want %s listed with its reason", fabric.ExcludedDevices, port)
		}
	}
}

// A physical port is excluded by the label of any RDMA name that exposes it,
// not only the one the fabric reports it under.
func TestFabricExcludesPortByAlias(t *testing.T) {
	const bdf = "0001:af:00.1"
	obs := slices.Concat(
		deviceIdentityObservations("rdma0", "MT_123", "MT4129", bdf), portObservations("rdma0", 1, "InfiniBand", 400),
		deviceIdentityObservations("mlx5_0", "MT_123", "MT4129", bdf), portObservations("mlx5_0", 1, "InfiniBand", 400),
		deviceIdentityObservations("mlx5_1", "MT_123", "MT4129", "0002:af:00.1"), portObservations("mlx5_1", 1, "InfiniBand", 100),
	)
	fabric := oneOf[infiniband.FabricMeasurement](t, InfiniBand(fourGPUs, "rdma0/1").Build(obs))
	if len(fabric.Errors()) != 0 || !slices.Equal(fabric.Ports, []string{"mlx5_1/1"}) || fabric.ActiveGbps != 100 || fabric.ExcludedDevices["mlx5_0/1"] == "" {
		t.Errorf("ports=%v bandwidth=%v excluded=%v errors=%v, want mlx5_0/1 excluded through its alias rdma0/1", fabric.Ports, fabric.ActiveGbps, fabric.ExcludedDevices, fabric.Errors())
	}
}

// OEM and unidentified ConnectX-9 boards contribute alongside the recognized ConnectX-7 rails.
func TestFabricClassifiesByIdentity(t *testing.T) {
	var obs []*observation.Observation
	for i, rail := range []string{"mlx5_0", "mlx5_1", "mlx5_3", "mlx5_4"} {
		obs = slices.Concat(obs, deviceIdentityObservations(rail, "NVD0000000054", "MT4129", fmt.Sprintf("0000:17:00.%d", i)), portObservations(rail, 1, "InfiniBand", 400))
	}
	obs = slices.Concat(obs,
		deviceIdentityObservations("mlx5_2", "DEL0000000042", "MT4133", "0000:01:02.0"), portObservations("mlx5_2", 1, "Ethernet", 200),
		deviceIdentityObservations("mlx5_5", "DEL0000000042", "MT4131", "0000:01:05.0"), downPortObservations("mlx5_5", 1, "Ethernet", 200),
		portObservations("mlx5_6", 1, "InfiniBand", 400),
		[]*observation.Observation{
			deviceObservation(ibsignals.PhysicalFunctionPCIAddress, "mlx5_6", stringValue("0000:17:00.0")),
			observation.NewNoValueObservation(ibsignals.PhysicalPort.ID(), nil, "infiniband.sysfs", observation.InfiniBandDeviceTarget("mlx5_6"), timestamppb.Now(), &observation.NoValue{Reason: observation.NoValueReasonNoTargets}),
		},
		[]*observation.Observation{deviceObservation(ibsignals.BoardID, "mlx5_7", stringValue("NVD0000000054")), deviceObservation(ibsignals.HCAType, "mlx5_7", nil)},
		portObservations("mlx5_7", 1, "Ethernet", 400),
		[]*observation.Observation{deviceObservation(ibsignals.BoardID, "mlx5_8", nil), deviceObservation(ibsignals.HCAType, "mlx5_8", stringValue("MT4133")), portObservation(ibsignals.PhysicalPort, "mlx5_8", 1, stringValue("0000:01:08.0"))},
		downPortObservations("mlx5_8", 1, "Ethernet", 400),
		portObservations("mlx5_9", 1, "Ethernet", 400),
	)
	fabric := oneOf[infiniband.FabricMeasurement](t, InfiniBand(fourGPUs).Build(obs))
	if len(fabric.Errors()) != 0 {
		t.Fatalf("errors = %v", fabric.Errors())
	}
	want := []string{"mlx5_0/1", "mlx5_1/1", "mlx5_2/1", "mlx5_3/1", "mlx5_4/1", "mlx5_8/1"}
	active := []string{"mlx5_0/1", "mlx5_1/1", "mlx5_2/1", "mlx5_3/1", "mlx5_4/1"}
	down := []string{"mlx5_8/1"}
	if !slices.Equal(fabric.Ports, want) || !slices.Equal(fabric.ActivePorts, active) || !slices.Equal(fabric.DownPorts, down) {
		t.Errorf("ports=%v active=%v down=%v, want %v active=%v down=%v", fabric.Ports, fabric.ActivePorts, fabric.DownPorts, want, active, down)
	}
	if fabric.ActiveGbps != 1800 || fabric.GPUCount != 4 || fabric.ActiveGbpsPerGPU != 450 {
		t.Errorf("bandwidth = %v Gb/s, %v per GPU over %d, want 1800, 450 over 4", fabric.ActiveGbps, fabric.ActiveGbpsPerGPU, fabric.GPUCount)
	}
	if !slices.Equal(fabric.LinkLayers, []string{"Ethernet", "InfiniBand"}) || fabric.PortBoardIDs["mlx5_2/1"] != "DEL0000000042" {
		t.Errorf("link layers %v, board IDs %v", fabric.LinkLayers, fabric.PortBoardIDs)
	}
	for device, reason := range map[string]string{
		"mlx5_5": "north/south", "mlx5_7": "hca_type", "mlx5_9": "not collected",
	} {
		if !strings.Contains(fabric.ExcludedDevices[device], reason) {
			t.Errorf("excluded[%s] = %q, want a reason mentioning %q", device, fabric.ExcludedDevices[device], reason)
		}
	}
	if !slices.Equal(fabric.HCATypes, []string{"MT4129", "MT4133"}) {
		t.Errorf("fabric HCA types = %v, want CX-7 and CX-9 only", fabric.HCATypes)
	}
	if fabric.VFParents["mlx5_6"] != "0000:17:00.0" {
		t.Fatalf("VF parents = %v", fabric.VFParents)
	}
	if len(fabric.ExcludedDevices) != 3 {
		t.Errorf("excluded = %v, want the north/south NIC and two unidentified devices", fabric.ExcludedDevices)
	}
}

// A down CX-8 still identifies the fabric whose bandwidth the catalog checks.
func TestFabricIncludesDownCX8InHCATypes(t *testing.T) {
	obs := slices.Concat(deviceIdentityObservations("mlx5_0", "MT_123", "MT4131", "0000:01:00.0"),
		downPortObservations("mlx5_0", 1, "Ethernet", 0))
	fabric := oneOf[infiniband.FabricMeasurement](t, InfiniBand(fourGPUs).Build(obs))
	if !slices.Equal(fabric.HCATypes, []string{"MT4131"}) || fabric.ActiveGbps != 0 || len(fabric.Errors()) != 0 {
		t.Fatalf("HCA types %v, active Gb/s %v, errors %v", fabric.HCATypes, fabric.ActiveGbps, fabric.Errors())
	}
}

// Each unreadable input fails the signals it would have decided, and only
// those.
func TestFabricFailsWhatItCouldNotRead(t *testing.T) {
	rail := slices.Concat(deviceIdentityObservations("mlx5_0", "MT_0000000838", "MT4129", "0000:01:00.0"), portObservations("mlx5_0", 1, "InfiniBand", 400))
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
			name:     "only unidentified devices",
			obs:      portObservations("mlx5_1", 1, "InfiniBand", 400),
			gpuCount: fourGPUs, ports: []string{},
		},
		{
			name: "VF without sensor inventory",
			obs: slices.Concat(rail, []*observation.Observation{deviceObservation(ibsignals.HCAType, "vf0", stringValue("MT4126"))},
				portObservations("vf0", 1, "InfiniBand", 800)),
			gpuCount: fourGPUs, failed: identity, ports: []string{"mlx5_0/1"}, message: "vf0",
		},
		{
			// The board may be east/west, so the set is not known to be complete.
			name: "ConnectX-7 PSID unreadable",
			obs: slices.Concat(rail, []*observation.Observation{
				deviceObservation(ibsignals.BoardID, "mlx5_1", nil), deviceObservation(ibsignals.HCAType, "mlx5_1", stringValue("MT4129")),
				portObservation(ibsignals.PhysicalPort, "mlx5_1", 1, stringValue("0000:01:01.0")),
			}, portObservations("mlx5_1", 1, "InfiniBand", 400)),
			gpuCount: fourGPUs, failed: identity, ports: []string{"mlx5_0/1"}, message: "board_id",
		},
		{
			name:     "ConnectX-7 without a PSID is excluded",
			obs:      slices.Concat(rail, deviceIdentityObservations("mlx5_1", "", "MT4129", "0000:01:01.0"), portObservations("mlx5_1", 1, "InfiniBand", 400)),
			gpuCount: fourGPUs, ports: []string{"mlx5_0/1"},
		},
		{
			name:     "east/west device without ports",
			obs:      slices.Concat(rail, deviceIdentityObservations("mlx5_1", "MT_0000000838", "MT4129", "0000:01:01.0")),
			gpuCount: fourGPUs, failed: identity, ports: []string{"mlx5_0/1"}, message: "state and rate were not collected",
		},
		{
			name: "port state unreadable",
			obs: slices.Concat(rail, deviceIdentityObservations("mlx5_1", "MT_0000000838", "MT4129", "0000:01:01.0"),
				[]*observation.Observation{
					failedPort(ibsignals.StateName, "mlx5_1", 1),
					portObservation(ibsignals.PhysicalStateName, "mlx5_1", 1, stringValue("LinkUp")),
					portObservation(ibsignals.RateGbps, "mlx5_1", 1, doubleValue(400)),
					portObservation(ibsignals.LinkLayer, "mlx5_1", 1, stringValue("InfiniBand")),
				}),
			gpuCount: fourGPUs, ports: []string{"mlx5_0/1", "mlx5_1/1"},
			failed:  []string{infiniband.SignalFabricActivePorts, infiniband.SignalFabricDownPorts, infiniband.SignalFabricActiveGbps, infiniband.SignalFabricActiveGbpsPerGPU},
			message: "port mlx5_1/1: state unreadable",
		},
		{
			name: "port rate unreadable",
			obs: slices.Concat(rail, deviceIdentityObservations("mlx5_1", "MT_0000000838", "MT4129", "0000:01:01.0"),
				[]*observation.Observation{
					portObservation(ibsignals.StateName, "mlx5_1", 1, stringValue("ACTIVE")),
					portObservation(ibsignals.PhysicalStateName, "mlx5_1", 1, stringValue("LinkUp")),
					failedPort(ibsignals.RateGbps, "mlx5_1", 1),
					portObservation(ibsignals.LinkLayer, "mlx5_1", 1, stringValue("InfiniBand")),
				}),
			gpuCount: fourGPUs, ports: []string{"mlx5_0/1", "mlx5_1/1"},
			failed:  []string{infiniband.SignalFabricPortRatesGbps, infiniband.SignalFabricActiveGbps, infiniband.SignalFabricActiveGbpsPerGPU},
			message: "port mlx5_1/1: rate unreadable",
		},
		{
			name:     "unknown link layer",
			obs:      slices.Concat(rail, deviceIdentityObservations("mlx5_1", "MT_0000000838", "MT4129", "0000:01:01.0"), portObservations("mlx5_1", 1, "Unknown", 400)),
			gpuCount: fourGPUs, ports: []string{"mlx5_0/1", "mlx5_1/1"},
			failed:  []string{infiniband.SignalFabricPortLinkLayers, infiniband.SignalFabricLinkLayers},
			message: `link layer "Unknown"`,
		},
		{
			name:     "only unsupported physical adapters",
			obs:      slices.Concat(deviceIdentityObservations("mlx5_0", "MT_0000000884", "MT41692", "0000:01:00.0"), portObservations("mlx5_0", 1, "Ethernet", 400)),
			gpuCount: fourGPUs, ports: []string{},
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
