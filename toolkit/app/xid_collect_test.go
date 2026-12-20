// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	dcgmsource "github.com/dsx-ai-factory/health-validation/collect/source/dcgm"

	"github.com/dsx-ai-factory/health-validation/catalog/health"
	"github.com/dsx-ai-factory/health-validation/catalog/xid"
	"github.com/dsx-ai-factory/health-validation/collect"
	"github.com/dsx-ai-factory/health-validation/collect/observation"
	xidsignals "github.com/dsx-ai-factory/health-validation/collect/signals/xid"
	"github.com/dsx-ai-factory/health-validation/toolkit/internal/collectadapters"
	"github.com/dsx-ai-factory/health-validation/toolkit/internal/gpuinventory"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// xidAppSensor stands in for the journal Xid sensor under a WithCollect claim.
type xidAppSensor struct {
	calls *int
	obs   []*observation.Observation
}

func (xidAppSensor) ID() string               { return "test.xid" }
func (xidAppSensor) Signals() collect.Signals { return xidsignals.All() }
func (s xidAppSensor) Measure(_ context.Context, opts ...collect.OpOption) (*observation.ObservationBatch, error) {
	*s.calls++
	return &observation.ObservationBatch{CollectionId: collect.NewOp(opts...).Cycle().CollectionID(), Observations: s.obs}, nil
}

func xidAppValue(s collect.Signal, target *observation.ObservationTarget, v *observation.Value) *observation.Observation {
	return &observation.Observation{
		SignalId: s.ID(), Source: "test.xid", Target: target, ObservedAt: timestamppb.New(time.Unix(1, 0)),
		Unit: s.Unit(), Outcome: &observation.Observation_Value{Value: v},
	}
}

func xidAppMarker() *observation.Observation {
	return xidAppValue(xidsignals.ScanWindow, observation.NodeTarget(""), &observation.Value{Kind: &observation.Value_StringValue{StringValue: xidsignals.WindowBoot}})
}

func runXidApp(t *testing.T, a *App, wantCode int) map[string]health.CheckVerdict {
	t.Helper()
	var stdout, stderr bytes.Buffer
	if code := a.Run([]string{"run", "--node-id", testNodeID}, &stdout, &stderr); code != wantCode {
		t.Fatalf("exit = %d, want %d; stderr = %q", code, wantCode, stderr.String())
	}
	var verdict health.NodeVerdict
	if err := json.Unmarshal(stdout.Bytes(), &verdict); err != nil {
		t.Fatal(err)
	}
	out := map[string]health.CheckVerdict{}
	for _, result := range verdict.CheckResults {
		if strings.HasPrefix(result.CheckID, "gpu_xid_") {
			out[result.CheckID] = result
		}
	}
	if skipped := architectureSkips(verdict); len(out)+skipped != len(xid.Checks()) {
		t.Fatalf("got %d Xid verdicts and %d architecture skips, want %d", len(out), skipped, len(xid.Checks()))
	}
	return out
}

// architectureSkips counts the Xid checks skipped as inapplicable to the
// catalog's architecture. Other skips would hide a domain that never ran.
func architectureSkips(verdict health.NodeVerdict) int {
	n := 0
	for _, s := range verdict.SkippedChecks {
		if s.Category == health.Xid && s.SkipReason == health.ArchitectureUnsupported {
			n++
		}
	}
	return n
}

func TestRunCommandCollectsXidThroughBridge(t *testing.T) {
	calls := 0
	entry := observation.JournalEntryTarget("b", "c1")
	a := testApp()
	a.WithCollect(xidAppSensor{calls: &calls, obs: []*observation.Observation{
		xidAppValue(xidsignals.Code, entry, &observation.Value{Kind: &observation.Value_IntValue{IntValue: 79}}),
		xidAppValue(xidsignals.PCIAddress, entry, &observation.Value{Kind: &observation.Value_StringValue{StringValue: "0000:01:00"}}),
		xidAppMarker(),
	}}, xidsignals.All().IDs()...)
	verdicts := runXidApp(t, a, exitUnhealthy)

	var want health.RecommendedAction
	for _, check := range xid.Checks() {
		if check.ID == "gpu_xid_79" {
			want = check.RecommendedAction
		}
	}
	if got := verdicts["gpu_xid_79"]; got.Severity != health.Critical || !got.RecommendedAction.Equal(want) {
		t.Fatalf("gpu_xid_79 = %v %v, want CRITICAL %v", got.Severity, got.RecommendedAction, want)
	}
	if got := verdicts["gpu_xid_48"]; got.Severity != health.Pass {
		t.Fatalf("gpu_xid_48 = %v, want PASS", got.Severity)
	}
	if calls != 1 {
		t.Fatalf("claimed Xid sensor measured %d times, want 1", calls)
	}
}

const xidTestUUID = "GPU-1ca2785e-36e2-9732-d151-d6b1625701e9"

// busReader reports one GB200 GPU with the bus ID form go-nvlib returns.
type busReader struct {
	reads *int
}

