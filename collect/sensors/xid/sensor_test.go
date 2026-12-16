// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package xid

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/dsx-ai-factory/health-validation/collect"
	"github.com/dsx-ai-factory/health-validation/collect/observation"
	xidsignals "github.com/dsx-ai-factory/health-validation/collect/signals/xid"
	"github.com/dsx-ai-factory/health-validation/collect/source/journal"
	"github.com/stretchr/testify/require"
)

const bootID = "0123456789abcdef0123456789abcdef"

var (
	entryTime = time.Date(2026, 10, 1, 12, 0, 0, 123456000, time.UTC)
	scanTime  = entryTime.Add(24 * time.Hour)
)

func entryLine(cursor string, at time.Time, message string) string {
	return fmt.Sprintf(`{"__CURSOR":%q,"__REALTIME_TIMESTAMP":"%d","_BOOT_ID":%q,"MESSAGE":%q}`+"\n", cursor, at.UnixMicro(), bootID, message)
}

func unixAt(seconds int64) *time.Time {
	value := time.Unix(seconds, 0)
	return &value
}

func gpuStarts(seconds map[string]int64) map[string]time.Time {
	if seconds == nil {
		return nil
	}
	starts := make(map[string]time.Time, len(seconds))
	for address, value := range seconds {
		starts[address] = time.Unix(value, 0)
	}
	return starts
}

func lines(stdout string) journal.Runner {
	return failing(stdout, "", nil)
}

func failing(stdout, stderr string, err error) journal.Runner {
	return func(_ context.Context, _ []string, out, errOut io.Writer) error {
		_, _ = io.WriteString(out, stdout)
		_, _ = io.WriteString(errOut, stderr)
		return err
	}
}

func exitError(t *testing.T) error {
	t.Helper()
	err := exec.Command("false").Run()
	require.Error(t, err)
	return err
}

func measure(t *testing.T, ctx context.Context, run journal.Runner, opts ...collect.OpOption) *observation.ObservationBatch {
	t.Helper()
	cycle, err := collect.NewCycle("cycle-1", scanTime)
	require.NoError(t, err)
	batch, err := New(journal.New(run)).Measure(ctx, append([]collect.OpOption{collect.WithCycle(cycle)}, opts...)...)
	require.NoError(t, err)
	require.Equal(t, "cycle-1", batch.GetCollectionId())
	require.NoError(t, observation.ValidateBatch(batch))
	for _, o := range batch.GetObservations() {
		require.Equal(t, ID, o.GetSource())
	}
	return batch
}

// keyed indexes observations by signal and journal cursor ("" when the
// observation has no journal-entry target).
func keyed(t *testing.T, batch *observation.ObservationBatch) map[string]*observation.Observation {
	t.Helper()
	out := map[string]*observation.Observation{}
	for _, o := range batch.GetObservations() {
		key := o.GetSignalId() + "|" + o.GetTarget().GetJournalEntry().GetCursor()
		require.NotContains(t, out, key)
		out[key] = o
	}
	return out
}

func requireScanFailure(t *testing.T, batch *observation.ObservationBatch, selected int, category observation.CollectionErrorCategory) {
	t.Helper()
	require.Len(t, batch.GetObservations(), selected)
	for _, o := range batch.GetObservations() {
		require.Nil(t, o.GetTarget(), o.GetSignalId())
		require.Equal(t, category, o.GetCollectionError().GetCategory(), o.GetSignalId())
		detail := o.GetCollectionError().GetDetail()
		require.True(t, utf8.ValidString(detail))
	}
}

