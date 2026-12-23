// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package xid

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/dsx-ai-factory/health-validation/collect"
	"github.com/dsx-ai-factory/health-validation/collect/source/journal"
)

var (
	pciAddressRE = regexp.MustCompile(`(?i)^[0-9a-f]{4,}:[0-9a-f]{2}:[01][0-9a-f](?:\.0)?$`)
	xidAddressRE = regexp.MustCompile(`NVRM: Xid \((?:PCI:)?([0-9a-fA-F]{4,}:[0-9a-fA-F]{2}:[01][0-9a-fA-F](?:\.[0-7])?)(?:[ )\s]|$)`)
)

type timeRanges struct {
	from    *time.Time
	to      *time.Time
	gpuFrom map[string]time.Time
	// cursor, when set, replaces from and gpuFrom: the scan reads the
	// entries after it.
	cursor string
}

// NewWithTimeRanges filters the current boot's Xid entries to the interval
// (from, to]: strictly after from, at or before to. Bounds carry at most
// microsecond precision, the journal's, so a window can end exactly at a
// journal entry. Nil bounds are unbounded. gpuFrom replaces from for the
// specified domain-qualified PCI addresses (dddd:bb:dd, optionally .0), whose
// domains contain at least four hexadecimal digits.
func NewWithTimeRanges(reader *journal.Reader, from, to *time.Time, gpuFrom map[string]time.Time) (collect.Sensor, error) {
	if from != nil {
		if err := checkBound("start time", *from); err != nil {
			return nil, err
		}
		if from.Before(time.Unix(0, 0)) {
			return nil, fmt.Errorf("start time must be a non-negative Unix timestamp")
		}
	}
	if to != nil {
		if err := checkBound("end time", *to); err != nil {
			return nil, err
		}
		if !to.After(time.Unix(0, 0)) {
			return nil, fmt.Errorf("end time must be a positive Unix timestamp")
		}
	}
	if from != nil && to != nil && !from.Before(*to) {
		return nil, fmt.Errorf("start time must be less than end time")
	}
	ranges := timeRanges{gpuFrom: make(map[string]time.Time, len(gpuFrom))}
	if from != nil {
		value := *from
		ranges.from = &value
	}
	if to != nil {
		value := *to
		ranges.to = &value
	}
	for address, timestamp := range gpuFrom {
		if !pciAddressRE.MatchString(address) {
			return nil, fmt.Errorf("invalid GPU PCI address %q (expected dddd:bb:dd or dddd:bb:dd.0)", address)
		}
		address = normalizePCIAddress(address)
		if _, exists := ranges.gpuFrom[address]; exists {
			return nil, fmt.Errorf("duplicate GPU PCI address %q", address)
		}
		if err := checkBound("start time for GPU "+address, timestamp); err != nil {
			return nil, err
		}
		if timestamp.Before(time.Unix(0, 0)) {
			return nil, fmt.Errorf("start time for GPU %s must be a non-negative Unix timestamp", address)
		}
		if to != nil && !timestamp.Before(*to) {
			return nil, fmt.Errorf("start time for GPU %s must be less than end time", address)
		}
		ranges.gpuFrom[address] = timestamp
	}
	s := New(reader).(*sensor)
	s.ranges = ranges
	return s, nil
}

// checkBound rejects precision the journal cannot match, so a bound is never
// silently truncated onto the other side of an entry.
func checkBound(name string, at time.Time) error {
	if at.Nanosecond()%int(time.Microsecond) != 0 {
		return fmt.Errorf("%s must have at most microsecond precision", name)
	}
	return nil
}

// WithTimeBounds returns an independent sensor sharing the reader. Omitted bounds
// inherit this sensor's settings; per-GPU lower bounds retain their precedence.
func (s *sensor) WithTimeBounds(from, to *time.Time) (collect.Sensor, error) {
	if from == nil {
		from = s.ranges.from
	}
	if to == nil {
		to = s.ranges.to
	}
	return NewWithTimeRanges(s.reader, from, to, s.ranges.gpuFrom)
}

// WithCursor returns an independent sensor sharing the reader that scans the
// entries after cursor, a journal cursor from an earlier scan, up to to. The
// cursor replaces this sensor's node-wide and per-GPU start times; an omitted
// to inherits this sensor's end time. A scan that reaches an entry stamped
// after to stops there, so the next scan resumes from the entry before it.
func (s *sensor) WithCursor(cursor string, to *time.Time) (collect.Sensor, error) {
	if err := journal.ValidateCursor(cursor); err != nil {
		return nil, err
	}
	if to == nil {
		to = s.ranges.to
	}
	next, err := NewWithTimeRanges(s.reader, nil, to, nil)
	if err != nil {
		return nil, err
	}
	next.(*sensor).ranges.cursor = cursor
	return next, nil
}

func normalizePCIAddress(address string) string {
	return strings.TrimSuffix(strings.ToLower(address), ".0")
}

func (r timeRanges) excludes(at time.Time, message string) bool {
	// The end is inclusive and the start exclusive, so back-to-back windows
	// that share an edge report an entry stamped exactly on it once.
	if r.to != nil && at.After(*r.to) {
		return true
	}
	from := r.from
	if address := xidAddressRE.FindStringSubmatch(message); address != nil {
		if timestamp, ok := r.gpuFrom[normalizePCIAddress(address[1])]; ok {
			from = &timestamp
		}
	} else if from != nil {
		// Without a recoverable address, exclude only entries older than
		// every GPU's lower bound; an override may preserve older history.
		for _, timestamp := range r.gpuFrom {
			if timestamp.Before(*from) {
				value := timestamp
				from = &value
			}
		}
	}
	return from != nil && !at.After(*from)
}

// journalSeconds widens the node-wide bounds to whole seconds for journalctl;
// excludes cuts the exact edges.
func (r timeRanges) journalSeconds() (since, until *int64) {
	if r.from != nil {
		value := r.from.Unix()
		since = &value
	}
	if r.to != nil {
		value := r.to.Unix()
		if r.to.Nanosecond() != 0 {
			value++
		}
		until = &value
	}
	return since, until
}

func (r timeRanges) bounded() bool {
	return r.from != nil || r.to != nil || len(r.gpuFrom) > 0
}

func (r timeRanges) description() string {
	window := "boot"
	if r.cursor != "" {
		window += " after cursor"
	}
	if r.from != nil {
		window += " from=" + unixSeconds(*r.from)
	}
	if r.to != nil {
		window += " to=" + unixSeconds(*r.to)
	}
	addresses := make([]string, 0, len(r.gpuFrom))
	for address := range r.gpuFrom {
		addresses = append(addresses, address)
	}
	slices.Sort(addresses)
	for _, address := range addresses {
		window += fmt.Sprintf(" %s:from=%s", address, unixSeconds(r.gpuFrom[address]))
	}
	return window
}

// unixSeconds formats whole seconds as before and appends only the fraction a
// bound carries.
func unixSeconds(at time.Time) string {
	micros := at.Nanosecond() / int(time.Microsecond)
	if micros == 0 {
		return fmt.Sprintf("%d", at.Unix())
	}
	return strings.TrimRight(fmt.Sprintf("%d.%06d", at.Unix(), micros), "0")
}
