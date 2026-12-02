// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nvlink

import "github.com/dsx-ai-factory/health-validation/catalog/health"

// NVLinkCapabilities returns the check definition that verifies every
// NVLink on each GPU advertises the capabilities required for multi-GPU
// communication: peer-to-peer access, system-memory access, peer-to-peer
// and system-memory atomics, and link validity.
//
// Each capability has a require_<capability> threshold, so an operator can
// stop grading a capability their fleet does not use. SLI is the only one
// not required by default: data-center GPUs such as B200 do not support
// SLI on healthy, full-speed NVLinks, so its absence says nothing about
// the node's health.
//
// Each capability is a per-GPU boolean, healthy when true. The NVML
// collector initializes every signal to true, clears one to false the
// moment a present link reports that capability unsupported, and
// attributes read failures via AddError. Choosing true as healthy also
// makes the zero value fail safe: an unpopulated measurement reads false
// and surfaces as Critical rather than silently passing.
//
// This check covers capabilities only. GPU count, NVLink count, and link
// activity are verified by gpu_count, nvlink_bandwidth_count_speed, and
// nvlink_active respectively.
//
// It declares a dependency on gpu_count so that a device missing from the
// enumeration gpu_count measures is named as the cause here rather than
// reported as an unexplained collection failure. Dependencies gate nothing.
func NVLinkCapabilities() health.CheckDefinition {
	return health.CheckDefinition{
		ID:          "nvlink_capabilities",
		Name:        "NVLink Capabilities",
		Description: "Verifies every NVLink on each GPU reports the capabilities required for multi-GPU communication (P2P, system-memory access, P2P and system-memory atomics, and link validity). Each capability can be made optional per fleet; SLI support is not required by default.",
		Category:    health.NVLink,

		Dependencies: []string{"gpu_count"},

		RequiredSignals: []string{
			SignalGPUID,
			SignalAllLinksSupportP2P,
			SignalAllLinksSupportSysmemAccess,
			SignalAllLinksSupportP2PAtomics,
			SignalAllLinksSupportSysmemAtomics,
			SignalAllLinksSupportSLI,
			SignalAllLinksSupportLink,
		},

		ExecutionClass:    health.Passive,
		ExecutionContexts: []health.ExecutionContext{health.OperatorInfra, health.TenantGuest},
		SchedulingCadence: health.Continuous,
		Architectures:     []string{"B200", "B300", "GB200", "GB300", "VR"},

		ConditionScope:    health.NodeScope,
		Provenance:        health.NVIDIA,
		MaturityLevel:     health.Stable,
		RecommendedAction: health.GenericDrain(),

		Thresholds: map[string]health.ThresholdSpec{
			"require_p2p": {
				Value:       true,
				ValueType:   health.ThresholdBool,
				Category:    health.DefaultThreshold,
				Description: "Whether every NVLink must support P2P. Override per fleet.",
			},
			"require_sysmem_access": {
				Value:       true,
				ValueType:   health.ThresholdBool,
				Category:    health.DefaultThreshold,
				Description: "Whether every NVLink must support system-memory access. Override per fleet.",
			},
			"require_p2p_atomics": {
				Value:       true,
				ValueType:   health.ThresholdBool,
				Category:    health.DefaultThreshold,
				Description: "Whether every NVLink must support P2P atomics. Override per fleet.",
			},
			"require_sysmem_atomics": {
				Value:       true,
				ValueType:   health.ThresholdBool,
				Category:    health.DefaultThreshold,
				Description: "Whether every NVLink must support system-memory atomics. Override per fleet.",
			},
			"require_sli": {
				Value:       false,
				ValueType:   health.ThresholdBool,
				Category:    health.DefaultThreshold,
				Description: "Whether every NVLink must support SLI. Off by default: data-center GPUs such as B200 report SLI unsupported on healthy links. Override per fleet.",
			},
			"require_link": {
				Value:       true,
				ValueType:   health.ThresholdBool,
				Category:    health.DefaultThreshold,
				Description: "Whether every NVLink must support the Link capability (link validity). Override per fleet.",
			},
		},

		Rules: []health.Rule{
			{
				Expression: "require_p2p && all_links_support_p2p == false",
				Severity:   health.Critical,
				Message:    "GPU ${gpu_id}: one or more NVLinks do not support P2P.",
			},
			{
				Expression: "require_sysmem_access && all_links_support_sysmem_access == false",
				Severity:   health.Critical,
				Message:    "GPU ${gpu_id}: one or more NVLinks do not support system memory access.",
			},
			{
				Expression: "require_p2p_atomics && all_links_support_p2p_atomics == false",
				Severity:   health.Critical,
				Message:    "GPU ${gpu_id}: one or more NVLinks do not support P2P atomics.",
			},
			{
				Expression: "require_sysmem_atomics && all_links_support_sysmem_atomics == false",
				Severity:   health.Critical,
				Message:    "GPU ${gpu_id}: one or more NVLinks do not support system memory atomics.",
			},
			{
				Expression: "require_sli && all_links_support_sli == false",
				Severity:   health.Critical,
				Message:    "GPU ${gpu_id}: one or more NVLinks do not support SLI.",
			},
			{
				Expression: "require_link && all_links_support_link == false",
				Severity:   health.Critical,
				Message:    "GPU ${gpu_id}: one or more NVLinks are not reported as supported (Link capability).",
			},
		},
	}
}