func TestMeasureEmitsEventsAndMarker(t *testing.T) {
	stdout := entryLine("c1", entryTime, "usb 1-1: new device") +
		entryLine("c2", entryTime, "NVRM: Xid (PCI:0000:01:00): 79, pid=1234, name=python3, GPU has fallen off the bus.") +
		entryLine("c3", entryTime.Add(time.Second), "NVRM: Xid (PCI:0000:01:00): 79, pid=1234, name=python3, GPU has fallen off the bus.") +
		entryLine("c4", entryTime, "NVRM: Xid (PCI:0018:01:00): 149, NETIR_LINK_EVT Fatal XC0 i0 Link 08 (0x004505c6 0x00000000 0x00000001 0x00000002)") +
		entryLine("c5", entryTime, "NVRM: Xid (PCI:0000:01:00): 154, GPU recovery action changed from 0x0 (None) to 0x1 (GPU Reset Required)") +
		entryLine("c6", entryTime, "NVRM: Xid (PCI:0000:85:00): 13, Graphics SM Global Exception on (GPC 10, TPC 5, SM 0): Multiple Warp Errors")
	got := keyed(t, measure(t, context.Background(), lines(stdout)))

	for _, cursor := range []string{"c2", "c3"} {
		code := got[xidsignals.Code.ID()+"|"+cursor]
		require.NotNil(t, code, cursor)
		require.Equal(t, int64(79), code.GetValue().GetIntValue())
		require.Equal(t, bootID, code.GetTarget().GetJournalEntry().GetBootId())
		require.Equal(t, "0000:01:00", got[xidsignals.PCIAddress.ID()+"|"+cursor].GetValue().GetStringValue())
		require.Equal(t, int64(1234), got[xidsignals.PID.ID()+"|"+cursor].GetValue().GetIntValue())
		require.Equal(t, "python3", got[xidsignals.ProcessName.ID()+"|"+cursor].GetValue().GetStringValue())
		require.Equal(t, "NVRM: Xid (PCI:0000:01:00): 79, pid=1234, name=python3, GPU has fallen off the bus.",
			got[xidsignals.Message.ID()+"|"+cursor].GetValue().GetStringValue())
	}
	for _, key := range []string{xidsignals.Code.ID() + "|c2", xidsignals.Code.ID() + "|c3", xidsignals.ScanWindow.ID() + "|"} {
		require.Equal(t, scanTime, got[key].GetObservedAt().AsTime(), key)
	}

	require.Equal(t, "NETIR_LINK_EVT", got[xidsignals.NVLink5SubComponent.ID()+"|c4"].GetValue().GetStringValue())
	require.True(t, got[xidsignals.NVLink5Fatal.ID()+"|c4"].GetValue().GetBoolValue())
	require.Equal(t, int64(8), got[xidsignals.NVLink5Link.ID()+"|c4"].GetValue().GetIntValue())
	require.Equal(t, "0x004505c6", got[xidsignals.NVLink5IntrInfo.ID()+"|c4"].GetValue().GetStringValue())
	require.Equal(t, "0x00000000", got[xidsignals.NVLink5ErrorStatus.ID()+"|c4"].GetValue().GetStringValue())
	require.Equal(t, "0x00000001 0x00000002", got[xidsignals.NVLink5DebugData.ID()+"|c4"].GetValue().GetStringValue())
	require.NotContains(t, got, xidsignals.PID.ID()+"|c4")

	require.Equal(t, int64(5), got[xidsignals.Sequence.ID()+"|c5"].GetValue().GetIntValue())
	require.Equal(t, "0x0", got[xidsignals.RecoveryActionFromCode.ID()+"|c5"].GetValue().GetStringValue())
	require.Equal(t, "None", got[xidsignals.RecoveryActionFromName.ID()+"|c5"].GetValue().GetStringValue())
	require.Equal(t, "0x1", got[xidsignals.RecoveryActionToCode.ID()+"|c5"].GetValue().GetStringValue())
	require.Equal(t, "GPU Reset Required", got[xidsignals.RecoveryActionToName.ID()+"|c5"].GetValue().GetStringValue())

	require.Equal(t, int64(10), got[xidsignals.GPC.ID()+"|c6"].GetValue().GetIntValue())
	require.Equal(t, int64(5), got[xidsignals.TPC.ID()+"|c6"].GetValue().GetIntValue())
	require.Equal(t, int64(0), got[xidsignals.SM.ID()+"|c6"].GetValue().GetIntValue())
	require.NotContains(t, got, xidsignals.PID.ID()+"|c6")
	require.NotContains(t, got, xidsignals.GPC.ID()+"|c2")

	marker := got[xidsignals.ScanWindow.ID()+"|"]
	require.NotNil(t, marker)
	require.Equal(t, xidsignals.WindowBoot, marker.GetValue().GetStringValue())
	require.NotNil(t, marker.GetTarget().GetNode())

	units := map[string]*string{}
	for _, definition := range xidsignals.All() {
		units[definition.ID()] = definition.Unit()
	}
	for key, o := range got {
		require.Equal(t, units[o.GetSignalId()], o.Unit, key)
	}
	require.Equal(t, "NVRM: Xid (PCI:0000:85:00): 13, Graphics SM Global Exception on (GPC 10, TPC 5, SM 0): Multiple Warp Errors",
		got[xidsignals.Message.ID()+"|c6"].GetValue().GetStringValue())
	require.Len(t, got, 2*5+7+3+4+6+3+1+5)
}

func TestMeasureNVLink5WithUnknownPID(t *testing.T) {
	message := "NVRM: Xid (PCI:0018:01:00): 149, pid='<unknown>', name=python3, NETIR_LINK_EVT Fatal XC0 i0 Link 08 (0x004505c6 0x00000000 0x00000001)"
	got := keyed(t, measure(t, context.Background(), lines(entryLine("c1", entryTime, message))))
	require.Equal(t, int64(149), got[xidsignals.Code.ID()+"|c1"].GetValue().GetIntValue())
	require.Equal(t, message, got[xidsignals.Message.ID()+"|c1"].GetValue().GetStringValue())
	require.Equal(t, "NETIR_LINK_EVT", got[xidsignals.NVLink5SubComponent.ID()+"|c1"].GetValue().GetStringValue())
	require.True(t, got[xidsignals.NVLink5Fatal.ID()+"|c1"].GetValue().GetBoolValue())
	require.Equal(t, int64(8), got[xidsignals.NVLink5Link.ID()+"|c1"].GetValue().GetIntValue())
	require.Equal(t, "0x004505c6", got[xidsignals.NVLink5IntrInfo.ID()+"|c1"].GetValue().GetStringValue())
	require.Equal(t, "0x00000000", got[xidsignals.NVLink5ErrorStatus.ID()+"|c1"].GetValue().GetStringValue())
	require.Equal(t, "0x00000001", got[xidsignals.NVLink5DebugData.ID()+"|c1"].GetValue().GetStringValue())
	require.NotContains(t, got, xidsignals.PID.ID()+"|c1")
	require.NotContains(t, got, xidsignals.ProcessName.ID()+"|c1")
}

func TestMeasureLinkFatal(t *testing.T) {
	message := "NVRM: Xid (PCI:0000:01:00): 149, NETIR_LINK_DOWN Link-Fatal XC0 i0 Link 2"
	got := keyed(t, measure(t, t.Context(), lines(entryLine("c1", entryTime, message))))
	require.True(t, got[xidsignals.NVLink5LinkFatal.ID()+"|c1"].GetValue().GetBoolValue())
	require.False(t, got[xidsignals.NVLink5Fatal.ID()+"|c1"].GetValue().GetBoolValue())
}

func TestMeasureOverflowingFatalLinkReportsFailure(t *testing.T) {
	message := "NVRM: Xid (PCI:0000:01:00): 149, NETIR_LINK_EVT Fatal XC0 i0 Link 18446744073709551615"
	got := keyed(t, measure(t, t.Context(), lines(entryLine("c1", entryTime, message))))
	failure := got[xidsignals.Code.ID()+"|c1"].GetCollectionError()
	require.Equal(t, observation.CollectionErrorCategoryParseError, failure.GetCategory())
	require.Equal(t, xidsignals.ReasonInvalidLink, failure.GetSourceError())
}

func TestMeasureCleanScan(t *testing.T) {
	batch := measure(t, context.Background(), lines(entryLine("c1", entryTime, "usb 1-1: new device")+entryLine("c2", entryTime, "eth0: link up")))
	require.Len(t, batch.GetObservations(), 1)
	require.Equal(t, xidsignals.ScanWindow.ID(), batch.GetObservations()[0].GetSignalId())
}

