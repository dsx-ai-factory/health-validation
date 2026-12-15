// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package dcgm

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dsx-ai-factory/health-validation/collect"
	"github.com/dsx-ai-factory/health-validation/collect/observation"
	gpusignals "github.com/dsx-ai-factory/health-validation/collect/signals/gpu"
)

var (
	signalPowerDraw   = gpusignals.PowerDraw.ID()
	signalTemperature = gpusignals.TemperatureCelsius.ID()
)

type fakeNative struct {
	healthEnumerationErr   error
	hostengineErr          error
	uuidErr                error
	inventoryErr           error
	enumerationErr         error
	initErr                error
	gpuUUIDs               map[uint]string
	uuidEntries            map[uint]GPUIdentityEntry
	readStarted            chan struct{}
	uuidStarted            chan struct{}
	uuidReadIndices        chan []uint
	inventoryStarted       chan struct{}
	inventory              map[uint]*observation.GPUDevice
	inventoryEntries       map[uint]*observation.GPUInventoryEntry
	releaseRead            chan struct{}
	hostengineBuildInfo    string
	healthIndices          []uint
	gpuIndices             []uint
	healthEnumerationCalls atomic.Int32
	enumerationCalls       atomic.Int32
	cleanupCalls           atomic.Int32
	hostengineCalls        atomic.Int32
	initCalls              atomic.Int32
	inventoryCalls         atomic.Int32
	uuidCalls              atomic.Int32
	readCalls              atomic.Int32
	watchCleanupCalls      atomic.Int32
	watchCalls             atomic.Int32
	// The watch cleanup needs the DCGM client the client cleanup releases.
	watchCleanedAfterClient atomic.Bool
}

func (*fakeNative) MetricWatchGroups(signalIDs []string) ([]metricWatchGroup, error) {
	if len(signalIDs) == 0 {
		return []metricWatchGroup{}, nil
	}
	return []metricWatchGroup{{fieldIDs: []uint16{1}}}, nil
}

func (native *fakeNative) Init() (func() error, error) {
	native.initCalls.Add(1)
	if native.initErr != nil {
		return nil, native.initErr
	}
	return func() error {
		native.cleanupCalls.Add(1)
		return nil
	}, nil
}

func (native *fakeNative) AllGPUIndices() ([]uint, error) {
	native.enumerationCalls.Add(1)
	if native.enumerationErr != nil {
		return nil, native.enumerationErr
	}
	if native.gpuIndices != nil {
		return native.gpuIndices, nil
	}
	return []uint{0}, nil
}

func (native *fakeNative) HealthGPUIndices() ([]uint, error) {
	native.healthEnumerationCalls.Add(1)
	if native.healthEnumerationErr != nil {
		return nil, native.healthEnumerationErr
	}
	if native.healthIndices != nil {
		return slices.Clone(native.healthIndices), nil
	}
	return []uint{0}, nil
}

func (native *fakeNative) HostengineBuildInfo() (string, error) {
	native.hostengineCalls.Add(1)
	return native.hostengineBuildInfo, native.hostengineErr
}

func (native *fakeNative) ReadGPUUUIDs(gpuIndices []uint) (map[uint]GPUIdentityEntry, error) {
	native.uuidCalls.Add(1)
	if native.uuidStarted != nil {
		close(native.uuidStarted)
		<-native.releaseRead
	}
	if native.uuidReadIndices != nil {
		native.uuidReadIndices <- slices.Clone(gpuIndices)
	}
	if native.uuidErr != nil {
		return nil, native.uuidErr
	}
	if native.uuidEntries != nil {
		return native.uuidEntries, nil
	}
	gpuUUIDs := make(map[uint]GPUIdentityEntry, len(gpuIndices))
	for _, gpuIndex := range gpuIndices {
		gpuUUID := fmt.Sprintf("GPU-%d", gpuIndex)
		if native.gpuUUIDs != nil {
			gpuUUID = native.gpuUUIDs[gpuIndex]
		}
		gpuUUIDs[gpuIndex] = GPUIdentityEntry{Index: gpuIndex, UUID: gpuUUID}
	}
	return gpuUUIDs, nil
}

func (native *fakeNative) ReadGPUInventory(gpuIndices []uint) (map[uint]*observation.GPUInventoryEntry, error) {
	native.inventoryCalls.Add(1)
	if native.inventoryStarted != nil {
		close(native.inventoryStarted)
		<-native.releaseRead
	}
	if native.inventoryEntries != nil || native.inventoryErr != nil {
		return native.inventoryEntries, native.inventoryErr
	}
	gpus := make(map[uint]*observation.GPUInventoryEntry, len(gpuIndices))
	for _, gpuIndex := range gpuIndices {
		gpu := &observation.GPUDevice{}
		if native.inventory != nil {
			gpu = native.inventory[gpuIndex]
		}
		if gpu != nil {
			gpus[gpuIndex] = &observation.GPUInventoryEntry{SourceIndex: uint32(gpuIndex), Gpu: gpu}
		}
	}
	return gpus, nil
}

func (native *fakeNative) WatchMetrics([]metricWatchGroup) (func() error, error) {
	native.watchCalls.Add(1)
	return sync.OnceValue(func() error {
		native.watchCleanupCalls.Add(1)
		if native.cleanupCalls.Load() != 0 {
			native.watchCleanedAfterClient.Store(true)
		}
		return nil
	}), nil
}

func (*fakeNative) RefreshMetrics() error { return nil }

func (native *fakeNative) ReadGPUMetrics(_ uint, signalIDs []string) (map[string]FieldValue, error) {
	native.readCalls.Add(1)
	if native.readStarted != nil {
		close(native.readStarted)
	}
	if native.releaseRead != nil {
		<-native.releaseRead
	}
	values := make(map[string]FieldValue, len(signalIDs))
	for _, signalID := range signalIDs {
		values[signalID] = FieldValue{Value: &observation.Value{
			Kind: &observation.Value_IntValue{IntValue: 1},
		}}
	}
	return values, nil
}

func (native *fakeNative) WatchHealth(uint64, *uint) (healthWatch, error) {
	return &fakeHealthWatch{native: native}, nil
}

func newSourceInMode(native nativeAPI, gate *sync.Mutex, processMode *sessionMode, mode sessionMode) *Source {
	source := newSource(native, gate)
	source.mode = mode
	source.processMode = processMode
	return source
}

