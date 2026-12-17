// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	dcgmsource "github.com/dsx-ai-factory/health-validation/collect/source/dcgm"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/dsx-ai-factory/health-validation/catalog"
	"github.com/dsx-ai-factory/health-validation/catalog/catalogtest"
	"github.com/dsx-ai-factory/health-validation/catalog/cpu"
	"github.com/dsx-ai-factory/health-validation/catalog/gpu"
	"github.com/dsx-ai-factory/health-validation/catalog/health"
	"github.com/dsx-ai-factory/health-validation/catalog/nvlink"
	"github.com/dsx-ai-factory/health-validation/collect"
	"github.com/dsx-ai-factory/health-validation/collect/observation"
	gpusignals "github.com/dsx-ai-factory/health-validation/collect/signals/gpu"
	xidsignals "github.com/dsx-ai-factory/health-validation/collect/signals/xid"
	"github.com/dsx-ai-factory/health-validation/toolkit"
	"github.com/dsx-ai-factory/health-validation/toolkit/internal/gpuinventory"
	"github.com/dsx-ai-factory/health-validation/toolkit/observations"
)

const testNodeID = "node-123"

func TestEvaluateObservationBatches(t *testing.T) {
	dir := t.TempDir()
	config := dir + "/config.yaml"
	input := dir + "/observations.json"
	write := func(t *testing.T, path string, data []byte) {
		t.Helper()
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(t, config, []byte("checks:\n  gpu_count: {}\n  cpu_count: {}\n"))
	scoped := customCheck()
	scoped.ID, scoped.Architectures = "test_scoped_check", []string{"TEST-ARCH"}
	a := cadenceRunApp().WithChecks(customCheck(), scoped)
	var stdout, stderr bytes.Buffer
	if code := a.Run([]string{"collect", "--node-id", testNodeID, "--config", config}, &stdout, &stderr); code != exitOK {
		t.Fatalf("collect exit = %d: %s", code, stderr.String())
	}
	original := slices.Clone(stdout.Bytes())
	var batch observation.ObservationBatch
	if err := protojson.Unmarshal(original, &batch); err != nil {
		t.Fatal(err)
	}
	a.host = panicHost{}
	a.hostname = func() (string, error) { panic("offline evaluation used local hostname") }
	save := func(t *testing.T, batch *observation.ObservationBatch) {
		t.Helper()
		data, err := protojson.Marshal(batch)
		if err != nil {
			t.Fatal(err)
		}
		write(t, input, data)
	}
	evaluate := func(t *testing.T, want int, extra ...string) health.NodeVerdict {
		t.Helper()
		var out, diagnostics bytes.Buffer
		args := append([]string{"evaluate", "--input", input, "--config", config}, extra...)
		if code := a.Run(args, &out, &diagnostics); code != want {
			t.Fatalf("evaluate exit = %d, want %d: %s", code, want, diagnostics.String())
		}
		if want == exitError {
			if out.Len() != 0 {
				t.Fatalf("invalid input emitted a verdict: %s", out.String())
			}
			return health.NodeVerdict{}
		}
		var verdict health.NodeVerdict
		if err := json.Unmarshal(out.Bytes(), &verdict); err != nil {
			t.Fatal(err)
		}
		if verdict.NodeID != testNodeID {
			t.Fatalf("node = %q", verdict.NodeID)
		}
		return verdict
	}
	check := func(t *testing.T, verdict health.NodeVerdict, id string) health.CheckVerdict {
		t.Helper()
		for _, result := range append(verdict.CheckResults, verdict.SkippedChecks...) {
			if result.CheckID == id {
				return result
			}
		}
		t.Fatalf("missing check %s", id)
		return health.CheckVerdict{}
	}

	t.Run("collect output evaluates offline with custom checks", func(t *testing.T) {
		save(t, &batch)
		verdict := evaluate(t, exitOK)
		for _, id := range []string{"gpu_count", "cpu_count", "test_custom_check"} {
			result := check(t, verdict, id)
			if result.Severity != health.Pass || result.Skipped {
				t.Fatalf("%s = %+v", id, result)
			}
		}
	})
	t.Run("configuration and cadence", func(t *testing.T) {
		save(t, &batch)
		write(t, config, []byte("checks:\n  gpu_count:\n    expected_gpu_count: 8\n"))
		if check(t, evaluate(t, exitUnhealthy), "gpu_count").Severity != health.Critical {
			t.Fatal("override ignored")
		}
		write(t, config, []byte("disabled_checks: [gpu_count]\n"))
		if check(t, evaluate(t, exitOK), "gpu_count").SkipReason != health.CheckDisabled {
			t.Fatal("disable ignored")
		}
		write(t, config, []byte("checks:\n  gpu_count: {}\n"))
		if check(t, evaluate(t, exitOK, "--cadence", "CONTINUOUS"), "gpu_compute_apps").SkipReason != health.CadenceMismatch {
			t.Fatal("cadence ignored")
		}
	})
	t.Run("collection timeout stays a failure", func(t *testing.T) {
		failed := proto.Clone(&batch).(*observation.ObservationBatch)
		for _, current := range failed.Observations {
			if current.SignalId == "node.gpu_count" {
				current.Outcome = &observation.Observation_CollectionError{CollectionError: &observation.CollectionError{
					Source: "toolkit.node", Operation: "measure", Detail: "node sensor: collection timed out",
					Category: observation.CollectionErrorCategoryTimeout,
				}}
			}
		}
		save(t, failed)
		result := check(t, evaluate(t, exitUnhealthy), "gpu_count")
		if result.Severity != health.Unknown || !strings.Contains(strings.Join(result.Messages, " "), "timed out") {
			t.Fatalf("%+v", result)
		}
	})
	t.Run("architecture collection failure stays a failure", func(t *testing.T) {
		failed := proto.Clone(&batch).(*observation.ObservationBatch)
		for _, current := range failed.Observations {
			if current.SignalId == "node.architecture" {
				current.Outcome = &observation.Observation_CollectionError{CollectionError: &observation.CollectionError{Detail: "GPU enumeration failed", Category: observation.CollectionErrorCategorySourceError}}
			}
		}
		save(t, failed)
		if check(t, evaluate(t, exitUnhealthy), "architecture_discovery").Severity != health.Critical {
			t.Fatal("lost discovery failure")
		}
	})
	t.Run("older batches require explicit missing context", func(t *testing.T) {
		old := proto.Clone(&batch).(*observation.ObservationBatch)
		old.Observations = slices.DeleteFunc(old.Observations, func(current *observation.Observation) bool { return current.SignalId == "node.architecture" })
		save(t, old)
		evaluate(t, exitError)
		evaluate(t, exitOK, "--architecture", "GB200")
	})
	t.Run("supplied architecture must be one a check declares", func(t *testing.T) {
		old := proto.Clone(&batch).(*observation.ObservationBatch)
		old.Observations = slices.DeleteFunc(old.Observations, func(current *observation.Observation) bool { return current.SignalId == "node.architecture" })
		for _, current := range old.Observations {
			if current.SignalId == "node.gpu_count" {
				current.Outcome = &observation.Observation_Value{Value: &observation.Value{Kind: &observation.Value_IntValue{IntValue: 3}}}
			}
		}
		save(t, old)
		if check(t, evaluate(t, exitUnhealthy, "--architecture", "GB200"), "gpu_count").Severity != health.Critical {
			t.Fatal("missing GPU not reported")
		}
		// Either would skip every scoped check and pass the node.
		for _, undeclared := range []string{"GB20O", "gb200", "GB200,GB300", gpuinventory.ArchitectureUnknown} {
			evaluate(t, exitError, "--architecture", undeclared)
		}
		if result := check(t, evaluate(t, exitOK, "--architecture", "TEST-ARCH"), "test_scoped_check"); result.Severity != health.Pass || result.Skipped {
			t.Fatalf("custom architecture: %+v", result)
		}
	})
	t.Run("invalid input never emits a verdict", func(t *testing.T) {
		for _, data := range [][]byte{[]byte("{"), []byte("{}"), []byte("{\"unknown\":1}"), append(slices.Clone(original), []byte("\n{}")...)} {
			write(t, input, data)
			evaluate(t, exitError)
		}
		mixed := proto.Clone(&batch).(*observation.ObservationBatch)
		mixed.Observations[0].Target = observation.NodeTarget("other-node")
		save(t, mixed)
		evaluate(t, exitError)
		save(t, &batch)
		evaluate(t, exitError, "--node-id", "other-node")
		evaluate(t, exitError, "--architecture", "H100")
		evaluate(t, exitError, "--cadence", "invalid")
		duplicated := proto.Clone(&batch).(*observation.ObservationBatch)
		for _, current := range batch.Observations {
			if current.SignalId == "node.architecture" {
				duplicated.Observations = append(duplicated.Observations, current)
			}
		}
		save(t, duplicated)
		evaluate(t, exitError)
	})
}

func TestCollectionCategoriesWithoutConfigIncludesEveryBuiltinDomain(t *testing.T) {
	cat := catalog.New()
	categories, _, err := collectionCategories(cat, &Config{})
	if err != nil {
		t.Fatal(err)
	}
	// A domain whose checks are all experimental is off until the config enables one.
	want := 0
	for _, category := range cat.Categories() {
		if slices.ContainsFunc(cat.List(catalog.Filter{}), func(cd *health.CheckDefinition) bool {
			return cd.Category == category && cd.MaturityLevel != health.Experimental
		}) {
			want++
		}
	}
	if len(categories) != want {
		t.Fatalf("categories = %v, want every built-in domain with a stable check (%d of %v)", categories, want, cat.Categories())
	}
}

func TestCollectionCategories(t *testing.T) {
	categories, _, err := collectionCategories(catalog.New(), &Config{
		Checks: map[string]map[string]any{
			"gpu_count":     {},
			"nvlink_active": {},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(categories) != 2 || !categories[health.Node] || !categories[health.NVLink] {
		t.Fatalf("categories = %v, want node and nvlink", categories)
	}
	if categories[health.GPU] {
		t.Fatal("unselected GPU category included")
	}
}

func TestCollectionOutputEmitsObservationBatch(t *testing.T) {
	partial := gpu.GPUMeasurement{GPUID: "GPU-0", PowerLimitW: 700}
	partial.AddError(errors.New("pstate unavailable"), gpu.SignalGPUPstate)
	batch, err := collectionOutput("cycle-1", testNodeID, []toolkit.SensorMeasurements{
		{Sensor: "gpu", Measurements: []health.Measurement{partial}},
		{Sensor: "cpu", Measurements: []health.Measurement{cpu.CPUMeasurement{PossibleCPUCount: 1}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if batch.GetCollectionId() != "cycle-1" {
		t.Errorf("collection_id = %q", batch.GetCollectionId())
	}
	bySignal := make(map[string]*observation.Observation)
	for _, o := range batch.GetObservations() {
		bySignal[o.GetSignalId()] = o
	}
	if o := bySignal["gpu.power_limit_w"]; o.GetValue().GetDoubleValue() != 700 || o.GetSource() != "toolkit.gpu" {
		t.Errorf("power limit = %v", o)
	}
	if bySignal["gpu.gpu_pstate"].GetCollectionError() == nil {
		t.Errorf("pstate = %v, want a collection error", bySignal["gpu.gpu_pstate"])
	}
	if o := bySignal["cpu.possible_cpu_count"]; o.GetValue().GetIntValue() != 1 || o.GetTarget().GetNode().GetId() != testNodeID {
		t.Errorf("possible CPU count = %v, want 1 targeting node %q", o, testNodeID)
	}
}

func TestCollectCommandWritesObservationBatch(t *testing.T) {
	a := cadenceRunApp()

	var stdout, stderr bytes.Buffer
	if code := a.Run([]string{"collect", "--node-id", testNodeID}, &stdout, &stderr); code != exitOK {
		t.Fatalf("collect exit = %d; stderr = %q", code, stderr.String())
	}
	var batch observation.ObservationBatch
	if err := protojson.Unmarshal(stdout.Bytes(), &batch); err != nil {
		t.Fatalf("stdout is not an ObservationBatch: %v\n%s", err, stdout.String())
	}
	if err := observation.ValidateBatch(&batch); err != nil {
		t.Fatal(err)
	}
	if batch.GetCollectionId() == "" {
		t.Fatalf("missing collection ID:\n%s", stdout.String())
	}
	for _, want := range []func(*observation.Observation) bool{
		func(o *observation.Observation) bool {
			return o.GetSignalId() == "gpu.power_limit_w" && o.GetValue().GetDoubleValue() == 1200
		},
		func(o *observation.Observation) bool {
			return o.GetSignalId() == "cpu.numa_node_count" && o.GetTarget().GetNode().GetId() == testNodeID
		},
	} {
		if !slices.ContainsFunc(batch.GetObservations(), want) {
			t.Errorf("output is missing an expected observation:\n%s", stdout.String())
		}
	}

	// The written batch rebuilds the measurements an evaluate step needs.
	var rebuilt *gpu.GPUMeasurement
	for _, m := range observations.ToMeasurements(batch.GetObservations()) {
		if g, ok := m.(gpu.GPUMeasurement); ok && g.GPUID == "GPU-0" {
			rebuilt = &g
		}
	}
	if rebuilt == nil || rebuilt.PowerLimitW != 1200 || len(rebuilt.Errors()) != 0 {
		t.Fatalf("rebuilt GPU measurement = %+v", rebuilt)
	}
}

// customCheck is a minimal node check used to exercise the WithChecks SPI.
func customCheck() health.CheckDefinition {
	return health.CheckDefinition{
		ID:              "test_custom_check",
		Name:            "Test Custom Check",
		Category:        health.Node,
		RequiredSignals: []string{"gpu_count"},
		Thresholds: map[string]health.ThresholdSpec{
			"max_count": {
				Value:       int64(8),
				ValueType:   health.ThresholdInt64,
				Category:    health.DefaultThreshold,
				Description: "Arbitrary test threshold.",
				Unit:        "count",
			},
		},
		Rules: []health.Rule{
			{Expression: "gpu_count > max_count", Severity: health.Critical, Message: "too many"},
		},
	}
}

// TestWithChecksRegistersCustomCheck confirms a check supplied via the
// WithChecks SPI is registered into the catalog alongside the built-ins.
func TestWithChecksRegistersCustomCheck(t *testing.T) {
	cat, _, err := buildCatalog(nil, []health.CheckDefinition{customCheck()}, "", health.DriverVersion{}, health.OperatorInfra)
	if err != nil {
		t.Fatalf("buildCatalog: %v", err)
	}
	if _, err := cat.Get("test_custom_check"); err != nil {
		t.Fatalf("custom check not registered: %v", err)
	}
}

// TestWithChecksPreservesProvenance is the pass-through guard: buildCatalog
// must honor a check's author-declared classification verbatim — neither
// stamping nor rejecting it.
func TestWithChecksPreservesProvenance(t *testing.T) {
	canonical := customCheck()
	canonical.Provenance = health.NVIDIA

	cat, _, err := buildCatalog(nil, []health.CheckDefinition{canonical}, "", health.DriverVersion{}, health.OperatorInfra)
	if err != nil {
		t.Fatalf("buildCatalog: %v", err)
	}
	got, err := cat.Get("test_custom_check")
	if err != nil {
		t.Fatalf("custom check not registered: %v", err)
	}
	if got.Provenance != health.NVIDIA {
		t.Errorf("provenance = %v, want it preserved as %v (no mutation)",
			got.Provenance, health.NVIDIA)
	}
}

// TestWithChecksDuplicateIDFails confirms the duplicate-ID constraint:
// a custom check whose ID collides with a built-in (here gpu_count) makes
// catalog construction fail rather than silently shadowing.
func TestWithChecksDuplicateIDFails(t *testing.T) {
	collide := customCheck()
	collide.ID = "gpu_count" // collides with a built-in

	_, _, err := buildCatalog(nil, []health.CheckDefinition{collide}, "", health.DriverVersion{}, health.OperatorInfra)
	if err == nil {
		t.Fatal("expected duplicate-ID error, got nil")
	}
	if !strings.Contains(err.Error(), "already registered") {
		t.Errorf("error = %q, want it to mention the duplicate registration", err.Error())
	}
}

// TestWithChecksRejectsCheckWithoutRequiredSignals confirms a custom check that
// names no signals stops catalog construction instead of reading every
// measurement of its category.
func TestWithChecksRejectsCheckWithoutRequiredSignals(t *testing.T) {
	c := customCheck()
	c.RequiredSignals = nil

	_, _, err := buildCatalog(nil, []health.CheckDefinition{c}, "", health.DriverVersion{}, health.OperatorInfra)
	if err == nil {
		t.Fatal("expected a registration error, got nil")
	}
	for _, want := range []string{"registering custom check", "RequiredSignals must name at least one signal"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to contain %q", err.Error(), want)
		}
	}
}

func TestRunRejectsInvalidCustomChecks(t *testing.T) {
	const expression = "gpu_count + sibling_count > max_count"
	tests := []struct {
		edit func(*health.CheckDefinition)
		name string
		want []string
	}{
		{
			name: "undeclared rule input",
			edit: func(check *health.CheckDefinition) { check.Rules[0].Expression = expression },
			want: []string{expression, "undeclared reference to 'sibling_count'"},
		},
		{
			name: "signal and threshold overlap",
			edit: func(check *health.CheckDefinition) { check.Thresholds["gpu_count"] = check.Thresholds["max_count"] },
			want: []string{`signal and threshold share the name "gpu_count"`},
		},
		{
			name: "undeclared message input",
			edit: func(check *health.CheckDefinition) { check.Rules[0].Message = "sibling count: ${sibling_count}" },
			want: []string{`message placeholder "sibling_count" names an undeclared input`},
		},
		{
			name: "non-boolean rule",
			edit: func(check *health.CheckDefinition) { check.Rules[0].Expression = "42" },
			want: []string{`expression "42" has type int, want bool`},
		},
	}
	for _, command := range []string{"run", "collect"} {
		for _, test := range tests {
			t.Run(command+"/"+test.name, func(t *testing.T) {
				check := customCheck()
				test.edit(&check)
				calls := 0
				sensor := healthyCPU()
				sensor.calls = &calls
				a := withCleanXid(testAppWithCPU(sensor)).WithChecks(check)

				var stdout, stderr bytes.Buffer
				code := a.Run([]string{command, "--node-id", testNodeID}, &stdout, &stderr)
				if code != exitError || stdout.Len() != 0 {
					t.Errorf("exit = %d, stdout has %d bytes, want exit %d and empty stdout", code, stdout.Len(), exitError)
				}
				for _, want := range append([]string{"registering custom check", check.ID}, test.want...) {
					if !strings.Contains(stderr.String(), want) {
						t.Errorf("stderr = %q, want it to contain %q", stderr.String(), want)
					}
				}
				if calls != 0 {
					t.Errorf("CPU sensor measured %d times, want zero", calls)
				}
			})
		}
	}
}

// TestBuildCatalogAppliesArchitecture confirms a detected architecture is
// wired into the catalog: a check skips on an architecture it does not cover
// (A100 here) instead of running with the wrong thresholds.
func TestBuildCatalogAppliesArchitecture(t *testing.T) {
	cat, _, err := buildCatalog(nil, nil, "A100", health.DriverVersion{}, health.OperatorInfra)
	if err != nil {
		t.Fatalf("buildCatalog: %v", err)
	}

	v, err := cat.Evaluate("nvlink_bandwidth_count_speed",
		nvlink.NVLinkMeasurement{GPUID: "GPU-0", LinkCount: 18, SpeedMBytesPerSec: 50000})
	if err != nil {
		t.Fatal(err)
	}
	if !v.Skipped || v.SkipReason != health.ArchitectureUnsupported {
		t.Errorf("skipped=%v reason=%v, want skipped with SIGNAL_UNAVAILABLE_ARCHITECTURE on A100",
			v.Skipped, v.SkipReason)
	}
}

// echoedDriverVersion is the version the driver-echo tests discover.
const echoedDriverVersion = "575.51.03"

func mustDriverVersion(t *testing.T) health.DriverVersion {
	t.Helper()
	v, ok := health.ParseDriverVersion(echoedDriverVersion)
	if !ok {
		t.Fatalf("ParseDriverVersion(%q) failed", echoedDriverVersion)
	}
	return v
}

// driverEchoCheck goes CRITICAL when a [driverEchoMeasurement] derives
// [echoedDriverVersion].
func driverEchoCheck() health.CheckDefinition {
	return health.CheckDefinition{
		ID:              "test_driver_echo",
		Name:            "Test Driver Echo",
		Category:        health.Node,
		RequiredSignals: []string{"seen_driver"},
		Rules: []health.Rule{{
			Expression: fmt.Sprintf("seen_driver == %q", echoedDriverVersion),
			Severity:   health.Critical,
			Message:    "derivation saw the discovered driver version",
		}},
	}
}

// driverEchoMeasurement derives the driver version its catalog was built
// with, so a rule can observe what buildCatalog handed the catalog.
type driverEchoMeasurement struct {
	Count int64 `json:"echo_count"`
}

func (driverEchoMeasurement) Category() health.Category           { return health.Node }
func (driverEchoMeasurement) Errors() []health.ErroredMeasurement { return nil }
func (driverEchoMeasurement) DerivedSignals(host health.Host) map[string]any {
	return map[string]any{"seen_driver": host.DriverVersion.Raw}
}

// TestBuildCatalogAppliesDriverVersion confirms the discovered driver
// version reaches the catalog, where derived signals read it, rather than
// being dropped between discovery and evaluation.
func TestBuildCatalogAppliesDriverVersion(t *testing.T) {
	cat, _, err := buildCatalog(&Config{}, []health.CheckDefinition{driverEchoCheck()}, "GB200", mustDriverVersion(t), health.OperatorInfra)
	if err != nil {
		t.Fatalf("buildCatalog: %v", err)
	}
	got, err := cat.Evaluate("test_driver_echo", driverEchoMeasurement{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Severity != health.Critical {
		t.Errorf("Severity = %v, want CRITICAL: the driver version did not reach the catalog", got.Severity)
	}
}

// TestRunCommandPassesDriverVersion confirms runCommand hands the version
// the GPU inventory recorded to the catalog it evaluates with.
func TestRunCommandPassesDriverVersion(t *testing.T) {
	a := baseTestApp().WithChecks(driverEchoCheck())
	a.host = fakeHost{b: spyBackend{called: new(bool)}, driver: echoedDriverVersion}
	withCleanLinkFlap(a)
	withCleanXid(withCPU(a, healthyCPU()))
	// A caller adapter carries the echo into an otherwise stock run.
	withShadow(a, shadowAdapter{name: "driver-echo", category: health.Node, ms: []health.Measurement{driverEchoMeasurement{}}})

	var stdout, stderr bytes.Buffer
	a.runCommand([]string{"--node-id", "n1"}, &stdout, &stderr)

	var verdict health.NodeVerdict
	if err := json.Unmarshal(stdout.Bytes(), &verdict); err != nil {
		t.Fatalf("unmarshal verdict: %v; stdout = %s; stderr = %s", err, stdout.String(), stderr.String())
	}
	for _, v := range verdict.CheckResults {
		if v.CheckID == "test_driver_echo" {
			if v.Severity != health.Critical {
				t.Errorf("Severity = %v, want CRITICAL: the driver version did not reach the catalog", v.Severity)
			}
			return
		}
	}
	t.Fatal("test_driver_echo verdict not found")
}

// --- Per-domain backend override locks ------------------------------------

// spyBackend carries the flag the host's GPU spy sensor sets when measured.
type spyBackend struct {
	called *bool
}

// gpuSpySensor stands in for the host's built-in GPU collect sensors. It
// records whether it was measured and reports fakeHost's four GPUs as healthy
// idle GB200s on a healthy NVLink fabric.
type gpuSpySensor struct {
	called *bool
}

func (gpuSpySensor) ID() string { return "test.gpu" }
func (gpuSpySensor) Signals() collect.Signals {
	return slices.Concat(dcgmGPUSignals, processGPUSignals, gpusignals.Interconnect(), collect.Signals{
		gpusignals.FabricManagerStatus, gpusignals.NVLinkFabricBandwidthDegraded, gpusignals.NVLinkFabricRouteRecoveryActive,
		gpusignals.NVLinkFabricRouteUnhealthy, gpusignals.NVLinkFabricAccessTimeoutRecovery,
	})
}

// GB200 NVLink defaults the built-in checks expect.
const (
	spyGPUs      = 4
	spyLinks     = 18
	spyLinkSpeed = 53125
)

func (s gpuSpySensor) Measure(_ context.Context, opts ...collect.OpOption) (*observation.ObservationBatch, error) {
	*s.called = true
	op := collect.NewOp(opts...)
	selected, err := op.Signals(s.Signals())
	if err != nil {
		return nil, err
	}
	batch := &observation.ObservationBatch{CollectionId: op.Cycle().CollectionID()}
	now := timestamppb.Now()
	emit := func(signal collect.Signal, target *observation.ObservationTarget, value *observation.Value) {
		batch.Observations = append(batch.Observations, &observation.Observation{
			SignalId: signal.ID(), Source: s.ID(), Target: target, ObservedAt: now, Unit: signal.Unit(),
			Outcome: &observation.Observation_Value{Value: value},
		})
	}
	uintValue := func(v uint64) *observation.Value {
		return &observation.Value{Kind: &observation.Value_UintValue{UintValue: v}}
	}
	perLink := map[collect.Signal]uint64{gpusignals.NVLinkState: 1, gpusignals.NVLinkEndpointSpeed: spyLinkSpeed}
	for _, capability := range gpusignals.EndpointCapabilitySignals() {
		perLink[capability] = 1
	}
	for i := range spyGPUs {
		uuid := fmt.Sprintf("GPU-%d", i)
		target := observation.GPUTarget(uuid)
		for _, signal := range selected {
			if v, ok := perLink[signal]; ok {
				for link := range uint32(spyLinks) {
					emit(signal, observation.NVLinkEndpointTarget(uuid, link), uintValue(v))
				}
				continue
			}
			value := &observation.Value{Kind: &observation.Value_BoolValue{BoolValue: false}}
			switch signal {
			case gpusignals.PowerDraw:
				value.Kind = &observation.Value_DoubleValue{DoubleValue: 700}
			case gpusignals.PowerLimitRequested, gpusignals.PowerLimitEnforced:
				value.Kind = &observation.Value_DoubleValue{DoubleValue: 1200}
			case gpusignals.PerformanceState:
				value.Kind = &observation.Value_IntValue{IntValue: 0}
			case gpusignals.ProcessCount:
				value.Kind = &observation.Value_UintValue{UintValue: 0}
			case gpusignals.FabricManagerStatus:
				value.Kind = &observation.Value_IntValue{IntValue: gpusignals.FabricManagerStatusSuccess}
			case gpusignals.NVLinkLinkCount:
				value = uintValue(spyLinks)
			case gpusignals.NVLinkSpeedCommon:
				value = uintValue(spyLinkSpeed)
			case gpusignals.NVLinkP2PStatus:
				for peer := range spyGPUs {
					if peer != i {
						emit(signal, observation.GPUPairTarget(uuid, fmt.Sprintf("GPU-%d", peer)), uintValue(0))
					}
				}
				continue
			case gpusignals.ProcessCmdline:
				batch.Observations = append(batch.Observations, observation.NewNoValueObservation(signal.ID(), signal.Unit(), s.ID(), target, now,
					&observation.NoValue{Reason: observation.NoValueReasonNoTargets}))
				continue
			}
			emit(signal, target, value)
		}
	}
	return batch, nil
}

// fakeHost stands in for the platform host backend so these tests run anywhere
// (no NVML, no cgo). Installed by overwriting App.host.
//
// Its inventory is a healthy GB200 node: runCommand Evaluates the full builtin
// catalog, so discovery must find a real generation.
// catalogtest.DummyArchitecture would skip scoped checks (see
// TestNUMANodeCountReachesVerdict).
type fakeHost struct {
	b      spyBackend
	driver string
}

func (h fakeHost) gpuSensors() []collect.Sensor {
	return []collect.Sensor{gpuSpySensor{called: h.b.called}}
}

func (fakeHost) setDCGMHealthWatch(*dcgmsource.HealthWatchOptions) {}
func (h fakeHost) gpuInventory() *gpuinventory.Inventory {
	return gpuinventory.New(func() (gpuinventory.Reader, error) {
		return inventoryReader{gpus: 4, model: "NVIDIA GB200", driver: h.driver}, nil
	})
}
func (fakeHost) releaseCycle() error { return nil }
func (fakeHost) close() error        { return nil }

// inventoryReader reports a basic inventory of identical GPUs without NVML.
// An empty driver leaves the driver version unrecorded.
type inventoryReader struct {
	model  string
	driver string
	gpus   int
}

func (inventoryReader) ID() string { return "fake" }

// Read gives synthetic GPUs stable PCI addresses for joins across collection sources.
func (r inventoryReader) Read(context.Context) (*observation.GPUInventorySnapshot, error) {
	inventory := &observation.GPUInventory{}
	for i := range r.gpus {
		uuid, model := fmt.Sprintf("GPU-%d", i), r.model
		busID := fmt.Sprintf("0000:%02x:00.0", i+1)
		entry := &observation.GPUInventoryEntry{SourceIndex: uint32(i), Gpu: &observation.GPUDevice{Uuid: &uuid, Model: &model, BusId: &busID}}
		if r.driver != "" {
			driver := r.driver
			entry.Gpu.DriverVersion = &driver
		}
		inventory.Entries = append(inventory.Entries, entry)
	}
	return &observation.GPUInventorySnapshot{Source: "fake", Outcome: &observation.GPUInventorySnapshot_Inventory{Inventory: inventory}}, nil
}

// panicHost ensures invalid input returns before touching the host backend.
type panicHost struct{}

func (panicHost) gpuSensors() []collect.Sensor { panic("unexpected GPU sensor access") }
func (panicHost) setDCGMHealthWatch(*dcgmsource.HealthWatchOptions) {
	panic("unexpected DCGM health watch")
}
func (panicHost) gpuInventory() *gpuinventory.Inventory { panic("unexpected GPU inventory access") }
func (panicHost) releaseCycle() error                   { panic("unexpected host cycle release") }
func (panicHost) close() error                          { panic("unexpected host backend close") }
func TestRunCommandRejectsInvalidNodeID(t *testing.T) {
	tests := []struct {
		name          string
		builderNodeID string
		args          []string
		withBuilder   bool
	}{
		{name: "whitespace builder value", builderNodeID: " \t ", withBuilder: true},
		{name: "whitespace flag value", args: []string{"--node-id", " \t "}},
		{name: "whitespace flag overrides builder", builderNodeID: testNodeID, withBuilder: true, args: []string{"--node-id", " \t "}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := New().WithProgramName("test")
			if tt.withBuilder {
				a.WithNodeID(tt.builderNodeID)
			}
			a.hostname = func() (string, error) {
				panic("unexpected hostname lookup")
			}
			a.host = panicHost{}

			var stdout, stderr bytes.Buffer
			args := append([]string{"run"}, tt.args...)
			if code := a.Run(args, &stdout, &stderr); code != exitError {
				t.Errorf("Run exit = %d, want %d", code, exitError)
			}
			if stdout.Len() != 0 {
				t.Errorf("stdout = %q, want no verdict", stdout.String())
			}
			if !strings.Contains(stderr.String(), "--node-id must not be empty") {
				t.Errorf("stderr = %q, want empty node ID error", stderr.String())
			}
		})
	}
}

// TestRunCommandDefaultsNodeIDToHostname uses the normalized hostname when no node ID is supplied.
func TestRunCommandDefaultsNodeIDToHostname(t *testing.T) {
	const hostname = "nvl72d014-T02"
	hostnameCalls := 0
	a := baseTestApp()
	a.hostname = func() (string, error) {
		hostnameCalls++
		return "  " + hostname + "  ", nil
	}
	withCleanLinkFlap(a)
	withCleanXid(withCPU(a, healthyCPU()))

	var stdout, stderr bytes.Buffer
	if code := a.runCommand(nil, &stdout, &stderr); code != exitOK {
		t.Fatalf("runCommand exit = %d, want %d; stderr = %q", code, exitOK, stderr.String())
	}

	var verdict health.NodeVerdict
	if err := json.Unmarshal(stdout.Bytes(), &verdict); err != nil {
		t.Fatalf("unmarshal verdict: %v; stdout = %s", err, stdout.String())
	}
	if verdict.NodeID != hostname {
		t.Errorf("NodeID = %q, want hostname %q", verdict.NodeID, hostname)
	}
	if hostnameCalls != 1 {
		t.Errorf("hostname lookup calls = %d, want 1", hostnameCalls)
	}
}

func TestRunCommandRejectsInvalidHostname(t *testing.T) {
	lookupErr := errors.New("hostname unavailable")
	tests := []struct {
		hostname func() (string, error)
		name     string
		want     string
	}{
		{
			name: "lookup failure",
			hostname: func() (string, error) {
				return "", lookupErr
			},
			want: lookupErr.Error(),
		},
		{
			name: "empty hostname",
			hostname: func() (string, error) {
				return " \t ", nil
			},
			want: "empty value",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := New().WithProgramName("test")
			a.hostname = tt.hostname
			a.host = panicHost{}

			var stdout, stderr bytes.Buffer
			if code := a.Run([]string{"run"}, &stdout, &stderr); code != exitError {
				t.Errorf("Run exit = %d, want %d", code, exitError)
			}
			if stdout.Len() != 0 {
				t.Errorf("stdout = %q, want no verdict", stdout.String())
			}
			if !strings.Contains(stderr.String(), "hostname") ||
				!strings.Contains(stderr.String(), "--node-id") ||
				!strings.Contains(stderr.String(), tt.want) {
				t.Errorf("stderr = %q, want hostname error %q with --node-id guidance", stderr.String(), tt.want)
			}
		})
	}
}

func TestVersionDoesNotResolveHostname(t *testing.T) {
	a := New().WithProgramName("test")
	a.hostname = func() (string, error) {
		panic("unexpected hostname lookup")
	}
	a.host = panicHost{}

	var stdout, stderr bytes.Buffer
	if code := a.Run([]string{"version", "--short"}, &stdout, &stderr); code != exitOK {
		t.Fatalf("Run exit = %d, want %d; stderr = %q", code, exitOK, stderr.String())
	}
}

func TestRunCommandRejectsUnexpectedArguments(t *testing.T) {
	a := New().WithProgramName("test").WithNodeID("builder-node")
	a.host = panicHost{}

	var stdout, stderr bytes.Buffer
	if code := a.Run([]string{"run", "unexpected", "--node-id", "target"}, &stdout, &stderr); code != exitError {
		t.Errorf("Run exit = %d, want %d", code, exitError)
	}
	if stdout.Len() != 0 {
		t.Errorf("stdout = %q, want no verdict", stdout.String())
	}
	if !strings.Contains(stderr.String(), `unexpected argument "unexpected"`) {
		t.Errorf("stderr = %q, want unexpected argument error", stderr.String())
	}
}

// TestRunCommandNodeIDFlagOverridesBuilder gives an explicit flag precedence without hostname lookup.
func TestRunCommandNodeIDFlagOverridesBuilder(t *testing.T) {
	a := baseTestApp().WithNodeID("builder-node")
	a.hostname = func() (string, error) {
		panic("unexpected hostname lookup")
	}
	withCleanLinkFlap(a)
	withCleanXid(withCPU(a, healthyCPU()))

	var stdout, stderr bytes.Buffer
	if code := a.runCommand([]string{"--node-id", "  cli-node  "}, &stdout, &stderr); code != exitOK {
		t.Fatalf("runCommand exit = %d, want %d; stderr = %q", code, exitOK, stderr.String())
	}

	var verdict health.NodeVerdict
	if err := json.Unmarshal(stdout.Bytes(), &verdict); err != nil {
		t.Fatalf("unmarshal verdict: %v; stdout = %s", err, stdout.String())
	}
	if verdict.NodeID != "cli-node" {
		t.Errorf("NodeID = %q, want %q", verdict.NodeID, "cli-node")
	}
}

// TestRunNodeIDFlagOverridesHostname exercises flag precedence through the public CLI entry point.
func TestRunNodeIDFlagOverridesHostname(t *testing.T) {
	a := baseTestApp()
	a.hostname = func() (string, error) {
		panic("unexpected hostname lookup")
	}
	withCleanLinkFlap(a)
	withCleanXid(withCPU(a, healthyCPU()))

	var stdout, stderr bytes.Buffer
	if code := a.Run([]string{"run", "--node-id", "cli-node"}, &stdout, &stderr); code != exitOK {
		t.Fatalf("Run exit = %d, want %d; stderr = %q", code, exitOK, stderr.String())
	}

	var verdict health.NodeVerdict
	if err := json.Unmarshal(stdout.Bytes(), &verdict); err != nil {
		t.Fatalf("unmarshal verdict: %v; stdout = %s", err, stdout.String())
	}
	if verdict.NodeID != "cli-node" {
		t.Errorf("NodeID = %q, want %q", verdict.NodeID, "cli-node")
	}
}

// TestDefaultUsesHostBackend confirms the host's GPU sensors are the default
// GPU source.
func TestDefaultUsesHostBackend(t *testing.T) {
	var hostGPUCalled bool

	a := New().WithNodeID("  builder-node  ")
	a.hostname = func() (string, error) {
		panic("unexpected hostname lookup")
	}
	a.host = fakeHost{b: spyBackend{called: &hostGPUCalled}}
	healthyInfiniBand(withCPU(a, healthyCPU()))
	withPCI(a, spyGPUs, 64)

	var stdout, stderr bytes.Buffer
	// This asserts which backend was read; the verdict severity is irrelevant, so
	// guard only against a hard collection failure (exitError).
	if code := a.runCommand(nil, &stdout, &stderr); code == exitError {
		t.Fatalf("runCommand exit = %d (collection failed), stderr = %q", code, stderr.String())
	}

	if !hostGPUCalled {
		t.Error("default path did not collect from the host GPU backend")
	}

	var verdict health.NodeVerdict
	if err := json.Unmarshal(stdout.Bytes(), &verdict); err != nil {
		t.Fatalf("unmarshal verdict: %v; stdout = %s", err, stdout.String())
	}
	if verdict.NodeID != "builder-node" {
		t.Errorf("NodeID = %q, want %q", verdict.NodeID, "builder-node")
	}
}

// TestWithCollectReplacesSysfsCPU verifies an explicit claim replaces CPU sysfs reads.
func TestWithCollectReplacesSysfsCPU(t *testing.T) {
	cpuCalls := 0
	a := baseTestApp()
	withCleanXid(withCPU(a, cpuAppSensor{calls: &cpuCalls, possible: 8, online: 8, numa: 34}))
	withCleanLinkFlap(a)

	var stdout, stderr bytes.Buffer
	if code := a.runCommand(nil, &stdout, &stderr); code != exitOK {
		t.Fatalf("runCommand exit = %d, want exitOK; stderr = %q", code, stderr.String())
	}
	if cpuCalls != 1 {
		t.Fatalf("claimed CPU sensor measured %d times, want 1", cpuCalls)
	}

	var verdict health.NodeVerdict
	if err := json.Unmarshal(stdout.Bytes(), &verdict); err != nil {
		t.Fatalf("unmarshal verdict: %v; stdout = %s", err, stdout.String())
	}

	var matches []health.CheckVerdict
	for _, result := range verdict.CheckResults {
		if result.CheckID == "cpu_count" {
			matches = append(matches, result)
		}
	}
	if len(matches) != 1 {
		t.Fatalf("cpu_count results = %d, want 1", len(matches))
	}
	result := matches[0]
	if result.Category != health.CPU {
		t.Errorf("Category = %v, want CPU", result.Category)
	}
	if result.Severity != health.Pass {
		t.Errorf("Severity = %v, want PASS", result.Severity)
	}
	if got := result.ObservedValues[cpu.SignalPossibleCPUCount]; got != float64(8) {
		t.Errorf("possible_cpu_count = %v, want 8", got)
	}
	if got := result.ObservedValues[cpu.SignalOnlineCPUCount]; got != float64(8) {
		t.Errorf("online_cpu_count = %v, want 8", got)
	}
}

// The CPU sensor feeds two checks from one measurement. Pin that a NUMA
// topology mismatch reaches the emitted verdict through the real run path,
// which a direct catalog evaluation cannot establish.
func TestNUMANodeCountReachesVerdict(t *testing.T) {
	a := baseTestApp()
	withCleanXid(withCPU(a, cpuAppSensor{possible: 8, online: 8, numa: 33}))
	withCleanLinkFlap(a)

	var stdout, stderr bytes.Buffer
	if code := a.runCommand(nil, &stdout, &stderr); code != exitUnhealthy {
		t.Fatalf("runCommand exit = %d, want %d; stderr = %q", code, exitUnhealthy, stderr.String())
	}

	var verdict health.NodeVerdict
	if err := json.Unmarshal(stdout.Bytes(), &verdict); err != nil {
		t.Fatalf("unmarshal verdict: %v; stdout = %s", err, stdout.String())
	}

	var matches []health.CheckVerdict
	for _, result := range verdict.CheckResults {
		if result.CheckID == "numa_node_count" {
			matches = append(matches, result)
		}
	}
	if len(matches) != 1 {
		t.Fatalf("numa_node_count results = %d, want 1", len(matches))
	}
	result := matches[0]
	if result.Category != health.CPU {
		t.Errorf("Category = %v, want CPU", result.Category)
	}
	if result.Severity != health.Critical {
		t.Errorf("Severity = %v, want CRITICAL (33 != expected 34)", result.Severity)
	}
	if !result.RecommendedAction.Equal(health.GenericDrain()) {
		t.Errorf("RecommendedAction = %v, want generic reset/restart/escalate ladder", result.RecommendedAction)
	}
	if got := result.ObservedValues[cpu.SignalNUMANodeCount]; got != float64(33) {
		t.Errorf("numa_node_count = %v, want 33", got)
	}
}

// --- CLI exit-code policy -------------------------------------------------

func TestWriteVerdict_MonitorPreservesUnhealthyExit(t *testing.T) {
	for _, severity := range []health.Severity{health.Critical, health.Unknown} {
		t.Run(severity.String(), func(t *testing.T) {
			action := health.MonitorWith(health.RemediationActionUpdateSWFW)
			verdict := health.AggregateNodeVerdict([]health.CheckVerdict{{
				CheckID:           "custom_monitor",
				Category:          health.GPU,
				Severity:          severity,
				RecommendedAction: action,
			}})
			var stdout, stderr bytes.Buffer
			if code := writeVerdict(verdict, "test", "node-1", &stdout, &stderr); code != exitUnhealthy {
				t.Fatalf("writeVerdict exit = %d, want %d; stderr = %q", code, exitUnhealthy, stderr.String())
			}
			var got health.NodeVerdict
			if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
				t.Fatalf("decode verdict: %v", err)
			}
			if got.OverallSeverity != severity || !got.RecommendedAction.Equal(action) {
				t.Errorf("verdict severity/action = %v/%v, want %v/%v", got.OverallSeverity, got.RecommendedAction, severity, action)
			}
		})
	}
}

// TestExitCodeForVerdict pins the verdict→exit-code policy. exitError (2) is
// unreachable here by design — it belongs to the no-verdict path (TestEvaluate*).
func TestExitCodeForVerdict(t *testing.T) {
	cases := []struct {
		sev  health.Severity
		want int
	}{
		{health.Pass, exitOK},
		{health.Info, exitOK},
		{health.Warning, exitOK},
		{health.Critical, exitUnhealthy},
		{health.Unknown, exitUnhealthy},
	}
	for _, c := range cases {
		nv := health.NodeVerdict{OverallSeverity: c.sev}
		if got := exitCodeForVerdict(nv); got != c.want {
			t.Errorf("exitCodeForVerdict(%v) = %d, want %d", c.sev, got, c.want)
		}
	}
}

// TestEvaluateExitCodes drives evaluate end-to-end across its verdict exit
// codes. The custom check is CRITICAL when gpu_count > 8, so the count picks
// the verdict. A backend that fails to collect no longer aborts the run: the
// failure is degraded to an errored measurement that fails the dependent
// check Unknown, so it exits exitUnhealthy (a produced UNKNOWN verdict) with
// the verdict still written — not exitError, which is reserved for the case
// where no verdict is produced at all.
func TestEvaluateExitCodes(t *testing.T) {
	for _, tc := range []struct {
		source collect.Sensor
		name   string
		want   int
	}{
		{agentNodeCountSource(16), "critical verdict", exitUnhealthy},
		{agentNodeCountSource(4), "healthy verdict", exitOK},
		{failingAgentNodeSource{}, "collection failure", exitUnhealthy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := withAgentSource(cadenceRunApp(), tc.source)
			verdict, err := a.evaluateOnce(context.Background(), &Config{}, evaluationRequest{NodeID: testNodeID, ExecutionContext: health.TenantGuest})
			if err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			if code := writeVerdict(verdict, "test", testNodeID, &stdout, &stderr); code != tc.want {
				t.Fatalf("exit = %d, want %d: %s", code, tc.want, &stderr)
			}
			var output health.NodeVerdict
			if err := json.Unmarshal(stdout.Bytes(), &output); err != nil {
				t.Fatal(err)
			}
			if output.NodeID != testNodeID {
				t.Fatalf("NodeID = %q", output.NodeID)
			}
		})
	}
}

func TestWriteVerdictNodeID(t *testing.T) {
	t.Run("stamps a value copy", func(t *testing.T) {
		input := health.NodeVerdict{NodeID: "upstream", CatalogVersion: "upstream"}
		var stdout, stderr bytes.Buffer
		if code := writeVerdict(input, "test", "  node-123  ", &stdout, &stderr); code != exitOK {
			t.Fatalf("writeVerdict exit = %d, want %d; stderr = %q", code, exitOK, stderr.String())
		}

		var output health.NodeVerdict
		if err := json.Unmarshal(stdout.Bytes(), &output); err != nil {
			t.Fatalf("unmarshal verdict: %v; stdout = %s", err, stdout.String())
		}
		if output.NodeID != testNodeID {
			t.Errorf("output NodeID = %q, want %q", output.NodeID, testNodeID)
		}
		if got, want := output.CatalogVersion, "upstream"; got != want {
			t.Errorf("output CatalogVersion = %q, want %q", got, want)
		}
		if input.NodeID != "upstream" {
			t.Errorf("input NodeID = %q, want the original value", input.NodeID)
		}
		if input.CatalogVersion != "upstream" {
			t.Errorf("input CatalogVersion = %q, want the original value", input.CatalogVersion)
		}
	})

	t.Run("rejects whitespace", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		verdict := health.NodeVerdict{NodeID: "upstream"}
		if code := writeVerdict(verdict, "test", " \t ", &stdout, &stderr); code != exitError {
			t.Errorf("writeVerdict exit = %d, want %d", code, exitError)
		}
		if stdout.Len() != 0 {
			t.Errorf("stdout = %q, want no verdict", stdout.String())
		}
		if !strings.Contains(stderr.String(), "node ID is required") {
			t.Errorf("stderr = %q, want required node ID error", stderr.String())
		}
	})
}

// erroringHost is a hostBackend whose architecture discovery fails while its
// GPU sensors would still collect — the dangerous case where discovery
// errors (e.g. transiently) but collection would otherwise succeed and be
// evaluated against the wrong architecture's thresholds.
type erroringHost struct {
	b spyBackend
}

func (h erroringHost) gpuSensors() []collect.Sensor {
	return []collect.Sensor{gpuSpySensor{called: h.b.called}}
}

func (erroringHost) setDCGMHealthWatch(*dcgmsource.HealthWatchOptions) {}
func (erroringHost) gpuInventory() *gpuinventory.Inventory {
	return gpuinventory.New(func() (gpuinventory.Reader, error) { return inventoryReader{}, nil })
}
func (erroringHost) releaseCycle() error { return nil }
func (erroringHost) close() error        { return nil }

// TestRunCommandArchDiscoveryFailureDrains confirms an architecture-discovery
// error yields a Critical verdict and does NOT collect: a healthy node is not
// silently evaluated against the wrong thresholds, and a dead node does not
// skip its way to PASS. The Critical verdict maps to exitUnhealthy.
func TestRunCommandArchDiscoveryFailureDrains(t *testing.T) {
	var collected bool
	cpuCalls := 0
	a := New()
	a.hostname = func() (string, error) {
		return "  nvl72d014-T02  ", nil
	}
	a.host = erroringHost{b: spyBackend{called: &collected}}
	withCPU(a, cpuAppSensor{calls: &cpuCalls, possible: 1, online: 1})

	var stdout, stderr bytes.Buffer
	if code := a.runCommand(nil, &stdout, &stderr); code != exitUnhealthy {
		t.Fatalf("runCommand exit = %d, want exitUnhealthy (Critical discovery verdict); stderr = %q", code, stderr.String())
	}

	var v health.NodeVerdict
	if err := json.Unmarshal(stdout.Bytes(), &v); err != nil {
		t.Fatalf("unmarshal verdict: %v; stdout = %s", err, stdout.String())
	}
	if v.OverallSeverity != health.Critical {
		t.Errorf("OverallSeverity = %v, want Critical on discovery failure", v.OverallSeverity)
	}
	if v.NodeID != "nvl72d014-T02" {
		t.Errorf("NodeID = %q, want %q", v.NodeID, "nvl72d014-T02")
	}
	// The synthetic verdict has no CheckDefinition to copy a scope from, so it is
	// set by hand. Unenumerable GPUs are a node-local condition.
	if len(v.CheckResults) != 1 {
		t.Fatalf("CheckResults = %d, want 1", len(v.CheckResults))
	}
	if got := v.CheckResults[0]; got.CheckID != "architecture_discovery" || got.ConditionScope != health.NodeScope {
		t.Errorf("check result = {id:%q scope:%v}, want {architecture_discovery NODE}", got.CheckID, got.ConditionScope)
	}
	if got := v.CheckResults[0].RecommendedAction; !got.Equal(health.GenericDrain()) {
		t.Errorf("RecommendedAction = %+v, want the generic drain", got)
	}
	if collected {
		t.Error("collected measurements despite discovery failure; must not evaluate against wrong thresholds")
	}
	if cpuCalls != 0 {
		t.Error("collected CPU measurements despite discovery failure")
	}
}

// busyHost is an erroringHost whose inventory source refuses discovery
// because an earlier call in this process is still running.
type busyHost struct{ erroringHost }

func (busyHost) gpuInventory() *gpuinventory.Inventory {
	return gpuinventory.New(func() (gpuinventory.Reader, error) {
		return nil, fmt.Errorf("open NVML: %w", gpuinventory.ErrSourceBusy)
	})
}

// openFailedHost is an erroringHost whose inventory source fails to open for
// a reason other than a busy source.
type openFailedHost struct{ erroringHost }

func (openFailedHost) gpuInventory() *gpuinventory.Inventory {
	return gpuinventory.New(func() (gpuinventory.Reader, error) {
		return nil, errors.New("open NVML: driver not loaded")
	})
}

// Only a busy source turns a discovery failure into an Unknown
// retry_collection; any other open error stays a Critical generic drain.
func TestRunCommandDiscoveryOpenFailureAction(t *testing.T) {
	var collected bool
	spy := erroringHost{b: spyBackend{called: &collected}}
	for name, tc := range map[string]struct {
		host     hostBackend
		want     health.RecommendedAction
		severity health.Severity
	}{
		"busy":  {host: busyHost{spy}, want: health.Drain(health.RemediationActionRetryCollection), severity: health.Unknown},
		"other": {host: openFailedHost{spy}, want: health.GenericDrain(), severity: health.Critical},
	} {
		t.Run(name, func(t *testing.T) {
			a := New()
			a.host = tc.host
			var stdout, stderr bytes.Buffer
			if code := a.runCommand([]string{"--node-id", testNodeID}, &stdout, &stderr); code != exitUnhealthy {
				t.Fatalf("runCommand exit = %d, want exitUnhealthy; stderr = %q", code, stderr.String())
			}
			var v health.NodeVerdict
			if err := json.Unmarshal(stdout.Bytes(), &v); err != nil {
				t.Fatalf("unmarshal verdict: %v; stdout = %s", err, stdout.String())
			}
			if len(v.CheckResults) != 1 || v.CheckResults[0].CheckID != "architecture_discovery" ||
				!v.CheckResults[0].RecommendedAction.Equal(tc.want) || !v.RecommendedAction.Equal(tc.want) ||
				v.CheckResults[0].Severity != tc.severity || v.OverallSeverity != tc.severity {
				t.Fatalf("verdict = %+v, want one %v architecture_discovery result recommending %+v", v, tc.severity, tc.want)
			}
		})
	}
	if collected {
		t.Error("collected measurements despite discovery failure")
	}
}

func verdictHasCheck(nv health.NodeVerdict, id string) bool {
	for _, v := range nv.CheckResults {
		if v.CheckID == id {
			return true
		}
	}
	for _, v := range nv.SkippedChecks {
		if v.CheckID == id {
			return true
		}
	}
	return false
}

func TestXidTimeFlags(t *testing.T) {
	for _, command := range []string{"run", "collect"} {
		t.Run(command, func(t *testing.T) {
			dir := t.TempDir()
			argsPath := filepath.Join(dir, "args")
			t.Setenv("XID_TEST_ARGS", argsPath)
			t.Setenv("XID_TEST_ENTRIES", filepath.Join(dir, "entries"))
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$XID_TEST_ARGS\"\ncat \"$XID_TEST_ENTRIES\"\n"
			if err := os.WriteFile(filepath.Join(dir, "journalctl"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			entries := `{"__CURSOR":"gpu1","__REALTIME_TIMESTAMP":"1792600000000000","_BOOT_ID":"0123456789abcdef0123456789abcdef","MESSAGE":"NVRM: Xid (PCI:0008:06:00): 79"}` + "\n" +
				`{"__CURSOR":"gpu2","__REALTIME_TIMESTAMP":"1792599999000000","_BOOT_ID":"0123456789abcdef0123456789abcdef","MESSAGE":"NVRM: Xid (PCI:0009:06:00): 48"}` + "\n"
			if err := os.WriteFile(filepath.Join(dir, "entries"), []byte(entries), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, tt := range []struct {
				flags []string
				// journal overrides the expected journalctl bounds, which widen
				// fractional flags outward to whole seconds.
				journal []string
				want79  bool
				want48  bool
			}{
				{nil, nil, true, true},
				{[]string{"--xid-from", "0"}, nil, true, true},
				// --xid-to is inclusive: an entry on the end second is kept, a later one is not.
				{[]string{"--xid-to", "1792600000"}, nil, true, true},
				{[]string{"--xid-to", "1792599999"}, nil, false, true},
				{[]string{"--xid-from", "1792600000", "--xid-to", "1792603600"}, nil, false, false},
				{[]string{"--xid-from", "0008:06:00=1792600000"}, nil, false, true},
				{[]string{"--xid-from", "0008:06:00=1792600000", "--xid-from", "0009:06:00=1792599999"}, nil, false, false},
				{[]string{"--xid-from", "1792600000", "--xid-from", "0009:06:00=0"}, nil, false, true},
				// Fractional bounds cut inside a second, at the journal's microsecond.
				{[]string{"--xid-from", "1792599999.5"}, []string{"--since=@1792599999"}, true, false},
				{[]string{"--xid-to", "1792599999.000001"}, []string{"--until=@1792600000"}, false, true},
				{[]string{"--xid-from", "1792599999.999999", "--xid-to", "1792600000"}, []string{"--since=@1792599999", "--until=@1792600000"}, true, false},
				{[]string{"--xid-from", "0008:06:00=1792599999.999999", "--xid-from", "0009:06:00=1792599998.5"}, nil, true, true},
			} {
				a := testApp()
				var stdout, stderr bytes.Buffer
				args := append([]string{command, "--node-id", testNodeID}, tt.flags...)
				if code := a.Run(args, &stdout, &stderr); code == exitError {
					t.Fatalf("%v: stderr = %s", args, stderr.String())
				}
				found := map[int64]bool{}
				if command == "run" {
					var verdict health.NodeVerdict
					if err := json.Unmarshal(stdout.Bytes(), &verdict); err != nil {
						t.Fatal(err)
					}
					for _, result := range verdict.CheckResults {
						if result.Severity == health.Critical {
							switch result.CheckID {
							case "gpu_xid_79":
								found[79] = true
							case "gpu_xid_48":
								found[48] = true
							}
						}
					}
				} else {
					var batch observation.ObservationBatch
					if err := protojson.Unmarshal(stdout.Bytes(), &batch); err != nil {
						t.Fatal(err)
					}
					for _, o := range batch.GetObservations() {
						if o.GetSignalId() == "xid.xid_counts" {
							var counts map[int64]int64
							if err := json.Unmarshal([]byte(o.GetValue().GetStringValue()), &counts); err != nil {
								t.Fatal(err)
							}
							for code, count := range counts {
								found[code] = count > 0
							}
						}
					}
				}
				if found[79] != tt.want79 || found[48] != tt.want48 {
					t.Fatalf("%v: observed Xids = %v, want 79=%v, 48=%v; output=%s", args, found, tt.want79, tt.want48, stdout.String())
				}
				data, err := os.ReadFile(argsPath)
				if err != nil {
					t.Fatal(err)
				}
				want := []string{"--dmesg", "--boot", "--no-pager", "--quiet", "--output=json", "--output-fields=MESSAGE", "--all"}
				perGPU := slices.ContainsFunc(tt.flags, func(value string) bool { return strings.Contains(value, "=") })
				if tt.journal != nil {
					want = append(want, tt.journal...)
				} else if !perGPU {
					for i, value := range tt.flags {
						switch value {
						case "--xid-from":
							want = append(want, "--since=@"+tt.flags[i+1])
						case "--xid-to":
							want = append(want, "--until=@"+tt.flags[i+1])
						}
					}
				}
				if got := strings.Split(strings.TrimSpace(string(data)), "\n"); !slices.Equal(got, want) {
					t.Fatalf("journalctl args = %v, want %v", got, want)
				}
			}
		})
	}
}

func TestInvalidXidTimeFlags(t *testing.T) {
	for _, command := range []string{"run", "collect"} {
		for _, flags := range [][]string{
			{"--xid-from", "invalid"},
			{"--xid-to", "1.1234567"},
			{"--xid-to", "1."},
			{"--xid-to", ".5"},
			{"--xid-to", "1.5x"},
			{"--xid-to", "1e3"},
			{"--xid-from", "-0.5"},
			{"--xid-from", "0008:06:00=1.1234567"},
			{"--xid-from", "9223372036854775808"},
			{"--xid-from", "9223372036855"},
			{"--xid-from", "-1"},
			{"--xid-to", "0"},
			{"--xid-to", "-1"},
			{"--xid-from", "100", "--xid-to", "100"},
			{"--xid-from", "101", "--xid-to", "100"},
			{"--xid-from", "0008:06:00=-1"},
			{"--xid-from", "0008:06:00=100", "--xid-to", "100"},
			{"--xid-from", "0008:06:00=101", "--xid-to", "100"},
			{"--xid-from", "0008:06:00=invalid"},
			{"--xid-from", "0008:06:00=9223372036854775808"},
			{"--xid-from", "0008:06:00=100", "--xid-from", "0008:06:00=101"},
			{"--xid-from", "0008:0A:00=100", "--xid-from", "0008:0a:00.0=101"},
			{"--xid-from", "100", "--xid-from", "101"},
			{"--xid-from", "=100"},
			{"--xid-from", "GPU-1=100"},
			{"--xid-from", "06:00=100"},
			{"--xid-from", "0008:06:20=100"},
			{"--xid-from", "0008:06:00.1=100"},
		} {
			a := New().WithProgramName("test")
			a.host = panicHost{}
			var stdout, stderr bytes.Buffer
			args := append([]string{command}, flags...)
			if code := a.Run(args, &stdout, &stderr); code != exitError || stdout.Len() != 0 || !strings.Contains(stderr.String(), "xid-") {
				t.Errorf("%v: code = %d, stdout = %q, stderr = %q", args, code, stdout.String(), stderr.String())
			}
		}
	}
}

func TestRunCommandRejectsInvalidCadence(t *testing.T) {
	a := New().WithProgramName("test")
	a.host = panicHost{}
	var stdout, stderr bytes.Buffer
	if code := a.Run([]string{"run", "--node-id", testNodeID, "--cadence", "NOT_A_CADENCE"}, &stdout, &stderr); code != exitError {
		t.Fatalf("Run exit = %d, want %d; stderr = %q", code, exitError, stderr.String())
	}
	if stdout.Len() != 0 {
		t.Errorf("stdout = %q, want no verdict", stdout.String())
	}
	if !strings.Contains(stderr.String(), "unknown scheduling cadence") {
		t.Errorf("stderr = %q, want unknown cadence error", stderr.String())
	}
}

func TestRunCommandRejectsInvalidExecutionContext(t *testing.T) {
	a := New().WithProgramName("test")
	a.host = panicHost{}
	var stdout, stderr bytes.Buffer
	if code := a.Run([]string{"run", "--node-id", testNodeID, "--execution-context", "NOT_A_CONTEXT"}, &stdout, &stderr); code != exitError {
		t.Fatalf("Run exit = %d, want %d; stderr = %q", code, exitError, stderr.String())
	}
	if stdout.Len() != 0 {
		t.Errorf("stdout = %q, want no verdict", stdout.String())
	}
	if !strings.Contains(stderr.String(), "unknown execution context") {
		t.Errorf("stderr = %q, want unknown execution context error", stderr.String())
	}
}

func TestRunCommandExecutionContextSelection(t *testing.T) {
	check := customCheck()
	check.ID = "tenant_only"
	check.ExecutionContexts = []health.ExecutionContext{health.TenantGuest}
	tests := []struct {
		name        string
		args        []string
		wantSkipped bool
	}{
		{name: "default is tenant guest"},
		{name: "operator infra flag", args: []string{"--execution-context", "OPERATOR_INFRA"}, wantSkipped: true},
		{name: "folded and padded tenant guest", args: []string{"--execution-context", "  tenant_guest  "}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := cadenceRunApp().WithChecks(check)
			args := append([]string{"--node-id", testNodeID}, tt.args...)
			var stdout, stderr bytes.Buffer
			if code := a.runCommand(args, &stdout, &stderr); code == exitError {
				t.Fatalf("runCommand exit = %d; stderr = %q", code, stderr.String())
			}
			var verdict health.NodeVerdict
			if err := json.Unmarshal(stdout.Bytes(), &verdict); err != nil {
				t.Fatalf("unmarshal: %v; stdout = %s", err, stdout.String())
			}

			var found, skipped bool
			for _, result := range verdict.CheckResults {
				if result.CheckID == check.ID {
					found = true
				}
			}
			for _, result := range verdict.SkippedChecks {
				if result.CheckID == check.ID {
					found = true
					skipped = true
					if result.SkipReason != health.DeploymentUnsupported {
						t.Errorf("%s skip reason = %v, want %v", check.ID, result.SkipReason, health.DeploymentUnsupported)
					}
				}
			}
			if !found {
				t.Fatalf("%s verdict not found", check.ID)
			}
			if skipped != tt.wantSkipped {
				t.Errorf("%s skipped = %v, want %v", check.ID, skipped, tt.wantSkipped)
			}
		})
	}
}

func TestRunCommandCadenceAcceptsFoldedAndPaddedNames(t *testing.T) {
	a := cadenceRunApp()
	for _, name := range []string{"continuous", "  CONTINUOUS  "} {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := a.runCommand([]string{"--node-id", testNodeID, "--cadence", name}, &stdout, &stderr); code == exitError {
				t.Fatalf("runCommand --cadence %q exit = %d; stderr = %q", name, code, stderr.String())
			}
			var v health.NodeVerdict
			if err := json.Unmarshal(stdout.Bytes(), &v); err != nil {
				t.Fatalf("unmarshal: %v; stdout = %s", err, stdout.String())
			}
			if !verdictHasCheck(v, "gpu_count") {
				t.Error("missing Continuous check gpu_count")
			}
		})
	}
}

func TestRunCommandDefaultIncludesPrologChecks(t *testing.T) {
	a := cadenceRunApp()
	var stdout, stderr bytes.Buffer
	if code := a.runCommand([]string{"--node-id", testNodeID}, &stdout, &stderr); code == exitError {
		t.Fatalf("runCommand exit = %d; stderr = %q", code, stderr.String())
	}
	var v health.NodeVerdict
	if err := json.Unmarshal(stdout.Bytes(), &v); err != nil {
		t.Fatalf("unmarshal: %v; stdout = %s", err, stdout.String())
	}
	prolog := catalogtest.CheckIDsAtCadence(catalog.New(), health.Prolog)
	if len(prolog) == 0 {
		t.Fatal("builtin catalog has no Prolog checks")
	}
	for _, id := range prolog {
		if !verdictHasCheck(v, id) {
			t.Errorf("default run missing %s; unfiltered default evaluates all registered checks", id)
		}
	}
}

func TestRunCommandCadenceContinuousSkipsPrologChecks(t *testing.T) {
	a := cadenceRunApp()
	var stdout, stderr bytes.Buffer
	if code := a.runCommand([]string{"--node-id", testNodeID, "--cadence", "CONTINUOUS"}, &stdout, &stderr); code == exitError {
		t.Fatalf("runCommand exit = %d; stderr = %q", code, stderr.String())
	}
	var v health.NodeVerdict
	if err := json.Unmarshal(stdout.Bytes(), &v); err != nil {
		t.Fatalf("unmarshal: %v; stdout = %s", err, stdout.String())
	}
	prolog := catalogtest.CheckIDsAtCadence(catalog.New(), health.Prolog)
	if len(prolog) == 0 {
		t.Fatal("builtin catalog has no Prolog checks")
	}
	for _, id := range prolog {
		var reason health.SkipReason
		for _, skipped := range v.SkippedChecks {
			if skipped.CheckID == id {
				reason = skipped.SkipReason
				break
			}
		}
		if reason != health.CadenceMismatch {
			t.Errorf("%s skip reason = %v, want CADENCE_MISMATCH", id, reason)
		}
	}
	if !verdictHasCheck(v, "gpu_count") {
		t.Error("CONTINUOUS run missing Continuous check gpu_count")
	}
}

// The Xid time flags bound the built-in journal source; they must not
// displace a sensor that claims the Xid signals.
func TestXidTimeFlagsPreserveXidClaim(t *testing.T) {
	for _, command := range []string{"run", "collect"} {
		calls := 0
		a := testApp().WithCollect(xidAppSensor{calls: &calls, obs: []*observation.Observation{xidAppMarker()}}, xidsignals.All().IDs()...)
		var stdout, stderr bytes.Buffer
		code := a.Run([]string{command, "--node-id", testNodeID, "--xid-from", "0008:06:00=1792600000"}, &stdout, &stderr)
		if code == exitError || calls != 1 {
			t.Fatalf("%s: code=%d, claimed sensor calls=%d, stderr=%s", command, code, calls, stderr.String())
		}
	}
}

func TestWarnUnknownArchitectureNamesGPUModels(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))

	snapshot, err := inventoryReader{gpus: 2, model: "NVIDIA RTX PRO 6000 Blackwell Max-Q Workstation Edition"}.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	warnUnknownArchitecture(logger, gpuinventory.ArchitectureUnknown, snapshot)

	got := logs.String()
	if !strings.Contains(got, "level=WARN") || !strings.Contains(got, "architecture is unknown") {
		t.Fatalf("expected an unknown-architecture warning, got %q", got)
	}
	if strings.Count(got, "NVIDIA RTX PRO 6000 Blackwell Max-Q Workstation Edition") != 1 {
		t.Fatalf("expected the GPU model named once, got %q", got)
	}
}

func TestWarnUnknownArchitectureSilentForKnownArchitecture(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))

	snapshot, err := inventoryReader{gpus: 4, model: "NVIDIA GB200"}.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	warnUnknownArchitecture(logger, "GB200", snapshot)

	if logs.Len() != 0 {
		t.Fatalf("expected no log for a recognized architecture, got %q", logs.String())
	}
}