func TestMeasureParseError(t *testing.T) {
	stdout := entryLine("c1", entryTime, "NVRM: Xid (PCI:0000:01:00): 79") +
		entryLine("c2", entryTime, "NVRM: Xid (PCI:0000:01:00): x, pid=4242")
	got := keyed(t, measure(t, context.Background(), lines(stdout)))

	var bad []*observation.Observation
	for key, o := range got {
		if strings.HasSuffix(key, "|c2") {
			bad = append(bad, o)
		}
	}
	require.Len(t, bad, 1)
	failure := bad[0].GetCollectionError()
	require.Equal(t, xidsignals.Code.ID(), bad[0].GetSignalId())
	require.Equal(t, observation.CollectionErrorCategoryParseError, failure.GetCategory())
	require.Equal(t, xidsignals.ReasonInvalidCode, failure.GetSourceError())
	require.True(t, strings.HasPrefix(failure.GetDetail(), "entry 2:"), failure.GetDetail())
	require.NotContains(t, failure.GetDetail(), "4242")
	require.Equal(t, xidsignals.Code.Unit(), bad[0].Unit)
	require.Contains(t, got, xidsignals.Code.ID()+"|c1")
	require.Contains(t, got, xidsignals.ScanWindow.ID()+"|")
}

func TestMeasureIgnoresProcessNamedLikeXid(t *testing.T) {
	batch := measure(t, context.Background(), lines(entryLine("c1", entryTime, "Out of memory: Killed process 4242 (NVRM: Xid x) total-vm:1024kB, anon-rss:512kB, file-rss:0kB")))
	require.Len(t, batch.GetObservations(), 1)
	require.Equal(t, xidsignals.ScanWindow.ID(), batch.GetObservations()[0].GetSignalId())
}

// TestMeasureStampsScanTime reads entries whatever journald's write time,
// including one stamped after the scan by a clock later stepped back.
func TestMeasureStampsScanTime(t *testing.T) {
	stdout := entryLine("c1", time.UnixMicro(0), "NVRM: Xid (PCI:0000:01:00): 79") +
		`{"__CURSOR":"c2","_BOOT_ID":"` + bootID + `","MESSAGE":"NVRM: Xid (PCI:0000:01:00): 79"}` + "\n" +
		entryLine("c3", scanTime.Add(time.Hour), "NVRM: Xid (PCI:0000:01:00): 79")
	got := keyed(t, measure(t, context.Background(), lines(stdout)))
	require.Len(t, got, 13)
	for _, cursor := range []string{"c1", "c2", "c3"} {
		for _, id := range []string{xidsignals.Code.ID(), xidsignals.Message.ID(), xidsignals.PCIAddress.ID(), xidsignals.Sequence.ID()} {
			o := got[id+"|"+cursor]
			require.NotNil(t, o, id+"|"+cursor)
			require.NotNil(t, o.GetValue(), id+"|"+cursor)
			require.Equal(t, scanTime, o.GetObservedAt().AsTime())
		}
	}
}

func TestMeasureParseErrorWithoutCodeSelected(t *testing.T) {
	batch := measure(t, context.Background(), lines(entryLine("c1", entryTime, "NVRM: Xid (PCI:0000:01:00): x")),
		collect.WithSignalID(xidsignals.PCIAddress.ID(), xidsignals.ScanWindow.ID()))
	requireScanFailure(t, batch, 2, observation.CollectionErrorCategoryParseError)
}

func TestMeasureWholeScanFailures(t *testing.T) {
	exitErr := exitError(t)
	tests := []struct {
		run      journal.Runner
		name     string
		detail   string
		category observation.CollectionErrorCategory
	}{
		{name: "not found", run: failing("", "", &exec.Error{Name: "journalctl", Err: exec.ErrNotFound}), category: observation.CollectionErrorCategoryUnavailable},
		{name: "permission", run: failing("", "", fmt.Errorf("start: %w", fs.ErrPermission)), category: observation.CollectionErrorCategoryPermissionDenied},
		{name: "exit status", run: failing("", "Failed to open journal", exitErr), category: observation.CollectionErrorCategorySourceError},
		{name: "zero entries", run: lines(""), category: observation.CollectionErrorCategoryUnavailable},
		{name: "malformed json", run: lines("{not json\n"), category: observation.CollectionErrorCategoryParseError},
		{
			name:     "xid entry without boot ID",
			run:      lines(`{"__CURSOR":"c1","__REALTIME_TIMESTAMP":"1","MESSAGE":"NVRM: Xid (PCI:0000:01:00): 79"}` + "\n"),
			detail:   "journal entry 1 has no boot ID or cursor",
			category: observation.CollectionErrorCategoryParseError,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			batch := measure(t, context.Background(), test.run)
			requireScanFailure(t, batch, len(xidsignals.All()), test.category)
			require.Contains(t, batch.GetObservations()[0].GetCollectionError().GetDetail(), test.detail)
		})
	}
}

func TestMeasureSkipsUnrelatedEntryWithoutIdentity(t *testing.T) {
	batch := measure(t, context.Background(), lines(`{"__REALTIME_TIMESTAMP":"1","MESSAGE":"eth0: link up"}`+"\n"))
	require.Len(t, batch.GetObservations(), 1)
	require.Equal(t, xidsignals.ScanWindow.ID(), batch.GetObservations()[0].GetSignalId())
}

func TestMeasureDetailIsValidUTF8(t *testing.T) {
	batch := measure(t, context.Background(), failing("", strings.Repeat("é", 150), exitError(t)))
	requireScanFailure(t, batch, len(xidsignals.All()), observation.CollectionErrorCategorySourceError)
}

