//go:build linux && cgo

// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package dcgm

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	godcgm "github.com/NVIDIA/go-dcgm/pkg/dcgm"
	"github.com/dsx-ai-factory/health-validation/collect/observation"
	gpusignals "github.com/dsx-ai-factory/health-validation/collect/signals/gpu"
)

func TestNativeInitSelectsMode(t *testing.T) {
	tests := []struct {
		name     string
		wantArgs []string
		options  StandaloneOptions
		mode     sessionMode
	}{
		{
			name:     "standalone tcp",
			wantArgs: []string{"10.0.0.1:5555", "0"},
			options:  StandaloneOptions{Endpoints: []Endpoint{{Address: "10.0.0.1:5555"}}},
			mode:     standaloneMode,
		},
		{
			name:     "standalone socket",
			wantArgs: []string{"/run/nvidia-dcgm/socket", "1"},
			options:  StandaloneOptions{Endpoints: []Endpoint{{Address: "/run/nvidia-dcgm/socket", IsSocket: true}}},
			mode:     standaloneMode,
		},
		{
			name:    "embedded",
			options: StandaloneOptions{Endpoints: []Endpoint{{Address: "ignored", IsSocket: true}}},
			mode:    embeddedMode,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var calls, cleanups int
			var gotMode sessionMode
			var gotArgs []string
			library := &nativeLibrary{
				options: test.options,
				mode:    test.mode,
				dcgmInit: func(mode sessionMode, args ...string) (func() error, error) {
					calls++
					gotMode = mode
					gotArgs = args
					return func() error {
						cleanups++
						return nil
					}, nil
				},
			}

			cleanup, err := library.Init()
			if err != nil {
				t.Fatalf("Init() error = %v", err)
			}
			if calls != 1 || gotMode != test.mode || !slices.Equal(gotArgs, test.wantArgs) {
				t.Fatalf("dcgmInit calls = %d, mode = %v, args = %q; want 1, %v, %q",
					calls, gotMode, gotArgs, test.mode, test.wantArgs)
			}
			if err := cleanup(); err != nil {
				t.Fatalf("cleanup() error = %v", err)
			}
			if cleanups != 1 {
				t.Fatalf("cleanup calls = %d, want 1", cleanups)
			}
		})
	}
}

func TestNativeInitTriesEndpointsInOrder(t *testing.T) {
	var tried []string
	library := &nativeLibrary{
		mode:    standaloneMode,
		options: StandaloneOptions{Endpoints: []Endpoint{{Address: "a:1"}, {Address: "/b.sock", IsSocket: true}, {Address: "c:1"}}},
		dcgmInit: func(_ sessionMode, args ...string) (func() error, error) {
			tried = append(tried, args[0]+" "+args[1])
			if args[0] == "c:1" {
				return func() error { return nil }, nil
			}
			return nil, errors.New("connect failed")
		},
	}
	cleanup, err := library.Init()
	if err != nil || cleanup == nil {
		t.Fatalf("Init() = %v, %v; want success", cleanup != nil, err)
	}
	if want := []string{"a:1 0", "/b.sock 1", "c:1 0"}; !slices.Equal(tried, want) {
		t.Fatalf("tried %q, want %q", tried, want)
	}
}

func TestNativeInitFailsWhenNoEndpointAnswers(t *testing.T) {
	library := &nativeLibrary{
		mode:    standaloneMode,
		options: StandaloneOptions{Endpoints: []Endpoint{{Address: "a:1"}, {Address: "b:1"}}},
		dcgmInit: func(sessionMode, ...string) (func() error, error) {
			return nil, errors.New("connect failed")
		},
	}
	cleanup, err := library.Init()
	if cleanup != nil || err == nil {
		t.Fatalf("Init() = %v, %v; want failure", cleanup != nil, err)
	}
	for _, want := range []string{"a:1", "b:1"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("Init() error %q does not name %s", err, want)
		}
	}
}

func TestNativeInitReportsAnsweringEndpointFailure(t *testing.T) {
	lost := &dcgmError{sourceError: connectionNotValidStatus, detail: "unreachable"}
	mismatch := &dcgmError{sourceError: "DCGM_ST_VER_MISMATCH", detail: "version mismatch"}
	library := &nativeLibrary{
		mode:    standaloneMode,
		options: StandaloneOptions{Endpoints: []Endpoint{{Address: "a:1"}, {Address: "b:1"}}},
		dcgmInit: func(_ sessionMode, args ...string) (func() error, error) {
			if args[0] == "a:1" {
				return nil, lost
			}
			return nil, mismatch
		},
	}
	_, err := library.Init()
	var got *dcgmError
	if !errors.As(err, &got) || got.sourceError != mismatch.sourceError {
		t.Fatalf("Init() status = %+v, want the answering endpoint's %q", got, mismatch.sourceError)
	}
	for _, name := range []string{"a:1", "b:1", "unreachable", "version mismatch"} {
		if !strings.Contains(err.Error(), name) {
			t.Fatalf("Init() error %q does not contain %q", err, name)
		}
	}
}

