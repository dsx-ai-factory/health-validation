// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package infiniband

import (
	"slices"

	"github.com/dsx-ai-factory/health-validation/catalog/health"
)

// fabricArchitectures are the platforms whose compute fabric is built from
// NVIDIA-branded ConnectX boards, which [ClassifyDevice] assumes.
var fabricArchitectures = []string{"B200", "B300", "GB200", "GB300", "VR"}

// fabricAction is the remediation for a compute-fabric port fault. A GPU
// reset cannot bring a NIC port up, so the generic sequence's first step is
// skipped, as [PortState] does.
func fabricAction() health.RecommendedAction {
	return health.Drain(health.RemediationActionRestartOS, health.RemediationActionServiceRequired)
}

// FabricLinkLayer warns when east/west ports disagree on link layer: one is
// cabled to the wrong network, misconfigured, or misclassified. It does not
// drain, since the fix is in configuration. An unreadable or unrecognized
// link layer reports UNKNOWN.
func FabricLinkLayer() health.CheckDefinition {
	return health.CheckDefinition{
		ID:          "ib_fabric_link_layer",
		Name:        "InfiniBand Fabric Link Layer",
		Description: "Verifies every east/west compute-fabric port reports the same link layer, InfiniBand or Ethernet. WARNING, naming the ports, when they disagree. East/west ports are identified by board ID (PSID) and hca_type, not by name or link state; see ib_fabric_ports.",
		Category:    health.InfiniBand,

		RequiredSignals: []string{
			SignalFabricPorts,
			SignalFabricLinkLayers,
			SignalFabricPortLinkLayers,
		},

		ExecutionClass:    health.Passive,
		ExecutionContexts: []health.ExecutionContext{health.OperatorInfra, health.TenantGuest},
		SchedulingCadence: health.Continuous,
		Architectures:     slices.Clone(fabricArchitectures),

		ConditionScope:    health.ClusterScope,
		Provenance:        health.NVIDIA,
		MaturityLevel:     health.Experimental,
		RecommendedAction: health.Monitor,

		Rules: []health.Rule{
			{
				Expression: "size(fabric_link_layers) > 1",
				Severity:   health.Warning,
				Message:    "East/west ports disagree on link layer (${fabric_link_layers}): ${fabric_port_link_layers}.",
			},
		},
	}
}

// FabricPorts fails each east/west port (see [ClassifyDevice]) that is not
// ACTIVE with its link up, and a node with NVIDIA RDMA devices but no
// east/west port, so a misclassified node fails rather than passing on an
// empty set. The expected set is the set present; a rail that is
// deliberately down on every node is named in excluded_ports as
// "<device>/<port>". A port whose state could not be read reports UNKNOWN,
// never down.
func FabricPorts() health.CheckDefinition {
	return health.CheckDefinition{
		ID:          "ib_fabric_ports",
		Name:        "InfiniBand Fabric Ports",
		Description: "Verifies every east/west compute-fabric port is ACTIVE with its link up, and that at least one was identified. East/west ports are the ports of NVIDIA-branded ConnectX boards (PSID prefix MT_ or NVD) that are neither BlueField DPUs nor SR-IOV virtual functions (by hca_type); OEM-branded north/south NICs are excluded without configuration. Fails CRITICAL naming the down ports, with the active bandwidth they leave, or when no east/west port exists.",
		Category:    health.InfiniBand,

		RequiredSignals: []string{
			SignalFabricPorts,
			SignalFabricActivePorts,
			SignalFabricDownPorts,
			SignalFabricExcludedDevices,
			SignalFabricActiveGbps,
		},

		ExecutionClass:    health.Passive,
		ExecutionContexts: []health.ExecutionContext{health.OperatorInfra, health.TenantGuest},
		SchedulingCadence: health.Continuous,
		Architectures:     slices.Clone(fabricArchitectures),

		ConditionScope:    health.ClusterScope,
		Provenance:        health.NVIDIA,
		MaturityLevel:     health.Experimental,
		RecommendedAction: fabricAction(),

		Thresholds: map[string]health.ThresholdSpec{
			"excluded_ports": {
				Value:       []string{},
				ValueType:   health.ThresholdStringList,
				Category:    health.DefaultThreshold,
				Description: "East/west ports this check does not fail when down, each as \"<device>/<port>\" (\"mlx5_3/1\", the form fabric_down_ports uses). Empty by default. For a rail that is deliberately down on every node that reads the config. An excluded port still counts nothing toward fabric_active_gbps. A misspelled entry excludes nothing.",
			},
		},

		Rules: []health.Rule{
			{
				Expression: "size(fabric_ports) == 0",
				Severity:   health.Critical,
				Message:    "No east/west compute-fabric port was identified. Devices excluded: ${fabric_excluded_devices}.",
			},
			{
				Expression: "size(fabric_down_ports.filter(p, !(p in excluded_ports))) > 0",
				Severity:   health.Critical,
				Message:    "East/west ports down: ${fabric_down_ports}. Active ports ${fabric_active_ports} carry ${fabric_active_gbps} Gb/s.",
			},
		},
	}
}