func TestMetricWatchName(t *testing.T) {
	tests := []struct {
		name     string
		prefix   string
		expected string
	}{
		{name: "default", expected: "shared-signal-collection-123-4"},
		{name: "custom", prefix: "fleetint-daemon", expected: "fleetint-daemon-123-4"},
		{name: "trim whitespace", prefix: "  gpu-agent  ", expected: "gpu-agent-123-4"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if actual := metricWatchName(test.prefix, 123, 4); actual != test.expected {
				t.Fatalf("metricWatchName() = %q, want %q", actual, test.expected)
			}
		})
	}
}

func TestAddMetricsToWatchDeduplicatesSignals(t *testing.T) {
	source := newSource(&fakeNative{}, &sync.Mutex{})
	if err := source.AddMetricsToWatch([]string{
		signalPowerDraw,
		signalPowerDraw,
	}); err != nil {
		t.Fatalf("AddMetricsToWatch() error = %v", err)
	}
	if err := source.AddMetricsToWatch([]string{
		signalTemperature,
	}); err != nil {
		t.Fatalf("AddMetricsToWatch() error = %v", err)
	}

	want := []string{
		signalPowerDraw,
		signalTemperature,
	}
	for _, id := range want {
		if !slices.Equal(source.metricFamilies[metricWatchFamily(id)], []string{id}) {
			t.Fatalf("watch families = %v", source.metricFamilies)
		}
	}
}

// Callers filter the list in place, so each call must return its own copy.
func TestMetricSignalsReturnsACopy(t *testing.T) {
	want := MetricSignals()
	_ = slices.DeleteFunc(MetricSignals(), func(collect.Signal) bool { return true })
	if got := MetricSignals(); !slices.Equal(got, want) || len(got) == 0 {
		t.Fatalf("MetricSignals() after a caller filtered its copy = %v, want %v", got, want)
	}
}

