// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package dcgm

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"
)

func TestInvalidWatchPolicyFailsBeforeNativeSetup(t *testing.T) {
	for _, constructor := range []struct {
		newSource func(*WatchPolicy) *Source
		name      string
	}{
		{name: "standalone", newSource: func(policy *WatchPolicy) *Source { return NewStandaloneSource(StandaloneOptions{WatchPolicy: policy}) }},
		{name: "embedded", newSource: func(policy *WatchPolicy) *Source { return NewEmbeddedSource(EmbeddedOptions{WatchPolicy: policy}) }},
	} {
		t.Run(constructor.name, func(t *testing.T) {
			for _, policy := range []*WatchPolicy{
				{},
				{DefaultInterval: -time.Second},
				{DefaultInterval: 1500 * time.Nanosecond},
				{DefaultInterval: time.Second, SignalIntervals: map[string]time.Duration{signalPowerDraw: 1500 * time.Nanosecond}},
			} {
				source := constructor.newSource(policy)
				native := &fakeNative{}
				source.native = native
				source.nativeCallMu = &sync.Mutex{}
				if err := source.AddMetricsToWatch([]string{signalPowerDraw}); err == nil {
					t.Fatal("invalid policy accepted")
				}
				if _, failure := source.GPUIdentities(context.Background(), newTestCycle(t, "invalid-policy")); failure == nil {
					t.Fatal("invalid policy allowed collection")
				}
				if native.initCalls.Load() != 0 || native.enumerationCalls.Load() != 0 || native.watchCalls.Load() != 0 {
					t.Fatal("invalid policy entered native setup")
				}
			}
		})
	}
}

type preflightNative struct {
	failure error
	fakeNative
}

func (native *preflightNative) MetricWatchGroups([]string) ([]metricWatchGroup, error) {
	return nil, native.failure
}

func TestMetricPreparationFailureKeepsInventoryAvailable(t *testing.T) {
	failure := errors.New("watch configuration rejected")
	native := &preflightNative{failure: failure}
	source := newSource(native, &sync.Mutex{})
	t.Cleanup(func() { _ = source.Close() })
	if err := source.AddMetricsToWatch([]string{signalPowerDraw}); err != nil {
		t.Fatal(err)
	}
	identities, result := source.GPUIdentities(context.Background(), newTestCycle(t, "inventory-before-metrics"))
	if result != nil {
		t.Fatal(result)
	}
	values := source.ReadGPUMetrics(context.Background(), newTestCycle(t, "metric-preparation"), 0, []string{signalPowerDraw})
	if result := values[signalPowerDraw].CollectionError; result.GetDetail() != failure.Error() {
		t.Fatalf("metric preparation error = %v", result)
	}
	if entries := source.GPUInventory(context.Background(), newTestCycle(t, "inventory-after-metrics"), identities).GetInventory().GetEntries(); len(entries) != 1 || entries[0].GetCollectionError() != nil {
		t.Fatalf("inventory after failed metric preparation = %v", entries)
	}
	if native.initCalls.Load() != 1 || native.watchCalls.Load() != 0 || native.readCalls.Load() != 0 || source.closed.Load() {
		t.Fatal("metric preparation failure created watches, repeated Init, or closed the Source")
	}
}

// Reject the PCIe field at native watch creation, as an older hostengine can.
type olderEngineNative struct {
	fakeNative
}

func (native *olderEngineNative) MetricWatchGroups(ids []string) ([]metricWatchGroup, error) {
	if slices.Contains(ids, "gpu.pcie.replay.count") {
		return []metricWatchGroup{{fieldIDs: []uint16{2}}}, nil
	}
	return native.fakeNative.MetricWatchGroups(ids)
}

func (native *olderEngineNative) WatchMetrics(groups []metricWatchGroup) (func() error, error) {
	if slices.Contains(groups[0].fieldIDs, uint16(2)) {
		native.watchCalls.Add(1)
		return nil, errors.New("unknown PCIe field")
	}
	return native.fakeNative.WatchMetrics(groups)
}

