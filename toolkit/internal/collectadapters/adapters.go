// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package collectadapters

import (
	"fmt"
	"maps"
	"slices"

	"github.com/dsx-ai-factory/health-validation/catalog/cpu"
	"github.com/dsx-ai-factory/health-validation/catalog/gpu"
	"github.com/dsx-ai-factory/health-validation/catalog/health"
	"github.com/dsx-ai-factory/health-validation/catalog/node"
	"github.com/dsx-ai-factory/health-validation/catalog/nvlink"
	"github.com/dsx-ai-factory/health-validation/catalog/pcie"
	"github.com/dsx-ai-factory/health-validation/collect/observation"
	"github.com/dsx-ai-factory/health-validation/toolkit/observations"
)

// sourceLevelGPU identifies failures not attributable to one GPU.
const sourceLevelGPU = "gpu"

// domainAdapter assembles one catalog category from mapped signals.
type domainAdapter struct {
	errored func(error) []health.Measurement
	// complete, when set, adds a failed measurement for each type Build
	// must always produce but the observations did not build.
	complete func([]health.Measurement) []health.Measurement
	// feeds maps each collect signal ID to the catalog signals it fills;
	// several when one raw value is split into multiple catalog fields.
	feeds    map[string][]string
	category health.Category
}

// CPU builds the stock CLI's CPU domain.
func CPU() *domainAdapter {
	return newDomainAdapter(health.CPU, erroredCPU)
}

// Node builds the stock CLI's node domain. Its
// gpu_count comes from the shared GPU inventory (gpuinventory.GPUCount).
func Node() *domainAdapter {
	return newDomainAdapter(health.Node, erroredNode)
}

// GPU builds the stock CLI's GPU domain.
func GPU() *domainAdapter {
	return newDomainAdapter(health.GPU, erroredGPU)
}

// PCIe is the category's one built-in adapter. It builds the GPU link
// measurements and the rdma_topo measurement.
func PCIe() *domainAdapter {
	return newDomainAdapter(health.PCIe, erroredPCIe)
}

// NVLink builds the stock CLI's NVLink domain.
func NVLink() *domainAdapter {
	return newDomainAdapter(health.NVLink, erroredNVLink)
}

// newDomainAdapter requests every signal the converter maps onto category,
// so the adapter and the converter cannot disagree.
func newDomainAdapter(category health.Category, errored func(error) []health.Measurement) *domainAdapter {
	return &domainAdapter{
		category: category, errored: errored,
		feeds: observations.MappedFeeds(category),
	}
}

// Name is the catalog category, which app reserves for the built-in adapter.
func (a *domainAdapter) Name() string { return a.category.String() }

func (a *domainAdapter) Category() health.Category { return a.category }

func (a *domainAdapter) Signals() map[string][]string { return maps.Clone(a.feeds) }

// Build consumes observations already validated by the bridge.
func (a *domainAdapter) Build(obs []*observation.Observation) []health.Measurement {
	measurements := adaptCategory(a.category, a.feeds, obs)
	if a.complete != nil {
		measurements = a.complete(measurements)
	}
	if len(measurements) == 0 {
		return a.Errored(fmt.Errorf("no %s observations were collected", a.Name()))
	}
	return measurements
}

func (a *domainAdapter) Errored(err error) []health.Measurement { return a.errored(err) }

func erroredCPU(err error) []health.Measurement {
	return []health.Measurement{cpu.ErroredCPU(err)}
}

// adapterSource names a built-in adapter as the source of a whole-domain
// failure, distinct from a toolkit sensor failing the same domain.
func adapterSource(category health.Category) string { return "collect." + category.String() }

func erroredNode(err error) []health.Measurement {
	return []health.Measurement{node.ErroredNode(err, node.MeasurementSignals()...)}
}

func erroredGPU(err error) []health.Measurement {
	m := gpu.ErroredGPU(sourceLevelGPU, err, gpu.MeasurementSignals()...)
	m.SetEntityKey(health.SourceEntity(adapterSource(health.GPU)))
	return []health.Measurement{m}
}

// erroredPCIe fails every measurement type of the category, so a domain-wide
// failure fails each type's checks rather than leaving one without a
// measurement. The link failure stays distinct from a verified GPU.
func erroredPCIe(err error) []health.Measurement {
	m := pcie.ErroredPCIe(health.PCIe.String(), err)
	m.SetEntityKey(health.SourceEntity(adapterSource(health.PCIe)))
	return []health.Measurement{m, pcie.ErroredRDMATopo(err)}
}

func erroredNVLink(err error) []health.Measurement {
	// A whole-domain failure is named after its domain, as in v0.3.
	m := nvlink.ErroredNVLink(health.NVLink.String(), err, nvlink.MeasurementSignals()...)
	m.SetEntityKey(health.SourceEntity(adapterSource(health.NVLink)))
	return []health.Measurement{m}
}

// adaptCategory converts the observations of signals feeds maps, together, so
// a source-wide failure meets the GPUs other sources read, and keeps
// measurements of category. The converter keys each GPU by UUID, or by source
// and slot when a source could not read its UUID.
func adaptCategory(category health.Category, feeds map[string][]string, obs []*observation.Observation) []health.Measurement {
	obs = slices.DeleteFunc(slices.Clone(obs), func(o *observation.Observation) bool {
		_, ok := feeds[o.GetSignalId()]
		return !ok
	})
	return slices.DeleteFunc(observations.ToMeasurements(obs), func(m health.Measurement) bool { return m.Category() != category })
}
