// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package dcgmhealth

import (
	"fmt"

	"github.com/dsx-ai-factory/health-validation/catalog/health"
)

// system is one DCGM health system and the signals its check reads.
type system struct {
	id        System
	name      string
	overlap   string
	result    string
	incidents string
	category  health.Category
	history   bool
}

var systems = []system{
	{SystemPCIe, "PCIe", "No other check covers PCIe errors.", SignalPCIeResult, SignalPCIeIncidents, health.PCIe, true},
	{SystemNVLink, "NVLink", "Overlaps the nvlink_* checks, which read link state and fabric rather than DCGM's error history.", SignalNVLinkResult, SignalNVLinkIncidents, health.NVLink, false},
	{SystemMemory, "Memory", "Covers ECC and page retirement, which are otherwise reported only through Xid checks.", SignalMemoryResult, SignalMemoryIncidents, health.GPU, false},
	{SystemInfoROM, "InfoROM", "No other check covers InfoROM corruption.", SignalInfoROMResult, SignalInfoROMIncidents, health.GPU, false},
	{SystemThermal, "Thermal", "Overlaps gpu_sensor_throttle, which reports slowdown already in effect.", SignalThermalResult, SignalThermalIncidents, health.GPU, true},
	{SystemPower, "Power", "Overlaps gpu_power_limit and gpu_average_power_draw, which compare readings to limits.", SignalPowerResult, SignalPowerIncidents, health.GPU, true},
	{SystemDriver, "Driver", "Needs DCGM 4.5.0 or later: earlier releases accept the driver watch without evaluating it, so a PASS there is not a result. Overlaps gpu_xid_154, which reads the same recovery-action request from the kernel log.", SignalDriverResult, SignalDriverIncidents, health.GPU, false},
}

// IsCheck reports whether id is one of the DCGM health checks.
func IsCheck(id string) bool {
	for _, s := range systems {
		if id == "dcgm_health_"+string(s.id) {
			return true
		}
	}
	return false
}

// Checks returns one check per DCGM health system. They are experimental, so
// they run only when the operator enables them.
func Checks() []health.CheckDefinition {
	checks := make([]health.CheckDefinition, 0, len(systems))
	for _, s := range systems {
		checks = append(checks, check(s))
	}
	return checks
}

func check(s system) health.CheckDefinition {
	def := health.CheckDefinition{
		ID:          "dcgm_health_" + string(s.id),
		Name:        "DCGM Health: " + s.name,
		Description: fmt.Sprintf("Reports the DCGM passive-health result for the %s system of each GPU. WARN is WARNING and FAIL is CRITICAL. %s", s.name, s.overlap),
		Category:    s.category,

		RequiredSignals: []string{SignalGPUID, SignalPCIAddress, s.result, s.incidents},

		ExecutionClass:    health.Passive,
		ExecutionContexts: []health.ExecutionContext{health.OperatorInfra, health.TenantGuest},
		SchedulingCadence: health.Continuous,
		Architectures:     []string{"A100", "H100", "H200", "B200", "B300", "GB200", "GB300", "VR"},

		ConditionScope:    health.NodeScope,
		Provenance:        health.NVIDIA,
		MaturityLevel:     health.Experimental,
		RecommendedAction: health.GenericDrain(),

		Rules: []health.Rule{
			{
				Expression: fmt.Sprintf("%s >= %d", s.result, ResultFail),
				Severity:   health.Critical,
				Message:    fmt.Sprintf("GPU ${%s} (PCI ${%s}): DCGM reports a %s health failure. ${%s}", SignalGPUID, SignalPCIAddress, s.name, s.incidents),
			},
			{
				Expression:        fmt.Sprintf("%s >= %d && %s < %d", s.result, ResultWarn, s.result, ResultFail),
				Severity:          health.Warning,
				Message:           fmt.Sprintf("GPU ${%s} (PCI ${%s}): DCGM reports a %s health warning. ${%s}", SignalGPUID, SignalPCIAddress, s.name, s.incidents),
				RecommendedAction: health.Monitor,
			},
		},
	}
	if s.history {
		def.Rules = append(def.Rules, health.Rule{
			Expression:        fmt.Sprintf("%s == %d", s.result, ResultInsufficientHistory),
			Severity:          health.Info,
			Message:           fmt.Sprintf("GPU ${%s} (PCI ${%s}): DCGM is in its watch warm-up grace period, so the %s system has too little history to evaluate yet.", SignalGPUID, SignalPCIAddress, s.name),
			RecommendedAction: health.Monitor,
		})
	}
	if s.id == SystemNVLink {
		// DCGM reports the route-unhealthy flag that nvlink_fabric_health
		// handles, so this check follows its shared-fabric policy: the same
		// architectures, domain scope, and a ladder that ends in hold.
		def.Architectures = []string{"GB200", "GB300", "VR"}
		def.ConditionScope = health.DomainScope
		def.RecommendedAction = health.Drain(health.RemediationActionResetGPU, health.RemediationActionRestartOS, health.RemediationActionHold)
	}
	return def
}
