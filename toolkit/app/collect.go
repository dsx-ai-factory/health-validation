// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"fmt"
	"io/fs"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/dsx-ai-factory/health-validation/catalog/health"
	"github.com/dsx-ai-factory/health-validation/collect"
	"github.com/dsx-ai-factory/health-validation/collect/observation"
	cpusensor "github.com/dsx-ai-factory/health-validation/collect/sensors/cpu"
	ibsensor "github.com/dsx-ai-factory/health-validation/collect/sensors/infiniband"
	linkflapsensor "github.com/dsx-ai-factory/health-validation/collect/sensors/linkflap"
	pcisensor "github.com/dsx-ai-factory/health-validation/collect/sensors/pci"
	rdmatoposensor "github.com/dsx-ai-factory/health-validation/collect/sensors/rdmatopo"
	xidsensor "github.com/dsx-ai-factory/health-validation/collect/sensors/xid"
	gpusignals "github.com/dsx-ai-factory/health-validation/collect/signals/gpu"
	ibsignals "github.com/dsx-ai-factory/health-validation/collect/signals/infiniband"
	rdmatoposignals "github.com/dsx-ai-factory/health-validation/collect/signals/rdmatopo"
	xidsignals "github.com/dsx-ai-factory/health-validation/collect/signals/xid"
	ibsource "github.com/dsx-ai-factory/health-validation/collect/source/infiniband"
	"github.com/dsx-ai-factory/health-validation/toolkit"
	"github.com/dsx-ai-factory/health-validation/toolkit/internal/collectadapters"
	"github.com/dsx-ai-factory/health-validation/toolkit/internal/collectbridge"
	"github.com/dsx-ai-factory/health-validation/toolkit/internal/gpuinventory"
	"github.com/dsx-ai-factory/health-validation/toolkit/internal/pciaddr"
	"github.com/dsx-ai-factory/health-validation/toolkit/observations"
	"github.com/google/uuid"
)

// CollectAdapter converts validated observations into one catalog domain.
// Name, Category, and Signals are captured once per run; adapter names must be
// unique. Signals maps each collect signal ID the adapter reads to the catalog
// signals of Category it fills. A run requests a collect signal only when a
// runnable check of Category requires one of the catalog signals it fills
// (catalog signal names are unique only within a category); an adapter left
// with nothing to request is not built. Build must return only Category measurements;
// any other category fails the adapter's whole output.
type CollectAdapter interface {
	Name() string
	Category() health.Category
	Signals() map[string][]string
	Build([]*observation.Observation) []health.Measurement
	Errored(error) []health.Measurement
}

// WithCollect adds a caller-owned sensor that provides observation facts.
// Adapters registered with [App.WithCollectAdapters] assemble domain
// measurements across all sensors; the two methods may be called in any order.
// Sources and inventory shared by sensors must be constructed by the caller.
// Each sensor must supply at least one adapter-requested signal. A run collects
// only the signals that checks which will run need (see [CollectAdapter]), so
// a disabled check, a cadence outside the window, or an architecture or
// execution-context mismatch also narrows collection; a sensor left with
// nothing to collect is not measured. Registrations are validated against
// every declared signal regardless.
// The sensor supplies exactly signalIDs, which must not be empty, replacing
// the built-in collect source for them. Claims are explicit so that a later
// release adding built-in sources never changes which sensor supplies a
// signal. Each claimed signal must be declared by the sensor, requested by an
// adapter, and claimed by only one sensor. The Xid, RDMA link-flap, and
// rdma_topo signals are each claimed all together or not at all. An Xid
// claim may omit NVLink5LinkFatal for compatibility with older sensors. A built-in
// source left with no requested signals never runs, and built-in adapters read
// claimed signals from this sensor.
// To accept per-request Xid bounds in serve, the sensor claiming Xid signals
// must implement WithTimeBounds(from, to *time.Time) (collect.Sensor, error),
// with bounds at microsecond precision and the window (from, to]. It must
// return an independently configured sensor and support concurrent calls.
// To accept a journal cursor in run or serve, it must likewise implement
// WithCursor(cursor string, to *time.Time) (collect.Sensor, error). A verdict
// names the cursor its scan ended at when it implements JournalCursor() string.
// Each registered collect source has its own timeout budget.
// Timeout blocking is keyed by sensor ID, not the underlying source. Shared
// NVML/DCGM sources must prevent new calls while a timed-out call is running.
// Late results never replace a cached timeout result.
func (a *App) WithCollect(sensor collect.Sensor, signalIDs ...string) *App {
	a.collectSources = append(a.collectSources, collectSource{sensor: sensor, claims: slices.Clone(signalIDs)})
	return a
}

