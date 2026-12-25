// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/flexfetch"
	"github.com/osauer/canary/v5/internal/daemon/flexstore"
	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/rpc"
)

const fxMethod = "closing_native_book_v1"

// errFXAuthorityChanged: the authority moved during the read. The backfill
// worker tells it and flexstore.ErrInventoryChanged apart from other read
// failures.
var errFXAuthorityChanged = errors.New("reporting_authority_changed")

// fxStatements binds reads to the accepted, active-query inventory and current
// account. Neither uploaded files nor unaccepted disk bytes certify FX values.
func (s *Server) fxStatements(ctx context.Context) ([]flexstmt.Statement, error) {
	if s == nil || s.cfg == nil || s.coreStore == nil || !s.cfg.Flex.Enabled {
		return nil, fmt.Errorf("reporting_authority_unavailable")
	}
	scope := s.currentBrokerStateScope()
	selection := s.flexEvidenceSelection()
	if !brokerScopeConcrete(scope) || !flexstore.ValidQueryFingerprint(selection.ActiveQueryFingerprint) {
		return nil, fmt.Errorf("reporting_scope_unavailable")
	}
	accepted, err := s.flex.retainedFlex.Accepted(ctx, s.coreStore, selection)
	if err != nil {
		return nil, err
	}
	defer accepted.Close()
	out, err := accepted.Parse(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("accepted_statement_invalid")
	}
	if !accepted.Current(ctx) || selection != s.flexEvidenceSelection() || !sameBrokerScope(scope, s.currentBrokerStateScope()) {
		return nil, errFXAuthorityChanged
	}
	out, _ = flexstore.ForAccount(out, scope)
	return out, nil
}

func (s *Server) handleFX(ctx context.Context) (*rpc.FXResult, error) {
	now := time.Now()
	if s != nil && s.now != nil {
		now = s.now()
	}
	rows, err := s.fxStatements(ctx)
	result := buildFX(rows, now)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		result.State = "unavailable"
		result.Reason = err.Error()
	}
	if s != nil {
		result.Backfill.Running, result.Backfill.Reason = s.flex.fxBackfill.progress()
	}
	return &result, rpc.ValidateFXResult(result)
}

// buildFX attributes currency gains day by day for the current year and sums
// them over the day, week, month and year to date. Expected dates come from
// the broker's NAV series, including its opening boundary: no weekends,
// holidays, missing closes or prices are invented.
func buildFX(rows []flexstmt.Statement, now time.Time) rpc.FXResult {
	r := rpc.FXResult{SchemaVersion: rpc.FXSchemaVersion, AsOf: now.UTC(), State: "unavailable", Method: fxMethod, Days: []rpc.FXDay{}, Periods: []rpc.FXPeriod{}}
	start := fmt.Sprintf("%04d-01-01", now.Year())
	evidence := collectFXEvidence(rows)
	nav, snapshots := evidence.nav, evidence.snapshots
	dates := make([]string, 0, len(nav))
	for d := range nav {
		dates = append(dates, d)
	}
	sort.Strings(dates)
	latest := flexfetch.LatestCompletedDate(now).Format(performanceDayFormat)
	expectedSnapshots := map[string]bool{}
	for index, d := range dates {
		if d < start || d > latest {
			continue
		}
		r.Through = d
		expectedSnapshots[d] = true
		f := snapshots[d]
		if f != nil {
			expectedSnapshots[f.PreviousDay] = true
			if r.BaseCurrency == "" {
				r.BaseCurrency = f.BaseCurrency
			}
		} else if index > 0 {
			expectedSnapshots[dates[index-1]] = true
		}
		r.Days = append(r.Days, evidence.day(dates, index))
	}
	for d := range expectedSnapshots {
		if f := snapshots[d]; f != nil && f.Reason == "" {
			r.Backfill.SnapshotDays++
		}
	}
	r.Backfill.ExpectedSnapshots = len(expectedSnapshots)
	if r.Through == "" {
		r.Reason = "year_to_date_nav_missing"
		return r
	}
	through, _ := time.Parse(performanceDayFormat, r.Through)
	monday := through.AddDate(0, 0, -(int(through.Weekday())+6)%7).Format(performanceDayFormat)
	for _, p := range []struct{ key, from string }{{"day", r.Through}, {"week", monday}, {"month", r.Through[:7] + "-01"}, {"ytd", start}} {
		r.Periods = append(r.Periods, fxPeriodOver(r.Days, p.key, p.from, r.Through))
	}
	mixed := false
	for _, f := range snapshots {
		if f.Day >= start && f.Day <= r.Through && f.BaseCurrency != "" && f.BaseCurrency != r.BaseCurrency {
			mixed = true
		}
	}
	if mixed {
		withholdMixedBaseFX(&r)
	}
	r.State = r.Periods[len(r.Periods)-1].State
	// No short retained window may claim a YTD total. The seed statement must
	// cover Jan 1 through the latest completed day, including its opening NAV.
	_, _, seeded := fxNextSeed(rows, time.Date(now.Year(), 1, 1, 0, 0, 0, 0, time.UTC), latest)
	if !seeded {
		p := &r.Periods[len(r.Periods)-1]
		p.State = "partial"
		p.Contribution = nil
		r.State = "partial"
		r.Reason = "year_to_date_calendar_backfill_required"
	}
	return r
}

