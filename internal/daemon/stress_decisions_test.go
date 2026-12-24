// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/alertshadow"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/stress"
	"github.com/osauer/canary/v5/pkg/futu/futusim"
)

// stressJournalRig is a server that journals into daemon.db and composes real
// briefs. Its stress evaluator reads fixed account, position, regime and event
// evidence, so only the Rulebook read can move the decision.
type stressJournalRig struct {
	*Server
	t      *testing.T
	reader *stressAuthorityTestReader
}

func newStressJournalRig(t *testing.T) *stressJournalRig {
	t.Helper()
	s := newRiskPolicyTestServer(t, dailyBriefPolicyTOML())
	s.logger = NewLogger(&bytes.Buffer{}, "error")
	s.coreStore = openRegimeSnapshotTestStore(t)
	s.regime.stressDecisions = &stressDecisionJournal{core: s.coreStore}
	registry, err := alertshadow.NewEpisodeRegistry(t.Context(), s.coreStore)
	if err != nil {
		t.Fatal(err)
	}
	s.alerts.alertShadow = alertshadow.NewComposer(registry)
	now := time.Now().UTC()
	account := stressAuthorityTestAccount(now)
	account.GrossPositionValue = 20_000
	reader := &stressAuthorityTestReader{
		at: now, accountResult: account,
		positionsBook: &rpc.PositionsResult{AsOf: now, Stocks: []rpc.PositionView{}, Options: []rpc.PositionView{}, Portfolio: &rpc.PositionsPortfolio{}},
		regimeResult:  stressAuthorityHealthyRegime(now),
		eventsResult:  stressAuthorityHealthyMarketEvents(now),
	}
	s.testSeams.stressEvaluationSourceReaderForTest = reader
	return &stressJournalRig{Server: s, t: t, reader: reader}
}

func (r *stressJournalRig) tick() {
	r.t.Helper()
	if !r.stressEvaluationTick(r.t.Context()) {
		r.t.Fatal("the stress evaluation did not publish")
	}
}

// expireRules makes the cached Rulebook result ineligible, as every Regime
// publication does before it wakes the stress evaluator.
func (r *stressJournalRig) expireRules() {
	r.rules.rulesMu.Lock()
	defer r.rules.rulesMu.Unlock()
	r.rules.lastRulesAt = time.Time{}
}

func (r *stressJournalRig) journal() []stressDecisionLine {
	r.t.Helper()
	events, err := loadAllCoreEvents(r.t.Context(), r.coreStore, coreEventStressDecision)
	if err != nil {
		r.t.Fatal(err)
	}
	lines := make([]stressDecisionLine, len(events))
	for i, event := range events {
		if err := json.Unmarshal(event.PayloadJSON, &lines[i]); err != nil {
			r.t.Fatal(err)
		}
	}
	return lines
}

// Unchanged inputs are one decision, however often briefs are read, and
// whether or not the evaluator finds the Rulebook's result in the cache.
func TestStressJournalsOneEventWhileInputsAreUnchanged(t *testing.T) {
	r := newStressJournalRig(t)
	for range 5 {
		r.expireRules()
		r.tick() // no usable cached Rulebook result
		// The evaluator's own Rulebook read counts as the refresh.
		if now := r.orderNow(); !r.rulebookNextRefreshDue(r.currentRulebookBinding(), now).After(now) {
			t.Fatal("the Rulebook refresh would repeat the evaluation the stress read just made")
		}
		if _, err := r.handleBriefSnapshot(t.Context(), &rpc.Request{}); err != nil {
			t.Fatal(err)
		}
		r.tick() // the result the last read left behind
	}
	lines := r.journal()
	if len(lines) != 1 {
		for _, line := range lines {
			t.Logf("%s %s/%s: %+v", line.Fingerprint, line.Action, line.Severity, line.Rows)
		}
		t.Fatalf("unchanged inputs journalled %d stress decisions, want one", len(lines))
	}
	for _, row := range lines[0].Rows {
		if strings.Contains(row.Evidence+row.Guidance, "no current Rulebook result") {
			t.Fatalf("the evaluator did not read the Rulebook when the cache was cold: %+v", row)
		}
	}

	// The hourly heartbeat still records time in state.
	r.regime.stressDecisions.lastWrite = time.Now().Add(-stressDecisionHeartbeat)
	r.tick()
	r.tick()
	if got := len(r.journal()); got != 2 {
		t.Fatalf("after the heartbeat interval the journal holds %d events, want 2", got)
	}
}

