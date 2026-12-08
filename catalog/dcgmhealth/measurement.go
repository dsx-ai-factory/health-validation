// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package dcgmhealth defines the checks that evaluate DCGM passive-health
// reports, one check per health system, and the per-GPU measurements they read.
// A measurement belongs to one category, so the NVLink and PCIe systems each
// have their own measurement type and the remaining systems share the GPU one.
package dcgmhealth

import (
	"github.com/dsx-ai-factory/health-validation/catalog/health"
)

// Signal names. They are prefixed with dcgm_ because signal names must be
// unique within a category and the GPU category already uses gpu_id.
const (
	SignalGPUID      = "dcgm_gpu_id"
	SignalPCIAddress = "dcgm_pci_address"

	SignalPCIeResult       = "dcgm_pcie_result"
	SignalPCIeIncidents    = "dcgm_pcie_incidents"
	SignalNVLinkResult     = "dcgm_nvlink_result"
	SignalNVLinkIncidents  = "dcgm_nvlink_incidents"
	SignalMemoryResult     = "dcgm_memory_result"
	SignalMemoryIncidents  = "dcgm_memory_incidents"
	SignalInfoROMResult    = "dcgm_inforom_result"
	SignalInfoROMIncidents = "dcgm_inforom_incidents"
	SignalThermalResult    = "dcgm_thermal_result"
	SignalThermalIncidents = "dcgm_thermal_incidents"
	SignalPowerResult      = "dcgm_power_result"
	SignalPowerIncidents   = "dcgm_power_incidents"
	SignalDriverResult     = "dcgm_driver_result"
	SignalDriverIncidents  = "dcgm_driver_incidents"

	SignalPCIeCodes    = "dcgm_pcie_codes"
	SignalNVLinkCodes  = "dcgm_nvlink_codes"
	SignalMemoryCodes  = "dcgm_memory_codes"
	SignalInfoROMCodes = "dcgm_inforom_codes"
	SignalThermalCodes = "dcgm_thermal_codes"
	SignalPowerCodes   = "dcgm_power_codes"
	SignalDriverCodes  = "dcgm_driver_codes"

	// SignalUnknownCodes holds the codes of a measurement's systems that no
	// check covers.
	SignalUnknownCodes = "dcgm_unknown_codes"
)

// DCGM's native health results, as carried by the collect report.
const (
	ResultPass int64 = 0
	ResultWarn int64 = 10
	ResultFail int64 = 20

	// ResultInsufficientHistory is not a DCGM result. An adapter sets it for a
	// system that needs sample history and is still within the watch warm-up
	// grace period, and for which it found no fault, so an empty report is not
	// read as a PASS.
	ResultInsufficientHistory int64 = -1

	// ResultUnevaluated is not a DCGM result either. An adapter sets it for a
	// system the hostengine accepts a watch for without evaluating it, because
	// the hostengine predates the system (see [Unevaluated]), and for which it
	// found no fault, so an empty report is not read as a PASS.
	ResultUnevaluated int64 = -2
)

// System is one DCGM health system.
type System string

const (
	SystemPCIe    System = "pcie"
	SystemNVLink  System = "nvlink"
	SystemMemory  System = "memory"
	SystemInfoROM System = "inforom"
	SystemThermal System = "thermal"
	SystemPower   System = "power"
	SystemDriver  System = "driver"
)

// Measurement is the DCGM passive-health result of one GPU for the systems of
// one category. Each *Result field holds the worst native result DCGM reported
// for a system, each *Codes field the worst result per DCGM error code (only
// WARN or FAIL), and each *Incidents field the messages behind it, one per line.
//
// An adapter that could not read a system calls AddError naming that system's
// signals, so only the check for that system reports the failure.
type Measurement interface {
	health.Measurement
	// Set records a system's result, the worst result per error code it
	// reported, and its incidents. A system the measurement's category does not
	// carry is ignored.
	Set(system System, result int64, codes map[int64]int64, incidents string)
	// AddError appends one collection failure naming the signals it affects.
	AddError(err error, failedSignals ...string)
	// SetEntityKey overrides the entity key, for a failure no one GPU owns: pass
	// [health.SourceEntity] together with every signal marked failed.
	SetEntityKey(key health.EntityKey)
	// Value returns the measurement in the form evaluation takes.
	Value() health.Measurement
}

// base holds what every measurement type shares.
type base struct {
	key    health.EntityKey
	errors []health.ErroredMeasurement
}

