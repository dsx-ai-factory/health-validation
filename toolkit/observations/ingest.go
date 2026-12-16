// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package observations

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/dsx-ai-factory/health-validation/catalog/cpu"
	"github.com/dsx-ai-factory/health-validation/catalog/gpu"
	"github.com/dsx-ai-factory/health-validation/catalog/health"
	"github.com/dsx-ai-factory/health-validation/catalog/infiniband"
	"github.com/dsx-ai-factory/health-validation/catalog/node"
	"github.com/dsx-ai-factory/health-validation/catalog/nvlink"
	"github.com/dsx-ai-factory/health-validation/catalog/pcie"
	"github.com/dsx-ai-factory/health-validation/catalog/xid"
	"github.com/dsx-ai-factory/health-validation/collect/observation"
	xidsignals "github.com/dsx-ai-factory/health-validation/collect/signals/xid"
)

// errNoObservation marks catalog signals no observation in the batch fed.
var errNoObservation = errors.New("no observation was collected for these signals")

// ToMeasurements rebuilds the catalog's measurements from observations, one
// per measurement type and entity, keyed by [health.EntityKey] from each
// observation's typed target. A GPU is a [health.VerifiedEntity] by UUID. One
// reported only by a source-local slot is a [health.ProvisionalEntity] of its
// source and slot, labeled slot:"<source>"/"<slot>" so no two slots share a
// label; a GPU-domain observation with no target is a
// [health.SourceEntity] of its source. A GPU reference missing its slot, or a
// slot or source-level failure missing its source, yields an invalid key that
// evaluation rejects. An InfiniBand port is a [health.VerifiedEntity] named
// "<device>/<port>" (or "<device>" for a device-scoped observation), and a
// port observation with no target is likewise a [health.SourceEntity] of its
// source. Host-wide types are one [health.NodeEntity] measurement each: a run
// evaluates one node, so a node target's ID does not split them.
//
// An observation is read as one of two shapes:
//   - <domain>.<field>, as written by [FromMeasurements], sets that field
//     of the domain's measurement type.
//   - A mapped collect signal ID sets the catalog fields the mapping
//     table assigns it, as during migration to collect sensors.
//
// Canonical Xid and RDMA link-flap signals instead build their measurements
// from journal-entry events: Xid one per GPU, or one naming no GPU for a scan
// with no events, and link flaps one per node. A batch that also carries
// those measurements in <domain>.<field> form yields one errored measurement,
// since the two cannot be merged. Canonical rdma_topo signals retain
// confirmed findings and source-scoped collection failures as separate
// measurements sharing invocation evidence.
//
// Both shapes may appear in one batch and feed one measurement. Other
// signals are ignored. Collection failures attach to the affected catalog
// signals, so unrelated checks still evaluate. A catalog signal nothing fed,
// or fed twice, is reported failed rather than left at its zero value, so
// its checks cannot pass on data that was never collected. A domain with no
// observations yields no measurement, so its checks are skipped as missing.
//
// PCIe observations must already identify a GPU by UUID or source-local slot.
// PCI targets are rejected: callers resolve PCI addresses using their inventory
// before conversion, as the stock CLI's PCIe adapter does.
func ToMeasurements(observations []*observation.Observation) []health.Measurement {
	b := &builder{entities: make(map[entityKey]*entity), schemas: schemas()}
	var xidObservations, linkFlapObservations, rdmaTopoObservations []*observation.Observation
	links := make(nvlinkLinks)
	processes := make(gpuProcesses)
	for _, current := range observations {
		if _, ok := rdmaTopoFields[current.GetSignalId()]; ok {
			rdmaTopoObservations = append(rdmaTopoObservations, current)
			continue
		}
		switch {
		case xidSignals[current.GetSignalId()]:
			xidObservations = append(xidObservations, current)
		case linkFlapSignals[current.GetSignalId()]:
			linkFlapObservations = append(linkFlapObservations, current)
		default:
			if f, ok := resolve(current); ok && !processes.add(current) && !links.add(current, f) {
				b.add(current, f)
			}
		}
	}
	links.feed(b)
	processes.feed(b)
	out := b.measurements()
	if len(rdmaTopoObservations) > 0 {
		out = append(out, canonicalRDMATopo(rdmaTopoObservations)...)
	}
	if len(xidObservations) > 0 {
		out = withCanonical(out, canonicalXid(xidObservations), func(err error) health.Measurement {
			return xid.ErroredXid(xidsignals.WindowBoot, err, xid.MeasurementSignals()...)
		})
	}
	if len(linkFlapObservations) > 0 {
		out = withCanonical(out, []health.Measurement{canonicalLinkFlap(linkFlapObservations)}, func(err error) health.Measurement {
			return infiniband.ErroredLinkFlap(linkFlapSinceUnknown, err, infiniband.MeasurementSignals()...)
		})
	}
	return out
}

