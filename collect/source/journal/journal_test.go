// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package journal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
)

const bootID = "0123456789abcdef0123456789abcdef"

// fakeRunner writes canned output and returns err, recording the argv.
func fakeRunner(stdout, stderr string, err error, gotArgs *[]string) Runner {
	return func(_ context.Context, args []string, out, errOut io.Writer) error {
		if gotArgs != nil {
			*gotArgs = args
		}
		_, _ = io.WriteString(out, stdout)
		_, _ = io.WriteString(errOut, stderr)
		return err
	}
}

func entryJSON(cursor, realtime, message string) string {
	return fmt.Sprintf(`{"__CURSOR":%q,"__REALTIME_TIMESTAMP":%q,"_BOOT_ID":%q,"MESSAGE":%q}`, cursor, realtime, bootID, message)
}

func read(t *testing.T, ctx context.Context, r *Reader) ([]Entry, error) {
	t.Helper()
	var entries []Entry
	err := r.ReadKernelBoot(ctx, func(e Entry) error {
		entries = append(entries, e)
		return nil
	})
	return entries, err
}

func exitError(t *testing.T) *exec.ExitError {
	t.Helper()
	var exitErr *exec.ExitError
	require.ErrorAs(t, exec.Command("false").Run(), &exitErr)
	return exitErr
}

func TestReadKernelBootArgs(t *testing.T) {
	var args []string
	_, err := read(t, context.Background(), New(fakeRunner(entryJSON("c1", "1", "m")+"\n", "", nil, &args)))
	require.NoError(t, err)
	require.Equal(t, []string{"--dmesg", "--boot", "--no-pager", "--quiet", "--output=json", "--output-fields=MESSAGE", "--all"}, args)
}

func TestReadKernelBootEntries(t *testing.T) {
	stdout := strings.Join([]string{
		entryJSON("c1", "1700000000123456", "NVRM: Xid (PCI:0000:01:00): 79"),
		`{"__CURSOR":"c2","__REALTIME_TIMESTAMP":"1700000000123457","_BOOT_ID":"` + bootID + `","MESSAGE":[104,105,255]}`,
		`{"__CURSOR":"c3","__REALTIME_TIMESTAMP":"1700000000123458","_BOOT_ID":"` + bootID + `"}`,
		entryJSON("c4", "0", "zero time"),
		`{"__CURSOR":"c5","_BOOT_ID":"` + bootID + `","MESSAGE":"no time"}`,
	}, "\n")
	entries, err := read(t, context.Background(), New(fakeRunner(stdout, "", nil, nil)))
	require.NoError(t, err)
	require.Len(t, entries, 5)
	require.Equal(t, Entry{Realtime: time.UnixMicro(1700000000123456).UTC(), BootID: bootID, Cursor: "c1", Message: "NVRM: Xid (PCI:0000:01:00): 79"}, entries[0])
	require.Equal(t, "hi�", entries[1].Message)
	require.Empty(t, entries[2].Message)
	require.Equal(t, time.UnixMicro(1700000000123458).UTC(), entries[2].Realtime)
	require.True(t, entries[3].Realtime.IsZero())
	require.True(t, entries[4].Realtime.IsZero())
	require.Equal(t, "no time", entries[4].Message)
}

func TestReadKernelBootStopsOnCallbackError(t *testing.T) {
	stop := errors.New("stop")
	stdout := entryJSON("c1", "1", "a") + "\n" + entryJSON("c2", "2", "b") + "\n"
	calls := 0
	err := New(fakeRunner(stdout, "", nil, nil)).ReadKernelBoot(context.Background(), func(Entry) error {
		calls++
		return stop
	})
	require.ErrorIs(t, err, stop)
	require.Equal(t, 1, calls)
}

