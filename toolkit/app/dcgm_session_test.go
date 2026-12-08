// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/dsx-ai-factory/health-validation/catalog/health"
	"github.com/dsx-ai-factory/health-validation/collect"
	"github.com/dsx-ai-factory/health-validation/collect/observation"
	dcgmsource "github.com/dsx-ai-factory/health-validation/collect/source/dcgm"
)

// fakeDCGM is one DCGM source whose probe returns failure.
type fakeDCGM struct {
	failure  *observation.CollectionError
	onProbe  func()
	closeErr error
	name     string
	probes   int
	closes   int
}

func (f *fakeDCGM) opened() dcgmOpened {
	return dcgmOpened{
		sensor: dcgmSensorFunc(func(context.Context, ...collect.OpOption) (*observation.ObservationBatch, error) {
			return &observation.ObservationBatch{CollectionId: f.name}, nil
		}),
		close:  func() error { f.closes++; return f.closeErr },
		closed: func() bool { return false },
		probe: func(context.Context, *collect.Cycle) *observation.CollectionError {
			f.probes++
			if f.onProbe != nil {
				f.onProbe()
			}
			return f.failure
		},
	}
}

var noHostengine = &observation.CollectionError{
	Category:    observation.CollectionErrorCategoryUnavailable,
	SourceError: connectionNotValid,
	Detail:      "error connecting to nv-hostengine: Host engine connection invalid/disconnected",
}

// choiceCalls records what chooseDCGMSession asked of the node.
type choiceCalls struct {
	otherEngineErrs []error
	otherEngines    int
	locks           int
	releases        int
	embeddedOpens   int
}

func newChoice(standalone, embedded *fakeDCGM) (dcgmChoice, *choiceCalls) {
	calls := &choiceCalls{}
	return dcgmChoice{
		openStandalone: func() (dcgmOpened, error) { return standalone.opened(), nil },
		openEmbedded: func() (dcgmOpened, error) {
			calls.embeddedOpens++
			return embedded.opened(), nil
		},
		checkOtherEngines: func() error {
			calls.otherEngines++
			if len(calls.otherEngineErrs) >= calls.otherEngines {
				return calls.otherEngineErrs[calls.otherEngines-1]
			}
			return nil
		},
		hostengineEnabled: func() error { return nil },
		lock: func() (func() error, error) {
			calls.locks++
			return func() error { calls.releases++; return nil }, nil
		},
		started:       new(atomic.Bool),
		allowEmbedded: true,
	}, calls
}

func TestDCGMSessionUsesAnsweringHostengine(t *testing.T) {
	standalone, embedded := &fakeDCGM{name: "standalone"}, &fakeDCGM{name: "embedded"}
	choice, calls := newChoice(standalone, embedded)

	session, err := chooseDCGMSession(context.Background(), nil, choice)
	if err != nil || session.mode != dcgmModeStandalone || session.refusal != "" {
		t.Fatalf("session = %+v, %v; want standalone without refusal", session, err)
	}
	if standalone.probes != 1 || calls.otherEngines != 0 || calls.embeddedOpens != 0 {
		t.Fatalf("probes=%d engine checks=%d embedded opens=%d; want 1, 0, 0", standalone.probes, calls.otherEngines, calls.embeddedOpens)
	}
}