func TestUnknownSignalCannotJoinAFamilyByName(t *testing.T) {
	source := newSource(&fakeNative{}, &sync.Mutex{})
	family := metricWatchFamily(signalPowerDraw)
	if err := source.AddMetricsToWatch([]string{signalPowerDraw, family}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(source.metricFamilies[family], []string{signalPowerDraw}) {
		t.Fatalf("family %q = %v, want only %s", family, source.metricFamilies[family], signalPowerDraw)
	}
}

func TestInventoryUsesOneRead(t *testing.T) {
	native := &fakeNative{gpuIndices: []uint{0, 1}}
	source := newSource(native, &sync.Mutex{})
	cycle := newTestCycle(t, "inventory")
	identities, failure := source.GPUIdentities(context.Background(), cycle)
	if failure != nil {
		t.Fatal(failure)
	}
	snapshot := source.GPUInventory(context.Background(), cycle, identities)
	entries := snapshot.GetInventory().GetEntries()
	if len(entries) != 2 || entries[0].GetSourceIndex() != 0 || entries[0].GetGpu().GetUuid() != "GPU-0" || entries[1].GetSourceIndex() != 1 || entries[1].GetGpu().GetUuid() != "GPU-1" {
		t.Fatalf("Inventory() = %+v", snapshot)
	}
	if got := native.inventoryCalls.Load(); got != 1 {
		t.Fatalf("inventory read calls = %d, want 1", got)
	}
	if got := native.uuidCalls.Load(); got != 1 {
		t.Fatalf("UUID read calls = %d, want 1", got)
	}
	if err := observation.ValidateBatch(&observation.ObservationBatch{Inventory: &observation.HardwareInventory{
		GpuSnapshots: []*observation.GPUInventorySnapshot{snapshot},
	}}); err != nil {
		t.Fatalf("inventory snapshot is invalid: %v", err)
	}
}

func TestGPUIndicesSkipsUUIDEnrichment(t *testing.T) {
	native := &fakeNative{gpuIndices: []uint{7, 2}}
	source := newSource(native, &sync.Mutex{})
	t.Cleanup(func() { _ = source.Close() })
	indices, failure := source.newCollectionReader(newTestCycle(t, "indices-only")).gpuIndices(context.Background())
	if failure != nil || !slices.Equal(indices, []uint{7, 2}) {
		t.Fatalf("GPUIndices() = %v, %v", indices, failure)
	}
	if native.enumerationCalls.Load() != 1 || native.uuidCalls.Load() != 0 || native.inventoryCalls.Load() != 0 {
		t.Fatalf("indices-only reads: enumeration=%d UUID=%d inventory=%d", native.enumerationCalls.Load(), native.uuidCalls.Load(), native.inventoryCalls.Load())
	}
}

func TestGPUUUIDsPreservesRequestedIDsAndPartialResults(t *testing.T) {
	fieldFailure := &observation.CollectionError{Source: Name, Operation: "identity", Category: observation.CollectionErrorCategoryUnavailable}
	for _, test := range []struct {
		err     error
		entries map[uint]GPUIdentityEntry
		name    string
	}{
		{
			name: "partial lookup",
			entries: map[uint]GPUIdentityEntry{
				0: {UUID: "GPU-0", Index: 99},
				7: {UUIDError: fieldFailure},
			},
		},
		{name: "whole lookup fails", err: errors.New("UUID lookup failed")},
	} {
		t.Run(test.name, func(t *testing.T) {
			native := &fakeNative{uuidEntries: test.entries, uuidErr: test.err}
			source := newSource(native, &sync.Mutex{})
			t.Cleanup(func() { _ = source.Close() })
			requested := []uint{7, 0, 2}
			entries := source.newCollectionReader(newTestCycle(t, "UUIDs-only")).gpuUUIDs(context.Background(), requested)
			if len(entries) != len(requested) {
				t.Fatalf("GPUUUIDs() = %v", entries)
			}
			for i, entry := range entries {
				if entry.Index != requested[i] {
					t.Fatalf("GPUUUIDs() reordered IDs: %v", entries)
				}
				if test.err == nil && entry.Index == 0 {
					if entry.UUID != "GPU-0" || entry.UUIDError != nil {
						t.Fatalf("available UUID lost: %+v", entry)
					}
				} else if entry.UUID != "" || entry.UUIDError.GetOperation() != "identity" {
					t.Fatalf("missing UUID has no attributed failure: %+v", entry)
				}
			}
			if test.err == nil && entries[0].UUIDError != fieldFailure {
				t.Fatalf("native per-GPU UUID failure replaced: %v", entries[0].UUIDError)
			}
			if native.enumerationCalls.Load() != 0 || native.uuidCalls.Load() != 1 || native.inventoryCalls.Load() != 0 {
				t.Fatalf("UUID-only reads: enumeration=%d UUID=%d inventory=%d", native.enumerationCalls.Load(), native.uuidCalls.Load(), native.inventoryCalls.Load())
			}
		})
	}
}

func TestGPUUUIDsEmptyRequestSkipsNativeWork(t *testing.T) {
	native := &fakeNative{}
	source := newSource(native, &sync.Mutex{})
	if entries := source.newCollectionReader(nil).gpuUUIDs(context.Background(), nil); len(entries) != 0 {
		t.Fatalf("GPUUUIDs(empty) = %v", entries)
	}
	if native.initCalls.Load() != 0 || native.enumerationCalls.Load() != 0 || native.uuidCalls.Load() != 0 {
		t.Fatal("empty UUID request entered DCGM")
	}
}

func TestGPUUUIDsCancellationPreservesIDsAndNativeGate(t *testing.T) {
	gate := &sync.Mutex{}
	native := &fakeNative{}
	source := newSource(native, gate)
	if err := source.AddMetricsToWatch([]string{signalPowerDraw}); err != nil {
		t.Fatal(err)
	}
	cycle := newTestCycle(t, "UUIDs-after-metrics")
	values := source.ReadGPUMetrics(context.Background(), cycle, 2, []string{signalPowerDraw})
	if values[signalPowerDraw].Value == nil {
		t.Fatal("metric read failed before optional enrichment")
	}
	native.uuidStarted, native.releaseRead = make(chan struct{}), make(chan struct{})
	native.uuidReadIndices = make(chan []uint, 1)
	release := sync.OnceFunc(func() { close(native.releaseRead) })
	t.Cleanup(release)
	requested := []uint{2, 7}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	uuidResult := make(chan []GPUIdentityEntry, 1)
	go func() { uuidResult <- source.newCollectionReader(cycle).gpuUUIDs(ctx, requested) }()
	select {
	case <-native.uuidStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("UUID read did not start")
	}
	cancel()
	var entries []GPUIdentityEntry
	select {
	case entries = <-uuidResult:
	case <-time.After(5 * time.Second):
		t.Fatal("UUID read did not return after cancellation")
	}
	if len(entries) != 2 || entries[0].Index != 2 || entries[1].Index != 7 {
		t.Fatalf("UUID cancellation lost IDs: %v", entries)
	}
	for _, entry := range entries {
		if entry.UUIDError.GetOperation() != "identity" || entry.UUIDError.GetCategory() != observation.CollectionErrorCategoryUnavailable {
			t.Fatalf("UUID cancellation failure = %v", entry.UUIDError)
		}
	}
	for _, nextCycle := range []*collect.Cycle{cycle, newTestCycle(t, "after-UUID-cancellation")} {
		if result := source.ReadGPUMetrics(context.Background(), nextCycle, 2, []string{signalPowerDraw}); result[signalPowerDraw].CollectionError == nil {
			t.Fatal("native work reentered during unfinished UUID lookup")
		}
	}
	if native.readCalls.Load() != 1 || values[signalPowerDraw].Value == nil {
		t.Fatal("optional enrichment discarded a value or allowed native reentry")
	}
	if err := source.Close(); !errors.Is(err, ErrInUse) {
		t.Fatalf("Close() during UUID lookup = %v", err)
	}
	requested[0] = 99
	release()
	waitForNativeGate(t, gate)
	select {
	case readIDs := <-native.uuidReadIndices:
		if !slices.Equal(readIDs, []uint{2, 7}) {
			t.Fatalf("native lookup retained caller-owned IDs after cancellation: %v", readIDs)
		}
	default:
		t.Fatal("native UUID lookup did not capture the requested IDs")
	}
	if err := source.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestGPUIdentitiesReadsOnlyUUIDs(t *testing.T) {
	native := &fakeNative{gpuIndices: []uint{0, 1}, gpuUUIDs: map[uint]string{0: "GPU-0"}}
	entries, failure := newSource(native, &sync.Mutex{}).GPUIdentities(context.Background(), newTestCycle(t, "identities"))
	if failure != nil || len(entries) != 2 || entries[0].UUID != "GPU-0" || entries[1].UUIDError == nil {
		t.Fatalf("GPUIdentities() = %+v, %v", entries, failure)
	}
	if native.uuidCalls.Load() != 1 || native.inventoryCalls.Load() != 0 {
		t.Fatalf("UUID calls = %d, inventory calls = %d", native.uuidCalls.Load(), native.inventoryCalls.Load())
	}
}

func TestGPUIdentitiesUUIDFailurePreservesIndices(t *testing.T) {
	native := &fakeNative{gpuIndices: []uint{2, 7}, uuidErr: errors.New("DCGM UUID read failed")}
	source := newSource(native, &sync.Mutex{})
	if err := source.AddMetricsToWatch([]string{signalPowerDraw}); err != nil {
		t.Fatal(err)
	}
	cycle := newTestCycle(t, "uuid-error")
	entries, failure := source.GPUIdentities(context.Background(), cycle)
	if failure != nil || len(entries) != 2 {
		t.Fatalf("GPUIdentities() = %+v, %v", entries, failure)
	}
	for position, entry := range entries {
		if entry.Index != native.gpuIndices[position] || entry.UUID != "" || entry.UUIDError.GetOperation() != "identity" {
			t.Fatalf("identity = %+v", entry)
		}
		values := source.ReadGPUMetrics(context.Background(), cycle, entry.Index, []string{signalPowerDraw})
		if values[signalPowerDraw].Value == nil {
			t.Fatalf("metric read failed after UUID failure: %+v", values)
		}
	}
	snapshot := source.GPUInventory(context.Background(), cycle, entries)
	for _, entry := range snapshot.GetInventory().GetEntries() {
		if entry.GetFieldErrors()["uuid"] == nil || entry.GetCollectionError() != nil {
			t.Fatalf("UUID failure = %+v", entry)
		}
	}
	if native.enumerationCalls.Load() != 1 || native.uuidCalls.Load() != 1 || native.readCalls.Load() != 2 || native.inventoryCalls.Load() != 1 {
		t.Fatal("UUID failure changed membership or blocked subsequent collection")
	}
}

func TestGPUIdentitiesCancellationPreservesIndicesAndBlocksReentry(t *testing.T) {
	native := &fakeNative{gpuIndices: []uint{2, 7}, uuidStarted: make(chan struct{}), releaseRead: make(chan struct{})}
	t.Cleanup(func() { close(native.releaseRead) })
	source := newSource(native, &sync.Mutex{})
	if err := source.AddMetricsToWatch([]string{signalPowerDraw}); err != nil {
		t.Fatal(err)
	}
	cycle := newTestCycle(t, "interrupted-uuid")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan []GPUIdentityEntry, 1)
	failures := make(chan *observation.CollectionError, 1)
	go func() {
		identities, failure := source.GPUIdentities(ctx, cycle)
		result <- identities
		failures <- failure
	}()
	select {
	case <-native.uuidStarted:
	case <-time.After(time.Second):
		t.Fatal("UUID read did not start")
	}
	cancel()
	var entries []GPUIdentityEntry
	select {
	case entries = <-result:
	case <-time.After(time.Second):
		t.Fatal("identity read did not return after cancellation")
	}
	if failure := <-failures; failure != nil {
		t.Fatalf("UUID failure discarded membership: %v", failure)
	}
	if len(entries) != 2 || entries[0].Index != 2 || entries[1].Index != 7 {
		t.Fatalf("indices = %+v", entries)
	}
	for _, entry := range entries {
		if entry.UUIDError.GetCategory() != observation.CollectionErrorCategoryUnavailable {
			t.Fatalf("UUID error = %v", entry.UUIDError)
		}
		for _, nextCycle := range []*collect.Cycle{cycle, newTestCycle(t, "next-cycle")} {
			values := source.ReadGPUMetrics(context.Background(), nextCycle, entry.Index, []string{signalPowerDraw})
			if values[signalPowerDraw].CollectionError == nil {
				t.Fatal("metric read entered DCGM while UUID read was running")
			}
		}
	}
	if native.readCalls.Load() != 0 {
		t.Fatal("native metric read started while UUID call was running")
	}
}

func TestGPUIdentitiesReenumeratesOnEachCycle(t *testing.T) {
	native := &fakeNative{gpuIndices: []uint{0}, gpuUUIDs: map[uint]string{0: "GPU-0"}}
	source := newSource(native, &sync.Mutex{})
	first, failure := source.GPUIdentities(context.Background(), newTestCycle(t, "first-identities"))
	if failure != nil || len(first) != 1 || first[0].UUID != "GPU-0" {
		t.Fatalf("first GPUIdentities() = %+v, %v", first, failure)
	}
	native.gpuIndices = []uint{1}
	native.gpuUUIDs = map[uint]string{1: "GPU-1"}
	second, failure := source.GPUIdentities(context.Background(), newTestCycle(t, "second-identities"))
	if failure != nil || len(second) != 1 || second[0].Index != 1 || second[0].UUID != "GPU-1" {
		t.Fatalf("second GPUIdentities() = %+v, %v", second, failure)
	}
	if native.uuidCalls.Load() != 2 || native.inventoryCalls.Load() != 0 {
		t.Fatalf("UUID calls = %d, inventory calls = %d", native.uuidCalls.Load(), native.inventoryCalls.Load())
	}
}

func TestInventoryPreservesMissingUUIDPerGPU(t *testing.T) {
	gpuUUID, model := "GPU-0", "H100"
	native := &fakeNative{
		gpuIndices: []uint{0, 1},
		inventory:  map[uint]*observation.GPUDevice{0: {Uuid: &gpuUUID}, 1: {Model: &model}},
	}
	source := newSource(native, &sync.Mutex{})
	cycle := newTestCycle(t, "missing-uuid")
	native.gpuUUIDs = map[uint]string{0: gpuUUID}
	identities, failure := source.GPUIdentities(context.Background(), cycle)
	if failure != nil {
		t.Fatal(failure)
	}
	snapshot := source.GPUInventory(context.Background(), cycle, identities)
	entries := snapshot.GetInventory().GetEntries()
	if len(entries) != 2 || entries[0].GetGpu().GetUuid() != gpuUUID || entries[1].GetGpu().GetModel() != model || entries[1].GetGpu().Uuid != nil || entries[1].GetFieldErrors()["uuid"] == nil {
		t.Fatalf("Inventory() = %+v", snapshot)
	}
}

func TestInventoryEmptyEnumerationSkipsQuery(t *testing.T) {
	native := &fakeNative{gpuIndices: []uint{}}
	source := newSource(native, &sync.Mutex{})
	cycle := newTestCycle(t, "empty-inventory")
	identities, failure := source.GPUIdentities(context.Background(), cycle)
	if failure != nil || len(identities) != 0 || native.uuidCalls.Load() != 0 {
		t.Fatalf("empty GPU identities = %+v, %v; UUID calls = %d", identities, failure, native.uuidCalls.Load())
	}
	snapshot := source.GPUInventory(context.Background(), cycle, identities)
	if snapshot.GetInventory() == nil || len(snapshot.GetInventory().GetEntries()) != 0 || native.inventoryCalls.Load() != 0 {
		t.Fatalf("Inventory() = %+v, inventory calls = %d", snapshot, native.inventoryCalls.Load())
	}
}

func TestInventoryPreservesLostGPUs(t *testing.T) {
	for _, allLost := range []bool{false, true} {
		t.Run(fmt.Sprintf("all_lost_%t", allLost), func(t *testing.T) {
			native := &fakeNative{
				gpuIndices:       []uint{2, 7},
				gpuUUIDs:         map[uint]string{},
				inventoryEntries: map[uint]*observation.GPUInventoryEntry{},
			}
			for _, gpuIndex := range native.gpuIndices {
				entry := &observation.GPUInventoryEntry{}
				if allLost || gpuIndex == 7 {
					entry.CollectionError = &observation.CollectionError{
						Source: Name, Operation: "inventory",
						SourceError: "DcgmEntityStatusLost", Category: observation.CollectionErrorCategoryUnavailable,
					}
				} else {
					native.gpuUUIDs[gpuIndex] = "GPU-2"
				}
				native.inventoryEntries[gpuIndex] = entry
			}
			source := newSource(native, &sync.Mutex{})
			cycle := newTestCycle(t, "lost-inventory")
			identities, failure := source.GPUIdentities(context.Background(), cycle)
			if failure != nil || len(identities) != 2 {
				t.Fatalf("discovery lost membership: %+v, %v", identities, failure)
			}
			snapshot := source.GPUInventory(context.Background(), cycle, identities)
			entries := snapshot.GetInventory().GetEntries()
			if snapshot.GetCollectionError() != nil || len(entries) != 2 {
				t.Fatalf("inventory lost membership: %+v", snapshot)
			}
			for position, entry := range entries {
				gpuIndex := native.gpuIndices[position]
				if entry.GetSourceIndex() != uint32(gpuIndex) {
					t.Fatalf("index lost: %+v", entry)
				}
				if allLost || gpuIndex == 7 {
					if entry.GetCollectionError().GetSourceError() != "DcgmEntityStatusLost" || entry.GetFieldErrors()["uuid"] == nil {
						t.Fatalf("lost GPU errors missing: %+v", entry)
					}
				} else if entry.GetCollectionError() != nil || entry.GetGpu().GetUuid() != "GPU-2" {
					t.Fatalf("healthy GPU changed: %+v", entry)
				}
			}
			if err := observation.ValidateBatch(&observation.ObservationBatch{Inventory: &observation.HardwareInventory{
				GpuSnapshots: []*observation.GPUInventorySnapshot{snapshot},
			}}); err != nil {
				t.Fatalf("inventory snapshot is invalid: %v", err)
			}
		})
	}
}

func TestInventoryReportsQueryFailure(t *testing.T) {
	native := &fakeNative{gpuIndices: []uint{2, 7}, inventoryErr: errors.New("DCGM read failed")}
	source := newSource(native, &sync.Mutex{})
	cycle := newTestCycle(t, "inventory-error")
	identities, failure := source.GPUIdentities(context.Background(), cycle)
	if failure != nil {
		t.Fatal(failure)
	}
	snapshot := source.GPUInventory(context.Background(), cycle, identities)
	entries := snapshot.GetInventory().GetEntries()
	if snapshot.GetCollectionError() != nil || len(entries) != 2 {
		t.Fatalf("enumerated membership lost: %+v", snapshot)
	}
	for index, gpuIndex := range native.gpuIndices {
		if entries[index].GetSourceIndex() != uint32(gpuIndex) || entries[index].GetCollectionError().GetOperation() != "inventory" {
			t.Fatalf("GPU %d result: %+v", gpuIndex, entries[index])
		}
	}
	if native.enumerationCalls.Load() != 1 || native.uuidCalls.Load() != 1 || entries[0].GetGpu().GetUuid() != "GPU-2" || entries[1].GetGpu().GetUuid() != "GPU-7" {
		t.Fatalf("inventory did not preserve original identities: %+v", entries)
	}
}

func TestInventoryPreservesPartialDataOnConnectionLoss(t *testing.T) {
	for _, status := range []string{"DcgmEntityStatusLost", "DcgmEntityStatusUnsupported"} {
		t.Run(status, func(t *testing.T) {
			model, serial := "H100", "serial-7"
			entityFailure := &observation.CollectionError{
				Source: Name, Operation: "inventory", SourceError: status,
				Category: observation.CollectionErrorCategoryUnavailable,
			}
			if status == "DcgmEntityStatusUnsupported" {
				entityFailure.Category = observation.CollectionErrorCategoryUnsupported
			}
			serialFailure := &observation.CollectionError{
				Source: Name, Operation: "inventory", SourceError: "DCGM_ST_NOT_SUPPORTED",
				Category: observation.CollectionErrorCategoryUnsupported,
			}
			busFailure := &observation.CollectionError{
				Source: Name, Operation: "inventory", SourceError: "DCGM_ST_NO_PERMISSION",
				Category: observation.CollectionErrorCategoryPermissionDenied,
			}
			native := &fakeNative{
				inventoryErr: connectionLoss(),
				inventoryEntries: map[uint]*observation.GPUInventoryEntry{
					2: {
						Gpu: &observation.GPUDevice{Model: &model}, CollectionError: entityFailure,
						FieldErrors: map[string]*observation.CollectionError{"serial": serialFailure, "bus_id": busFailure},
					},
					7: {Gpu: &observation.GPUDevice{Serial: &serial}},
				},
			}
			source := newSource(native, &sync.Mutex{})
			t.Cleanup(func() { _ = source.Close() })
			cycle := newTestCycle(t, "partial-inventory")
			identities := []GPUIdentityEntry{{Index: 2, UUID: "GPU-2"}, {Index: 7, UUID: "GPU-7"}}
			snapshot := source.GPUInventory(context.Background(), cycle, identities)
			entries := snapshot.GetInventory().GetEntries()
			if len(entries) != len(identities) {
				t.Fatalf("membership discarded: %v", snapshot)
			}
			for position, entry := range entries {
				identity := identities[position]
				if entry.GetSourceIndex() != uint32(identity.Index) || entry.GetGpu().GetUuid() != identity.UUID {
					t.Fatalf("partial data lost its identity: %v", entry)
				}
			}
			if entries[0].GetCollectionError().GetSourceError() != status || entries[0].GetCollectionError().GetCategory() != entityFailure.Category || entries[0].GetGpu().GetModel() != model {
				t.Fatalf("entity status or partial attributes overwritten: %v", entries[0])
			}
			if failures := entries[0].GetFieldErrors(); len(failures) != 2 || failures["serial"].GetSourceError() != serialFailure.SourceError || failures["bus_id"].GetSourceError() != busFailure.SourceError {
				t.Fatalf("specific field errors changed or query failure repeated: %v", entries[0])
			}
			if entries[1].GetCollectionError().GetSourceError() != connectionNotValidStatus || entries[1].GetGpu().GetSerial() != serial || len(entries[1].GetFieldErrors()) != 0 {
				t.Fatalf("partial attributes discarded after query failure: %v", entries[1])
			}
			if err := observation.ValidateBatch(&observation.ObservationBatch{Inventory: &observation.HardwareInventory{
				GpuSnapshots: []*observation.GPUInventorySnapshot{snapshot},
			}}); err != nil {
				t.Fatalf("partial inventory is invalid: %v", err)
			}
			if _, failure := source.newCollectionReader(cycle).gpuIndices(context.Background()); failure.GetSourceError() != connectionNotValidStatus {
				t.Fatalf("inventory failure did not invalidate the session: %v", failure)
			}
			if native.initCalls.Load() != 1 || native.cleanupCalls.Load() != 0 || native.enumerationCalls.Load() != 0 {
				t.Fatal("failing collection reset or reused its session")
			}
			native.inventoryErr = nil
			native.inventoryEntries = nil
			recovered := source.GPUInventory(context.Background(), newTestCycle(t, "recovered-inventory"), identities)
			recoveredEntries := recovered.GetInventory().GetEntries()
			if recovered.GetCollectionError() != nil || len(recoveredEntries) != len(identities) {
				t.Fatalf("recovered inventory lost requested GPUs: %v", recovered)
			}
			for position, entry := range recoveredEntries {
				identity := identities[position]
				if entry.GetSourceIndex() != uint32(identity.Index) || entry.GetGpu().GetUuid() != identity.UUID {
					t.Fatalf("recovered inventory lost GPU identity: %v", entry)
				}
				if entry.GetCollectionError() != nil || len(entry.GetFieldErrors()) != 0 {
					t.Fatalf("inventory did not recover: %v", recovered)
				}
			}
			if native.initCalls.Load() != 2 || native.cleanupCalls.Load() != 1 || native.inventoryCalls.Load() != 2 {
				t.Fatal("next collection did not replace the failed session exactly once")
			}
		})
	}
}

func TestGPUIdentitiesEnumerationFailure(t *testing.T) {
	native := &fakeNative{enumerationErr: errors.New("enumeration failed")}
	entries, failure := newSource(native, &sync.Mutex{}).GPUIdentities(context.Background(), newTestCycle(t, "enumeration-error"))
	if len(entries) != 0 || failure.GetOperation() != "identity" || native.inventoryCalls.Load() != 0 || native.uuidCalls.Load() != 0 {
		t.Fatalf("enumeration failure = %+v, %v", entries, failure)
	}
}

func TestInventoryCancellationPreservesMembershipAndBlocksReentry(t *testing.T) {
	native := &fakeNative{gpuIndices: []uint{2, 7}, inventoryStarted: make(chan struct{}), releaseRead: make(chan struct{})}
	t.Cleanup(func() { close(native.releaseRead) })
	source := newSource(native, &sync.Mutex{})
	cycle := newTestCycle(t, "interrupted-inventory")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan *observation.GPUInventorySnapshot, 1)
	identities, failure := source.GPUIdentities(context.Background(), cycle)
	if failure != nil {
		t.Fatal(failure)
	}
	go func() { result <- source.GPUInventory(ctx, cycle, identities) }()
	select {
	case <-native.inventoryStarted:
	case <-time.After(time.Second):
		t.Fatal("inventory read did not start")
	}
	cancel()
	select {
	case snapshot := <-result:
		entries := snapshot.GetInventory().GetEntries()
		if len(entries) != 2 || entries[0].GetSourceIndex() != 2 || entries[1].GetSourceIndex() != 7 || entries[0].GetCollectionError().GetCategory() != observation.CollectionErrorCategoryUnavailable {
			t.Fatalf("canceled inventory lost membership: %+v", snapshot)
		}
	case <-time.After(time.Second):
		t.Fatal("inventory did not return after cancellation")
	}
	for _, nextCycle := range []*collect.Cycle{cycle, newTestCycle(t, "next-cycle")} {
		entries, failure := source.GPUIdentities(context.Background(), nextCycle)
		if failure == nil || len(entries) != 0 || native.uuidCalls.Load() != 1 {
			t.Fatalf("entered DCGM while inventory still running: %+v", entries)
		}
	}
}