// withCanonical appends canonical, built from canonical observations of one
// type. When out also holds that type, built from <domain>.<field>
// observations, the two cannot be merged, so both are replaced by one
// measurement from failed.
func withCanonical(out, canonical []health.Measurement, failed func(error) health.Measurement) []health.Measurement {
	if len(canonical) == 0 {
		return out
	}
	typ := reflect.TypeOf(canonical[0])
	same := func(other health.Measurement) bool { return reflect.TypeOf(other) == typ }
	if slices.ContainsFunc(out, same) {
		out = slices.DeleteFunc(out, same)
		canonical = []health.Measurement{failed(fmt.Errorf("%s observed in both canonical and field form", canonical[0].Category()))}
	}
	return append(out, canonical...)
}

// measurementTypes are the measurement types ToMeasurements rebuilds. Types
// sharing a domain carry disjoint signals, as the catalog requires, so a
// <domain>.<field> signal still identifies its type.
var measurementTypes = []health.Measurement{
	gpu.GPUMeasurement{},
	pcie.LinkMeasurement{},
	nvlink.NVLinkMeasurement{},
	cpu.CPUMeasurement{},
	node.NodeMeasurement{},
	xid.XidMeasurement{},
	infiniband.LinkFlapMeasurement{},
	infiniband.PortMeasurement{},
}

// identity is how a measurement type names the entity it describes: the
// target an observation must carry and the fields seeded from it.
type identity int

const (
	identityNode   identity = iota // host-wide; the node is implicit
	identityGPU                    // gpu_id, from a GPU-bearing target
	identityIBPort                 // ib_device and ib_port, from an InfiniBand target
)

// schema describes one measurement type for ingestion.
type schema struct {
	typ      reflect.Type
	fields   map[string]int
	category string
	order    []string
	gpuID    int // index of the gpu_id field, or -1 for types without one
	identity identity
}

var schemas = sync.OnceValue(func() []*schema {
	out := make([]*schema, 0, len(measurementTypes))
	owner := make(map[string]reflect.Type)
	for _, m := range measurementTypes {
		s := newSchema(m)
		for _, name := range s.order {
			key := s.category + "." + name
			if other, dup := owner[key]; dup {
				panic(fmt.Sprintf("observations: signal %q is carried by both %s and %s", key, other, s.typ))
			}
			owner[key] = s.typ
		}
		out = append(out, s)
	}
	return out
})

func newSchema(m health.Measurement) *schema {
	s := &schema{typ: reflect.TypeOf(m), category: m.Category().String(), fields: make(map[string]int), gpuID: -1}
	// An accumulator fills refined signals in at evaluation; no observation feeds them.
	var refined []string
	if r, ok := m.(health.Refinable); ok {
		refined = r.RefinedSignals()
	}
	for i := range s.typ.NumField() {
		name, ok := signalName(s.typ.Field(i))
		if !ok || slices.Contains(refined, name) {
			continue
		}
		s.fields[name] = i
		s.order = append(s.order, name)
		if name == gpuIDField {
			s.gpuID = i
		}
	}
	switch {
	case s.gpuID >= 0:
		s.identity = identityGPU
	case s.has(infiniband.SignalIBDevice) && s.has(infiniband.SignalIBPort):
		s.identity = identityIBPort
	}
	return s
}

func schemaFor(m health.Measurement) *schema {
	for _, s := range schemas() {
		if s.typ == reflect.TypeOf(m) {
			return s
		}
	}
	panic(fmt.Sprintf("observations: %T is not a registered measurement type", m))
}

func (s *schema) has(field string) bool {
	_, ok := s.fields[field]
	return ok
}

// identityFields are the fields seeded from the target; a target that
// cannot be identified fails them along with the observed signal.
func (s *schema) identityFields() []string {
	switch s.identity {
	case identityGPU:
		return []string{gpuIDField}
	case identityIBPort:
		return []string{infiniband.SignalIBDevice, infiniband.SignalIBPort}
	}
	return nil
}

