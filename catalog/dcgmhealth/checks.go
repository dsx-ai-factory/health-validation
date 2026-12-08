// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package dcgmhealth

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/dsx-ai-factory/health-validation/catalog/health"
)

// system is one DCGM health system and the signals its checks read.
type system struct {
	id        System
	name      string
	overlap   string
	result    string
	codes     string
	incidents string
	category  health.Category
	history   bool
}

var systems = []system{
	{SystemPCIe, "PCIe", "No other check covers PCIe errors.", SignalPCIeResult, SignalPCIeCodes, SignalPCIeIncidents, health.PCIe, true},
	{SystemNVLink, "NVLink", "Overlaps the nvlink_* checks, which read link state and fabric rather than DCGM's error history.", SignalNVLinkResult, SignalNVLinkCodes, SignalNVLinkIncidents, health.NVLink, true},
	{SystemMemory, "Memory", "Covers ECC and page retirement, which are otherwise reported only through Xid checks.", SignalMemoryResult, SignalMemoryCodes, SignalMemoryIncidents, health.GPU, false},
	{SystemInfoROM, "InfoROM", "No other check covers InfoROM corruption.", SignalInfoROMResult, SignalInfoROMCodes, SignalInfoROMIncidents, health.GPU, false},
	{SystemThermal, "Thermal", "Overlaps gpu_sensor_throttle, which reports slowdown already in effect.", SignalThermalResult, SignalThermalCodes, SignalThermalIncidents, health.GPU, true},
	{SystemPower, "Power", "Overlaps gpu_power_limit and gpu_average_power_draw, which compare readings to limits.", SignalPowerResult, SignalPowerCodes, SignalPowerIncidents, health.GPU, true},
	{SystemDriver, "Driver", "Overlaps gpu_xid_154, which reads the same recovery-action request from the kernel log.", SignalDriverResult, SignalDriverCodes, SignalDriverIncidents, health.GPU, false},
}

func systemOf(id System) system {
	for _, s := range systems {
		if s.id == id {
			return s
		}
	}
	return system{}
}

// version is a DCGM release: major, minor and patch.
type version [3]int

func (v version) String() string { return fmt.Sprintf("%d.%d.%d", v[0], v[1], v[2]) }

// firstEvaluated lists the systems that DCGM accepted a watch for before it
// evaluated them, with the first release that does.
var firstEvaluated = map[System]version{SystemDriver: {4, 5, 0}}

var versionPattern = regexp.MustCompile(`^(\d+)\.(\d+)\.(\d+)`)

// parseVersion reads the release that begins s, such as "4.5.0" or "4.5.0-1".
func parseVersion(s string) (version, bool) {
	var v version
	match := versionPattern.FindStringSubmatch(s)
	if match == nil {
		return v, false
	}
	for i := range v {
		n, err := strconv.Atoi(match[i+1])
		if err != nil {
			return v, false
		}
		v[i] = n
	}
	return v, true
}

// Unevaluated reports whether a hostengine running the given DCGM release
// accepts a watch on system without evaluating it, so that having no incident
// there says nothing about its health. A release that cannot be read, such as
// the empty one of a report that predates the field, is not taken as too old.
func Unevaluated(id System, hostengineVersion string) bool {
	first, ok := firstEvaluated[id]
	if !ok {
		return false
	}
	v, ok := parseVersion(hostengineVersion)
	return ok && slices.Compare(v[:], first[:]) < 0
}

var architectures = []string{"A100", "H100", "H200", "B200", "B300", "GB200", "GB300", "VR"}

// sharedFabricArchitectures are the architectures whose NVLink domain spans
// nodes, which nvlink_fabric_health covers with domain scope.
var sharedFabricArchitectures = []string{"GB200", "GB300", "VR"}

const idPrefix = "dcgm_health_"

var checkIDs = sync.OnceValue(func() map[string]bool {
	ids := map[string]bool{}
	for _, c := range Checks() {
		ids[c.ID] = true
	}
	return ids
})

// IsCheck reports whether id is one of the DCGM health checks.
func IsCheck(id string) bool { return checkIDs()[id] }

// Checks returns one check per DCGM error code, plus one per category for codes
// the catalog does not list. They are experimental, so they run only when the
// operator enables them.
func Checks() []health.CheckDefinition {
	var checks []health.CheckDefinition
	for _, c := range codes {
		s := systemOf(c.system)
		if c.system != SystemNVLink {
			checks = append(checks, codeCheck(c, s, architectures))
			continue
		}
		// DCGM reports the route-unhealthy flag that nvlink_fabric_health
		// handles, so on shared-fabric architectures the NVLink checks follow
		// its policy: domain scope and a ladder that ends in hold.
		nodeScoped := codeCheck(c, s, slices.DeleteFunc(slices.Clone(architectures), func(a string) bool { return slices.Contains(sharedFabricArchitectures, a) }))
		fabric := codeCheck(c, s, sharedFabricArchitectures)
		fabric.ID += "_shared_fabric"
		fabric.Name += " (shared fabric)"
		fabric.ConditionScope = health.DomainScope
		fabric.RecommendedAction = health.Drain(health.RemediationActionResetGPU, health.RemediationActionRestartOS, health.RemediationActionHold)
		checks = append(checks, nodeScoped, fabric)
	}
	for _, category := range []health.Category{health.GPU, health.NVLink, health.PCIe} {
		checks = append(checks, catchAllCheck(category))
	}
	return checks
}