// collectSource is a caller sensor and the signals it claims from built-ins.
type collectSource struct {
	sensor collect.Sensor
	claims []string
}

// WithCollectAdapters adds adapters that assemble domain measurements from
// facts across all sensors registered with [App.WithCollect]. Calls append to
// the adapter list; names must be unique across calls. Catalog category names
// (for example "cpu" or "nvlink") are reserved for built-in adapters, whether
// or not that domain's built-in is active yet. A caller adapter may not feed a
// catalog field that an active built-in adapter of its category maps, since
// both would report the same entity; claim the signals with [App.WithCollect]
// instead. A built-in adapter reads its mapped signals from whichever
// registered sensor produces them. Sensor and adapter registration order does not matter; both
// lists are resolved for each run.
// Requested signals without a producer are reported as missing at run time,
// failing only dependent checks rather than causing a registration error.
func (a *App) WithCollectAdapters(adapters ...CollectAdapter) *App {
	a.collectAdapters = append(a.collectAdapters, adapters...)
	return a
}

// GPUAdapter returns a collect adapter that builds one M per GPU for checks
// added with [App.WithChecks]. signals maps each collect signal ID it reads to
// the json-tagged field of M it sets; see [observations.NewGPUConverter] for
// what M needs. Register it with [App.WithCollectAdapters]. A signal the
// built-in GPU sensors read, such as ECC or the performance state, needs no
// sensor; any other needs a sensor registered with [App.WithCollect].
// DCGM supplies power, performance state, hardware slowdown and the metrics
// only DCGM reads, such as PCIe replays, with no NVML fallback; NVML supplies
// the rest. It
// builds an M only for the GPUs its signals report, so a GPU no source reports
// has no result. A signal the built-in GPU adapter also reads, such as the
// performance state, may be read too, but into a field of M's own name: a
// field the built-in GPU measurement reports is rejected at registration.
func GPUAdapter[M health.Measurement](name string, signals map[string]string) (CollectAdapter, error) {
	converter, err := observations.NewGPUConverter[M](signals)
	if err != nil {
		return nil, fmt.Errorf("GPU adapter %q: %w", name, err)
	}
	return gpuAdapter{name: name, converter: converter}, nil
}

type gpuAdapter struct {
	converter *observations.GPUConverter
	name      string
}

func (a gpuAdapter) Name() string                 { return a.name }
func (a gpuAdapter) Category() health.Category    { return a.converter.Category() }
func (a gpuAdapter) Signals() map[string][]string { return a.converter.Feeds() }

// Build fails the adapter's fields when nothing was collected, as the built-in
// adapters do, so a silent source cannot leave its checks skipped and the run
// PASS.
func (a gpuAdapter) Build(obs []*observation.Observation) []health.Measurement {
	if ms := a.converter.ToMeasurements(obs); len(ms) > 0 {
		return ms
	}
	return a.Errored(fmt.Errorf("no %s observations were collected", a.name))
}

func (a gpuAdapter) Errored(err error) []health.Measurement {
	return []health.Measurement{a.converter.Errored("collect."+a.name, err)}
}

// dcgmGPUSignals are the GPU domain's signals the stock CLI reads from DCGM.
// processGPUSignals come from NVML instead: DCGM has no list of the compute
// processes running on a GPU.
var (
	dcgmGPUSignals = collect.Signals{
		gpusignals.PowerDraw, gpusignals.PowerLimitRequested, gpusignals.PowerLimitEnforced,
		gpusignals.PerformanceState, gpusignals.HardwareSlowdownActive,
		gpusignals.HardwareThermalSlowdownActive, gpusignals.HardwarePowerBrakeSlowdownActive,
	}
	processGPUSignals = collect.Signals{gpusignals.ProcessCount, gpusignals.ProcessCmdline}
)

// linkFlapLookback is the window rdma_linkflap_fatal judges, as in v0.3. The CLI sets it rather than inheriting the sensor's
// default, so a change in collect cannot move the check's window.
const linkFlapLookback = time.Hour