// schemaForField returns domain's measurement type carrying field, or nil.
func schemaForField(domain, field string) *schema {
	for _, s := range schemas() {
		if s.category == domain && s.has(field) {
			return s
		}
	}
	return nil
}

// neutralFields returns the <domain>.<field> signals whose unsupported
// NoValue leaves the field at its zero value: the catalog fields of the
// mapped signals marked unsupportedIsNeutral, which are the signals the
// toolkit's sensors treat as neutral. Other unsupported fields fail collection on replay.
var neutralFields = sync.OnceValue(func() map[string]bool {
	out := make(map[string]bool)
	for _, mapped := range mappings {
		if !mapped.unsupportedIsNeutral {
			continue
		}
		for _, field := range mapped.catalog {
			out[schemaFor(mapped.measurement).category+"."+field] = true
		}
	}
	return out
})

// feed is how one observation writes into a measurement.
type feed struct {
	schema           *schema
	apply            func(measurement any, o *observation.Observation) error
	unit             string
	unsupportedValue *observation.Value
	catalog          []string
	neutral          bool
	aggregated       bool
	// mapped marks a collect signal from the mapping table, which never
	// carries gpu_id itself, unlike the <domain>.<field> form.
	mapped bool
}

// resolve returns how current feeds a measurement, or false for a signal no
// measurement type reads.
func resolve(current *observation.Observation) (feed, bool) {
	if domain, field, ok := strings.Cut(current.GetSignalId(), "."); ok {
		if s := schemaForField(domain, field); s != nil {
			return feed{schema: s, catalog: []string{field}, neutral: neutralFields()[current.GetSignalId()]}, true
		}
	}
	for _, mapped := range mappings {
		if mapped.signal.ID() == current.GetSignalId() {
			return feed{
				schema:           schemaFor(mapped.measurement),
				apply:            mapped.apply,
				catalog:          mapped.catalog,
				unit:             mapped.unit,
				neutral:          mapped.unsupportedIsNeutral,
				aggregated:       mapped.aggregated,
				unsupportedValue: mapped.unsupportedValue,
				mapped:           true,
			}, true
		}
	}
	return feed{}, false
}

type entityKey struct {
	schema *schema
	id     health.EntityKey
}

// entity accumulates one measurement.
type entity struct {
	fed      map[string]bool
	errIndex map[string]int
	// idFromTarget holds the identity fields fed so far only by the target,
	// so an explicit observation of one is not a second feed.
	idFromTarget map[string]bool
	value        reflect.Value // addressable measurement struct
	unsupported  []string
	errs         []entityError
	// slot marks a GPU known only by a source-local slot; valued records
	// that some observation of it was not a collection error.
	slot   bool
	valued bool
}

type entityError struct {
	err    error
	fields []string
}

type builder struct {
	entities map[entityKey]*entity
	schemas  []*schema
	order    []entityKey
}

func (b *builder) add(current *observation.Observation, f feed) {
	key, label, targetErr := targetID(f.schema, current)
	e := b.entity(f.schema, key, label)
	if f.schema.gpuID >= 0 && current.GetTarget() != nil && gpuRef(current.GetTarget()).GetUuid() == "" {
		e.slot = true
	}
	e.valued = e.valued || current.GetCollectionError() == nil

	// Aggregated rows can share a field, so their failures without a GPU add
	// to it rather than repeating it.
	shared := f.aggregated && current.GetValue() == nil
	for _, field := range f.catalog {
		if e.fed[field] && !e.idFromTarget[field] && !shared {
			e.addError(fmt.Errorf("signal %q was observed more than once", current.GetSignalId()), f.catalog...)
			return
		}
	}
	for _, field := range f.catalog {
		e.fed[field] = true
		delete(e.idFromTarget, field)
	}

	switch {
	case targetErr != nil:
		e.addError(targetErr, append(f.schema.identityFields(), f.catalog...)...)
	case current.GetCollectionError() != nil:
		fields := f.catalog
		// A whole-source failure leaves every entity unidentified, so the
		// identity fields carry the same failure; reported as never observed
		// instead, they would hide a timeout behind a missing-data error.
		if f.mapped && current.GetTarget() == nil {
			identity := f.schema.identityFields()
			fields = append(identity, fields...)
			for _, field := range identity {
				e.fed[field] = true
			}
		}
		e.addError(collectionFailure(current.GetCollectionError()), fields...)
	case current.GetNoValue() != nil:
		if current.GetNoValue().GetReason() == observation.NoValueReasonNotSupported {
			if f.neutral {
				e.unsupported = append(e.unsupported, f.catalog...)
				return
			}
			if f.unsupportedValue != nil {
				reported := &observation.Observation{SignalId: current.GetSignalId(), Unit: current.Unit, Outcome: &observation.Observation_Value{Value: f.unsupportedValue}}
				if err := e.apply(f, reported); err != nil {
					e.addError(err, f.catalog...)
				}
				return
			}
		}
		e.addError(noValueFailure(current.GetSource(), current.GetNoValue()), f.catalog...)
	default:
		if err := e.apply(f, current); err != nil {
			e.addError(err, f.catalog...)
		}
	}
}

