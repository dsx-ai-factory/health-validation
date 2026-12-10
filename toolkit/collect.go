// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package toolkit

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/dsx-ai-factory/health-validation/catalog"
	"github.com/dsx-ai-factory/health-validation/catalog/health"
	"github.com/dsx-ai-factory/health-validation/collect"
)

// DefaultSensorTimeout bounds each sensor's collection when [Collect] is
// used. A sensor that does not return within this budget is degraded to
// errored measurements so a wedged data source fails the dependent checks
// instead of hanging the run.
const DefaultSensorTimeout = 60 * time.Second

// CollectionOptions configures one collection and evaluation run. Its zero
// value uses DefaultSensorTimeout, skips active checks, and applies no cadence filter.
type CollectionOptions struct {
	// Cadence selects the run window; nil applies no cadence filter.
	Cadence *health.SchedulingCadence
	// Timeout bounds each sensor; zero uses DefaultSensorTimeout.
	Timeout time.Duration
	// IncludeActive enables evaluation of eligible active checks. Callers
	// select which sensors to supply, for example with Catalog.RunnableChecks.
	IncludeActive bool
}

// Collect runs the provided sensors with the default per-sensor timeout,
// evaluates the catalog against the collected measurements, and
// aggregates results into a node-level verdict. It is a thin wrapper over
// [CollectWithOptions]; see it for collection and degradation semantics.
func Collect(cat *catalog.Catalog, sensors ...Sensor) (health.NodeVerdict, error) {
	return CollectWithOptions(cat, CollectionOptions{}, sensors...)
}

// CollectWithOptions is [Collect] with per-run collection and evaluation
// configuration. A zero timeout uses DefaultSensorTimeout; a nil cadence
// applies no cadence filter. Each sensor is bounded independently and runs sequentially:
// if a sensor's Measure does not return within timeout, or returns an
// error, the failure is degraded into errored measurements (via
// [Sensor.Errored]) so the catalog fails exactly the dependent checks
// Unknown while every other sensor's checks still evaluate. A timed-out
// collection is tagged with [health.ErrCollectionTimeout] so evaluation
// can recommend a retry rather than hardware remediation.
// CollectWithOptions returns an error only when evaluation itself fails,
// never for a sensor failure.
func CollectWithOptions(cat *catalog.Catalog, opts CollectionOptions, sensors ...Sensor) (health.NodeVerdict, error) {
	return CollectWithContext(context.Background(), cat, opts, sensors...)
}

// CollectWithContext propagates cancellation through collection and evaluation.
// Canceled runs return an error rather than a partial verdict. A caller using
// collect.WithCallTracking can wait for uninterruptible calls after a timeout.
func CollectWithContext(ctx context.Context, cat *catalog.Catalog, opts CollectionOptions, sensors ...Sensor) (health.NodeVerdict, error) {
	timeout := opts.Timeout
	if timeout == 0 {
		timeout = DefaultSensorTimeout
	}

	groups := collectMeasurementsContext(ctx, timeout, sensors...)
	if err := ctx.Err(); err != nil {
		return health.NodeVerdict{}, err
	}
	var all []health.Measurement
	for _, group := range groups {
		all = append(all, group.Measurements...)
	}

	nv, err := cat.EvaluateAllWithOptions(catalog.EvaluationOptions{
		Cadence:       opts.Cadence,
		IncludeActive: opts.IncludeActive,
	}, all...)
	if err != nil {
		return nv, err
	}
	if err := ctx.Err(); err != nil {
		return health.NodeVerdict{}, err
	}
	warnMissingSensors(nv)
	return nv, nil
}

// SensorMeasurements identifies the sensor that produced a group of measurements.
type SensorMeasurements struct {
	// CollectedAt is when the sensor returned or was degraded.
	CollectedAt  time.Time
	Sensor       string
	Measurements []health.Measurement
}

// CollectMeasurementsWithTimeout runs sensors without evaluating checks.
func CollectMeasurementsWithTimeout(timeout time.Duration, sensors ...Sensor) []SensorMeasurements {
	return collectMeasurementsContext(context.Background(), timeout, sensors...)
}

