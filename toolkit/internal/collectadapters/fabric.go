// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package collectadapters

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/dsx-ai-factory/health-validation/catalog/health"
	"github.com/dsx-ai-factory/health-validation/catalog/infiniband"
	"github.com/dsx-ai-factory/health-validation/collect/observation"
	ibsignals "github.com/dsx-ai-factory/health-validation/collect/signals/infiniband"
)

// GPUCounter reports the node's GPU count, the divisor of the fabric
// measurement's per-GPU average. The stock CLI reads it from the GPU
// inventory architecture discovery already took this cycle.
type GPUCounter func() (int64, error)

// fabricFeeds are the fabric measurement fields each collect signal
// decides, so the bridge requests a signal only when a runnable check reads
// a field it feeds. Device identity gates the whole set.
var fabricFeeds = map[string][]string{
	ibsignals.PhysicalFunctionPCIAddress.ID(): {infiniband.SignalFabricVFParents},
	ibsignals.BoardID.ID():                    infiniband.FabricMeasurementSignals(),
	ibsignals.HCAType.ID():                    infiniband.FabricMeasurementSignals(),
	ibsignals.PhysicalPort.ID():               infiniband.FabricMeasurementSignals(),
	ibsignals.StateName.ID(): {
		infiniband.SignalFabricPortStates, infiniband.SignalFabricActivePorts, infiniband.SignalFabricDownPorts,
		infiniband.SignalFabricActiveGbps, infiniband.SignalFabricActiveGbpsPerGPU,
	},
	ibsignals.PhysicalStateName.ID(): {
		infiniband.SignalFabricPortPhysicalStates, infiniband.SignalFabricActivePorts, infiniband.SignalFabricDownPorts,
		infiniband.SignalFabricActiveGbps, infiniband.SignalFabricActiveGbpsPerGPU,
	},
	ibsignals.RateGbps.ID():  {infiniband.SignalFabricPortRatesGbps, infiniband.SignalFabricActiveGbps, infiniband.SignalFabricActiveGbpsPerGPU},
	ibsignals.LinkLayer.ID(): {infiniband.SignalFabricPortLinkLayers, infiniband.SignalFabricLinkLayers},
}

// Signals a port's state decides; an unreadable state fails them all.
var stateDerived = []string{
	infiniband.SignalFabricActivePorts, infiniband.SignalFabricDownPorts,
	infiniband.SignalFabricActiveGbps, infiniband.SignalFabricActiveGbpsPerGPU,
}

// Signals a device's identity decides: everything but the GPU count.
var identityDerived = slices.DeleteFunc(infiniband.FabricMeasurementSignals(), func(s string) bool {
	return s == infiniband.SignalFabricGPUCount
})

// portFieldNames words a port signal for a collection-failure message.
var portFieldNames = map[string]string{
	infiniband.SignalIBState:         "state",
	infiniband.SignalIBPhysicalState: "physical state",
	infiniband.SignalIBRateGbps:      "rate",
	infiniband.SignalIBLinkLayer:     "link layer",
}

// fabricLinkLayers are the link layers an east/west port may report.
var fabricLinkLayers = []string{"InfiniBand", "Ethernet"}

// deviceIdentity is what the sysfs source reported about one HCA.
type deviceIdentity struct {
	err, boardErr               error
	physicalDevice              *observation.Observation
	physicalPorts               map[int64]*observation.Observation
	boardID, hcaType, parentPCI string
}

func fabricDevices(obs []*observation.Observation) (map[string]*deviceIdentity, error) {
	var inventoryErr error
	devices := make(map[string]*deviceIdentity)
	for _, o := range obs {
		signal := o.GetSignalId()
		if signal != ibsignals.BoardID.ID() && signal != ibsignals.HCAType.ID() && signal != ibsignals.PhysicalPort.ID() && signal != ibsignals.PhysicalFunctionPCIAddress.ID() {
			continue
		}
		if signal == ibsignals.PhysicalPort.ID() && o.GetTarget() == nil && o.GetCollectionError() != nil {
			inventoryErr = errors.Join(inventoryErr, errors.New(describeOutcome(o)))
			continue
		}
		device := o.GetTarget().GetInfiniBandDevice().GetName()
		port := o.GetTarget().GetInfiniBandPort()
		if port != nil {
			device = port.GetDevice().GetName()
		}
		if device == "" {
			continue
		}
		id := devices[device]
		if id == nil {
			id = &deviceIdentity{physicalPorts: make(map[int64]*observation.Observation)}
			devices[device] = id
		}
		switch {
		case signal == ibsignals.PhysicalPort.ID():
			if port == nil {
				id.physicalDevice = o
			} else {
				id.physicalPorts[int64(port.GetPort())] = o
			}
		case signal == ibsignals.PhysicalFunctionPCIAddress.ID():
			id.parentPCI = o.GetValue().GetStringValue()
		case signal == ibsignals.BoardID.ID():
			if o.GetCollectionError() != nil {
				id.boardErr = fmt.Errorf("%s: %s", signal, describeOutcome(o))
			}
			id.boardID = o.GetValue().GetStringValue()
		case o.GetValue() == nil:
			id.err = fmt.Errorf("%s: %s", signal, describeOutcome(o))
		default:
			id.hcaType = strings.TrimSpace(o.GetValue().GetStringValue())
		}
	}
	return devices, inventoryErr
}