func (busReader) ID() string { return "fake" }

func (r busReader) Read(context.Context) (*observation.GPUInventorySnapshot, error) {
	*r.reads++
	uuid, model, busID := xidTestUUID, "NVIDIA GB200", "0000:89:00.0"
	entry := &observation.GPUInventoryEntry{Gpu: &observation.GPUDevice{Uuid: &uuid, Model: &model, BusId: &busID}}
	inventory := &observation.GPUInventory{Entries: []*observation.GPUInventoryEntry{entry}}
	return &observation.GPUInventorySnapshot{Source: "fake", Outcome: &observation.GPUInventorySnapshot_Inventory{Inventory: inventory}}, nil
}

// busHost is fakeHost with one shared inventory, as the NVML host has.
type busHost struct {
	inventory *gpuinventory.Inventory
	fakeHost
}

func (busHost) setDCGMHealthWatch(*dcgmsource.HealthWatchOptions) {}
func (h busHost) gpuInventory() *gpuinventory.Inventory           { return h.inventory }

// The Xid adapter names GPUs from the inventory discovery read, without a
// second read; a GPU the inventory does not name keeps its PCI address.
func TestRunCommandResolvesXidGPUUUIDs(t *testing.T) {
	reads := 0
	a := testApp() // registers its own Xid sensor below
	a.host = busHost{
		inventory: gpuinventory.New(func() (gpuinventory.Reader, error) { return busReader{reads: &reads}, nil }),
		fakeHost:  a.host.(fakeHost),
	}
	var obs []*observation.Observation
	for cursor, pci := range map[string]string{"c1": "0000:89:00", "c2": "0000:c1:00"} {
		entry := observation.JournalEntryTarget("b", cursor)
		obs = append(obs,
			xidAppValue(xidsignals.Code, entry, &observation.Value{Kind: &observation.Value_IntValue{IntValue: 48}}),
			xidAppValue(xidsignals.PCIAddress, entry, &observation.Value{Kind: &observation.Value_StringValue{StringValue: pci}}))
	}
	a.WithCollect(xidAppSensor{calls: new(int), obs: append(obs, xidAppMarker())}, xidsignals.All().IDs()...)

	var stdout, stderr bytes.Buffer
	if code := a.Run([]string{"run", "--node-id", testNodeID}, &stdout, &stderr); code != exitUnhealthy {
		t.Fatalf("exit = %d, want %d; stderr = %q", code, exitUnhealthy, stderr.String())
	}
	var verdict health.NodeVerdict
	if err := json.Unmarshal(stdout.Bytes(), &verdict); err != nil {
		t.Fatal(err)
	}
	got := map[string][2]any{}
	for _, result := range verdict.CheckResults {
		if result.CheckID == "gpu_xid_48" && result.Severity == health.Critical {
			got[strings.Join(result.AffectedEntities, ",")] = [2]any{result.ObservedValues[xid.SignalGPUID], result.ObservedValues[xid.SignalPCIAddress]}
		}
	}
	want := map[string][2]any{
		xidTestUUID:  {xidTestUUID, "0000:89:00"},
		"0000:c1:00": {"", "0000:c1:00"},
	}
	if !maps.Equal(got, want) {
		t.Fatalf("CRITICAL gpu_xid_48 results (entities: gpu_id, pci_address) = %v, want %v", got, want)
	}
	if reads != 1 {
		t.Fatalf("inventory read %d times, want 1 shared by discovery and the Xid adapter", reads)
	}
}

func TestRunCommandXidCleanScanPasses(t *testing.T) {
	calls := 0
	a := testApp()
	a.WithCollect(xidAppSensor{calls: &calls, obs: []*observation.Observation{xidAppMarker()}}, xidsignals.All().IDs()...)
	verdicts := runXidApp(t, a, exitOK)
	if len(verdicts) == 0 {
		t.Fatal("no Xid check ran on a clean scan")
	}
	// Observed values show the rules ran on a zero-event scan rather than a
	// collection failure, which carries none.
	for id, v := range verdicts {
		if v.Severity != health.Pass || v.ObservedValues == nil {
			t.Fatalf("%s = %v with observed values %v, want PASS from a zero-event scan", id, v.Severity, v.ObservedValues)
		}
	}
}

func TestWithCollectLegacyXidClaim(t *testing.T) {
	var callerReads, builtinReads int
	claims := slices.DeleteFunc(xidsignals.All().IDs(), func(id string) bool { return id == xidsignals.NVLink5LinkFatal.ID() })
	a := New().WithCollect(xidAppSensor{calls: &callerReads, obs: []*observation.Observation{xidAppMarker()}}, claims...)
	sensors, err := a.collectSensors(time.Second, []collect.Sensor{xidAppSensor{calls: &builtinReads}}, []CollectAdapter{collectadapters.XID(nil)}, nil)
	if err != nil || len(sensors) != 1 || callerReads != 1 || builtinReads != 0 {
		t.Fatalf("sensors=%d caller reads=%d built-in reads=%d error=%v", len(sensors), callerReads, builtinReads, err)
	}
	measurements, err := sensors[0].Measure(t.Context())
	if err != nil || len(measurements) != 1 {
		t.Fatalf("measurements=%v error=%v", measurements, err)
	}
	m := measurements[0].(xid.XidMeasurement)
	if len(m.Errors()) != 0 || m.Since != xidsignals.WindowBoot || m.EventCount != 0 {
		t.Fatalf("expected a clean boot scan from the legacy sensor, got %+v", m)
	}
}

