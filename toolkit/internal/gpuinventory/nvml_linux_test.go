// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build linux && !android

package gpuinventory

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"

	"github.com/dsx-ai-factory/health-validation/collect/observation"
	nvmlsource "github.com/dsx-ai-factory/health-validation/collect/source/nvml"
	"github.com/dsx-ai-factory/health-validation/collect/source/nvml/device"
)

// basicDevice answers only identity and name reads. Its nil embedded device
// panics on any other call, so every test here also proves the reader skips
// enrichment.
type basicDevice struct {
	device.Device
	name    string
	uuid    string
	busID   string
	nameRet nvml.Return
	// nameRead fails the test when GetName is called.
	nameRead bool
}

func (d *basicDevice) UUID() string { return d.uuid }

func (d *basicDevice) PCIBusID() string { return d.busID }

func (d *basicDevice) GetName() (string, nvml.Return) {
	if d.nameRead {
		panic("GetName called after the architecture was recognized")
	}
	return d.name, d.nameRet
}

// fakeInstance is an nvmlsource.Instance over fixed enumeration records.
type fakeInstance struct {
	initErr   error
	readErr   error
	devices   map[string]device.Device
	driver    string
	records   []nvmlsource.InventoryDevice
	driverRet nvml.Return
	missing   bool
}

func (i *fakeInstance) NVMLExists() bool                  { return !i.missing }
func (i *fakeInstance) Devices() map[string]device.Device { return i.devices }
func (i *fakeInstance) Refresh() error                    { return i.initErr }
func (*fakeInstance) Shutdown() error                     { return nil }
func (i *fakeInstance) InitError() error                  { return i.initErr }

func (i *fakeInstance) InventoryDevices() []nvmlsource.InventoryDevice { return i.records }

func (i *fakeInstance) Metadata() nvmlsource.Metadata {
	return nvmlsource.Metadata{DriverVersion: i.driver, DriverReturn: i.driverRet}
}

func (i *fakeInstance) Read(read func(map[string]device.Device) error) error {
	if i.readErr != nil {
		return i.readErr
	}
	return read(i.devices)
}

// withRecords builds an instance whose enumeration produced records.
func withRecords(records ...nvmlsource.InventoryDevice) *fakeInstance {
	inst := &fakeInstance{devices: make(map[string]device.Device), records: records}
	for _, record := range records {
		if record.Device != nil && record.UUIDReturn == nvml.SUCCESS {
			inst.devices[record.Device.UUID()] = record.Device
		}
	}
	return inst
}

func gpu(index uint32, name string) nvmlsource.InventoryDevice {
	return nvmlsource.InventoryDevice{SourceIndex: index, Device: &basicDevice{name: name, uuid: fmt.Sprintf("GPU-%d", index), busID: fmt.Sprintf("0000:%02x:00.0", index+1)}}
}

func readSnapshot(t *testing.T, inst nvmlsource.Instance) *observation.GPUInventorySnapshot {
	t.Helper()
	snapshot, err := NVML(inst).Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	batch := &observation.ObservationBatch{Inventory: &observation.HardwareInventory{GpuSnapshots: []*observation.GPUInventorySnapshot{snapshot}}}
	if err := observation.ValidateBatch(batch); err != nil {
		t.Fatalf("invalid snapshot: %v", err)
	}
	return snapshot
}