func TestReadKernelBootFailures(t *testing.T) {
	exitErr := exitError(t)
	longStderr := strings.Repeat("x", 10<<10)
	tests := []struct {
		run      Runner
		wantIs   error
		name     string
		wantText string
		expired  bool
	}{
		{name: "zero entries", run: fakeRunner("", "", nil, nil), wantIs: ErrNoEntries},
		{name: "malformed json", run: fakeRunner("{not json", "", nil, nil), wantIs: ErrMalformedEntry},
		{name: "realtime not a number", run: fakeRunner(entryJSON("c1", "abc", "m")+"\n", "", nil, nil), wantIs: ErrMalformedEntry},
		{name: "unterminated entry before another", run: fakeRunner(`{ "__CURSOR" : "c1", "__REALTIME_TIMESTAMP" : "1", "__MONOTONIC_TIMESTAMP" : "1", "_BOOT_ID" : "`+bootID+`"`+entryJSON("c2", "2", "NVRM: Xid (PCI:0000:01:00): 79")+"\n", "", nil, nil), wantIs: ErrMalformedEntry},
		{name: "oversized line", run: fakeRunner(strings.Repeat("a", maxLine+1)+"\n", "", nil, nil), wantIs: ErrMalformedEntry},
		{name: "exit status with stderr", run: fakeRunner("", "Failed to open journal\n", exitErr, nil), wantIs: exitErr, wantText: "Failed to open journal"},
		{name: "not found", run: fakeRunner("", "", &exec.Error{Name: "journalctl", Err: exec.ErrNotFound}, nil), wantIs: exec.ErrNotFound},
		{name: "permission", run: fakeRunner("", "", fmt.Errorf("start: %w", fs.ErrPermission), nil), wantIs: fs.ErrPermission},
		{name: "deadline wins over exit status", run: fakeRunner("", "", exitErr, nil), wantIs: context.DeadlineExceeded, expired: true},
		{name: "stderr is bounded", run: fakeRunner("", longStderr, exitErr, nil), wantIs: exitErr},
		{name: "stderr bound on a rune boundary", run: fakeRunner("", strings.Repeat("a", 255)+"é", exitErr, nil), wantIs: exitErr},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			if test.expired {
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, time.Unix(1, 0))
				defer cancel()
			}
			_, err := read(t, ctx, New(test.run))
			require.ErrorIs(t, err, test.wantIs)
			require.Contains(t, err.Error(), test.wantText)
			if detail, ok := strings.CutPrefix(err.Error(), "journalctl: "+exitErr.Error()+": "); ok {
				require.LessOrEqual(t, len(detail), 256)
				require.True(t, utf8.ValidString(detail))
			}
		})
	}
}

func TestReadKernelBootIgnoresStderrOnSuccess(t *testing.T) {
	entries, err := read(t, context.Background(), New(fakeRunner(entryJSON("c1", "1", "m")+"\n", "Journal file is truncated, ignoring file.\n", nil, nil)))
	require.NoError(t, err)
	require.Len(t, entries, 1)
}

func writeScript(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "journalctl"), []byte("#!/bin/sh\n"+body+"\n"), 0o755))
	return dir
}

func TestDefaultRunnerUsesPATH(t *testing.T) {
	dir := writeScript(t, `printf '%s\n' '`+entryJSON("c1", "1", "m")+`'`)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	entries, err := read(t, context.Background(), New(nil))
	require.NoError(t, err)
	require.Len(t, entries, 1)
}

func TestDefaultRunnerNotFound(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	_, err := read(t, context.Background(), New(nil))
	require.ErrorIs(t, err, exec.ErrNotFound)
}

func TestDefaultRunnerStopsOnDeadline(t *testing.T) {
	dir := writeScript(t, "exec /bin/sleep 30")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := read(t, ctx, New(nil))
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, time.Since(start), 10*time.Second)
}

func TestReadKernelBootRangeArgs(t *testing.T) {
	from, to := int64(100), int64(200)
	for _, tt := range []struct {
		from *int64
		to   *int64
		name string
		want []string
	}{
		{name: "unbounded"},
		{name: "start", from: &from, want: []string{"--since=@100"}},
		{name: "end", to: &to, want: []string{"--until=@200"}},
		{name: "both", from: &from, to: &to, want: []string{"--since=@100", "--until=@200"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var args []string
			calls := 0
			r := New(fakeRunner(entryJSON("c1", "150000000", "kernel event"), "", nil, &args))
			err := r.ReadKernelBootRange(context.Background(), tt.from, tt.to, func(e Entry) error {
				calls++
				require.Equal(t, "kernel event", e.Message)
				return nil
			})
			require.NoError(t, err)
			require.Equal(t, 1, calls)
			require.Equal(t, append(append([]string(nil), kernelBootArgs...), tt.want...), args)
		})
	}
}

