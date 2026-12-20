// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/dsx-ai-factory/health-validation/catalog"
	"github.com/dsx-ai-factory/health-validation/catalog/health"
	"github.com/dsx-ai-factory/health-validation/collect"
	xidsignals "github.com/dsx-ai-factory/health-validation/collect/signals/xid"
	"github.com/dsx-ai-factory/health-validation/toolkit"
	"github.com/dsx-ai-factory/health-validation/toolkit/internal/collectbridge"
	"github.com/dsx-ai-factory/health-validation/toolkit/internal/gpuinventory"
)

type evaluationRequest struct {
	xidJournal       collect.Sensor
	xidClaim         *boundedXidClaim
	Cadence          *health.SchedulingCadence
	NodeID           string
	xidCursor        string
	ExecutionContext health.ExecutionContext
	audit            bool
	includeActive    bool
}

type boundedXidClaim struct {
	sensor collect.Sensor
	index  int
}

// cursorXidSource is an Xid source that can read from a journal cursor.
type cursorXidSource interface {
	WithCursor(cursor string, to *time.Time) (collect.Sensor, error)
}

// claimedXidSource returns the caller sensor that supplies the Xid signals and
// its index, or -1 when the built-in journal sensor does. A valid claim includes
// the whole family, including the scan marker.
func (a *App) claimedXidSource() (collect.Sensor, int) {
	for i, source := range a.collectSources {
		if slices.Contains(source.claims, xidsignals.ScanWindow.ID()) {
			return source.sensor, i
		}
	}
	return nil, -1
}

// resultXidCursor returns where this request's Xid scan ended, or the cursor
// passed in when there is none. The scan must have been accepted: one that
// finishes as its deadline expires is discarded, and its cursor would move a
// consumer past entries that were never evaluated.
func (a *App) resultXidCursor(request evaluationRequest, sensors []toolkit.Sensor) string {
	accepted := slices.ContainsFunc(sensors, func(s toolkit.Sensor) bool {
		bridged, ok := s.(*collectbridge.Sensor)
		return ok && bridged.Accepted(xidsignals.ScanWindow.ID())
	})
	if !accepted {
		return request.xidCursor
	}
	source, claim := a.claimedXidSource()
	if claim < 0 {
		source = request.xidJournal
	}
	if reporter, ok := source.(interface{ JournalCursor() string }); ok && !isNilCollectInput(source) {
		if cursor := reporter.JournalCursor(); cursor != "" {
			return cursor
		}
	}
	return request.xidCursor
}

// evaluateOnce owns only per-request state. Its caller owns backend and source
// lifetime, output, and metrics publication after the verdict is delivered.
func (a *App) evaluateOnce(ctx context.Context, cfg *Config, request evaluationRequest) (health.NodeVerdict, error) {
	if contextErr := ctx.Err(); contextErr != nil {
		return health.NodeVerdict{}, contextErr
	}
	cycle, err := newCycle(collectionTimeout(cfg))
	if err != nil {
		return health.NodeVerdict{}, err
	}
	a.host.setDCGMHealthWatch(cfg.DCGMHealth.watchOptions())
	inventory := a.host.gpuInventory()
	snapshot := inventory.Snapshot(ctx, cycle)
	arch, discoveryErr := gpuinventory.Architecture(snapshot)
	if contextErr := ctx.Err(); contextErr != nil {
		return health.NodeVerdict{}, contextErr
	}
	if discoveryErr != nil {
		slog.Warn("architecture discovery failed", "err", discoveryErr)
		verdict := discoveryFailureVerdict(discoveryErr, errors.Is(inventory.Cause(cycle), gpuinventory.ErrSourceBusy))
		verdict.NodeID = request.NodeID
		verdict.XidCursor = request.xidCursor
		return verdict, nil
	}
	warnUnknownArchitecture(slog.Default(), arch, snapshot)
	driverVersion, ok := gpuinventory.DriverVersion(snapshot)
	if !ok {
		slog.Warn("driver version unreadable; continuing without it")
	}
	cat, timeout, err := buildCatalog(cfg, a.customChecks, arch, driverVersion, request.ExecutionContext)
	if err != nil {
		return health.NodeVerdict{}, err
	}
	if request.audit {
		if auditErr := a.auditOverrides(cat); auditErr != nil {
			return health.NodeVerdict{}, fmt.Errorf("audit threshold overrides: %w", auditErr)
		}
	}
	runnable, err := cat.RunnableChecks(catalog.EvaluationOptions{
		Cadence:       request.Cadence,
		IncludeActive: request.includeActive,
	})
	if err != nil {
		return health.NodeVerdict{}, fmt.Errorf("select runnable checks: %w", err)
	}
	collectionApp := a
	if claim := request.xidClaim; claim != nil {
		scoped := *a
		scoped.collectSources = slices.Clone(a.collectSources)
		scoped.collectSources[claim.index].sensor = claim.sensor
		collectionApp = &scoped
	}
	sensors, err := collectionApp.sensorsContext(ctx, cycle, requiredFor(runnable), request.xidJournal)
	if err != nil {
		return health.NodeVerdict{}, fmt.Errorf("register collect sensors: %w", err)
	}
	if contextErr := ctx.Err(); contextErr != nil {
		return health.NodeVerdict{}, contextErr
	}
	verdict, err := toolkit.CollectWithContext(ctx, cat, toolkit.CollectionOptions{
		Cadence:       request.Cadence,
		Timeout:       timeout,
		IncludeActive: request.includeActive,
	}, sensors...)
	if err != nil {
		return health.NodeVerdict{}, err
	}
	mode, refusal := a.dcgmSessionInfo()
	annotateDCGMMode(&verdict, cat, mode, refusal, a.collectSources)
	verdict.NodeID = request.NodeID
	verdict.XidCursor = collectionApp.resultXidCursor(request, sensors)
	return verdict, nil
}