// The NVLink domain reads fabric registration from DCGM and everything else
// from NVML. Older DCGM releases lack the fabric health-mask field (174).
var (
	dcgmNVLinkSignals = collect.Signals{gpusignals.FabricManagerStatus}
	nvmlNVLinkSignals = slices.Concat(collect.Signals{
		gpusignals.NVLinkState, gpusignals.NVLinkLinkCount, gpusignals.NVLinkSpeedCommon,
		gpusignals.NVLinkEndpointSpeed, gpusignals.NVLinkP2PStatus,
		gpusignals.NVLinkFabricBandwidthDegraded, gpusignals.NVLinkFabricRouteRecoveryActive,
		gpusignals.NVLinkFabricRouteUnhealthy, gpusignals.NVLinkFabricAccessTimeoutRecovery,
	}, gpusignals.EndpointCapabilitySignals())
)

// builtinCollect returns the stock CLI's collect-backed domains. The node
// domain, PCI device selection, GPU power-draw gate, and architecture discovery
// share the host GPU inventory for cycle. The first request loads it.
func (a *App) builtinCollect(ctx context.Context, cycle *collect.Cycle) ([]collect.Sensor, []CollectAdapter) {
	inventory := a.host.gpuInventory()
	// The host GPU sensors also feed NVLink; a source left with no requested
	// signals does not run.
	sources := slices.Concat(a.host.gpuSensors(), []collect.Sensor{
		inventoryPCISensor(nil, inventory), cpusensor.New(nil), inventory.Sensor(), xidsensor.New(nil),
		linkflapsensor.New(nil, linkflapsensor.WithLookback(linkFlapLookback)),
		// Port state is checked on RoCE ports and on renamed devices too, so
		// the stock CLI widens collect's GPUd-parity defaults (InfiniBand-only,
		// mlx*-named): a DOWN port on rdma0 must not hide behind a healthy
		// mlx5_0. Devices are selected by PCI vendor rather than name so other
		// vendors' and software RDMA devices do not fail the check. Signal
		// narrowing keeps sysfs untouched unless an InfiniBand port check will run.
		ibsensor.New(ibsource.New(nil, ibsource.WithVendors(ibsource.VendorNVIDIA)), ibsensor.WithLinkLayers("InfiniBand", "Ethernet")),
		rdmatoposensor.New(nil),
	})
	adapters := []CollectAdapter{
		powerDrawGate{
			CollectAdapter: collectadapters.GPU(),
			architecture: func() (string, error) {
				return gpuinventory.Architecture(inventory.Snapshot(ctx, cycle))
			},
		},
		pciGPUAdapter{
			CollectAdapter: collectadapters.PCIe(),
			lookup: func() *observation.GPUInventorySnapshot {
				return inventory.Snapshot(ctx, cycle)
			},
		},
		collectadapters.CPU(),
		collectadapters.Node(),
		// GPUs are named from the inventory discovery or the node domain
		// already read this cycle. The lookup never reads NVML itself, so a
		// wedged driver cannot hold up Xid collection; without a snapshot,
		// each GPU is named by its PCI address.
		collectadapters.XID(func() map[string]string {
			return gpuinventory.UUIDsByPCI(inventory.Cached(cycle))
		}),
		// The fabric measurement's per-GPU average divides by the GPUs
		// enumerated this cycle. run and serve reuse discovery's snapshot;
		// collect skips discovery, so this may be the read that takes it. A
		// GPU whose handle failed still counts, or its share of the bandwidth
		// would be credited to the others.
		collectadapters.InfiniBand(func() (int64, error) {
			snapshot := inventory.Snapshot(ctx, cycle)
			if count, ok := gpuinventory.Slots(snapshot); ok {
				return count, nil
			}
			if cause := inventory.Cause(cycle); cause != nil {
				return 0, cause
			}
			return 0, fmt.Errorf("GPU enumeration failed: %s", snapshot.GetCollectionError().GetDetail())
		}),
		collectadapters.NVLink(),
	}
	if !a.noDCGMHealth {
		adapters = append(adapters,
			collectadapters.DCGMHealth(health.GPU),
			collectadapters.DCGMHealth(health.NVLink),
			collectadapters.DCGMHealth(health.PCIe))
	}
	return sources, adapters
}

// averagedPowerDrawArchitectures are where gpu.power.draw (DCGM board power,
// field 155, and NVML power usage) is the one-second average that
// average_power_draw_w holds. NVML documents it as averaged on Ampere except
// GA100 and newer, and instantaneous on GA100 and older.
var averagedPowerDrawArchitectures = []string{"H100", "H200", "B200", "B300", "GB200", "GB300", "VR"}

