// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package journal reads the current boot's kernel entries from the systemd
// journal through journalctl.
package journal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os/exec"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

var (
	// ErrNoEntries reports a read that returned no kernel entries for the
	// current boot.
	ErrNoEntries = errors.New("no kernel entries for the current boot")
	// ErrMalformedEntry reports journalctl output that is not a valid JSON
	// entry.
	ErrMalformedEntry = errors.New("malformed journal entry")
	// ErrInvalidCursor reports a cursor that journalctl did not write.
	ErrInvalidCursor = errors.New("invalid journal cursor")
	// ErrStop, returned by a read's callback, ends the read early. The read
	// then succeeds with the entries already delivered.
	ErrStop = errors.New("stop journal read")
)

const (
	maxLine     = 1 << 20
	maxStderr   = 4 << 10
	maxErrorMsg = 256
)

// kernelBootArgs reads every kernel entry of the current boot. There is no
// --grep: it needs PCRE2 and systemd 237+, and a journalctl without it exits
// 1 with empty output, which read as a clean boot. --quiet keeps the
// "-- No entries --" banner off stdout. --output-fields needs systemd 236+;
// JSON output always adds __CURSOR, __REALTIME_TIMESTAMP and _BOOT_ID. --all
// stops journalctl nulling fields longer than 4096 bytes.
var kernelBootArgs = []string{"--dmesg", "--boot", "--no-pager", "--quiet", "--output=json", "--output-fields=MESSAGE", "--all"}

// Runner runs journalctl with args, writing its stdout and stderr.
type Runner func(ctx context.Context, args []string, stdout, stderr io.Writer) error

// Entry is one journal entry. Realtime is zero when the entry has no
// positive __REALTIME_TIMESTAMP.
type Entry struct {
	Realtime time.Time
	BootID   string
	Cursor   string
	Message  string
}

// Reader reads kernel entries from the journal.
type Reader struct {
	run Runner
}

// New returns a Reader that runs journalctl through run, or from PATH when
// run is nil.
func New(run Runner) *Reader {
	if run == nil {
		run = runJournalctl
	}
	return &Reader{run: run}
}

// ReadKernelBoot calls each for every kernel entry of the current boot, in
// journal order. An error from each stops the read and is returned, except
// ErrStop, which ends the read successfully.
func (r *Reader) ReadKernelBoot(ctx context.Context, each func(Entry) error) error {
	entries, err := r.readKernelBoot(ctx, kernelBootArgs, each, false)
	if err == nil && entries == 0 {
		return ErrNoEntries
	}
	return err
}

// ReadKernelBootRange limits the current boot's kernel entries to inclusive
// Unix-second bounds. Nil bounds are unbounded. An empty bounded read succeeds
// only when an unbounded kernel-journal probe confirms the journal is readable.
func (r *Reader) ReadKernelBootRange(ctx context.Context, from, to *int64, each func(Entry) error) error {
	if from == nil && to == nil {
		return r.ReadKernelBoot(ctx, each)
	}
	if from != nil && *from < 0 {
		return fmt.Errorf("start time must be non-negative")
	}
	if to != nil && *to <= 0 {
		return fmt.Errorf("end time must be positive")
	}
	if from != nil && to != nil && *from >= *to {
		return fmt.Errorf("start time must be less than end time")
	}
	args := append([]string(nil), kernelBootArgs...)
	if from != nil {
		args = append(args, fmt.Sprintf("--since=@%d", *from))
	}
	if to != nil {
		args = append(args, fmt.Sprintf("--until=@%d", *to))
	}
	entries, err := r.readKernelBoot(ctx, args, each, true)
	if err != nil || entries > 0 {
		return err
	}
	return r.probe(ctx)
}

// cursorFields are the fields of a journal cursor as journald writes it,
// s=SEQNUM_ID;i=SEQNUM;b=BOOT_ID;m=MONOTONIC;t=REALTIME;x=XOR_HASH, mapped to
// their most hexadecimal digits. The two IDs are 128-bit and always have 32;
// journald writes the four numbers without leading zeros.
var cursorFields = map[byte]int{'s': 32, 'i': 16, 'b': 32, 'm': 16, 't': 16, 'x': 16}

// ValidateCursor accepts only a cursor in the form journalctl writes, each of
// its six fields once in lowercase hexadecimal. journalctl reads a cursor it
// cannot place from the nearest entry, so a typo would otherwise pass. A
// zero-padded number is rejected too: journalctl places it on the same entry
// but writes that entry's cursor unpadded, so the two would not compare equal
// and the cursor's own entry would be read again.
func ValidateCursor(cursor string) error {
	_, err := parseCursor(cursor)
	return err
}

