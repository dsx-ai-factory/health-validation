// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"

	"github.com/dsx-ai-factory/health-validation/collect"
	"github.com/dsx-ai-factory/health-validation/collect/observation"
	"github.com/dsx-ai-factory/health-validation/collect/sensorids"
	dcgmsource "github.com/dsx-ai-factory/health-validation/collect/source/dcgm"
)

type recoveringDCGMSensor struct {
	open    func(ctx context.Context, cycle *collect.Cycle, sticky bool) (dcgmSession, error)
	session dcgmSession
	signals collect.Signals
	mu      sync.Mutex
	// embedded stays set once a session ran embedded DCGM, because DCGM keeps
	// the first mode for the life of the process.
	embedded bool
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
	if s.session.closed != nil && s.session.closed() {
		if err := s.closeLocked(); err != nil {
			if errors.Is(err, dcgmsource.ErrInUse) {
				return nil, err
			}
			slog.Warn("DCGM source cleanup before reopening failed", "error", err)
		}
	}
	if s.session.sensor == nil {
		session, err := s.open(ctx, collect.NewOp(opts...).Cycle(), s.embedded)
		if err != nil {
			return nil, err
		}
		s.session = session
		s.embedded = s.embedded || session.mode == dcgmModeEmbedded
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

// sessionInfo reports the open session's mode and refusal. A sensor busy with
// a native call reports nothing.
func (s *recoveringDCGMSensor) sessionInfo() (mode, refusal string) {
	if !s.mu.TryLock() {
		return "", ""
	}
	defer s.mu.Unlock()
	return s.session.mode, s.session.refusal
}

// closeEmbedded ends an embedded session, so a process that keeps the App does
// not keep a DCGM engine running between commands. A standalone session stays
// open for the next command.
func (s *recoveringDCGMSensor) closeEmbedded() error {
	if !s.mu.TryLock() {
		return dcgmsource.ErrInUse
	}
	defer s.mu.Unlock()
	if s.session.mode != dcgmModeEmbedded {
		return nil
	}
	return s.closeLocked()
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
	return err
}
