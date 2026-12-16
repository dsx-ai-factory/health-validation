// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package xid defines the measurement type for NVRM Xid errors parsed
// from the system journal. Xid errors are GPU faults the NVIDIA driver
// logs to the kernel ring buffer / syslog; a sensor collects them and
// the catalog evaluates each GPU's events against the Xid checks.
package xid

import (
	"slices"

	"github.com/dsx-ai-factory/health-validation/catalog/health"
)

// Xid signal field names. These are the keys used in CEL rule
// expressions and must match the RequiredSignals declared in checks
// that consume Xid measurements.
const (
	SignalGPUID                   = "gpu_id"
	SignalPCIAddress              = "pci_address"
	SignalEvents                  = "events"
	SignalXidCounts               = "xid_counts"
	SignalFatalXidCounts          = "fatal_xid_counts"
	SignalSubXidCodeCounts        = "sub_xid_code_counts"
	SignalUnknownXidCounts        = "unknown_xid_counts"
	SignalInformationalXidCounts  = "informational_xid_counts"
	SignalRecoveryActionCounts    = "recovery_action_counts"
	SignalNVLink5ResolutionCounts = "nvlink5_resolution_counts"
	SignalSince                   = "since"
	SignalEventCount              = "event_count"
	// SignalHopperNVLinkErrorCounts counts Xid 74 reports per register
	// group, decoded from the event messages with the H100/H200 register
	// layout. On A100 the check reads only total.
	SignalHopperNVLinkErrorCounts = "hopper_nvlink_error_counts"
	// SignalHopperNVLinkECCCounts counts ECC/parity reports per link on this GPU
	// using the H100/H200 register layout. Each report counts once per link,
	// regardless of matching bits or duplicate link tuples. A100 ignores it.
	SignalHopperNVLinkECCCounts = "hopper_nvlink_ecc_counts"
	// SignalHopperNVLinkRecurringCounts counts reports with repeat-class bits
	// per link on this GPU, the same way. A100 ignores it.
	SignalHopperNVLinkRecurringCounts = "hopper_nvlink_recurring_counts"
)

var measurementSignals = []string{
	SignalGPUID,
	SignalPCIAddress,
	SignalEvents,
	SignalXidCounts,
	SignalFatalXidCounts,
	SignalSubXidCodeCounts,
	SignalUnknownXidCounts,
	SignalInformationalXidCounts,
	SignalRecoveryActionCounts,
	SignalHopperNVLinkErrorCounts,
	SignalHopperNVLinkECCCounts,
	SignalHopperNVLinkRecurringCounts,
	SignalNVLink5ResolutionCounts,
	SignalSince,
	SignalEventCount,
}

// MeasurementSignals lists every signal an XidMeasurement carries.
// Sensors pass it as the failedSignals argument when they cannot query
// the journal at all, telling the catalog that no signal is
// trustworthy for this measurement.
// The returned slice is a copy.
func MeasurementSignals() []string { return slices.Clone(measurementSignals) }

// XidEvent is a single parsed "NVRM: Xid …" log line. Message is the
// line from its "NVRM: Xid" marker onward, as the driver logged it. Pid
// and ProcessName are populated only when the driver attributed the
// fault to a process; some Xid lines carry neither. NVLink5 is populated
// only for the NVLink5/NVSwitch fault family (Xid 144-150), which
// carries a sub-component and severity instead of pid/name. GPC, TPC,
// and SM are the graphics unit an Xid 13 exception names, all nil when
// the line does not name one. Sequence is the line's position in its
// source scan, counting from 1, so events can be put in log order; zero
// means the source did not say.
//
// Count and LastSequence are set only in verdict output, where identical
// events are grouped (see [XidMeasurement.ScopeObservedValues]); a
// measurement holds one event per line and leaves them zero. Every field
// but Sequence is parsed from the line, so a group loses no detail
// except its lines' positions: it keeps the earliest in Sequence and the
// latest in LastSequence, so a consumer can tell whether its lines came
// before, after, or on both sides of another event. LastSequence is set
// only when the group's lines have more than one position.
type XidEvent struct {
	NVLink5        *NVLink5Detail  `json:"nvlink5,omitempty"`
	RecoveryAction *RecoveryAction `json:"recovery_action,omitempty"`
	GPC            *int64          `json:"gpc,omitempty"`
	TPC            *int64          `json:"tpc,omitempty"`
	SM             *int64          `json:"sm,omitempty"`
	ProcessName    string          `json:"process_name"`
	PCIAddress     string          `json:"pci_address"`
	Message        string          `json:"message"`
	XidCode        int64           `json:"xid_code"`
	Pid            int64           `json:"pid"`
	Count          int64           `json:"count,omitempty"`
	Sequence       int64           `json:"sequence,omitempty"`
	LastSequence   int64           `json:"last_sequence,omitempty"`
}

// RecoveryAction is the transition an Xid 154 line reports: the driver
// announcing that the recovery action it wants for a GPU has changed.
//
// Like [NVLink5Detail], every field is taken verbatim from the log
// line rather than interpreted. NVRM prints both a raw code and the
// name it expands to, e.g.
//
//	NVRM: Xid (PCI:0019:01:00): 154, GPU recovery action changed from 0x0 (None) to 0x4 (Drain and Reset)
//
// An Xid 154 does not describe a fault of its own; it reports the
// recovery action the driver now wants for the GPU after some *other*
// Xid. The codes are the driver's recovery-action enum (0x0 None, 0x1
// GPU reset, 0x4 Drain and Reset, and so on), and the name is the
// driver's display text for it, which differs between driver releases
// for the same code. Both are kept so a code this catalog does not map
// still surfaces something readable.
type RecoveryAction struct {
	FromCode string `json:"from_code"`
	FromName string `json:"from_name"`
	ToCode   string `json:"to_code"`
	ToName   string `json:"to_name"`
}