// fxEvidence is what the retained statements say about each day: its NAV from
// the newest statement that reports it, the days two equally new statements
// disagree on, and its closing currency snapshot.
type fxEvidence struct {
	nav         map[string]float64
	navConflict map[string]bool
	snapshots   map[string]*flexstmt.FXSnapshot
}

// collectFXEvidence reads the statements newest first, so a restatement
// replaces what it corrects; two of one generation that differ conflict.
func collectFXEvidence(rows []flexstmt.Statement) fxEvidence {
	nav := map[string]float64{}
	generation := map[string]time.Time{}
	navConflict := map[string]bool{}
	ordered := append([]flexstmt.Statement(nil), rows...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].WhenGenerated.After(ordered[j].WhenGenerated) })
	snapshots := map[string]*flexstmt.FXSnapshot{}
	canonical := map[string][]byte{}
	snapshotGeneration := map[string]time.Time{}
	for _, st := range ordered {
		for _, row := range st.Equity {
			d := row.ReportDate.Format(performanceDayFormat)
			if existing, ok := nav[d]; ok && generation[d].Equal(st.WhenGenerated) && math.Abs(existing-row.TotalBase) > .02 {
				navConflict[d] = true
			}
			if _, ok := nav[d]; !ok {
				nav[d] = row.TotalBase
				generation[d] = st.WhenGenerated
			}
		}
		f := st.FX
		if f == nil || !f.SingleDay {
			continue
		}
		encoded, _ := json.Marshal(f)
		if old, ok := snapshots[f.Day]; ok {
			if snapshotGeneration[f.Day].Equal(st.WhenGenerated) && string(canonical[f.Day]) != string(encoded) {
				copy := *old
				copy.Reason = "conflicting_daily_statements"
				snapshots[f.Day] = &copy
			}
			continue
		}
		snapshots[f.Day] = f
		canonical[f.Day] = encoded
		snapshotGeneration[f.Day] = st.WhenGenerated
	}
	return fxEvidence{nav: nav, navConflict: navConflict, snapshots: snapshots}
}

