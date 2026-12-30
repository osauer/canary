// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regimecore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/regime"
	"github.com/osauer/canary/v5/internal/rpc"
)

// SnapshotStateKind is versioned in the authoritative key rather than
// inside the document. The document is one complete RegimeSnapshotResult with
// response-only AuthorityHealth removed and its gamma curves named, not
// repeated (gamma_curves.go).
const SnapshotStateKind = "regime_snapshot.current.v1"

var (
	ErrSnapshotRefreshIncomplete       = errors.New("regime snapshot refresh was incomplete")
	errRegimeSnapshotRefreshMissing    = errors.New("regime snapshot refresh function is required")
	errRegimeSnapshotRefreshSuppressed = errors.New("regime snapshot refresh retry is not due")
	errRegimeSnapshotProjectionPending = errors.New("regime snapshot projection repair is pending")
	errRegimeSnapshotClockInvalid      = errors.New("regime snapshot authority clock is behind its last successful commit")
)

// SnapshotStateStore is deliberately the narrow corestore surface the
// cache needs. Production passes daemon.db's *corestore.Store; tests can use a
// faulting adapter without introducing a second persistence authority.
type SnapshotStateStore interface {
	GetStateDocument(context.Context, string, string) (corestore.StateDocument, bool, error)
	SaveStateDocuments(context.Context, corestore.StateCommit, func([]corestore.StateDocument) (corestore.StateCommit, error)) ([]corestore.StateDocument, error)
}

// SnapshotPublication is the identity of one committed snapshot: its revision,
// its commit time and its fingerprint.
type SnapshotPublication struct {
	Revision    int64
	PublishedAt time.Time
	Fingerprint rpc.Fingerprint
}

// SnapshotProjections derives from one candidate what is committed with it:
// the streaks, the rule-stage latch, the decision and the receipt.
type SnapshotProjections interface {
	// Project returns what lands in the commit of the publication. It runs
	// within that commit, so it calls neither the store nor anything that
	// waits for it. An error stops the publication: nothing is written and the
	// last good snapshot stays.
	Project(SnapshotPublication) (corestore.StateCommit, error)
	// Install makes the committed projections what the daemon reads. It runs
	// once, after the commit and before the new snapshot is served. After an
	// error, or when the commit cannot vouch for itself, the snapshot is held
	// back until a repair has read the projections from the store.
	Install(context.Context, SnapshotPublication) error
}

// SnapshotPrepareFunc reads what the projections of a candidate are judged on,
// just before its commit. It never runs for an incomplete or failed refresh.
type SnapshotPrepareFunc func(context.Context) (SnapshotProjections, error)

// SnapshotRefreshFunc acquires and fully composes one candidate regime
// snapshot. Complete reports orchestration completeness, not whether every
// upstream row is healthy: a completed fan-out may truthfully contain typed
// error or unavailable rows. The cache never publishes when Complete is false.
// The optional prepare closure is the only place to commit staged daemon-side
// evidence, which must not get ahead of the snapshot.
type SnapshotRefreshFunc func(context.Context) (*rpc.RegimeSnapshotResult, bool, SnapshotPrepareFunc, error)

// SnapshotCacheOptions are the settings a SnapshotCache cannot choose for
// itself.
type SnapshotCacheOptions struct {
	// FreshFor is an operational cache window supplied by the daemon. It is
	// intentionally not defaulted here: choosing it belongs with the existing
	// regime scheduler/cadence policy at the integration site.
	FreshFor time.Duration
	// RefreshTimeout is the upper bound for acquisition plus the authoritative
	// SQLite compare-and-swap. The refresh context is derived from the daemon
	// context LoadSnapshotCache receives, never from an observing RPC
	// request.
	RefreshTimeout time.Duration
	// FailureRetryAfter is the minimum quiet period after a failed attempt.
	// It is explicit so a high-frequency observer cannot turn a fast upstream
	// failure into sequential fan-outs, and so this cache does not invent a
	// market-evidence cadence of its own.
	FailureRetryAfter time.Duration
	// StoredGamma returns the gamma results the store holds, from which a
	// start takes the curves of a retained snapshot. Without it they are
	// served as unavailable.
	StoredGamma func() []*rpc.GammaZeroComputed
	// Now is optional and exists for deterministic tests.
	Now func() time.Time
}

