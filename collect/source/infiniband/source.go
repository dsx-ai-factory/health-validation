// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package infiniband reads port state and counters without persistence.
package infiniband

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/dsx-ai-factory/health-validation/collect"
	"github.com/dsx-ai-factory/health-validation/collect/observation"
	ibsignals "github.com/dsx-ai-factory/health-validation/collect/signals/infiniband"
)

const (
	Name        = "infiniband.sysfs"
	DefaultRoot = "/sys/class/infiniband"
	// VendorNVIDIA is the PCI vendor ID of ConnectX and BlueField HCAs, as
	// sysfs spells it; NVIDIA networking silicon kept Mellanox's ID.
	VendorNVIDIA = "0x15b3"
)

var ErrInUse = errors.New("InfiniBand read already in progress")

// Source owns a sysfs view and remembers restricted-PF files returning EINVAL.
// Recreate it after a driver/device reconfiguration to retry those files.
type Source struct {
	files      fs.FS
	excluded   map[string]bool
	restricted map[string]error
	// vendors selects devices by PCI vendor ID instead of by name when set.
	vendors map[string]bool
	mu      sync.Mutex
}

// Option configures a Source.
type Option func(*Source)

// WithExcludedDevices skips the named devices.
func WithExcludedDevices(names ...string) Option {
	return func(s *Source) {
		for _, name := range names {
			s.excluded[name] = true
		}
	}
}

// WithVendors selects devices by the PCI vendor ID in <device>/device/vendor
// (for example [VendorNVIDIA]) instead of by name. The default reads only
// devices named mlx*, as GPUd does, which misses an NVIDIA HCA the host has
// renamed (rdma0); a name filter wide enough to catch that also admits other
// vendors' and software RDMA devices, which have no PCI function.
//
// Only the device's own vendor file is consulted. A physical or SR-IOV
// virtual function has one; an mlx5 scalable function is an auxiliary-bus
// device whose vendor is recorded on its parent, so it is skipped like a
// software RDMA device. Its parent function is still selected.
func WithVendors(ids ...string) Option {
	return func(s *Source) {
		s.vendors = make(map[string]bool, len(ids))
		for _, id := range ids {
			s.vendors[strings.ToLower(id)] = true
		}
	}
}