// day attributes the day at dates[index]. The figure is withheld, with the
// last failed check as its reason, unless the day's snapshot and its opening
// one agree with the NAV series.
func (e fxEvidence) day(dates []string, index int) rpc.FXDay {
	d := dates[index]
	f := e.snapshots[d]
	day := rpc.FXDay{Day: d, Reason: "daily_snapshot_missing"}
	if f == nil {
		if index > 0 {
			day.PreviousDay = dates[index-1]
		}
		return day
	}
	if f.Reason != "" {
		day.PreviousDay = f.PreviousDay
		day.Foreign = f.Foreign
		day.Reason = f.Reason
		return day
	}
	day = attributeFX(f, e.snapshots[f.PreviousDay])
	if e.navConflict[d] || e.navConflict[f.PreviousDay] {
		withholdFXDay(&day, "conflicting_nav_evidence")
	}
	if index == 0 || f.PreviousDay != dates[index-1] {
		withholdFXDay(&day, "nav_boundary_mismatch")
	}
	if opening := e.snapshots[f.PreviousDay]; opening != nil && math.Abs(e.nav[f.PreviousDay]-opening.NAV) > .02 {
		withholdFXDay(&day, "restated_opening_nav_requires_daily_snapshot")
	}
	if math.Abs(e.nav[d]-f.NAV) > .02 {
		withholdFXDay(&day, "restated_nav_requires_daily_snapshot")
	}
	return day
}

// withholdFXDay removes a day's figure and says why.
func withholdFXDay(day *rpc.FXDay, reason string) {
	day.Contribution = nil
	day.ReconciliationResidual = nil
	day.Reason = reason
}

// fxPeriodOver sums the days from the period's start. A total needs every
// expected day; one missing day leaves the period partial without a figure.
func fxPeriodOver(days []rpc.FXDay, key, from, through string) rpc.FXPeriod {
	out := rpc.FXPeriod{Key: key, From: from, Through: through, State: "unavailable", MissingDays: []string{}}
	total := 0.
	foreign := false
	for _, d := range days {
		if d.Day < from {
			continue
		}
		out.ExpectedDays++
		if d.Contribution == nil {
			out.MissingDays = append(out.MissingDays, d.Day)
		} else {
			out.ObservedDays++
			total += *d.Contribution
			foreign = foreign || d.Foreign
		}
	}
	if out.ExpectedDays > 0 && out.ObservedDays == out.ExpectedDays {
		out.State = "available"
		if !foreign {
			out.State = "no_exposure"
		}
		out.Contribution = &total
	} else if out.ObservedDays > 0 {
		out.State = "partial"
	}
	return out
}

// withholdMixedBaseFX removes every figure when the account's base currency
// changed within the year: amounts in two currencies do not add up.
func withholdMixedBaseFX(r *rpc.FXResult) {
	for i := range r.Days {
		withholdFXDay(&r.Days[i], "base_currency_changed_within_year")
	}
	for i := range r.Periods {
		r.Periods[i].State = "unavailable"
		r.Periods[i].Contribution = nil
		r.Periods[i].ObservedDays = 0
		r.Periods[i].MissingDays = []string{}
		for _, d := range r.Days {
			if d.Day >= r.Periods[i].From {
				r.Periods[i].MissingDays = append(r.Periods[i].MissingDays, d.Day)
			}
		}
	}
	r.BaseCurrency = ""
	r.Reason = "base_currency_changed_within_year"
}

func attributeFX(end, start *flexstmt.FXSnapshot) rpc.FXDay {
	d := rpc.FXDay{Day: end.Day, PreviousDay: end.PreviousDay, Foreign: end.Foreign, Reason: "opening_snapshot_missing"}
	if start == nil {
		return d
	}
	d.Foreign = d.Foreign || start.ClosingForeign
	if start.Reason != "" {
		d.Reason = "opening_" + start.Reason
		return d
	}
	if start.Day != end.PreviousDay || start.BaseCurrency != end.BaseCurrency {
		d.Reason = "opening_boundary_mismatch"
		return d
	}
	for _, pair := range []struct{ a, b map[string]float64 }{{end.CashStart, start.CashEnd}, {end.InterestStart, start.InterestEnd}, {end.CollateralStart, start.CollateralEnd}} {
		keys := map[string]bool{}
		for c := range pair.a {
			keys[c] = true
		}
		for c := range pair.b {
			keys[c] = true
		}
		for c := range keys {
			if math.Abs(pair.a[c]-pair.b[c]) > .02 {
				d.Reason = "native_balance_continuity_failed"
				return d
			}
		}
	}
	keys := map[string]bool{}
	for _, m := range []map[string]float64{start.Book, end.Book, end.Conversion, end.External} {
		for c := range m {
			keys[c] = true
		}
	}
	fx, other := 0., 0.
	for c := range keys {
		x0, ok0 := start.Rates[c]
		x1, ok1 := end.Rates[c]
		if !ok0 || !ok1 || x0 <= 0 || x1 <= 0 {
			d.Reason = "boundary_fx_rate_missing"
			return d
		}
		fx += end.Book[c]*(x1-x0) + (end.Conversion[c]+end.External[c])*x0
		other += (end.Book[c] - start.Book[c] - end.Conversion[c] - end.External[c]) * x0
	}
	fx -= end.ExternalBase
	residual := end.NAV - start.NAV - end.ExternalBase - fx - other
	if math.Abs(residual) > .03 {
		d.Reason = "nav_bridge_does_not_reconcile"
		return d
	}
	d.Contribution = &fx
	d.ReconciliationResidual = &residual
	d.Reason = ""
	return d
}