func collectMeasurementsContext(ctx context.Context, timeout time.Duration, sensors ...Sensor) []SensorMeasurements {
	groups := make([]SensorMeasurements, 0, len(sensors))
	for _, s := range sensors {
		if ctx.Err() != nil {
			break
		}
		group := SensorMeasurements{Sensor: s.Name()}
		r := collectSensorContext(ctx, s, timeout)
		switch {
		case r.timedOut:
			slog.Warn("sensor collection timed out; degrading to errored measurements",
				"sensor", s.Name(), "timeout", timeout)
			group.Measurements = s.Errored(fmt.Errorf("%s sensor: %w", s.Name(), health.ErrCollectionTimeout))
		case r.err != nil:
			slog.Warn("sensor collection failed; degrading to errored measurements",
				"sensor", s.Name(), "error", r.err)
			group.Measurements = s.Errored(r.err)
		default:
			group.Measurements = r.measurements
		}
		group.CollectedAt = time.Now()
		groups = append(groups, group)
	}
	return groups
}

// warnMissingSensors logs one warning per domain that reported nothing.
//
// The SENSOR_MISSING skips in the verdict are the machine-readable
// record; this is the operator-facing half, since a sensor absent from
// the run — never registered, backend never constructed, or returning no
// entities without an error — produces no other console output at all. A
// sensor that ran and failed is not this case: it is degraded above into
// errored measurements, so its category is present and its checks fail
// Unknown with the cause attached.
func warnMissingSensors(nv health.NodeVerdict) {
	counts := make(map[health.Category]int)
	for _, v := range nv.SkippedChecks {
		if v.SkipReason == health.SensorMissing {
			counts[v.Category]++
		}
	}
	for _, cat := range slices.Sorted(maps.Keys(counts)) {
		slog.Warn("no measurement collected for domain; its checks were not assessed",
			"category", cat.String(), "skipped_checks", counts[cat])
	}
}

// sensorResult carries a sensor's raw Measure outcome from the collection
// goroutine back to the watchdog. timedOut reflects the watchdog's own
// deadline (the context), not the returned error — so a cancelled command
// that surfaces as "signal: killed" is still recognized as a timeout, and
// a sensor's unrelated internal deadline error is not.
type sensorResult struct {
	err          error
	measurements []health.Measurement
	timedOut     bool
}

// collectSensorContext runs one sensor's Measure under a timeout and returns its
// outcome.
//
// Measure runs on its own goroutine because a backend reading NVML over
// cgo cannot be cancelled mid-call: the context lets a cooperative backend
// stop early, but the select is what actually bounds the wait. On timeout
// the goroutine is abandoned — if its underlying call never returns it
// stays parked until the process exits, which is acceptable for a
// run-once tool and the only option for an uninterruptible call. The
// result channel is buffered so an abandoned goroutine can still deliver
// its result and exit instead of blocking forever on the send. A panic in
// Measure is recovered and degraded like any other failure so one bad
// backend cannot crash the whole run; a cgo segfault is not a Go panic and
// cannot be caught here.
func collectSensorContext(parent context.Context, s Sensor, timeout time.Duration) sensorResult {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	if ctx.Err() != nil {
		return sensorResult{timedOut: true}
	}

	ch := make(chan sensorResult, 1)
	finished := collect.TrackSourceCallWithTimeout(ctx, s.Name(), timeout)
	go func() {
		defer finished()
		defer func() {
			if p := recover(); p != nil {
				ch <- sensorResult{err: fmt.Errorf("%s sensor panicked: %v", s.Name(), p)}
			}
		}()
		measurements, err := s.Measure(ctx)
		ch <- sensorResult{err: err, measurements: measurements}
	}()

	select {
	case r := <-ch:
		// Whether the sensor returned a value or an error, if our deadline
		// expired it was a collection timeout — authoritative regardless of
		// what the sensor reported (a killed command shows "signal: killed",
		// not a deadline error).
		if ctx.Err() != nil {
			r.timedOut = true
		}
		return r
	case <-ctx.Done():
		return sensorResult{timedOut: true}
	}
}