func TestRejectedWatchKeepsOtherMetricFamiliesUsable(t *testing.T) {
	const replay = "gpu.pcie.replay.count"
	const linkErrors = "gpu.nvlink.effective_error.count"
	native := &olderEngineNative{}
	source := newSource(native, &sync.Mutex{})
	t.Cleanup(func() { _ = source.Close() })
	if err := source.AddMetricsToWatch([]string{replay, signalPowerDraw, linkErrors}); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	first := source.ReadGPUMetrics(ctx, newTestCycle(t, "only-power"), 0, []string{signalPowerDraw})
	if first[signalPowerDraw].Value == nil || native.watchCalls.Load() != 1 {
		t.Fatalf("power-only read created unrelated watches or lost power: %v", first)
	}
	for _, id := range []string{"mixed", "reuse"} {
		values := source.ReadGPUMetrics(ctx, newTestCycle(t, id), 0, []string{replay, signalPowerDraw, linkErrors})
		if values[replay].CollectionError.GetDetail() != "unknown PCIe field" || values[signalPowerDraw].Value == nil || values[linkErrors].Value == nil {
			t.Fatalf("mixed field results = %v", values)
		}
	}
	if native.watchCalls.Load() != 3 || native.initCalls.Load() != 1 {
		t.Fatalf("watch setups = %d, client initializations = %d", native.watchCalls.Load(), native.initCalls.Load())
	}
	if got := native.readCalls.Load(); got != 3 {
		t.Fatalf("metric reads = %d, want one per GPU read", got)
	}
	if err := source.Close(); err != nil {
		t.Fatal(err)
	}
	if native.watchCleanupCalls.Load() != 2 || native.cleanupCalls.Load() != 1 || native.watchCleanedAfterClient.Load() {
		t.Fatal("successful watches must each be released before the shared client")
	}
}