// startFXWorker starts the backfill worker, or wakes the running one.
func (s *Server) startFXWorker(ctx context.Context) {
	if s == nil || s.cfg == nil || !s.cfg.Flex.Enabled || ctx == nil {
		return
	}
	s.flex.fxBackfill.start(ctx, fxBackfillDeps{
		Go: s.bgWG.Go,
		Now: func() time.Time {
			if s.now != nil {
				return s.now()
			}
			return time.Now()
		},
		Query:      func() string { return s.flexEvidenceSelection().ActiveQueryFingerprint },
		Statements: s.fxStatements,
		Refresh:    s.refreshStatementProjection,
		Fetch: func(ctx context.Context, from, to time.Time) error {
			_, err := s.fetchFXStatement(ctx, from, to)
			return err
		},
		Warnf:  s.warnf,
		Debugf: s.debugf,
	})
}

// fxBackfill fetches the daily statements the year's attribution lacks. Its
// zero value is ready; at most one worker runs.
type fxBackfill struct {
	mu sync.Mutex
	// working is true while a worker exists, running while it has days left
	// to fetch.
	working, running bool
	wake             chan struct{}
	reason           string
}

// fxBackfillDeps is what the backfill worker needs from the daemon.
type fxBackfillDeps struct {
	// Go runs the worker on a wait group the daemon drains at shutdown.
	Go  func(func())
	Now func() time.Time
	// Query is the fingerprint of the configured Flex query.
	Query func() string
	// Statements reads the accepted statements of the current account.
	Statements func(ctx context.Context) ([]flexstmt.Statement, error)
	// Refresh brings the store's view up to the retained files.
	Refresh func(ctx context.Context) error
	// Fetch retains the statement of one inclusive date range.
	Fetch         func(ctx context.Context, from, to time.Time) error
	Warnf, Debugf func(format string, args ...any)
}

// progress reports whether the worker still has days to fetch and why its
// last attempt failed.
func (b *fxBackfill) progress() (running bool, reason string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.running, b.reason
}