func TestMeasureTimeout(t *testing.T) {
	exitErr := exitError(t)
	blocking := func(ctx context.Context, _ []string, _, _ io.Writer) error {
		<-ctx.Done()
		return exitErr
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	requireScanFailure(t, measure(t, ctx, blocking), len(xidsignals.All()), observation.CollectionErrorCategoryTimeout)

	expired, cancelExpired := context.WithDeadline(context.Background(), time.Unix(1, 0))
	defer cancelExpired()
	immediate := func(ctx context.Context, _ []string, _, _ io.Writer) error { return ctx.Err() }
	requireScanFailure(t, measure(t, expired, immediate), len(xidsignals.All()), observation.CollectionErrorCategoryTimeout)
}

func TestMeasureRejectsConcurrentRead(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	sensor := New(journal.New(func(_ context.Context, _ []string, out, _ io.Writer) error {
		close(started)
		<-release
		_, _ = io.WriteString(out, entryLine("c1", entryTime, "eth0: link up"))
		return nil
	}))
	done := make(chan error, 1)
	go func() {
		_, err := sensor.Measure(context.Background())
		done <- err
	}()
	<-started
	batch, err := sensor.Measure(context.Background())
	close(release)
	require.NoError(t, err)
	require.NoError(t, <-done)
	require.Len(t, batch.GetObservations(), len(xidsignals.All()))
	failure := batch.GetObservations()[0].GetCollectionError()
	require.Equal(t, observation.CollectionErrorCategoryUnavailable, failure.GetCategory())
	require.Contains(t, failure.GetDetail(), "xid journal read already in progress")
}

func TestMeasureSelectionErrors(t *testing.T) {
	called := false
	sensor := New(journal.New(func(context.Context, []string, io.Writer, io.Writer) error {
		called = true
		return nil
	}))
	_, err := sensor.Measure(context.Background(), collect.WithSignalID("xid.unknown"))
	require.Error(t, err)
	batch, err := sensor.Measure(context.Background(), collect.WithSignalID())
	require.NoError(t, err)
	require.Empty(t, batch.GetObservations())
	require.False(t, called)
}

func TestPerGPUTimeRanges(t *testing.T) {
	from, to := entryTime.Unix(), entryTime.Unix()+10
	for _, globalFrom := range []*time.Time{nil, unixAt(from)} {
		var stdout strings.Builder
		for _, address := range []string{"0008:0a:00", "0009:06:00", "000a:06:00", "10000:e0:17.0"} {
			for i, offset := range []time.Duration{-time.Second, 0, time.Microsecond, 5 * time.Second, 5*time.Second + time.Microsecond, 10*time.Second - time.Microsecond, 10 * time.Second} {
				stdout.WriteString(entryLine(fmt.Sprintf("%s-%d", address, i), time.Unix(from, 0).Add(offset), "NVRM: Xid (PCI:"+address+"): 79"))
			}
		}
		s, err := NewWithTimeRanges(journal.New(lines(stdout.String())), globalFrom, unixAt(to), gpuStarts(map[string]int64{"0008:0A:00.0": from + 5, "0009:06:00": from - 2, "10000:E0:17": from + 5}))
		require.NoError(t, err)
		cycle, err := collect.NewCycle("cycle-1", scanTime)
		require.NoError(t, err)
		batch, err := s.Measure(context.Background(), collect.WithCycle(cycle))
		require.NoError(t, err)
		require.NoError(t, observation.ValidateBatch(batch))
		counts := map[string]int{}
		for _, o := range batch.GetObservations() {
			require.Nil(t, o.GetCollectionError())
			if o.GetSignalId() == xidsignals.PCIAddress.ID() {
				counts[o.GetValue().GetStringValue()]++
			}
			if o.GetSignalId() == xidsignals.ScanWindow.ID() {
				require.Contains(t, o.GetValue().GetStringValue(), "0008:0a:00:from=")
			}
		}
		other := 7
		if globalFrom != nil {
			other = 5
		}
		require.Equal(t, map[string]int{"0008:0a:00": 3, "0009:06:00": 7, "000a:06:00": other, "10000:e0:17.0": 3}, counts)
	}
}

// A caller polling back-to-back windows passes the previous end as the next
// start; every entry, including one exactly on the shared edge, must be
// reported in exactly one window (#297).
func TestChainedWindowsReportEachEntryOnce(t *testing.T) {
	windows := [][2]int64{{100, 200}, {200, 300}}
	for _, tt := range []struct {
		at   time.Time
		name string
	}{
		{name: "inside first window", at: time.Unix(150, 0)},
		{name: "last microsecond of first window", at: time.Unix(199, 999999000)},
		{name: "exactly on the shared edge", at: time.Unix(200, 0)},
		{name: "just after the shared edge", at: time.Unix(200, 1000)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stdout := entryLine("c1", tt.at, "NVRM: Xid (PCI:0008:06:00): 79")
			// The start is node-wide or, after a GPU reset, per GPU; both
			// follow the same edge rule.
			for _, perGPU := range []bool{false, true} {
				reported := 0
				for _, w := range windows {
					from, to := w[0], w[1]
					nodeFrom, gpuFrom := unixAt(from), map[string]int64(nil)
					if perGPU {
						nodeFrom, gpuFrom = nil, map[string]int64{"0008:06:00": from}
					}
					s, err := NewWithTimeRanges(journal.New(lines(stdout)), nodeFrom, unixAt(to), gpuStarts(gpuFrom))
					require.NoError(t, err)
					cycle, err := collect.NewCycle("cycle-1", scanTime)
					require.NoError(t, err)
					batch, err := s.Measure(context.Background(), collect.WithCycle(cycle))
					require.NoError(t, err)
					require.NoError(t, observation.ValidateBatch(batch))
					if _, ok := keyed(t, batch)[xidsignals.Code.ID()+"|c1"]; ok {
						reported++
					}
				}
				require.Equal(t, 1, reported, "per-GPU start %v: entry must be reported in exactly one chained window", perGPU)
			}
		})
	}
}

