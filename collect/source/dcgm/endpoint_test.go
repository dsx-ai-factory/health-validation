// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package dcgm

import (
	"slices"
	"testing"
)

func TestParseEndpoints(t *testing.T) {
	tests := []struct {
		name    string
		spec    string
		want    []Endpoint
		wantErr bool
	}{
		{name: "empty", spec: " "},
		{name: "single", spec: "nvidia-dcgm:5555", want: []Endpoint{{Address: "nvidia-dcgm:5555"}}},
		{name: "ordered with socket", spec: "nvidia-dcgm:5555, unix:/run/dcgm.sock ,nvidia-dcgm-dra:5555", want: []Endpoint{
			{Address: "nvidia-dcgm:5555"}, {Address: "/run/dcgm.sock", IsSocket: true}, {Address: "nvidia-dcgm-dra:5555"},
		}},
		{name: "unix url forms", spec: "unix:///run/dcgm.sock,unix://rel/dcgm.sock", want: []Endpoint{
			{Address: "/run/dcgm.sock", IsSocket: true}, {Address: "rel/dcgm.sock", IsSocket: true},
		}},
		{name: "empty unix url", spec: "unix://", wantErr: true},
		{name: "empty entry", spec: "a,,b", wantErr: true},
		{name: "empty socket path", spec: "unix:", wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := ParseEndpoints(test.spec)
			if (err != nil) != test.wantErr {
				t.Fatalf("ParseEndpoints(%q) error = %v, wantErr %v", test.spec, err, test.wantErr)
			}
			if !slices.Equal(got, test.want) {
				t.Fatalf("ParseEndpoints(%q) = %v, want %v", test.spec, got, test.want)
			}
		})
	}
}

func TestEndpointString(t *testing.T) {
	if got := (Endpoint{Address: "h:1"}).String(); got != "h:1" {
		t.Fatalf("String() = %q", got)
	}
	if got := (Endpoint{Address: "/s", IsSocket: true}).String(); got != "unix:/s" {
		t.Fatalf("String() = %q", got)
	}
}