// The worker resumes from accepted daily statements. It shares the existing
// Flex request lane with ten seconds between SendRequests (at most six/minute).
// A read never starts a job; startup and the owner's CLI backfill do. Only
// the owner's backfill asks again for a day whose own report cannot be used.
func (b *fxBackfill) start(ctx context.Context, d fxBackfillDeps) {
	b.mu.Lock()
	if b.working {
		select {
		case b.wake <- struct{}{}:
		default:
		}
		b.mu.Unlock()
		return
	}
	b.working = true
	b.running = true
	b.wake = make(chan struct{}, 1)
	wake := b.wake
	b.reason = ""
	b.mu.Unlock()
	d.Go(func() {
		attempted := map[string]bool{}
		// Set by the owner's backfill, until that round has nothing left.
		retryUnusable := false
		activeQuery := ""
		var backoff fxBackoff
		defer func() { b.mu.Lock(); b.running = false; b.working = false; b.mu.Unlock() }()
		for ctx.Err() == nil {
			delay := time.Duration(0)
			parked := false
			attemptedDay := ""
			query := d.Query()
			if query != activeQuery {
				attempted = map[string]bool{}
				activeQuery = query
			}
			rows, err := d.Statements(ctx)
			if errors.Is(err, flexstore.ErrInventoryChanged) || errors.Is(err, errFXAuthorityChanged) {
				// The daily Flex check saves its report under the shared lane and
				// refreshes the projection only after leaving it, so a read in
				// between sees files the projection does not list yet. Reconcile
				// (a no-op when current) and read once more; a mismatch that
				// survives fails like any other read.
				if err = fxProjectionFailure(d.Refresh(ctx)); err == nil {
					rows, err = d.Statements(ctx)
				}
			}
			if err == nil {
				now := d.Now()
				latest := flexfetch.LatestCompletedDate(now)
				from := time.Date(now.Year(), 1, 1, 0, 0, 0, 0, time.UTC)
				seedFrom, seedTo, seeded := fxNextSeed(rows, from, latest.Format(performanceDayFormat))
				if !seeded {
					err = d.Fetch(ctx, seedFrom, seedTo)
				} else {
					dates := fxBackfillDates(rows, buildFX(rows, now), attempted, retryUnusable)
					b.mu.Lock()
					b.running = len(dates) > 0
					b.mu.Unlock()
					if len(dates) == 0 {
						delay = time.Minute
						retryUnusable = false
					} else {
						attemptedDay = dates[0]
						attempted[dates[0]] = true
						day, _ := time.Parse(performanceDayFormat, dates[0])
						err = d.Fetch(ctx, day, day)
					}
				}
				if err == nil {
					err = fxProjectionFailure(d.Refresh(ctx))
				}
			}
			b.mu.Lock()
			if err != nil {
				if attemptedDay != "" {
					delete(attempted, attemptedDay)
				}
				b.reason = "backfill_fetch_or_acceptance_failed"
				if failure, ok := errors.AsType[*flexfetch.Failure](err); ok {
					b.reason = "backfill_" + failure.Reason
				}
				// err is a read code, a redacted Flex failure, a redacted
				// projection failure or a context error: no broker values.
				var changed bool
				delay, changed = backoff.fail(b.reason)
				parked, delay = fxFailureWait(err, delay)
				if parked {
					d.Warnf("FX backfill: %s: %v; stopped until the reporting setup is fixed or the daemon restarts", b.reason, err)
				} else if changed {
					d.Warnf("FX backfill: %s: %v; retrying in %s, then less often while it lasts", b.reason, err, delay)
				} else {
					d.Debugf("FX backfill: %s: %v (failure %d; next in %s)", b.reason, err, backoff.failures, delay)
				}
			} else {
				if failures, reason := backoff.succeed(); failures > 0 {
					d.Warnf("FX backfill: recovered after %d failed attempts (%s)", failures, reason)
				}
				b.reason = ""
			}
			b.mu.Unlock()
			timer := time.NewTimer(delay)
			due := timer.C
			if parked {
				timer.Stop()
				due = nil
			}
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-due:
			case <-wake:
				timer.Stop()
				attempted = map[string]bool{}
				retryUnusable = true
				backoff.failures = 0
			}
		}
	})
}