// targetID returns the entity an observation describes under s's identity
// and the label its measurement carries for it: gpu_id for a GPU,
// "<device>/<port>" or "<device>" for an InfiniBand port. The label is
// empty for a source-level observation, which names no entity. Xid
// observations follow [xidTargetID].
func targetID(s *schema, current *observation.Observation) (health.EntityKey, string, error) {
	if s.category == health.Xid.String() {
		return xidTargetID(current)
	}
	switch s.identity {
	case identityGPU:
		return gpuTargetID(current)
	case identityIBPort:
		return ibTargetID(current)
	}
	return health.NodeEntity(), "", nil
}

func gpuTargetID(current *observation.Observation) (health.EntityKey, string, error) {
	target := current.GetTarget()
	source := current.GetSource()
	if target == nil {
		if current.GetValue() != nil {
			return health.SourceEntity(source), "", fmt.Errorf("signal %q has no GPU target", current.GetSignalId())
		}
		return health.SourceEntity(source), "", nil
	}
	ref := gpuRef(target)
	if ref == nil {
		return health.SourceEntity(source), "", fmt.Errorf("signal %q does not identify a GPU target", current.GetSignalId())
	}
	if uuid := ref.GetUuid(); uuid != "" {
		return health.VerifiedEntity(uuid), uuid, nil
	}
	// A source-local slot keeps a failed UUID lookup attributable to one GPU,
	// but only within the source that numbered it: two sources' slot 0 are
	// not known to be the same GPU, so the slot is qualified by its source.
	slot := ref.GetSourceLocalId()
	key := health.ProvisionalEntity(source, slot)
	switch {
	case slot == "":
		return key, "", fmt.Errorf("signal %q has no GPU identifier", current.GetSignalId())
	case source == "":
		return key, "", fmt.Errorf("signal %q has source-local GPU %q but no source", current.GetSignalId(), slot)
	}
	return key, fmt.Sprintf("slot:%q/%q", source, slot), nil
}

// gpuRef returns the GPU target describes: an NVLink endpoint's or a
// process's GPU, or a pair's source GPU. It is nil for any other target.
func gpuRef(target *observation.ObservationTarget) *observation.GPURef {
	switch {
	case target.GetGpu() != nil:
		return target.GetGpu()
	case target.GetNvLinkEndpoint() != nil:
		return target.GetNvLinkEndpoint().GetGpu()
	case target.GetGpuPair() != nil:
		return target.GetGpuPair().GetSourceGpu()
	case target.GetGpuProcess() != nil:
		return target.GetGpuProcess().GetGpu()
	default:
		return nil
	}
}

// xidTargetID returns the entity an exported Xid observation's target names:
// a GPU by UUID or PCI address. A node target or no target is the measurement
// that names no GPU, from a clean or failed scan. The label is always empty,
// since an Xid measurement carries its gpu_id as a field.
func xidTargetID(current *observation.Observation) (health.EntityKey, string, error) {
	target := current.GetTarget()
	switch {
	case target == nil || target.GetNode() != nil:
		return health.NodeEntity(), "", nil
	case target.GetGpu().GetUuid() != "":
		return health.VerifiedEntity(target.GetGpu().GetUuid()), "", nil
	case target.GetPci() != nil:
		address, _, _ := strings.Cut(target.GetPci().GetAddress(), ".")
		return health.VerifiedEntity(address), "", nil
	}
	return health.SourceEntity(current.GetSource()), "", fmt.Errorf("signal %q does not identify an Xid GPU target", current.GetSignalId())
}