func TestNewStandaloneSourceCopiesEndpoints(t *testing.T) {
	endpoints := []Endpoint{{Address: "a:1"}}
	source := NewStandaloneSource(StandaloneOptions{Endpoints: endpoints})
	endpoints[0].Address = "changed:1"
	if got := source.native.(*nativeLibrary).options.Endpoints[0].Address; got != "a:1" {
		t.Fatalf("source endpoint = %q, want the copy taken at construction", got)
	}
}

func TestNativeInitSingleEndpointErrorUnwrapped(t *testing.T) {
	library := &nativeLibrary{
		mode:    standaloneMode,
		options: StandaloneOptions{Endpoints: []Endpoint{{Address: "a:1"}}},
		dcgmInit: func(sessionMode, ...string) (func() error, error) {
			return nil, errors.New("connect failed")
		},
	}
	_, err := library.Init()
	var failure *dcgmError
	if !errors.As(err, &failure) || strings.Contains(err.Error(), "a:1") {
		t.Fatalf("Init() error = %v, want an unprefixed *dcgmError", err)
	}
}

func TestNativeInitWrapsInitError(t *testing.T) {
	library := &nativeLibrary{
		mode: embeddedMode,
		dcgmInit: func(sessionMode, ...string) (func() error, error) {
			return nil, errors.New("libdcgm.so.4 not found")
		},
	}

	cleanup, err := library.Init()
	if cleanup != nil {
		t.Fatal("Init() returned a cleanup function on failure")
	}
	var failure *dcgmError
	if !errors.As(err, &failure) {
		t.Fatalf("Init() error = %T %v, want *dcgmError", err, err)
	}
	if failure.category != observation.CollectionErrorCategoryOther || failure.detail != "libdcgm.so.4 not found" {
		t.Fatalf("Init() error = %v (%v), want OTHER libdcgm.so.4 not found", failure.detail, failure.category)
	}
}

// recordGoDCGMInit returns a fake with init's signature, which lets a test hold
// go-dcgm's unexported mode type without naming it.
func recordGoDCGMInit[M any](_ func(M, ...string) (func(), error), gotMode *any, gotArgs *[]string) func(M, ...string) (func(), error) {
	return func(mode M, args ...string) (func(), error) {
		*gotMode, *gotArgs = mode, args
		return func() {}, nil
	}
}

func TestInitDCGMPassesGoDCGMMode(t *testing.T) {
	var gotMode any
	var gotArgs []string
	fakeInit := recordGoDCGMInit(godcgm.Init, &gotMode, &gotArgs)
	initDCGM := newDCGMInitializer(fakeInit, func() error { return nil }, godcgm.Embedded, godcgm.Standalone)

	for _, test := range []struct {
		wantMode any
		args     []string
		mode     sessionMode
	}{
		{wantMode: godcgm.Embedded, mode: embeddedMode},
		{wantMode: godcgm.Standalone, args: []string{"10.0.0.1:5555", "0"}, mode: standaloneMode},
	} {
		if _, err := initDCGM(test.mode, test.args...); err != nil {
			t.Fatalf("initDCGM(%v) error = %v", test.mode, err)
		}
		if gotMode != test.wantMode || !slices.Equal(gotArgs, test.args) {
			t.Fatalf("initDCGM(%v) called go-dcgm Init(%v, %q), want Init(%v, %q)", test.mode, gotMode, gotArgs, test.wantMode, test.args)
		}
	}
}

func TestInitDCGMCleanupReportsShutdownError(t *testing.T) {
	var mode any
	var args []string
	fakeInit := recordGoDCGMInit(godcgm.Init, &mode, &args)
	shutdownError := &godcgm.Error{Code: godcgm.DCGM_ST_CONNECTION_NOT_VALID}
	shutdownCalls := 0
	shutdown := func() error {
		shutdownCalls++
		return shutdownError
	}
	initDCGM := newDCGMInitializer(fakeInit, shutdown, godcgm.Embedded, godcgm.Standalone)
	cleanup, err := initDCGM(standaloneMode, "localhost", "0")
	if err != nil {
		t.Fatalf("initDCGM() error = %v", err)
	}
	if shutdownCalls != 0 {
		t.Fatal("initialization released the client before cleanup")
	}
	err = cleanup()
	var original *godcgm.Error
	if shutdownCalls != 1 || !errors.Is(err, shutdownError) || !errors.As(err, &original) || original != shutdownError {
		t.Fatalf("cleanup lost shutdown failure: calls=%d error=%v", shutdownCalls, err)
	}
	failure := collectionError(err)
	if failure.SourceError != "DCGM_ST_CONNECTION_NOT_VALID" || failure.Category != observation.CollectionErrorCategoryUnavailable {
		t.Fatalf("cleanup lost native status: %v", &failure)
	}
}