// fxBackfillDates lists the days whose single-day report the worker should
// request next, lending days first, then newest first. A day is requested
// when it has no report, or when its figure fails for a reason between
// reports that a newer generation can cure (a restated NAV, a boundary that
// does not meet). A day whose own newest report was read and cannot be used
// is requested only with retryUnusable, and neither that day nor its
// neighbours are requested on its account: the broker sends the same content
// again. Without that, a dividend accrual the attribution does not support
// had nine days requested at every daemon start, one more each trading day.
func fxBackfillDates(rows []flexstmt.Statement, result rpc.FXResult, attempted map[string]bool, retryUnusable bool) []string {
	lending := map[string]bool{}
	for _, st := range rows {
		if st.FX != nil {
			for _, day := range st.FX.LendingDays {
				lending[day] = true
			}
		}
	}
	complete := map[string]bool{}
	unusable := map[string]string{}
	selected := map[string]bool{}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].WhenGenerated.After(rows[j].WhenGenerated) })
	for _, st := range rows {
		if st.FX != nil && st.FX.SingleDay && !selected[st.FX.Day] {
			selected[st.FX.Day] = true
			complete[st.FX.Day] = st.FX.Reason == ""
			unusable[st.FX.Day] = st.FX.Reason
		}
	}
	required := map[string]bool{}
	for _, d := range result.Days {
		if d.Contribution != nil {
			continue
		}
		required[d.Day] = true
		if d.PreviousDay != "" {
			required[d.PreviousDay] = true
		}
		if d.Reason == "daily_snapshot_missing" || d.Reason == "opening_snapshot_missing" {
			continue
		}
		if own, opening := unusable[d.Day], unusable[d.PreviousDay]; own != "" && d.Reason == own || opening != "" && d.Reason == "opening_"+opening {
			continue
		}
		complete[d.Day] = false
		complete[d.PreviousDay] = false
	}
	dates := []string{}
	for day := range required {
		if !complete[day] && !attempted[day] && (retryUnusable || unusable[day] == "") {
			dates = append(dates, day)
		}
	}
	sort.Slice(dates, func(i, j int) bool {
		if lending[dates[i]] != lending[dates[j]] {
			return lending[dates[i]]
		}
		return dates[i] > dates[j]
	})
	return dates
}

// fxBackoff spaces the FX backfill's retries while one failure lasts: a
// minute after the first, doubling to the Flex check's own retry interval
// (flexfetch.RetryAfterFail). The worker warns when the failure starts or its
// reason changes and once when it recovers, never on every attempt
// (an outage of the Flex service once wrote 870 identical warnings a minute
// apart). A wake (the owner's backfill) retries at once and starts
// the spacing again.
type fxBackoff struct {
	failures int
	reason   string
}

// fail records one failed attempt and returns the delay before the next and
// whether the failure is new or its reason changed.
func (b *fxBackoff) fail(reason string) (time.Duration, bool) {
	changed := b.failures == 0 || reason != b.reason
	if reason != b.reason {
		b.failures = 0
	}
	b.reason = reason
	b.failures++
	delay := time.Minute << min(b.failures-1, 10)
	return min(delay, flexfetch.RetryAfterFail), changed
}

// succeed ends a failure, returning how many attempts it lasted and its
// last reason; zero when none was running.
func (b *fxBackoff) succeed() (int, string) {
	failures, reason := b.failures, b.reason
	b.failures, b.reason = 0, ""
	return failures, reason
}

// fxFailureWait adjusts the backfill's wait after one failure. A failure no
// retry can cure (an expired or invalid token, a service switched off) parks
// the worker until the owner's backfill or a daemon restart, which a new token
// brings: every further request counts as a failed attempt at IBKR, which
// then locks the account's Flex service, for a new token too.
func fxFailureWait(err error, delay time.Duration) (parked bool, wait time.Duration) {
	failure, ok := errors.AsType[*flexfetch.Failure](err)
	switch {
	case !ok:
		return false, delay
	case !failure.Retryable:
		return true, 0
	case failure.BrokerCode == flexfetch.CodeTooManyFailures:
		return false, max(delay, flexfetch.LockoutWait)
	}
	return false, delay
}

// fxProjectionFailure names a failed projection refresh without its text: a
// retained-statement parse error can quote broker values. A store block keeps
// its cause, so the warning says so and joins an open authority incident.
func fxProjectionFailure(err error) error {
	if err == nil {
		return nil
	}
	failure := &flexfetch.Failure{Reason: rpc.ReconReportReasonProjectionFailed, Retryable: true, Detail: "statement projection refresh failed"}
	if errors.Is(err, corestore.ErrBlocked) {
		return fmt.Errorf("%w: %w", failure, corestore.ErrBlocked)
	}
	return failure
}

