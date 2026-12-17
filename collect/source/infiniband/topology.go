// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package infiniband

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/dsx-ai-factory/health-validation/collect"
	"github.com/dsx-ai-factory/health-validation/collect/observation"
	ibsignals "github.com/dsx-ai-factory/health-validation/collect/signals/infiniband"
)

// Linux formats phys_port_name from the kernel port attributes. The netdev's
// interface name is operator-assigned and says nothing about its role.
var (
	wirePortName    = regexp.MustCompile(`^(l[0-9]+)?p[0-9]+(s[0-9]+)?$`)
	representorName = regexp.MustCompile(`^(c[0-9]+)?pf[0-9]+((vf|sf)[0-9]+)?$`)
)

type ethernetNetdev struct {
	dir, pci, switchID string
}

// pfNetdevs lists netdevs registered on the PF or its Ethernet auxiliary devices.
func (s *Source) pfNetdevs(ctx context.Context, parent, pci string) (map[string]ethernetNetdev, error) {
	children, err := fs.ReadDir(s.files, parent)
	if err != nil {
		return nil, err
	}
	dirs := []string{path.Join(parent, "net")}
	for _, child := range children {
		if strings.HasPrefix(child.Name(), "mlx5_core.eth.") {
			dirs = append(dirs, path.Join(parent, child.Name(), "net"))
		}
	}
	netdevs := make(map[string]ethernetNetdev)
	for _, dir := range dirs {
		entries, err := fs.ReadDir(s.files, dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			netPath := path.Join(dir, entry.Name())
			if typ, _ := fs.ReadFile(s.files, path.Join(netPath, "type")); strings.TrimSpace(string(typ)) == "32" {
				continue // ARPHRD_INFINIBAND on a mixed-mode adapter.
			}
			id, idErr := fs.ReadFile(s.files, path.Join(netPath, "phys_switch_id"))
			if idErr != nil && !errors.Is(idErr, fs.ErrNotExist) && !errors.Is(idErr, syscall.EOPNOTSUPP) {
				return nil, idErr
			}
			netdevs[entry.Name()] = ethernetNetdev{dir: netPath, pci: pci, switchID: strings.TrimSpace(string(id))}
		}
	}
	return netdevs, nil
}

// An RDMA device can span multiple PCI functions in the same slot. A shared
// hardware switch ID identifies its peer netdevs. A VF never supplies an uplink.
func (s *Source) ethernetNetdevs(ctx context.Context, base, pci string) (map[string]ethernetNetdev, error) {
	parent := path.Join(base, "device")
	netdevs, err := s.pfNetdevs(ctx, parent, pci)
	if err != nil {
		return nil, err
	}
	switches := make(map[string]bool)
	for _, dev := range netdevs {
		if dev.switchID != "" {
			switches[dev.switchID] = true
		}
	}
	if len(switches) == 0 {
		return netdevs, nil
	}
	bus := path.Join(parent, "subsystem/devices")
	functions, err := fs.ReadDir(s.files, bus)
	if err != nil {
		return nil, err
	}
	slot, _, _ := strings.Cut(pci, ".")
	for _, f := range functions {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		owner := f.Name()
		if owner == pci || !strings.HasPrefix(owner, slot+".") {
			continue
		}
		pf := path.Join(bus, owner)
		if _, err := fs.Lstat(s.files, path.Join(pf, "physfn")); err == nil {
			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		peers, err := s.pfNetdevs(ctx, pf, owner)
		if err != nil {
			return nil, err
		}
		for name, dev := range peers {
			if switches[dev.switchID] {
				netdevs[name] = dev
			}
		}
	}
	return netdevs, nil
}

// Enumerate physical netdevs independently of optional GIDs, including down links.
func (s *Source) ethernetUplinks(ctx context.Context, base, pci string, numbers []uint32, selected collect.Signals) (*observation.EthernetUplinks, error) {
	netdevs, err := s.ethernetNetdevs(ctx, base, pci)
	if err != nil {
		return nil, err
	}
	byNetdev := make(map[string]*observation.EthernetUplink)
	for _, name := range slices.Sorted(maps.Keys(netdevs)) {
		dev := netdevs[name]
		raw, err := fs.ReadFile(s.files, path.Join(dev.dir, "phys_port_name"))
		if err != nil {
			return nil, err
		}
		wire := strings.TrimSpace(string(raw))
		switch {
		case representorName.MatchString(wire):
			continue
		case !wirePortName.MatchString(wire):
			return nil, fmt.Errorf("%s: unrecognized phys_port_name %q", dev.dir, wire)
		}
		byNetdev[name] = &observation.EthernetUplink{Netdev: name, PhysPortName: wire, PciAddress: dev.pci}
	}
	if len(byNetdev) == 0 {
		return nil, fmt.Errorf("%s: no physical Ethernet netdev visible; uplinks can only be seen from the host network namespace", base)
	}

	for _, number := range numbers {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dir := path.Join(base, "ports", strconv.FormatUint(uint64(number), 10), "gid_attrs/ndevs")
		// GIDs are optional. If the mapping is unavailable, the netdev itself
		// supplies the link readings, without guessing an RDMA port number.
		gids, _ := fs.ReadDir(s.files, dir)
		var mapped *observation.EthernetUplink
		for _, gid := range gids {
			raw, err := fs.ReadFile(s.files, path.Join(dir, gid.Name()))
			if err != nil {
				continue
			}
			port := byNetdev[strings.TrimSpace(string(raw))]
			if port == nil {
				continue // A representor or an upper device, e.g. a VLAN.
			}
			if mapped != nil && mapped != port {
				return nil, fmt.Errorf("%s: GIDs identify multiple physical uplinks", dir)
			}
			mapped = port
		}
		if mapped != nil && mapped.RdmaPort == 0 {
			mapped.RdmaPort = number
		}
	}
	inventory := &observation.EthernetUplinks{}
	for _, name := range slices.Sorted(maps.Keys(byNetdev)) {
		port := byNetdev[name]
		if port.RdmaPort == 0 {
			dir := netdevs[name].dir
			wants := func(signals ...collect.Signal) bool {
				return slices.ContainsFunc(signals, func(signal collect.Signal) bool { return slices.Contains(selected, signal) })
			}
			if wants(ibsignals.State, ibsignals.StateName, ibsignals.PhysicalState, ibsignals.PhysicalStateName) {
				port.Carrier = netdevCarrier(s.files, dir)
			}
			if wants(ibsignals.Rate, ibsignals.RateGbps) {
				raw, err := fs.ReadFile(s.files, path.Join(dir, "speed"))
				if speed, parseErr := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 32); err == nil && parseErr == nil && speed > 0 && speed < math.MaxUint32 {
					port.SpeedMbps = new(uint32(speed))
				}
			}
		}
		inventory.Ports = append(inventory.Ports, port)
	}
	return inventory, nil
}

func netdevCarrier(files fs.FS, dir string) *bool {
	raw, err := fs.ReadFile(files, path.Join(dir, "carrier"))
	if errors.Is(err, syscall.EINVAL) {
		// Linux returns EINVAL for carrier on an administratively down netdev.
		flags, flagErr := fs.ReadFile(files, path.Join(dir, "flags"))
		value, parseErr := strconv.ParseUint(strings.TrimSpace(string(flags)), 0, 32)
		if flagErr == nil && parseErr == nil && value&1 == 0 { // IFF_UP
			return new(false)
		}
	}
	if err == nil {
		switch strings.TrimSpace(string(raw)) {
		case "0":
			return new(false)
		case "1":
			return new(true)
		}
	}
	return nil
}