func TestStressJournalsARealChangeOnce(t *testing.T) {
	r := newStressJournalRig(t)
	r.tick()
	red := rpc.RegimeIndicatorMeta{Band: "red", Eligibility: &rpc.RegimeEligibility{Eligible: true}}
	r.reader.regimeResult.VIXTermStructure.RegimeIndicatorMeta = red
	r.reader.regimeResult.FundingStress.RegimeIndicatorMeta = red
	r.reader.regimeResult.Composite = rpc.RegimeComposite{ClusterGreenCount: 4, ClusterRedCount: 2, ClusterRankedCount: 6}
	for range 3 {
		if _, err := r.handleBriefSnapshot(t.Context(), &rpc.Request{}); err != nil {
			t.Fatal(err)
		}
		r.tick()
	}
	lines := r.journal()
	if len(lines) != 2 || lines[0].Fingerprint == lines[1].Fingerprint {
		t.Fatalf("one change journalled %d decisions, want the first and the changed one", len(lines))
	}
}

// A brief renders. It writes no stress decision and feeds no alert source, so
// a read can neither open nor clear an episode.
func TestBriefLeavesStressJournalAndAlertAlone(t *testing.T) {
	r := newStressJournalRig(t)
	if _, err := r.handleBriefSnapshot(t.Context(), &rpc.Request{}); err != nil {
		t.Fatal(err)
	}
	if got := len(r.journal()); got != 0 {
		t.Fatalf("a brief journalled %d stress decisions", got)
	}
	scope, err := alertshadow.NewBrokerScope(r.currentBrokerStateScope())
	if err != nil {
		t.Fatal(err)
	}
	stressEvaluations := func() uint64 {
		for _, source := range r.alerts.alertShadow.Status(scope).Sources {
			if source.Source == rpc.AlertSourceStress {
				return source.Measurements.Evaluations
			}
		}
		t.Fatal("no stress source")
		return 0
	}
	if got := stressEvaluations(); got != 0 {
		t.Fatalf("a brief fed the stress alert source %d times", got)
	}
	r.tick()
	if got := stressEvaluations(); got != 1 {
		t.Fatalf("the evaluator fed the stress alert source %d times, want once", got)
	}
}

// Without a Rulebook reading the stress rows stay a data-quality watch, and a
// Rulebook the owner turned off is named as that.
func TestStressRulebookReadNeverInventsAResult(t *testing.T) {
	r := newStressJournalRig(t)

	// Another evaluation holds the single flight past the read's deadline.
	r.rules.rulesEvaluationMu.Lock()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	rules := r.stressRulebookResult(ctx)
	cancel()
	r.rules.rulesEvaluationMu.Unlock()
	if rules != nil {
		t.Fatalf("a read that did not finish returned %+v, want no result", rules)
	}
	result := stress.ComputeStress(rpc.StressInput{
		Now: r.reader.at, Account: *r.reader.accountResult, Positions: *r.reader.positionsBook, Regime: *r.reader.regimeResult,
		Concentration: rpc.StressConcentrationFromRules(rules), NetExposure: rpc.StressNetExposureFromRules(rules),
		MarginHeadroom: rpc.StressMarginHeadroomFromRules(rules),
	})
	watches := 0
	for _, row := range result.Rows {
		if row.Direction == risk.DirectionDataQuality && row.Severity == risk.SeverityWatch {
			watches++
		}
	}
	if watches < 3 {
		t.Fatalf("%d data-quality watches, want concentration, net exposure and margin: %+v", watches, result.Rows)
	}

	// No account identity: nothing to read a Rulebook result for.
	unscoped := r.endpoint
	r.endpoint.Account = ""
	if rules := r.stressRulebookResult(t.Context()); rules != nil {
		t.Fatalf("an unidentified account returned %+v", rules)
	}
	r.endpoint = unscoped

	r.policies.platformSettings = &platformSettingsStore{}
	r.policies.platformSettings.data.Features.Rulebook.Enabled = new(false)
	if got := rpc.StressConcentrationFromRules(r.stressRulebookResult(t.Context())).Reason; got != "the Rulebook is turned off" {
		t.Fatalf("a disabled Rulebook reads %q", got)
	}
}

// The evaluator is the only stress producer, so it runs on whichever broker
// this daemon serves.
func TestStressEvaluatorIsReadyUnderOpenD(t *testing.T) {
	sim := futusim.Start(t, futusim.Options{})
	srv, stop := startOpenDServer(t, sim, opendTestAccount)
	defer stop()
	waitOpenDReady(t, srv)
	if !(daemonStressEvaluationSourceReader{server: srv}).ready() {
		t.Fatal("a ready OpenD session does not start the stress evaluation")
	}
}