// split keeps the codes some check covers for system and returns the others,
// which are the catch-all's.
func split(system System, codes map[int64]int64) (checked, unknown map[int64]int64) {
	checked, unknown = map[int64]int64{}, map[int64]int64{}
	for number, result := range codes {
		switch {
		case xidCodes[number]:
		case covered(system, number):
			checked[number] = result
		default:
			unknown[number] = result
		}
	}
	return checked, unknown
}

// merge adds the codes in extra to into, keeping the worst result per code.
func merge(into, extra map[int64]int64) {
	for number, result := range extra {
		into[number] = max(into[number], result)
	}
}

func (b *base) AddError(err error, failedSignals ...string) {
	b.errors = append(b.errors, health.NewErroredMeasurement(err, failedSignals...))
}

func (b *base) SetEntityKey(key health.EntityKey) { b.key = key }

// Errors implements [health.Measurement].
func (b base) Errors() []health.ErroredMeasurement { return b.errors }

// entityKey is the declared key, else the GPU's UUID. A GPU whose UUID is
// unknown is keyed by its PCI address as a provisional entity, which may only
// report a collection failure.
func (b base) entityKey(uuid, pci string) health.EntityKey {
	switch {
	case b.key != health.EntityKey{}:
		return b.key
	case uuid != "":
		return health.VerifiedEntity(uuid)
	case pci != "":
		return health.ProvisionalEntity("dcgm", pci)
	}
	return health.EntityKey{}
}

// GPUMeasurement carries the memory, InfoROM, thermal, power and driver systems.
type GPUMeasurement struct {
	MemoryCodes      map[int64]int64 `json:"dcgm_memory_codes"`
	InfoROMCodes     map[int64]int64 `json:"dcgm_inforom_codes"`
	ThermalCodes     map[int64]int64 `json:"dcgm_thermal_codes"`
	PowerCodes       map[int64]int64 `json:"dcgm_power_codes"`
	DriverCodes      map[int64]int64 `json:"dcgm_driver_codes"`
	UnknownCodes     map[int64]int64 `json:"dcgm_unknown_codes"`
	PowerIncidents   string          `json:"dcgm_power_incidents"`
	GPUID            string          `json:"dcgm_gpu_id"`
	PCIAddress       string          `json:"dcgm_pci_address"`
	MemoryIncidents  string          `json:"dcgm_memory_incidents"`
	InfoROMIncidents string          `json:"dcgm_inforom_incidents"`
	ThermalIncidents string          `json:"dcgm_thermal_incidents"`
	DriverIncidents  string          `json:"dcgm_driver_incidents"`
	base
	MemoryResult  int64 `json:"dcgm_memory_result"`
	InfoROMResult int64 `json:"dcgm_inforom_result"`
	ThermalResult int64 `json:"dcgm_thermal_result"`
	PowerResult   int64 `json:"dcgm_power_result"`
	DriverResult  int64 `json:"dcgm_driver_result"`
}

func (GPUMeasurement) Category() health.Category { return health.GPU }
func (m GPUMeasurement) EntityID() string        { return m.GPUID }
func (m GPUMeasurement) EntityKey() health.EntityKey {
	return m.entityKey(m.GPUID, m.PCIAddress)
}
func (m *GPUMeasurement) Value() health.Measurement { return *m }

func (m *GPUMeasurement) Set(system System, result int64, codes map[int64]int64, incidents string) {
	checked, unknown := split(system, codes)
	switch system {
	case SystemMemory:
		m.MemoryResult, m.MemoryCodes, m.MemoryIncidents = result, checked, incidents
	case SystemInfoROM:
		m.InfoROMResult, m.InfoROMCodes, m.InfoROMIncidents = result, checked, incidents
	case SystemThermal:
		m.ThermalResult, m.ThermalCodes, m.ThermalIncidents = result, checked, incidents
	case SystemPower:
		m.PowerResult, m.PowerCodes, m.PowerIncidents = result, checked, incidents
	case SystemDriver:
		m.DriverResult, m.DriverCodes, m.DriverIncidents = result, checked, incidents
	default:
		return
	}
	merge(m.UnknownCodes, unknown)
}

// NVLinkMeasurement carries the NVLink system.
type NVLinkMeasurement struct {
	NVLinkCodes     map[int64]int64 `json:"dcgm_nvlink_codes"`
	UnknownCodes    map[int64]int64 `json:"dcgm_unknown_codes"`
	GPUID           string          `json:"dcgm_gpu_id"`
	PCIAddress      string          `json:"dcgm_pci_address"`
	NVLinkIncidents string          `json:"dcgm_nvlink_incidents"`
	base
	NVLinkResult int64 `json:"dcgm_nvlink_result"`
}

