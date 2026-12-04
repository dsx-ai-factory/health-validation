// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package infiniband_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/dsx-ai-factory/health-validation/catalog"
	"github.com/dsx-ai-factory/health-validation/catalog/health"
	"github.com/dsx-ai-factory/health-validation/catalog/infiniband"
)

// healthyFabric is a GB200 tray: four NDR rails, one per GPU, all up, and
// a dual-port OEM north/south NIC left out of the set.
func healthyFabric() infiniband.FabricMeasurement {
	m := infiniband.FabricMeasurement{
		Ports:              []string{"mlx5_0/1", "mlx5_1/1", "mlx5_3/1", "mlx5_4/1"},
		ActivePorts:        []string{"mlx5_0/1", "mlx5_1/1", "mlx5_3/1", "mlx5_4/1"},
		DownPorts:          []string{},
		LinkLayers:         []string{"InfiniBand"},
		PortLinkLayers:     map[string]string{},
		PortStates:         map[string]string{},
		PortPhysicalStates: map[string]string{},
		PortRatesGbps:      map[string]float64{},
		PortBoardIDs:       map[string]string{},
		ExcludedDevices:    map[string]string{"mlx5_2": "OEM-branded board (PSID DEL0000000042)", "mlx5_5": "OEM-branded board (PSID DEL0000000042)"},
		ActiveGbps:         1600,
		ActiveGbpsPerGPU:   400,
		GPUCount:           4,
	}
	for _, port := range m.Ports {
		m.PortLinkLayers[port] = "InfiniBand"
		m.PortStates[port] = "ACTIVE"
		m.PortPhysicalStates[port] = "LinkUp"
		m.PortRatesGbps[port] = 400
		m.PortBoardIDs[port] = "MT_0000000838"
	}
	return m
}

// down takes the named port out of service in m.
func down(m infiniband.FabricMeasurement, port string) infiniband.FabricMeasurement {
	m.ActivePorts = slices.DeleteFunc(slices.Clone(m.ActivePorts), func(p string) bool { return p == port })
	m.DownPorts = append(slices.Clone(m.DownPorts), port)
	m.PortStates[port], m.PortPhysicalStates[port] = "DOWN", "Disabled"
	m.ActiveGbps -= m.PortRatesGbps[port]
	m.ActiveGbpsPerGPU = m.ActiveGbps / float64(m.GPUCount)
	return m
}

var fabricChecks = []string{"ib_fabric_link_layer", "ib_fabric_ports", "ib_fabric_bandwidth_per_gpu"}

func TestFabricDefinitions(t *testing.T) {
	for _, def := range []health.CheckDefinition{infiniband.FabricLinkLayer(), infiniband.FabricPorts(), infiniband.FabricBandwidthPerGPU()} {
		if !slices.Contains(fabricChecks, def.ID) || def.Category != health.InfiniBand {
			t.Errorf("%s: unexpected identity (category %v)", def.ID, def.Category)
		}
		if got, want := def.Architectures, []string{"B200", "B300", "GB200", "GB300", "VR"}; !slices.Equal(got, want) {
			t.Errorf("%s: Architectures = %v, want %v", def.ID, got, want)
		}
		for _, signal := range def.RequiredSignals {
			if !slices.Contains(infiniband.FabricMeasurementSignals(), signal) {
				t.Errorf("%s requires %q, which FabricMeasurement does not carry", def.ID, signal)
			}
		}
	}
	if got := infiniband.FabricLinkLayer().RecommendedAction; !got.Equal(health.Monitor) {
		t.Errorf("link layer action = %+v, want Monitor", got)
	}
	want := health.Drain(health.RemediationActionRestartOS, health.RemediationActionServiceRequired)
	for _, def := range []health.CheckDefinition{infiniband.FabricPorts(), infiniband.FabricBandwidthPerGPU()} {
		if !def.RecommendedAction.Equal(want) {
			t.Errorf("%s action = %+v, want restart_os then service_required", def.ID, def.RecommendedAction)
		}
	}
}

func TestFabric_HealthyPasses(t *testing.T) {
	v, err := ibCatalog().EvaluateAll(healthyFabric())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range v.CheckResults {
		if slices.Contains(fabricChecks, r.CheckID) && r.Severity != health.Pass {
			t.Errorf("%s = %v %v, want PASS", r.CheckID, r.Severity, r.Messages)
		}
	}
}

// A down rail fails the port check and names it; the per-GPU check stays
// off until an operator sets the floor, and then reports the shortfall.
func TestFabricPorts_DownRail(t *testing.T) {
	m := down(healthyFabric(), "mlx5_3/1")
	v, err := ibCatalog().Evaluate("ib_fabric_ports", m)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(v.Messages, " ")
	if v.Severity != health.Critical || !strings.Contains(joined, "mlx5_3/1") || !strings.Contains(joined, "1200") {
		t.Errorf("down rail: severity=%v messages=%q, want CRITICAL naming mlx5_3/1 and the 1200 Gb/s left", v.Severity, v.Messages)
	}

	v, err = ibCatalog().Evaluate("ib_fabric_bandwidth_per_gpu", m)
	if err != nil {
		t.Fatal(err)
	}
	if v.Severity != health.Pass {
		t.Errorf("floor off: severity=%v, want PASS", v.Severity)
	}
	floor := ibCatalog(catalog.WithOverrides(catalog.NewOverrideSet(
		catalog.Override{CheckID: "ib_fabric_bandwidth_per_gpu", ThresholdName: "min_fabric_gbps_per_gpu", Value: 390.0},
	)))
	v, err = floor.Evaluate("ib_fabric_bandwidth_per_gpu", m)
	if err != nil {
		t.Fatal(err)
	}
	if v.Severity != health.Critical || !strings.Contains(strings.Join(v.Messages, " "), "300") {
		t.Errorf("floor 390: severity=%v messages=%q, want CRITICAL at 300 Gb/s per GPU", v.Severity, v.Messages)
	}
	v, err = floor.Evaluate("ib_fabric_bandwidth_per_gpu", healthyFabric())
	if err != nil {
		t.Fatal(err)
	}
	if v.Severity != health.Pass {
		t.Errorf("floor 390 on a healthy tray: severity=%v, want PASS", v.Severity)
	}
}