// TestWithCollectRejectsPartialXidClaim keeps one Xid event's fields from
// coming from producers that read the journal at different times.
func TestWithCollectRejectsPartialXidClaim(t *testing.T) {
	for name, claims := range map[string][]string{
		"link fatal only":       {xidsignals.NVLink5LinkFatal.ID()},
		"fatal only":            {xidsignals.NVLink5Fatal.ID()},
		"code and address":      {xidsignals.Code.ID(), xidsignals.PCIAddress.ID()},
		"events without marker": xidsignals.EventSignals().IDs(),
		// The repeat makes the claim count match without covering the marker.
		"duplicate in place of marker": append(xidsignals.EventSignals().IDs(), xidsignals.Code.ID()),
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			a := testApp()
			a.WithCollect(xidAppSensor{calls: &calls}, claims...)
			var stdout, stderr bytes.Buffer
			if code := a.Run([]string{"run", "--node-id", testNodeID}, &stdout, &stderr); code != exitError || stdout.Len() != 0 {
				t.Fatalf("exit=%d stdout=%q", code, stdout.String())
			}
			if !strings.Contains(stderr.String(), "claims only part of the Xid signals") || calls != 0 {
				t.Fatalf("stderr=%q calls=%d", stderr.String(), calls)
			}
		})
	}
}

func TestRunCommandXidCursorFlag(t *testing.T) {
	cursor := "s=0123456789abcdef0123456789abcdef;i=1a2b;b=fedcba9876543210fedcba9876543210;m=5f5e100;t=63a1b2c3d4e5f;x=9a8b7c6d5e4f3a2b"
	for name, tc := range map[string]struct {
		stderr string
		args   []string
	}{
		"with --xid-from":         {args: []string{"--xid-cursor", cursor, "--xid-from", "100"}, stderr: "--xid-cursor replaces --xid-from"},
		"with a per-GPU start":    {args: []string{"--xid-cursor", cursor, "--xid-from", "0000:01:00=100"}, stderr: "--xid-cursor replaces --xid-from"},
		"malformed":               {args: []string{"--xid-cursor", "c1"}, stderr: "invalid --xid-cursor"},
		"empty":                   {args: []string{"--xid-cursor="}, stderr: "invalid --xid-cursor"},
		"--xid-to not after zero": {args: []string{"--xid-cursor", cursor, "--xid-to", "0"}, stderr: "end time must be a positive"},
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			a := testApp()
			a.WithCollect(xidAppSensor{calls: &calls, obs: []*observation.Observation{xidAppMarker()}}, xidsignals.All().IDs()...)
			var stdout, stderr bytes.Buffer
			args := append([]string{"run", "--node-id", testNodeID}, tc.args...)
			if code := a.Run(args, &stdout, &stderr); code != exitError || stdout.Len() != 0 {
				t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
			}
			if !strings.Contains(stderr.String(), tc.stderr) || calls != 0 {
				t.Fatalf("stderr=%q calls=%d, want %q before collection", stderr.String(), calls, tc.stderr)
			}
		})
	}

	run := func(source collect.Sensor, args ...string) (int, string, string) {
		a := testApp().WithCollect(source, xidsignals.All().IDs()...)
		var stdout, stderr bytes.Buffer
		code := a.Run(append([]string{"run", "--node-id", testNodeID}, args...), &stdout, &stderr)
		var verdict health.NodeVerdict
		if stdout.Len() > 0 {
			if err := json.Unmarshal(stdout.Bytes(), &verdict); err != nil {
				t.Fatal(err)
			}
		}
		return code, verdict.XidCursor, stderr.String()
	}

	calls := 0
	code, _, stderr := run(xidAppSensor{calls: &calls}, "--xid-cursor", cursor)
	if code != exitError || calls != 0 || !strings.Contains(stderr, "does not support --xid-cursor") {
		t.Fatalf("claimed source without cursor support: exit=%d calls=%d stderr=%q", code, calls, stderr)
	}

	source := newCursorXidSensor(journalCursorAt(2))
	code, got, stderr := run(source, "--xid-cursor", cursor)
	if code != exitOK || *source.started != cursor || got != source.next {
		t.Fatalf("exit=%d started after %q, xid_cursor=%q, want %q; stderr=%q", code, *source.started, got, source.next, stderr)
	}
	code, got, stderr = run(source)
	if code != exitOK || *source.started != "" || got != source.next {
		t.Fatalf("without a cursor: exit=%d started after %q, xid_cursor=%q; stderr=%q", code, *source.started, got, stderr)
	}
}
