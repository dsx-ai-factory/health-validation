// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package dcgm

import (
	"fmt"
	"strings"
)

const (
	unixPrefix    = "unix:"
	unixURLPrefix = "unix://"
)

// Endpoint is one DCGM hostengine address.
type Endpoint struct {
	// Address is a host or host:port, or a Unix domain socket path when IsSocket is set.
	Address  string
	IsSocket bool
}

// ParseEndpoints parses a comma-separated, ordered list of hostengine
// addresses. Each entry is a host or host:port, or "unix:<path>" for a Unix
// domain socket; "unix://<path>" is accepted too. An empty spec returns no
// endpoints.
func ParseEndpoints(spec string) ([]Endpoint, error) {
	if strings.TrimSpace(spec) == "" {
		return nil, nil
	}
	parts := strings.Split(spec, ",")
	endpoints := make([]Endpoint, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		endpoint := Endpoint{Address: part}
		if path, ok := strings.CutPrefix(part, unixURLPrefix); ok {
			endpoint = Endpoint{Address: path, IsSocket: true}
		} else if path, ok := strings.CutPrefix(part, unixPrefix); ok {
			endpoint = Endpoint{Address: path, IsSocket: true}
		}
		if endpoint.Address == "" {
			return nil, fmt.Errorf("invalid DCGM address list %q: empty address", spec)
		}
		endpoints = append(endpoints, endpoint)
	}
	return endpoints, nil
}

func (endpoint Endpoint) String() string {
	if endpoint.IsSocket {
		return unixPrefix + endpoint.Address
	}
	return endpoint.Address
}
