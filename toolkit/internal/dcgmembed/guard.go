// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package dcgmembed holds the node checks that decide whether the CLI may start
// DCGM inside its own process when no hostengine answers. NVIDIA supports one
// DCGM engine per node, so each check refuses whenever another engine may exist.
package dcgmembed

import (
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"
	"syscall"

	"github.com/dsx-ai-factory/health-validation/collect/source/process"
)

// hostPIDNamespace is the fixed inode of the initial PID namespace.
const hostPIDNamespace = "pid:[4026531836]"

// hostengineUnits are the systemd units that run nv-hostengine.
var hostengineUnits = []string{"nvidia-dcgm.service", "dcgm.service", "cuda-dcgm.service"}

// CheckOtherEngines returns an error when this process cannot see every host
// process or does not share the host network namespace, which scopes [Lock],
// or when nv-hostengine, dcgm-exporter (which embeds DCGM by default), or dcgmi
// (whose diag can embed DCGM) is running. fsys is the root filesystem. DCGM
// embedded in any other process stays invisible.
func CheckOtherEngines(fsys fs.FS) error {
	namespace, err := fs.ReadLink(fsys, "proc/self/ns/pid")
	if err != nil {
		return fmt.Errorf("read the PID namespace: %w", err)
	}
	if namespace != hostPIDNamespace {
		return fmt.Errorf("running outside the host PID namespace (%s), so another DCGM engine would be invisible; set HV_DCGM_ADDRESS", namespace)
	}
	reader := process.New(fsys)
	if _, err = reader.Comm(1); err != nil {
		return fmt.Errorf("cannot see every process (PID 1: %w), so another DCGM engine could be hidden; run as root with CAP_SYS_PTRACE or set HV_DCGM_ADDRESS", err)
	}
	network, err := fs.ReadLink(fsys, "proc/self/ns/net")
	if err != nil {
		return fmt.Errorf("read the network namespace: %w", err)
	}
	hostNetwork, err := fs.ReadLink(fsys, "proc/1/ns/net")
	if err != nil {
		return fmt.Errorf("read the host network namespace (PID 1: %w); run as root with CAP_SYS_PTRACE or set HV_DCGM_ADDRESS", err)
	}
	if network != hostNetwork {
		return fmt.Errorf("running outside the host network namespace (%s), so the embedded DCGM lock would not reach other runs; set HV_DCGM_ADDRESS", network)
	}
	pids, err := reader.PIDs()
	if err != nil {
		return fmt.Errorf("list processes: %w", err)
	}
	for _, pid := range pids {
		comm, commErr := reader.Comm(pid)
		// ENOENT or ESRCH: the process exited after PIDs listed it. ErrMalformed:
		// a non-UTF-8 comm cannot match the names below.
		if errors.Is(commErr, fs.ErrNotExist) || errors.Is(commErr, syscall.ESRCH) || errors.Is(commErr, process.ErrMalformed) {
			continue
		}
		if commErr != nil {
			return fmt.Errorf("read process %d: %w", pid, commErr)
		}
		switch comm {
		case "nv-hostengine":
			return fmt.Errorf("nv-hostengine is running (pid %d); set HV_DCGM_ADDRESS to an address that reaches it", pid)
		case "dcgm-exporter", "dcgmi":
			return fmt.Errorf("%s is running (pid %d) and may run its own DCGM engine", comm, pid)
		}
	}
	return nil
}

// unitDirs hold systemd enablement links: etc for systemctl enable, run for
// systemctl enable --runtime, and the vendor directories for units a package or
// image enables.
var unitDirs = []string{"etc/systemd/system", "run/systemd/system", "usr/lib/systemd/system", "lib/systemd/system"}

// HostengineEnabled returns an error when the host's systemd enables a DCGM
// hostengine unit, because that node expects its own hostengine, which may be
// stopped or still starting, or when a unit directory cannot be read. fsys is
// the root filesystem; the units are read through PID 1's root, so a container
// with its own root filesystem still sees the host's. A unit file that is
// installed but not enabled does not count: the DCGM package installs one
// beside libdcgm.
func HostengineEnabled(fsys fs.FS) error {
	for _, dir := range unitDirs {
		units := path.Join("proc/1/root", dir)
		entries, err := fs.ReadDir(fsys, units)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read %s (%w), so an enabled DCGM hostengine unit could be missed; run as root with CAP_SYS_PTRACE or set HV_DCGM_ADDRESS", units, err)
		}
		for _, entry := range entries {
			if !strings.HasSuffix(entry.Name(), ".wants") {
				continue
			}
			wants := path.Join(units, entry.Name())
			enabled, err := fs.ReadDir(fsys, wants)
			if err != nil {
				return fmt.Errorf("read %s (%w), so an enabled DCGM hostengine unit could be missed; run as root with CAP_SYS_PTRACE or set HV_DCGM_ADDRESS", wants, err)
			}
			for _, unit := range enabled {
				if slices.Contains(hostengineUnits, unit.Name()) {
					return fmt.Errorf("%s is enabled, so this node expects its own hostengine; start it or set HV_DCGM_ADDRESS", unit.Name())
				}
			}
		}
	}
	return nil
}