// New uses /sys/class/infiniband when files is nil. An fs.FS permits fixture
// testing and alternate host mounts without changing process-global paths.
func New(files fs.FS, opts ...Option) *Source {
	if files == nil {
		files = os.DirFS(DefaultRoot)
	}
	s := &Source{files: files, excluded: make(map[string]bool), restricted: make(map[string]error)}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Reading is one selected signal for a typed HCA or port target.
// A reported unsupported value is NoValue, not a collection failure.
type Reading struct {
	Signal  collect.Signal
	Value   *observation.Value
	NoValue *observation.NoValue
	Failure *observation.CollectionError
	Target  *observation.ObservationTarget
	// LinkLayer accompanies every port reading, even when not selected as a signal.
	// Nil means link_layer could not be read, or this is a device reading.
	LinkLayer *string
}

// Read re-enumerates ports on every call and preserves successful fields when
// a sibling field or device fails. Port reads always include link_layer, as GPUd
// does; all other files are read only when selected.
func (s *Source) Read(ctx context.Context, selected collect.Signals) ([]Reading, error) {
	if ctx == nil {
		return nil, fmt.Errorf("collection context is required")
	}
	if !s.mu.TryLock() {
		return nil, ErrInUse
	}
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Resolve by ID before parsing so external Signal implementations cannot
	// change the canonical value type or unit, or duplicate a reading.
	selected, err := collect.NewOp(collect.WithSignalID(selected.IDs()...)).Signals(ibsignals.All())
	if err != nil {
		return nil, err
	}
	physical := slices.Contains(selected, ibsignals.PhysicalPort)
	var deviceSignals, portSignals collect.Signals
	perDevice := ibsignals.DeviceSignals()
	for _, signal := range selected {
		if signal == ibsignals.PhysicalPort {
			continue
		}
		if slices.Contains(perDevice, signal) {
			deviceSignals = append(deviceSignals, signal)
		} else {
			portSignals = append(portSignals, signal)
		}
	}
	if len(selected) == 0 {
		return nil, nil
	}
	cache := make(map[string]fileResult)
	devices, err := s.devicePaths(ctx, physical || slices.Contains(deviceSignals, ibsignals.PhysicalFunctionPCIAddress), cache)
	if err != nil {
		return nil, err
	}
	names := slices.Sorted(maps.Keys(devices))
	var readings []Reading
	var functions map[string]Reading
	if physical {
		functions, readings, err = s.physicalDevices(ctx, names, devices, cache)
		if err != nil {
			return nil, err
		}
	}
	for _, device := range names {
		base := devices[device]
		deviceTarget := observation.InfiniBandDeviceTarget(device)
		for _, signal := range deviceSignals {
			if contextErr := ctx.Err(); contextErr != nil {
				return nil, contextErr
			}
			readings = append(readings, s.readSignal(signal, path.Join(base, paths[signal.ID()]), deviceTarget, cache))
		}
		function, isPhysical := functions[device]
		if len(portSignals) == 0 && !isPhysical {
			continue
		}
		ports, portsErr := fs.ReadDir(s.files, path.Join(base, "ports"))
		if portsErr != nil {
			if isPhysical {
				readings = append(readings, Reading{Signal: ibsignals.PhysicalPort, Target: deviceTarget, Failure: Failure(portsErr)})
			}
			for _, signal := range portSignals {
				readings = append(readings, Reading{Signal: signal, Target: deviceTarget, Failure: Failure(portsErr)})
			}
			continue
		}
		// GPUd orders ports numerically, not lexicographically.
		slices.SortStableFunc(ports, func(a, b fs.DirEntry) int {
			x, _ := strconv.ParseUint(a.Name(), 10, 32)
			y, _ := strconv.ParseUint(b.Name(), 10, 32)
			return cmp.Compare(x, y)
		})
		var ethernetPorts []uint32
		for _, port := range ports {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			portNumber, parseErr := strconv.ParseUint(port.Name(), 10, 32)
			if parseErr != nil {
				continue
			}
			portName := strconv.FormatUint(portNumber, 10)
			portPath := path.Join(base, "ports", portName)
			target := observation.InfiniBandPortTarget(device, uint32(portNumber))
			// GPUd's class collector requires link_layer before reading port values.
			layer := s.readSignal(ibsignals.LinkLayer, path.Join(portPath, "link_layer"), target, cache)
			if isPhysical {
				r := function
				r.Target = target
				linkLayer := layer.Value.GetStringValue()
				r.LinkLayer = &linkLayer
				switch {
				case layer.Failure != nil:
					r.Value, r.Failure, r.LinkLayer = nil, layer.Failure, nil
					readings = append(readings, r)
				case r.Value != nil && strings.EqualFold(linkLayer, "Ethernet"):
					ethernetPorts = append(ethernetPorts, uint32(portNumber))
				default:
					readings = append(readings, r)
				}
			}
			if len(portSignals) == 0 {
				continue
			}
			if layer.Failure != nil {
				for _, signal := range portSignals {
					readings = append(readings, Reading{Signal: signal, Target: target, Failure: layer.Failure})
				}
				continue
			}
			linkLayer := layer.Value.GetStringValue()
			counterErrors := s.counterErrors(portPath, portSignals)
			for _, signal := range portSignals {
				if contextErr := ctx.Err(); contextErr != nil {
					return nil, contextErr
				}
				file := paths[signal.ID()]
				name := path.Join(portPath, file)
				if err := counterErrors[file]; err != nil {
					failure := Failure(err)
					failure.Operation = name
					readings = append(readings, Reading{Signal: signal, Target: target, Failure: failure, LinkLayer: &linkLayer})
					continue
				}
				reading := s.readSignal(signal, name, target, cache)
				reading.LinkLayer = &linkLayer
				readings = append(readings, reading)
			}
		}
		if len(ethernetPorts) != 0 {
			inventory, err := s.ethernetUplinks(ctx, base, function.Value.GetStringValue(), ethernetPorts, portSignals)
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			ethernet := "Ethernet"
			r := Reading{Signal: ibsignals.PhysicalPort, Target: deviceTarget, LinkLayer: &ethernet}
			if err != nil {
				r.Failure = Failure(err)
				r.Failure.Operation = "resolve physical Ethernet ports"
			} else {
				r.Value = &observation.Value{Kind: &observation.Value_EthernetUplinks{EthernetUplinks: inventory}}
			}
			readings = append(readings, r)
		}
	}
	return readings, nil
}

// devicePaths includes the parent RDMA devices reachable through a selected
// VF's physfn link when fabric topology is requested. Prefer a direct class
// entry when the same HCA is visible through both paths.
func (s *Source) devicePaths(ctx context.Context, followParents bool, cache map[string]fileResult) (map[string]string, error) {
	entries, err := fs.ReadDir(s.files, ".")
	if err != nil {
		return nil, fmt.Errorf("cannot list RDMA devices (is an RDMA driver loaded?): %w", err)
	}
	devices := make(map[string]string)
	parents := make(map[string]bool)
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		name := entry.Name()
		if s.excluded[name] || !s.selects(name) {
			continue
		}
		devices[name] = name
		if !followParents {
			continue
		}
		parent := s.readSignal(ibsignals.PhysicalFunctionPCIAddress, path.Join(name, paths[ibsignals.PhysicalFunctionPCIAddress.ID()]), observation.InfiniBandDeviceTarget(name), cache)
		address := parent.Value.GetStringValue()
		if address == "" || parents[address] {
			continue
		}
		dir := path.Join(name, "device/physfn/infiniband")
		hcas, err := fs.ReadDir(s.files, dir)
		if err != nil {
			// A direct class entry can still identify this PF by PCI address.
			continue
		}
		parents[address] = true
		for _, hca := range hcas {
			if _, seen := devices[hca.Name()]; !seen && !s.excluded[hca.Name()] {
				devices[hca.Name()] = path.Join(dir, hca.Name())
			}
		}
	}
	return devices, nil
}