func TestDCGMSessionStartsEmbeddedWhenNoHostengineAnswers(t *testing.T) {
	standalone, embedded := &fakeDCGM{name: "standalone", failure: noHostengine}, &fakeDCGM{name: "embedded"}
	choice, calls := newChoice(standalone, embedded)

	session, err := chooseDCGMSession(context.Background(), nil, choice)
	if err != nil || session.mode != dcgmModeEmbedded {
		t.Fatalf("session = %+v, %v; want embedded", session, err)
	}
	batch, err := session.sensor.Measure(context.Background())
	if err != nil || batch.GetCollectionId() != "embedded" {
		t.Fatalf("Measure() = %v, %v; want the embedded sensor", batch, err)
	}
	// The engine check runs again after the start, for a hostengine that came
	// up at the same time.
	if embedded.probes != 1 || standalone.closes != 1 || calls.otherEngines != 2 || calls.locks != 1 || calls.releases != 0 {
		t.Fatalf("embedded probes=%d standalone closes=%d engine checks=%d locks=%d releases=%d; want 1, 1, 2, 1, 0",
			embedded.probes, standalone.closes, calls.otherEngines, calls.locks, calls.releases)
	}
	if err := session.close(); err != nil {
		t.Fatal(err)
	}
	if embedded.closes != 1 || calls.releases != 1 {
		t.Fatalf("embedded closes=%d releases=%d after close; want 1, 1", embedded.closes, calls.releases)
	}
	// DCGM keeps embedded mode for the process, so every later session, in any
	// App, skips the hostengine.
	if !choice.started.Load() {
		t.Fatal("process not marked as running embedded DCGM")
	}
	standalone.probes = 0
	if again, err := chooseDCGMSession(context.Background(), nil, choice); err != nil || again.mode != dcgmModeEmbedded || standalone.probes != 0 {
		t.Fatalf("second session = %+v, %v, standalone probes=%d; want embedded without a hostengine probe", again, err, standalone.probes)
	}
}

const (
	notStartedPrefix = "embedded DCGM not started: "
	stoppedPrefix    = "embedded DCGM started, then stopped: "
)

func TestDCGMSessionKeepsStandaloneWhenEmbeddedIsRefused(t *testing.T) {
	engineErr := errors.New("dcgm-exporter is running (pid 13) and may run its own DCGM engine")
	for _, test := range []struct {
		change      func(*dcgmChoice, *choiceCalls, *fakeDCGM)
		name        string
		wantPrefix  string
		wantReason  string
		wantOpened  bool
		wantStarted bool
	}{
		{name: "debug log on stdout", change: func(c *dcgmChoice, _ *choiceCalls, _ *fakeDCGM) { c.debugToStdout = true }, wantPrefix: notStartedPrefix, wantReason: "__DCGM_DBG_FILE"},
		{name: "hostengine service enabled", change: func(c *dcgmChoice, _ *choiceCalls, _ *fakeDCGM) {
			c.hostengineEnabled = func() error { return errors.New("nvidia-dcgm.service is enabled") }
		}, wantPrefix: notStartedPrefix, wantReason: "nvidia-dcgm.service is enabled"},
		{name: "another engine running", change: func(_ *dcgmChoice, calls *choiceCalls, _ *fakeDCGM) {
			calls.otherEngineErrs = []error{engineErr}
		}, wantPrefix: notStartedPrefix, wantReason: "dcgm-exporter is running"},
		{name: "another run holds embedded DCGM", change: func(c *dcgmChoice, _ *choiceCalls, _ *fakeDCGM) {
			c.lock = func() (func() error, error) {
				return nil, errors.New("another health-validation run holds embedded DCGM")
			}
		}, wantPrefix: notStartedPrefix, wantReason: "holds embedded DCGM"},
		{name: "embedded start fails", change: func(_ *dcgmChoice, _ *choiceCalls, embedded *fakeDCGM) {
			embedded.failure = &observation.CollectionError{SourceError: "DCGM_ST_INIT_ERROR", Detail: "error starting nv-hostengine: DCGM initialization error"}
		}, wantPrefix: "embedded DCGM failed to start: ", wantReason: "DCGM initialization error (DCGM_ST_INIT_ERROR)", wantOpened: true},
		{name: "process already in standalone mode", change: func(_ *dcgmChoice, _ *choiceCalls, embedded *fakeDCGM) {
			embedded.failure = &observation.CollectionError{Category: observation.CollectionErrorCategoryNotConfigured, Detail: "this process set DCGM to standalone mode with its first DCGM source"}
		}, wantPrefix: "embedded DCGM failed to start: ", wantReason: "set DCGM to standalone mode", wantOpened: true},
		{name: "GPU listing fails after the start", change: func(_ *dcgmChoice, _ *choiceCalls, embedded *fakeDCGM) {
			embedded.failure = &observation.CollectionError{SourceError: "DCGM_ST_NVML_ERROR", Detail: "error getting entity count: NVML error"}
		}, wantPrefix: stoppedPrefix, wantReason: "NVML error (DCGM_ST_NVML_ERROR)", wantOpened: true, wantStarted: true},
		{name: "hostengine appeared during the start", change: func(_ *dcgmChoice, calls *choiceCalls, _ *fakeDCGM) {
			calls.otherEngineErrs = []error{nil, errors.New("nv-hostengine is running (pid 40)")}
		}, wantPrefix: stoppedPrefix, wantReason: "nv-hostengine is running", wantOpened: true, wantStarted: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			standalone, embedded := &fakeDCGM{name: "standalone", failure: noHostengine}, &fakeDCGM{name: "embedded"}
			choice, calls := newChoice(standalone, embedded)
			test.change(&choice, calls, embedded)

			session, err := chooseDCGMSession(context.Background(), nil, choice)
			if err != nil || session.mode != dcgmModeStandalone || !strings.HasPrefix(session.refusal, test.wantPrefix) || !strings.Contains(session.refusal, test.wantReason) {
				t.Fatalf("session = %+v, %v; want standalone with refusal %q...%q", session, err, test.wantPrefix, test.wantReason)
			}
			if standalone.closes != 0 {
				t.Fatal("closed the standalone source the run keeps")
			}
			if test.wantOpened && embedded.closes != 1 {
				t.Fatalf("embedded closes=%d, want 1 for a refused start", embedded.closes)
			}
			if calls.locks != calls.releases {
				t.Fatalf("locks=%d releases=%d; a refused start must release the lock", calls.locks, calls.releases)
			}
			// An engine that initialized fixes the process mode even when it is
			// then stopped; one whose start failed does not.
			if choice.started.Load() != test.wantStarted {
				t.Fatalf("process marked embedded = %t, want %t", choice.started.Load(), test.wantStarted)
			}
		})
	}
}