// powerDrawGate keeps gpu.power.draw values only where the node architecture
// averages them. Elsewhere a value becomes NOT_SUPPORTED, and with no
// architecture a collection error, so neither is read as an average.
type powerDrawGate struct {
	CollectAdapter
	architecture func() (string, error)
}

func (g powerDrawGate) Build(obs []*observation.Observation) []health.Measurement {
	isPowerDraw := func(o *observation.Observation) bool {
		return o.GetSignalId() == gpusignals.PowerDraw.ID() && o.GetValue() != nil
	}
	if !slices.ContainsFunc(obs, isPowerDraw) {
		return g.CollectAdapter.Build(obs)
	}
	arch, err := g.architecture()
	if err == nil && slices.Contains(averagedPowerDrawArchitectures, arch) {
		return g.CollectAdapter.Build(obs)
	}
	gated := slices.Clone(obs)
	for i, o := range gated {
		if !isPowerDraw(o) {
			continue
		}
		if err != nil {
			gated[i] = observation.NewCollectionErrorObservation(o.GetSignalId(), o.Unit, o.GetSource(), "GPUArchitecture",
				o.GetTarget(), o.GetObservedAt(), &observation.CollectionError{
					Source: gpuinventory.SensorID, Category: observation.CollectionErrorCategoryUnavailable, Detail: err.Error(),
				})
			continue
		}
		gated[i] = observation.NewNoValueObservation(o.GetSignalId(), o.Unit, o.GetSource(), o.GetTarget(), o.GetObservedAt(),
			&observation.NoValue{
				Reason: observation.NoValueReasonNotSupported,
				Detail: fmt.Sprintf("power draw is not a one-second average on architecture %q", arch),
			})
	}
	return g.CollectAdapter.Build(gated)
}

// requiredSignals holds, per category, the catalog signals that checks which
// will run require. A nil requiredSignals requests every declared signal; a
// category present with a nil set requests every signal declared for it.
type requiredSignals map[health.Category]map[string]bool

// signalFilter selects a raw input by the catalog fields its adapter fills.
type signalFilter interface {
	keeps(health.Category, []string) bool
}

// requiredFor returns the catalog signals the runnable checks require.
func requiredFor(runnable []*health.CheckDefinition) requiredSignals {
	required := make(requiredSignals)
	for _, check := range runnable {
		set := required[check.Category]
		if set == nil {
			set = make(map[string]bool)
			required[check.Category] = set
		}
		for _, signal := range check.RequiredSignals {
			set[signal] = true
		}
	}
	return required
}

// keeps reports whether a collect signal feeding catalogSignals of category is
// required.
func (r requiredSignals) keeps(category health.Category, catalogSignals []string) bool {
	if r == nil {
		return true
	}
	set, ok := r[category]
	return ok && (set == nil || slices.ContainsFunc(catalogSignals, func(s string) bool { return set[s] }))
}

// declaredAdapter is one adapter's metadata, captured once per run.
type declaredAdapter struct {
	adapter  CollectAdapter
	feeds    map[string][]string
	name     string
	signals  []string
	category health.Category
}

// newCycle starts one collection pass whose sources each get timeout.
func newCycle(timeout time.Duration) (*collect.Cycle, error) {
	return collect.NewCycleWithTimeout(uuid.NewString(), time.Now().UTC(), timeout)
}

// collectSensorsContext resolves registered sensors and adapters, plus the given
// built-ins, collects every source once under cycle, and returns toolkit
// sensors that convert the cached observations. An adapter or source left with
// no selected signals is skipped. Registrations are validated against every
// declared signal first so their validity is independent of signal selection.
// Each source gets its own timeout budget; the toolkit watchdog then bounds
// only adapter conversion. Registration errors and panics are returned so the
// CLI exits 2 before anything is measured.
func (a *App) collectSensorsContext(ctx context.Context, cycle *collect.Cycle, builtinSources []collect.Sensor, builtinAdapters []CollectAdapter, required signalFilter) (sensors []toolkit.Sensor, err error) {
	adapters := slices.Concat(a.collectAdapters, builtinAdapters)
	if len(a.collectSources) == 0 && len(builtinSources) == 0 && len(adapters) == 0 {
		return nil, nil
	}
	if len(adapters) == 0 {
		return nil, fmt.Errorf("collect sensors registered without adapters; register adapters with WithCollectAdapters")
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			sensors = nil
			err = fmt.Errorf("collect registration panicked: %v", recovered)
		}
	}()
	declared, err := a.declareAdapters(adapters)
	if err != nil {
		return nil, err
	}
	// Validate against every declared signal on a throwaway runner, so overlap
	// and claim errors do not depend on which checks run.
	if _, err = a.registerSources(collectbridge.NewRunner(cycle), declared, builtinSources, nil); err != nil {
		return nil, err
	}
	runner := collectbridge.NewRunner(cycle)
	bindings, err := a.registerSources(runner, declared, builtinSources, required)
	if err != nil {
		return nil, err
	}
	runner.CollectContext(ctx)
	for _, binding := range bindings {
		sensors = append(sensors, runner.Sensor(binding))
	}
	return sensors, nil
}

