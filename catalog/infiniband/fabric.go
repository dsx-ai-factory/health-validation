// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package infiniband

import (
	"slices"

	"github.com/dsx-ai-factory/health-validation/catalog/health"
)

// fabricArchitectures are the platforms supported by the east/west fabric checks.
var fabricArchitectures = []string{"B200", "B300", "GB200", "GB300", "VR"}

// Fabric faults require the operator to investigate the network.
func fabricAction() health.RecommendedAction {
	return health.Drain(health.RemediationActionServiceRequired)
}

// noFabricPorts is what the port and link-layer checks say about an empty
// east/west set. The excluded devices carry the reason each was left out.
const noFabricPorts = "No east/west fabric was identified. Networking devices were excluded with the following reasons: ${fabric_excluded_devices}. If this node is not expected to have an east/west fabric, add ib_fabric_ports, ib_fabric_link_layer and ib_fabric_bandwidth_per_gpu to disabled_checks."

// FabricLinkLayer requires a nonempty east/west fabric with one link layer.
func FabricLinkLayer() health.CheckDefinition {
	return health.CheckDefinition{
		ID:          "ib_fabric_link_layer",
		Name:        "InfiniBand Fabric Link Layer",
		Description: "Reports CRITICAL if the east/west fabric mixes InfiniBand and Ethernet or has no identified ports. Reports UNKNOWN, not CRITICAL, when the RDMA ports could not be read at all.",
		Category:    health.InfiniBand,

		RequiredSignals: []string{
			SignalFabricPorts,
			SignalFabricLinkLayers,
			SignalFabricPortLinkLayers,
			SignalFabricExcludedDevices,
		},

		ExecutionClass:    health.Passive,
		ExecutionContexts: []health.ExecutionContext{health.OperatorInfra, health.TenantGuest},
		SchedulingCadence: health.Continuous,
		Architectures:     slices.Clone(fabricArchitectures),

		ConditionScope:    health.ClusterScope,
		Provenance:        health.NVIDIA,
		MaturityLevel:     health.Stable,
		RecommendedAction: fabricAction(),

		Rules: []health.Rule{
			{
				Expression: "size(fabric_ports) == 0",
				Severity:   health.Critical,
				Message:    noFabricPorts,
			},
			{
				Expression: "size(fabric_link_layers) > 1",
				Severity:   health.Critical,
				Message:    "More than one link layer is observed on east/west ports (${fabric_link_layers}): ${fabric_port_link_layers}. Check the link type configuration of these ports.",
			},
		},
	}
}

// FabricPorts fails each east/west port (see [ClassifyDevice]) that is not
// ACTIVE with its link up, and a node with NVIDIA RDMA devices but no
// east/west port, so a misclassified node fails rather than passing on an
// empty set. The expected set is the set present; a rail that is
// deliberately down on every node is named in excluded_ports by its
// fabric_down_ports label. A port whose state could not be read reports
// UNKNOWN, never down. It reads no rate, so an unreadable one leaves it
// evaluating.
func FabricPorts() health.CheckDefinition {
	return health.CheckDefinition{
		ID:          "ib_fabric_ports",
		Name:        "InfiniBand Fabric Ports",
		Description: "Requires at least one east/west port and checks that every non-excluded port is ACTIVE with its physical link up. Reports UNKNOWN, not CRITICAL, when the RDMA ports could not be read at all.",
		Category:    health.InfiniBand,

		RequiredSignals: []string{
			SignalFabricPorts,
			SignalFabricActivePorts,
			SignalFabricDownPorts,
			SignalFabricExcludedDevices,
			SignalFabricVFParents,
			SignalFabricPortStates,
			SignalFabricPortPhysicalStates,
		},

		ExecutionClass:    health.Passive,
		ExecutionContexts: []health.ExecutionContext{health.OperatorInfra, health.TenantGuest},
		SchedulingCadence: health.Continuous,
		Architectures:     slices.Clone(fabricArchitectures),

		ConditionScope:    health.ClusterScope,
		Provenance:        health.NVIDIA,
		MaturityLevel:     health.Stable,
		RecommendedAction: fabricAction(),

		Thresholds: map[string]health.ThresholdSpec{
			"excluded_ports": {
				Value:       []string{},
				ValueType:   health.ThresholdStringList,
				Category:    health.DefaultThreshold,
				Description: "East/west ports this check does not fail when down, each as fabric_down_ports names it: \"<device>/<port>\" for InfiniBand (\"mlx5_3/1\"), \"<device>/<phys_port_name>\" for Ethernet (\"mlx5_3/p0\"). Empty by default. For a rail that is deliberately down on every node that reads the config. It affects this check only: a down port adds no bandwidth to ib_fabric_bandwidth_per_gpu whether or not it is listed, and a listed port that is up still counts. A misspelled entry excludes nothing.",
			},
		},

		Rules: []health.Rule{
			{
				Expression: "size(fabric_ports) == 0",
				Severity:   health.Critical,
				Message:    noFabricPorts,
			},
			// Every non-excluded down port matches exactly one of the next three
			// rules, by whether its physical link is up and, if it is, whether
			// the port is waiting for a subnet manager. A port with no
			// recorded physical state counts as having no link, so a down
			// port cannot pass for want of one.
			{
				Expression: `fabric_down_ports.exists(p, !(p in excluded_ports) && !(p in fabric_port_physical_states && fabric_port_physical_states[p] == "LinkUp"))`,
				Severity:   health.Critical,
				Message:    "At least one east/west port does not have its physical link up; physical states: ${fabric_port_physical_states}. Check that the port is enabled and connected.",
			},
			{
				Expression: `fabric_down_ports.exists(p, !(p in excluded_ports) && p in fabric_port_physical_states && fabric_port_physical_states[p] == "LinkUp" && p in fabric_port_states && fabric_port_states[p] in ["INIT", "ARMED"])`,
				Severity:   health.Critical,
				Message:    "At least one east/west port has its link up but is in INIT or ARMED instead of ACTIVE; port states: ${fabric_port_states}. This can indicate a problem with the subnet manager.",
			},
			{
				Expression: `fabric_down_ports.exists(p, !(p in excluded_ports) && p in fabric_port_physical_states && fabric_port_physical_states[p] == "LinkUp" && !(p in fabric_port_states && fabric_port_states[p] in ["INIT", "ARMED"]))`,
				Severity:   health.Critical,
				Message:    "At least one east/west port has its physical link up but is neither ACTIVE nor waiting for a subnet manager; port states: ${fabric_port_states}. Check the port and driver state on the host.",
			},
		},
	}
}

