// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build linux && !android

package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/dsx-ai-factory/health-validation/collect"
	"github.com/dsx-ai-factory/health-validation/collect/observation"
	dcgmsensor "github.com/dsx-ai-factory/health-validation/collect/sensors/dcgm"
	nvmlsensor "github.com/dsx-ai-factory/health-validation/collect/sensors/nvml"
	"github.com/dsx-ai-factory/health-validation/collect/signals/dcgmhealth"
	dcgmsource "github.com/dsx-ai-factory/health-validation/collect/source/dcgm"
	nvmlsource "github.com/dsx-ai-factory/health-validation/collect/source/nvml"
	"github.com/dsx-ai-factory/health-validation/toolkit/internal/dcgmembed"
	"github.com/dsx-ai-factory/health-validation/toolkit/internal/gpuinventory"
)

// nvmlHost is the production hostBackend: the collect GPU sensors and the
// collect NVML GPU inventory that architecture discovery and the node GPU
// count share. The inventory and the NVML sensor share one collect NVML
// instance, opened on first use under the cycle's timeout, so a wedged driver
// or a missing libnvidia-ml fails collection instead of hanging before any
// verdict.
//
// The GPU domain reads DCGM through a hostengine already running on the node,
// including its passive-health report when a dcgm_health_* check is enabled,
// and NVML only for compute processes. The NVLink domain reads fabric
// registration from DCGM, and links, P2P, and fabric health from NVML. Neither
// falls back to the other. When allowEmbedded is set and no hostengine answers,
// DCGM may run inside this process instead (see chooseDCGMSession); otherwise
// an unreachable hostengine fails the DCGM-backed checks.
type nvmlHost struct {
	// inst is the collect NVML instance, once opened; processes reads through it.
	inst           nvmlsource.Instance
	nvmlSensor     collect.Sensor
	nvmlSensorInst nvmlsource.Instance
	inventory      *gpuinventory.Inventory
	dcgm           *recoveringDCGMSensor
	healthWatch    *dcgmsource.HealthWatchOptions
	gpu            []collect.Sensor
	mu             sync.Mutex
	allowEmbedded  bool
}

// envDCGMAddress holds an ordered, comma-separated list of DCGM hostengine
// addresses (host:port or unix:<path>); unset means localhost.
const envDCGMAddress = "HV_DCGM_ADDRESS"

func dcgmStandaloneOptions() (dcgmsource.StandaloneOptions, error) {
	endpoints, err := dcgmsource.ParseEndpoints(os.Getenv(envDCGMAddress))
	if err != nil {
		return dcgmsource.StandaloneOptions{}, fmt.Errorf("%s: %w", envDCGMAddress, err)
	}
	// Live reads preserve the one-shot CLI's driver sampling behavior.
	return dcgmsource.StandaloneOptions{LiveMetrics: true, Endpoints: endpoints}, nil
}

func newHostBackend() hostBackend {
	h := &nvmlHost{}
	h.dcgm = &recoveringDCGMSensor{
		signals: slices.Concat(dcgmMetricSignals, dcgmhealth.All()),
		open: func(ctx context.Context, cycle *collect.Cycle) (dcgmSession, error) {
			h.mu.Lock()
			watch, allowEmbedded := h.healthWatch, h.allowEmbedded
			h.mu.Unlock()
			root := os.DirFS("/")
			return chooseDCGMSession(ctx, cycle, dcgmChoice{
				openStandalone: func() (dcgmOpened, error) {
					options, err := dcgmStandaloneOptions()
					if err != nil {
						return dcgmOpened{}, err
					}
					options.HealthWatch = watch
					return openDCGM(dcgmsource.NewStandaloneSource(options))
				},
				openEmbedded: func() (dcgmOpened, error) {
					return openDCGM(dcgmsource.NewEmbeddedSource(dcgmsource.EmbeddedOptions{HealthWatch: watch}))
				},
				checkOtherEngines: func() error { return dcgmembed.CheckOtherEngines(root) },
				hostengineEnabled: func() error { return dcgmembed.HostengineEnabled(root) },
				lock:              dcgmembed.Lock,
				started:           &embeddedDCGMStarted,
				allowEmbedded:     allowEmbedded,
				addressSet:        strings.TrimSpace(os.Getenv(envDCGMAddress)) != "",
				debugToStdout:     os.Getenv("__DCGM_DBG_FILE") == "-",
			})
		},
	}
	h.gpu = []collect.Sensor{h.dcgm, nvmlGPUSensor{host: h}}
	h.inventory = gpuinventory.New(gpuinventory.OpenNVML(h.instance))
	return h
}

// openDCGM pairs a DCGM source with the sensor that reads it. Embedded DCGM has
// no LiveMetrics option; it is the only watcher of its fields, so its cached
// samples are as fresh as the live reads standalone needs.
func openDCGM(source *dcgmsource.Source) (dcgmOpened, error) {
	sensor, err := dcgmsensor.NewWithHealth(source, dcgmhealth.GPUSystems, dcgmMetricSignals.IDs()...)
	if err != nil {
		return dcgmOpened{}, err
	}
	return dcgmOpened{
		sensor: sensor,
		close:  source.Close,
		closed: source.Closed,
		probe: func(ctx context.Context, cycle *collect.Cycle) *observation.CollectionError {
			_, failure := source.GPUIdentities(ctx, cycle)
			return failure
		},
	}, nil
}