// FabricBandwidthPerGPU compares active east/west bandwidth per GPU against
// a floor, off by default. It catches what [FabricPorts] cannot: a rail that
// trained below its rate, or a node short of rails. It is a separate check
// so an unreadable GPU count leaves the port check evaluating.
func FabricBandwidthPerGPU() health.CheckDefinition {
	return health.CheckDefinition{
		ID:          "ib_fabric_bandwidth_per_gpu",
		Name:        "InfiniBand Fabric Bandwidth per GPU",
		Description: "Verifies the active east/west compute-fabric bandwidth (the sum of the negotiated rates of the ACTIVE, linked-up east/west ports) averaged over the node's GPUs is at least min_fabric_gbps_per_gpu. Off by default (0); set the floor to the platform's per-GPU rail bandwidth to catch rails that trained below their rate. Fails CRITICAL when below the floor.",
		Category:    health.InfiniBand,

		RequiredSignals: []string{
			SignalFabricActiveGbps,
			SignalFabricGPUCount,
			SignalFabricActiveGbpsPerGPU,
		},

		ExecutionClass:    health.Passive,
		ExecutionContexts: []health.ExecutionContext{health.OperatorInfra, health.TenantGuest},
		SchedulingCadence: health.Continuous,
		Architectures:     slices.Clone(fabricArchitectures),

		ConditionScope:    health.ClusterScope,
		Provenance:        health.NVIDIA,
		MaturityLevel:     health.Experimental,
		RecommendedAction: fabricAction(),

		Thresholds: map[string]health.ThresholdSpec{
			"min_fabric_gbps_per_gpu": {
				Value:     float64(0),
				ValueType: health.ThresholdFloat64,
				ValueMin:  float64(0),
				Category:  health.DefaultThreshold,
				// FIXME: Slava: confirm the reference-architecture figures
				// before turning the floor on per architecture.
				Description: "Minimum active east/west bandwidth per GPU, in Gb/s. 0 (the default) disables the check. The reference architectures provide one rail per GPU: 400 on GB200 and HGX B200 (ConnectX-7), 800 on GB300 and HGX B300 (ConnectX-8), 1600 on Vera Rubin (ConnectX-9). Set a little below the rail rate to allow rounding.",
				Unit:        "Gb/s",
			},
		},

		Rules: []health.Rule{
			{
				Expression: "min_fabric_gbps_per_gpu > 0.0 && fabric_active_gbps_per_gpu < min_fabric_gbps_per_gpu",
				Severity:   health.Critical,
				Message:    "Active east/west bandwidth is ${fabric_active_gbps_per_gpu} Gb/s per GPU (${fabric_active_gbps} Gb/s over ${fabric_gpu_count} GPUs), below ${min_fabric_gbps_per_gpu}.",
			},
		},
	}
}
