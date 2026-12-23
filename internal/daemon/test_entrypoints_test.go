// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	edgecore "github.com/osauer/canary/v5/internal/edge"
	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/mandate"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/register"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkr "github.com/osauer/canary/v5/pkg/ibkr"
)

// Short forms of production entry points that only tests call. They live
// here so the shipped package holds nothing production cannot reach.

// Quote only the nearest actual contracts for this expiry. The broker's
// separate SecDef expiry/strike sets must never consume these three slots.
func selectAddCall(ctx context.Context, side addSide, calls []ibkr.ResolvedOrderContract, spot float64, quote addQuote) rpc.AddCallCandidate {
	row, _ := selectAddCallNear(ctx, side, calls, spot, quote)
	return row
}

func defaultAddSide(right string) addSide { return (*Server)(nil).addSide(right) }

// cashSweepAssumedSession is the instrument's assumed session (A5) for the
// days from now: one window a weekday, holidays not modelled.
func cashSweepAssumedSession(instrument string, now time.Time) *rpc.BondSession {
	conv, ok := cashSweepInstrumentConventions[instrument]
	if !ok || conv.TimeZone == "" {
		return nil
	}
	loc, err := time.LoadLocation(conv.TimeZone)
	if err != nil {
		return nil
	}
	s := &rpc.BondSession{Source: rpc.BondSessionSourceAssumed, Label: conv.SessionLabel + " (assumed hours)", TimeZone: conv.TimeZone}
	local := now.In(loc)
	today := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)
	for i := range cashSweepAssumedSessionDays {
		day := today.AddDate(0, 0, i)
		if day.Weekday() == time.Saturday || day.Weekday() == time.Sunday {
			continue
		}
		open := time.Date(day.Year(), day.Month(), day.Day(), conv.Open/100, conv.Open%100, 0, 0, loc)
		closeAt := time.Date(day.Year(), day.Month(), day.Day(), conv.Close/100, conv.Close%100, 0, 0, loc)
		s.Windows = append(s.Windows, rpc.BondSessionWindow{Open: open.UTC(), Close: closeAt.UTC()})
	}
	return s
}

// admits reports whether a preview is inside the exception.
func (x closeReduceOnlyException) admits(preview *rpc.OrderPreviewResult) bool {
	return preview != nil && len(x.previewBlockers(preview)) == 0
}

func (s *Server) handleCashSweepPreferences() (*rpc.CashSweepPreferences, error) {
	ctx, cancel := context.WithTimeout(context.Background(), unaryDeadline(rpc.MethodCashSweepPreferencesGet))
	defer cancel()
	return s.handleCashSweepPreferencesContext(ctx)
}

func deskAuthorityDigest(actionID, terms, review string) string {
	return deskSignedDigest(deskAuthorityDigestPrefix, actionID, terms, review)
}

func deskOverrideDigest(actionID, terms, review string) string {
	return deskSignedDigest(deskOverrideDigestPrefix, actionID, terms, review)
}

func edgeStatementsForScope(statements []flexstmt.Statement, scope stateio.BrokerScope) []flexstmt.Statement {
	out := make([]flexstmt.Statement, 0, len(statements))
	for _, statement := range statements {
		if strings.EqualFold(strings.TrimSpace(statement.AccountID), strings.TrimSpace(scope.Account)) {
			out = append(out, statement)
		}
	}
	return out
}

func selectEdgeOptionEpisodes(in []edgecore.OptionEpisode, limit int) []edgecore.OptionEpisode {
	ranked := rankEdgeOptionEpisodes(in, limit)
	return ranked[:min(len(ranked), max(limit, 0))]
}

func selectEdgeOptionOpenPositions(in []edgecore.OptionOpenPosition, limit int) []edgecore.OptionOpenPosition {
	ranked := rankEdgeOptionOpenPositions(in, limit)
	return ranked[:min(len(ranked), max(limit, 0))]
}

// loadRetainedFlexStatements parses every retained raw statement, newest
// file first. A file that no longer parses is reported, never skipped
// silently.
func loadRetainedFlexStatements() ([]flexstmt.Statement, []string, error) {
	return loadRetainedFlexStatementsContextSelected(context.Background(), nil, flexEvidenceSelection{IncludeAll: true})
}

func loadRetainedFlexStatementsContextSelected(ctx context.Context, checkpoint func(string) error, selection flexEvidenceSelection) ([]flexstmt.Statement, []string, error) {
	return loadRetainedFlexStatementsWith(ctx, checkpoint, selection, nil, func(ctx context.Context, path string) ([]flexstmt.Statement, error) {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		return flexstmt.ParseContext(ctx, data)
	})
}

