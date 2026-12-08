// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"slices"

	"github.com/dsx-ai-factory/health-validation/catalog"
	"github.com/dsx-ai-factory/health-validation/catalog/dcgmhealth"
	"github.com/dsx-ai-factory/health-validation/catalog/health"
	"github.com/dsx-ai-factory/health-validation/toolkit/observations"
)

// annotateDCGMMode adds a message to every result of a check that reads DCGM,
// saying the run used embedded DCGM or why it did not. The verdict carries no
// node-level field for this, and consumers read check messages, not stderr.
func annotateDCGMMode(verdict *health.NodeVerdict, cat *catalog.Catalog, mode, refusal string) {
	var message string
	switch {
	case refusal != "":
		message = "embedded DCGM not started: " + refusal
	case mode == dcgmModeEmbedded:
		message = "collected through embedded DCGM: no DCGM hostengine answered"
	default:
		return
	}
	for i, result := range verdict.CheckResults {
		def, err := cat.Get(result.CheckID)
		if err == nil && readsDCGM(def) {
			verdict.CheckResults[i].Messages = append(verdict.CheckResults[i].Messages, message)
		}
	}
}

// readsDCGM reports whether def requires a signal the DCGM sensor feeds.
func readsDCGM(def *health.CheckDefinition) bool {
	fed := dcgmhealth.MeasurementSignals(def.Category)
	feeds := observations.MappedFeeds(def.Category)
	for _, id := range slices.Concat(dcgmGPUSignals, dcgmNVLinkSignals).IDs() {
		fed = append(fed, feeds[id]...)
	}
	return slices.ContainsFunc(def.RequiredSignals, func(signal string) bool { return slices.Contains(fed, signal) })
}
