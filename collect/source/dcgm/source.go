// SPDX-FileCopyrightText: Copyright (c) 2024, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package dcgm

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/dsx-ai-factory/health-validation/collect"
	"github.com/dsx-ai-factory/health-validation/collect/observation"
)

// Name identifies DCGM as an observation source.
const Name = "dcgm"

const defaultGroupNamePrefix = "shared-signal-collection"

// ErrInUse indicates that a native call is already active and cannot be
// canceled safely.
var ErrInUse = errors.New("DCGM native call already in progress")

var errClosed = errors.New("DCGM source is closed")

// This process-wide lock prevents another call from entering DCGM while a
// timed-out cgo call may still be running. go-dcgm already coordinates
// Init and Shutdown, so this package does not add another reference count.
var defaultNativeCallMu sync.Mutex

// go-dcgm ignores the mode and address of every Init while an earlier Init is
// still open, so sources record the first successful mode here and reject any
// other mode. While the first source is open, a later standalone source with
// another address reads the first source's hostengine. Sources open at the same
// time share one DCGM connection and its field watches, so closing one stops
// the field updates the others read; keep one source open per process. The mode
// stays set after every source closes, because re-initializing libdcgm in
// another mode after go-dcgm's final Shutdown is untested. It is read and
// written only while holding defaultNativeCallMu.
var defaultProcessMode sessionMode

// StandaloneOptions configures a connection to an external DCGM hostengine.
type StandaloneOptions struct {
	// WatchPolicy optionally sets sampling intervals. Nil retains the native
	// 30-second watch and its cache settings. The policy is copied now; invalid
	// intervals fail metric registration or collection before native setup.
	WatchPolicy *WatchPolicy
	// HealthWatch optionally configures health sampling and retention. Nil uses
	// 30 seconds and 10 minutes. Invalid values affect only health registration.
	HealthWatch *HealthWatchOptions
	// Address is the hostengine endpoint. Empty defaults to localhost.
	//
	// Deprecated: Use Endpoints. NewStandaloneSource turns Address and
	// IsSocket into a one-entry Endpoints list.
	Address string
	// GroupNamePrefix identifies this consumer in DCGM group listings.
	// The source appends the process ID, a process-local sequence, and an
	// optional policy group index before the "-fields" suffix for metrics,
	// or "-health" for its health group. Empty uses "shared-signal-collection".
	GroupNamePrefix string
	// Endpoints lists hostengine addresses in order of preference. Each new
	// connection uses the first that answers. When set, Address and IsSocket
	// are ignored.
	Endpoints []Endpoint
	// IsSocket indicates that Address is a Unix domain socket path.
	//
	// Deprecated: Use Endpoints.
	IsSocket bool
	// LiveMetrics reads metric fields from the driver on each read instead of
	// the hostengine's cache. A cached sample can be as old as the watch
	// interval of whichever client already watches the field, since a new
	// watch does not trigger a sample for an already-watched field.
	LiveMetrics bool
}

// EmbeddedOptions configures DCGM started inside this process.
type EmbeddedOptions struct {
	// WatchPolicy optionally sets sampling intervals, as in StandaloneOptions.
	WatchPolicy *WatchPolicy
	// HealthWatch configures health sampling and retention, as in StandaloneOptions.
	HealthWatch *HealthWatchOptions
	// GroupNamePrefix names this source's DCGM groups. An embedded engine
	// opens no listener, so no other process can list the group. The source
	// appends the process ID and a process-local sequence before the "-fields"
	// or "-health" suffix. Empty uses "shared-signal-collection".
	GroupNamePrefix string
}

func metricWatchName(prefix string, processID int, sequence uint64) string {
	prefix = strings.TrimSpace(prefix)
	if prefix == "" {
		prefix = defaultGroupNamePrefix
	}
	return fmt.Sprintf("%s-%d-%d", prefix, processID, sequence)
}

// Source owns one lazy DCGM client reference. go-dcgm serializes and
// reference-counts Init/Shutdown process-wide; each successful Init returns
// one balanced cleanup function retained here.
type Source struct {
	native                   nativeAPI
	configurationError       error
	healthConfigurationError error
	// Production sources share this lock and fail fast when it is held. The lock
	// protects native calls and the source state changed by those calls.
	nativeCallMu               *sync.Mutex
	session                    *clientSession
	initializationFailure      error
	initializationFailureCycle *collect.Cycle
	processMode                *sessionMode
	metricFamilies             map[string][]string
	healthSystems              uint64
	watchRegistrationFrozen    atomic.Bool
	closed                     atomic.Bool
	mode                       sessionMode
}