// physicalDevices resolves VFs against the PFs reachable in this collection.
// Only native RDMA devices supply port readings for the physical inventory.
func (s *Source) physicalDevices(ctx context.Context, names []string, devices map[string]string, cache map[string]fileResult) (map[string]Reading, []Reading, error) {
	functions := make(map[string]Reading)
	addresses := make(map[string]bool)
	var vfs []Reading
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		target := observation.InfiniBandDeviceTarget(name)
		read := func(signal collect.Signal) Reading {
			return s.readSignal(signal, path.Join(devices[name], paths[signal.ID()]), target, cache)
		}
		parent := read(ibsignals.PhysicalFunctionPCIAddress)
		if parent.NoValue != nil && read(ibsignals.HCAType).Value.GetStringValue() != "MT4126" {
			pci := read(ibsignals.PhysicalPort)
			functions[name] = pci
			if pci.Value != nil {
				addresses[pci.Value.GetStringValue()] = true
			}
			continue
		}
		vfs = append(vfs, parent)
	}
	var unresolved []string
	var readings []Reading
	for _, vf := range vfs {
		device := vf.Target.GetInfiniBandDevice().GetName()
		address := vf.Value.GetStringValue()
		switch {
		case vf.Failure != nil:
			unresolved = append(unresolved, fmt.Sprintf("%s: %s", device, vf.Failure.GetDetail()))
		case address == "":
			unresolved = append(unresolved, device+": virtual function with no physfn link to its parent")
		case !addresses[address]:
			unresolved = append(unresolved, fmt.Sprintf("%s: its parent %s exposes no RDMA device", device, address))
		default:
			readings = append(readings, Reading{Signal: ibsignals.PhysicalPort, Target: vf.Target, NoValue: &observation.NoValue{
				Reason: observation.NoValueReasonNoTargets, Detail: "virtual function of " + address,
			}})
		}
	}
	if len(unresolved) > 0 {
		// Without a parent we cannot attribute this failure to a physical HCA.
		// Preserve the other physical readings and fail only the inventory.
		readings = append(readings, Reading{Signal: ibsignals.PhysicalPort, Failure: &observation.CollectionError{
			Category: observation.CollectionErrorCategoryUnavailable, Operation: "resolve physical function", Detail: strings.Join(unresolved, "; ") + "; the fabric checks need each parent function and its RDMA device to be visible",
		}})
	}
	return functions, readings, nil
}

// selects applies the configured device filter. Without a vendor file the
// device is not a PCI function (a software RDMA device) and is skipped; a
// vendor file that exists but cannot be read leaves the identity unknown,
// and the device is read rather than silently dropped.
func (s *Source) selects(device string) bool {
	if s.vendors == nil {
		return strings.HasPrefix(device, "mlx")
	}
	raw, err := fs.ReadFile(s.files, path.Join(device, "device", "vendor"))
	if err != nil {
		return !errors.Is(err, fs.ErrNotExist)
	}
	return s.vendors[strings.ToLower(strings.TrimSpace(string(raw)))]
}