// A rail that is deliberately down on every node is named in excluded_ports;
// another down rail still fails, and a misspelling excludes nothing.
func TestFabricPorts_ExcludedPorts(t *testing.T) {
	one := down(healthyFabric(), "mlx5_3/1")
	two := down(one, "mlx5_4/1")
	for _, tc := range []struct {
		name     string
		excluded []string
		m        infiniband.FabricMeasurement
		want     health.Severity
	}{
		{name: "excluded", excluded: []string{"mlx5_3/1"}, m: one, want: health.Pass},
		{name: "another rail down", excluded: []string{"mlx5_3/1"}, m: two, want: health.Critical},
		{name: "misspelled", excluded: []string{"mlx5_3:1", "mlx5_3"}, m: one, want: health.Critical},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cat := ibCatalog(catalog.WithOverrides(catalog.NewOverrideSet(
				catalog.Override{CheckID: "ib_fabric_ports", ThresholdName: "excluded_ports", Value: tc.excluded},
			)))
			v, err := cat.Evaluate("ib_fabric_ports", tc.m)
			if err != nil {
				t.Fatal(err)
			}
			if v.Severity != tc.want {
				t.Errorf("severity = %v, want %v (%v)", v.Severity, tc.want, v.Messages)
			}
		})
	}
}

// No east/west port is CRITICAL, with nil lists evaluating like empty ones.
func TestFabricPorts_EmptySet(t *testing.T) {
	for _, tc := range []struct {
		name string
		m    infiniband.FabricMeasurement
	}{
		{name: "empty", m: infiniband.FabricMeasurement{Ports: []string{}, ActivePorts: []string{}, DownPorts: []string{}, ExcludedDevices: map[string]string{"mlx5_0": "OEM-branded board (PSID DEL0000000042)"}}},
		{name: "nil", m: infiniband.FabricMeasurement{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, err := ibCatalog().Evaluate("ib_fabric_ports", tc.m)
			if err != nil {
				t.Fatal(err)
			}
			if v.Severity != health.Critical || !strings.Contains(strings.Join(v.Messages, " "), "No east/west") {
				t.Errorf("severity=%v messages=%q, want CRITICAL for an empty east/west set", v.Severity, v.Messages)
			}
		})
	}
}

// Ports that disagree on link layer warn and are named; the node stays in
// service.
func TestFabricLinkLayer_Mismatch(t *testing.T) {
	m := healthyFabric()
	m.PortLinkLayers["mlx5_4/1"] = "Ethernet"
	m.LinkLayers = []string{"Ethernet", "InfiniBand"}
	v, err := ibCatalog().Evaluate("ib_fabric_link_layer", m)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(v.Messages, " ")
	if v.Severity != health.Warning || !strings.Contains(joined, "mlx5_4/1") || !v.RecommendedAction.Equal(health.Monitor) {
		t.Errorf("severity=%v action=%+v messages=%q, want WARNING with Monitor naming mlx5_4/1", v.Severity, v.RecommendedAction, v.Messages)
	}
}

// An unreadable port state is UNKNOWN for the port check only.
func TestFabric_Errored(t *testing.T) {
	m := healthyFabric()
	m.AddError(errors.New("mlx5_3/1: state: permission denied"), infiniband.SignalFabricActivePorts, infiniband.SignalFabricDownPorts, infiniband.SignalFabricActiveGbps, infiniband.SignalFabricActiveGbpsPerGPU)
	v, err := ibCatalog().EvaluateAll(m)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]health.Severity{"ib_fabric_ports": health.Unknown, "ib_fabric_bandwidth_per_gpu": health.Unknown, "ib_fabric_link_layer": health.Pass}
	for _, r := range v.CheckResults {
		if severity, ok := want[r.CheckID]; ok && r.Severity != severity {
			t.Errorf("%s = %v %v, want %v", r.CheckID, r.Severity, r.Messages, severity)
		}
	}

	whole := infiniband.ErroredFabric(errors.New("sysfs unreadable"))
	v, err = ibCatalog().EvaluateAll(whole)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range v.CheckResults {
		if slices.Contains(fabricChecks, r.CheckID) && r.Severity != health.Unknown {
			t.Errorf("%s = %v, want UNKNOWN on a whole-measurement failure", r.CheckID, r.Severity)
		}
	}
}

func TestFabric_SkipsOffArchitecture(t *testing.T) {
	cat := catalog.New(catalog.WithArchitecture("A100"), catalog.WithExecutionContext(health.OperatorInfra))
	v, err := cat.Evaluate("ib_fabric_ports", healthyFabric())
	if err != nil {
		t.Fatal(err)
	}
	if !v.Skipped || v.SkipReason != health.ArchitectureUnsupported {
		t.Errorf("skipped=%v reason=%v, want skipped on A100", v.Skipped, v.SkipReason)
	}
}
