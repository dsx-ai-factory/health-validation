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
// two devices excluded for missing hca_type.
func healthyFabric() infiniband.FabricMeasurement {
	m := infiniband.FabricMeasurement{
		Ports:              []string{"mlx5_0/1", "mlx5_1/1", "mlx5_3/1", "mlx5_4/1"},
		ActivePorts:        []string{"mlx5_0/1", "mlx5_1/1", "mlx5_3/1", "mlx5_4/1"},
		DownPorts:          []string{},
		HCATypes:           []string{"MT4129"},
		LinkLayers:         []string{"InfiniBand"},
		PortLinkLayers:     map[string]string{},
		PortStates:         map[string]string{},
		PortPhysicalStates: map[string]string{},
		PortRatesGbps:      map[string]float64{},
		PortBoardIDs:       map[string]string{},
		ExcludedDevices:    map[string]string{"mlx5_2": "hca_type unknown", "mlx5_5": "hca_type unknown"},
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
}

func TestFabric_HealthyPasses(t *testing.T) {
	cat := catalog.New(catalog.WithArchitecture("GB200"), catalog.WithExecutionContext(health.OperatorInfra))
	for _, id := range fabricChecks {
		v, err := cat.Evaluate(id, healthyFabric())
		if err != nil {
			t.Fatal(err)
		}
		if v.Skipped || v.Severity != health.Pass {
			t.Errorf("%s: got %+v, want PASS with the default config", id, v)
		}
	}
}

// Losing one of four 400 Gb/s rails also takes this GB200 below its per-GPU minimum.
func TestFabricPorts_DownRail(t *testing.T) {
	wantAction := health.Drain(health.RemediationActionServiceRequired)
	m := down(healthyFabric(), "mlx5_3/1")
	v, err := ibCatalog().Evaluate("ib_fabric_ports", m)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(v.Messages, " ")
	if v.Severity != health.Critical || !v.RecommendedAction.Equal(wantAction) || !strings.Contains(joined, "mlx5_3/1") {
		t.Errorf("down rail: severity=%v action=%v messages=%q, want CRITICAL naming mlx5_3/1", v.Severity, v.RecommendedAction, v.Messages)
	}

	v, err = ibCatalog().Evaluate("ib_fabric_bandwidth_per_gpu", m)
	if err != nil {
		t.Fatal(err)
	}
	joined = strings.Join(v.Messages, " ")
	if v.Severity != health.Critical || !v.RecommendedAction.Equal(wantAction) || !strings.Contains(joined, "300") || !strings.Contains(joined, "mlx5_3/1") {
		t.Errorf("bandwidth with one rail down: severity=%v action=%v messages=%q, want CRITICAL at 300 Gb/s per GPU naming mlx5_3/1", v.Severity, v.RecommendedAction, v.Messages)
	}
}

// Each failing port gets the guidance that fits it: a port without a physical
// link points at the port, cable and switch, and a port with its link up
// points at the subnet manager.
func TestFabricPorts_GuidanceFollowsThePhysicalLink(t *testing.T) {
	const noLink, noSM, badState = "enabled and connected", "problem with the subnet manager", "driver state"
	set := func(m infiniband.FabricMeasurement, port, state, physical string) infiniband.FabricMeasurement {
		m = down(m, port)
		m.PortStates[port], m.PortPhysicalStates[port] = state, physical
		return m
	}
	unrecorded := down(healthyFabric(), "mlx5_3/1")
	delete(unrecorded.PortStates, "mlx5_3/1")
	delete(unrecorded.PortPhysicalStates, "mlx5_3/1")
	for _, tc := range []struct {
		name string
		want []string
		m    infiniband.FabricMeasurement
	}{
		{name: "disabled", m: set(healthyFabric(), "mlx5_3/1", "DOWN", "Disabled"), want: []string{noLink}},
		{name: "INIT while polling", m: set(healthyFabric(), "mlx5_3/1", "INIT", "Polling"), want: []string{noLink}},
		{name: "INIT with link up", m: set(healthyFabric(), "mlx5_3/1", "INIT", "LinkUp"), want: []string{noSM}},
		{name: "ARMED with link up", m: set(healthyFabric(), "mlx5_3/1", "ARMED", "LinkUp"), want: []string{noSM}},
		{name: "DOWN with link up", m: set(healthyFabric(), "mlx5_3/1", "DOWN", "LinkUp"), want: []string{badState}},
		{name: "ACTIVE_DEFER with link up", m: set(healthyFabric(), "mlx5_3/1", "ACTIVE_DEFER", "LinkUp"), want: []string{badState}},
		{name: "one of each", m: set(set(healthyFabric(), "mlx5_3/1", "DOWN", "Polling"), "mlx5_4/1", "INIT", "LinkUp"), want: []string{noLink, noSM}},
		// A measurement built without the per-port states still fails.
		{name: "state not recorded", m: unrecorded, want: []string{noLink}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, err := ibCatalog().Evaluate("ib_fabric_ports", tc.m)
			if err != nil {
				t.Fatal(err)
			}
			if v.Severity != health.Critical || len(v.Messages) != len(tc.want) {
				t.Fatalf("severity=%v messages=%q, want CRITICAL with %d message(s)", v.Severity, v.Messages, len(tc.want))
			}
			for i, want := range tc.want {
				if !strings.Contains(v.Messages[i], want) {
					t.Errorf("message %d = %q, want it to mention %q", i, v.Messages[i], want)
				}
			}
		})
	}
}

