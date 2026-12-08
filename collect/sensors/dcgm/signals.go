// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package dcgm

import (
	"fmt"
	"slices"

	"github.com/dsx-ai-factory/health-validation/collect"
	dcgmsource "github.com/dsx-ai-factory/health-validation/collect/source/dcgm"
)

// supportedSignals is the subset of canonical GPU signals implemented by the
// DCGM sensor. The source owns the list and the native DCGM field IDs.
var supportedSignals = dcgmsource.MetricSignals()

// MetricSignals returns the metrics supported by the DCGM sensor. The caller
// owns the returned slice.
func MetricSignals() collect.Signals { return dcgmsource.MetricSignals() }

// resolveMetricSignals returns canonical metrics in request order without duplicates.
// Empty requests select every supported metric; health report IDs are rejected.
func resolveMetricSignals(requested []string) (collect.Signals, error) {
	if len(requested) == 0 {
		return slices.Clone(supportedSignals), nil
	}
	byID := make(map[string]collect.Signal, len(supportedSignals))
	for _, definition := range supportedSignals {
		byID[definition.ID()] = definition
	}
	definitions := make(collect.Signals, 0, len(requested))
	seen := make(map[string]struct{}, len(requested))
	for _, signalID := range requested {
		if _, duplicate := seen[signalID]; duplicate {
			continue
		}
		definition, supported := byID[signalID]
		if !supported {
			return nil, fmt.Errorf("DCGM sensor does not collect metric signal %q", signalID)
		}
		seen[signalID] = struct{}{}
		definitions = append(definitions, definition)
	}
	return definitions, nil
}