func TestReadGPUMetricsFreezesWatchAndCloseReleasesResources(t *testing.T) {
	native := &fakeNative{}
	source := newSource(native, &sync.Mutex{})
	if err := source.AddMetricsToWatch([]string{signalPowerDraw}); err != nil {
		t.Fatalf("AddMetricsToWatch() error = %v", err)
	}

	values := source.ReadGPUMetrics(
		context.Background(),
		newTestCycle(t, "first-read"),
		0,
		[]string{signalPowerDraw},
	)
	if failure := values[signalPowerDraw].CollectionError; failure != nil {
		t.Fatalf("ReadGPUMetrics() collection error = %v", failure)
	}
	if err := source.AddMetricsToWatch([]string{signalTemperature}); err == nil {
		t.Fatal("AddMetricsToWatch() after ReadGPUMetrics() returned nil error")
	}

	if err := source.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if err := source.Close(); err != nil {
		t.Fatalf("second Close() error = %v", err)
	}
	if got := native.initCalls.Load(); got != 1 {
		t.Errorf("Init() calls = %d, want 1", got)
	}
	if got := native.watchCalls.Load(); got != 1 {
		t.Errorf("WatchMetrics() calls = %d, want 1", got)
	}
	if got := native.readCalls.Load(); got != 1 {
		t.Errorf("ReadGPUMetrics() calls = %d, want 1", got)
	}
	if got := native.watchCleanupCalls.Load(); got != 1 {
		t.Errorf("watch cleanup calls = %d, want 1", got)
	}
	if got := native.cleanupCalls.Load(); got != 1 {
		t.Errorf("client cleanup calls = %d, want 1", got)
	}
}