func TestNVMLReaderReadsBasicInventory(t *testing.T) {
	lost := nvmlsource.InventoryDevice{SourceIndex: 1, HandleReturn: nvml.ERROR_GPU_IS_LOST, Error: errors.New("device 1 handle: GPU is lost")}
	unwrapped := nvmlsource.InventoryDevice{SourceIndex: 2, Error: errors.New("bus ID lookup failed")}
	noUUID := gpu(3, "NVIDIA GB200")
	noUUID.UUIDReturn, noUUID.Error = nvml.ERROR_UNKNOWN, errors.New("device 3 UUID: Unknown Error")
	snapshot := readSnapshot(t, withRecords(gpu(0, "NVIDIA GB200"), lost, unwrapped, noUUID))

	entries := snapshot.GetInventory().GetEntries()
	if len(entries) != 4 {
		t.Fatalf("entries=%d, want every enumerated slot", len(entries))
	}
	for i, want := range []string{"", handleOperation, "NewDevice", "GetUUID"} {
		if entries[i].GetSourceIndex() != uint32(i) || entries[i].GetCollectionError().GetOperation() != want {
			t.Errorf("entry %d = index %d, failed %q; want index %d, failed %q", i, entries[i].GetSourceIndex(), entries[i].GetCollectionError().GetOperation(), i, want)
		}
	}
	if entries[0].GetGpu().GetUuid() != "GPU-0" || entries[0].GetGpu().GetModel() != "NVIDIA GB200" || entries[0].GetGpu().GetBusId() != "0000:01:00.0" {
		t.Errorf("healthy entry = %v", entries[0].GetGpu())
	}
	// Every slot whose handle loaded counts.
	if count, ok := Count(snapshot); !ok || count != 3 {
		t.Errorf("Count = %d, %v; want 3", count, ok)
	}
	if arch, err := Architecture(snapshot); err != nil || arch != "GB200" {
		t.Errorf("Architecture = %q, %v; want GB200", arch, err)
	}
}

func TestNVMLReaderReportsMissingBusID(t *testing.T) {
	noBus := gpu(0, "NVIDIA GB200")
	noBus.Device.(*basicDevice).busID = ""
	entry := readSnapshot(t, withRecords(noBus)).GetInventory().GetEntries()[0]
	if entry.GetGpu().BusId != nil || entry.GetGpu().GetUuid() != "GPU-0" || entry.GetFieldErrors()["bus_id"].GetOperation() != "GetPciInfo" || entry.GetFieldErrors()["bus_id"].GetSourceError() != "" {
		t.Errorf("entry = %v, want the UUID and a GetPciInfo bus_id field error with no NVML code", entry)
	}
}

// Models are read only until one is recognized, so a later GPU whose name
// read would hang cannot block discovery.
func TestNVMLReaderStopsAtRecognizedModel(t *testing.T) {
	later := gpu(1, "NVIDIA GB200")
	later.Device.(*basicDevice).nameRead = true
	snapshot := readSnapshot(t, withRecords(gpu(0, "NVIDIA GB300"), later))
	if snapshot.GetInventory().GetEntries()[1].GetGpu().Model != nil {
		t.Fatal("read a model after the architecture was recognized")
	}
	if arch, err := Architecture(snapshot); err != nil || arch != "GB300" {
		t.Errorf("Architecture = %q, %v; want GB300", arch, err)
	}
}

func TestNVMLReaderModelFallbacks(t *testing.T) {
	unreadable := gpu(0, "")
	unreadable.Device.(*basicDevice).nameRet = nvml.ERROR_UNKNOWN
	for _, tc := range []struct {
		name    string
		want    string
		records []nvmlsource.InventoryDevice
		failed  bool
	}{
		{name: "unreadable then recognized", records: []nvmlsource.InventoryDevice{unreadable, gpu(1, "NVIDIA H100 80GB HBM3")}, want: "H100"},
		{name: "unrecognized", records: []nvmlsource.InventoryDevice{gpu(0, "NVIDIA A10"), gpu(1, "NVIDIA A10")}, want: ArchitectureUnknown},
		{name: "no model readable", records: []nvmlsource.InventoryDevice{unreadable}, failed: true},
		{name: "zero GPUs", failed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			arch, err := Architecture(readSnapshot(t, withRecords(tc.records...)))
			if (err != nil) != tc.failed || arch != tc.want {
				t.Fatalf("Architecture = %q, %v; want %q, failed=%v", arch, err, tc.want, tc.failed)
			}
		})
	}
}