// clientSession owns the client reference and watches for one successful Init.
type clientSession struct {
	metricWatches           map[string]metricWatch
	connectionFailure       error
	refreshFailure          error
	gpuHealthWatches        map[uint]healthWatch
	pendingGPUHealthCleanup map[uint]healthWatch
	switchHealthWatch       healthWatch
	clientCleanup           func() error
	connectionFailureCycle  *collect.Cycle
	refreshFailureCycle     *collect.Cycle
	// The hostengine's DCGM version, read once: a restarted hostengine gets a
	// new session.
	hostengineVersion     string
	hostengineVersionRead bool
}

// NewStandaloneSource creates a source connected to an external DCGM
// hostengine.
func NewStandaloneSource(options StandaloneOptions) *Source {
	policy, err := freezeWatchPolicy(options.WatchPolicy)
	options.WatchPolicy = policy
	if len(options.Endpoints) == 0 {
		address := options.Address
		if address == "" {
			address = "localhost"
		}
		options.Endpoints = []Endpoint{{Address: address, IsSocket: options.IsSocket}}
	} else {
		options.Endpoints = slices.Clone(options.Endpoints)
	}
	options.Address, options.IsSocket = "", false
	healthOptions, healthErr := freezeHealthWatchOptions(options.HealthWatch)
	options.HealthWatch = healthOptions
	source := newSource(newNative(options, standaloneMode), &defaultNativeCallMu)
	source.configurationError = err
	source.healthConfigurationError = healthErr
	source.mode = standaloneMode
	source.processMode = &defaultProcessMode
	return source
}

// NewEmbeddedSource creates a source that starts DCGM inside this process on
// its first collection and shuts it down on Close. It never checks for another
// DCGM engine on the node; the caller must. It is meant for short-lived one-shot
// processes; long-running agents should use NewStandaloneSource. A process runs
// DCGM in one mode, so a source of the other mode reports NOT_CONFIGURED.
func NewEmbeddedSource(options EmbeddedOptions) *Source {
	policy, err := freezeWatchPolicy(options.WatchPolicy)
	healthOptions, healthErr := freezeHealthWatchOptions(options.HealthWatch)
	source := newSource(newNative(StandaloneOptions{GroupNamePrefix: options.GroupNamePrefix, WatchPolicy: policy, HealthWatch: healthOptions}, embeddedMode), &defaultNativeCallMu)
	source.configurationError = err
	source.healthConfigurationError = healthErr
	source.mode = embeddedMode
	source.processMode = &defaultProcessMode
	return source
}

func newSource(native nativeAPI, nativeCallMu *sync.Mutex) *Source {
	return &Source{native: native, nativeCallMu: nativeCallMu}
}

// ID identifies this source to sensors and observations.
func (*Source) ID() string { return Name }

// AddMetricsToWatch registers metrics for lazy watch setup. Sensors may call
// it more than once during setup; duplicate signals are ignored. The
// first metric or health read freezes registration; inventory reads leave it
// open. Metric and health watches are created lazily.
//
// AddMetricsToWatch must not run concurrently with collection or Close.
func (source *Source) AddMetricsToWatch(signalIDs []string) error {
	if source.closed.Load() {
		return fmt.Errorf("DCGM source is closed")
	}
	if source.configurationError != nil {
		return source.configurationError
	}
	if source.registrationFrozen() {
		return fmt.Errorf("DCGM source collection already started")
	}
	if len(signalIDs) == 0 {
		return fmt.Errorf("at least one DCGM metric signal is required")
	}

	for _, signalID := range signalIDs {
		if strings.TrimSpace(signalID) == "" {
			return fmt.Errorf("DCGM metric signal is required")
		}
	}
	if source.metricFamilies == nil {
		source.metricFamilies = make(map[string][]string)
	}
	for _, signalID := range signalIDs {
		family := metricWatchFamily(signalID)
		if !slices.Contains(source.metricFamilies[family], signalID) {
			source.metricFamilies[family] = append(source.metricFamilies[family], signalID)
		}
	}
	return nil
}

// registrationFrozen reports whether a metric or health read has fixed the
// requested signals and health systems for this source's lifetime.
func (source *Source) registrationFrozen() bool {
	return source.watchRegistrationFrozen.Load()
}

// startNativeCall enters DCGM without waiting. After it succeeds, the caller
// must defer finishNativeCall.
func (source *Source) startNativeCall() error {
	if !source.nativeCallMu.TryLock() {
		return ErrInUse
	}
	if source.closed.Load() {
		source.nativeCallMu.Unlock()
		return errClosed
	}
	return nil
}

// finishNativeCall releases the process-wide native-call lock.
func (source *Source) finishNativeCall() {
	source.nativeCallMu.Unlock()
}