// callerKey marks the caller's context, so a test can check that journalctl
// runs under it.
type callerKey struct{}

func TestReadKernelBootRangeEmptyWindow(t *testing.T) {
	from := int64(100)
	for _, mode := range []string{"empty", "empty exit 1", "read error", "stderr exit 1", "malformed", "probe empty", "probe error", "probe malformed", "probe timeout"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.WithValue(context.Background(), callerKey{}, mode))
			defer cancel()
			exitErr := exitError(t)
			calls := 0
			r := New(func(gotCtx context.Context, args []string, out, errOut io.Writer) error {
				require.Equal(t, mode, gotCtx.Value(callerKey{}), "journalctl runs under the caller's context")
				calls++
				if calls == 1 {
					require.Equal(t, append(append([]string(nil), kernelBootArgs...), "--since=@100"), args)
					switch mode {
					case "empty exit 1":
						return exitErr
					case "read error":
						return fs.ErrPermission
					case "stderr exit 1":
						_, _ = io.WriteString(errOut, "unrecognized option")
						return exitErr
					case "malformed":
						_, _ = io.WriteString(out, "{broken json\n")
					}
					return nil
				}
				require.Equal(t, 2, calls)
				require.Equal(t, append(append([]string(nil), kernelBootArgs...), "-n", "1"), args)
				switch mode {
				case "probe empty":
					return nil
				case "probe error":
					return fs.ErrPermission
				case "probe malformed":
					_, _ = io.WriteString(out, "{broken json\n")
				case "probe timeout":
					cancel()
					return exitErr
				default:
					_, _ = io.WriteString(out, entryJSON("probe", "1", "boot event"))
				}
				return nil
			})
			err := r.ReadKernelBootRange(ctx, &from, nil, func(Entry) error {
				t.Fatal("probe entry must not reach caller")
				return nil
			})
			switch mode {
			case "empty", "empty exit 1":
				require.NoError(t, err)
			case "read error", "probe error":
				require.ErrorIs(t, err, fs.ErrPermission)
			case "stderr exit 1":
				require.ErrorIs(t, err, exitErr)
				require.ErrorContains(t, err, "unrecognized option")
			case "malformed", "probe malformed":
				require.ErrorIs(t, err, ErrMalformedEntry)
			case "probe empty":
				require.ErrorIs(t, err, ErrNoEntries)
			case "probe timeout":
				require.ErrorIs(t, err, context.Canceled)
			}
			if mode == "read error" || mode == "stderr exit 1" || mode == "malformed" {
				require.Equal(t, 1, calls)
			} else {
				require.Equal(t, 2, calls)
			}
		})
	}
}

const testCursor = "s=0123456789abcdef0123456789abcdef;i=1a2b;b=fedcba9876543210fedcba9876543210;m=5f5e100;t=63a1b2c3d4e5f;x=9a8b7c6d5e4f3a2b"

func TestValidateCursor(t *testing.T) {
	require.NoError(t, ValidateCursor(testCursor))
	require.NoError(t, ValidateCursor("x=1;t=2;m=3;b=fedcba9876543210fedcba9876543210;i=4;s=0123456789abcdef0123456789abcdef"), "field order is free")
	require.NoError(t, ValidateCursor(strings.Replace(testCursor, "i=1a2b", "i=0", 1)), "zero is one digit")
	for name, cursor := range map[string]string{
		"empty":            "",
		"not a cursor":     "--help",
		"missing field":    strings.TrimSuffix(testCursor, ";x=9a8b7c6d5e4f3a2b"),
		"repeated field":   testCursor + ";x=1",
		"unknown field":    testCursor + ";z=1",
		"uppercase hex":    strings.Replace(testCursor, "i=1a2b", "i=1A2B", 1),
		"short ID":         strings.Replace(testCursor, "s=0123456789abcdef0123456789abcdef", "s=0123", 1),
		"64-bit overflow":  strings.Replace(testCursor, "i=1a2b", "i=10000000000000000", 1),
		"empty value":      strings.Replace(testCursor, "i=1a2b", "i=", 1),
		"no separator":     strings.Replace(testCursor, "i=1a2b", "i1a2b", 1),
		"trailing ;":       testCursor + ";",
		"multi-letter key": strings.Replace(testCursor, "i=1a2b", "ii=1a2b", 1),
		"padded seqnum":    strings.Replace(testCursor, "i=1a2b", "i=01a2b", 1),
		"padded realtime":  strings.Replace(testCursor, "t=63a1b2c3d4e5f", "t=063a1b2c3d4e5f", 1),
		"padded zero":      strings.Replace(testCursor, "i=1a2b", "i=00", 1),
	} {
		t.Run(name, func(t *testing.T) {
			err := ValidateCursor(cursor)
			require.ErrorIs(t, err, ErrInvalidCursor)
			require.True(t, utf8.ValidString(err.Error()))
		})
	}
}