// build fails the adapter's output when it strays outside its declared
// category: filtering requested only that category's signals, so a
// measurement of another category would silently miss data its checks need.
func (d declaredAdapter) build(obs []*observation.Observation) []health.Measurement {
	measurements := d.adapter.Build(obs)
	for _, m := range measurements {
		if m != nil && m.Category() != d.category {
			return d.adapter.Errored(fmt.Errorf("collect adapter %q built a %s measurement but declares category %s", d.name, m.Category(), d.category))
		}
	}
	return measurements
}

// declareAdapters captures and validates each adapter's metadata.
func (a *App) declareAdapters(adapters []CollectAdapter) ([]declaredAdapter, error) {
	names := make(map[string]bool)
	declared := make([]declaredAdapter, 0, len(adapters))
	for i, adapter := range adapters {
		if isNilCollectInput(adapter) {
			return nil, fmt.Errorf("registered collect adapter cannot be nil")
		}
		d := declaredAdapter{adapter: adapter, name: adapter.Name(), category: adapter.Category(), feeds: adapter.Signals()}
		if strings.TrimSpace(d.name) == "" || len(d.feeds) == 0 {
			return nil, fmt.Errorf("incomplete collect adapter")
		}
		// Built-ins come last, after every caller adapter.
		var category health.Category
		if i < len(a.collectAdapters) && category.UnmarshalText([]byte(d.name)) == nil {
			return nil, fmt.Errorf("collect adapter name %q is reserved for a built-in domain", d.name)
		}
		if names[d.name] {
			return nil, fmt.Errorf("collect adapter %q is already registered", d.name)
		}
		names[d.name] = true
		d.signals = slices.Sorted(maps.Keys(d.feeds))
		for _, signal := range d.signals {
			if strings.TrimSpace(signal) == "" {
				return nil, fmt.Errorf("adapter %q requests an empty signal", d.name)
			}
		}
		declared = append(declared, d)
	}
	callers, builtins := declared[:len(a.collectAdapters)], declared[len(a.collectAdapters):]
	for _, builtin := range builtins {
		fields := make(map[string]bool)
		for _, feeds := range builtin.feeds {
			for _, field := range feeds {
				fields[field] = true
			}
		}
		for _, caller := range callers {
			if caller.category != builtin.category {
				continue
			}
			for _, signal := range caller.signals {
				for _, field := range caller.feeds[signal] {
					if fields[field] {
						return nil, fmt.Errorf("collect adapter %q feeds %s field %q, which the built-in %q adapter also reports; give the field another name in your measurement type to read the same signal, or drop the field and claim its signals with WithCollect so the built-in adapter reads them from your sensor", caller.name, caller.category, field, builtin.name)
					}
				}
			}
		}
	}
	return declared, nil
}

// collectRegistration distinguishes a caller sensor from a stock source with
// the same public ID, without changing the observations' source identity.
type collectRegistration struct {
	collect.Sensor
	id string
}

func (s collectRegistration) ID() string { return s.id }

// MeasureWithPartial forwards partial snapshots, which embedding the
// collect.Sensor interface would hide from the bridge.
func (s collectRegistration) MeasureWithPartial(ctx context.Context, publish func(*observation.ObservationBatch), opts ...collect.OpOption) (*observation.ObservationBatch, error) {
	if partial, ok := s.Sensor.(interface {
		MeasureWithPartial(context.Context, func(*observation.ObservationBatch), ...collect.OpOption) (*observation.ObservationBatch, error)
	}); ok {
		return partial.MeasureWithPartial(ctx, publish, opts...)
	}
	return s.Sensor.Measure(ctx, opts...)
}