// reached is a CEL condition on the codes signal: number's result is at least from.
func reached(signal string, number, from int64) string {
	return fmt.Sprintf("%[1]d in %[2]s && %[2]s[%[1]d] >= %[3]d", number, signal, from)
}

func baseCheck(id, name, description string, category health.Category, scope health.ConditionScope, archs []string) health.CheckDefinition {
	return health.CheckDefinition{
		ID:          id,
		Name:        name,
		Description: description,
		Category:    category,

		ExecutionClass:    health.Passive,
		ExecutionContexts: []health.ExecutionContext{health.OperatorInfra, health.TenantGuest},
		SchedulingCadence: health.Continuous,
		Architectures:     slices.Clone(archs),

		ConditionScope:    scope,
		Provenance:        health.NVIDIA,
		MaturityLevel:     health.Experimental,
		RecommendedAction: health.GenericDrain(),
	}
}

func codeCheck(c code, s system, archs []string) health.CheckDefinition {
	label := fmt.Sprintf("DCGM_FR_%s (%d)", strings.ToUpper(c.name), c.number)
	def := baseCheck(
		idPrefix+c.name,
		"DCGM Health: "+strings.ReplaceAll(c.name, "_", " "),
		fmt.Sprintf("Reports DCGM error code %s from the %s health system of each GPU: %s. WARN is WARNING and FAIL is CRITICAL. %s", label, s.name, c.desc, s.overlap),
		s.category, health.NodeScope, archs,
	)
	def.RequiredSignals = []string{SignalGPUID, SignalPCIAddress, s.codes, s.incidents}
	if !c.action.IsZero() {
		def.RecommendedAction = c.action
	}
	finding := fmt.Sprintf("GPU ${%s} (PCI ${%s}): DCGM %%s: %s", SignalGPUID, SignalPCIAddress, c.desc)
	def.Rules = []health.Rule{
		{
			Expression: reached(s.codes, c.number, ResultFail),
			Severity:   health.Critical,
			Message:    fmt.Sprintf(finding, "reports a failure") + fmt.Sprintf(" (%s). ${%s}", label, s.incidents),
		},
		{
			Expression:        reached(s.codes, c.number, ResultWarn) + fmt.Sprintf(" && %s[%d] < %d", s.codes, c.number, ResultFail),
			Severity:          health.Warning,
			Message:           fmt.Sprintf(finding, "reports a warning") + fmt.Sprintf(" (%s). ${%s}", label, s.incidents),
			RecommendedAction: health.Monitor,
		},
	}
	if s.history {
		def.RequiredSignals = append(def.RequiredSignals, s.result)
		def.Rules = append(def.Rules, health.Rule{
			Expression:        fmt.Sprintf("%s == %d", s.result, ResultInsufficientHistory),
			Severity:          health.Info,
			Message:           fmt.Sprintf("GPU ${%s} (PCI ${%s}): DCGM is in its watch warm-up grace period, so the %s system has too little history to evaluate yet.", SignalGPUID, SignalPCIAddress, s.name),
			RecommendedAction: health.Monitor,
		})
	}
	if first, ok := firstEvaluated[s.id]; ok {
		def.Description += fmt.Sprintf(" Needs DCGM %s or later: an earlier hostengine accepts the %s watch without evaluating it, so there the check reports INFO instead of PASS when the hostengine's version is known.", first, strings.ToLower(s.name))
		if !slices.Contains(def.RequiredSignals, s.result) {
			def.RequiredSignals = append(def.RequiredSignals, s.result)
		}
		def.Rules = append(def.Rules, health.Rule{
			Expression:        fmt.Sprintf("%s == %d", s.result, ResultUnevaluated),
			Severity:          health.Info,
			Message:           fmt.Sprintf("GPU ${%s} (PCI ${%s}): the %s system needs DCGM %s or later, so DCGM accepted its watch without evaluating it. ${%s}", SignalGPUID, SignalPCIAddress, s.name, first, s.incidents),
			RecommendedAction: health.Monitor,
		})
	}
	return def
}

// catchAllCheck reports the codes of category's systems that no check covers,
// as gpu_xid_unknown does for Xids: a hostengine newer than this catalog can
// raise a code with no check of its own, and without this its GPU would read
// PASS.
func catchAllCheck(category health.Category) health.CheckDefinition {
	def := baseCheck(
		idPrefix+"unknown_"+strings.ToLower(category.String()),
		fmt.Sprintf("DCGM Health: %s code not described by the catalog", category),
		fmt.Sprintf("Reports DCGM error codes from the %s health systems that no Health Validation check covers and that the Xid checks do not already report. WARN and FAIL are both WARNING, because the catalog cannot say what the code needs.", category),
		category, health.NodeScope, architectures,
	)
	def.RequiredSignals = []string{SignalGPUID, SignalPCIAddress, SignalUnknownCodes}
	def.RecommendedAction = health.Monitor
	def.Rules = []health.Rule{{
		Expression: fmt.Sprintf("%[1]s.exists(c, %[1]s[c] >= %d)", SignalUnknownCodes, ResultWarn),
		Severity:   health.Warning,
		Message:    fmt.Sprintf("GPU ${%s} (PCI ${%s}): DCGM reported an error code Health Validation has no check for, so it recommends no action. Code and result: ${%s}", SignalGPUID, SignalPCIAddress, SignalUnknownCodes),
	}}
	return def
}
