// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"

	"github.com/dsx-ai-factory/health-validation/collect"
	"github.com/dsx-ai-factory/health-validation/collect/observation"
	dcgmsource "github.com/dsx-ai-factory/health-validation/collect/source/dcgm"
)

// connectionNotValid is the status of a hostengine connect that nothing
// answered. A connect timeout or a refused socket reports it too, which is why
// embedded DCGM starts only after the node checks pass.
const connectionNotValid = "DCGM_ST_CONNECTION_NOT_VALID"

const dcgmModeEmbedded = "embedded"

// embeddedDCGMStarted is set once this process starts embedded DCGM. DCGM keeps
// that mode for the life of the process, so later sessions, in any App, cannot
// use a hostengine.
var embeddedDCGMStarted atomic.Bool

// dcgmOpened is one DCGM source and the sensor that reads it.
type dcgmOpened struct {
	sensor collect.Sensor
	close  func() error
	closed func() bool
	// probe connects to, or starts, DCGM and reports why it could not.
	probe func(context.Context, *collect.Cycle) *observation.CollectionError
}

// dcgmSession is the source the DCGM sensor reads, in dcgmModeStandalone or
// dcgmModeEmbedded. refusal is the message checks carry when the fallback was
// tried and gave no working engine: not started, failed to start, started then
// stopped, or still in its first native call.
type dcgmSession struct {
	dcgmOpened
	mode    string
	refusal string
}

// dcgmChoice is what chooseDCGMSession needs from the node.
type dcgmChoice struct {
	openStandalone    func() (dcgmOpened, error)
	openEmbedded      func() (dcgmOpened, error)
	checkOtherEngines func() error
	hostengineEnabled func() error
	lock              func() (release func() error, err error)
	// started records that this process started embedded DCGM; production
	// passes &embeddedDCGMStarted.
	started       *atomic.Bool
	allowEmbedded bool
	addressSet    bool
	debugToStdout bool
}

// chooseDCGMSession opens the hostengine and, when none answers and the node
// allows it, starts DCGM inside this process instead. A refused start keeps
// the failed standalone session, so its checks fail as they would without the
// fallback. Once this process has started embedded DCGM it skips the
// hostengine, because DCGM keeps the first mode for the life of the process.
func chooseDCGMSession(ctx context.Context, cycle *collect.Cycle, choice dcgmChoice) (dcgmSession, error) {
	sticky := choice.started.Load()
	if sticky && (!choice.allowEmbedded || choice.addressSet) {
		return dcgmSession{}, errors.New("this process already started embedded DCGM, which DCGM keeps until the process exits, so it cannot use a DCGM hostengine")
	}
	var standalone dcgmSession
	if !sticky {
		opened, err := choice.openStandalone()
		if err != nil {
			return dcgmSession{}, err
		}
		standalone = dcgmSession{dcgmOpened: opened, mode: dcgmModeStandalone}
		if !choice.allowEmbedded || choice.addressSet {
			return standalone, nil
		}
		if failure := opened.probe(ctx, cycle); failure.GetSourceError() != connectionNotValid || ctx.Err() != nil {
			return standalone, nil
		}
	}
	embedded, err := startEmbeddedDCGM(ctx, cycle, choice)
	switch {
	case err != nil && embedded.sensor == nil && sticky:
		return dcgmSession{}, err
	case err != nil && embedded.sensor == nil:
		slog.Warn("no DCGM hostengine answered; embedded DCGM not started", "reason", err)
		standalone.refusal = err.Error()
		return standalone, nil
	case err != nil:
		// The engine is still in a native call and could not be stopped; keep
		// it as the session so a later Close stops it.
		slog.Warn("no DCGM hostengine answered; embedded DCGM did not finish starting", "reason", err)
		embedded.refusal = err.Error()
	default:
		slog.Warn("no DCGM hostengine answered; started embedded DCGM for this run")
	}
	if !sticky {
		if closeErr := standalone.close(); closeErr != nil {
			slog.Debug("close the unanswered DCGM hostengine source", "error", closeErr)
		}
	}
	return embedded, nil
}

func startEmbeddedDCGM(ctx context.Context, cycle *collect.Cycle, choice dcgmChoice) (dcgmSession, error) {
	notStarted := func(err error) (dcgmSession, error) {
		return dcgmSession{}, fmt.Errorf("embedded DCGM not started: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return notStarted(err)
	}
	if choice.debugToStdout {
		return notStarted(errors.New("__DCGM_DBG_FILE is -, which would write DCGM logs into the JSON on stdout"))
	}
	if err := choice.hostengineEnabled(); err != nil {
		return notStarted(err)
	}
	if err := choice.checkOtherEngines(); err != nil {
		return notStarted(err)
	}
	release, err := choice.lock()
	if err != nil {
		return notStarted(err)
	}
	opened, err := choice.openEmbedded()
	if err != nil {
		return notStarted(errors.Join(err, release()))
	}
	closeEngine := opened.close
	stop := func() error {
		// A busy close keeps the engine, so it keeps the lock too.
		if err := closeEngine(); errors.Is(err, dcgmsource.ErrInUse) {
			return err
		} else if err != nil {
			return errors.Join(err, release())
		}
		return release()
	}
	opened.close = stop
	session := dcgmSession{dcgmOpened: opened, mode: dcgmModeEmbedded}
	// fail stops the engine, or returns it when a native call still holds it,
	// so its cleanup is not lost.
	fail := func(outcome string, cause error) (dcgmSession, error) {
		err := stop()
		if errors.Is(err, dcgmsource.ErrInUse) {
			choice.started.Store(true)
			return session, fmt.Errorf("embedded DCGM is still in its first native call: %w", cause)
		}
		return dcgmSession{}, errors.Join(fmt.Errorf("%s: %w", outcome, cause), err)
	}
	if failure := opened.probe(ctx, cycle); failure != nil {
		reason := failure.GetDetail()
		if status := failure.GetSourceError(); status != "" {
			reason += " (" + status + ")"
		}
		// dcgmInit and the embedded start fail only with DCGM_ST_INIT_ERROR, and a
		// failure before them, such as a process already in standalone mode or an
		// expired context, carries no DCGM status. Any other status came after the
		// engine started, and DCGM then keeps embedded mode for the process.
		if status := failure.GetSourceError(); status == "" || status == "DCGM_ST_INIT_ERROR" {
			return fail("embedded DCGM failed to start", errors.New(reason))
		}
		choice.started.Store(true)
		return fail("embedded DCGM started, then stopped", errors.New(reason))
	}
	choice.started.Store(true)
	// The scan and the start are not atomic; a hostengine that came up between
	// them would now run beside this engine.
	if err := choice.checkOtherEngines(); err != nil {
		return fail("embedded DCGM started, then stopped", err)
	}
	return session, nil
}
