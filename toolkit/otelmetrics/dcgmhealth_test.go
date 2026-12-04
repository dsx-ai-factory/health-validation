// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package otelmetrics_test

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"

	"github.com/dsx-ai-factory/health-validation/catalog"
	"github.com/dsx-ai-factory/health-validation/catalog/dcgmhealth"
	"github.com/dsx-ai-factory/health-validation/catalog/health"
	"github.com/dsx-ai-factory/health-validation/toolkit/otelmetrics"
)

// publishCatalog evaluates measurements through the real catalog, publishes
// the verdict, and returns what the collector received.
func publishCatalog(t *testing.T, cat *catalog.Catalog, measurements ...health.Measurement) map[string]*metricspb.Metric {
	t.Helper()
	nv, err := cat.EvaluateAll(measurements...)
	if err != nil {
		t.Fatalf("EvaluateAll: %v", err)
	}
	srv, cap := newCollector(t, http.StatusOK)
	ctx := context.Background()
	p, err := otelmetrics.New(ctx, otelmetrics.Options{Endpoint: srv.URL, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = p.Shutdown(ctx) }()
	if err := p.Publish(ctx, nv); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	return cap.metricsByName(t)
}

func pointsFor(points []*metricspb.NumberDataPoint, checkID string) []*metricspb.NumberDataPoint {
	return slices.DeleteFunc(slices.Clone(points), func(dp *metricspb.NumberDataPoint) bool {
		return attrs(dp.GetAttributes())["check_id"] != checkID
	})
}

// systemCodes is the error code each system's result is reported under.
var systemCodes = map[dcgmhealth.System]int64{
	dcgmhealth.SystemPCIe: 3, dcgmhealth.SystemNVLink: 14, dcgmhealth.SystemMemory: 80, dcgmhealth.SystemInfoROM: 9,
	dcgmhealth.SystemThermal: 42, dcgmhealth.SystemPower: 12, dcgmhealth.SystemDriver: 126,
}

// gb200Checks returns the DCGM health checks that apply to GB200.
func gb200Checks() []health.CheckDefinition {
	return slices.DeleteFunc(dcgmhealth.Checks(), func(cd health.CheckDefinition) bool { return !slices.Contains(cd.Architectures, "GB200") })
}

// gpuMeasurements returns the measurement each category needs for one GPU, with
// the given systems set to the result.
func gpuMeasurements(uuid, pci string, results map[dcgmhealth.System]int64) []health.Measurement {
	var out []health.Measurement
	for _, c := range dcgmhealth.Categories() {
		m := dcgmhealth.New(c, uuid, pci)
		for system, result := range results {
			m.Set(system, result, map[int64]int64{systemCodes[system]: result}, string(system)+" incident")
		}
		out = append(out, m.Value())
	}
	return out
}

func dcgmCatalog(opts ...catalog.Option) *catalog.Catalog {
	return catalog.New(append([]catalog.Option{
		catalog.WithArchitecture("GB200"),
		catalog.WithExecutionContext(health.OperatorInfra),
	}, opts...)...)
}

// Three GPUs, each with a different outcome on a different system. Per-GPU
// results fold into one series per check: the worst severity wins and
// affected_entities counts the GPUs that are not PASS.
func TestDCGMHealthMetricsFoldPerGPUResultsPerCheck(t *testing.T) {
	var ms []health.Measurement
	ms = append(ms, gpuMeasurements("GPU-A", "0000:19:00.0", map[dcgmhealth.System]int64{dcgmhealth.SystemMemory: dcgmhealth.ResultFail, dcgmhealth.SystemPCIe: dcgmhealth.ResultFail})...)
	ms = append(ms, gpuMeasurements("GPU-B", "0000:1a:00.0", map[dcgmhealth.System]int64{dcgmhealth.SystemPower: dcgmhealth.ResultWarn, dcgmhealth.SystemNVLink: dcgmhealth.ResultWarn})...)
	for _, c := range dcgmhealth.Categories() {
		m := dcgmhealth.New(c, "GPU-C", "0000:1b:00.0")
		if c == health.GPU {
			m.AddError(errors.New("DCGM_ST_NOT_SUPPORTED"), dcgmhealth.SystemSignals(dcgmhealth.SystemThermal)...)
		}
		ms = append(ms, m.Value())
	}

	metrics := publishCatalog(t, dcgmCatalog(catalog.WithAllExperimentalChecks()), ms...)
	severity := metrics["health_validation.check.severity"].GetGauge().GetDataPoints()
	entities := metrics["health_validation.check.affected_entities"].GetGauge().GetDataPoints()

	want := map[string]struct {
		severity string
		category string
		affected int64
	}{
		"dcgm_health_pci_replay_rate":           {"CRITICAL", "pcie", 1},
		"dcgm_health_nvlink_down_shared_fabric": {"WARNING", "nvlink", 1},
		"dcgm_health_row_remap_failure":         {"CRITICAL", "gpu", 1},
		"dcgm_health_corrupt_inforom":           {"PASS", "gpu", 0},
		"dcgm_health_temp_violation":            {"UNKNOWN", "gpu", 1},
		"dcgm_health_clocks_event_power":        {"WARNING", "gpu", 1},
		"dcgm_health_gpu_recovery_reboot":       {"PASS", "gpu", 0},
	}
	for id, w := range want {
		points := pointsFor(severity, id)
		if got := activeSeverity(t, points, id); got != w.severity {
			t.Errorf("%s severity = %s, want %s", id, got, w.severity)
		}
		for _, dp := range points {
			a := attrs(dp.GetAttributes())
			if a["category"] != w.category || !strings.EqualFold(a["maturity_level"], "experimental") {
				t.Errorf("%s attributes = %v, want category %s and experimental maturity", id, a, w.category)
			}
		}
		count := pointsFor(entities, id)
		if len(count) != 1 || count[0].GetAsInt() != w.affected {
			t.Errorf("%s affected_entities = %v, want one point of %d", id, count, w.affected)
		}
	}
	if got, want := len(byCheckID(t, severity)), len(gb200Checks()); got != want {
		t.Errorf("severity series cover %d checks, want %d: one per check and no per-GPU series", got, want)
	}
}

// A recovered node must read PASS: the next run reports every check at PASS
// with an explicit zero count, which is what drives the old CRITICAL back down.
func TestDCGMHealthMetricsReportRecovery(t *testing.T) {
	metrics := publishCatalog(t, dcgmCatalog(catalog.WithAllExperimentalChecks()), gpuMeasurements("GPU-A", "0000:19:00.0", nil)...)
	entities := byCheckID(t, metrics["health_validation.check.affected_entities"].GetGauge().GetDataPoints())
	for _, cd := range gb200Checks() {
		got, ok := entities[cd.ID]
		if !ok || got != 0 {
			t.Errorf("%s affected_entities = %d (present=%v), want an explicit 0", cd.ID, got, ok)
		}
		if sev := activeSeverity(t, pointsFor(metrics["health_validation.check.severity"].GetGauge().GetDataPoints(), cd.ID), cd.ID); sev != "PASS" {
			t.Errorf("%s severity = %s, want PASS", cd.ID, sev)
		}
	}
}

// With the experimental checks left off, nothing runs: each check appears only
// on the skip gauge, as CHECK_DISABLED, and is absent from severity.
func TestDCGMHealthMetricsReportDisabledChecksAsSkipped(t *testing.T) {
	metrics := publishCatalog(t, dcgmCatalog(), gpuMeasurements("GPU-A", "0000:19:00.0", nil)...)
	skipped := metrics["health_validation.check.skipped"].GetGauge().GetDataPoints()
	severity := byCheckID(t, metrics["health_validation.check.severity"].GetGauge().GetDataPoints())
	for _, cd := range gb200Checks() {
		got := activeSkipReasons(t, pointsFor(skipped, cd.ID), cd.ID)
		if !slices.Equal(got, []string{health.CheckDisabled.String()}) {
			t.Errorf("%s skip reasons at 1 = %v, want [CHECK_DISABLED]", cd.ID, got)
		}
		if _, ok := severity[cd.ID]; ok {
			t.Errorf("%s has a severity series although it did not run", cd.ID)
		}
	}
}

// A GPU the adapter could not name yields a failure for the whole source, which
// reads as UNKNOWN on every check rather than as a PASS.
func TestDCGMHealthMetricsReportSourceFailureAsUnknown(t *testing.T) {
	var ms []health.Measurement
	for _, c := range dcgmhealth.Categories() {
		m := dcgmhealth.Errored(c, "dcgm", "", errors.New("DCGM_ST_CONNECTION_NOT_VALID"))
		m.SetEntityKey(health.SourceEntity("collect." + c.String() + ".dcgm_health"))
		ms = append(ms, m.Value())
	}
	metrics := publishCatalog(t, dcgmCatalog(catalog.WithAllExperimentalChecks()), ms...)
	severity := metrics["health_validation.check.severity"].GetGauge().GetDataPoints()
	for _, cd := range gb200Checks() {
		if got := activeSeverity(t, pointsFor(severity, cd.ID), cd.ID); got != "UNKNOWN" {
			t.Errorf("%s severity = %s, want UNKNOWN", cd.ID, got)
		}
	}
}