// A caller splits its window at a journal line, such as a GPU reset logged at
// 200.400000, so Xids before the reset and Xids after it land on different
// sides (#297). Microsecond bounds cut exactly at that line.
func TestChainedWindowsSplitInsideASecond(t *testing.T) {
	split := time.UnixMicro(200_400_000)
	windows := [][2]time.Time{{time.Unix(100, 0), split}, {split, time.Unix(300, 0)}}
	for _, tt := range []struct {
		at     time.Time
		name   string
		window int
	}{
		{name: "earlier in the same second", at: time.UnixMicro(200_000_000), window: 0},
		{name: "last microsecond before the split", at: time.UnixMicro(200_399_999), window: 0},
		{name: "exactly on the split", at: split, window: 0},
		{name: "first microsecond after the split", at: time.UnixMicro(200_400_001), window: 1},
		{name: "later in the same second", at: time.UnixMicro(200_999_999), window: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stdout := entryLine("c1", tt.at, "NVRM: Xid (PCI:0008:06:00): 79")
			for _, perGPU := range []bool{false, true} {
				var reportedIn []int
				for i, w := range windows {
					from, to := w[0], w[1]
					nodeFrom, gpuFrom := &from, map[string]time.Time(nil)
					if perGPU {
						nodeFrom, gpuFrom = nil, map[string]time.Time{"0008:06:00": from}
					}
					s, err := NewWithTimeRanges(journal.New(lines(stdout)), nodeFrom, &to, gpuFrom)
					require.NoError(t, err)
					cycle, err := collect.NewCycle("cycle-1", scanTime)
					require.NoError(t, err)
					batch, err := s.Measure(context.Background(), collect.WithCycle(cycle))
					require.NoError(t, err)
					require.NoError(t, observation.ValidateBatch(batch))
					if _, ok := keyed(t, batch)[xidsignals.Code.ID()+"|c1"]; ok {
						reportedIn = append(reportedIn, i)
					}
				}
				require.Equal(t, []int{tt.window}, reportedIn, "per-GPU start %v", perGPU)
			}
		})
	}
}

func TestScanWindowDescribesFractionalBounds(t *testing.T) {
	from, to := time.UnixMicro(100_400_000), time.UnixMicro(200_000_001)
	s, err := NewWithTimeRanges(journal.New(lines(entryLine("c1", time.Unix(150, 0), "kernel boot"))),
		&from, &to, map[string]time.Time{"0008:06:00": time.Unix(120, 0)})
	require.NoError(t, err)
	cycle, err := collect.NewCycle("cycle-1", scanTime)
	require.NoError(t, err)
	batch, err := s.Measure(context.Background(), collect.WithCycle(cycle))
	require.NoError(t, err)
	window := keyed(t, batch)[xidsignals.ScanWindow.ID()+"|"]
	require.NotNil(t, window)
	require.Equal(t, "boot from=100.4 to=200.000001 0008:06:00:from=120", window.GetValue().GetStringValue())
}

func TestTimeRangeEmptyAndUnreadableJournal(t *testing.T) {
	from := entryTime.Unix() + 1
	for _, tt := range []struct {
		name        string
		stdout      string
		wantFailure bool
	}{
		{"filtered Xid", entryLine("c1", entryTime, "NVRM: Xid (PCI:0008:06:00): 79"), false},
		{"no Xid", entryLine("c1", entryTime, "kernel boot"), false},
		{"empty journal", "", true},
		{"missing timestamp", `{"__CURSOR":"c1","_BOOT_ID":"` + bootID + `","MESSAGE":"NVRM: Xid (PCI:0008:06:00): 79"}` + "\n", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, err := NewWithTimeRanges(journal.New(lines(tt.stdout)), nil, nil, gpuStarts(map[string]int64{"0008:06:00": from}))
			require.NoError(t, err)
			cycle, err := collect.NewCycle("cycle-1", scanTime)
			require.NoError(t, err)
			batch, err := s.Measure(context.Background(), collect.WithCycle(cycle))
			require.NoError(t, err)
			if tt.wantFailure {
				for _, o := range batch.GetObservations() {
					require.NotNil(t, o.GetCollectionError())
				}
			} else {
				require.Len(t, batch.GetObservations(), 1)
				require.Equal(t, xidsignals.ScanWindow.ID(), batch.Observations[0].GetSignalId())
				require.Nil(t, batch.Observations[0].GetCollectionError())
			}
		})
	}
}