func TestRejectedWatchClosesMetricOnlySourceOnlyWhenEveryFamilyFails(t *testing.T) {
	const replay = "gpu.pcie.replay.count"
	native := &olderEngineNative{}
	source := newSource(native, &sync.Mutex{})
	t.Cleanup(func() { _ = source.Close() })
	if err := source.AddMetricsToWatch([]string{replay, signalPowerDraw}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	values := source.ReadGPUMetrics(ctx, newTestCycle(t, "rejected-family"), 0, []string{replay})
	if values[replay].CollectionError == nil || source.Closed() {
		t.Fatalf("rejected family = %v, closed = %t", values[replay], source.Closed())
	}
	values = source.ReadGPUMetrics(ctx, newTestCycle(t, "healthy-family"), 0, []string{signalPowerDraw})
	if values[signalPowerDraw].Value == nil || source.Closed() {
		t.Fatalf("healthy family after rejection = %v, closed = %t", values[signalPowerDraw], source.Closed())
	}
}

func TestFailedMetricReadReportsErrorWithoutRetry(t *testing.T) {
	readErr := errors.New("metric read failed")
	native := &recoveryNative{healthLifecycleNative: &healthLifecycleNative{}, metricError: readErr}
	source := newSource(native, &sync.Mutex{})
	t.Cleanup(func() { _ = source.Close() })
	ids := []string{signalPowerDraw, signalTemperature}
	if err := source.AddMetricsToWatch(ids); err != nil {
		t.Fatal(err)
	}
	values := source.ReadGPUMetrics(context.Background(), newTestCycle(t, "failed-read"), 0, ids)
	for _, id := range ids {
		if got := values[id].CollectionError.GetDetail(); got != readErr.Error() {
			t.Errorf("%s error = %q, want %q", id, got, readErr)
		}
	}
	if got := native.readCalls.Load(); got != 1 {
		t.Fatalf("native reads = %d, want 1", got)
	}
}

// Record refreshes, optionally fail them, and optionally cancel the request
// during the first watch setup.
type refreshNative struct {
	refreshErr error
	cancel     context.CancelFunc
	fakeNative
	refreshes int
}

func (native *refreshNative) WatchMetrics(groups []metricWatchGroup) (func() error, error) {
	if native.cancel != nil {
		native.cancel()
		native.cancel = nil
	}
	return native.fakeNative.WatchMetrics(groups)
}

func (native *refreshNative) RefreshMetrics() error {
	native.refreshes++
	return native.refreshErr
}

func TestCanceledRequestStopsCreatingFamilyWatches(t *testing.T) {
	const replay = "gpu.pcie.replay.count"
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	native := &refreshNative{cancel: cancel}
	source := newSource(native, &sync.Mutex{})
	t.Cleanup(func() { _ = source.Close() })
	if err := source.AddMetricsToWatch([]string{signalPowerDraw, replay, signalTemperature}); err != nil {
		t.Fatal(err)
	}
	values := source.ReadGPUMetrics(ctx, newTestCycle(t, "canceled-setup"), 0, []string{signalPowerDraw, replay, signalTemperature})
	for _, id := range []string{signalPowerDraw, replay, signalTemperature} {
		if values[id].CollectionError == nil {
			t.Fatalf("%s after cancellation = %v", id, values[id])
		}
	}
	waitForNativeCall(t, source)
	if native.watchCalls.Load() != 1 || native.readCalls.Load() != 0 || native.refreshes != 0 {
		t.Fatalf("after cancellation watch=%d read=%d refresh=%d, want 1, 0 and 0", native.watchCalls.Load(), native.readCalls.Load(), native.refreshes)
	}
}

func TestWatchCanceledBeforeRefreshIsRefreshedByNextRead(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	native := &refreshNative{cancel: cancel}
	source := newSource(native, &sync.Mutex{})
	t.Cleanup(func() { _ = source.Close() })
	if err := source.AddMetricsToWatch([]string{signalPowerDraw}); err != nil {
		t.Fatal(err)
	}
	if values := source.ReadGPUMetrics(ctx, newTestCycle(t, "canceled"), 0, []string{signalPowerDraw}); values[signalPowerDraw].CollectionError == nil {
		t.Fatalf("canceled read = %v", values)
	}
	waitForNativeCall(t, source)
	if native.watchCalls.Load() != 1 || native.refreshes != 0 {
		t.Fatalf("canceled read: watch=%d refresh=%d, want 1 and 0", native.watchCalls.Load(), native.refreshes)
	}
	for i, want := range []int{1, 1} {
		values := source.ReadGPUMetrics(context.Background(), newTestCycle(t, fmt.Sprintf("read-%d", i)), 0, []string{signalPowerDraw})
		if values[signalPowerDraw].Value == nil || native.refreshes != want || native.watchCalls.Load() != 1 {
			t.Fatalf("read %d = %v, refresh=%d watch=%d; want a value, %d refresh and 1 watch", i, values, native.refreshes, native.watchCalls.Load(), want)
		}
	}
}

func TestFailedRefreshKeepsWatchPendingAndReadsReadyFamilies(t *testing.T) {
	ctx := context.Background()
	native := &refreshNative{}
	source := newSource(native, &sync.Mutex{})
	t.Cleanup(func() { _ = source.Close() })
	both := []string{signalPowerDraw, signalTemperature}
	if err := source.AddMetricsToWatch(both); err != nil {
		t.Fatal(err)
	}
	if values := source.ReadGPUMetrics(ctx, newTestCycle(t, "power"), 0, []string{signalPowerDraw}); values[signalPowerDraw].Value == nil || native.refreshes != 1 {
		t.Fatalf("first read = %v, refresh=%d", values, native.refreshes)
	}

	native.refreshErr = errors.New("refresh failed")
	values := source.ReadGPUMetrics(ctx, newTestCycle(t, "refresh-fails"), 0, both)
	if values[signalPowerDraw].Value == nil || values[signalTemperature].CollectionError.GetDetail() != "refresh failed" || native.refreshes != 2 {
		t.Fatalf("failed refresh = %v, refresh=%d; want power read and temperature failed", values, native.refreshes)
	}

	native.refreshErr = nil
	for i, want := range []int{3, 3} {
		values := source.ReadGPUMetrics(ctx, newTestCycle(t, fmt.Sprintf("retry-%d", i)), 0, both)
		if values[signalPowerDraw].Value == nil || values[signalTemperature].Value == nil || native.refreshes != want {
			t.Fatalf("retry %d = %v, refresh=%d, want both values and %d refreshes", i, values, native.refreshes, want)
		}
	}
	if native.watchCalls.Load() != 2 {
		t.Fatalf("watch setups = %d, want 2", native.watchCalls.Load())
	}
}

func TestFailedRefreshIsNotRetriedForEachGPUInOneCycle(t *testing.T) {
	native := &refreshNative{refreshErr: errors.New("refresh failed")}
	source := newSource(native, &sync.Mutex{})
	t.Cleanup(func() { _ = source.Close() })
	if err := source.AddMetricsToWatch([]string{signalPowerDraw}); err != nil {
		t.Fatal(err)
	}
	cycle := newTestCycle(t, "failed-refresh")
	for _, gpu := range []uint{0, 1} {
		values := source.ReadGPUMetrics(context.Background(), cycle, gpu, []string{signalPowerDraw})
		if values[signalPowerDraw].CollectionError.GetDetail() != "refresh failed" || native.refreshes != 1 {
			t.Fatalf("GPU %d = %v, refresh=%d; want the stored failure and 1 refresh", gpu, values, native.refreshes)
		}
	}
	native.refreshErr = nil
	values := source.ReadGPUMetrics(context.Background(), newTestCycle(t, "next-cycle"), 0, []string{signalPowerDraw})
	if values[signalPowerDraw].Value == nil || native.refreshes != 2 {
		t.Fatalf("next cycle = %v, refresh=%d; want a value after a second refresh", values, native.refreshes)
	}
}

// waitForNativeCall waits until a canceled caller's callback has left DCGM.
func waitForNativeCall(t *testing.T, source *Source) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for !source.nativeCallMu.TryLock() {
		if time.Now().After(deadline) {
			t.Fatal("native call did not finish")
		}
		time.Sleep(time.Millisecond)
	}
	source.nativeCallMu.Unlock()
}