// buildFabric aggregates the physical ports reported by the sensor.
func buildFabric(measurements []health.Measurement, obs []*observation.Observation, gpuCount GPUCounter, excludedPorts []string) infiniband.FabricMeasurement {
	devices, inventoryErr := fabricDevices(obs)
	byDevice := make(map[string]map[int64]infiniband.PortMeasurement)
	for _, m := range measurements {
		port, ok := m.(infiniband.PortMeasurement)
		if !ok {
			continue
		}
		if port.Device == "" {
			// No port could be read at all: the whole set is unknown.
			return infiniband.ErroredFabric(firstError(port.Errors(), errors.New("no RDMA port was read")))
		}
		if byDevice[port.Device] == nil {
			byDevice[port.Device] = make(map[int64]infiniband.PortMeasurement)
		}
		byDevice[port.Device][port.Port] = port
	}

	fabric := infiniband.FabricMeasurement{
		Ports: []string{}, ActivePorts: []string{}, DownPorts: []string{}, LinkLayers: []string{},
		PortLinkLayers: map[string]string{}, PortStates: map[string]string{}, PortPhysicalStates: map[string]string{},
		PortRatesGbps: map[string]float64{}, PortBoardIDs: map[string]string{}, ExcludedDevices: map[string]string{}, VFParents: map[string]string{},
	}
	if inventoryErr != nil {
		fabric.AddError(inventoryErr, identityDerived...)
	}
	names := slices.Sorted(maps.Keys(devices))
	for device := range byDevice {
		if _, known := devices[device]; !known {
			names = append(names, device)
		}
	}
	slices.Sort(names)
	hcaTypes := make(map[string]bool)
	layers := make(map[string]bool)
	type physicalPort struct {
		// labels holds label and the label each later RDMA alias gives the port.
		labels                          []string
		device, label, boardID, hcaType string
		port                            infiniband.PortMeasurement
	}
	ports := make(map[string]physicalPort)
	aliases := make(map[string]string)
	for _, device := range names {
		id := devices[device]
		if id == nil {
			id = &deviceIdentity{err: errors.New("hca_type was not collected")}
		}
		if absence := id.physicalDevice.GetNoValue(); absence != nil && absence.GetReason() == observation.NoValueReasonNoTargets {
			if id.parentPCI != "" {
				fabric.VFParents[device] = id.parentPCI
			}
			continue
		}
		role, reason := infiniband.ClassifyDevice(id.boardID, id.hcaType)
		if role == infiniband.RoleVirtualFunction {
			if inventoryErr == nil {
				fabric.AddError(fmt.Errorf("device %s is a virtual function, and the sensor reported no physical port for it", device), identityDerived...)
			}
			continue
		}
		if role == infiniband.RoleBoardUnknown && id.boardErr != nil {
			// The PSID was not read, so the board may be east/west. An
			// empty PSID is excluded below.
			fabric.AddError(fmt.Errorf("device %s: PSID unreadable, so its role cannot be determined: %w", device, id.boardErr), identityDerived...)
			continue
		}
		if role != infiniband.RoleEastWest {
			if id.err != nil {
				reason = id.err.Error()
			}
			fabric.ExcludedDevices[device] = reason
			continue
		}
		if id.physicalDevice.GetCollectionError() != nil {
			fabric.AddError(fmt.Errorf("device %s: %s", device, describeOutcome(id.physicalDevice)), identityDerived...)
			continue
		}
		ethernet := id.physicalDevice.GetValue().GetEthernetUplinks()
		if len(id.physicalPorts) == 0 && len(ethernet.GetPorts()) == 0 {
			fabric.AddError(fmt.Errorf("east/west device %s: no physical port was reported", device), identityDerived...)
			continue
		}
		// The first RDMA name to expose a port labels it; names are sorted,
		// so the label does not depend on which alias a GID maps. A later
		// alias supplies only the RDMA port reading the first one lacked.
		record := func(key, label string, port infiniband.PortMeasurement) {
			first, seen := ports[key]
			if !seen {
				ports[key] = physicalPort{device: device, label: label, labels: []string{label}, boardID: id.boardID, hcaType: id.hcaType, port: port}
				return
			}
			aliases[device] = first.device
			first.labels = append(first.labels, label)
			if first.port.Port == 0 && port.Port != 0 {
				first.port = port
			}
			ports[key] = first
		}
		for _, number := range slices.Sorted(maps.Keys(id.physicalPorts)) {
			member := id.physicalPorts[number]
			if member.GetValue() == nil {
				fabric.AddError(fmt.Errorf("port %s/%d: cannot identify its physical port: %s", device, number, describeOutcome(member)), identityDerived...)
				continue
			}
			address, err := observation.CanonicalPCIAddress(member.GetValue().GetStringValue())
			if err != nil {
				fabric.AddError(fmt.Errorf("port %s/%d: cannot identify its physical port: %w", device, number, err), identityDerived...)
				continue
			}
			port, measured := byDevice[device][number]
			if !measured {
				fabric.AddError(fmt.Errorf("port %s/%d: its state and rate were not collected", device, number), identityDerived...)
				continue
			}
			record(fmt.Sprintf("pci/%s/%d", address, number), port.EntityID(), port)
		}
		if ethernet == nil {
			continue
		}
		for _, uplink := range ethernet.GetPorts() {
			if uplink.GetPhysPortName() == "" || uplink.GetNetdev() == "" {
				fabric.AddError(fmt.Errorf("physical Ethernet port on %s lacks a port or netdev name", device), identityDerived...)
				continue
			}
			address, err := observation.CanonicalPCIAddress(uplink.GetPciAddress())
			if err != nil {
				fabric.AddError(fmt.Errorf("device %s uplink %s: cannot identify its physical port: %w", device, uplink.GetNetdev(), err), identityDerived...)
				continue
			}
			port := ethernetPort(uplink)
			if number := uplink.GetRdmaPort(); number != 0 {
				measured, ok := byDevice[device][int64(number)]
				if !ok {
					fabric.AddError(fmt.Errorf("port %s/%d: its state and rate were not collected", device, number), identityDerived...)
					continue
				}
				port = measured
			}
			// A GID mapping can come and go, so the RDMA port number is not
			// part of the label an operator names in fabric_excluded_ports.
			record("ethernet/"+address+"/"+uplink.GetPhysPortName(), device+"/"+uplink.GetPhysPortName(), port)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(ports)) {
		p := ports[key]
		delete(aliases, p.device)
		if slices.ContainsFunc(p.labels, func(l string) bool { return slices.Contains(excludedPorts, l) }) {
			fabric.ExcludedDevices[p.label] = "listed in infiniband.fabric_excluded_ports"
			continue
		}
		hcaTypes[p.hcaType] = true
		addFabricPort(&fabric, p.port, p.label, p.boardID, layers)
	}
	for device, alias := range aliases {
		fabric.ExcludedDevices[device] = "physical ports reported under other RDMA names, including " + alias
	}
	fabric.HCATypes = slices.Sorted(maps.Keys(hcaTypes))
	fabric.LinkLayers = slices.Sorted(maps.Keys(layers))
	slices.Sort(fabric.Ports)
	slices.Sort(fabric.ActivePorts)
	slices.Sort(fabric.DownPorts)

	switch count, err := countGPUs(gpuCount); {
	case err != nil:
		fabric.AddError(fmt.Errorf("GPU count unavailable, so bandwidth per GPU is undefined: %w", err), infiniband.SignalFabricGPUCount, infiniband.SignalFabricActiveGbpsPerGPU)
	case count <= 0:
		fabric.GPUCount = count
		fabric.AddError(errors.New("no GPU was enumerated, so bandwidth per GPU is undefined"), infiniband.SignalFabricActiveGbpsPerGPU)
	default:
		fabric.GPUCount = count
		fabric.ActiveGbpsPerGPU = fabric.ActiveGbps / float64(count)
	}
	return fabric
}

// A physical netdev can have no GID, especially when down. In that case the
// fabric uses its carrier and negotiated speed.
func ethernetPort(uplink *observation.EthernetUplink) infiniband.PortMeasurement {
	p := infiniband.PortMeasurement{LinkLayer: "Ethernet"}
	switch {
	case uplink.Carrier == nil:
		p.AddError(fmt.Errorf("netdev %s: carrier unreadable", uplink.GetNetdev()), infiniband.SignalIBState, infiniband.SignalIBPhysicalState)
	case uplink.GetCarrier():
		p.State, p.PhysicalState = "ACTIVE", "LinkUp"
	default:
		p.State, p.PhysicalState = "DOWN", "LinkDown"
	}
	if uplink.SpeedMbps == nil {
		p.AddError(fmt.Errorf("netdev %s: speed unreadable or unknown", uplink.GetNetdev()), infiniband.SignalIBRateGbps)
	} else {
		p.RateGbps = float64(uplink.GetSpeedMbps()) / 1000
	}
	return p
}

// addFabricPort records one east/west port, carrying each unreadable port
// field onto the fabric signals it would have decided.
func addFabricPort(fabric *infiniband.FabricMeasurement, port infiniband.PortMeasurement, key, boardID string, layers map[string]bool) {
	fabric.Ports = append(fabric.Ports, key)
	if boardID != "" {
		fabric.PortBoardIDs[key] = boardID
	}
	failed := make(map[string]error)
	for _, e := range port.Errors() {
		for _, signal := range e.FailedSignals() {
			if failed[signal] == nil {
				failed[signal] = e.Err()
			}
		}
	}
	portErr := func(signal string) error {
		return fmt.Errorf("port %s: %s unreadable: %w", key, portFieldNames[signal], failed[signal])
	}

	active := port.State == "ACTIVE" && port.PhysicalState == "LinkUp"
	stateErr := cmpErr(failed[infiniband.SignalIBState], failed[infiniband.SignalIBPhysicalState])
	switch {
	case stateErr != nil:
		signal := infiniband.SignalIBState
		if failed[signal] == nil {
			signal = infiniband.SignalIBPhysicalState
		}
		fabric.AddError(portErr(signal), stateDerived...)
	case active:
		fabric.ActivePorts = append(fabric.ActivePorts, key)
		fabric.ActiveGbps += port.RateGbps
	default:
		fabric.DownPorts = append(fabric.DownPorts, key)
	}
	if failed[infiniband.SignalIBState] == nil {
		fabric.PortStates[key] = port.State
	}
	if failed[infiniband.SignalIBPhysicalState] == nil {
		fabric.PortPhysicalStates[key] = port.PhysicalState
	}

	if failed[infiniband.SignalIBRateGbps] != nil {
		signals := []string{infiniband.SignalFabricPortRatesGbps}
		if active || stateErr != nil {
			signals = append(signals, infiniband.SignalFabricActiveGbps, infiniband.SignalFabricActiveGbpsPerGPU)
		}
		fabric.AddError(portErr(infiniband.SignalIBRateGbps), signals...)
	} else {
		fabric.PortRatesGbps[key] = port.RateGbps
	}

	switch {
	case failed[infiniband.SignalIBLinkLayer] != nil:
		fabric.AddError(portErr(infiniband.SignalIBLinkLayer), infiniband.SignalFabricPortLinkLayers, infiniband.SignalFabricLinkLayers)
	case !slices.Contains(fabricLinkLayers, port.LinkLayer):
		fabric.PortLinkLayers[key] = port.LinkLayer
		fabric.AddError(fmt.Errorf("port %s: link layer %q is neither InfiniBand nor Ethernet", key, port.LinkLayer), infiniband.SignalFabricPortLinkLayers, infiniband.SignalFabricLinkLayers)
	default:
		fabric.PortLinkLayers[key] = port.LinkLayer
		layers[port.LinkLayer] = true
	}
}

func countGPUs(count GPUCounter) (int64, error) {
	if count == nil {
		return 0, errors.New("no GPU count source")
	}
	return count()
}

// firstError returns the first error among errs, or fallback.
func firstError(errs []health.ErroredMeasurement, fallback error) error {
	if len(errs) > 0 && errs[0].Err() != nil {
		return errs[0].Err()
	}
	return fallback
}

// describeOutcome words a failed or valueless device-identity observation.
func describeOutcome(o *observation.Observation) string {
	if failure := o.GetCollectionError(); failure != nil {
		msg := fmt.Sprintf("%s failed with %s", failure.GetOperation(), failure.GetCategory())
		if failure.GetDetail() != "" {
			msg += ": " + failure.GetDetail()
		}
		return msg
	}
	return fmt.Sprintf("no value (%s)", o.GetNoValue().GetReason())
}

// cmpErr returns the first non-nil error.
func cmpErr(a, b error) error {
	if a != nil {
		return a
	}
	return b
}
