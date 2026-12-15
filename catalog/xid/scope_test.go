// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package xid_test

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/dsx-ai-factory/health-validation/catalog/internal/scope"
	"github.com/dsx-ai-factory/health-validation/catalog/xid"
)

func scopeInput() map[string]any {
	event := xid.XidEvent{PCIAddress: "0000:89:00", XidCode: 13, Message: "NVRM: Xid (PCI:0000:89:00): 13, x"}
	return map[string]any{
		xid.SignalEvents:           []xid.XidEvent{event, event, {PCIAddress: "0000:8a:00", XidCode: 48}},
		xid.SignalXidCounts:        map[int64]int64{13: 2, 48: 1},
		xid.SignalFatalXidCounts:   map[int64]int64{48: 1},
		xid.SignalSubXidCodeCounts: map[string]int64{"149.4": 1},
		xid.SignalSince:            "boot",
	}
}

// TestScopeLeavesInputUnchanged guards the values rules evaluate against:
// a verdict's observed values share them, so scoping must copy.
func TestScopeLeavesInputUnchanged(t *testing.T) {
	observed := scopeInput()
	before, err := json.Marshal(observed)
	if err != nil {
		t.Fatal(err)
	}
	for _, checkID := range []string{"gpu_xid_13", "gpu_xid_149_4"} {
		xid.XidMeasurement{}.ScopeObservedValues(scope.Request{CheckID: checkID, Observed: observed})
		after, err := json.Marshal(observed)
		if err != nil {
			t.Fatal(err)
		}
		if string(after) != string(before) {
			t.Errorf("scoping for %s changed its input:\n%s\nwant\n%s", checkID, after, before)
		}
	}
}

// TestScopeLeavesUnknownChecksUnscoped covers a custom Xid check: the
// measurement does not know what it judges, so it reports everything.
func TestScopeLeavesUnknownChecksUnscoped(t *testing.T) {
	observed := scopeInput()
	want, err := json.Marshal(observed)
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(xid.XidMeasurement{}.ScopeObservedValues(scope.Request{CheckID: "my_xid_79_burst", Observed: observed}))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Errorf("custom check observed values =\n%s\nwant\n%s", got, want)
	}
}

// TestScopeGroupsOnlyEventsWithMessages checks that identical lines are
// merged but events without a message, which cannot be told apart by it,
// each stay separate.
func TestScopeGroupsOnlyEventsWithMessages(t *testing.T) {
	line := xid.XidEvent{PCIAddress: "0000:89:00", XidCode: 13, Message: "NVRM: Xid (PCI:0000:89:00): 13, x"}
	observed := map[string]any{xid.SignalEvents: []xid.XidEvent{
		line,
		{PCIAddress: "0000:89:00", XidCode: 13},
		line,
		{PCIAddress: "0000:8a:00", XidCode: 13},
	}}
	got := xid.XidMeasurement{}.ScopeObservedValues(scope.Request{CheckID: "gpu_xid_13", Observed: observed})[xid.SignalEvents].([]xid.XidEvent)
	var counts []int64
	for _, e := range got {
		counts = append(counts, e.Count)
	}
	if want := []int64{2, 1, 1}; !slices.Equal(counts, want) {
		t.Errorf("event counts = %v, want %v", counts, want)
	}
}

// TestScopeGroupKeepsSequenceRange checks that grouping identical lines
// keeps where the group starts and ends, so a consumer can still place
// it against another event, such as an Xid 154 logged between its lines.
func TestScopeGroupKeepsSequenceRange(t *testing.T) {
	dbe := "NVRM: Xid (PCI:0000:89:00): 48, pid=1, name=app, An uncorrectable double bit error (DBE) has been detected on GPU in the framebuffer at partition 0, subpartition 0."
	line := func(sequence int64) xid.XidEvent {
		return xid.XidEvent{PCIAddress: "0000:89:00", XidCode: 48, Message: dbe, Sequence: sequence}
	}
	recovery := xid.XidEvent{PCIAddress: "0000:89:00", XidCode: 154, Message: "NVRM: Xid (PCI:0000:89:00): 154, GPU recovery action changed from 0x1 (GPU Reset Required) to 0x0 (None)", Sequence: 2}

	tests := []struct {
		name               string
		events             []xid.XidEvent
		wantCount          int64
		wantFirst, wantEnd int64
	}{
		{"one line", []xid.XidEvent{line(1), recovery}, 1, 1, 0},
		{"lines on both sides of another event", []xid.XidEvent{line(1), recovery, line(3)}, 2, 1, 3},
		{"three lines", []xid.XidEvent{line(1), recovery, line(3), line(4)}, 3, 1, 4},
		{"delivered out of order", []xid.XidEvent{line(5), recovery, line(1)}, 2, 1, 5},
		{"no positions", []xid.XidEvent{line(0), line(0)}, 2, 0, 0},
		{"first line has no position", []xid.XidEvent{line(0), line(4), line(2)}, 3, 2, 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			observed := map[string]any{xid.SignalEvents: tt.events}
			got := xid.XidMeasurement{}.ScopeObservedValues(scope.Request{CheckID: "gpu_xid_48", Observed: observed})[xid.SignalEvents].([]xid.XidEvent)
			if len(got) != 1 {
				t.Fatalf("got %d events, want 1: %+v", len(got), got)
			}
			e := got[0]
			if e.Count != tt.wantCount || e.Sequence != tt.wantFirst || e.LastSequence != tt.wantEnd {
				t.Errorf("count, sequence, last_sequence = %d, %d, %d, want %d, %d, %d",
					e.Count, e.Sequence, e.LastSequence, tt.wantCount, tt.wantFirst, tt.wantEnd)
			}
			// last_sequence is on the wire only for a range of positions.
			b, err := json.Marshal(e)
			if err != nil {
				t.Fatal(err)
			}
			var wire map[string]any
			if err := json.Unmarshal(b, &wire); err != nil {
				t.Fatal(err)
			}
			if _, ok := wire["last_sequence"]; ok != (tt.wantEnd != 0) {
				t.Errorf("event JSON = %s, want last_sequence present: %t", b, tt.wantEnd != 0)
			}
		})
	}
}