// SnapshotCacheView is an immutable serve projection. Snapshot is a
// Fresh deep copy on every call and carries the same Health value in its
// AuthorityHealth field. Revision and Fingerprint are useful to daemon-local
// diagnostics and tests; adapters should expose the typed health contract.
type SnapshotCacheView struct {
	Snapshot    *rpc.RegimeSnapshotResult
	Health      rpc.RegimeAuthorityHealth
	Revision    int64
	Fingerprint rpc.Fingerprint
}

// SnapshotCacheUnavailable distinguishes a cold authority from a
// caller timeout or a gateway error. Its public text is deliberately redacted;
// Unwrap remains available to daemon-local logging and tests.
type SnapshotCacheUnavailable struct {
	cause error
}

func (e *SnapshotCacheUnavailable) Error() string {
	return "regime snapshot last-good is unavailable"
}

func (e *SnapshotCacheUnavailable) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

type regimeSnapshotRefresh struct {
	done chan struct{}
	err  error
}

// SnapshotCache owns the sole in-process current-regime authority. Raw
// canonical JSON, not a shared pointer graph, is the stored representation:
// ingress cannot retain caller aliases and every egress is a deep copy.
type SnapshotCache struct {
	mu sync.Mutex

	store             SnapshotStateStore
	daemonContext     context.Context
	freshFor          time.Duration
	refreshTimeout    time.Duration
	failureRetryAfter time.Duration
	now               func() time.Time

	raw           []byte
	revision      int64
	lastSuccessAt time.Time
	fingerprint   rpc.Fingerprint
	refresh       *regimeSnapshotRefresh
	failureCode   rpc.RegimeAuthorityFailureCode
	lastAttemptAt time.Time
	// dependencyRefreshPending records a successful publication by a direct
	// Regime dependency, currently canonical combined gamma. It invalidates
	// only the refresh schedule: the prior immutable Regime publication stays
	// authoritative until a complete replacement commits.
	dependencyRefreshPending bool

	// projectionPending means the snapshot and its projections are stored but
	// the daemon does not yet read them. It blocks a newer market refresh until
	// the daemon repairs that exact revision.
	projectionPending  bool
	projectionRevision int64
}

// LoadSnapshotCache constructs the cache and strictly hydrates the one
// versioned daemon.db state document. Missing state is a valid cold start.
// Malformed state is a startup error; this function never consults a legacy
// file, history table, observation, or alternate state-document kind.
func LoadSnapshotCache(
	startupContext context.Context,
	daemonContext context.Context,
	store SnapshotStateStore,
	options SnapshotCacheOptions,
) (*SnapshotCache, error) {
	if startupContext == nil {
		return nil, errors.New("load regime snapshot cache: startup context is required")
	}
	if daemonContext == nil {
		return nil, errors.New("load regime snapshot cache: daemon context is required")
	}
	if store == nil {
		return nil, errors.New("load regime snapshot cache: daemon SQLite authority is required")
	}
	if options.FreshFor <= 0 {
		return nil, errors.New("load regime snapshot cache: fresh window must be positive")
	}
	if options.RefreshTimeout <= 0 {
		return nil, errors.New("load regime snapshot cache: refresh timeout must be positive")
	}
	if options.FailureRetryAfter <= 0 {
		return nil, errors.New("load regime snapshot cache: failure retry window must be positive")
	}
	now := options.Now
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	cache := &SnapshotCache{
		store:             store,
		daemonContext:     daemonContext,
		freshFor:          options.FreshFor,
		refreshTimeout:    options.RefreshTimeout,
		failureRetryAfter: options.FailureRetryAfter,
		now:               now,
		failureCode:       rpc.RegimeAuthorityFailureNoLastGood,
	}

	document, ok, err := store.GetStateDocument(startupContext, stateio.DaemonStateScope, SnapshotStateKind)
	if err != nil {
		return nil, fmt.Errorf("load authoritative regime snapshot: %w", err)
	}
	if !ok {
		return cache, nil
	}
	if document.ScopeKey != stateio.DaemonStateScope || document.Kind != SnapshotStateKind {
		return nil, errors.New("load authoritative regime snapshot: state-document identity mismatch")
	}
	if document.Revision <= 0 {
		return nil, errors.New("load authoritative regime snapshot: revision must be positive")
	}
	if document.UpdatedAt.IsZero() {
		return nil, errors.New("load authoritative regime snapshot: updated_at is required")
	}
	snapshot, err := DecodeSnapshotDocument(document.JSON)
	if err != nil {
		return nil, fmt.Errorf("load authoritative regime snapshot: %w", err)
	}
	whole, err := wholeSnapshotDocument(document.JSON, options.StoredGamma)
	if err != nil {
		return nil, fmt.Errorf("load authoritative regime snapshot: %w", err)
	}
	cache.raw = bytes.Clone(whole)
	cache.revision = document.Revision
	cache.lastSuccessAt = document.UpdatedAt.UTC()
	cache.fingerprint = snapshot.Fingerprint
	cache.failureCode = rpc.RegimeAuthorityFailureNone
	return cache, nil
}