// parseCursor returns the cursor's fields, so equal cursors compare equal
// whatever order their fields are in.
func parseCursor(cursor string) (map[byte]string, error) {
	invalid := func() (map[byte]string, error) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidCursor, boundedUTF8(cursor, maxErrorMsg))
	}
	fields := make(map[byte]string, len(cursorFields))
	for field := range strings.SplitSeq(cursor, ";") {
		key, value, ok := strings.Cut(field, "=")
		if !ok || len(key) != 1 || fields[key[0]] != "" {
			return invalid()
		}
		width, known := cursorFields[key[0]]
		if !known || value == "" || len(value) > width || (width == 32 && len(value) != width) ||
			(width != 32 && len(value) > 1 && value[0] == '0') ||
			strings.Trim(value, "0123456789abcdef") != "" {
			return invalid()
		}
		fields[key[0]] = value
	}
	if len(fields) != len(cursorFields) {
		return invalid()
	}
	return fields, nil
}

// ReadKernelBootCursor calls each for every kernel entry of the current boot
// after cursor. It reads with --cursor, not --after-cursor: through systemd
// v255, --after-cursor skips the first entry without checking it, so a cursor
// from an earlier boot, or one whose entry was rotated out, would drop a real
// entry. Here the first entry is skipped only when it carries cursor;
// otherwise the read starts at the nearest entry. to, when non-nil, is an
// inclusive Unix-second upper bound, checked after the cursor's own entry is
// skipped; the read ends at the first entry stamped after it. An empty read
// succeeds only when an unbounded kernel-journal probe confirms the journal is
// readable.
func (r *Reader) ReadKernelBootCursor(ctx context.Context, cursor string, to *int64, each func(Entry) error) error {
	start, err := parseCursor(cursor)
	if err != nil {
		return err
	}
	if to != nil && *to <= 0 {
		return fmt.Errorf("end time must be positive")
	}
	// to is applied here, after the cursor's own entry is skipped, and not
	// with --until: journalctl ends the read at the first entry stamped after
	// --until, so a clock that stepped back after the cursor's entry would end
	// it on that entry and miss newer entries inside the window.
	args := append(append([]string(nil), kernelBootArgs...), "--cursor="+cursor)
	var end time.Time
	if to != nil {
		end = time.Unix(*to, 0)
	}
	first := true
	entries, err := r.readKernelBoot(ctx, args, func(e Entry) error {
		if first {
			first = false
			if fields, parseErr := parseCursor(e.Cursor); parseErr == nil && maps.Equal(fields, start) {
				return nil
			}
		}
		if to != nil && e.Realtime.After(end) {
			return ErrStop
		}
		return each(e)
	}, true)
	if err != nil || entries > 0 {
		return err
	}
	return r.probe(ctx)
}

// probe reads one kernel entry, so an empty bounded read is told apart from a
// journal this process cannot read.
func (r *Reader) probe(ctx context.Context) error {
	probeArgs := append(append([]string(nil), kernelBootArgs...), "-n", "1")
	entries, err := r.readKernelBoot(ctx, probeArgs, func(Entry) error { return nil }, false)
	if err == nil && entries == 0 {
		return ErrNoEntries
	}
	return err
}

func (r *Reader) readKernelBoot(ctx context.Context, args []string, each func(Entry) error, allowNoEntriesExit bool) (int, error) {
	// A callback that returns ErrStop has all it needs, so journalctl is
	// stopped rather than left to write out the rest of the boot.
	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	lines := &lineWriter{each: each, stop: stop}
	stderr := &prefixWriter{max: maxStderr}
	runErr := r.run(runCtx, args, lines, stderr)
	if err := ctx.Err(); err != nil {
		return 0, fmt.Errorf("journalctl: %w", err)
	}
	if lines.err != nil && !errors.Is(lines.err, ErrStop) {
		return 0, lines.err
	}
	if errors.Is(lines.err, ErrStop) && stopResult(runErr) {
		runErr = nil
	}
	// Some journalctl versions return exit 1 for an empty time window.
	var exitErr *exec.ExitError
	if allowNoEntriesExit && errors.As(runErr, &exitErr) && exitErr.ExitCode() == 1 &&
		lines.entries == 0 && len(bytes.TrimSpace(lines.pending)) == 0 &&
		strings.TrimSpace(stderr.buf.String()) == "" {
		runErr = nil
	}
	if runErr != nil {
		if detail := boundedUTF8(strings.TrimSpace(stderr.buf.String()), maxErrorMsg); detail != "" {
			return 0, fmt.Errorf("journalctl: %w: %s", runErr, detail)
		}
		return 0, fmt.Errorf("journalctl: %w", runErr)
	}
	// The last entry can arrive unterminated, so its callback runs here.
	if err := lines.flush(); err != nil && !errors.Is(err, ErrStop) {
		return 0, err
	}
	return lines.entries, nil
}