// ibTargetID keys a port by "<device>/<port>", or "<device>" for a
// device-scoped observation such as a failure listing a device's ports. An
// observation with no target is a failure of its whole source, so it is
// keyed by that source rather than merged with every other unnamed port.
func ibTargetID(current *observation.Observation) (health.EntityKey, string, error) {
	target := current.GetTarget()
	sourceKey := health.SourceEntity(current.GetSource())
	var name string
	switch {
	case target == nil:
		if current.GetValue() != nil {
			return sourceKey, "", fmt.Errorf("signal %q has no InfiniBand target", current.GetSignalId())
		}
		return sourceKey, "", nil
	case target.GetInfiniBandPort() != nil:
		name = target.GetInfiniBandPort().GetDevice().GetName()
		if name != "" {
			name = fmt.Sprintf("%s/%d", name, target.GetInfiniBandPort().GetPort())
		}
	case target.GetInfiniBandDevice() != nil:
		name = target.GetInfiniBandDevice().GetName()
	default:
		return sourceKey, "", fmt.Errorf("signal %q does not identify an InfiniBand port", current.GetSignalId())
	}
	if name == "" {
		return sourceKey, "", fmt.Errorf("signal %q has no InfiniBand device name", current.GetSignalId())
	}
	return health.VerifiedEntity(name), name, nil
}

func (b *builder) entity(s *schema, id health.EntityKey, label string) *entity {
	key := entityKey{schema: s, id: id}
	if e := b.entities[key]; e != nil {
		return e
	}
	e := &entity{value: reflect.New(s.typ).Elem(), fed: make(map[string]bool), errIndex: make(map[string]int), idFromTarget: make(map[string]bool)}
	switch s.identity {
	case identityGPU:
		// An Xid measurement's gpu_id comes from its own field: its target
		// may be a PCI address or the node, and it never takes the GPU
		// placeholder.
		if s.category == health.Xid.String() {
			break
		}
		if label != "" {
			e.value.Field(s.gpuID).SetString(label)
			e.seed(gpuIDField)
		} else {
			// Matches the toolkit sensors, which name a GPU they could not
			// identify after their domain.
			e.value.Field(s.gpuID).SetString(s.category)
		}
	case identityIBPort:
		// An unidentified port keeps an empty device, which EntityID omits.
		if label != "" {
			device, port, _ := strings.Cut(label, "/")
			e.value.Field(s.fields[infiniband.SignalIBDevice]).SetString(device)
			e.seed(infiniband.SignalIBDevice)
			if n, err := strconv.ParseInt(port, 10, 64); err == nil {
				e.value.Field(s.fields[infiniband.SignalIBPort]).SetInt(n)
			}
			e.seed(infiniband.SignalIBPort)
		}
	}
	b.entities[key] = e
	b.order = append(b.order, key)
	return e
}

// seed records an identity field filled from the target.
func (e *entity) seed(field string) {
	e.fed[field] = true
	e.idFromTarget[field] = true
}

// apply writes a value observation into the measurement.
func (e *entity) apply(f feed, current *observation.Observation) error {
	if f.unit != "" && current.GetUnit() != f.unit {
		return fmt.Errorf("signal %q has unit %q, expected %q", current.GetSignalId(), current.GetUnit(), f.unit)
	}
	if f.apply != nil {
		return f.apply(e.value.Addr().Interface(), current)
	}
	if len(f.catalog) != 1 {
		return fmt.Errorf("signal %q feeds %d fields and needs an apply function", current.GetSignalId(), len(f.catalog))
	}
	return setField(e.value.Field(f.schema.fields[f.catalog[0]]), current)
}