func TestReadKernelBootCursor(t *testing.T) {
	cursorArgs := append(append([]string(nil), kernelBootArgs...), "--cursor="+testCursor)
	probeArgs := append(append([]string(nil), kernelBootArgs...), "-n", "1")
	for _, tt := range []struct {
		to      *int64
		wantErr error
		name    string
		stdout  string
		probe   string
		want    []string
		calls   int
	}{
		{
			name:   "skips the cursor's own entry",
			stdout: entryJSON(testCursor, "1", "seen") + "\n" + entryJSON("c2", "2", "new") + "\n" + entryJSON("c3", "3", "newer") + "\n",
			want:   []string{"c2", "c3"},
			calls:  1,
		},
		{
			// A rotated-out or earlier-boot cursor reads from the nearest
			// entry, which is new and must not be dropped.
			name:   "keeps a first entry that is not the cursor's",
			stdout: entryJSON("c1", "1", "nearest") + "\n" + entryJSON("c2", "2", "new") + "\n",
			want:   []string{"c1", "c2"},
			calls:  1,
		},
		{
			name:   "end bound",
			to:     new(int64(200)),
			stdout: entryJSON("c1", "1", "new") + "\n",
			want:   []string{"c1"},
			calls:  1,
		},
		{
			name:   "end bound is inclusive and ends the read",
			to:     new(int64(200)),
			stdout: entryJSON("c1", "200000000", "at end") + "\n" + entryJSON("c2", "200000001", "after end") + "\n" + entryJSON("c3", "150000000", "stepped back") + "\n",
			want:   []string{"c1"},
			calls:  1,
		},
		{
			// The clock stepped back after the cursor's entry, so that entry is
			// stamped after the end; newer entries inside the window still count.
			name:   "end bound applies after the cursor's own entry",
			to:     new(int64(200)),
			stdout: entryJSON(testCursor, "300000000", "seen") + "\n" + entryJSON("c2", "150000000", "new") + "\n",
			want:   []string{"c2"},
			calls:  1,
		},
		{
			name:   "nothing after the cursor",
			stdout: entryJSON(testCursor, "1", "seen") + "\n",
			calls:  1,
		},
		{
			name:  "empty read with a readable journal",
			probe: entryJSON("probe", "1", "boot event") + "\n",
			calls: 2,
		},
		{
			name:    "empty read with an empty journal",
			wantErr: ErrNoEntries,
			calls:   2,
		},
		{
			name:    "malformed cursor",
			wantErr: ErrInvalidCursor,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cursor := testCursor
			if tt.wantErr == ErrInvalidCursor {
				cursor = "s=1"
			}
			calls := 0
			r := New(func(_ context.Context, args []string, out, _ io.Writer) error {
				calls++
				if calls == 1 {
					// The end bound is applied to entries, never as --until.
					require.Equal(t, cursorArgs, args)
					_, _ = io.WriteString(out, tt.stdout)
					return nil
				}
				require.Equal(t, probeArgs, args)
				_, _ = io.WriteString(out, tt.probe)
				return nil
			})
			var got []string
			err := r.ReadKernelBootCursor(context.Background(), cursor, tt.to, func(e Entry) error {
				got = append(got, e.Cursor)
				return nil
			})
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tt.want, got)
			require.Equal(t, tt.calls, calls)
		})
	}
}

