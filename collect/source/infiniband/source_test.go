// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package infiniband

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/health-validation/collect"
	"github.com/dsx-ai-factory/health-validation/collect/observation"
	ibsignals "github.com/dsx-ai-factory/health-validation/collect/signals/infiniband"
)

func TestRead(t *testing.T) {
	files := fstest.MapFS{
		"mlx5_0/ports/1/link_layer":                {Data: []byte("InfiniBand")},
		"mlx5_0/ports/1/state":                     {Data: []byte("4: ACTIVE\n")},
		"mlx5_0/ports/1/rate":                      {Data: []byte("2.5 Gb/sec (1X SDR)\n")},
		"mlx5_0/ports/1/counters/port_rcv_data":    {Data: []byte("123\n")},
		"mlx5_0/ports/1/counters/port_xmit_data":   {Data: []byte("18446744073709551615")},
		"mlx5_0/ports/1/hw_counters/out_of_buffer": {Data: []byte(" \tN/A (no PMA)\n")},
		"mlx5_1/ports/1/link_layer":                {Data: []byte("InfiniBand")},
		"mlx5_1/ports/1/state":                     {Data: []byte("bad state")},
	}
	s := New(files)
	signals := collect.Signals{ibsignals.State, ibsignals.Rate, ibsignals.PortRcvData, ibsignals.PortXmitData, ibsignals.HardwareOutOfBuffer}
	readings, err := s.Read(context.Background(), signals)
	require.NoError(t, err)
	require.Len(t, readings, 10)
	for i, reading := range readings {
		device := "mlx5_0"
		if i >= len(signals) {
			device = "mlx5_1"
		}
		require.Equal(t, device, reading.Target.GetInfiniBandPort().GetDevice().GetName())
		require.Equal(t, uint32(1), reading.Target.GetInfiniBandPort().GetPort())
	}
	for i, want := range []int64{4, 312500000, 492} {
		require.Equal(t, want, readings[i].Value.GetIntValue())
		require.Nil(t, readings[i].Failure)
	}
	require.Equal(t, observation.CollectionErrorCategoryParseError, readings[3].Failure.GetCategory())
	require.Nil(t, readings[4].Failure)
	require.Nil(t, readings[4].Value)
	require.Equal(t, observation.NoValueReasonNotSupported, readings[4].NoValue.GetReason())
	require.Equal(t, "N/A (no PMA)", readings[4].NoValue.GetSourceStatus())
	require.Equal(t, "N/A (no PMA)", readings[4].NoValue.GetDetail())
	require.Equal(t, observation.CollectionErrorCategoryParseError, readings[5].Failure.GetCategory())
	require.Equal(t, observation.CollectionErrorCategoryUnavailable, readings[6].Failure.GetCategory())
	s = New(files, WithExcludedDevices("mlx5_1"))
	readings, err = s.Read(context.Background(), collect.Signals{ibsignals.State})
	require.NoError(t, err)
	require.Len(t, readings, 1)
	// Re-enumeration discovers newly added ports without rebuilding the source.
	files["mlx5_0/ports/2/link_layer"] = &fstest.MapFile{Data: []byte("InfiniBand")}
	files["mlx5_0/ports/2/state"] = &fstest.MapFile{Data: []byte("1: DOWN")}
	readings, err = s.Read(context.Background(), collect.Signals{ibsignals.State})
	require.NoError(t, err)
	require.Len(t, readings, 2)
}

type restrictedFS struct {
	fs.FS
	reads int
}

func (f *restrictedFS) ReadFile(name string) ([]byte, error) {
	if strings.HasSuffix(name, "/link_layer") {
		return fs.ReadFile(f.FS, name)
	}
	f.reads++
	return nil, syscall.EINVAL
}

