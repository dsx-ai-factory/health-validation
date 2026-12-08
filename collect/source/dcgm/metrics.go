// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package dcgm

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/dsx-ai-factory/health-validation/collect"
	"github.com/dsx-ai-factory/health-validation/collect/observation"
)

// FieldValue is one DCGM field returned by a GPU read. The sensor adds the
// signal metadata, target, and source before emitting an observation.
type FieldValue struct {
	ObservedAt      time.Time
	Value           *observation.Value
	NoValue         *observation.NoValue
	CollectionError *observation.CollectionError
}

// ReadGPUMetrics reads the requested fields for one GPU in a single DCGM call.
// It returns field-level failures alongside successful fields so the sensor
// can emit every available observation from the GPU.
// Each measurement family has its own watch, so a rejected watch affects only
// that family's signals.
// Use Collect to keep the GPU's identity and metrics on the same session.
func (source *Source) ReadGPUMetrics(
	ctx context.Context,
	currentCycle *collect.Cycle,
	gpuIndex uint,
	signalIDs []string,
) map[string]FieldValue {
	return source.newCollectionReader(currentCycle).readGPUMetrics(ctx, gpuIndex, signalIDs)
}

// readGPUMetrics preserves available fields alongside collection errors.
func (reader *collectionReader) readGPUMetrics(ctx context.Context, gpuIndex uint, signalIDs []string) map[string]FieldValue {
	source := reader.source
	// The first read fixes the field watch. Report signals outside that watch
	// individually instead of preventing collection of registered signals.
	source.watchRegistrationFrozen.Store(true)
	values := make(map[string]FieldValue, len(signalIDs))
	byFamily := make(map[string][]string)
	var families []string
	for _, signalID := range signalIDs {
		family := metricWatchFamily(signalID)
		if slices.Contains(source.metricFamilies[family], signalID) {
			if _, seen := byFamily[family]; !seen {
				families = append(families, family)
			}
			byFamily[family] = append(byFamily[family], signalID)
			continue
		}
		failure := observation.CollectionError{
			Source:   Name,
			Category: observation.CollectionErrorCategoryNotConfigured,
			Detail:   fmt.Sprintf("DCGM signal %q is not in the metric watch", signalID),
		}
		values[signalID] = FieldValue{CollectionError: &failure}
	}
	if len(families) == 0 {
		return values
	}

	collected, err := runNative(ctx, reader, func(callContext context.Context, session *clientSession) (map[string]FieldValue, error) {
		fields := make(map[string]FieldValue, len(signalIDs))
		fail := func(family string, err error) {
			failure := collectionError(err)
			for _, signalID := range byFamily[family] {
				fields[signalID] = FieldValue{CollectionError: &failure}
			}
		}
		stopped := func() error {
			if source.closed.Load() {
				return errClosed
			}
			return callContext.Err()
		}
		watchedFamilies := make([]string, 0, len(families))
		for _, family := range families {
			if err := stopped(); err != nil {
				return fields, err
			}
			if err := source.ensureMetricWatch(session, family); err != nil {
				if source.closed.Load() || errors.Is(err, errConnectionNotValid) {
					return fields, err
				}
				fail(family, err)
				continue
			}
			watchedFamilies = append(watchedFamilies, family)
		}
		if len(watchedFamilies) == 0 {
			return fields, nil
		}
		if err := stopped(); err != nil {
			return fields, err
		}
		if slices.ContainsFunc(watchedFamilies, func(family string) bool { return session.metricWatches[family].pending }) {
			if err := source.refreshMetricWatches(session, reader.cycle); err != nil {
				if errors.Is(err, errConnectionNotValid) {
					return fields, err
				}
				// Pending families stay eligible for a later refresh; ready
				// families already hold samples and are still read.
				watchedFamilies = slices.DeleteFunc(watchedFamilies, func(family string) bool {
					if session.metricWatches[family].pending {
						fail(family, err)
						return true
					}
					return false
				})
				if len(watchedFamilies) == 0 {
					return fields, nil
				}
			}
			if err := stopped(); err != nil {
				return fields, err
			}
		}
		watched := make([]string, 0, len(signalIDs))
		for _, family := range watchedFamilies {
			watched = append(watched, byFamily[family]...)
		}

		read, readErr := source.native.ReadGPUMetrics(gpuIndex, watched)
		for signalID, field := range read {
			session.recordFieldFailure(reader.cycle, field.CollectionError)
			fields[signalID] = field
		}
		return fields, readErr
	})
	if err != nil {
		// One failure message is shared by every affected signal: the content
		// is identical and observations treat it as read-only.
		failure := collectionError(err)
		for _, family := range families {
			for _, signalID := range byFamily[family] {
				if field, exists := collected[signalID]; exists {
					values[signalID] = field
				} else {
					values[signalID] = FieldValue{CollectionError: &failure}
				}
			}
		}
		return values
	}
	maps.Copy(values, collected)
	return values
}
