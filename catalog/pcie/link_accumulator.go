// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package pcie

import (
	"slices"

	"github.com/dsx-ai-factory/health-validation/catalog/health"
)

var linkDerivedSignals = []string{SignalPCIeMaxLinkWidthSupported, SignalPCIeMaxLinkGenerationSupported}

// RefinedSignals implements [health.Refinable].
func (LinkMeasurement) RefinedSignals() []string { return slices.Clone(linkDerivedSignals) }

// LinkAccumulator refines each [LinkMeasurement] with whether its source
// supports each maximum link capability. A zero bool would otherwise read
// as unsupported, so support is derived from what the source reported
// unsupported rather than set by every producer.
type LinkAccumulator struct{}

var (
	_ health.Accumulator = LinkAccumulator{}
	_ health.Refinable   = LinkMeasurement{}
)

// Name implements [health.Accumulator].
func (LinkAccumulator) Name() string { return "pcie_link" }

// Outputs implements [health.Accumulator].
func (LinkAccumulator) Outputs() []health.Measurement {
	return []health.Measurement{LinkMeasurement{}}
}

// Inputs implements [health.Accumulator].
func (LinkAccumulator) Inputs() []health.Measurement {
	return []health.Measurement{LinkMeasurement{}}
}

// Derived implements [health.Accumulator].
func (LinkAccumulator) Derived() []string { return slices.Clone(linkDerivedSignals) }

// Accumulate implements [health.Accumulator]. A failed capability already
// fails its support signal (see [LinkMeasurement.AddError]).
func (LinkAccumulator) Accumulate(measurements []health.Measurement) ([]health.Measurement, error) {
	var out []health.Measurement
	for _, m := range measurements {
		if l, ok := m.(LinkMeasurement); ok {
			l.PCIeMaxLinkWidthSupported = !slices.Contains(l.unsupported, SignalPCIeMaxLinkWidth)
			l.PCIeMaxLinkGenerationSupported = !slices.Contains(l.unsupported, SignalPCIeMaxLinkGeneration)
			out = append(out, l)
		}
	}
	return out, nil
}