// Serve returns fresh last-good state immediately, serves stale last-good
// immediately while starting/joining one daemon-owned refresh, and bounded-
// joins that same refresh when the authority is cold. Cancellation of a warm
// caller never cancels the refresh.
func (cache *SnapshotCache) Serve(
	callerContext context.Context,
	refresh SnapshotRefreshFunc,
) (SnapshotCacheView, error) {
	if callerContext == nil {
		callerContext = context.Background()
	}

	cache.mu.Lock()
	if len(cache.raw) != 0 {
		now := cache.now()
		cache.recoverClockLocked(now)
		if cache.projectionPending {
			view, raw := cache.viewStateLocked(now)
			cache.mu.Unlock()
			view, viewErr := MaterializeSnapshotCacheView(view, raw)
			if viewErr != nil {
				return view, viewErr
			}
			return view, &SnapshotCacheUnavailable{cause: errRegimeSnapshotProjectionPending}
		}
		if cache.isStaleLocked(now) && !cache.clockInvalidLocked(now) && cache.refresh == nil && refresh != nil && cache.daemonContext.Err() == nil && cache.refreshDueLocked(now) {
			cache.startRefreshLocked(refresh)
		}
		view, raw := cache.viewStateLocked(now)
		cache.mu.Unlock()
		return MaterializeSnapshotCacheView(view, raw)
	}
	if refresh == nil {
		view, raw := cache.viewStateLocked(cache.now())
		cache.mu.Unlock()
		view, viewErr := MaterializeSnapshotCacheView(view, raw)
		if viewErr != nil {
			return view, viewErr
		}
		return view, &SnapshotCacheUnavailable{cause: errRegimeSnapshotRefreshMissing}
	}
	job := cache.refresh
	if job == nil {
		if err := cache.daemonContext.Err(); err != nil {
			view, raw := cache.viewStateLocked(cache.now())
			cache.mu.Unlock()
			view, viewErr := MaterializeSnapshotCacheView(view, raw)
			if viewErr != nil {
				return view, viewErr
			}
			return view, &SnapshotCacheUnavailable{cause: err}
		}
		if !cache.refreshDueLocked(cache.now()) {
			view, raw := cache.viewStateLocked(cache.now())
			cache.mu.Unlock()
			view, viewErr := MaterializeSnapshotCacheView(view, raw)
			if viewErr != nil {
				return view, viewErr
			}
			return view, &SnapshotCacheUnavailable{cause: errRegimeSnapshotRefreshSuppressed}
		}
		job = cache.startRefreshLocked(refresh)
	}
	cache.mu.Unlock()

	select {
	case <-job.done:
		cache.mu.Lock()
		view, raw := cache.viewStateLocked(cache.now())
		cache.mu.Unlock()
		view, viewErr := MaterializeSnapshotCacheView(view, raw)
		if viewErr != nil {
			return view, viewErr
		}
		if job.err != nil {
			return view, &SnapshotCacheUnavailable{cause: job.err}
		}
		if view.Snapshot == nil {
			return view, &SnapshotCacheUnavailable{cause: errors.New("refresh completed without last-good state")}
		}
		return view, nil
	case <-callerContext.Done():
		return SnapshotCacheView{}, callerContext.Err()
	}
}

// Current is a non-triggering read for daemon-local consumers such as a brief
// or status projection. It never starts market-data work.
func (cache *SnapshotCache) Current() (SnapshotCacheView, error) {
	cache.mu.Lock()
	view, raw := cache.viewStateLocked(cache.now())
	cache.mu.Unlock()
	return MaterializeSnapshotCacheView(view, raw)
}