// FabricBandwidthPerGPU compares active east/west bandwidth per GPU against
// the effective minimum for this node. It catches a rail that
// trained below its rate, or a node short of rails. It is a separate check
// so an unreadable GPU count leaves the port check evaluating.
func FabricBandwidthPerGPU() health.CheckDefinition {
	return health.CheckDefinition{
		ID:   "ib_fabric_bandwidth_per_gpu",
		Name: "InfiniBand Fabric Bandwidth per GPU",
		Description: "Sums the negotiated rates of unique active east/west physical ports and divides by the local GPU count. " +
			"Reports CRITICAL when the average falls below the minimum, which defaults to the value for the detected GPU architecture.",
		Category: health.InfiniBand,

		RequiredSignals: []string{
			SignalFabricActiveGbps,
			SignalFabricGPUCount,
			SignalFabricActiveGbpsPerGPU,
			SignalFabricDownPorts,
		},

		ExecutionClass:    health.Passive,
		ExecutionContexts: []health.ExecutionContext{health.OperatorInfra, health.TenantGuest},
		SchedulingCadence: health.Continuous,
		Architectures:     slices.Clone(fabricArchitectures),

		ConditionScope:    health.ClusterScope,
		Provenance:        health.NVIDIA,
		MaturityLevel:     health.Stable,
		RecommendedAction: fabricAction(),

		Thresholds: map[string]health.ThresholdSpec{
			"min_fabric_gbps_per_gpu": {
				// NVIDIA reference configurations for the per-GPU rates below:
				// https://docs.nvidia.com/dsx/ncp/software-reference-guide/data-center-architecture
				// https://docs.nvidia.com/reference-architectures/hgx-ai-factory-h100-h200-b200/components
				// https://docs.nvidia.com/reference-architectures/nvl72-ai-factory/network-logical-architecture
				// https://docs.nvidia.com/reference-architectures/hgx-ai-factory/components
				// https://docs.nvidia.com/reference-architectures/vera-rubin-nvl72-ai-factory/networking-physical-topologies
				PerArchitecture: map[string]any{
					"B200":  400.0,
					"GB200": 400.0,
					"B300":  800.0,
					"GB300": 800.0,
					"VR":    1600.0,
				},
				ValueType:   health.ThresholdFloat64,
				ValueMin:    0.0,
				Category:    health.DefaultThreshold,
				Description: "Minimum aggregate active east/west bandwidth per GPU. A nonnegative configuration override replaces the architecture default.",
				Unit:        "Gb/s",
			},
		},

		Rules: []health.Rule{
			{
				Expression: "fabric_active_gbps_per_gpu < min_fabric_gbps_per_gpu",
				Severity:   health.Critical,
				Message:    "Active east/west bandwidth is ${fabric_active_gbps_per_gpu} Gb/s per GPU (${fabric_active_gbps} Gb/s over ${fabric_gpu_count} GPUs), below the minimum of ${min_fabric_gbps_per_gpu} Gb/s per GPU. Down ports: ${fabric_down_ports}. Restore down ports, check for links that trained below their rated speed, or set min_fabric_gbps_per_gpu if this node has lower bandwidth by design.",
			},
		},
	}
}