// ensureInitialized attempts client initialization once per cycle after failure.
func (source *Source) ensureInitialized(cycle *collect.Cycle) error {
	if source.closed.Load() {
		return errClosed
	}
	if source.session != nil {
		return nil
	}
	if source.initializationFailure != nil {
		if source.initializationFailureCycle == cycle {
			return source.initializationFailure
		}
		source.initializationFailure = nil
		source.initializationFailureCycle = nil
	}
	if source.configurationError != nil {
		return source.configurationError
	}
	if source.processMode != nil && *source.processMode != 0 && *source.processMode != source.mode {
		return &dcgmError{
			category: observation.CollectionErrorCategoryNotConfigured,
			detail: fmt.Sprintf("this process set DCGM to %s mode with its first DCGM source and keeps that mode until it exits; this source uses %s mode",
				*source.processMode, source.mode),
		}
	}
	clientCleanup, err := source.native.Init()
	if err != nil {
		source.initializationFailure = err
		source.initializationFailureCycle = cycle
		return err
	}
	if source.processMode != nil && *source.processMode == 0 {
		*source.processMode = source.mode
	}
	source.session = &clientSession{clientCleanup: clientCleanup}
	return nil
}

type metricWatch struct {
	err     error
	cleanup func() error
	// pending marks a watch whose first refresh has not succeeded, so a cached
	// read may find no sample yet.
	pending bool
}

// Each measurement family has an independent watch, created on first read and
// released with the session.
func (source *Source) ensureMetricWatch(session *clientSession, family string) error {
	if source.closed.Load() {
		return errClosed
	}
	if watch, ok := session.metricWatches[family]; ok {
		return watch.err
	}
	if session.metricWatches == nil {
		session.metricWatches = make(map[string]metricWatch)
	}
	groups, err := source.native.MetricWatchGroups(source.metricFamilies[family])
	if err != nil {
		session.metricWatches[family] = metricWatch{err: err}
		return err
	}
	cleanup, err := source.native.WatchMetrics(groups)
	if err == nil && cleanup == nil {
		err = fmt.Errorf("DCGM metric watch returned no cleanup function")
	}
	session.metricWatches[family] = metricWatch{cleanup: cleanup, err: err, pending: err == nil}
	// A metric-only source closes once no registered family can be watched.
	// Until then, other families and health watches still use the client.
	if err != nil && source.healthSystems == 0 && !errors.Is(err, errConnectionNotValid) && source.metricWatchesFailed(session) {
		return errors.Join(err, source.closeLocked())
	}
	return err
}

// refreshMetricWatches runs one hostengine update pass for every pending watch
// in the session. A failure leaves them pending and is reused for the rest of
// the cycle, so each GPU read does not wait on another refresh; the next
// cycle retries.
func (source *Source) refreshMetricWatches(session *clientSession, cycle *collect.Cycle) error {
	if session.refreshFailure != nil && session.refreshFailureCycle == cycle {
		return session.refreshFailure
	}
	if err := source.native.RefreshMetrics(); err != nil {
		session.refreshFailure, session.refreshFailureCycle = err, cycle
		return err
	}
	session.refreshFailure, session.refreshFailureCycle = nil, nil
	for family, watch := range session.metricWatches {
		if watch.pending {
			watch.pending = false
			session.metricWatches[family] = watch
		}
	}
	return nil
}

func (source *Source) metricWatchesFailed(session *clientSession) bool {
	for family := range source.metricFamilies {
		if watch, ok := session.metricWatches[family]; !ok || watch.err == nil {
			return false
		}
	}
	return true
}

// Closed reports whether the source has stopped accepting native work.
// Cleanup may still be pending.
func (source *Source) Closed() bool { return source.closed.Load() }

// Close stops new native work and attempts metric cleanup and health-group
// destruction before releasing the client reference. Native health sampling may
// remain in an external hostengine. Cleanup errors are returned without retry;
// ErrInUse requires another Close after the native call finishes.
func (source *Source) Close() error {
	// A busy close is still a close request. The in-flight call may finish,
	// but subsequent operations must not enter DCGM.
	source.closed.Store(true)
	if !source.nativeCallMu.TryLock() {
		return ErrInUse
	}
	defer source.nativeCallMu.Unlock()
	return source.closeLocked()
}

// closeLocked stops further reads and releases the session under the native gate.
func (source *Source) closeLocked() error {
	source.closed.Store(true)
	return source.releaseSession()
}

// releaseSession consumes valid watch cleanups before releasing the client.
// The caller must hold the native-call gate.
func (source *Source) releaseSession() (result error) {
	session := source.session
	source.session = nil
	if session == nil {
		return nil
	}
	if clientCleanup := session.clientCleanup; clientCleanup != nil {
		defer func() { result = errors.Join(result, clientCleanup()) }()
	}
	if session.connectionFailure != nil {
		return nil
	}
	var failures []error
	for _, watch := range session.metricWatches {
		if watch.cleanup != nil {
			failures = append(failures, watch.cleanup())
		}
	}
	for _, health := range session.gpuHealthWatches {
		failures = append(failures, health.Close())
	}
	for _, health := range session.pendingGPUHealthCleanup {
		failures = append(failures, health.Close())
	}
	if health := session.switchHealthWatch; health != nil {
		failures = append(failures, health.Close())
	}
	return errors.Join(failures...)
}