func TestRestrictedFilesAndSelection(t *testing.T) {
	files := &restrictedFS{FS: fstest.MapFS{"mlx5_0/ports/1/link_layer": {Data: []byte("InfiniBand")}, "mlx5_0/ports/1/state": {}, "mlx5_0/ports/1/counters/link_downed": {}}}
	s := New(files)
	for range 2 {
		readings, err := s.Read(context.Background(), collect.Signals{ibsignals.LinkDowned})
		require.NoError(t, err)
		require.Len(t, readings, 1)
		require.Equal(t, observation.CollectionErrorCategoryUnsupported, readings[0].Failure.GetCategory())
		require.Nil(t, readings[0].NoValue)
		require.Equal(t, "mlx5_0", readings[0].Target.GetInfiniBandPort().GetDevice().GetName())
		require.Equal(t, uint32(1), readings[0].Target.GetInfiniBandPort().GetPort())
	}
	require.Equal(t, 1, files.reads)
}

func TestParseBoundaries(t *testing.T) {
	for _, raw := range []string{"NaN Gb/sec", "+Inf Gb/sec", "-1 Gb/sec", "", "1e100 Gb/sec"} {
		_, err := parse(ibsignals.Rate, raw)
		assert.Error(t, err)
	}
	for _, raw := range []string{"-1", "18446744073709551615", "4611686018427387904", "invalid"} {
		_, err := parse(ibsignals.PortRcvData, raw)
		assert.Error(t, err)
	}
	wide, err := parse(ibsignals.LinkDowned, "18446744073709551615")
	require.NoError(t, err)
	require.Equal(t, ^uint64(0), wide.GetUintValue())
	wide, err = parse(ibsignals.PortRcvData, "2305843009213693952")
	require.NoError(t, err)
	require.Equal(t, uint64(1)<<63, wide.GetUintValue())
	_, err = parse(ibsignals.State, "4:ACTIVE:extra")
	assert.Error(t, err)
	require.Len(t, paths, len(ibsignals.All()))
	for _, signal := range ibsignals.All() {
		assert.NotEqual(t, "", paths[signal.ID()])
	}
}

func TestPCISlotName(t *testing.T) {
	value, err := parse(ibsignals.PhysicalPort, "DRIVER=mlx5_core\nPCI_SLOT_NAME=0000000A:AF:1F.7\nPCI_ID=15B3:1021\n")
	require.NoError(t, err)
	require.Equal(t, "000a:af:1f.7", value.GetStringValue())
	for _, uevent := range []string{"PCI_ID=15B3:1021", "PCI_SLOT_NAME=", "PCI_SLOT_NAME=17:00.0", "PCI_SLOT_NAME=0000:17:20.0", "PCI_SLOT_NAME=0000:17:00.8"} {
		_, err := parse(ibsignals.PhysicalPort, uevent)
		require.Error(t, err, uevent)
	}
}

func TestPhysicalFunctionAddressFromMountedDirectory(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "mlx5_0", "device", "physfn")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	files := os.DirFS(root)
	for _, fsys := range []fs.FS{files, struct{ fs.FS }{files}} {
		source := New(fsys)
		read := func(uevent string) Reading {
			t.Helper()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "uevent"), []byte(uevent), 0o600))
			readings, err := source.Read(context.Background(), collect.Signals{ibsignals.PhysicalFunctionPCIAddress})
			require.NoError(t, err)
			require.Len(t, readings, 1)
			return readings[0]
		}
		require.Equal(t, "0001:17:00.3", read("PCI_SLOT_NAME=0001:17:00.3\n").Value.GetStringValue())
		require.Equal(t, observation.CollectionErrorCategoryParseError, read("DRIVER=mlx5_core\n").Failure.GetCategory())
	}
}

// A missing InfiniBand class is a read failure, not an empty inventory: the
// source cannot tell a host without RDMA devices from one whose driver is
// not loaded, so that judgment is left to consumers.
func TestMissingClassIsAFailure(t *testing.T) {
	s := New(os.DirFS(filepath.Join(t.TempDir(), "absent")))
	readings, err := s.Read(context.Background(), collect.Signals{ibsignals.State, ibsignals.FirmwareVersion})
	require.ErrorIs(t, err, fs.ErrNotExist)
	require.Empty(t, readings)
}