// Held names the snapshot the cache holds without decoding it: its revision
// (zero when it holds none) and whether its projections are still owed. It
// lets a daemon-local consumer look at each snapshot once.
func (cache *SnapshotCache) Held() (revision int64, projectionPending bool) {
	if cache == nil {
		return 0, false
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if len(cache.raw) == 0 {
		return 0, false
	}
	return cache.revision, cache.projectionPending
}

// Refreshing is the allocation-free status hook used by backgroundTasks. It
// intentionally does not decode the (potentially large) regime document.
func (cache *SnapshotCache) Refreshing() bool {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	return cache.refresh != nil
}

// Wait drains the one daemon-owned refresh, if present. Cancellation must be
// applied to daemonContext before calling wait; serve refuses to admit another
// refresh after that point, which makes this a stable shutdown barrier.
func (cache *SnapshotCache) Wait() {
	if cache == nil {
		return
	}
	cache.mu.Lock()
	job := cache.refresh
	cache.mu.Unlock()
	if job != nil {
		<-job.done
	}
}

// AllowRefreshNow clears only the failed-attempt backoff timestamp. A
// successful gateway reconnect can call this once so cold or stale authority
// retries immediately, while the prior stable failure code and every
// authoritative byte/revision remain visible until that retry succeeds.
func (cache *SnapshotCache) AllowRefreshNow() {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.failureCode != rpc.RegimeAuthorityFailureNone &&
		cache.failureCode != rpc.RegimeAuthorityFailureNoLastGood {
		cache.lastAttemptAt = time.Time{}
	}
}

// InvalidateForDependencyPublication makes the next scheduler kick due now
// without clearing last-good bytes, health, failure detail, or revision. A
// boolean is sufficient because each refresh reads the latest immutable
// dependency; repeated publications coalesce while work is in flight.
func (cache *SnapshotCache) InvalidateForDependencyPublication() bool {
	if cache == nil {
		return false
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.daemonContext.Err() != nil {
		return false
	}
	cache.dependencyRefreshPending = true
	return true
}

// StartRefreshAhead starts one daemon-owned refresh before last-good reaches
// its hard freshness ceiling, or immediately after a direct dependency
// publication invalidates the schedule. It never changes health or freshness
// itself: the retained publication remains fresh until the original deadline
// and becomes stale at that deadline if this refresh cannot finish. Cold or
// already-stale authority is due immediately. Single-flight, clock, and
// projection gates remain binding; a new successful dependency may bypass an
// older failed-attempt quiet period because it is fresh recovery evidence.
func (cache *SnapshotCache) StartRefreshAhead(refresh SnapshotRefreshFunc, ahead time.Duration) bool {
	if cache == nil || refresh == nil || ahead <= 0 {
		return false
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()

	now := cache.now()
	cache.recoverClockLocked(now)
	dependencyDue := cache.dependencyRefreshPending
	if cache.projectionPending || cache.clockInvalidLocked(now) || cache.refresh != nil ||
		cache.daemonContext.Err() != nil || (!dependencyDue && !cache.refreshDueLocked(now)) {
		return false
	}
	if !dependencyDue && len(cache.raw) != 0 && !cache.isStaleLocked(now) {
		refreshAt := cache.lastSuccessAt.Add(cache.freshFor - ahead)
		if now.Before(refreshAt) {
			return false
		}
	}
	cache.dependencyRefreshPending = false
	cache.startRefreshLocked(refresh)
	return true
}

func (cache *SnapshotCache) startRefreshLocked(refresh SnapshotRefreshFunc) *regimeSnapshotRefresh {
	job := &regimeSnapshotRefresh{done: make(chan struct{})}
	cache.refresh = job
	go cache.runRefresh(job, refresh)
	return job
}

func (cache *SnapshotCache) runRefresh(job *regimeSnapshotRefresh, refresh SnapshotRefreshFunc) {
	var runErr error
	failureCode := rpc.RegimeAuthorityFailureRefreshFailed
	defer func() {
		if recover() != nil {
			runErr = errors.New("regime snapshot refresh panicked")
			failureCode = rpc.RegimeAuthorityFailureRefreshFailed
		}
		cache.mu.Lock()
		if runErr != nil {
			cache.failureCode = failureCode
			cache.lastAttemptAt = cache.now().UTC()
		}
		job.err = runErr
		if cache.refresh == job {
			cache.refresh = nil
		}
		cache.mu.Unlock()
		close(job.done)
	}()

	refreshContext, cancel := context.WithTimeout(cache.daemonContext, cache.refreshTimeout)
	defer cancel()

	snapshot, complete, prepare, err := refresh(refreshContext)
	runErr = err
	failureCode = rpc.RegimeAuthorityFailureNone
	if runErr != nil {
		failureCode = rpc.RegimeAuthorityFailureRefreshFailed
		if errors.Is(runErr, context.DeadlineExceeded) || errors.Is(refreshContext.Err(), context.DeadlineExceeded) {
			failureCode = rpc.RegimeAuthorityFailureRefreshTimeout
		}
	} else if !complete {
		runErr = ErrSnapshotRefreshIncomplete
		failureCode = rpc.RegimeAuthorityFailureRefreshIncomplete
	}
	if runErr == nil {
		cache.mu.Lock()
		clockInvalid := cache.clockInvalidLocked(cache.now())
		cache.mu.Unlock()
		if clockInvalid {
			runErr = errRegimeSnapshotClockInvalid
			failureCode = rpc.RegimeAuthorityFailureClockInvalid
		}
	}

	// raw is the whole snapshot, which is served; stored is its document.
	var raw, stored []byte
	var fingerprint rpc.Fingerprint
	if runErr == nil {
		raw, fingerprint, runErr = EncodeSnapshotDocument(snapshot)
		if runErr == nil {
			stored, runErr = storedSnapshotDocument(raw)
		}
		if runErr != nil {
			failureCode = rpc.RegimeAuthorityFailurePublishFailed
		}
	}

	var projections SnapshotProjections
	if runErr == nil && prepare != nil {
		if projections, runErr = prepare(refreshContext); runErr != nil {
			failureCode = rpc.RegimeAuthorityFailurePublishFailed
		}
	}

	publicationOf := func(document corestore.StateDocument) SnapshotPublication {
		return SnapshotPublication{Revision: document.Revision, PublishedAt: document.UpdatedAt.UTC(), Fingerprint: fingerprint}
	}
	var saved corestore.StateDocument
	committed := false
	var commitErr error
	if runErr == nil {
		cache.mu.Lock()
		expectedRevision := cache.revision
		updatedAtFloor := cache.lastSuccessAt
		cache.mu.Unlock()
		var project func([]corestore.StateDocument) (corestore.StateCommit, error)
		if projections != nil {
			project = func(documents []corestore.StateDocument) (corestore.StateCommit, error) {
				return projections.Project(publicationOf(documents[0]))
			}
		}
		prepared, casErr := cache.store.SaveStateDocuments(refreshContext, corestore.StateCommit{Documents: []corestore.StateDocumentCAS{{
			ScopeKey:           stateio.DaemonStateScope,
			Kind:               SnapshotStateKind,
			ExpectedRevision:   expectedRevision,
			JSON:               stored,
			UpdatedAtNotBefore: updatedAtFloor,
		}}}, project)
		saved, committed, commitErr = cache.resolveSnapshotCommit(expectedRevision, stored, prepared, casErr)
		if commitErr != nil {
			failureCode = rpc.RegimeAuthorityFailurePublishFailed
			if errors.Is(commitErr, corestore.ErrRollback) {
				failureCode = rpc.RegimeAuthorityFailureClockInvalid
			}
		}
		if !committed {
			runErr = commitErr
		}
	}

	// The projections are installed after the commit but before in-memory
	// promotion, so a warm observer cannot see a snapshot whose streaks and rule
	// stage the daemon does not read yet. If that panics or overruns the refresh
	// context, promote the already-committed SQLite bytes anyway to keep the
	// in-process CAS revision aligned, but retain publish_failed health and
	// release cold joiners with a typed unavailable error. A commit that could
	// not vouch for itself installs nothing: the repair reads what is stored.
	var projectionErr error
	if committed && commitErr == nil && projections != nil {
		projectionErr = installSnapshotProjections(refreshContext, publicationOf(saved), projections)
		if projectionErr != nil {
			failureCode = rpc.RegimeAuthorityFailurePublishFailed
		}
	}
	if committed {
		runErr = errors.Join(commitErr, projectionErr)
	}

	if committed {
		cache.mu.Lock()
		cache.raw = raw
		cache.revision = saved.Revision
		// In production Now and corestore's commit clock are the same wall
		// clock. Using the injected clock here makes the cache's age semantics
		// deterministic in tests while hydration still trusts daemon.db's
		// persisted UpdatedAt after a restart.
		cache.lastSuccessAt = saved.UpdatedAt.UTC()
		cache.fingerprint = fingerprint
		if runErr == nil {
			cache.failureCode = rpc.RegimeAuthorityFailureNone
			cache.projectionPending = false
			cache.projectionRevision = 0
		} else {
			cache.failureCode = failureCode
			cache.projectionPending = true
			cache.projectionRevision = saved.Revision
		}
		cache.mu.Unlock()
	}
}

// resolveSnapshotCommit distinguishes the two error-bearing outcomes allowed
// by corestore's mutation boundary: a transaction can prepare a StateDocument
// and roll back before commit, or it can commit durably and then fail while
// recording the external authority-head watermark. The returned error remains
// visible in both cases, but only exact SQLite readback may authorize in-memory
// promotion and derived-projection repair.
func (cache *SnapshotCache) resolveSnapshotCommit(
	expectedRevision int64,
	raw []byte,
	prepared []corestore.StateDocument,
	casErr error,
) (corestore.StateDocument, bool, error) {
	exact := func(document corestore.StateDocument) bool {
		return document.ScopeKey == stateio.DaemonStateScope && document.Kind == SnapshotStateKind &&
			document.Revision == expectedRevision+1 && !document.UpdatedAt.IsZero() && bytes.Equal(document.JSON, raw)
	}
	if casErr == nil && len(prepared) > 0 && exact(prepared[0]) {
		return prepared[0], true, nil
	}
	cause := casErr
	if cause == nil {
		cause = errors.New("regime snapshot publish returned an invalid commit receipt")
	}

	readContext, cancel := context.WithTimeout(cache.daemonContext, cache.refreshTimeout)
	defer cancel()
	persisted, ok, readErr := cache.store.GetStateDocument(readContext, stateio.DaemonStateScope, SnapshotStateKind)
	if readErr != nil {
		return corestore.StateDocument{}, false, errors.Join(cause, fmt.Errorf("resolve regime snapshot commit by readback: %w", readErr))
	}
	if ok && exact(persisted) {
		return persisted, true, cause
	}
	if !ok || persisted.Revision == expectedRevision {
		return corestore.StateDocument{}, false, cause
	}
	return corestore.StateDocument{}, false, errors.Join(cause,
		fmt.Errorf("resolve regime snapshot commit: persisted revision %d does not match expected %d", persisted.Revision, expectedRevision+1))
}

// ProjectionFailure reports whether evidence derived from a published snapshot
// still has to be repaired, and for which revision.
func (cache *SnapshotCache) ProjectionFailure() (bool, int64) {
	if cache == nil {
		return false, 0
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	return cache.projectionPending, cache.projectionRevision
}

// MarkProjectionRepaired clears a pending repair and refuses a revision other
// than the pending one. With nothing pending it does nothing.
func (cache *SnapshotCache) MarkProjectionRepaired(revision int64) error {
	if cache == nil {
		return errors.New("regime snapshot cache is unavailable")
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if !cache.projectionPending {
		return nil
	}
	if cache.revision != revision || cache.projectionRevision != revision {
		return fmt.Errorf("regime projection repair revision changed from %d to %d", revision, cache.revision)
	}
	cache.projectionPending = false
	cache.projectionRevision = 0
	cache.failureCode = rpc.RegimeAuthorityFailureNone
	cache.lastAttemptAt = time.Time{}
	return nil
}

func installSnapshotProjections(ctx context.Context, publication SnapshotPublication, projections SnapshotProjections) (err error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	defer func() {
		if recover() != nil {
			err = errors.New("installing the regime snapshot projections panicked")
		}
	}()
	if err := projections.Install(ctx, publication); err != nil {
		return err
	}
	return ctx.Err()
}

func (cache *SnapshotCache) viewStateLocked(now time.Time) (SnapshotCacheView, []byte) {
	health := cache.healthLocked(now)
	view := SnapshotCacheView{
		Health:      health,
		Revision:    cache.revision,
		Fingerprint: cache.fingerprint,
	}
	return view, bytes.Clone(cache.raw)
}

// MaterializeSnapshotCacheView decodes the stored document into view and
// stamps what is derived at serve time.
func MaterializeSnapshotCacheView(view SnapshotCacheView, raw []byte) (SnapshotCacheView, error) {
	if len(raw) == 0 {
		return view, nil
	}
	snapshot, err := DecodeSnapshotDocument(raw)
	if err != nil {
		return SnapshotCacheView{}, fmt.Errorf("decode in-memory authoritative regime snapshot: %w", err)
	}
	snapshot.AuthorityHealth = &view.Health
	// Stamped at serve time with this binary's rules, never persisted.
	snapshot.RowStandings = regime.RowStandings(snapshot)
	view.Snapshot = snapshot
	return view, nil
}

func (cache *SnapshotCache) healthLocked(now time.Time) rpc.RegimeAuthorityHealth {
	refreshing := cache.refresh != nil
	if len(cache.raw) == 0 {
		failureCode := cache.failureCode
		if failureCode == rpc.RegimeAuthorityFailureNone && !refreshing {
			failureCode = rpc.RegimeAuthorityFailureNoLastGood
		}
		return rpc.RegimeAuthorityHealth{
			Status:      rpc.RegimeAuthorityUnavailable,
			Refreshing:  refreshing,
			FailureCode: failureCode,
		}
	}

	lastSuccess := cache.lastSuccessAt
	age := now.Sub(lastSuccess)
	failureCode := cache.failureCode
	if age < 0 {
		age = 0
		failureCode = rpc.RegimeAuthorityFailureClockInvalid
	} else if failureCode == rpc.RegimeAuthorityFailureClockInvalid {
		// A rollback classification is self-healing once wall time again reaches
		// the retained commit. Non-triggering brief/status readers should not
		// keep reporting a historical clock fault while the authority is valid.
		failureCode = rpc.RegimeAuthorityFailureNone
	}
	ageSeconds := int64(age / time.Second)
	status := rpc.RegimeAuthorityFresh
	if cache.isStaleLocked(now) {
		status = rpc.RegimeAuthorityStale
	}
	return rpc.RegimeAuthorityHealth{
		Status:                status,
		Refreshing:            refreshing,
		LastSuccessAt:         &lastSuccess,
		LastSuccessAgeSeconds: &ageSeconds,
		FailureCode:           failureCode,
	}
}

func (cache *SnapshotCache) isStaleLocked(now time.Time) bool {
	return len(cache.raw) != 0 && (cache.fingerprint.Version != rpc.RegimeFingerprintVersion ||
		cache.clockInvalidLocked(now) || !now.Before(cache.lastSuccessAt.Add(cache.freshFor)))
}

func (cache *SnapshotCache) clockInvalidLocked(now time.Time) bool {
	return len(cache.raw) != 0 && now.Before(cache.lastSuccessAt)
}

func (cache *SnapshotCache) recoverClockLocked(now time.Time) {
	if cache.failureCode == rpc.RegimeAuthorityFailureClockInvalid && !cache.clockInvalidLocked(now) {
		cache.failureCode = rpc.RegimeAuthorityFailureNone
		cache.lastAttemptAt = time.Time{}
	}
}

// ClearFailureBackoff lets the next refresh run at once.
func (cache *SnapshotCache) ClearFailureBackoff() {
	if cache == nil {
		return
	}
	cache.mu.Lock()
	cache.lastAttemptAt = time.Time{}
	cache.mu.Unlock()
}

func (cache *SnapshotCache) refreshDueLocked(now time.Time) bool {
	if cache.failureCode == rpc.RegimeAuthorityFailureNone ||
		cache.failureCode == rpc.RegimeAuthorityFailureNoLastGood ||
		cache.lastAttemptAt.IsZero() {
		return true
	}
	return !now.Before(cache.lastAttemptAt.Add(cache.failureRetryAfter))
}

// EncodeSnapshotDocument returns the whole snapshot as it is held and served,
// without response-only fields, and its fingerprint.
func EncodeSnapshotDocument(snapshot *rpc.RegimeSnapshotResult) ([]byte, rpc.Fingerprint, error) {
	if snapshot == nil {
		return nil, rpc.Fingerprint{}, errors.New("regime snapshot is nil")
	}
	// Strip response-only cache metadata on a shallow value copy, then
	// marshal/unmarshal so the cache cannot retain aliases into the acquisition
	// result's nested slices, maps, or pointers.
	withoutResponseMetadata := *snapshot
	withoutResponseMetadata.AuthorityHealth = nil
	withoutResponseMetadata.RowStandings = nil
	raw, err := json.Marshal(&withoutResponseMetadata)
	if err != nil {
		return nil, rpc.Fingerprint{}, fmt.Errorf("encode regime snapshot: %w", err)
	}
	var detached rpc.RegimeSnapshotResult
	if err := json.Unmarshal(raw, &detached); err != nil {
		return nil, rpc.Fingerprint{}, fmt.Errorf("detach regime snapshot: %w", err)
	}
	if err := validateCompleteRegimeSnapshot(&detached); err != nil {
		return nil, rpc.Fingerprint{}, err
	}
	raw, err = json.Marshal(&detached)
	if err != nil {
		return nil, rpc.Fingerprint{}, fmt.Errorf("encode detached regime snapshot: %w", err)
	}
	return raw, detached.Fingerprint, nil
}

// DecodeSnapshotDocument reads a stored snapshot. A field this build
// does not know is skipped, not refused: a later build adds fields, and the
// build before it must still start on that store or an install cannot be
// rolled back (`json: unknown field "hyg_close"` once refused every start
// of the previous build). What it knows is still held to the full
// check below, and the classified state must reproduce the stored
// fingerprint.
func DecodeSnapshotDocument(raw []byte) (*rpc.RegimeSnapshotResult, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	var snapshot rpc.RegimeSnapshotResult
	if err := decoder.Decode(&snapshot); err != nil {
		return nil, fmt.Errorf("decode regime snapshot state document: %w", err)
	}
	if err := requireJSONEOF(decoder); err != nil {
		return nil, err
	}
	if snapshot.AuthorityHealth != nil {
		return nil, errors.New("regime snapshot state document contains response-only authority health")
	}
	if snapshot.RowStandings != nil {
		return nil, errors.New("regime snapshot state document contains response-only row standings")
	}
	if err := validatePersistedRegimeSnapshot(&snapshot); err != nil {
		return nil, err
	}
	return &snapshot, nil
}

func requireJSONEOF(decoder *json.Decoder) error {
	var trailing json.RawMessage
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("regime snapshot state document has trailing JSON")
		}
		return fmt.Errorf("decode trailing regime snapshot state: %w", err)
	}
	return nil
}

func validateCompleteRegimeSnapshot(snapshot *rpc.RegimeSnapshotResult) error {
	if err := validateRegimeSnapshotShape(snapshot); err != nil {
		return err
	}
	want := rpc.BuildRegimeFingerprint(snapshot)
	if snapshot.Fingerprint != want {
		return fmt.Errorf("regime snapshot fingerprint mismatch: version/key do not match classified state")
	}
	return nil
}

func validatePersistedRegimeSnapshot(snapshot *rpc.RegimeSnapshotResult) error {
	if err := validateRegimeSnapshotShape(snapshot); err != nil {
		return err
	}
	if !rpc.RegimeFingerprintMatchesSnapshot(snapshot) {
		return fmt.Errorf("regime snapshot fingerprint mismatch: version/key do not match classified state")
	}
	return nil
}

func validateRegimeSnapshotShape(snapshot *rpc.RegimeSnapshotResult) error {
	if snapshot == nil {
		return errors.New("regime snapshot is nil")
	}
	if snapshot.AsOf.IsZero() {
		return errors.New("regime snapshot as_of is required")
	}
	statuses := []struct {
		name   string
		status string
	}{
		{"vix_term_structure", snapshot.VIXTermStructure.Status},
		{"vol_of_vol", snapshot.VolOfVol.Status},
		{"hyg_spy_divergence", snapshot.HYGSPYDivergence.Status},
		{"credit_spreads", snapshot.CreditSpreads.Status},
		{"funding_stress", snapshot.FundingStress.Status},
		{"usd_jpy", snapshot.USDJPY.Status},
		{"gamma_zero", snapshot.GammaZero.Status},
		{"breadth", snapshot.Breadth.Status},
	}
	for _, row := range statuses {
		status := strings.TrimSpace(row.status)
		if status == "" {
			return fmt.Errorf("regime snapshot %s status is required", row.name)
		}
		switch status {
		case rpc.RegimeStatusOK,
			rpc.RegimeStatusStale,
			rpc.RegimeStatusComputing,
			rpc.RegimeStatusUnavailable,
			rpc.RegimeStatusError:
		default:
			return fmt.Errorf("regime snapshot %s status %q is invalid", row.name, status)
		}
	}
	return nil
}

// NewSnapshotCacheUnavailableError constructs a wrapped SnapshotCacheUnavailable error.
func NewSnapshotCacheUnavailableError(cause error) error {
	return &SnapshotCacheUnavailable{cause: cause}
}
