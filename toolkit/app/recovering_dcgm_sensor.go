// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/dsx-ai-factory/health-validation/collect"
	"github.com/dsx-ai-factory/health-validation/collect/observation"
	"github.com/dsx-ai-factory/health-validation/collect/sensorids"
	dcgmsource "github.com/dsx-ai-factory/health-validation/collect/source/dcgm"
)

type recoveringDCGMSensor struct {
	open    func(ctx context.Context, cycle *collect.Cycle) (dcgmSession, error)
	session dcgmSession
	// info holds the session's mode and refusal outside mu, so they stay
	// readable while a timed-out native call still holds the sensor.
	info    atomic.Pointer[[2]string]
	signals collect.Signals
	mu      sync.Mutex
	// closePending marks a session closeAfterCommand found busy, so the next
	// Measure closes it instead of carrying it into another command.
	closePending atomic.Bool
}

func (*recoveringDCGMSensor) ID() string                 { return sensorids.DCGM }
func (s *recoveringDCGMSensor) Signals() collect.Signals { return slices.Clone(s.signals) }

func (s *recoveringDCGMSensor) Measure(ctx context.Context, opts ...collect.OpOption) (*observation.ObservationBatch, error) {
	if !s.mu.TryLock() {
		return nil, dcgmsource.ErrInUse
	}
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.closePending.Swap(false) || (s.session.closed != nil && s.session.closed()) {
		if err := s.closeLocked(); err != nil {
			if errors.Is(err, dcgmsource.ErrInUse) {
				s.closePending.Store(true)
				return nil, err
			}
			slog.Warn("DCGM source cleanup before reopening failed", "error", err)
		}
	}
	if s.session.sensor == nil {
		session, err := s.open(ctx, collect.NewOp(opts...).Cycle())
		if err != nil {
			return nil, err
		}
		s.session = session
		s.info.Store(&[2]string{session.mode, session.refusal})
	}
	return s.session.sensor.Measure(ctx, opts...)
}

func (s *recoveringDCGMSensor) Close() error {
	if !s.mu.TryLock() {
		return dcgmsource.ErrInUse
	}
	defer s.mu.Unlock()
	return s.closeLocked()
}

// sessionInfo reports the open session's mode and refusal.
func (s *recoveringDCGMSensor) sessionInfo() (mode, refusal string) {
	if info := s.info.Load(); info != nil {
		return info[0], info[1]
	}
	return "", ""
}

// closeAfterCommand ends an embedded session, so a process that keeps the App
// does not keep a DCGM engine running between commands, and a session whose
// embedded start was refused, so the next command chooses again. Any other
// standalone session stays open for the next command. A session still busy
// with a native call is closed by the next Measure instead.
func (s *recoveringDCGMSensor) closeAfterCommand() error {
	if !s.mu.TryLock() {
		s.closePending.Store(true)
		return dcgmsource.ErrInUse
	}
	defer s.mu.Unlock()
	if s.session.mode != dcgmModeEmbedded && s.session.refusal == "" {
		return nil
	}
	err := s.closeLocked()
	if errors.Is(err, dcgmsource.ErrInUse) {
		s.closePending.Store(true)
	}
	return err
}

// Keep a busy source until its native calls and final cleanup have finished.
func (s *recoveringDCGMSensor) closeLocked() error {
	if s.session.close == nil {
		return nil
	}
	err := s.session.close()
	if errors.Is(err, dcgmsource.ErrInUse) {
		return err
	}
	s.session = dcgmSession{}
	s.info.Store(nil)
	return err
}