// setField assigns an observed value to a measurement field of a matching
// kind. A map, slice, or struct field reads a JSON string; an empty map or
// slice decodes as nil, its zero value, since export writes nil as empty.
func setField(field reflect.Value, current *observation.Observation) error {
	mismatch := fmt.Errorf("signal %q value %v does not fit a %s field", current.GetSignalId(), current.GetValue(), field.Type())
	switch kind := current.GetValue().GetKind().(type) {
	case *observation.Value_BoolValue:
		if field.Kind() != reflect.Bool {
			return mismatch
		}
		field.SetBool(kind.BoolValue)
	case *observation.Value_IntValue:
		switch {
		case field.CanInt() && !field.OverflowInt(kind.IntValue):
			field.SetInt(kind.IntValue)
		case field.CanUint() && kind.IntValue >= 0 && !field.OverflowUint(uint64(kind.IntValue)):
			field.SetUint(uint64(kind.IntValue))
		case field.CanFloat():
			field.SetFloat(float64(kind.IntValue))
		default:
			return mismatch
		}
	case *observation.Value_UintValue:
		switch {
		case field.CanUint() && !field.OverflowUint(kind.UintValue):
			field.SetUint(kind.UintValue)
		case field.CanInt() && kind.UintValue <= uint64(^uint64(0)>>1) && !field.OverflowInt(int64(kind.UintValue)):
			field.SetInt(int64(kind.UintValue))
		case field.CanFloat():
			field.SetFloat(float64(kind.UintValue))
		default:
			return mismatch
		}
	case *observation.Value_DoubleValue:
		if !field.CanFloat() {
			return mismatch
		}
		field.SetFloat(kind.DoubleValue)
	case *observation.Value_StringValue:
		switch field.Kind() {
		case reflect.String:
			field.SetString(kind.StringValue)
		case reflect.Map, reflect.Slice, reflect.Struct, reflect.Pointer:
			if err := json.Unmarshal([]byte(kind.StringValue), field.Addr().Interface()); err != nil {
				return fmt.Errorf("signal %q: decode %s: %w", current.GetSignalId(), field.Type(), err)
			}
			if (field.Kind() == reflect.Map || field.Kind() == reflect.Slice) && field.Len() == 0 {
				field.SetZero()
			}
		default:
			return mismatch
		}
	default:
		return mismatch
	}
	return nil
}

// addError records a failure, merging failures with the same message so a
// check reading several of the fields reports the cause once.
func (e *entity) addError(err error, fields ...string) {
	key := fmt.Sprintf("%t\x00%s", errors.Is(err, health.ErrCollectionTimeout), err.Error())
	if i, ok := e.errIndex[key]; ok {
		for _, field := range fields {
			if !slices.Contains(e.errs[i].fields, field) {
				e.errs[i].fields = append(e.errs[i].fields, field)
			}
		}
		return
	}
	e.errIndex[key] = len(e.errs)
	e.errs = append(e.errs, entityError{err: err, fields: slices.Clone(fields)})
}

// foldSourceFailures applies each per-GPU type's source-wide failures to every
// GPU known by UUID and drops the separate source-level measurement: a source
// that read no GPU read none of those. Several sources can feed one GPU's
// measurement, so otherwise the failed fields would read as missing on the
// GPUs another source did read, failing checks the failed source does not
// feed and hiding a timeout behind a missing-data error. With no verified GPU
// to carry them, each source-level measurement takes the other sources'
// failures instead, so a timeout of every source still recommends a retry.
// Slots keep their own failures, since their identity is source-local, and a
// source-level measurement stays when some field it failed reached no GPU,
// so the failure is never lost.
func (b *builder) foldSourceFailures() {
	for _, s := range b.schemas {
		if s.gpuID < 0 {
			continue
		}
		var sources, folded []entityKey
		var verified []*entity
		for _, key := range b.order {
			switch {
			case key.schema != s:
			case key.id.SourceLevel():
				sources = append(sources, key)
			case !key.id.Provisional() && !key.id.Unidentified():
				verified = append(verified, b.entities[key])
			}
		}
		for _, key := range sources {
			source := b.entities[key]
			if len(verified) == 0 {
				for _, other := range sources {
					if other != key {
						b.entities[other].inherit(source)
					}
				}
				continue
			}
			reached := make(map[string]bool)
			for _, e := range verified {
				for _, field := range e.inherit(source) {
					reached[field] = true
				}
			}
			if !slices.ContainsFunc(source.failedFields(), func(field string) bool { return !reached[field] }) {
				folded = append(folded, key)
				delete(b.entities, key)
			}
		}
		b.order = slices.DeleteFunc(b.order, func(key entityKey) bool { return slices.Contains(folded, key) })
	}
}

// failedFields lists the fields e's failures name, other than gpu_id.
func (e *entity) failedFields() []string {
	var fields []string
	for _, failure := range e.errs {
		fields = append(fields, slices.DeleteFunc(slices.Clone(failure.fields), func(field string) bool { return field == gpuIDField })...)
	}
	return fields
}