func TestTimeRangesFilterMalformedEntries(t *testing.T) {
	from, to, earlier := int64(100), int64(200), int64(50)
	malformed := "NVRM: Xid (PCI:0008:0a:00): invalid"
	unknownAddress := "NVRM: Xid (PCI:0008:0a:00garbled): invalid"
	for _, tt := range []struct {
		gpuFrom     map[string]int64
		from        *int64
		to          *int64
		name        string
		message     string
		seconds     int64
		nanos       int64
		wantFailure bool
	}{
		{name: "before node start", message: malformed, from: &from, seconds: 99},
		{name: "at node start", message: malformed, from: &from, seconds: 100},
		{name: "after node start", message: malformed, from: &from, seconds: 100, nanos: 1000, wantFailure: true},
		{name: "before end", message: malformed, to: &to, seconds: 199, nanos: 999999000, wantFailure: true},
		{name: "at end", message: malformed, to: &to, seconds: 200, wantFailure: true},
		{name: "just after end", message: malformed, to: &to, seconds: 200, nanos: 1000},
		{name: "after end", message: unknownAddress, to: &to, seconds: 201},
		{name: "wide domain before GPU start", message: "NVRM: Xid (PCI:10000:e0:17.0): invalid", gpuFrom: map[string]int64{"10000:E0:17": 150}, seconds: 149},
		{name: "wide domain after GPU start", message: "NVRM: Xid (PCI:10000:e0:17): invalid", gpuFrom: map[string]int64{"10000:e0:17.0": 150}, seconds: 151, wantFailure: true},
		{name: "before GPU start", message: malformed, gpuFrom: map[string]int64{"0008:0A:00.0": 150}, seconds: 149},
		{name: "at GPU start", message: malformed, gpuFrom: map[string]int64{"0008:0A:00.0": 150}, seconds: 150},
		{name: "after GPU start", message: malformed, gpuFrom: map[string]int64{"0008:0A:00.0": 150}, seconds: 150, nanos: 1000, wantFailure: true},
		{name: "MIG address", message: "NVRM: Xid (0008:0A:00.0 GPU-I:1 GPU-CI:2): invalid", gpuFrom: map[string]int64{"0008:0a:00": 150}, seconds: 149},
		{name: "other GPU keeps history", message: malformed, gpuFrom: map[string]int64{"0009:06:00": 150}, seconds: 149, wantFailure: true},
		{name: "later GPU override", message: malformed, from: &from, gpuFrom: map[string]int64{"0008:0a:00": 150}, seconds: 125},
		{name: "earlier GPU override", message: malformed, from: &from, gpuFrom: map[string]int64{"0008:0a:00": earlier}, seconds: 75, wantFailure: true},
		{name: "unknown address before all starts", message: unknownAddress, from: &from, gpuFrom: map[string]int64{"0008:0a:00": earlier}, seconds: 49},
		{name: "unknown address may be in override window", message: unknownAddress, from: &from, gpuFrom: map[string]int64{"0008:0a:00": earlier}, seconds: 75, wantFailure: true},
		{name: "unknown address may be unbounded", message: unknownAddress, gpuFrom: map[string]int64{"0008:0a:00": 150}, seconds: 49, wantFailure: true},
		{name: "unknown address before node start", message: unknownAddress, from: &from, seconds: 99},
		{name: "unbounded", message: malformed, seconds: 99, wantFailure: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stdout := entryLine("c1", time.Unix(tt.seconds, tt.nanos), tt.message)
			var from, to *time.Time
			if tt.from != nil {
				from = unixAt(*tt.from)
			}
			if tt.to != nil {
				to = unixAt(*tt.to)
			}
			s, err := NewWithTimeRanges(journal.New(lines(stdout)), from, to, gpuStarts(tt.gpuFrom))
			require.NoError(t, err)
			cycle, err := collect.NewCycle("cycle-1", scanTime)
			require.NoError(t, err)
			batch, err := s.Measure(context.Background(), collect.WithCycle(cycle))
			require.NoError(t, err)
			require.NoError(t, observation.ValidateBatch(batch))
			got := keyed(t, batch)
			require.Contains(t, got, xidsignals.ScanWindow.ID()+"|")
			failure := got[xidsignals.Code.ID()+"|c1"]
			if tt.wantFailure {
				require.NotNil(t, failure)
				require.Equal(t, observation.CollectionErrorCategoryParseError, failure.GetCollectionError().GetCategory())
			} else {
				require.Len(t, batch.GetObservations(), 1)
				require.Nil(t, failure)
			}
		})
	}
}

func TestTimeRangesRecognizeNonzeroPCIFunctions(t *testing.T) {
	from := int64(100)
	for function := 1; function <= 7; function++ {
		for _, code := range []string{"79", "invalid"} {
			for _, seconds := range []int64{75, 100, 101} {
				t.Run(fmt.Sprintf("function%d/code%s/time%d", function, code, seconds), func(t *testing.T) {
					message := fmt.Sprintf("NVRM: Xid (PCI:0008:0a:00.%d): %s", function, code)
					s, err := NewWithTimeRanges(journal.New(lines(entryLine("c1", time.Unix(seconds, 0), message))),
						unixAt(from), nil, gpuStarts(map[string]int64{"0008:0a:00.0": 50}))
					require.NoError(t, err)
					cycle, err := collect.NewCycle("cycle-1", scanTime)
					require.NoError(t, err)
					batch, err := s.Measure(context.Background(), collect.WithCycle(cycle))
					require.NoError(t, err)
					require.NoError(t, observation.ValidateBatch(batch))
					got := keyed(t, batch)
					require.Contains(t, got, xidsignals.ScanWindow.ID()+"|")
					if seconds <= from {
						require.Len(t, batch.GetObservations(), 1)
						return
					}
					event := got[xidsignals.Code.ID()+"|c1"]
					require.NotNil(t, event)
					if code == "invalid" {
						require.Equal(t, observation.CollectionErrorCategoryParseError, event.GetCollectionError().GetCategory())
					} else {
						require.Nil(t, event.GetCollectionError())
						require.Equal(t, int64(79), event.GetValue().GetIntValue())
					}
				})
			}
		}
	}
}

func TestTimeRangeValidationErrors(t *testing.T) {
	negative, zero, from, to := unixAt(-1), unixAt(0), unixAt(100), unixAt(200)
	nanosecond := time.Unix(100, 1)
	negativeFraction := time.Unix(0, 0).Add(-time.Microsecond)
	for _, tt := range []struct {
		gpuFrom map[string]time.Time
		from    *time.Time
		to      *time.Time
		name    string
		want    string
	}{
		{name: "negative start", from: negative, want: "start time must be a non-negative"},
		{name: "negative fractional start", from: &negativeFraction, want: "start time must be a non-negative"},
		{name: "negative end", to: negative, want: "end time must be a positive"},
		{name: "zero end", to: zero, want: "end time must be a positive"},
		{name: "sub-microsecond start", from: &nanosecond, want: "start time must have at most microsecond precision"},
		{name: "sub-microsecond end", to: &nanosecond, want: "end time must have at most microsecond precision"},
		{name: "equal bounds", from: from, to: from, want: "start time must be less than end time"},
		{name: "reversed bounds", from: to, to: from, want: "start time must be less than end time"},
		{name: "invalid address", gpuFrom: gpuStarts(map[string]int64{"GPU-1": 100}), want: "invalid GPU PCI address"},
		{name: "duplicate address", gpuFrom: gpuStarts(map[string]int64{"0008:0A:00": 100, "0008:0a:00.0": 100}), want: "duplicate GPU PCI address"},
		{name: "negative GPU start", gpuFrom: gpuStarts(map[string]int64{"0008:0a:00": -1}), want: "start time for GPU 0008:0a:00 must be a non-negative"},
		{name: "sub-microsecond GPU start", gpuFrom: map[string]time.Time{"0008:0a:00": nanosecond}, want: "start time for GPU 0008:0a:00 must have at most microsecond precision"},
		{name: "GPU start at end", to: to, gpuFrom: gpuStarts(map[string]int64{"0008:0a:00": 200}), want: "start time for GPU 0008:0a:00 must be less than end time"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sensor, err := NewWithTimeRanges(nil, tt.from, tt.to, tt.gpuFrom)
			require.Nil(t, sensor)
			require.ErrorContains(t, err, tt.want)
			require.NotContains(t, err.Error(), "--")
		})
	}
}