func TestMetricReadRetriesInitBeforeWatchCreation(t *testing.T) {
	native := &fakeNative{initErr: errNoHostengine}
	source := newSource(native, &sync.Mutex{})
	t.Cleanup(func() {
		if err := source.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := source.AddMetricsToWatch([]string{signalPowerDraw}); err != nil {
		t.Fatal(err)
	}
	values := source.ReadGPUMetrics(context.Background(), newTestCycle(t, "failed-init"), 0, []string{signalPowerDraw})
	if failure := values[signalPowerDraw].CollectionError; failure.GetCategory() != observation.CollectionErrorCategoryUnavailable || failure.GetDetail() != errNoHostengine.Error() {
		t.Fatalf("failed Init result = %v", failure)
	}
	if native.initCalls.Load() != 1 || native.watchCalls.Load() != 0 || native.readCalls.Load() != 0 || native.cleanupCalls.Load() != 0 {
		t.Fatal("failed Init created a watch, read metrics, or released an unowned client")
	}

	native.initErr = nil
	for _, cycleID := range []string{"successful-init-retry", "reuse-initialized-client"} {
		values = source.ReadGPUMetrics(context.Background(), newTestCycle(t, cycleID), 0, []string{signalPowerDraw})
		if value := values[signalPowerDraw]; value.Value == nil || value.CollectionError != nil {
			t.Fatalf("metric read after Init recovery = %+v", value)
		}
	}
	if native.initCalls.Load() != 2 || native.watchCalls.Load() != 1 || native.readCalls.Load() != 2 {
		t.Fatalf("recovery calls init=%d watch=%d read=%d", native.initCalls.Load(), native.watchCalls.Load(), native.readCalls.Load())
	}
	if err := source.Close(); err != nil {
		t.Fatal(err)
	}
	if native.watchCleanupCalls.Load() != 1 || native.cleanupCalls.Load() != 1 {
		t.Fatalf("recovered source cleanup calls watch=%d client=%d", native.watchCleanupCalls.Load(), native.cleanupCalls.Load())
	}
}

func TestReadGPUMetricsRejectsConcurrentNativeCall(t *testing.T) {
	native := &fakeNative{
		readStarted: make(chan struct{}),
		releaseRead: make(chan struct{}),
	}
	releaseNativeRead := func() {
		select {
		case <-native.releaseRead:
		default:
			close(native.releaseRead)
		}
	}
	t.Cleanup(releaseNativeRead)

	source := newSource(native, &sync.Mutex{})
	if err := source.AddMetricsToWatch([]string{signalPowerDraw}); err != nil {
		t.Fatalf("AddMetricsToWatch() error = %v", err)
	}
	firstCycle := newTestCycle(t, "first-cycle")
	secondCycle := newTestCycle(t, "second-cycle")

	firstRead := make(chan map[string]FieldValue, 1)
	go func() {
		firstRead <- source.ReadGPUMetrics(
			context.Background(),
			firstCycle,
			0,
			[]string{signalPowerDraw},
		)
	}()

	select {
	case <-native.readStarted:
	case <-time.After(time.Second):
		t.Fatal("first native read did not start")
	}

	second := source.ReadGPUMetrics(
		context.Background(),
		secondCycle,
		0,
		[]string{signalPowerDraw},
	)
	failure := second[signalPowerDraw].CollectionError
	if failure == nil {
		t.Fatal("concurrent ReadGPUMetrics() returned no collection error")
	}
	if failure.GetCategory() != observation.CollectionErrorCategoryUnavailable {
		t.Errorf("category = %v, want %v", failure.GetCategory(), observation.CollectionErrorCategoryUnavailable)
	}
	if got := native.readCalls.Load(); got != 1 {
		t.Errorf("native ReadGPUMetrics() calls = %d, want 1", got)
	}

	releaseNativeRead()
	select {
	case values := <-firstRead:
		if failure := values[signalPowerDraw].CollectionError; failure != nil {
			t.Errorf("first ReadGPUMetrics() collection error = %v", failure)
		}
	case <-time.After(time.Second):
		t.Fatal("first native read did not finish")
	}
}

func TestSourceRejectsSecondDCGMMode(t *testing.T) {
	tests := []struct {
		name          string
		wantDetail    string
		first, second sessionMode
	}{
		{
			name:       "standalone then embedded",
			wantDetail: "this process set DCGM to standalone mode with its first DCGM source and keeps that mode until it exits; this source uses embedded mode",
			first:      standaloneMode,
			second:     embeddedMode,
		},
		{
			name:       "embedded then standalone",
			wantDetail: "this process set DCGM to embedded mode with its first DCGM source and keeps that mode until it exits; this source uses standalone mode",
			first:      embeddedMode,
			second:     standaloneMode,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			gate := &sync.Mutex{}
			var processMode sessionMode
			firstNative, secondNative := &fakeNative{}, &fakeNative{}
			first := newSourceInMode(firstNative, gate, &processMode, test.first)
			second := newSourceInMode(secondNative, gate, &processMode, test.second)

			if _, failure := first.GPUIdentities(context.Background(), newTestCycle(t, "first")); failure != nil {
				t.Fatalf("first GPUIdentities() failure = %v", failure)
			}
			if processMode != test.first {
				t.Fatalf("process mode = %v, want %v", processMode, test.first)
			}
			assertModeMismatch := func(cycleID string) {
				t.Helper()
				_, failure := second.GPUIdentities(context.Background(), newTestCycle(t, cycleID))
				if failure.GetCategory() != observation.CollectionErrorCategoryNotConfigured ||
					failure.GetOperation() != "identity" || failure.GetSource() != Name ||
					failure.GetDetail() != test.wantDetail {
					t.Fatalf("second GPUIdentities() failure = %v", failure)
				}
				if got := secondNative.initCalls.Load(); got != 0 {
					t.Fatalf("second Init() calls = %d, want 0", got)
				}
			}
			assertModeMismatch("second")
			if err := first.Close(); err != nil {
				t.Fatalf("first Close() error = %v", err)
			}
			assertModeMismatch("after-close")
		})
	}
}

func TestSourceSharesProcessModeWithSameMode(t *testing.T) {
	gate := &sync.Mutex{}
	var processMode sessionMode
	natives := []*fakeNative{{}, {}}
	for position, native := range natives {
		source := newSourceInMode(native, gate, &processMode, standaloneMode)
		if _, failure := source.GPUIdentities(context.Background(), newTestCycle(t, fmt.Sprintf("source-%d", position))); failure != nil {
			t.Fatalf("source %d GPUIdentities() failure = %v", position, failure)
		}
		if got := native.initCalls.Load(); got != 1 {
			t.Fatalf("source %d Init() calls = %d, want 1", position, got)
		}
	}
}

var errNoHostengine = &dcgmError{
	sourceError: "DCGM_ST_CONNECTION_NOT_VALID",
	category:    observation.CollectionErrorCategoryUnavailable,
	detail:      "error connecting to nv-hostengine: Host engine connection invalid/disconnected",
}

func TestFailedInitLeavesModeUnset(t *testing.T) {
	gate := &sync.Mutex{}
	var processMode sessionMode
	standaloneNative := &fakeNative{initErr: errNoHostengine}
	standalone := newSourceInMode(standaloneNative, gate, &processMode, standaloneMode)

	_, failure := standalone.GPUIdentities(context.Background(), newTestCycle(t, "failed-init"))
	if failure.GetCategory() != observation.CollectionErrorCategoryUnavailable || failure.GetDetail() != errNoHostengine.Error() {
		t.Fatalf("GPUIdentities() failure = %v", failure)
	}
	if got := standaloneNative.initCalls.Load(); got != 1 {
		t.Fatalf("Init() calls = %d, want 1", got)
	}
	if processMode != 0 {
		t.Fatalf("process mode after failed Init = %v, want unset", processMode)
	}

	embedded := newSourceInMode(&fakeNative{}, gate, &processMode, embeddedMode)
	if _, embeddedFailure := embedded.GPUIdentities(context.Background(), newTestCycle(t, "embedded")); embeddedFailure != nil {
		t.Fatalf("embedded GPUIdentities() failure = %v", embeddedFailure)
	}
	if processMode != embeddedMode {
		t.Fatalf("process mode = %v, want %v", processMode, embeddedMode)
	}

	standaloneNative.initErr = nil
	_, failure = standalone.GPUIdentities(context.Background(), newTestCycle(t, "retry"))
	if failure.GetCategory() != observation.CollectionErrorCategoryNotConfigured {
		t.Fatalf("retry failure = %v, want NOT_CONFIGURED", failure)
	}
	if got := standaloneNative.initCalls.Load(); got != 1 {
		t.Fatalf("Init() calls after retry = %d, want 1", got)
	}
}

func TestReadGPUMetricsReportsModeMismatch(t *testing.T) {
	processMode := standaloneMode
	native := &fakeNative{}
	source := newSourceInMode(native, &sync.Mutex{}, &processMode, embeddedMode)
	if err := source.AddMetricsToWatch([]string{signalPowerDraw}); err != nil {
		t.Fatal(err)
	}

	values := source.ReadGPUMetrics(context.Background(), newTestCycle(t, "mismatch"), 0, []string{signalPowerDraw})
	failure := values[signalPowerDraw].CollectionError
	want := "this process set DCGM to standalone mode with its first DCGM source and keeps that mode until it exits; this source uses embedded mode"
	if failure.GetCategory() != observation.CollectionErrorCategoryNotConfigured || failure.GetDetail() != want {
		t.Fatalf("ReadGPUMetrics() failure = %v", failure)
	}
	if native.initCalls.Load() != 0 || native.watchCalls.Load() != 0 {
		t.Fatalf("Init() calls = %d, WatchMetrics() calls = %d, want 0 and 0", native.initCalls.Load(), native.watchCalls.Load())
	}
}

func TestNewSourceConstructorsShareProcessState(t *testing.T) {
	for _, test := range []struct {
		source *Source
		mode   sessionMode
	}{
		{source: NewStandaloneSource(StandaloneOptions{}), mode: standaloneMode},
		{source: NewEmbeddedSource(EmbeddedOptions{GroupNamePrefix: "hv"}), mode: embeddedMode},
	} {
		if test.source.mode != test.mode || test.source.nativeCallMu != &defaultNativeCallMu || test.source.processMode != &defaultProcessMode {
			t.Fatalf("%v source = mode %v, shared gate %t, shared process mode %t", test.mode, test.source.mode,
				test.source.nativeCallMu == &defaultNativeCallMu, test.source.processMode == &defaultProcessMode)
		}
	}
}

func TestEmbeddedSourceInitializesOnFirstCollection(t *testing.T) {
	var processMode sessionMode
	native := &fakeNative{}
	source := newSourceInMode(native, &sync.Mutex{}, &processMode, embeddedMode)
	if err := source.AddMetricsToWatch([]string{signalPowerDraw}); err != nil {
		t.Fatal(err)
	}
	if got := native.initCalls.Load(); got != 0 {
		t.Fatalf("Init() calls before collection = %d, want 0", got)
	}

	cycle := newTestCycle(t, "first-collection")
	if _, failure := source.GPUIdentities(context.Background(), cycle); failure != nil {
		t.Fatalf("GPUIdentities() failure = %v", failure)
	}
	if native.initCalls.Load() != 1 || processMode != embeddedMode {
		t.Fatalf("Init() calls = %d, process mode = %v; want 1, embedded", native.initCalls.Load(), processMode)
	}
	source.ReadGPUMetrics(context.Background(), cycle, 0, []string{signalPowerDraw})
	if got := native.watchCalls.Load(); got != 1 {
		t.Fatalf("WatchMetrics() calls = %d, want 1", got)
	}
}

func TestEmbeddedCloseReleasesWatchThenClient(t *testing.T) {
	var processMode sessionMode
	native := &fakeNative{}
	source := newSourceInMode(native, &sync.Mutex{}, &processMode, embeddedMode)
	if err := source.AddMetricsToWatch([]string{signalPowerDraw}); err != nil {
		t.Fatal(err)
	}
	values := source.ReadGPUMetrics(context.Background(), newTestCycle(t, "read"), 0, []string{signalPowerDraw})
	if failure := values[signalPowerDraw].CollectionError; failure != nil {
		t.Fatalf("ReadGPUMetrics() failure = %v", failure)
	}

	for range 2 {
		if err := source.Close(); err != nil {
			t.Fatalf("Close() error = %v", err)
		}
	}
	if native.watchCleanupCalls.Load() != 1 || native.cleanupCalls.Load() != 1 || native.watchCleanedAfterClient.Load() {
		t.Fatalf("watch cleanups = %d, client cleanups = %d, watch after client = %t; want 1, 1, false",
			native.watchCleanupCalls.Load(), native.cleanupCalls.Load(), native.watchCleanedAfterClient.Load())
	}
}

func TestModesShareNativeCallGate(t *testing.T) {
	gate := &sync.Mutex{}
	var processMode sessionMode
	standaloneNative := &fakeNative{readStarted: make(chan struct{}), releaseRead: make(chan struct{})}
	releaseRead := func() {
		select {
		case <-standaloneNative.releaseRead:
		default:
			close(standaloneNative.releaseRead)
		}
	}
	t.Cleanup(releaseRead)
	standalone := newSourceInMode(standaloneNative, gate, &processMode, standaloneMode)
	if err := standalone.AddMetricsToWatch([]string{signalPowerDraw}); err != nil {
		t.Fatal(err)
	}
	embeddedNative := &fakeNative{}
	embedded := newSourceInMode(embeddedNative, gate, &processMode, embeddedMode)

	blockedCycle := newTestCycle(t, "blocked")
	read := make(chan map[string]FieldValue, 1)
	go func() {
		read <- standalone.ReadGPUMetrics(context.Background(), blockedCycle, 0, []string{signalPowerDraw})
	}()
	select {
	case <-standaloneNative.readStarted:
	case <-time.After(time.Second):
		t.Fatal("standalone read did not start")
	}

	_, failure := embedded.GPUIdentities(context.Background(), newTestCycle(t, "embedded"))
	if failure.GetCategory() != observation.CollectionErrorCategoryUnavailable {
		t.Fatalf("embedded GPUIdentities() failure = %v, want UNAVAILABLE", failure)
	}
	if err := embedded.Close(); !errors.Is(err, ErrInUse) {
		t.Fatalf("embedded Close() during standalone call = %v, want ErrInUse", err)
	}

	releaseRead()
	select {
	case values := <-read:
		if values[signalPowerDraw].CollectionError != nil {
			t.Fatalf("standalone read failure = %v", values[signalPowerDraw].CollectionError)
		}
	case <-time.After(time.Second):
		t.Fatal("standalone read did not finish")
	}
	if err := embedded.Close(); err != nil {
		t.Fatalf("embedded Close() after standalone call = %v", err)
	}
	if got := embeddedNative.initCalls.Load(); got != 0 {
		t.Fatalf("embedded Init() calls = %d, want 0", got)
	}
}

func newTestCycle(t *testing.T, collectionID string) *collect.Cycle {
	t.Helper()
	current, err := collect.NewCycle(collectionID, time.Now().UTC())
	if err != nil {
		t.Fatalf("collect.NewCycle() error = %v", err)
	}
	return current
}
