// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/corestore"
	"github.com/osauer/canary/v4/internal/daemon/riskcapital"
	"github.com/osauer/canary/v4/internal/mandate"
	"github.com/osauer/canary/v4/internal/risk"
	"github.com/osauer/canary/v4/internal/rpc"
	ibkrlib "github.com/osauer/canary/v4/pkg/ibkr"
)

const (
	riskCapitalStateFile     = riskcapital.StateFile
	capitalEventsJournalFile = riskcapital.CapitalEventsJournal
	riskPolicyJournalFile    = riskcapital.RiskPolicyJournal
	riskCapitalStateVer      = riskcapital.StateVer
	riskCapitalSQLiteDocVer  = riskcapital.SQLiteDocVer
	riskCapitalPersistEvery  = riskcapital.PersistEvery
)

type (
	riskCapitalStore           = riskcapital.Store
	riskCapitalStateFileV1     = riskcapital.StateFileV1
	riskCapitalSQLiteDocument  = riskcapital.SQLiteDocument
	capitalEventV1             = riskcapital.CapitalEventV1
	capitalReconRef            = riskcapital.CapitalReconRef
	capitalReplayContext       = riskcapital.CapitalReplayContext
	statementCapitalSnapshot   = riskcapital.StatementCapitalSnapshot
	riskCapitalNudgeSnapshot   = riskcapital.NudgeSnapshot
	consoleOverrideGrant       = riskcapital.ConsoleOverrideGrant
	mandateCapitalStateV1      = riskcapital.MandateCapitalStateV1
	mandateFlowBase            = riskcapital.MandateFlowBase
	mandateFlowSuspect         = riskcapital.MandateFlowSuspect
	mandatePnLReading          = riskcapital.MandatePnLReading
	mandateRealised            = riskcapital.MandateRealised
	reconFlow                  = riskcapital.ReconFlow
	nudgeConfirmedFlowSnapshot = riskcapital.NudgeConfirmedFlowSnapshot
)

func newRiskCapitalStore(now func() time.Time, warnf func(format string, args ...any)) *riskCapitalStore {
	return riskcapital.NewStore(now, warnf)
}

func loadCoreEventsForScope(ctx context.Context, core *corestore.Store, scopeKey, eventType string) ([]corestore.EventRecord, error) {
	return riskcapital.LoadCoreEventsForScope(ctx, core, scopeKey, eventType)
}

func (s *Server) installRiskCapitalStore() {
	if s == nil {
		return
	}
	s.policies.riskCapital = riskcapital.NewStore(s.now, s.warnf)
}

func (s *Server) journalRiskPolicyTransition(prev, next string, c *risk.Constitution) {
	entry := map[string]any{
		"version": 1, "at": time.Now().UTC(), "kind": "policy_status", "from": prev, "to": next,
	}
	if c != nil {
		entry["policy_id"] = c.PolicyID
		entry["policy_version"] = c.PolicyVersion
		entry["fingerprint_version"] = rpc.RiskConstitutionFingerprintVersion
		entry["policy_fingerprint"] = c.FingerprintKey()
	}
	if s.policies.riskCapital != nil {
		_ = s.policies.riskCapital.RecordDeskGovernanceEvent(entry)
	} else {
		appendRiskPolicyJournal(entry)
	}
}

func appendRiskPolicyJournal(entry map[string]any) {
	riskcapital.AppendRiskPolicyJournal(entry)
}

func constitutionFingerprint(c *risk.Constitution) string {
	return riskcapital.ConstitutionFingerprint(c)
}

func validateOverride(p rpc.OverrideParams, c *risk.Constitution) (string, string, error) {
	return riskcapital.ValidateOverride(p, c)
}

func riskCapitalScopeKey(scope brokerStateScope) (string, error) {
	return riskcapital.ScopeKey(scope)
}

func mandateOwnerStopHolds(v *mandate.Verdict, sleeve, ccy string) string {
	return riskcapital.MandateOwnerStopHolds(v, sleeve, ccy)
}

func mandateOwnerStopReleaseClause(s *mandate.SleeveStop) string {
	return riskcapital.MandateOwnerStopReleaseClause(s)
}

func mandateOwnerStopSentence(s *mandate.SleeveStop, ccy string) string {
	return riskcapital.MandateOwnerStopSentence(s, ccy)
}

func mandatePolicyNumbers(c *risk.Constitution) mandate.Policy {
	return riskcapital.MandatePolicyNumbers(c)
}

func mandatePositionsKey(raw []*ibkrlib.RawPosition) string {
	return riskcapital.MandatePositionsKey(raw)
}

func mandateQuantities(raw []*ibkrlib.RawPosition) map[int]float64 {
	return riskcapital.MandateQuantities(raw)
}

func mandateQuantitiesKey(qty map[int]float64) string {
	return riskcapital.MandateQuantitiesKey(qty)
}

func mandateSessionDate(at time.Time) string {
	return riskcapital.MandateSessionDate(at)
}

func mandateStopOver(v mandate.Verdict) bool {
	return riskcapital.MandateStopOver(v)
}

func mandateRealisedFrom(daily map[string]float64, reserve float64) mandateRealised {
	return riskcapital.MandateRealisedFrom(daily, reserve)
}

func mandateTradesExplain(base mandateFlowBase, pnl mandatePnLReading, asOf time.Time, flows, threshold float64) (float64, int, bool) {
	return riskcapital.MandateTradesExplain(base, pnl, asOf, flows, threshold)
}

func mandateOwnerUse(v *mandate.Verdict) float64 {
	return riskcapital.MandateOwnerUse(v)
}