func TestDCGMSessionDoesNotFallBack(t *testing.T) {
	for _, test := range []struct {
		failure    *observation.CollectionError
		change     func(*dcgmChoice)
		name       string
		wantProbes int
	}{
		{name: "fallback not allowed", failure: noHostengine, change: func(c *dcgmChoice) { c.allowEmbedded = false }},
		{name: "address configured", failure: noHostengine, change: func(c *dcgmChoice) { c.addressSet = true }},
		{name: "timeout", failure: &observation.CollectionError{Category: observation.CollectionErrorCategoryTimeout}, wantProbes: 1},
		{name: "native call in use", failure: &observation.CollectionError{Category: observation.CollectionErrorCategoryUnavailable}, wantProbes: 1},
		{name: "version mismatch", failure: &observation.CollectionError{Detail: "error getting entity count: API version mismatch"}, wantProbes: 1},
		{name: "init error", failure: &observation.CollectionError{SourceError: "DCGM_ST_INIT_ERROR"}, wantProbes: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			standalone, embedded := &fakeDCGM{name: "standalone", failure: test.failure}, &fakeDCGM{name: "embedded"}
			choice, calls := newChoice(standalone, embedded)
			if test.change != nil {
				test.change(&choice)
			}

			session, err := chooseDCGMSession(context.Background(), nil, choice)
			if err != nil || session.mode != dcgmModeStandalone || session.refusal != "" {
				t.Fatalf("session = %+v, %v; want plain standalone", session, err)
			}
			if standalone.probes != test.wantProbes || calls.otherEngines != 0 || calls.embeddedOpens != 0 {
				t.Fatalf("probes=%d engine checks=%d embedded opens=%d; want %d, 0, 0",
					standalone.probes, calls.otherEngines, calls.embeddedOpens, test.wantProbes)
			}
		})
	}
}

