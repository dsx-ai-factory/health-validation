// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package collectadapters

import (
	"errors"
	"fmt"
	"maps"
	"slices"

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
	ibsignals.BoardID.ID(): infiniband.FabricMeasurementSignals(),
	ibsignals.HCAType.ID(): infiniband.FabricMeasurementSignals(),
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

// fabricLinkLayers are the link layers a compute-fabric port may report.
var fabricLinkLayers = []string{"InfiniBand", "Ethernet"}

// deviceIdentity is what the sysfs source reported about one HCA.
type deviceIdentity struct {
	err              error
	boardID, hcaType string
}

// buildFabric joins the port measurements with each device's identity into
// the node's fabric measurement. Anything unread (a device's identity, an
// east/west device's ports, a port's state, rate, or link layer) fails the
// signals it would have decided. A nil gpuCount fails the per-GPU average
// only.
func buildFabric(measurements []health.Measurement, obs []*observation.Observation, gpuCount GPUCounter) infiniband.FabricMeasurement {
	devices := make(map[string]*deviceIdentity)
	for _, o := range obs {
		device := o.GetTarget().GetInfiniBandDevice().GetName()
		if device == "" || (o.GetSignalId() != ibsignals.BoardID.ID() && o.GetSignalId() != ibsignals.HCAType.ID()) {
			continue
		}
		id := devices[device]
		if id == nil {
			id = &deviceIdentity{}
			devices[device] = id
		}
		switch {
		case o.GetValue() != nil:
			if o.GetSignalId() == ibsignals.BoardID.ID() {
				id.boardID = o.GetValue().GetStringValue()
			} else {
				id.hcaType = o.GetValue().GetStringValue()
			}
		case id.err == nil:
			id.err = fmt.Errorf("%s: %s", o.GetSignalId(), describeOutcome(o))
		}
	}

	byDevice := make(map[string][]infiniband.PortMeasurement)
	for _, m := range measurements {
		port, ok := m.(infiniband.PortMeasurement)
		if !ok {
			continue
		}
		if port.Device == "" {
			// No port could be read at all: the whole set is unknown.
			return infiniband.ErroredFabric(firstError(port.Errors(), errors.New("no InfiniBand port was read")))
		}
		byDevice[port.Device] = append(byDevice[port.Device], port)
	}

	fabric := infiniband.FabricMeasurement{
		Ports: []string{}, ActivePorts: []string{}, DownPorts: []string{}, LinkLayers: []string{},
		PortLinkLayers: map[string]string{}, PortStates: map[string]string{}, PortPhysicalStates: map[string]string{},
		PortRatesGbps: map[string]float64{}, PortBoardIDs: map[string]string{}, ExcludedDevices: map[string]string{},
	}
	names := slices.Sorted(maps.Keys(devices))
	for device := range byDevice {
		if _, known := devices[device]; !known {
			names = append(names, device)
		}
	}
	slices.Sort(names)
	layers := make(map[string]bool)
	blueFieldOnly := len(names) > 0
	for _, device := range names {
		id := devices[device]
		if id == nil {
			id = &deviceIdentity{err: errors.New("board ID and hca_type were not collected")}
		}
		role, reason := infiniband.ClassifyDevice(id.boardID, id.hcaType)
		if role != infiniband.RoleBlueField {
			blueFieldOnly = false
		}
		switch role {
		case infiniband.RoleUnknown:
			fabric.AddError(fmt.Errorf("device %s cannot be classified: %w", device, cmpErr(id.err, errors.New(reason))), identityDerived...)
			continue
		case infiniband.RoleEastWest:
		default:
			fabric.ExcludedDevices[device] = reason
			continue
		}
		ports := byDevice[device]
		if len(ports) == 0 {
			fabric.AddError(fmt.Errorf("east/west device %s: no port was observed", device), identityDerived...)
			continue
		}
		for _, port := range ports {
			if port.Port == 0 {
				fabric.AddError(fmt.Errorf("east/west device %s: %w", device, firstError(port.Errors(), errors.New("ports unreadable"))), identityDerived...)
				continue
			}
			addFabricPort(&fabric, port, id.boardID, layers)
		}
	}
	fabric.LinkLayers = slices.Sorted(maps.Keys(layers))
	slices.Sort(fabric.Ports)
	slices.Sort(fabric.ActivePorts)
	slices.Sort(fabric.DownPorts)
	if blueFieldOnly && len(fabric.Ports) == 0 {
		fabric.AddError(errors.New("every NVIDIA RDMA device is a BlueField; an east/west fabric over BlueField is not supported"), identityDerived...)
	}

	switch count, err := countGPUs(gpuCount); {
	case err != nil:
		fabric.AddError(fmt.Errorf("GPU count: %w", err), infiniband.SignalFabricGPUCount, infiniband.SignalFabricActiveGbpsPerGPU)
	case count <= 0:
		fabric.GPUCount = count
		fabric.AddError(errors.New("no GPU was enumerated, so bandwidth per GPU is undefined"), infiniband.SignalFabricActiveGbpsPerGPU)
	default:
		fabric.GPUCount = count
		fabric.ActiveGbpsPerGPU = fabric.ActiveGbps / float64(count)
	}
	return fabric
}

// addFabricPort records one east/west port, carrying each unreadable port
// field onto the fabric signals it would have decided.
func addFabricPort(fabric *infiniband.FabricMeasurement, port infiniband.PortMeasurement, boardID string, layers map[string]bool) {
	key := port.EntityID()
	fabric.Ports = append(fabric.Ports, key)
	fabric.PortBoardIDs[key] = boardID
	failed := make(map[string]error)
	for _, e := range port.Errors() {
		for _, signal := range e.FailedSignals() {
			if failed[signal] == nil {
				failed[signal] = e.Err()
			}
		}
	}
	portErr := func(signal string) error { return fmt.Errorf("port %s: %s: %w", key, signal, failed[signal]) }

	stateErr := cmpErr(failed[infiniband.SignalIBState], failed[infiniband.SignalIBPhysicalState])
	switch {
	case stateErr != nil:
		signal := infiniband.SignalIBState
		if failed[signal] == nil {
			signal = infiniband.SignalIBPhysicalState
		}
		fabric.AddError(portErr(signal), stateDerived...)
	case port.State == "ACTIVE" && port.PhysicalState == "LinkUp":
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
		fabric.AddError(portErr(infiniband.SignalIBRateGbps), infiniband.SignalFabricPortRatesGbps, infiniband.SignalFabricActiveGbps, infiniband.SignalFabricActiveGbpsPerGPU)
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