func (NVLinkMeasurement) Category() health.Category { return health.NVLink }
func (m NVLinkMeasurement) EntityID() string        { return m.GPUID }
func (m NVLinkMeasurement) EntityKey() health.EntityKey {
	return m.entityKey(m.GPUID, m.PCIAddress)
}
func (m *NVLinkMeasurement) Value() health.Measurement { return *m }

func (m *NVLinkMeasurement) Set(system System, result int64, codes map[int64]int64, incidents string) {
	if system == SystemNVLink {
		checked, unknown := split(system, codes)
		m.NVLinkResult, m.NVLinkCodes, m.NVLinkIncidents = result, checked, incidents
		merge(m.UnknownCodes, unknown)
	}
}

// PCIeMeasurement carries the PCIe system.
type PCIeMeasurement struct {
	PCIeCodes     map[int64]int64 `json:"dcgm_pcie_codes"`
	UnknownCodes  map[int64]int64 `json:"dcgm_unknown_codes"`
	GPUID         string          `json:"dcgm_gpu_id"`
	PCIAddress    string          `json:"dcgm_pci_address"`
	PCIeIncidents string          `json:"dcgm_pcie_incidents"`
	base
	PCIeResult int64 `json:"dcgm_pcie_result"`
}

func (PCIeMeasurement) Category() health.Category { return health.PCIe }
func (m PCIeMeasurement) EntityID() string        { return m.GPUID }
func (m PCIeMeasurement) EntityKey() health.EntityKey {
	return m.entityKey(m.GPUID, m.PCIAddress)
}
func (m *PCIeMeasurement) Value() health.Measurement { return *m }

func (m *PCIeMeasurement) Set(system System, result int64, codes map[int64]int64, incidents string) {
	if system == SystemPCIe {
		checked, unknown := split(system, codes)
		m.PCIeResult, m.PCIeCodes, m.PCIeIncidents = result, checked, incidents
		merge(m.UnknownCodes, unknown)
	}
}

// New returns an empty measurement of category for the GPU, or nil when no
// DCGM health system belongs to category.
func New(category health.Category, uuid, pciAddress string) Measurement {
	switch category {
	case health.GPU:
		return &GPUMeasurement{
			GPUID: uuid, PCIAddress: pciAddress, UnknownCodes: map[int64]int64{},
			MemoryCodes: map[int64]int64{}, InfoROMCodes: map[int64]int64{}, ThermalCodes: map[int64]int64{}, PowerCodes: map[int64]int64{}, DriverCodes: map[int64]int64{},
		}
	case health.NVLink:
		return &NVLinkMeasurement{GPUID: uuid, PCIAddress: pciAddress, NVLinkCodes: map[int64]int64{}, UnknownCodes: map[int64]int64{}}
	case health.PCIe:
		return &PCIeMeasurement{GPUID: uuid, PCIAddress: pciAddress, PCIeCodes: map[int64]int64{}, UnknownCodes: map[int64]int64{}}
	}
	return nil
}

// Errored returns a measurement of category with every signal marked failed,
// for a GPU whose whole report failed.
func Errored(category health.Category, uuid, pciAddress string, err error) Measurement {
	m := New(category, uuid, pciAddress)
	m.AddError(err, MeasurementSignals(category)...)
	return m
}

// Categories lists the categories that carry DCGM health systems.
func Categories() []health.Category {
	return []health.Category{health.GPU, health.NVLink, health.PCIe}
}

// SystemsFor lists the systems whose checks live in category.
func SystemsFor(category health.Category) []System {
	var out []System
	for _, s := range systems {
		if s.category == category {
			out = append(out, s.id)
		}
	}
	return out
}

// NeedsHistory reports whether a system's result depends on sample history, so
// that an empty report soon after the watch started does not show it is healthy.
func NeedsHistory(id System) bool { return systemOf(id).history }

// SystemSignals lists the signals one system's failure makes untrustworthy: its
// own, and the category's unknown-code signal, which carries codes from every
// system.
func SystemSignals(id System) []string {
	s := systemOf(id)
	if s.id == "" {
		return nil
	}
	return []string{s.result, s.codes, s.incidents, SignalUnknownCodes}
}

// MeasurementSignals lists every signal the measurement of category carries.
func MeasurementSignals(category health.Category) []string {
	out := []string{SignalGPUID, SignalPCIAddress, SignalUnknownCodes}
	for _, id := range SystemsFor(category) {
		out = append(out, SystemSignals(id)[:3]...)
	}
	return out
}