// counterErrors checks selected counters against directory entries before reading.
// GPUd skips nonregular files; each selected directory is listed only once.
func (s *Source) counterErrors(portPath string, signals collect.Signals) map[string]error {
	failures := make(map[string]error)
	for _, dir := range []string{"counters", "hw_counters"} {
		var selected []string
		for _, signal := range signals {
			if file := paths[signal.ID()]; path.Dir(file) == dir {
				selected = append(selected, file)
			}
		}
		if len(selected) == 0 {
			continue
		}
		entries, err := fs.ReadDir(s.files, path.Join(portPath, dir))
		files := make(map[string]fs.DirEntry, len(entries))
		for _, entry := range entries {
			files[entry.Name()] = entry
		}
		for _, file := range selected {
			switch entry := files[path.Base(file)]; {
			case err != nil:
				failures[file] = err
			case entry == nil:
				failures[file] = fs.ErrNotExist
			case !entry.Type().IsRegular():
				failures[file] = syscall.EOPNOTSUPP
			}
		}
	}
	return failures
}

// A physfn link names the parent BDF even when its target is hidden by a
// mount. The parent might still be visible as a direct RDMA class entry.
func (s *Source) physicalFunctionAddress(name string) ([]byte, error) {
	link, err := fs.ReadLink(s.files, name)
	if err == nil {
		return []byte(path.Base(link)), nil
	}
	if !errors.Is(err, fs.ErrInvalid) && !errors.Is(err, syscall.EINVAL) {
		return nil, err
	}
	// A filesystem without ReadLink, or a bind-mounted directory in place
	// of the link, can still expose the parent function's uevent.
	raw, err := fs.ReadFile(s.files, path.Join(name, "uevent"))
	return []byte(pciSlotName(string(raw))), err
}

func (s *Source) readFile(name string) ([]byte, error) {
	if err := s.restricted[name]; err != nil {
		return nil, err
	}
	raw, err := fs.ReadFile(s.files, name)
	// Repeated EINVAL reads on restricted PFs generate ACCESS_REG kernel errors.
	if group := path.Base(path.Dir(name)); errors.Is(err, syscall.EINVAL) && (group == "counters" || group == "hw_counters") {
		s.restricted[name] = err
	}
	return raw, err
}

// Failure normalizes source and collection-cycle errors without health policy.
func Failure(err error) *observation.CollectionError {
	category := observation.CollectionErrorCategorySourceError
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, collect.ErrCollectionTimeout):
		category = observation.CollectionErrorCategoryTimeout
	case errors.Is(err, fs.ErrPermission):
		category = observation.CollectionErrorCategoryPermissionDenied
	case errors.Is(err, syscall.EINVAL), errors.Is(err, syscall.EOPNOTSUPP), errors.Is(err, fs.ErrInvalid), err.Error() == "operation not supported":
		category = observation.CollectionErrorCategoryUnsupported
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, context.Canceled), errors.Is(err, collect.ErrCollectionCanceled), errors.Is(err, ErrInUse):
		category = observation.CollectionErrorCategoryUnavailable
	}
	return &observation.CollectionError{Category: category, Detail: err.Error()}
}

type fileResult struct {
	err error
	raw []byte
}

func (s *Source) readSignal(signal collect.Signal, name string, target *observation.ObservationTarget, cache map[string]fileResult) Reading {
	reading := Reading{Signal: signal, Target: target}
	result, cached := cache[name]
	if !cached {
		if signal == ibsignals.PhysicalFunctionPCIAddress {
			result.raw, result.err = s.physicalFunctionAddress(name)
		} else {
			result.raw, result.err = s.readFile(name)
		}
		cache[name] = result
	}
	raw, err := result.raw, result.err
	switch {
	case signal == ibsignals.PhysicalFunctionPCIAddress && errors.Is(err, fs.ErrNotExist):
		// A PF has no physfn. A mounted parent directory missing its
		// uevent is a collection failure.
		if _, linkErr := fs.Lstat(s.files, name); errors.Is(linkErr, fs.ErrNotExist) {
			reading.NoValue = &observation.NoValue{Reason: observation.NoValueReasonNotSupported, Detail: "no physfn link"}
		} else {
			reading.Failure = Failure(err)
		}
	case err != nil:
		reading.Failure = Failure(err)
	case path.Dir(paths[signal.ID()]) != "." && strings.Contains(string(raw), "N/A (no PMA)"):
		status := strings.TrimSpace(string(raw))
		reading.NoValue = &observation.NoValue{Reason: observation.NoValueReasonNotSupported, SourceStatus: status, Detail: status}
	default:
		reading.Value, err = parse(signal, string(raw))
		if err != nil {
			reading.Failure = &observation.CollectionError{Category: observation.CollectionErrorCategoryParseError, Detail: err.Error()}
		}
	}
	if reading.Failure != nil {
		reading.Failure.Operation = name
	}
	return reading
}