func TestNVMLReaderFailures(t *testing.T) {
	for _, tc := range []struct {
		inst      *fakeInstance
		name      string
		operation string
		category  observation.CollectionErrorCategory
	}{
		{name: "NVML missing", inst: &fakeInstance{missing: true}, operation: "Init", category: observation.CollectionErrorCategoryUnsupported},
		{name: "NVML init failed", inst: &fakeInstance{missing: true, initErr: errors.New("init")}, operation: "Init", category: observation.CollectionErrorCategoryUnavailable},
		{name: "enumeration failed", inst: &fakeInstance{initErr: errors.New("get device count: Unknown Error")}, operation: "GetDevices", category: observation.CollectionErrorCategoryUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := readSnapshot(t, tc.inst)
			failure := snapshot.GetCollectionError()
			if failure.GetOperation() != tc.operation || failure.GetCategory() != tc.category {
				t.Fatalf("failure = %v, want %s %s", failure, tc.operation, tc.category)
			}
			if _, err := Architecture(snapshot); err == nil {
				t.Fatal("discovery succeeded without an inventory")
			}
			if _, ok := Count(snapshot); ok {
				t.Fatal("counted GPUs without an inventory")
			}
		})
	}
	t.Run("read error", func(t *testing.T) {
		inst := withRecords(gpu(0, "NVIDIA GB200"))
		inst.readErr = nvmlsource.ErrInUse
		if _, err := NVML(inst).Read(context.Background()); !errors.Is(err, nvmlsource.ErrInUse) || !errors.Is(err, ErrSourceBusy) {
			t.Fatalf("err = %v, want ErrInUse marked ErrSourceBusy", err)
		}
	})
}

type changingInventoryInstance struct {
	*fakeInstance
	refresh func() error
}

func (i changingInventoryInstance) Refresh() error { return i.refresh() }

func TestNVMLInventoryRefreshPreservesBusyCauseAndRecovers(t *testing.T) {
	for _, failure := range []error{nvmlsource.ErrInUse, errors.New("enumeration failed")} {
		t.Run(failure.Error(), func(t *testing.T) {
			inst := withRecords(gpu(0, "NVIDIA GB200"))
			refreshErr := failure
			changing := changingInventoryInstance{fakeInstance: inst, refresh: func() error { return refreshErr }}
			inv := New(func() (Reader, error) { return NVML(changing), nil })
			if _, err := Architecture(inv.Snapshot(context.Background(), testCycle(t, "first"))); err != nil {
				t.Fatal(err)
			}
			cycle := testCycle(t, "failed refresh")
			failed := inv.Snapshot(context.Background(), cycle)
			if failed.GetCollectionError().GetOperation() != "Refresh" {
				t.Fatalf("expected refresh failure, got %v", failed)
			}
			cause := inv.Cause(cycle)
			if !errors.Is(cause, failure) || errors.Is(cause, ErrSourceBusy) != errors.Is(failure, nvmlsource.ErrInUse) {
				t.Fatalf("refresh cause = %v, want original error with only ErrInUse marked busy", cause)
			}
			refreshErr = nil
			recovered := testCycle(t, "recovered")
			if _, err := Architecture(inv.Snapshot(context.Background(), recovered)); err != nil {
				t.Fatal(err)
			}
			if cause := inv.Cause(recovered); cause != nil {
				t.Fatalf("recovered inventory retained failure: %v", cause)
			}
		})
	}
}

func TestNVMLReaderRefreshesGPUCountAndArchitectureAcrossCycles(t *testing.T) {
	inst := withRecords(gpu(0, "NVIDIA GB200"), gpu(1, "NVIDIA GB200"))
	refreshes := 0
	changing := changingInventoryInstance{fakeInstance: inst, refresh: func() error {
		refreshes++
		next := withRecords(gpu(0, "NVIDIA H100 80GB HBM3"))
		inst.records, inst.devices = next.records, next.devices
		return nil
	}}
	inv := New(func() (Reader, error) { return NVML(changing), nil })
	first := testCycle(t, "first")
	snapshot := inv.Snapshot(context.Background(), first)
	if count, ok := Count(snapshot); !ok || count != 2 {
		t.Fatalf("first count = %d, %v", count, ok)
	}
	if arch, err := Architecture(snapshot); err != nil || arch != "GB200" {
		t.Fatalf("first architecture = %q, %v", arch, err)
	}
	inv.Snapshot(context.Background(), first)
	if refreshes != 0 {
		t.Fatalf("refreshed the freshly opened source %d times", refreshes)
	}
	snapshot = inv.Snapshot(context.Background(), testCycle(t, "second"))
	if count, ok := Count(snapshot); !ok || count != 1 {
		t.Fatalf("second count = %d, %v", count, ok)
	}
	if arch, err := Architecture(snapshot); err != nil || arch != "H100" {
		t.Fatalf("second architecture = %q, %v", arch, err)
	}
	if refreshes != 1 {
		t.Fatalf("refreshes = %d, want 1", refreshes)
	}
}