// NVLink5Detail carries the extended fields NVRM logs for the
// NVLink5/NVSwitch fault family (Xid 144-150, Blackwell and Rubin) instead
// of the pid/name pair other Xid codes use.
//
// Every field here is directly available from the log line: IntrInfo,
// ErrorStatus, and DebugData are the raw hex strings NVRM prints; Fatal
// and SubComponent are literal text in the log line (not
// register-decoded). Anything read out of the registers, such as
// [XidEvent.SubXidCode], is derived in this package. Deciding what a given
// (code, SubComponent, ErrorStatus/IntrInfo) combination means —
// NVIDIA's documented resolution/investigation guidance — requires
// NVIDIA's Xid 144-150 decode table and the host's driver era, which is
// catalog knowledge the gpu_xid_144..gpu_xid_150 checks apply through
// the nvlink5_resolution_counts signal.
type NVLink5Detail struct {
	SubComponent string   `json:"sub_component"`
	IntrInfo     string   `json:"intr_info,omitempty"`
	ErrorStatus  string   `json:"error_status,omitempty"`
	DebugData    []string `json:"debug_data,omitempty"`
	Link         int64    `json:"link"`
	Fatal        bool     `json:"fatal"`
	LinkFatal    bool     `json:"link_fatal,omitempty"`
}

// XidMeasurement holds the Xid events one GPU logged in the window
// described by Since, so its counts and events are that GPU's. A window
// with no Xid events yields one measurement with no GPU identity, so every
// check runs and can report PASS.
//
// XidCounts maps each Xid code to the number of times it occurred and
// is the headline signal for catalog rules (e.g. xid_counts[79] > 0).
// FatalXidCounts is the same shape, but counts only occurrences NVRM
// itself marked Fatal; today that is populated exclusively by the
// NVLink5 family (Xid 144-150) since no other Xid code's log line
// carries a fatal/nonfatal distinction. Events preserves the full
// per-occurrence detail — process name, PCI address, pid, and (for
// 144-150) NVLink5 — for message interpolation and richer rules.
//
// The derived fields say what the events mean, such as which fault
// subtype each is. Sensors leave them empty; the catalog's [Accumulator]
// fills them in before checks run, so every source of Xid events is
// interpreted the same way.
type XidMeasurement struct {
	XidCounts      map[int64]int64 `json:"xid_counts"`
	FatalXidCounts map[int64]int64 `json:"fatal_xid_counts"`
	// Derived; see [Accumulator].
	SubXidCodeCounts            map[string]int64 `json:"sub_xid_code_counts,omitempty"`
	RecoveryActionCounts        map[string]int64 `json:"recovery_action_counts,omitempty"`
	NVLink5ResolutionCounts     map[string]int64 `json:"nvlink5_resolution_counts,omitempty"`
	UnknownXidCounts            map[int64]int64  `json:"unknown_xid_counts,omitempty"`
	InformationalXidCounts      map[int64]int64  `json:"informational_xid_counts,omitempty"`
	HopperNVLinkErrorCounts     map[string]int64 `json:"hopper_nvlink_error_counts,omitempty"`
	HopperNVLinkECCCounts       map[int64]int64  `json:"hopper_nvlink_ecc_counts,omitempty"`
	HopperNVLinkRecurringCounts map[int64]int64  `json:"hopper_nvlink_recurring_counts,omitempty"`
	// coverage is set by the [Accumulator] that refined the measurement.
	coverage coverage
	// GPUID is the GPU's UUID as NVML reports it, empty when the PCI
	// address did not resolve to one.
	GPUID string `json:"gpu_id"`
	// PCIAddress is the GPU's address as its Xid lines print it, such as
	// 0000:89:00. It is empty when the measurement names no GPU.
	PCIAddress string     `json:"pci_address"`
	Since      string     `json:"since"`
	Events     []XidEvent `json:"events"`
	errors     []health.ErroredMeasurement
	EventCount int64 `json:"event_count"`
}

// ErroredXid returns an XidMeasurement marked errored for a whole-query
// failure (the journal could not be read at all). Pass
// [MeasurementSignals]… for failedSignals so every Xid check that
// applies fails Critical rather than running CEL against an empty
// measurement. since records the window that was attempted.
func ErroredXid(since string, err error, failedSignals ...string) XidMeasurement {
	if len(failedSignals) == 0 {
		failedSignals = measurementSignals
	}
	m := XidMeasurement{Since: since}
	m.AddError(err, failedSignals...)
	return m
}

// AddError appends one collection-failure entry to the measurement.
// err must be non-nil and is surfaced in the resulting verdict's
// message via its Error() string.
func (m *XidMeasurement) AddError(err error, failedSignals ...string) {
	m.errors = append(m.errors, health.NewErroredMeasurement(err, failedSignals...))
}

// Category implements [health.Measurement].
func (XidMeasurement) Category() health.Category { return health.Xid }

// Errors implements [health.Measurement].
func (m XidMeasurement) Errors() []health.ErroredMeasurement { return m.errors }

// EntityID implements [health.EntityIdentifier], so a failing check names the
// GPU: its UUID, or its PCI address when no UUID resolved.
func (m XidMeasurement) EntityID() string {
	if m.GPUID != "" {
		return m.GPUID
	}
	return m.PCIAddress
}

// EntityKey implements [health.EntityKeyed]. A measurement that names no GPU,
// from a clean or failed scan, describes the node.
func (m XidMeasurement) EntityKey() health.EntityKey {
	if id := m.EntityID(); id != "" {
		return health.VerifiedEntity(id)
	}
	return health.NodeEntity()
}