// An unreadable rate on an active port fails only the bandwidth check: the
// port check still names the rail that is down.
func TestFabricPorts_UnreadableRate(t *testing.T) {
	m := down(healthyFabric(), "mlx5_3/1")
	m.AddError(errors.New("port mlx5_4/1: ib_rate_gbps: permission denied"), infiniband.SignalFabricPortRatesGbps, infiniband.SignalFabricActiveGbps, infiniband.SignalFabricActiveGbpsPerGPU)
	for id, want := range map[string]health.Severity{"ib_fabric_ports": health.Critical, "ib_fabric_bandwidth_per_gpu": health.Unknown} {
		v, err := ibCatalog().Evaluate(id, m)
		if err != nil {
			t.Fatal(err)
		}
		if v.Severity != want || (want == health.Critical && !strings.Contains(strings.Join(v.Messages, " "), "mlx5_3/1")) {
			t.Errorf("%s = %v %q, want %v", id, v.Severity, v.Messages, want)
		}
	}
}

func TestFabricBandwidthByArchitecture(t *testing.T) {
	const check = "ib_fabric_bandwidth_per_gpu"
	for arch, minimum := range map[string]float64{"B200": 400, "GB200": 400, "B300": 800, "GB300": 800, "VR": 1600} {
		t.Run(arch, func(t *testing.T) {
			cat := ibCatalog(catalog.WithArchitecture(arch))
			for _, tc := range []struct {
				perGPU float64
				want   health.Severity
			}{{minimum - 1, health.Critical}, {minimum, health.Pass}} {
				m := infiniband.FabricMeasurement{GPUCount: 4, ActiveGbps: tc.perGPU * 4, ActiveGbpsPerGPU: tc.perGPU}
				v, err := cat.Evaluate(check, m)
				if err != nil {
					t.Fatal(err)
				}
				if v.Severity != tc.want {
					t.Errorf("at %g Gb/s per GPU: got %v, want %v", tc.perGPU, v.Severity, tc.want)
				}
				want := health.ResolvedThreshold{Value: minimum, OriginalValue: minimum, Category: health.DefaultThreshold}
				if len(v.Thresholds) != 1 || v.Thresholds["min_fabric_gbps_per_gpu"] != want {
					t.Errorf("thresholds = %v, want only %v", v.Thresholds, want)
				}
			}
		})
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
func TestFabric_EmptySet(t *testing.T) {
	wantAction := health.Drain(health.RemediationActionServiceRequired)
	for _, tc := range []struct {
		name string
		m    infiniband.FabricMeasurement
	}{
		{name: "empty", m: infiniband.FabricMeasurement{Ports: []string{}, ActivePorts: []string{}, DownPorts: []string{}, ExcludedDevices: map[string]string{"mlx5_0": "hca_type unknown"}}},
		{name: "nil", m: infiniband.FabricMeasurement{}},
	} {
		for _, check := range []string{"ib_fabric_ports", "ib_fabric_link_layer"} {
			t.Run(tc.name+"/"+check, func(t *testing.T) {
				v, err := ibCatalog().Evaluate(check, tc.m)
				if err != nil {
					t.Fatal(err)
				}
				joined := strings.Join(v.Messages, " ")
				if v.Severity != health.Critical || !strings.Contains(joined, "No east/west") || !v.RecommendedAction.Equal(wantAction) {
					t.Errorf("severity=%v action=%+v messages=%q, want CRITICAL with drain for an empty east/west set", v.Severity, v.RecommendedAction, v.Messages)
				}
				for device, reason := range tc.m.ExcludedDevices {
					if !strings.Contains(joined, device) || !strings.Contains(joined, reason) {
						t.Errorf("messages=%q, want the excluded device %s and its reason %q", v.Messages, device, reason)
					}
				}
			})
		}
	}
}

// A mixed link layer identifies the ports and recommends draining the node.
func TestFabricLinkLayer_Mismatch(t *testing.T) {
	wantAction := health.Drain(health.RemediationActionServiceRequired)
	m := healthyFabric()
	m.PortLinkLayers["mlx5_4/1"] = "Ethernet"
	m.LinkLayers = []string{"Ethernet", "InfiniBand"}
	v, err := ibCatalog().Evaluate("ib_fabric_link_layer", m)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(v.Messages, " ")
	if v.Severity != health.Critical || !strings.Contains(joined, "mlx5_4/1") || !v.RecommendedAction.Equal(wantAction) {
		t.Errorf("severity=%v action=%+v messages=%q, want CRITICAL with drain naming mlx5_4/1", v.Severity, v.RecommendedAction, v.Messages)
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