func TestDCGMSessionDoesNotStartEmbeddedAfterDeadline(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	standalone := &fakeDCGM{name: "standalone", failure: noHostengine, onProbe: cancel}
	choice, calls := newChoice(standalone, &fakeDCGM{name: "embedded"})

	session, err := chooseDCGMSession(ctx, nil, choice)
	if err != nil || session.mode != dcgmModeStandalone || calls.embeddedOpens != 0 || calls.otherEngines != 0 {
		t.Fatalf("session = %+v, %v, embedded opens=%d; want standalone and no embedded start", session, err, calls.embeddedOpens)
	}
}

func TestDCGMSessionStaysEmbeddedOnceUsed(t *testing.T) {
	standalone, embedded := &fakeDCGM{name: "standalone"}, &fakeDCGM{name: "embedded"}
	choice, _ := newChoice(standalone, embedded)
	choice.started.Store(true)
	opens := 0
	choice.openStandalone = func() (dcgmOpened, error) { opens++; return standalone.opened(), nil }

	session, err := chooseDCGMSession(context.Background(), nil, choice)
	if err != nil || session.mode != dcgmModeEmbedded || opens != 0 {
		t.Fatalf("session = %+v, %v, standalone opens=%d; want embedded without a standalone attempt", session, err, opens)
	}

	choice.lock = func() (func() error, error) {
		return nil, errors.New("another health-validation run holds embedded DCGM")
	}
	if _, err := chooseDCGMSession(context.Background(), nil, choice); err == nil || !strings.Contains(err.Error(), "holds embedded DCGM") {
		t.Fatalf("refused sticky start error = %v, want the refusal", err)
	}
}

func TestDCGMSessionAfterEmbeddedHonorsStandaloneSettings(t *testing.T) {
	for name, change := range map[string]func(*dcgmChoice){
		"fallback off":       func(c *dcgmChoice) { c.allowEmbedded = false },
		"address configured": func(c *dcgmChoice) { c.addressSet = true },
	} {
		t.Run(name, func(t *testing.T) {
			choice, calls := newChoice(&fakeDCGM{name: "standalone"}, &fakeDCGM{name: "embedded"})
			choice.started.Store(true)
			change(&choice)
			if _, err := chooseDCGMSession(context.Background(), nil, choice); err == nil || !strings.Contains(err.Error(), "already started embedded DCGM") {
				t.Fatalf("error = %v, want the process-mode refusal", err)
			}
			if calls.embeddedOpens != 0 {
				t.Fatalf("embedded opens=%d, want 0", calls.embeddedOpens)
			}
		})
	}
}

func TestDCGMSessionKeepsEmbeddedEngineItCannotStop(t *testing.T) {
	standalone := &fakeDCGM{name: "standalone", failure: noHostengine}
	embedded := &fakeDCGM{
		name:     "embedded",
		failure:  &observation.CollectionError{Category: observation.CollectionErrorCategoryTimeout, Detail: "native call timed out"},
		closeErr: dcgmsource.ErrInUse,
	}
	choice, calls := newChoice(standalone, embedded)

	session, err := chooseDCGMSession(context.Background(), nil, choice)
	want := "embedded DCGM is still in its first native call: native call timed out"
	if err != nil || session.mode != dcgmModeEmbedded || session.refusal != want {
		t.Fatalf("session = %+v, %v; want the busy embedded engine with refusal %q", session, err, want)
	}
	if calls.releases != 0 || !choice.started.Load() {
		t.Fatalf("releases=%d started=%t; a busy engine keeps the lock and fixes the process mode", calls.releases, choice.started.Load())
	}
	embedded.closeErr = nil
	if err := session.close(); err != nil || calls.releases != 1 {
		t.Fatalf("close = %v, releases=%d; want the engine stopped and the lock released", err, calls.releases)
	}
}

