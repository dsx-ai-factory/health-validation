// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package xid

import (
	"slices"
	"strconv"
	"strings"

	"github.com/dsx-ai-factory/health-validation/catalog/internal/scope"
)

// ScopeObservedValues implements [scope.Scoper]: a check from [Checks], or
// a consumer's check with [Accumulator.CoveredCodes], reports only its own
// events, grouped, and count entries. The catch-all checks report the codes
// no other check covers. Any other check reports every code.
func (m XidMeasurement) ScopeObservedValues(req scope.Request) map[string]any {
	switch req.CheckID {
	case unknownCheckID:
		return checkScope{rest: m.coverage.isUnknown}.apply(req.Observed)
	case informationalCheckID:
		return checkScope{rest: m.coverage.isInformational}.apply(req.Observed)
	}
	if s, ok := checkScopes[req.CheckID]; ok {
		return s.apply(req.Observed)
	}
	if codes, ok := m.coverage[req.CheckID]; ok {
		return checkScope{rest: func(code int64) bool { return slices.Contains(codes, code) }}.apply(req.Observed)
	}
	return req.Observed
}

// checkScope is what one check from [Checks] judges: an Xid code, an
// NVLink5 fault subtype such as "149.4" (see [XidEvent.SubXidCode]), or, for
// a catch-all check, every code rest accepts.
type checkScope struct {
	rest func(code int64) bool // set for a catch-all check
	sub  string                // set for a sub-code check
	code int64                 // set for a code check
}

// checkScopes maps each check [Checks] builds to its scope, from the same
// tables and ID functions as the checks.
var checkScopes = func() map[string]checkScope {
	out := map[string]checkScope{}
	addCode := func(code int64) { out[codeCheckID(code)] = checkScope{code: code} }
	for _, c := range criticalXids {
		addCode(c.code)
	}
	for _, c := range nvlink5Xids {
		addCode(c.code)
	}
	for _, class := range warningClasses {
		for _, code := range class.codes {
			addCode(code)
		}
	}
	addCode(45)
	addCode(74)
	addCode(154)
	for _, c := range nvlink5SubXidCodes {
		out[subXidCodeCheckID(c.subXidCode)] = checkScope{sub: c.subXidCode}
	}
	return out
}()

// keep reports whether e is one of the check's own events. A sub-code
// check keeps the events sub_xid_code_counts counts under its subtype.
func (s checkScope) keep(e XidEvent) bool {
	if s.rest != nil {
		return s.rest(e.XidCode)
	}
	if s.sub == "" {
		return e.XidCode == s.code
	}
	sub, ok := e.SubXidCode()
	return ok && sub == s.sub && hasSubXidCodeChecks(e.XidCode, e.NVLink5.SubComponent)
}

// apply returns a narrowed copy, because observed is shared with the rules.
func (s checkScope) apply(observed map[string]any) map[string]any {
	out := make(map[string]any, len(observed))
	for name, value := range observed {
		switch v := value.(type) {
		case []XidEvent:
			if name == SignalEvents {
				value = groupEvents(v, s.keep)
			}
		case map[int64]int64:
			if s.rest != nil {
				if name == SignalXidCounts || name == SignalFatalXidCounts || name == SignalUnknownXidCounts || name == SignalInformationalXidCounts {
					value = onlyWhere(v, s.rest)
				}
			} else if s.sub == "" && (name == SignalXidCounts || name == SignalFatalXidCounts) {
				value = onlyKey(v, s.code)
			}
		case map[string]int64:
			switch {
			case s.rest == nil && s.sub != "" && name == SignalSubXidCodeCounts:
				value = onlyKey(v, s.sub)
			case s.sub == "" && name == SignalNVLink5ResolutionCounts:
				value = onlyResolutionsWhere(v, s.ownsCode)
			}
		}
		out[name] = value
	}
	return out
}

// groupEvents merges events with the same message, since every field but
// Sequence is parsed from the line, and counts them in Count. A group
// keeps its earliest Sequence and records its latest in LastSequence,
// whatever order the events arrive in.
func groupEvents(events []XidEvent, keep func(XidEvent) bool) []XidEvent {
	var out []XidEvent
	index := map[string]int{} // message -> its event in out
	for _, e := range events {
		if !keep(e) {
			continue
		}
		if i, ok := index[e.Message]; ok {
			out[i].Count++
			out[i].widenSequence(e.Sequence)
			continue
		}
		e.Count = 1
		// shortcut: events without a message are never merged; group by the other fields if outside producers omit it.
		if e.Message != "" {
			index[e.Message] = len(out)
		}
		out = append(out, e)
	}
	return out
}

// widenSequence extends a group's position range to take in one more
// line's Sequence. A line with no position (zero) leaves it unchanged.
func (e *XidEvent) widenSequence(s int64) {
	if s <= 0 {
		return
	}
	if e.Sequence <= 0 {
		e.Sequence = s
		return
	}
	last := max(e.LastSequence, e.Sequence, s)
	e.Sequence = min(e.Sequence, s)
	if last > e.Sequence {
		e.LastSequence = last
	}
}

// onlyKey returns nil when counts has no key, as a measurement with no events does.
func onlyKey[K comparable](counts map[K]int64, key K) map[K]int64 {
	n, ok := counts[key]
	if !ok {
		return nil
	}
	return map[K]int64{key: n}
}

// ownsCode reports whether code is one the check judges.
func (s checkScope) ownsCode(code int64) bool {
	if s.rest != nil {
		return s.rest(code)
	}
	return code == s.code
}

// onlyResolutionsWhere keeps the "<code>.<bucket>" keys of
// nvlink5_resolution_counts whose code keep accepts, or nil for none.
func onlyResolutionsWhere(counts map[string]int64, keep func(int64) bool) map[string]int64 {
	var out map[string]int64
	for key, n := range counts {
		prefix, _, ok := strings.Cut(key, ".")
		code, err := strconv.ParseInt(prefix, 10, 64)
		if !ok || err != nil || !keep(code) {
			continue
		}
		if out == nil {
			out = map[string]int64{}
		}
		out[key] = n
	}
	return out
}

// onlyWhere is [onlyKey] for every key keep accepts.
func onlyWhere(counts map[int64]int64, keep func(int64) bool) map[int64]int64 {
	var out map[int64]int64
	for k, n := range counts {
		if keep(k) {
			if out == nil {
				out = map[int64]int64{}
			}
			out[k] = n
		}
	}
	return out
}
