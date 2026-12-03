// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package dcgmhealth

import "github.com/dsx-ai-factory/health-validation/catalog/health"

// code is one DCGM error code (DCGM_FR_*) a health system can raise. Each has
// its own check, so a consumer can tell which code fired and act on it alone.
type code struct {
	name   string
	desc   string
	system System
	action health.RecommendedAction
	number int64
}

func resetAndService() health.RecommendedAction {
	return health.Drain(health.RemediationActionResetGPU, health.RemediationActionServiceRequired)
}

// codes lists the codes DCGM's health watches raise, taken from dcgm_errors.h.
// A zero action leaves the generic drain ladder. The driver recovery codes
// mirror what gpu_xid_154 recommends for the same request, because the Xid is
// not logged when its line falls outside the journal window.
var codes = []code{
	{name: "pci_replay_rate", number: 3, system: SystemPCIe, desc: "the PCIe replay rate is unacceptable"},

	{name: "nvlink_error_threshold", number: 13, system: SystemNVLink, desc: "the NVLink error rate is unacceptable"},
	{name: "nvlink_down", number: 14, system: SystemNVLink, desc: "an NVLink is down"},
	{name: "nvlink_crc_error_threshold", number: 70, system: SystemNVLink, desc: "NVLink CRC errors exceed the threshold"},
	{name: "nvlink_error_critical", number: 71, system: SystemNVLink, desc: "an NVLink error occurred on a field that should always be 0"},
	{name: "nvlink_effective_ber_threshold", number: 119, system: SystemNVLink, desc: "the NVLink effective bit error rate exceeds the threshold"},
	{name: "nvlink_symbol_ber_threshold", number: 121, system: SystemNVLink, desc: "the NVLink symbol bit error rate exceeds the threshold"},

	{name: "volatile_dbe_detected", number: 4, system: SystemMemory, desc: "an uncorrectable volatile double-bit error was detected"},
	{name: "volatile_sbe_detected", number: 5, system: SystemMemory, desc: "the volatile single-bit error rate is unacceptable"},
	{name: "pending_page_retirements", number: 6, system: SystemMemory, desc: "page retirements are pending"},
	{name: "retired_pages_limit", number: 7, system: SystemMemory, desc: "the total of retired pages is unacceptable"},
	{name: "retired_pages_dbe_limit", number: 8, system: SystemMemory, desc: "the total of pages retired for uncorrectable errors is unacceptable"},
	{name: "row_remap_failure", number: 80, system: SystemMemory, desc: "row remapping failed"},
	{name: "dbe_pending_page_retirements", number: 83, system: SystemMemory, desc: "page retirements are pending after a double-bit error"},
	{name: "uncorrectable_row_remap", number: 84, system: SystemMemory, desc: "an uncorrectable row was remapped"},
	{name: "pending_row_remap", number: 85, system: SystemMemory, desc: "a row remap is pending"},
	{name: "sram_threshold", number: 118, system: SystemMemory, desc: "the SRAM error count exceeds the threshold"},
	{name: "uncorrectable_row_remap_limit", number: 132, system: SystemMemory, desc: "uncorrectable row remaps exceed the limit"},

	{name: "corrupt_inforom", number: 9, system: SystemInfoROM, desc: "the InfoROM is corrupt"},

	{name: "clocks_event_thermal", number: 10, system: SystemThermal, desc: "clocks are being reduced for thermal reasons"},
	{name: "thermal_violations", number: 40, system: SystemThermal, desc: "thermal violations were detected"},
	{name: "temp_violation", number: 42, system: SystemThermal, desc: "the temperature is too high"},

	{name: "power_unreadable", number: 11, system: SystemPower, desc: "power cannot be read"},
	{name: "clocks_event_power", number: 12, system: SystemPower, desc: "clocks are being reduced to meet the power limit"},

	{name: "gpu_recovery_reset", number: 125, system: SystemDriver, desc: "the driver requests a GPU reset", action: resetAndService()},
	{
		name: "gpu_recovery_reboot", number: 126, system: SystemDriver, desc: "the driver requests a reboot",
		action: health.Drain(health.RemediationActionRestartOS, health.RemediationActionServiceRequired),
	},
	{
		name: "gpu_recovery_drain_p2p", number: 127, system: SystemDriver, desc: "the driver requests that peer-to-peer traffic be drained",
		action: health.Drain(health.RemediationActionStopP2PTraffic, health.RemediationActionResetGPU, health.RemediationActionServiceRequired),
	},
	{name: "gpu_recovery_drain_reset", number: 128, system: SystemDriver, desc: "the driver requests a drain and reset", action: resetAndService()},
	{name: "gpu_recovery_imex_domain", number: 142, system: SystemDriver, desc: "the driver requests IMEX domain recovery"},
}

// xidCodes are codes that only repeat an Xid the Xid checks already report, so
// the catch-all leaves them out.
var xidCodes = map[int64]bool{
	81:  true, // uncontained error, Xid 95
	101: true, // an Xid was logged
	120: true, // fallen off the bus, Xid 79
	131: true, // contained error, Xid 94
}

// covered reports whether a check covers number for system.
func covered(system System, number int64) bool {
	for _, c := range codes {
		if c.system == system && c.number == number {
			return true
		}
	}
	return false
}
