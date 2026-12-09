// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"slices"
	"strings"

	"github.com/dsx-ai-factory/health-validation/catalog"
	"github.com/dsx-ai-factory/health-validation/catalog/dcgmhealth"
	"github.com/dsx-ai-factory/health-validation/catalog/health"
	dcgmhealthsignals "github.com/dsx-ai-factory/health-validation/collect/signals/dcgmhealth"
	"github.com/dsx-ai-factory/health-validation/toolkit/observations"
)

// annotateDCGMMode adds a message to every result of a check that reads DCGM,
// saying the run used embedded DCGM or what happened when it tried. The verdict carries no
// node-level field for this, and consumers read check messages, not stderr.
func annotateDCGMMode(verdict *health.NodeVerdict, cat *catalog.Catalog, mode, refusal string, sources []collectSource) {
	var message string
	switch {
	case refusal != "":
		message = refusal
	case mode == dcgmModeEmbedded:
		message = "collected through embedded DCGM: no DCGM hostengine answered"
	default:
		return
	}
	var claimed []string
	for _, source := range sources {
		claimed = append(claimed, source.claims...)
	}
	for i, result := range verdict.CheckResults {
		def, err := cat.Get(result.CheckID)
		if err != nil || !readsDCGM(def, claimed) {
			continue
		}
		// A collection failure keeps one "measurement unavailable: " entry, which
		// consumers use to tell it from an observed fault.
		messages := verdict.CheckResults[i].Messages
		if n := len(messages); n > 0 && strings.HasPrefix(messages[n-1], "measurement unavailable: ") {
			messages[n-1] += "; " + message
			continue
		}
		verdict.CheckResults[i].Messages = append(messages, message)
	}
}

// readsDCGM reports whether def requires a signal the built-in DCGM sensor
// feeds, leaving out the signals a WithCollect sensor claimed.
func readsDCGM(def *health.CheckDefinition, claimed []string) bool {
	var fed []string
	if !slices.Contains(claimed, dcgmhealthsignals.Report.ID()) {
		fed = dcgmhealth.MeasurementSignals(def.Category)
	}
	feeds := observations.MappedFeeds(def.Category)
	for _, id := range slices.Concat(dcgmGPUSignals, dcgmNVLinkSignals).IDs() {
		if !slices.Contains(claimed, id) {
			fed = append(fed, feeds[id]...)
		}
	}
	return slices.ContainsFunc(def.RequiredSignals, func(signal string) bool { return slices.Contains(fed, signal) })
}