// registerSources binds the adapters and registers caller and built-in
// sources on runner for the signals that required keeps. Claims are validated
// against every declared signal; a claimed or bare caller source left with
// no needed signal is not registered.
func (a *App) registerSources(runner *collectbridge.Runner, adapters []declaredAdapter, builtinSources []collect.Sensor, required signalFilter) ([]collectbridge.Binding, error) {
	var declared, requested []string
	var bindings []collectbridge.Binding
	for _, d := range adapters {
		var signals []string
		for _, signal := range d.signals {
			declared = append(declared, signal)
			if required == nil || required.keeps(d.category, d.feeds[signal]) {
				signals = append(signals, signal)
			}
		}
		// Not building it skips its category's runnable checks (SENSOR_MISSING,
		// or NO_APPLICABLE_MEASUREMENT when another sensor supplies the
		// category) rather than failing them for a wiring gap. When a sibling
		// check keeps the adapter built, an unfed schema field still reports
		// UNKNOWN. Tests guard the built-in mappings.
		if len(signals) == 0 {
			continue
		}
		requested = append(requested, signals...)
		binding := collectbridge.Binding{
			Name: d.name, Signals: signals, Category: d.category,
			Build: d.build, Errored: d.adapter.Errored,
		}
		if pci, ok := d.adapter.(pciGPUAdapter); ok {
			binding.Prepare = pci.prepare
		}
		bindings = append(bindings, binding)
	}
	// Every check here reads declared, not requested, signals, so the outcome
	// does not depend on which checks are runnable.
	stockIDs := make(map[string]bool)
	for _, source := range builtinSources {
		stockIDs[source.ID()] = true
	}
	claimedBy := make(map[string]int)
	for i, source := range a.collectSources {
		if isNilCollectInput(source.sensor) {
			return nil, fmt.Errorf("registered collect sensor cannot be nil")
		}
		if len(source.claims) == 0 {
			return nil, fmt.Errorf("collect sensor %q claims no signals; pass the signal IDs it supplies to WithCollect", source.sensor.ID())
		}
		if err := checkWholeClaims(source); err != nil {
			return nil, err
		}
		var signals []string
		sensorSignals := source.sensor.Signals()
		for _, id := range source.claims {
			if !slices.ContainsFunc(sensorSignals, func(s collect.Signal) bool { return s != nil && s.ID() == id }) {
				return nil, fmt.Errorf("collect sensor %q does not declare claimed signal %q", source.sensor.ID(), id)
			}
			if !slices.Contains(declared, id) {
				return nil, fmt.Errorf("collect sensor %q claims signal %q, which no adapter requests", source.sensor.ID(), id)
			}
			// Repeating an ID within one call is idempotent.
			if owner, ok := claimedBy[id]; ok && owner != i {
				return nil, fmt.Errorf("signal %q is claimed by both %q and %q; claim each signal from one sensor", id, a.collectSources[owner].sensor.ID(), source.sensor.ID())
			}
			claimedBy[id] = i
			if slices.Contains(requested, id) && !slices.Contains(signals, id) {
				signals = append(signals, id)
			}
		}
		if len(signals) == 0 {
			continue
		}
		sensor := source.sensor
		if stockIDs[sensor.ID()] {
			sensor = collectRegistration{Sensor: sensor, id: fmt.Sprintf("with_collect.%d.%s", i, sensor.ID())}
		}
		if err := runner.Register(sensor, signals...); err != nil {
			return nil, err
		}
	}
	// A sensor claiming the original Xid family owns the whole journal scan.
	// Leave its optional link severity absent, as in batches from older releases.
	_, hasXid := claimedBy[xidsignals.ScanWindow.ID()]
	_, hasLinkFatal := claimedBy[xidsignals.NVLink5LinkFatal.ID()]
	if hasXid && !hasLinkFatal {
		isLinkFatal := func(id string) bool { return id == xidsignals.NVLink5LinkFatal.ID() }
		requested = slices.DeleteFunc(requested, isLinkFatal)
		for i := range bindings {
			if bindings[i].Name == health.Xid.String() {
				bindings[i].Signals = slices.DeleteFunc(bindings[i].Signals, isLinkFatal)
			}
		}
	}
	unclaimed := slices.DeleteFunc(slices.Clone(requested), func(id string) bool { _, ok := claimedBy[id]; return ok })
	for _, source := range builtinSources {
		owns := false
		for _, s := range source.Signals() {
			if s == nil || !slices.Contains(unclaimed, s.ID()) {
				continue
			}
			if owner := runner.Owner(s.ID()); owner != "" {
				return nil, fmt.Errorf("signal %q is produced by both built-in %q and %q", s.ID(), owner, source.ID())
			}
			owns = true
		}
		// Skipping a fully claimed or unneeded built-in keeps its hardware untouched.
		if !owns {
			continue
		}
		if err := runner.Register(source, unclaimed...); err != nil {
			return nil, err
		}
	}
	return bindings, nil
}