func TestNodeWideJournalReadBounds(t *testing.T) {
	from, to := unixAt(100), unixAt(200)
	// journalctl takes whole seconds, so fractional bounds widen outward.
	fractionalFrom, fractionalTo := time.UnixMicro(100_400_000), time.UnixMicro(199_600_000)
	for _, mode := range []string{"unbounded", "start", "end", "both", "fractional", "per-GPU", "mixed"} {
		t.Run(mode, func(t *testing.T) {
			var lower, upper *time.Time
			var gpuFrom map[string]int64
			switch mode {
			case "start":
				lower = from
			case "end":
				upper = to
			case "both":
				lower, upper = from, to
			case "fractional":
				lower, upper = &fractionalFrom, &fractionalTo
			case "per-GPU":
				gpuFrom = map[string]int64{"0008:06:00": 100}
			case "mixed":
				lower, upper = from, to
				gpuFrom = map[string]int64{"0008:06:00": 100}
			}
			boundedRead := mode == "start" || mode == "end" || mode == "both" || mode == "fractional"
			calls := 0
			run := func(_ context.Context, args []string, out, _ io.Writer) error {
				calls++
				want := []string{"--dmesg", "--boot", "--no-pager", "--quiet", "--output=json", "--output-fields=MESSAGE", "--all"}
				if calls == 1 && boundedRead {
					if lower != nil {
						want = append(want, "--since=@100")
					}
					if upper != nil {
						want = append(want, "--until=@200")
					}
					require.Equal(t, want, args)
					return nil
				}
				if calls == 2 {
					want = append(want, "-n", "1")
				}
				require.Equal(t, want, args)
				_, _ = io.WriteString(out, entryLine("c1", time.Unix(150, 0), "NVRM: Xid (PCI:0008:06:00): 79"))
				return nil
			}
			s, err := NewWithTimeRanges(journal.New(run), lower, upper, gpuStarts(gpuFrom))
			require.NoError(t, err)
			cycle, err := collect.NewCycle("cycle-1", scanTime)
			require.NoError(t, err)
			batch, err := s.Measure(context.Background(), collect.WithCycle(cycle))
			require.NoError(t, err)
			require.NoError(t, observation.ValidateBatch(batch))
			got := keyed(t, batch)
			require.Contains(t, got, xidsignals.ScanWindow.ID()+"|")
			if boundedRead {
				require.Equal(t, 2, calls)
				require.Len(t, batch.GetObservations(), 1)
			} else {
				require.Equal(t, 1, calls)
				require.Equal(t, int64(79), got[xidsignals.Code.ID()+"|c1"].GetValue().GetIntValue())
			}
		})
	}
}

func TestWithTimeBoundsPreservesDefaultsAndGPUOverrides(t *testing.T) {
	source, err := NewWithTimeRanges(journal.New(lines(
		entryLine("old", time.Unix(150, 0), "NVRM: Xid (PCI:0008:06:00): 79")+
			entryLine("new", time.Unix(250, 0), "NVRM: Xid (PCI:0009:06:00): 79"))), unixAt(100), unixAt(400), gpuStarts(map[string]int64{"0008:06:00": 100}))
	require.NoError(t, err)
	base := source.(*sensor)
	lower := time.Unix(200, 0)
	changed, err := base.WithTimeBounds(&lower, nil)
	require.NoError(t, err)
	lower = time.Unix(350, 0)
	require.Equal(t, time.Unix(200, 0), *changed.(*sensor).ranges.from)
	require.Equal(t, time.Unix(400, 0), *changed.(*sensor).ranges.to)
	require.Equal(t, time.Unix(100, 0), *base.ranges.from)
	cycle, err := collect.NewCycle("window", time.Now())
	require.NoError(t, err)
	batch, err := changed.Measure(context.Background(), collect.WithCycle(cycle))
	require.NoError(t, err)
	count := 0
	for _, o := range batch.GetObservations() {
		if o.GetSignalId() == xidsignals.Code.ID() {
			count++
		}
	}
	require.Equal(t, 2, count, "GPU-specific start must retain the older event")
	_, err = base.WithTimeBounds(nil, unixAt(100))
	require.Error(t, err, "upper bound must exceed inherited global and GPU starts")
}

const startCursor = "s=0123456789abcdef0123456789abcdef;i=1a2b;b=fedcba9876543210fedcba9876543210;m=5f5e100;t=63a1b2c3d4e5f;x=9a8b7c6d5e4f3a2b"

// recording returns stdout for every read and records each read's arguments.
func recording(stdout string, args *[][]string) journal.Runner {
	return func(_ context.Context, got []string, out, _ io.Writer) error {
		*args = append(*args, got)
		_, _ = io.WriteString(out, stdout)
		return nil
	}
}

func measureSensor(t *testing.T, s collect.Sensor) *observation.ObservationBatch {
	t.Helper()
	cycle, err := collect.NewCycle("cycle-1", scanTime)
	require.NoError(t, err)
	batch, err := s.Measure(context.Background(), collect.WithCycle(cycle))
	require.NoError(t, err)
	require.NoError(t, observation.ValidateBatch(batch))
	return batch
}

func codes(t *testing.T, batch *observation.ObservationBatch) []string {
	t.Helper()
	var cursors []string
	for _, o := range batch.GetObservations() {
		if o.GetSignalId() == xidsignals.Code.ID() {
			cursors = append(cursors, o.GetTarget().GetJournalEntry().GetCursor())
		}
	}
	return cursors
}