// retainFlexStatement accepts every complete, typed broker report, even when
// its coverage date or generation timestamp has not advanced. IBKR activity
// reports are business-day reports, and the configured query may change while
// IBKR keeps the same generation timestamp. Exact bytes reuse retained
// evidence; changed bytes at the same generation are retained as the latest
// query result. Strictly older broker generations remain rejected.
func retainFlexStatement(raw []byte) (flexFetchOutcome, error) {
	return retainFlexStatementSelected(context.Background(), raw, flexEvidenceSelection{IncludeAll: true})
}

func retainFlexStatementSelected(ctx context.Context, raw []byte, selection flexEvidenceSelection) (flexFetchOutcome, error) {
	return retainFlexStatementWithGenerationPolicy(ctx, raw, selection, false)
}

// Historical reports may be broker-cached before a newly generated
// annual report. Their generation must advance their own account/date-range scope,
// not the generation of an unrelated date range. Ordinary fetches retain the
// global freshness guard. Historical FX acquisition and Edge's statement
// chunks use this: IBKR can re-serve a range's earlier generation.
func retainFlexStatementWithGenerationPolicy(ctx context.Context, raw []byte, selection flexEvidenceSelection, historical bool) (flexFetchOutcome, error) {
	return retainFlexStatementAgainst(ctx, raw, selection, historical, func(ctx context.Context) ([]flexstmt.Statement, []string, error) {
		return loadRetainedFlexStatementsContextSelected(ctx, nil, selection)
	})
}

// parse shares the same pure parser with readers that have already hashed the
// files and checked them against the accepted SQLite inventory. Those callers
// still recheck inventory, query and account authority before serving evidence.
func (c *retainedFlexCache) parse(ctx context.Context, files []statementProjectionFile) ([]flexstmt.Statement, error) {
	if err := c.lock(ctx); err != nil {
		return nil, err
	}
	defer func() { <-c.gate }()
	return c.parseLocked(ctx, files)
}

// polling reports whether the process-list poller is running.
func (w *gatewayAppWatch) polling() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.stop != nil
}

// lendingMarketRows admits at most a small pending batch per source family.
// Every candidate still receives a row, so capacity cannot silently erase the
// wider universe. Later reads replenish admission as the joined worker advances.
func (s *Server) lendingMarketRows(bulk marketEventBorrowFeeEntry, health rpc.SourceHealth, symbols []string, now time.Time) []rpc.LendingMarketRow {
	return s.lendingMarketRowsForFamily(bulk, health, symbols, now, "lending")
}

func projectLendingScreen(bulk marketEventBorrowFeeEntry, health rpc.SourceHealth, p rpc.LendingScreenParams, now time.Time) rpc.LendingScreenResult {
	out := lendingScreenCandidates(bulk, health, p, now)
	if out.Status == "observed" {
		finishLendingScreen(&out, p)
	}
	return out
}

// mandateAllocationPlan is the allocation plan of the policy in force, from
// the resolved register (internal-docs/design/strategy-register.md, section
// 2): one machine sleeve per entry, its allocation the entry's and its stage
// the part it reserves, which is its scale while it is live and nothing in
// shadow, suspended or on hold. A live entry that holds keeps its reservation
// while its sleeve holds positions, so a new build or a key the owner is
// fixing never reshuffles the allocations. The core's sleeve and the overlay
// are always listed, as before the register; the core's contract is placed
// with the core. Every other leg is the owner's: no order path in this build
// places units in a machine sleeve by its fills, so placement is total and
// never unknown.
func mandateAllocationPlan(c *risk.Constitution, resolved []register.Resolved, coreContracts []int, legs []mandate.Leg) *mandate.AllocationPlan {
	placed := map[string]string{}
	if c != nil && c.Mandate != nil && c.Mandate.Core != nil {
		for _, id := range coreContracts {
			placed[mandateConLegID(id)] = mandate.SleeveCore
		}
	}
	return mandateAllocationPlanPlaced(c, resolved, placed, legs)
}

// mandateOrderSleeve places an order by its contract id, which the order
// path resolves before every gate: the core's contract is the core's
// whoever sends it, everything else the owner's.
func mandateOrderSleeve(coreContracts []int, draft rpc.OrderDraft) string {
	if draft.Contract.ConID > 0 && slices.Contains(coreContracts, draft.Contract.ConID) {
		return mandate.SleeveCore
	}
	return mandate.SleeveOwner
}