func TestInitDCGMRejectsUnknownMode(t *testing.T) {
	var gotMode any
	var gotArgs []string
	fakeInit := recordGoDCGMInit(godcgm.Init, &gotMode, &gotArgs)
	initDCGM := newDCGMInitializer(fakeInit, func() error { return nil }, godcgm.Embedded, godcgm.Standalone)
	for _, mode := range []sessionMode{0, embeddedMode + 1} {
		cleanup, err := initDCGM(mode)
		if cleanup != nil {
			t.Fatalf("initDCGM(%d) returned a cleanup function", mode)
		}
		want := fmt.Sprintf("unknown DCGM session mode %d", mode)
		if err == nil || err.Error() != want {
			t.Fatalf("initDCGM(%d) error = %v, want %q", mode, err, want)
		}
	}
	if gotMode != nil {
		t.Fatalf("unsupported session mode initialized go-dcgm with mode %v", gotMode)
	}
}

func TestNewStandaloneSourceNativeOptions(t *testing.T) {
	healthDefaults := &HealthWatchOptions{UpdateInterval: 30 * time.Second, MaxKeepAge: 10 * time.Minute}
	tests := []struct {
		name string
		in   StandaloneOptions
		want StandaloneOptions
	}{
		{
			name: "defaults",
			want: StandaloneOptions{Endpoints: []Endpoint{{Address: "localhost"}}, HealthWatch: healthDefaults},
		},
		{
			name: "explicit",
			in:   StandaloneOptions{Address: "/run/x", GroupNamePrefix: "hv", IsSocket: true, LiveMetrics: true},
			want: StandaloneOptions{Endpoints: []Endpoint{{Address: "/run/x", IsSocket: true}}, GroupNamePrefix: "hv", LiveMetrics: true, HealthWatch: healthDefaults},
		},
		{
			name: "endpoints win over address",
			in:   StandaloneOptions{Address: "ignored", Endpoints: []Endpoint{{Address: "a:1"}, {Address: "b:1"}}},
			want: StandaloneOptions{Endpoints: []Endpoint{{Address: "a:1"}, {Address: "b:1"}}, HealthWatch: healthDefaults},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			source := NewStandaloneSource(test.in)
			if source.mode != standaloneMode {
				t.Fatalf("source mode = %v, want %v", source.mode, standaloneMode)
			}
			library, ok := source.native.(*nativeLibrary)
			if !ok {
				t.Fatalf("native = %T, want *nativeLibrary", source.native)
			}
			if !reflect.DeepEqual(library.options, test.want) || library.mode != standaloneMode {
				t.Fatalf("native options = %+v, mode %v; want %+v, %v", library.options, library.mode, test.want, standaloneMode)
			}
			if library.dcgmInit == nil {
				t.Fatal("native dcgmInit is nil")
			}
		})
	}
}

func TestNewEmbeddedSourceNativeOptions(t *testing.T) {
	library, ok := NewEmbeddedSource(EmbeddedOptions{GroupNamePrefix: "hv"}).native.(*nativeLibrary)
	if !ok {
		t.Fatal("embedded source native is not *nativeLibrary")
	}
	if want := (StandaloneOptions{GroupNamePrefix: "hv", HealthWatch: &HealthWatchOptions{UpdateInterval: 30 * time.Second, MaxKeepAge: 10 * time.Minute}}); !reflect.DeepEqual(library.options, want) || library.mode != embeddedMode {
		t.Fatalf("native options = %+v, mode %v; want %+v, %v", library.options, library.mode, want, embeddedMode)
	}
	if library.dcgmInit == nil {
		t.Fatal("native dcgmInit is nil")
	}
}

func TestNewStandaloneSourceReadsLiveMetrics(t *testing.T) {
	library, ok := NewStandaloneSource(StandaloneOptions{LiveMetrics: true}).native.(*nativeLibrary)
	if !ok {
		t.Fatal("standalone source native is not *nativeLibrary")
	}
	power := godcgm.FieldValue_v2{EntityGroupId: godcgm.FE_GPU, EntityID: 3, FieldID: godcgm.DCGM_FI_DEV_BOARD_POWER_WATTS, FieldType: godcgm.DCGM_FT_DOUBLE, TS: 2000}
	binary.LittleEndian.PutUint64(power.Value[:8], math.Float64bits(251.5))
	var liveReads int
	library.readFields = func([]uint, []godcgm.Short) ([]godcgm.FieldValue_v2, error) {
		liveReads++
		return []godcgm.FieldValue_v2{power}, nil
	}

	values, err := library.ReadGPUMetrics(3, []string{gpusignals.PowerDraw.ID()})
	if err != nil {
		t.Fatalf("ReadGPUMetrics() error = %v", err)
	}
	if liveReads != 1 || values[gpusignals.PowerDraw.ID()].Value.GetDoubleValue() != 251.5 {
		t.Fatalf("live reads = %d, power draw = %+v; want one live read of 251.5 W", liveReads, values[gpusignals.PowerDraw.ID()])
	}
}