func TestReadKernelBootCursorEmptyExit1(t *testing.T) {
	exitErr := exitError(t)
	calls := 0
	r := New(func(_ context.Context, _ []string, out, _ io.Writer) error {
		calls++
		if calls == 1 {
			return exitErr
		}
		_, _ = io.WriteString(out, entryJSON("probe", "1", "boot event")+"\n")
		return nil
	})
	require.NoError(t, r.ReadKernelBootCursor(context.Background(), testCursor, nil, func(Entry) error {
		t.Fatal("probe entry must not reach caller")
		return nil
	}))
	require.Equal(t, 2, calls)
}

func TestReadKernelBootErrStopEndsReadSuccessfully(t *testing.T) {
	stdout := entryJSON("c1", "1", "a") + "\n" + entryJSON("c2", "2", "b") + "\n" + "{broken json\n"
	var got []string
	err := New(fakeRunner(stdout, "", nil, nil)).ReadKernelBoot(context.Background(), func(e Entry) error {
		got = append(got, e.Cursor)
		if e.Cursor == "c2" {
			return ErrStop
		}
		return nil
	})
	require.NoError(t, err, "lines after the stop are not read")
	require.Equal(t, []string{"c1", "c2"}, got)

	err = New(fakeRunner(stdout, "", fs.ErrPermission, nil)).ReadKernelBoot(context.Background(), func(Entry) error {
		return ErrStop
	})
	require.ErrorIs(t, err, fs.ErrPermission, "a failed journalctl still fails a stopped read")
}

func TestReadKernelBootErrStopCancelsJournalctl(t *testing.T) {
	var stoppedEarly bool
	run := func(ctx context.Context, _ []string, out, _ io.Writer) error {
		_, _ = io.WriteString(out, entryJSON("c1", "1", "a")+"\n")
		select {
		case <-ctx.Done():
			stoppedEarly = true
			return ctx.Err()
		default:
			_, _ = io.WriteString(out, entryJSON("c2", "2", "b")+"\n")
			return nil
		}
	}
	var got []string
	err := New(run).ReadKernelBoot(context.Background(), func(e Entry) error {
		got = append(got, e.Cursor)
		return ErrStop
	})
	require.NoError(t, err, "the cancellation that the stop causes is not a failure")
	require.True(t, stoppedEarly, "journalctl's context is cancelled when the callback stops the read")
	require.Equal(t, []string{"c1"}, got)
}

func TestReadKernelBootCursorStopsJournalctlPastTheEnd(t *testing.T) {
	// The script writes the cursor's own entry and one past the end, then
	// keeps running as journalctl would with the rest of the boot to write.
	stdout := entryJSON(testCursor, "1000000", "seen") + "\n" + entryJSON("c2", "3000000", "late") + "\n"
	dir := writeScript(t, "printf '%s' '"+stdout+"'\nexec /bin/sleep 30")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	to := int64(2)
	start := time.Now()
	err := New(nil).ReadKernelBootCursor(context.Background(), testCursor, &to, func(e Entry) error {
		t.Errorf("entry %q delivered", e.Cursor)
		return nil
	})
	require.NoError(t, err)
	require.Less(t, time.Since(start), 10*time.Second, "journalctl is stopped at the end bound")
}

func TestReadKernelBootErrStopOnUnterminatedEntry(t *testing.T) {
	stdout := entryJSON("c1", "1", "a") + "\n" + entryJSON("c2", "2", "b")
	var got []string
	err := New(fakeRunner(stdout, "", nil, nil)).ReadKernelBoot(context.Background(), func(e Entry) error {
		got = append(got, e.Cursor)
		if e.Cursor == "c2" {
			return ErrStop
		}
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, []string{"c1", "c2"}, got)
}

func TestReadKernelBootCursorSkipsReorderedCursor(t *testing.T) {
	fields := strings.Split(testCursor, ";")
	slices.Reverse(fields)
	stdout := entryJSON(testCursor, "1", "seen") + "\n" + entryJSON("c2", "2", "new") + "\n"
	var got []string
	err := New(fakeRunner(stdout, "", nil, nil)).ReadKernelBootCursor(context.Background(), strings.Join(fields, ";"), nil, func(e Entry) error {
		got = append(got, e.Cursor)
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, []string{"c2"}, got)
}