// inherit fails each field source failed that e has no observation for, with
// source's cause, and returns those fields.
func (e *entity) inherit(source *entity) []string {
	var inherited []string
	for _, failure := range source.errs {
		var fields []string
		for _, field := range failure.fields {
			if field != gpuIDField && !e.fed[field] {
				fields = append(fields, field)
			}
		}
		if len(fields) == 0 {
			continue
		}
		e.addError(failure.err, fields...)
		for _, field := range fields {
			e.fed[field] = true
		}
		inherited = append(inherited, fields...)
	}
	return inherited
}

func (b *builder) measurements() []health.Measurement {
	b.foldSourceFailures()
	keys := slices.Clone(b.order)
	slices.SortStableFunc(keys, func(x, y entityKey) int {
		if x.schema != y.schema {
			return slices.Index(b.schemas, x.schema) - slices.Index(b.schemas, y.schema)
		}
		return strings.Compare(x.id.String(), y.id.String())
	})

	out := make([]health.Measurement, 0, len(keys))
	for _, key := range keys {
		e := b.entities[key]
		var missing []string
		for _, field := range key.schema.order {
			if !e.fed[field] {
				missing = append(missing, field)
			}
		}
		if len(missing) > 0 {
			e.addError(errNoObservation, missing...)
		}
		// A slot that reported nothing but failures could not be read at all,
		// as when its handle failed, so gpu_id carries its first failure.
		if e.slot && !e.valued && len(e.errs) > 0 {
			e.errs[0].fields = append(e.errs[0].fields, gpuIDField)
		}

		ptr := e.value.Addr().Interface()
		if keyed, ok := ptr.(interface{ SetEntityKey(health.EntityKey) }); ok {
			keyed.SetEntityKey(key.id)
		}
		adder := ptr.(interface{ AddError(error, ...string) })
		for _, failure := range e.errs {
			adder.AddError(failure.err, failure.fields...)
		}
		if marker, ok := ptr.(interface{ MarkUnsupported(...string) }); ok && len(e.unsupported) > 0 {
			marker.MarkUnsupported(e.unsupported...)
		}
		out = append(out, e.value.Interface().(health.Measurement))
	}
	return out
}

// restoredError carries a collection failure's message and whether it was a
// timeout, which decides whether evaluation recommends a retry.
type restoredError struct {
	msg     string
	timeout bool
}

func (e restoredError) Error() string { return e.msg }

func (e restoredError) Is(target error) bool {
	return e.timeout && target == health.ErrCollectionTimeout
}

// collectionFailure turns a CollectionError back into a measurement error.
// A failure FromMeasurements exported carries the original message as its
// detail, so it is restored verbatim; any other names its source.
func collectionFailure(failure *observation.CollectionError) error {
	timeout := failure.GetCategory() == observation.CollectionErrorCategoryTimeout
	if strings.HasPrefix(failure.GetSource(), toolkitSourcePrefix) && failure.GetOperation() == exportOperation && failure.GetDetail() != "" {
		return restoredError{msg: failure.GetDetail(), timeout: timeout}
	}
	msg := fmt.Sprintf("%s operation %q failed with %s", failure.GetSource(), failure.GetOperation(), failure.GetCategory())
	if failure.GetSourceError() != "" {
		msg += fmt.Sprintf(" (%s)", failure.GetSourceError())
	}
	if failure.GetDetail() != "" {
		msg += ": " + failure.GetDetail()
	}
	return restoredError{msg: msg, timeout: timeout}
}

// firstFailure returns the first non-timeout failure, else the first
// timeout, else nil.
func firstFailure(obs []*observation.Observation) error {
	var timeout error
	for _, o := range obs {
		var err error
		switch {
		case o.GetCollectionError() != nil:
			err = collectionFailure(o.GetCollectionError())
		case o.GetNoValue() != nil:
			err = noValueFailure(o.GetSource(), o.GetNoValue())
		default:
			continue
		}
		if !errors.Is(err, health.ErrCollectionTimeout) {
			return err
		}
		if timeout == nil {
			timeout = err
		}
	}
	return timeout
}

func noValueFailure(source string, noValue *observation.NoValue) error {
	detail := fmt.Sprintf("%s returned no value (%s)", source, noValue.GetReason())
	if noValue.GetSourceStatus() != "" {
		detail += fmt.Sprintf(" (%s)", noValue.GetSourceStatus())
	}
	if noValue.GetDetail() != "" {
		detail += ": " + noValue.GetDetail()
	}
	return errors.New(detail)
}