type watchPreparationNative struct {
	groups          []metricWatchGroup
	preparedSignals [][]string
	watchedGroups   [][]metricWatchGroup
	calls           []string
	fakeNative
}

func (native *watchPreparationNative) MetricWatchGroups(signalIDs []string) ([]metricWatchGroup, error) {
	native.calls = append(native.calls, "prepare")
	native.preparedSignals = append(native.preparedSignals, slices.Clone(signalIDs))
	if len(signalIDs) == 0 {
		return []metricWatchGroup{}, nil
	}
	return native.groups, nil
}

func (native *watchPreparationNative) Init() (func() error, error) {
	native.calls = append(native.calls, "init")
	return native.fakeNative.Init()
}

func (native *watchPreparationNative) WatchMetrics(groups []metricWatchGroup) (func() error, error) {
	native.calls = append(native.calls, "watch")
	native.watchedGroups = append(native.watchedGroups, groups)
	return native.fakeNative.WatchMetrics(groups)
}

func TestMetricWatchPreparationIsLazyAndReused(t *testing.T) {
	groups := []metricWatchGroup{{fieldIDs: []uint16{11, 12}, interval: time.Second}}
	native := &watchPreparationNative{groups: groups}
	source := newSource(native, &sync.Mutex{})
	t.Cleanup(func() {
		if err := source.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := source.AddMetricsToWatch([]string{signalPowerDraw}); err != nil {
		t.Fatal(err)
	}
	if _, failure := source.GPUIdentities(context.Background(), newTestCycle(t, "inventory-before-metrics")); failure != nil {
		t.Fatal(failure)
	}
	if !slices.Equal(native.calls, []string{"init"}) {
		t.Fatalf("inventory setup calls = %v, want only client initialization", native.calls)
	}

	for _, cycleID := range []string{"first-metric-read", "second-metric-read"} {
		values := source.ReadGPUMetrics(context.Background(), newTestCycle(t, cycleID), 0, []string{signalPowerDraw})
		if values[signalPowerDraw].Value == nil {
			t.Fatalf("ReadGPUMetrics() = %+v", values)
		}
	}
	if !slices.Equal(native.calls, []string{"init", "prepare", "watch"}) {
		t.Fatalf("setup calls across reads = %v, want one preparation, Init, and watch", native.calls)
	}
	if !reflect.DeepEqual(native.watchedGroups, [][]metricWatchGroup{groups}) {
		t.Fatalf("watched groups = %+v, want prepared groups %+v", native.watchedGroups, groups)
	}
	if got := native.readCalls.Load(); got != 2 {
		t.Fatalf("metric reads = %d, want 2", got)
	}
}

func TestMetricWatchPreparationWaitsForInitialization(t *testing.T) {
	native := &watchPreparationNative{fakeNative: fakeNative{initErr: errNoHostengine}}
	source := newSource(native, &sync.Mutex{})
	t.Cleanup(func() {
		if err := source.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := source.AddMetricsToWatch([]string{signalPowerDraw}); err != nil {
		t.Fatal(err)
	}
	for _, cycleID := range []string{"first-init-failure", "second-init-failure"} {
		values := source.ReadGPUMetrics(context.Background(), newTestCycle(t, cycleID), 0, []string{signalPowerDraw})
		if values[signalPowerDraw].CollectionError == nil {
			t.Fatalf("metric collection succeeded despite failed Init: %v", values)
		}
	}
	if !slices.Equal(native.calls, []string{"init", "init"}) {
		t.Fatalf("failed initialization prepared metric watches: %v", native.calls)
	}
	groups := []metricWatchGroup{{fieldIDs: []uint16{99}, interval: 2 * time.Second}}
	native.groups = groups
	native.initErr = nil
	values := source.ReadGPUMetrics(context.Background(), newTestCycle(t, "successful-init-retry"), 0, []string{signalPowerDraw})
	if values[signalPowerDraw].Value == nil {
		t.Fatalf("ReadGPUMetrics() = %+v", values)
	}
	if !slices.Equal(native.calls, []string{"init", "init", "init", "prepare", "watch"}) {
		t.Fatalf("retry setup calls = %v, want preparation only after successful Init", native.calls)
	}
	if !reflect.DeepEqual(native.watchedGroups, [][]metricWatchGroup{groups}) {
		t.Fatalf("watched groups = %+v, want current prepared groups %+v", native.watchedGroups, groups)
	}
}

func TestMetricsRegisteredAfterInventoryReachFirstWatch(t *testing.T) {
	for _, stage := range []string{"successful", "failed"} {
		for _, test := range []struct {
			name           string
			initialSignals []string
		}{
			{name: "inventory only"},
			{name: "existing metric", initialSignals: []string{signalPowerDraw}},
		} {
			t.Run(stage+"/"+test.name, func(t *testing.T) {
				native := &watchPreparationNative{
					groups: []metricWatchGroup{{fieldIDs: []uint16{11}, interval: time.Second}},
				}
				if stage == "failed" {
					native.initErr = errNoHostengine
				}
				source := newSource(native, &sync.Mutex{})
				t.Cleanup(func() {
					if err := source.Close(); err != nil {
						t.Error(err)
					}
				})
				if len(test.initialSignals) != 0 {
					if err := source.AddMetricsToWatch(test.initialSignals); err != nil {
						t.Fatal(err)
					}
				}
				if _, failure := source.GPUIdentities(context.Background(), newTestCycle(t, "inventory-init")); (failure != nil) != (stage == "failed") {
					t.Fatalf("inventory initialization = %v", failure)
				}
				signalIDs := []string{signalPowerDraw, signalTemperature}
				if err := source.AddMetricsToWatch(signalIDs); err != nil {
					t.Fatalf("new registration after inventory: %v", err)
				}
				groups := []metricWatchGroup{
					{fieldIDs: []uint16{21}, interval: time.Second},
					{fieldIDs: []uint16{22}, interval: 2 * time.Second},
				}
				native.groups = groups
				native.initErr = nil
				values := source.ReadGPUMetrics(context.Background(), newTestCycle(t, "updated-metric-watch"), 0, signalIDs)
				for _, signalID := range signalIDs {
					if values[signalID].Value == nil {
						t.Fatalf("ReadGPUMetrics() for %s = %+v", signalID, values[signalID])
					}
				}
				if !reflect.DeepEqual(native.preparedSignals, [][]string{{signalPowerDraw}, {signalTemperature}}) {
					t.Fatalf("prepared signals = %v, want only the complete registration %v", native.preparedSignals, signalIDs)
				}
				wantCalls := []string{"init"}
				if stage == "failed" {
					wantCalls = append(wantCalls, "init")
				}
				wantCalls = append(wantCalls, "prepare", "watch", "prepare", "watch")
				if !slices.Equal(native.calls, wantCalls) {
					t.Fatalf("setup calls after registration = %v, want %v", native.calls, wantCalls)
				}
				if !reflect.DeepEqual(native.watchedGroups, [][]metricWatchGroup{groups, groups}) {
					t.Fatalf("watched groups = %+v, want updated prepared groups %+v", native.watchedGroups, groups)
				}
			})
		}
	}
}

func TestInventoryDoesNotPrepareOrCreateMetricWatches(t *testing.T) {
	native := &watchPreparationNative{fakeNative: fakeNative{initErr: errNoHostengine}}
	source := newSource(native, &sync.Mutex{})
	t.Cleanup(func() {
		if err := source.Close(); err != nil {
			t.Error(err)
		}
	})
	for _, cycleID := range []string{"first-empty-init-failure", "second-empty-init-failure"} {
		if _, failure := source.GPUIdentities(context.Background(), newTestCycle(t, cycleID)); failure == nil {
			t.Fatal("GPUIdentities() succeeded despite failed Init")
		}
	}
	native.initErr = nil
	for _, cycleID := range []string{"first-inventory", "second-inventory"} {
		cycle := newTestCycle(t, cycleID)
		identities, failure := source.GPUIdentities(context.Background(), cycle)
		if failure != nil {
			t.Fatal(failure)
		}
		if snapshot := source.GPUInventory(context.Background(), cycle, identities); len(snapshot.GetInventory().GetEntries()) != 1 {
			t.Fatalf("GPUInventory() = %+v", snapshot)
		}
	}
	if !slices.Equal(native.calls, []string{"init", "init", "init"}) {
		t.Fatalf("inventory setup calls = %v, want only client initialization", native.calls)
	}
	if len(native.preparedSignals) != 0 {
		t.Fatalf("inventory prepared metric watches: %v", native.preparedSignals)
	}
	if got := native.inventoryCalls.Load(); got != 2 {
		t.Fatalf("inventory reads = %d, want 2", got)
	}
	if got := native.watchCalls.Load(); got != 0 {
		t.Fatalf("watch calls = %d, want 0", got)
	}
}