// wholeClaimFamilies are signal families whose observations must come from
// one invocation so fields from different reads cannot be combined.
var wholeClaimFamilies = []struct {
	name    string
	signals []string
}{
	{name: "Xid", signals: xidsignals.All().IDs()},
	{name: "RDMA link-flap", signals: ibsignals.LinkFlapSignals().IDs()},
	{name: "rdma_topo", signals: rdmatoposignals.All().IDs()},
}

// checkWholeClaims rejects a claim covering part of a whole-claim family.
// Claims are deduped first so a repeated ID cannot stand in for a missing one.
func checkWholeClaims(source collectSource) error {
	claims := slices.Compact(slices.Sorted(slices.Values(source.claims)))
	// Treat the optional severity as covered for validation only. The sensor
	// will still receive exactly the signals it explicitly claimed.
	if slices.Contains(claims, xidsignals.ScanWindow.ID()) && !slices.Contains(claims, xidsignals.NVLink5LinkFatal.ID()) {
		claims = append(claims, xidsignals.NVLink5LinkFatal.ID())
	}
	for _, family := range wholeClaimFamilies {
		n := 0
		for _, id := range claims {
			if slices.Contains(family.signals, id) {
				n++
			}
		}
		if n > 0 && n < len(family.signals) {
			return fmt.Errorf("collect sensor %q claims only part of the %s signals; claim all of them or none", source.sensor.ID(), family.name)
		}
	}
	return nil
}

// isNilCollectInput also rejects typed nils. Toolkit calls Errored outside any
// recover, so a nil adapter whose Name and Signals ignore the receiver would
// pass registration and crash the run. IsNil panics on non-nilable kinds, hence
// the kind check.
func isNilCollectInput(input any) bool {
	if input == nil {
		return true
	}
	value := reflect.ValueOf(input)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return value.IsNil()
	default:
		return false
	}
}

func inventoryPCISensor(files fs.FS, inventory *gpuinventory.Inventory) collect.Sensor {
	return pcisensor.NewForAddresses(files, func(ctx context.Context, cycle *collect.Cycle) []string {
		snapshot := inventory.Snapshot(ctx, cycle)
		var addresses []string
		for _, entry := range snapshot.GetInventory().GetEntries() {
			gpu := entry.GetGpu()
			if address := pciaddr.NormalizeBDF(gpu.GetBusId()); address != "" && gpu.GetUuid() != "" {
				addresses = append(addresses, address)
			}
		}
		return addresses
	})
}

// pciGPUAdapter joins PCI properties to GPU measurements using the cycle's
// existing inventory. PCI devices outside that inventory are not GPU inputs.
type pciGPUAdapter struct {
	CollectAdapter
	lookup func() *observation.GPUInventorySnapshot
}