// embeddedRecordingHost records how a command scopes embedded DCGM and reports
// mode as its DCGM session.
type embeddedRecordingHost struct {
	hostBackend
	calls *[]string
	mode  string
}

func (h embeddedRecordingHost) dcgmSessionInfo() (mode, refusal string) { return h.mode, "" }

func (h embeddedRecordingHost) setDCGMEmbedded(allowed bool) {
	*h.calls = append(*h.calls, fmt.Sprintf("allow %t", allowed))
}

func (h embeddedRecordingHost) releaseEmbeddedDCGM() error {
	*h.calls = append(*h.calls, "release")
	return nil
}

func TestOneShotCommandsScopeEmbeddedDCGM(t *testing.T) {
	standalone := writeConfig(t, "dcgm_mode: standalone\n")
	for _, test := range []struct {
		name string
		args []string
		want []string
	}{
		{name: "run", args: []string{"run", "--node-id", testNodeID}, want: []string{"allow true", "release"}},
		{name: "run standalone", args: []string{"run", "--node-id", testNodeID, "--config", standalone}, want: []string{"allow false", "release"}},
		{name: "collect", args: []string{"collect", "--node-id", testNodeID}, want: []string{"allow true", "release"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls []string
			a := New().WithProgramName("test")
			a.host = embeddedRecordingHost{hostBackend: fakeHost{b: spyBackend{called: new(bool)}}, calls: &calls}
			withCleanLinkFlap(a)
			withCleanXid(withCPU(a, healthyCPU()))
			healthyInfiniBand(a)
			var stdout, stderr bytes.Buffer
			if code := a.Run(test.args, &stdout, &stderr); code == exitError {
				t.Fatalf("exit = %d; stderr = %q", code, stderr.String())
			}
			if !slices.Equal(calls, test.want) {
				t.Errorf("host calls = %v, want %v", calls, test.want)
			}
		})
	}
}

func TestRunVerdictSaysItRanEmbeddedDCGM(t *testing.T) {
	var calls []string
	a := New().WithProgramName("test")
	a.host = embeddedRecordingHost{hostBackend: fakeHost{b: spyBackend{called: new(bool)}}, calls: &calls, mode: dcgmModeEmbedded}
	withCleanLinkFlap(a)
	withCleanXid(withCPU(a, healthyCPU()))
	healthyInfiniBand(a)
	var stdout, stderr bytes.Buffer
	if code := a.Run([]string{"run", "--node-id", testNodeID}, &stdout, &stderr); code == exitError {
		t.Fatalf("exit = %d; stderr = %q", code, stderr.String())
	}
	var verdict health.NodeVerdict
	if err := json.Unmarshal(stdout.Bytes(), &verdict); err != nil {
		t.Fatal(err)
	}
	tagged := map[string]bool{}
	for _, result := range verdict.CheckResults {
		if slices.ContainsFunc(result.Messages, func(m string) bool { return strings.Contains(m, "embedded DCGM") }) {
			tagged[result.CheckID] = true
		}
	}
	if !tagged["gpu_power_limit"] || tagged["cpu_count"] {
		t.Errorf("checks tagged as embedded DCGM = %v, want gpu_power_limit and not cpu_count", tagged)
	}
}

// serve keeps one DCGM source for the life of the process, so embedded DCGM
// would run indefinitely; the config cannot turn it on.
func TestServeNeverEmbedsDCGM(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var calls []string
	a := cadenceRunApp()
	a.host = embeddedRecordingHost{hostBackend: a.host, calls: &calls}
	var stderr bytes.Buffer
	args := []string{"--address", "127.0.0.1:0", "--node-id", testNodeID, "--config", writeConfig(t, "dcgm_mode: auto\n")}
	if code := a.serve(ctx, args, &stderr); code != exitOK {
		t.Fatalf("serve exit = %d: %s", code, stderr.String())
	}
	if !slices.Equal(calls, []string{"allow false"}) {
		t.Errorf("host calls = %v, want [allow false]", calls)
	}
}
