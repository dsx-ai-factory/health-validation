// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package gpu

import "github.com/dsx-ai-factory/health-validation/catalog/health"

// GPUPCIeLink returns the check definition that verifies each GPU's PCIe
// link negotiated the maximum width and generation the driver reports for
// that GPU.
//
// A link that trains below its capability (for example Gen1 on a Gen6
// device) leaves the GPU working but slows every host transfer, and can do so
// without an Xid, an AER error, or a replay: the negotiated link is then the
// only signal. The check compares the negotiated link with the maximum the
// driver reports for the same GPU. It therefore needs no per-platform
// expectation, and it works in a guest, where the upstream port is emulated
// and reports no link of its own.
//
// Width does not change with power management, so a narrower link always
// fails. Generation can: raise max_pcie_generation_deficit on platforms that
// lower it at idle. A link can retrain to a lower generation or width while
// the node runs, hence the continuous cadence.
//
// Only the GPU's own link is judged, not the switch and root-port links above
// it. In a guest the driver cannot see the physical slot, so the maximum is
// the GPU's own capability: a slot that supports less reads as a downgrade
// there, and max_pcie_generation_deficit is the way to accept it.
//
// A zero value means the device reports no link, as a virtual GPU does, and
// the check then has nothing to judge. Both failing rules therefore require
// all four values, so a partial reading is reported as not checked instead of
// draining the node on half a comparison. A link that could not be read is a
// collection failure instead.
//
// The check is experimental until the idle behavior of each architecture is
// known: enable it under experimental in the config.
func GPUPCIeLink() health.CheckDefinition {
	return health.CheckDefinition{
		ID:          "gpu_pcie_link",
		Name:        "GPU PCIe Link",
		Description: "Verifies each GPU's negotiated PCIe link width and generation against the maximum the driver reports for that GPU. In a guest, that maximum reflects only the GPU, not the physical slot; set max_pcie_generation_deficit for a slot that supports less.",
		Category:    health.GPU,

		Dependencies: []string{"gpu_count"},

		RequiredSignals: []string{
			SignalGPUID,
			SignalPCIeLinkGeneration,
			SignalPCIeLinkGenerationMax,
			SignalPCIeLinkWidth,
			SignalPCIeLinkWidthMax,
		},

		ExecutionClass:    health.Passive,
		ExecutionContexts: []health.ExecutionContext{health.OperatorInfra, health.TenantGuest},
		SchedulingCadence: health.Continuous,
		Architectures:     []string{"A100", "H100", "H200", "B200", "B300", "GB200", "GB300", "VR"},

		ConditionScope:    health.NodeScope,
		Provenance:        health.NVIDIA,
		MaturityLevel:     health.Experimental,
		RecommendedAction: health.NoAction,

		Thresholds: map[string]health.ThresholdSpec{
			"max_pcie_generation_deficit": {
				Value:       int64(0),
				ValueType:   health.ThresholdInt64,
				ValueMin:    int64(0),
				Category:    health.AdjustableThreshold,
				Description: "Generations the negotiated PCIe link may be below the maximum (0 requires the maximum). Raise it on platforms that lower the link generation at idle.",
				Unit:        "generations",
			},
		},

		Rules: []health.Rule{
			{
				Expression:        "pcie_link_generation > 0 && pcie_link_generation_max > 0 && pcie_link_width > 0 && pcie_link_width_max > 0 && pcie_link_width < pcie_link_width_max",
				Severity:          health.Critical,
				Message:           "GPU ${gpu_id}: PCIe link negotiated x${pcie_link_width}, below the supported x${pcie_link_width_max}.",
				RecommendedAction: health.GenericDrain(),
			},
			{
				Expression:        "pcie_link_generation > 0 && pcie_link_generation_max > 0 && pcie_link_width > 0 && pcie_link_width_max > 0 && pcie_link_generation_max - pcie_link_generation > max_pcie_generation_deficit",
				Severity:          health.Critical,
				Message:           "GPU ${gpu_id}: PCIe link negotiated Gen${pcie_link_generation}, below the supported Gen${pcie_link_generation_max} (allowed deficit ${max_pcie_generation_deficit}).",
				RecommendedAction: health.GenericDrain(),
			},
			{
				Expression: "pcie_link_generation <= 0 || pcie_link_generation_max <= 0 || pcie_link_width <= 0 || pcie_link_width_max <= 0",
				Severity:   health.Info,
				Message:    "GPU ${gpu_id}: the device reports no PCIe link generation or width, so the link was not checked.",
			},
		},
	}
}