func (a pciGPUAdapter) prepare(obs []*observation.Observation) []*observation.Observation {
	ids := make(map[string]string)
	var snapshot *observation.GPUInventorySnapshot
	if slices.ContainsFunc(obs, func(o *observation.Observation) bool {
		return o.GetTarget().GetPci() != nil || pciNoTargets(o)
	}) {
		snapshot = a.lookup()
		for _, entry := range snapshot.GetInventory().GetEntries() {
			gpu := entry.GetGpu()
			if address := pciaddr.NormalizeBDF(gpu.GetBusId()); address != "" && gpu.GetUuid() != "" {
				ids[address] = gpu.GetUuid()
			}
		}
	}
	inventorySource := snapshot.GetSource()
	if inventorySource == "" {
		inventorySource = gpuinventory.SensorID
	}
	inventoryFailure := snapshot.GetCollectionError()
	inventoryFailedSignals := make(map[string]bool)
	sourceFailures := make(map[string]*observation.Observation)
	for _, current := range obs {
		target := current.GetTarget()
		if current.GetCollectionError() != nil && (target == nil || target.GetNode() != nil) {
			sourceFailures[current.GetSignalId()] = current
		}
	}
	seen := make(map[string]map[string]bool)
	markSeen := func(uuid, signal string) {
		if seen[uuid] == nil {
			seen[uuid] = make(map[string]bool)
		}
		seen[uuid][signal] = true
	}
	templates := make(map[string]*observation.Observation)
	normalized := make([]*observation.Observation, 0, len(obs))
	for _, current := range obs {
		pci := current.GetTarget().GetPci()
		if pci == nil && !pciNoTargets(current) {
			// Whole-source failures belong to the PCIe domain rather than one GPU.
			if current.GetTarget().GetNode() != nil && current.GetValue() == nil {
				normalized = append(normalized, &observation.Observation{SignalId: current.SignalId, Source: current.Source, Unit: current.Unit, ObservedAt: current.ObservedAt, Outcome: current.Outcome})
			} else {
				normalized = append(normalized, current)
				if uuid := current.GetTarget().GetGpu().GetUuid(); uuid != "" {
					markSeen(uuid, current.GetSignalId())
					templates[current.GetSignalId()] = current
				}
			}
			continue
		}
		signal := current.GetSignalId()
		if inventoryFailure != nil {
			if !inventoryFailedSignals[signal] {
				normalized = append(normalized, observation.NewCollectionErrorObservation(signal, current.Unit, gpuinventory.SensorID,
					"GPUInventory", nil, current.ObservedAt, inventoryFailure))
				inventoryFailedSignals[signal] = true
			}
			continue
		}
		templates[signal] = current
		if pci == nil {
			// An empty address selection can still have inventory slots to report.
			if len(snapshot.GetInventory().GetEntries()) == 0 {
				normalized = append(normalized, current)
			}
			continue
		}
		uuid := ids[pciaddr.NormalizeBDF(pci.GetAddress())]
		if uuid == "" {
			continue
		}
		markSeen(uuid, current.GetSignalId())
		normalized = append(normalized, &observation.Observation{SignalId: current.SignalId, Source: current.Source, Unit: current.Unit, ObservedAt: current.ObservedAt, Outcome: current.Outcome, Target: observation.GPUTarget(uuid)})
	}
	// Keep inventory entries that could not be joined, using the slot when UUID is unavailable.
	signals := slices.Sorted(maps.Keys(templates))
	for _, entry := range snapshot.GetInventory().GetEntries() {
		if entry == nil {
			continue
		}
		uuid := entry.GetGpu().GetUuid()
		target := observation.GPUTarget(uuid)
		field := "bus_id"
		if uuid == "" {
			target = observation.GPUSourceLocalTarget(fmt.Sprint(entry.GetSourceIndex()))
			field = "uuid"
		}
		failure := entry.GetFieldErrors()[field]
		if failure == nil {
			failure = entry.GetCollectionError()
		}
		if failure == nil {
			detail := fmt.Sprintf("GPU %s has no PCIe observations", uuid)
			switch {
			case uuid == "":
				detail = fmt.Sprintf("GPU inventory slot %d has no UUID", entry.GetSourceIndex())
			case entry.GetGpu().GetBusId() == "":
				detail = fmt.Sprintf("GPU %s has no PCI bus ID in the GPU inventory", uuid)
			case pciaddr.NormalizeBDF(entry.GetGpu().GetBusId()) == "":
				detail = fmt.Sprintf("GPU %s has an invalid PCI bus ID in the GPU inventory", uuid)
			}
			failure = &observation.CollectionError{Category: observation.CollectionErrorCategoryUnavailable, Detail: detail}
		}
		var sourceFailure *observation.Observation
		for _, signal := range signals {
			if seen[uuid][signal] {
				continue
			}
			if uuid != "" && sourceFailures[signal] != nil {
				// Replay inherits source failures for fields with no observation.
				sourceFailure = sourceFailures[signal]
				continue
			}
			current := templates[signal]
			source := current.Source
			if uuid == "" {
				source = inventorySource
			} else {
				markSeen(uuid, signal)
			}
			normalized = append(normalized, observation.NewCollectionErrorObservation(
				signal, current.Unit, source, "PCI GPU inventory", target, current.ObservedAt, failure))
		}
		if sourceFailure != nil && len(seen[uuid]) == 0 {
			// A GPU without any readings needs a row before it can inherit failures.
			signal := sourceFailure.GetSignalId()
			normalized = append(normalized, observation.NewCollectionErrorObservation(
				signal, sourceFailure.Unit, sourceFailure.Source, "PCI GPU inventory", target, sourceFailure.ObservedAt, sourceFailure.GetCollectionError()))
			markSeen(uuid, signal)
		}
	}
	return normalized
}

func pciNoTargets(o *observation.Observation) bool {
	return o.GetTarget() == nil && o.GetSource() == pcisensor.ID && o.GetNoValue().GetReason() == observation.NoValueReasonNoTargets
}