// mandateLastSessions returns the dates of the last completed US equity
// session and the one before it.
func mandateLastSessions(now time.Time) (last, previous string, ok bool) {
	return mandateLastSessionsIn(now, marketcal.MarketUSEquity)
}

func (c *mandateVerdictCache) current() (*rpc.MandateRiskResult, *mandate.Input, time.Time, string) {
	k := c.kept()
	return k.result, k.input, k.evaluatedAt, k.fingerprint
}

// fetchMarketHistory composes acquisition and selection around the broker reader;
// the reader owns exact contract resolution and session continuity.
func fetchMarketHistory(ctx context.Context, p rpc.MarketHistoryParams, tailDays int, now time.Time, fetch func(context.Context, broker.Instrument, int, string, time.Duration) (broker.BarSeries, error)) (*rpc.MarketHistoryResult, error) {
	return readMarketHistoryBars(ctx, p, tailDays, now, fetch, false)
}

func (s *Server) confirmPreviewTokenForPlace(token string) (orderPreviewTokenPayload, error) {
	return s.confirmPreviewTokenForPlaceWithOrderID(token, 0, "preview token confirmed for broker place flow")
}

func (s *Server) confirmPreviewTokenForPlaceWithOrderID(token string, reservedOrderID int, message string) (orderPreviewTokenPayload, error) {
	payload, err := s.verifyPreviewTokenForPlace(token)
	if err != nil {
		return orderPreviewTokenPayload{}, err
	}

	now := time.Now().UTC()
	if s.now != nil {
		now = s.now().UTC()
	}
	if err := s.orders.orderJournal.StagePreTransmit(payload.TokenID, payload.AuthorityEpoch, payload.SignerGeneration, reservedOrderID, corestore.ActionPlace, corestore.OriginDaemon, []orderJournalEvent{previewTokenConfirmedEvent(payload, reservedOrderID, now, message)}); err != nil {
		return orderPreviewTokenPayload{}, fmt.Errorf("%w: %w", ErrTradingDisabled, err)
	}
	return payload, nil
}

func newPlatformSettingsStore(path string) (*platformSettingsStore, error) {
	s := &platformSettingsStore{path: path}
	if err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *platformSettingsStore) load() error {
	raw, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.data.Version = platformSettingsDocVersion
			return nil
		}
		return fmt.Errorf("read platform settings: %w", err)
	}
	data, err := decodePlatformSettings(raw)
	if err != nil {
		return fmt.Errorf("decode platform settings: %w", err)
	}
	s.data = data
	return nil
}

