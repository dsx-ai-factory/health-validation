// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nvlink

import "github.com/dsx-ai-factory/health-validation/catalog/health"

// NVLinkCapabilities returns the check definition that verifies every
// NVLink on each GPU advertises the capabilities required for multi-GPU
// communication: peer-to-peer access, system-memory access, peer-to-peer
// and system-memory atomics, and link validity.
//
// SLI is not judged. NVLink on NVSwitch systems (HGX B200, GB200 NVL72)
// does not use an SLI bridge, and drivers from R620 report
// NVML_NVLINK_CAP_SLI_BRIDGE as unsupported on healthy links. A rule on it
// drained healthy nodes. all_links_support_sli is not a required signal,
// so `run` and `serve` do not read it for this check and it does not
// appear in the check's observed_values. Only `collect` still records it.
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
		Description: "Verifies every NVLink on each GPU reports the capabilities required for multi-GPU communication (P2P, system-memory access, P2P and system-memory atomics, and link validity).",
		Category:    health.NVLink,

		Dependencies: []string{"gpu_count"},

		RequiredSignals: []string{
			SignalGPUID,
			SignalAllLinksSupportP2P,
			SignalAllLinksSupportSysmemAccess,
			SignalAllLinksSupportP2PAtomics,
			SignalAllLinksSupportSysmemAtomics,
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

		Rules: []health.Rule{
			{
				Expression: "all_links_support_p2p == false",
				Severity:   health.Critical,
				Message:    "GPU ${gpu_id}: one or more NVLinks do not support P2P.",
			},
			{
				Expression: "all_links_support_sysmem_access == false",
				Severity:   health.Critical,
				Message:    "GPU ${gpu_id}: one or more NVLinks do not support system memory access.",
			},
			{
				Expression: "all_links_support_p2p_atomics == false",
				Severity:   health.Critical,
				Message:    "GPU ${gpu_id}: one or more NVLinks do not support P2P atomics.",
			},
			{
				Expression: "all_links_support_sysmem_atomics == false",
				Severity:   health.Critical,
				Message:    "GPU ${gpu_id}: one or more NVLinks do not support system memory atomics.",
			},
			{
				Expression: "all_links_support_link == false",
				Severity:   health.Critical,
				Message:    "GPU ${gpu_id}: one or more NVLinks are not reported as supported (Link capability).",
			},
		},
	}
}
