// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/dsx-ai-factory/health-validation/collect"
	"github.com/dsx-ai-factory/health-validation/collect/observation"
	dcgmsource "github.com/dsx-ai-factory/health-validation/collect/source/dcgm"
)

// connectionNotValid is the status of a hostengine connect that nothing
// answered. A connect timeout or a refused socket reports it too, which is why
// embedded DCGM starts only after the node checks pass.
const connectionNotValid = "DCGM_ST_CONNECTION_NOT_VALID"

const dcgmModeEmbedded = "embedded"

// dcgmOpened is one DCGM source and the sensor that reads it.
type dcgmOpened struct {
	sensor collect.Sensor
	close  func() error
	closed func() bool
	// probe connects to, or starts, DCGM and reports why it could not.
	probe func(context.Context, *collect.Cycle) *observation.CollectionError
}

// dcgmSession is the source the DCGM sensor reads, in dcgmModeStandalone or
// dcgmModeEmbedded. refusal says why embedded DCGM was considered but not
// started.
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
	allowEmbedded     bool
	addressSet        bool
	debugToStdout     bool
}

// chooseDCGMSession opens the hostengine and, when none answers and the node
// allows it, starts DCGM inside this process instead. A refused start keeps
// the failed standalone session, so its checks fail as they would without the
// fallback. sticky skips the hostengine once this process has run embedded
// DCGM, because DCGM keeps the first mode for the life of the process.
func chooseDCGMSession(ctx context.Context, cycle *collect.Cycle, choice dcgmChoice, sticky bool) (dcgmSession, error) {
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
	if err != nil {
		if sticky {
			return dcgmSession{}, fmt.Errorf("embedded DCGM not started: %w", err)
		}
		slog.Warn("no DCGM hostengine answered; embedded DCGM not started", "reason", err)
		standalone.refusal = err.Error()
		return standalone, nil
	}
	if !sticky {
		if closeErr := standalone.close(); closeErr != nil {
			slog.Debug("close the unanswered DCGM hostengine source", "error", closeErr)
		}
	}
	slog.Warn("no DCGM hostengine answered; started embedded DCGM for this run")
	return embedded, nil
}

func startEmbeddedDCGM(ctx context.Context, cycle *collect.Cycle, choice dcgmChoice) (dcgmSession, error) {
	if err := ctx.Err(); err != nil {
		return dcgmSession{}, err
	}
	if choice.debugToStdout {
		return dcgmSession{}, errors.New("__DCGM_DBG_FILE is -, which would write DCGM logs into the JSON on stdout")
	}
	if err := choice.hostengineEnabled(); err != nil {
		return dcgmSession{}, err
	}
	if err := choice.checkOtherEngines(); err != nil {
		return dcgmSession{}, err
	}
	release, err := choice.lock()
	if err != nil {
		return dcgmSession{}, err
	}
	opened, err := choice.openEmbedded()
	if err != nil {
		return dcgmSession{}, errors.Join(err, release())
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
	if failure := opened.probe(ctx, cycle); failure != nil {
		return dcgmSession{}, errors.Join(
			fmt.Errorf("start embedded DCGM: %s (%s)", failure.GetDetail(), failure.GetSourceError()), stop())
	}
	// The scan and the start are not atomic; a hostengine that came up between
	// them would now run beside this engine.
	if err := choice.checkOtherEngines(); err != nil {
		return dcgmSession{}, errors.Join(err, stop())
	}
	opened.close = stop
	return dcgmSession{dcgmOpened: opened, mode: dcgmModeEmbedded}, nil
}