// tradingControlGeneration returns the durable generation of the runtime
// controls that can change whether a broker write is permitted: freeze and
// the TWS order control (its switch and its paper proof); the four limit
// overrides it once also covered are retired. It is a store property rather
// than an RPC revision so wire guards can compare one monotonic value without
// depending on publication timing at another surface.
func (s *platformSettingsStore) tradingControlGeneration() uint64 {
	if s == nil {
		return 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.data.TradingControlGeneration
}

// PolicyCheckRuleIDs lists the catalogue's rule ids in order.
func PolicyCheckRuleIDs() []string {
	out := make([]string, 0, len(policyCheckCatalogue))
	for _, r := range policyCheckCatalogue {
		out = append(out, r.id)
	}
	return out
}

// cashSweepLedger reads cash per currency from a current one-shot account
// ledger: the non-base rows and the base row. Anything less is unavailable.
func cashSweepLedger(acct *rpc.AccountResult) (string, map[string]cashSweepLedgerRow, string) {
	return cashSweepLedgerAt(acct, time.Now().UTC())
}

// evaluateOptionExit evaluates a row whose quote was requested, under the
// standard Rulebook expiry act level, with no underlying price or carried
// high water.
func evaluateOptionExit(cfg protectionTrailOptionPolicy, row rpc.PositionView, now time.Time, directionalIntent, standalone, roleAllowed bool, lossExitPct float64) risk.OptionExitDecision {
	return evaluateOptionExitRow(cfg, row, now, optionExitRowContext{
		directionalIntent: directionalIntent, standalone: standalone, roleAllowed: roleAllowed,
		lossExitPct: lossExitPct, expiryCloseDTE: risk.DefaultRulebookPolicy().RunwayActDTE,
	})
}

func (e *proposalEngine) generate(ctx context.Context, policy protectionPolicy, status rpc.ProtectionPolicyStatus, acct *rpc.AccountResult, pos *rpc.PositionsResult, sources rpc.TradeProposalSourceFingerprints, marketEvents *rpc.MarketEventsResult, scope stateio.BrokerScope, now time.Time) ([]rpc.TradeProposal, []thetaSuppression) {
	proposals, suppressions, _, _, _, _ := e.generateBook(ctx, policy, status, acct, pos, sources, marketEvents, scope, now)
	e.mergeSameContract(proposals)
	return proposals, suppressions
}

// generateBook is generate with the book's standing protection records: the
// held long options the engine skips as hedges are returned beside the
// proposals, so a consumer can show a hedge as what it is instead of nothing.
// The fourth value is the premium budget governor's status, nil while its
// bucket is not enabled; the fifth the mandate's forced-reduction status,
// nil while the constitution carries no [mandate]; the sixth the core
// sleeve's row status, nil while it carries no [mandate.core].
func (e *proposalEngine) generateBook(ctx context.Context, policy protectionPolicy, status rpc.ProtectionPolicyStatus, acct *rpc.AccountResult, pos *rpc.PositionsResult, sources rpc.TradeProposalSourceFingerprints, marketEvents *rpc.MarketEventsResult, scope stateio.BrokerScope, now time.Time) ([]rpc.TradeProposal, []thetaSuppression, []rpc.OptionHedge, *rpc.TradeProposalBudgetStatus, *rpc.TradeProposalMandateStatus, *rpc.TradeProposalCoreStatus) {
	out, suppressions, hedges, budget, mandateStatus, coreStatus, _ := e.generateBookWithStrategies(ctx, policy, status, acct, pos, sources, marketEvents, scope, now)
	return out, suppressions, hedges, budget, mandateStatus, coreStatus
}

// mergeSameContractProposals merges the rows in place. channel says which
// rows Canary places itself; nil treats every row as waiting for approval.
func mergeSameContractProposals(proposals []rpc.TradeProposal, channel func(rpc.TradeProposal) sameContractChannel) {
	mergeSameContractProposalsLatched(proposals, channel, false)
}

func autoExtendEligible(policyStatus string, pol *risk.Constitution, rep *rpc.ReconResult, now time.Time) bool {
	_, held := autoExtendHoldFor(policyStatus, pol, rep, now)
	return !held
}

// reduceTargetRow resolves the holding a single reduction names. A long
// option held against a sold one is reduced with it, as whole units of the
// strategy, never alone (proposal_strategy_legs.go); contracts of it held
// outside the strategy are a line of their own, which reduces alone.
func reduceTargetRow(pos *rpc.PositionsResult, conID int, symbol string) (rpc.PositionView, []rpc.TradingBlocker) {
	return reduceTargetRowWithCover(pos, pos, conID, symbol)
}

// regimeRefreshLoop is the loop the daemon runs for its whole life: the
// scheduler below on this daemon's cache and wake channel. Each tick first
// writes the Edge session record the held snapshot owes, so a session gets
// its record from the daemon's own work and not from whoever reads Regime
// that evening.
func (s *Server) regimeRefreshLoop(ctx context.Context, pollEvery time.Duration, ready func() bool, refresh regimecore.SnapshotRefreshFunc) {
	runRegimeRefreshLoop(ctx, s.regime.regimeSnapshots, pollEvery, regimeSnapshotRefreshAhead, s.regimeRefreshWakeChannel(), ready, refresh,
		func() { s.recordHeldEdgeSessionStamp(ctx) })
}

func (s *Server) recordRegimeProjectionReceipt(ctx context.Context, publication regimecore.SnapshotPublication) error {
	return s.recordRegimeProjectionReceiptWithDecision(ctx, publication, regimeDecisionEventRecorded)
}

// riskPolicyBrakeError is the brake as the admission and wire-guard checks
// report it: a trading-disabled error carrying the blocker's words.
func (s *Server) riskPolicyBrakeError(draft rpc.OrderDraft, position rpc.OrderPositionImpact) error {
	return s.riskPolicyBrakeErrorFor(draft, position, false)
}

// DefaultRulebookPolicyTOML renders Canary's Rulebook defaults as the
// complete, commented file Canary materializes.
func DefaultRulebookPolicyTOML() ([]byte, error) {
	return RulebookPolicyTemplate(rulebookEditRelease), nil
}

// legacyLiveMarkScope is where v3.25.4 and earlier kept a strategy's
// marks, for every account alike. Nothing reads it as a measure.
func legacyLiveMarkScope(id string) string { return "strategy/" + id }

// activeCount reports the number of distinct symbols currently held by
// the manager. Used by tests; safe to call concurrently.
func (m *subManager) activeCount() int {
	m.subsMu.Lock()
	defer m.subsMu.Unlock()
	return len(m.subs)
}