func TestCursorScan(t *testing.T) {
	xid := "NVRM: Xid (PCI:0000:01:00): 79"
	for _, tt := range []struct {
		to         *time.Time
		name       string
		stdout     string
		wantCursor string
		wantCodes  []string
	}{
		{
			name: "reads after the cursor and returns the last entry's",
			stdout: entryLine(startCursor, time.Unix(100, 0), xid) +
				entryLine("c2", time.Unix(150, 0), xid) +
				entryLine("c3", time.Unix(160, 0), "usb 1-1: new device"),
			wantCodes:  []string{"c2"},
			wantCursor: "c3",
		},
		{
			name: "stops at the first entry after to",
			to:   unixAt(200),
			stdout: entryLine(startCursor, time.Unix(100, 0), xid) +
				entryLine("c2", time.Unix(150, 0), xid) +
				entryLine("c3", time.Unix(200, 0), xid) +
				entryLine("c4", time.Unix(200, 1000), xid) +
				entryLine("c5", time.Unix(199, 0), xid),
			wantCodes:  []string{"c2", "c3"},
			wantCursor: "c3",
		},
		{
			name:       "nothing after the cursor keeps it",
			stdout:     entryLine(startCursor, time.Unix(100, 0), xid),
			wantCursor: startCursor,
		},
		{
			name:       "everything after to keeps the cursor",
			to:         unixAt(200),
			stdout:     entryLine(startCursor, time.Unix(100, 0), xid) + entryLine("c2", time.Unix(250, 0), xid),
			wantCursor: startCursor,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var args [][]string
			base, err := NewWithTimeRanges(journal.New(recording(tt.stdout, &args)), nil, tt.to, nil)
			require.NoError(t, err)
			s, err := base.(*sensor).WithCursor(startCursor, nil)
			require.NoError(t, err)
			batch := measureSensor(t, s)
			require.Equal(t, tt.wantCodes, codes(t, batch))
			require.Equal(t, tt.wantCursor, s.(*sensor).JournalCursor())
			require.Contains(t, args[0], "--cursor="+startCursor)
			require.NotContains(t, strings.Join(args[0], " "), "--since")
			require.Empty(t, base.(*sensor).JournalCursor(), "the source sensor keeps no cursor of its own")
			window := keyed(t, batch)[xidsignals.ScanWindow.ID()+"|"].GetValue().GetStringValue()
			require.True(t, strings.HasPrefix(window, "boot after cursor"), window)
		})
	}
}

func TestCursorScanFailureReportsNoCursor(t *testing.T) {
	base, err := NewWithTimeRanges(journal.New(failing("", "", fs.ErrPermission)), nil, nil, nil)
	require.NoError(t, err)
	s, err := base.(*sensor).WithCursor(startCursor, nil)
	require.NoError(t, err)
	batch := measureSensor(t, s)
	requireScanFailure(t, batch, len(xidsignals.All()), observation.CollectionErrorCategoryPermissionDenied)
	require.Empty(t, s.(*sensor).JournalCursor())
}

// A time-window scan also names a cursor, so a consumer can switch from
// windows to cursors, for example after a reboot.
func TestTimeWindowScanReportsCursor(t *testing.T) {
	xid := "NVRM: Xid (PCI:0000:01:00): 79"
	stdout := entryLine("c1", time.Unix(150, 0), xid) +
		entryLine("c2", time.Unix(250, 0), xid) +
		entryLine("c3", time.Unix(180, 0), xid)

	bounded, err := NewWithTimeRanges(journal.New(lines(stdout)), unixAt(100), unixAt(200), nil)
	require.NoError(t, err)
	require.Equal(t, []string{"c1", "c3"}, codes(t, measureSensor(t, bounded)), "a window still reads past a later-stamped entry")
	require.Equal(t, "c1", bounded.(*sensor).JournalCursor(), "the cursor stays before the first entry after to")

	perGPU, err := NewWithTimeRanges(journal.New(lines(stdout)), nil, nil, gpuStarts(map[string]int64{"0000:01:00": 100}))
	require.NoError(t, err)
	measureSensor(t, perGPU)
	require.Equal(t, "c3", perGPU.(*sensor).JournalCursor())

	whole := New(journal.New(lines(stdout)))
	measureSensor(t, whole)
	require.Equal(t, "c3", whole.(*sensor).JournalCursor())

	empty, err := NewWithTimeRanges(journal.New(func(_ context.Context, args []string, out, _ io.Writer) error {
		if slices.Contains(args, "-n") {
			_, _ = io.WriteString(out, entryLine("probe", time.Unix(50, 0), "boot"))
		}
		return nil
	}), unixAt(100), nil, nil)
	require.NoError(t, err)
	measureSensor(t, empty)
	require.Empty(t, empty.(*sensor).JournalCursor(), "an empty window names no entry")
}

func TestWithCursor(t *testing.T) {
	base, err := NewWithTimeRanges(journal.New(lines("")), unixAt(100), unixAt(400), gpuStarts(map[string]int64{"0008:06:00": 100}))
	require.NoError(t, err)

	inherited, err := base.(*sensor).WithCursor(startCursor, nil)
	require.NoError(t, err)
	ranges := inherited.(*sensor).ranges
	require.Nil(t, ranges.from, "the cursor replaces the node-wide start")
	require.Empty(t, ranges.gpuFrom, "the cursor replaces per-GPU starts")
	require.Equal(t, time.Unix(400, 0), *ranges.to)
	require.Equal(t, startCursor, ranges.cursor)
	require.Empty(t, base.(*sensor).ranges.cursor)

	ended, err := base.(*sensor).WithCursor(startCursor, unixAt(300))
	require.NoError(t, err)
	require.Equal(t, time.Unix(300, 0), *ended.(*sensor).ranges.to)

	_, err = base.(*sensor).WithCursor("s=1", nil)
	require.ErrorIs(t, err, journal.ErrInvalidCursor)
	_, err = base.(*sensor).WithCursor(startCursor, &time.Time{})
	require.Error(t, err, "end time must be positive")

	rebounded, err := inherited.(*sensor).WithTimeBounds(unixAt(150), nil)
	require.NoError(t, err)
	require.Empty(t, rebounded.(*sensor).ranges.cursor, "time bounds replace a cursor")
}
