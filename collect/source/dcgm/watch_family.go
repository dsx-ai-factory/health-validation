// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package dcgm

import (
	"github.com/dsx-ai-factory/health-validation/collect"
	gpusignals "github.com/dsx-ai-factory/health-validation/collect/signals/gpu"
)

// metricWatchFamilyTable is the DCGM source's list of metric signals. Each
// family owns one DCGM field-group watch, so a rejected watch fails only that
// family's signals. Families follow measurements; fields newer than the rest of
// their measurement get their own family, since older hostengines reject them.
// Field groups are a hostengine-wide budget shared with other clients, so keep
// families few.
// Signals derived from one native field must share a family.
var metricWatchFamilyTable = []struct {
	name    string
	signals collect.Signals
}{
	{name: "power", signals: collect.Signals{
		gpusignals.PowerDraw,
		gpusignals.PowerLimitRequested,
		gpusignals.PowerLimitEnforced,
		gpusignals.PerformanceState,
		gpusignals.SMClock,
		gpusignals.MemoryClock,
	}},
	{name: "throttle", signals: collect.Signals{
		gpusignals.ClockEventReasons,
		gpusignals.HardwareSlowdownActive,
		gpusignals.HardwareThermalSlowdownActive,
		gpusignals.HardwarePowerBrakeSlowdownActive,
		gpusignals.PowerViolationDuration,
		gpusignals.ThermalViolationDuration,
		gpusignals.BoardLimitViolationDuration,
		gpusignals.ReliabilityViolationDuration,
	}},
	{name: "thermal", signals: collect.Signals{
		gpusignals.TemperatureCelsius,
		gpusignals.TemperatureHBMCelsius,
		gpusignals.TemperatureThresholdSlowdownCelsius,
		gpusignals.TemperatureSlowdownMarginCelsius,
	}},
	{name: "utilization", signals: collect.Signals{gpusignals.MemoryCopyUtilization}},
	// DCGM_FI_DEV_GPU_UTIL_RATIO (1613) is much newer than the copy utilization field.
	{name: "compute_utilization", signals: collect.Signals{gpusignals.ComputeUtilization}},
	{name: "memory", signals: collect.Signals{
		gpusignals.FramebufferFree,
		gpusignals.FramebufferUsed,
		gpusignals.FramebufferTotal,
		gpusignals.FramebufferUsedRatio,
		gpusignals.ECCSingleBitVolatileTotal,
		gpusignals.ECCDoubleBitVolatileTotal,
		gpusignals.ECCSingleBitAggregateTotal,
		gpusignals.ECCDoubleBitAggregateTotal,
		gpusignals.ECCSingleBitVolatileDevice,
		gpusignals.ECCDoubleBitVolatileDevice,
		gpusignals.ECCSingleBitAggregateDevice,
		gpusignals.ECCDoubleBitAggregateDevice,
		gpusignals.UncorrectableRemappedRows,
		gpusignals.CorrectableRemappedRows,
		gpusignals.RowRemapFailure,
		gpusignals.RowRemapPending,
		gpusignals.RemapRowsAvailableHigh,
		gpusignals.RemapRowsAvailableLow,
		gpusignals.RemapRowsAvailableMax,
		gpusignals.RemapRowsAvailableNone,
		gpusignals.RemapRowsAvailablePartial,
	}},
	{name: "inforom", signals: collect.Signals{gpusignals.InforomConfigurationValid}},
	{name: "pcie", signals: collect.Signals{gpusignals.PCIeReplayCount}},
	{name: "nvlink", signals: collect.Signals{
		gpusignals.NVLinkThroughputTotal,
		gpusignals.NVLinkDLCrcErrorCount,
		gpusignals.NVLinkDLRecoveryErrorCount,
		gpusignals.NVLinkDLReplayErrorCount,
	}},
	// The 12xx NVLink counters are newer than the DL error counters.
	{name: "nvlink_errors", signals: collect.Signals{
		gpusignals.NVLinkRecoverySuccessfulCount,
		gpusignals.NVLinkRecoveryFailedCount,
		gpusignals.NVLinkRXGeneralErrorCount,
		gpusignals.NVLinkRXErrorCount,
		gpusignals.NVLinkRXMalformedPacketErrorCount,
		gpusignals.NVLinkRXRemoteErrorCount,
		gpusignals.NVLinkRXSymbolErrorCount,
		gpusignals.NVLinkRXBufferOverrunErrorCount,
		gpusignals.NVLinkLocalIntegrityErrorCount,
		gpusignals.NVLinkEffectiveErrorCount,
		gpusignals.NVLinkEffectiveBER,
		gpusignals.NVLinkSymbolBER,
		gpusignals.NVLinkTXDiscardCount,
	}},
	{name: "c2c", signals: collect.Signals{gpusignals.C2CLinkReplayErrorCount}},
	{name: "fabric", signals: collect.Signals{gpusignals.FabricManagerStatus}},
	// Older hostengines reject the fabric health-mask field (174); keep it
	// apart from fabric registration.
	{name: "fabric_health", signals: collect.Signals{
		gpusignals.NVLinkFabricBandwidthDegraded,
		gpusignals.NVLinkFabricRouteRecoveryActive,
		gpusignals.NVLinkFabricRouteUnhealthy,
		gpusignals.NVLinkFabricAccessTimeoutRecovery,
	}},
}

var metricWatchFamilies = indexMetricWatchFamilies()

// MetricSignals returns every metric signal the DCGM source supports, in table
// order. The caller owns the returned slice.
func MetricSignals() collect.Signals {
	var signals collect.Signals
	for _, family := range metricWatchFamilyTable {
		signals = append(signals, family.signals...)
	}
	return signals
}

func indexMetricWatchFamilies() map[string]string {
	indexed := make(map[string]string)
	for _, family := range metricWatchFamilyTable {
		for _, signal := range family.signals {
			if previous, duplicate := indexed[signal.ID()]; duplicate {
				panic("DCGM signal " + signal.ID() + " is in watch families " + previous + " and " + family.name)
			}
			indexed[signal.ID()] = family.name
		}
	}
	return indexed
}

// metricWatchFamily returns the watch family for a signal. A signal outside the
// table watches alone, under a key that cannot match a family name.
func metricWatchFamily(signalID string) string {
	if family, ok := metricWatchFamilies[signalID]; ok {
		return family
	}
	return "signal:" + signalID
}