// fetchFXStatement retains only a broker-authenticated response matching
// the requested historical range. It serializes on the same lane as ordinary Flex fetches.
func (s *Server) fetchFXStatement(ctx context.Context, from, to time.Time) (flexfetch.Outcome, error) {
	if from.IsZero() || to.IsZero() || from.After(to) || int(to.Sub(from)/(24*time.Hour))+1 > 365 {
		return flexfetch.Outcome{}, &flexfetch.Failure{Reason: rpc.ReconReportReasonQueryInvalid, Detail: "historical FX request range invalid"}
	}
	query := s.cfg.Flex.QueryID
	var outcome flexfetch.Outcome
	err := s.flex.lane.Report(ctx, flexfetch.Query{From: from, To: to, PollAttempts: flexfetch.PollAttempts, QueryID: query, TokenPath: s.cfg.Flex.TokenPath, Broker: s.testSeams.flexRawDateRangeLockedFn}, func(raw []byte) error {
		rows, err := flexstmt.Parse(raw)
		if err != nil {
			return &flexfetch.Failure{Reason: rpc.ReconReportReasonReportInvalid, Detail: "daily FX report could not be parsed"}
		}
		for _, row := range rows {
			if !row.FromDate.Equal(from) || !row.ToDate.Equal(to) {
				return &flexfetch.Failure{Reason: rpc.ReconReportReasonReportInvalid, Detail: "historical FX report does not match requested range"}
			}
		}
		outcome, err = flexfetch.Retain(ctx, raw, flexstore.Selection{ActiveQueryFingerprint: flexstore.QueryFingerprint(query)}, true, s.loadCachedRetainedFlexStatements)
		return err
	})
	return outcome, err
}

func (s *Server) handleFXBackfill(ctx context.Context) (*rpc.FXResult, error) {
	if s.serverCtx == nil || s.serverCtx.Err() != nil {
		return nil, fmt.Errorf("daemon lifecycle unavailable")
	}
	s.startFXWorker(s.serverCtx)
	return s.handleFX(ctx)
}

// fxCalendarSeed requires the broker's full YTD NAV calendar and opening close,
// not just a statement envelope that happens to span those dates.
func fxCalendarSeed(st flexstmt.Statement, from time.Time, through string) bool {
	if st.FromDate.After(from) || st.ToDate.Format(performanceDayFormat) < through {
		return false
	}
	opening, closing := false, false
	for _, row := range st.Equity {
		d := row.ReportDate.Format(performanceDayFormat)
		if d < from.Format(performanceDayFormat) {
			opening = true
		}
		if d == through {
			closing = true
		}
	}
	return opening && closing
}

// fxNextSeed splits a leap-year calendar within Flex's 365-date request bound.
// Each window must include its opening NAV and last broker reporting close.
func fxNextSeed(rows []flexstmt.Statement, from time.Time, through string) (time.Time, time.Time, bool) {
	end, _ := time.Parse(performanceDayFormat, through)
	if end.Before(from) {
		return time.Time{}, time.Time{}, true
	}
	cap := from.AddDate(0, 0, 364)
	if end.Before(cap) {
		cap = end
	}
	for cap.Weekday() == time.Saturday || cap.Weekday() == time.Sunday {
		cap = cap.AddDate(0, 0, -1)
	}
	primary := false
	for _, st := range rows {
		if fxCalendarSeed(st, from, cap.Format(performanceDayFormat)) {
			primary = true
		}
	}
	if !primary {
		return from, cap, false
	}
	if !end.After(cap) {
		return time.Time{}, time.Time{}, true
	}
	tail := cap.AddDate(0, 0, 1)
	for _, st := range rows {
		if fxCalendarSeed(st, tail, through) {
			return time.Time{}, time.Time{}, true
		}
	}
	return tail, end, false
}
