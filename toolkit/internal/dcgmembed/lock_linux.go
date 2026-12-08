//go:build linux

// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package dcgmembed

import (
	"errors"
	"fmt"
	"net"
	"syscall"
)

// lockName is an abstract unix socket: the kernel frees it when the holder
// exits, so a crashed run cannot leave a stale lock, and it needs no writable
// path.
const lockName = "@health-validation-dcgm-embedded"

// Lock claims the node-wide right to run embedded DCGM, so two one-shot runs
// cannot each start an engine. It fails at once when another process holds it.
func Lock() (release func() error, err error) {
	return lockNamed(lockName)
}

func lockNamed(name string) (release func() error, err error) {
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: name, Net: "unix"})
	if errors.Is(err, syscall.EADDRINUSE) {
		return nil, errors.New("another health-validation run holds embedded DCGM")
	}
	if err != nil {
		return nil, fmt.Errorf("take the embedded DCGM lock: %w", err)
	}
	return listener.Close, nil
}
