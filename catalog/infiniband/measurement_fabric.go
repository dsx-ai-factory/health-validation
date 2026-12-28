// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package infiniband

import (
	"slices"

	"github.com/dsx-ai-factory/health-validation/catalog/health"
)

// Fabric signal field names, the keys CEL rules and RequiredSignals use.
// An InfiniBand port is named "<device>/<port>", as
// [PortMeasurement.EntityID]; an Ethernet uplink "<device>/<phys_port_name>",
// which does not change with its RDMA port mapping.
const (
	// SignalFabricPorts lists every east/west port, down ports included.
	SignalFabricPorts = "fabric_ports"
	// SignalFabricActivePorts lists the east/west ports that are ACTIVE
	// with their physical link up.
	SignalFabricActivePorts = "fabric_active_ports"
	// SignalFabricDownPorts lists the east/west ports confirmed down. A
	// port whose state could not be read is in neither list.
	SignalFabricDownPorts = "fabric_down_ports"
	// SignalFabricHCATypes lists the distinct physical HCA types contributing
	// east/west ports, including ports whose link is down.
	SignalFabricHCATypes = "fabric_hca_types"
	// SignalFabricLinkLayers is the sorted set of distinct link layers the
	// east/west ports report.
	SignalFabricLinkLayers         = "fabric_link_layers"
	SignalFabricPortLinkLayers     = "fabric_port_link_layers"
	SignalFabricPortStates         = "fabric_port_states"
	SignalFabricPortPhysicalStates = "fabric_port_physical_states"
	SignalFabricPortRatesGbps      = "fabric_port_rates_gbps"
	// SignalFabricPortBoardIDs reports board IDs when the source supplies them.
	SignalFabricPortBoardIDs = "fabric_port_board_ids"
	// SignalFabricExcludedDevices maps each NVIDIA RDMA device, or port the
	// config excludes, left out of the east/west set to the reason.
	SignalFabricExcludedDevices = "fabric_excluded_devices"
	// SignalFabricVFParents maps resolved RDMA VFs to their parent PCI address.
	SignalFabricVFParents = "fabric_vf_parents"
	// SignalFabricActiveGbps is the sum of the negotiated rates of the
	// active east/west ports. Down ports contribute nothing.
	SignalFabricActiveGbps = "fabric_active_gbps"
	// SignalFabricGPUCount is the node's GPU count, the divisor of the
	// per-GPU average.
	SignalFabricGPUCount         = "fabric_gpu_count"
	SignalFabricActiveGbpsPerGPU = "fabric_active_gbps_per_gpu"
)

var fabricMeasurementSignals = []string{
	SignalFabricPorts,
	SignalFabricActivePorts,
	SignalFabricDownPorts,
	SignalFabricHCATypes,
	SignalFabricLinkLayers,
	SignalFabricPortLinkLayers,
	SignalFabricPortStates,
	SignalFabricPortPhysicalStates,
	SignalFabricPortRatesGbps,
	SignalFabricPortBoardIDs,
	SignalFabricExcludedDevices,
	SignalFabricVFParents,
	SignalFabricActiveGbps,
	SignalFabricGPUCount,
	SignalFabricActiveGbpsPerGPU,
}

// FabricMeasurementSignals lists every signal a FabricMeasurement carries.
// The returned slice is a copy.
func FabricMeasurementSignals() []string { return slices.Clone(fabricMeasurementSignals) }

// FabricMeasurement describes the node's east/west ports:
// which were classified east/west and why (see [ClassifyDevice]), their
// link layers, states and rates, and the active bandwidth in total and per
// GPU. It is node-wide, so it carries no entity identity.
type FabricMeasurement struct {
	Ports              []string           `json:"fabric_ports"`
	ActivePorts        []string           `json:"fabric_active_ports"`
	DownPorts          []string           `json:"fabric_down_ports"`
	HCATypes           []string           `json:"fabric_hca_types"`
	LinkLayers         []string           `json:"fabric_link_layers"`
	PortLinkLayers     map[string]string  `json:"fabric_port_link_layers"`
	PortStates         map[string]string  `json:"fabric_port_states"`
	PortPhysicalStates map[string]string  `json:"fabric_port_physical_states"`
	PortRatesGbps      map[string]float64 `json:"fabric_port_rates_gbps"`
	PortBoardIDs       map[string]string  `json:"fabric_port_board_ids"`
	ExcludedDevices    map[string]string  `json:"fabric_excluded_devices"`
	VFParents          map[string]string  `json:"fabric_vf_parents"`
	errors             []health.ErroredMeasurement
	ActiveGbps         float64 `json:"fabric_active_gbps"`
	ActiveGbpsPerGPU   float64 `json:"fabric_active_gbps_per_gpu"`
	GPUCount           int64   `json:"fabric_gpu_count"`
}

// ErroredFabric returns a FabricMeasurement whose failedSignals (every
// signal when none are named) carry err, for a node whose east/west set
// could not be established at all.
func ErroredFabric(err error, failedSignals ...string) FabricMeasurement {
	if len(failedSignals) == 0 {
		failedSignals = fabricMeasurementSignals
	}
	var m FabricMeasurement
	m.AddError(err, failedSignals...)
	return m
}

// AddError appends one collection-failure entry to the measurement.
func (m *FabricMeasurement) AddError(err error, failedSignals ...string) {
	m.errors = append(m.errors, health.NewErroredMeasurement(err, failedSignals...))
}

// Category implements [health.Measurement].
func (FabricMeasurement) Category() health.Category { return health.InfiniBand }

// Errors implements [health.Measurement].
func (m FabricMeasurement) Errors() []health.ErroredMeasurement { return m.errors }