// The mlx name filter matches GPUd, so a renamed NVIDIA HCA is skipped
// unless the consumer selects by PCI vendor, which also leaves out other
// vendors' devices and software RDMA devices that have no PCI function.
func TestWithVendorsSelectsByPCIVendor(t *testing.T) {
	files := fstest.MapFS{
		"mlx5_0/device/vendor":        {Data: []byte("0x15b3\n")},
		"mlx5_0/ports/1/link_layer":   {Data: []byte("InfiniBand")},
		"mlx5_0/ports/1/state":        {Data: []byte("4: ACTIVE\n")},
		"rdma0/device/vendor":         {Data: []byte("0x15B3\n")},
		"rdma0/ports/1/link_layer":    {Data: []byte("InfiniBand")},
		"rdma0/ports/1/state":         {Data: []byte("1: DOWN\n")},
		"bnxt_re0/device/vendor":      {Data: []byte("0x14e4\n")},
		"bnxt_re0/ports/1/link_layer": {Data: []byte("Ethernet")},
		"bnxt_re0/ports/1/state":      {Data: []byte("1: DOWN\n")},
		"rxe0/ports/1/link_layer":     {Data: []byte("Ethernet")},
		"rxe0/ports/1/state":          {Data: []byte("1: DOWN\n")},
		"opaque0/device/vendor":       {Data: []byte("0x14e4\n")},
		"opaque0/ports/1/link_layer":  {Data: []byte("InfiniBand")},
		"opaque0/ports/1/state":       {Data: []byte("1: DOWN\n")},
	}
	devices := func(readings []Reading) []string {
		var out []string
		for _, r := range readings {
			out = append(out, r.Target.GetInfiniBandPort().GetDevice().GetName())
		}
		return out
	}

	readings, err := New(files).Read(context.Background(), collect.Signals{ibsignals.State})
	require.NoError(t, err)
	require.Equal(t, []string{"mlx5_0"}, devices(readings))

	// opaque0's vendor file exists but cannot be read: identity unknown, so it is read.
	denied := deniedFS{FS: files, name: "opaque0/device/vendor"}
	readings, err = New(denied, WithVendors(VendorNVIDIA)).Read(context.Background(), collect.Signals{ibsignals.State})
	require.NoError(t, err)
	require.Equal(t, []string{"mlx5_0", "opaque0", "rdma0"}, devices(readings))
	require.Equal(t, int64(1), readings[2].Value.GetIntValue())
}

// deniedFS refuses to open one path, as sysfs does for a file the process
// may not read.
type deniedFS struct {
	fs.FS
	name string
}

func (f deniedFS) Open(name string) (fs.File, error) {
	if name == f.name {
		return nil, fs.ErrPermission
	}
	return f.FS.Open(name)
}

func TestDeviceInventoryWithoutPorts(t *testing.T) {
	s := New(fstest.MapFS{"mlx5_0/fw_ver": {Data: []byte("28.41.1000\n")}, "mlx5_0/board_id": {Data: []byte("board")}})
	readings, err := s.Read(context.Background(), collect.Signals{ibsignals.FirmwareVersion, ibsignals.BoardID})
	require.NoError(t, err)
	require.Len(t, readings, 2)
	require.Equal(t, "28.41.1000", readings[0].Value.GetStringValue())
	for _, reading := range readings {
		require.Equal(t, "mlx5_0", reading.Target.GetInfiniBandDevice().GetName())
	}
	readings, err = s.Read(context.Background(), collect.Signals{ibsignals.HCAType, ibsignals.State})
	require.NoError(t, err)
	require.Len(t, readings, 2)
	for _, reading := range readings {
		require.Equal(t, "mlx5_0", reading.Target.GetInfiniBandDevice().GetName())
		require.Equal(t, observation.CollectionErrorCategoryUnavailable, reading.Failure.GetCategory())
	}
}