// stopResult reports whether err is how journalctl ends when its read is
// stopped: killed by the cancelled context, or the context error itself.
// Any other failure is still returned.
func stopResult(err error) bool {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return !exitErr.Exited()
	}
	return errors.Is(err, context.Canceled) || errors.Is(err, exec.ErrWaitDelay)
}

func runJournalctl(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	cmd := exec.CommandContext(ctx, "journalctl", args...)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	// A killed chroot shim can leave a child holding the output pipe.
	cmd.WaitDelay = 5 * time.Second
	return cmd.Run()
}

// lineWriter decodes newline-delimited JSON entries. After the first error it
// discards the rest so journalctl never blocks on a full pipe. A line that
// does not decode fails the read: journalctl 236-239 leaves a corrupt entry
// unterminated, so the next entry shares its line and skipping it could drop
// an Xid.
type lineWriter struct {
	err     error
	each    func(Entry) error
	stop    func()
	pending []byte
	entries int
}

func (w *lineWriter) Write(p []byte) (int, error) {
	n := len(p)
	for w.err == nil && len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			w.pending = append(w.pending, p...)
			if len(w.pending) > maxLine {
				w.err = fmt.Errorf("%w: line exceeds %d bytes", ErrMalformedEntry, maxLine)
			}
			break
		}
		w.pending = append(w.pending, p[:i]...)
		p = p[i+1:]
		w.line()
	}
	return n, nil
}

func (w *lineWriter) flush() error {
	if w.err == nil && len(bytes.TrimSpace(w.pending)) > 0 {
		w.line()
	}
	return w.err
}

func (w *lineWriter) line() {
	line := w.pending
	w.pending = w.pending[:0]
	if len(line) > maxLine {
		w.err = fmt.Errorf("%w: line exceeds %d bytes", ErrMalformedEntry, maxLine)
		return
	}
	if len(bytes.TrimSpace(line)) == 0 {
		return
	}
	entry, err := decode(line)
	if err != nil {
		w.err = err
		return
	}
	w.entries++
	w.err = w.each(entry)
	if errors.Is(w.err, ErrStop) && w.stop != nil {
		w.stop()
	}
}

func decode(line []byte) (Entry, error) {
	var raw struct {
		Cursor   string          `json:"__CURSOR"`
		Realtime string          `json:"__REALTIME_TIMESTAMP"`
		BootID   string          `json:"_BOOT_ID"`
		Message  json.RawMessage `json:"MESSAGE"`
	}
	if err := json.Unmarshal(line, &raw); err != nil {
		return Entry{}, fmt.Errorf("%w: %v", ErrMalformedEntry, err)
	}
	entry := Entry{BootID: raw.BootID, Cursor: raw.Cursor}
	if raw.Realtime != "" {
		usec, err := strconv.ParseInt(raw.Realtime, 10, 64)
		if err != nil {
			return Entry{}, fmt.Errorf("%w: __REALTIME_TIMESTAMP is not a number", ErrMalformedEntry)
		}
		if usec > 0 {
			entry.Realtime = time.UnixMicro(usec).UTC()
		}
	}
	message, err := decodeMessage(raw.Message)
	if err != nil {
		return Entry{}, err
	}
	entry.Message = strings.ToValidUTF8(message, "�")
	return entry, nil
}

// decodeMessage accepts journalctl's string form and the byte-array form it
// uses for values that are not valid UTF-8.
func decodeMessage(raw json.RawMessage) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text, nil
	}
	var octets []byte
	var values []int
	if err := json.Unmarshal(raw, &values); err != nil {
		return "", fmt.Errorf("%w: MESSAGE is neither a string nor a byte array", ErrMalformedEntry)
	}
	for _, v := range values {
		if v < 0 || v > 255 {
			return "", fmt.Errorf("%w: MESSAGE byte out of range", ErrMalformedEntry)
		}
		octets = append(octets, byte(v))
	}
	return string(octets), nil
}

// prefixWriter keeps the first max bytes written to it.
type prefixWriter struct {
	buf bytes.Buffer
	max int
}

func (w *prefixWriter) Write(p []byte) (int, error) {
	if room := w.max - w.buf.Len(); room > 0 {
		w.buf.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}

// boundedUTF8 returns valid UTF-8 of at most n bytes, cut on a rune boundary.
func boundedUTF8(s string, n int) string {
	s = strings.ToValidUTF8(s, "�")
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