// instance opens the shared collect NVML instance once. The open runs outside
// mu, so one wedged under a timeout cannot block close.
func (h *nvmlHost) instance() (nvmlsource.Instance, error) {
	h.mu.Lock()
	inst := h.inst
	h.mu.Unlock()
	if inst != nil && inst.NVMLExists() {
		return inst, nil
	}
	inst, err := nvmlsource.New()
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.inst != nil && h.inst.NVMLExists() {
		_ = inst.Shutdown()
		return h.inst, nil
	}
	h.inst = inst
	return inst, nil
}

// sharedNVMLSensor returns the collect NVML sensor over the shared instance.
func (h *nvmlHost) sharedNVMLSensor() (collect.Sensor, error) {
	inst, err := h.instance()
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.nvmlSensor == nil || h.nvmlSensorInst != inst {
		h.nvmlSensor = nvmlsensor.NewWithOptions(inst, nvmlsensor.WithProcessCmdlineDiagnostics(true))
		h.nvmlSensorInst = inst
	}
	return h.nvmlSensor, nil
}

func (h *nvmlHost) gpuSensors() []collect.Sensor { return h.gpu }

var _ embeddedDCGMHost = (*nvmlHost)(nil)

func (h *nvmlHost) setDCGMEmbedded(allowed bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.allowEmbedded = allowed
}

// releaseEmbeddedDCGM stops embedded DCGM after a one-shot command. A native
// call that outlived its timeout keeps the engine until the next collection
// closes it.
func (h *nvmlHost) releaseEmbeddedDCGM() error {
	if err := h.dcgm.closeAfterCommand(); err != nil && !errors.Is(err, dcgmsource.ErrInUse) {
		return err
	}
	return nil
}

func (h *nvmlHost) dcgmSessionInfo() (mode, refusal string) { return h.dcgm.sessionInfo() }

func (h *nvmlHost) setDCGMHealthWatch(watch *dcgmsource.HealthWatchOptions) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.healthWatch = watch
}

func (h *nvmlHost) gpuInventory() *gpuinventory.Inventory {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.inventory
}

// releaseCycle lets reset tooling use idle GPUs without stopping the agent.
func (h *nvmlHost) releaseCycle() error {
	h.mu.Lock()
	inst := h.inst
	h.mu.Unlock()
	if inst == nil {
		return nil
	}
	// Shutdown can enter native code; keep mu available to process shutdown.
	if err := inst.Shutdown(); err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.inst == inst {
		h.inst, h.nvmlSensor, h.nvmlSensorInst = nil, nil, nil
		h.inventory = gpuinventory.New(gpuinventory.OpenNVML(h.instance))
	}
	return nil
}

// close leaves the collect NVML instance and the DCGM client open while a
// timed-out native call still holds them; the process exits shortly after.
func (h *nvmlHost) close() error {
	var err error
	if h.dcgm != nil {
		if closeErr := h.dcgm.Close(); closeErr != nil && !errors.Is(closeErr, dcgmsource.ErrInUse) {
			err = errors.Join(err, closeErr)
		}
	}
	h.mu.Lock()
	inst := h.inst
	h.mu.Unlock()
	if inst != nil {
		if shutdownErr := inst.Shutdown(); shutdownErr != nil && !errors.Is(shutdownErr, nvmlsource.ErrInUse) {
			err = errors.Join(err, shutdownErr)
		}
	}
	return err
}

// nvmlGPUSignals is every signal collect's NVML sensor reads except those the
// stock CLI takes from DCGM. A caller adapter can request any of them and the
// shared NVML instance supplies it, under its native-call gate, without the
// caller registering a sensor. The stock CLI requests processGPUSignals and
// nvmlNVLinkSignals.
var nvmlGPUSignals = slices.DeleteFunc(
	nvmlsensor.NewWithOptions(nil, nvmlsensor.WithProcessCmdlineDiagnostics(true)).Signals(),
	func(s collect.Signal) bool {
		return slices.Contains(slices.Concat(dcgmGPUSignals, dcgmNVLinkSignals).IDs(), s.ID())
	},
)

// dcgmMetricSignals is every metric collect's DCGM sensor reads except those
// nvmlGPUSignals supplies, so each signal keeps one built-in source. A caller
// adapter can request any of them without registering a sensor; DCGM watches a
// signal's measurement family only when it is requested. The stock CLI requests
// dcgmGPUSignals and dcgmNVLinkSignals.
var dcgmMetricSignals = slices.DeleteFunc(dcgmsensor.MetricSignals(), func(s collect.Signal) bool {
	return slices.ContainsFunc(nvmlGPUSignals, func(n collect.Signal) bool { return n.ID() == s.ID() })
})

// nvmlGPUSensor is the shared collect NVML sensor, declaring nvmlGPUSignals so
// it does not overlap the DCGM sensor.
type nvmlGPUSensor struct{ host *nvmlHost }

func (nvmlGPUSensor) ID() string               { return nvmlsensor.ID }
func (nvmlGPUSensor) Signals() collect.Signals { return nvmlGPUSignals }

func (s nvmlGPUSensor) Measure(ctx context.Context, opts ...collect.OpOption) (*observation.ObservationBatch, error) {
	sensor, err := s.host.sharedNVMLSensor()
	if err != nil {
		return nil, err
	}
	return sensor.Measure(ctx, opts...)
}