// An uplink no GID maps reads its netdev for whichever state and rate
// signals the caller selected, numeric or named.
func TestEthernetUplinkFallbackFollowsSelection(t *testing.T) {
	files := fstest.MapFS{
		"mlx5_0/device/uevent":                  {Data: []byte("PCI_SLOT_NAME=0000:01:00.0\n")},
		"mlx5_0/ports/1/link_layer":             {Data: []byte("Ethernet\n")},
		"mlx5_0/device/net/eth0/phys_port_name": {Data: []byte("p0\n")},
		"mlx5_0/device/net/eth0/carrier":        {Data: []byte("1\n")},
		"mlx5_0/device/net/eth0/speed":          {Data: []byte("400000\n")},
	}
	for _, tc := range []struct {
		name                   string
		selected               collect.Signals
		wantCarrier, wantSpeed bool
	}{
		{name: "identity only", selected: collect.Signals{ibsignals.PhysicalPort}},
		{name: "numeric", selected: collect.Signals{ibsignals.PhysicalPort, ibsignals.State, ibsignals.Rate}, wantCarrier: true, wantSpeed: true},
		{name: "named", selected: collect.Signals{ibsignals.PhysicalPort, ibsignals.PhysicalStateName, ibsignals.RateGbps}, wantCarrier: true, wantSpeed: true},
		{name: "state without rate", selected: collect.Signals{ibsignals.PhysicalPort, ibsignals.PhysicalState}, wantCarrier: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			readings, err := New(files).Read(context.Background(), tc.selected)
			require.NoError(t, err)
			var uplinks []*observation.EthernetUplink
			for _, reading := range readings {
				if reading.Signal == ibsignals.PhysicalPort {
					uplinks = reading.Value.GetEthernetUplinks().GetPorts()
				}
			}
			require.Len(t, uplinks, 1)
			require.Equal(t, tc.wantCarrier, uplinks[0].Carrier != nil && uplinks[0].GetCarrier())
			require.Equal(t, tc.wantSpeed, uplinks[0].GetSpeedMbps() == 400000)
		})
	}
}

// A consumer's Signal need not be comparable or use the library's concrete type.
type externalSignal []string

func (s externalSignal) ID() string    { return s[0] }
func (s externalSignal) Unit() *string { unit := "wrong"; return &unit }

func TestCanonicalSelection(t *testing.T) {
	s := New(fstest.MapFS{"mlx5_0/ports/1/link_layer": {Data: []byte("InfiniBand")}, "mlx5_0/ports/1/counters/port_rcv_data": {Data: []byte("10")}})
	definition := externalSignal{ibsignals.PortRcvData.ID()}
	readings, err := s.Read(context.Background(), collect.Signals{definition, definition})
	require.NoError(t, err)
	require.Len(t, readings, 1)
	require.Equal(t, int64(40), readings[0].Value.GetIntValue())
	require.Equal(t, "bytes", *readings[0].Signal.Unit())
}

func TestPortReadAlwaysIncludesLinkLayer(t *testing.T) {
	for _, layer := range []string{" InfiniBand\n", "Ethernet", "Unknown", ""} {
		t.Run(layer, func(t *testing.T) {
			s := New(fstest.MapFS{
				"mlx5_0/ports/1/link_layer": {Data: []byte(layer)},
				"mlx5_0/ports/1/state":      {Data: []byte("4: ACTIVE")},
			})
			readings, err := s.Read(context.Background(), collect.Signals{ibsignals.State})
			require.NoError(t, err)
			require.Len(t, readings, 1)
			require.Nil(t, readings[0].Failure)
			require.NotNil(t, readings[0].LinkLayer)
			require.Equal(t, strings.TrimSpace(layer), *readings[0].LinkLayer)
			require.Equal(t, int64(4), readings[0].Value.GetIntValue())
		})
	}
}