func TestNVMLInventoryReopensMissingLibraryNextCycle(t *testing.T) {
	opens := 0
	inv := New(func() (Reader, error) {
		opens++
		if opens == 1 {
			return NVML(nvmlsource.NewNoOp()), nil
		}
		return NVML(withRecords(gpu(0, "NVIDIA GB200"))), nil
	})
	first := inv.Snapshot(context.Background(), testCycle(t, "missing"))
	if first.GetCollectionError() == nil {
		t.Fatal("missing library did not produce a collection failure")
	}
	second := inv.Snapshot(context.Background(), testCycle(t, "available"))
	if count, ok := Count(second); !ok || count != 1 || opens != 2 {
		t.Fatalf("retry count=%d available=%v opens=%d, want 1/true/2", count, ok, opens)
	}
}

func TestOpenNVMLMarksBusyOpen(t *testing.T) {
	open := OpenNVML(func() (nvmlsource.Instance, error) { return nil, nvmlsource.ErrInUse })
	if _, err := open(); !errors.Is(err, nvmlsource.ErrInUse) || !errors.Is(err, ErrSourceBusy) {
		t.Fatalf("err = %v, want ErrInUse marked ErrSourceBusy", err)
	}
	failed := errors.New("load NVML")
	open = OpenNVML(func() (nvmlsource.Instance, error) { return nil, failed })
	if _, err := open(); !errors.Is(err, failed) || errors.Is(err, ErrSourceBusy) {
		t.Fatalf("err = %v, want only the open error", err)
	}
}

// The driver version is recorded on every slot, failed ones included, so it
// survives a lost GPU; its failure is a field error, not a discovery failure.
func TestNVMLReaderRecordsDriverVersion(t *testing.T) {
	lost := nvmlsource.InventoryDevice{SourceIndex: 1, HandleReturn: nvml.ERROR_GPU_IS_LOST, Error: errors.New("device 1 handle: GPU is lost")}

	inst := withRecords(gpu(0, "NVIDIA GB200"), lost)
	inst.driver = "575.51.03"
	snapshot := readSnapshot(t, inst)
	for i, entry := range snapshot.GetInventory().GetEntries() {
		if entry.GetGpu().GetDriverVersion() != "575.51.03" {
			t.Errorf("entry %d driver_version = %q", i, entry.GetGpu().GetDriverVersion())
		}
	}
	if o := driverVersionObservation(snapshot); o.GetValue().GetStringValue() != "575.51.03" {
		t.Errorf("driver version observation = %v, want 575.51.03", o)
	}

	for _, tc := range []struct {
		name   string
		driver string
		ret    nvml.Return
	}{
		{name: "query failed", ret: nvml.ERROR_UNKNOWN},
		{name: "empty version"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inst := withRecords(gpu(0, "NVIDIA GB200"))
			inst.driver, inst.driverRet = tc.driver, tc.ret
			snapshot := readSnapshot(t, inst)
			entry := snapshot.GetInventory().GetEntries()[0]
			if failure := entry.GetFieldErrors()["driver_version"]; failure.GetOperation() != "SystemGetDriverVersion" {
				t.Fatalf("driver_version field error = %v", failure)
			}
			if o := driverVersionObservation(snapshot); o.GetCollectionError() == nil {
				t.Fatalf("reported a driver version the query did not return: %v", o)
			}
			if arch, err := Architecture(snapshot); err != nil || arch != "GB200" {
				t.Fatalf("Architecture = %q, %v; a driver-version failure must not fail discovery", arch, err)
			}
		})
	}
}
