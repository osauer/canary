// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rpc

import "time"

// MethodLifetime says whether a daemon method is a bounded request or owns a
// stream that lives until its caller cancels it.
type MethodLifetime uint8

// Method lifetime values distinguish bounded calls from caller-owned streams.
const (
	MethodLifetimeUnary MethodLifetime = iota + 1
	MethodLifetimeStreaming
)

// MethodTiming is the shared timing contract for one daemon RPC method.
// DaemonTimeout is the daemon's own handler deadline. Adapters must add an
// explicit positive headroom rather than copying this value into another
// timeout table; that leaves enough time for the daemon's classified response
// to cross the socket before the caller gives up.
type MethodTiming struct {
	Method        string
	Lifetime      MethodLifetime
	DaemonTimeout time.Duration
}

// ClientTimeout returns the deadline a caller should use after choosing its
// transport/rendering headroom. Streaming methods have no fixed deadline.
// A non-positive headroom is a programming error because equal client and
// daemon deadlines race and can hide the daemon's typed timeout response.
func (t MethodTiming) ClientTimeout(headroom time.Duration) time.Duration {
	if t.Lifetime == MethodLifetimeStreaming {
		return 0
	}
	if headroom <= 0 {
		panic("rpc: client timeout headroom must be positive")
	}
	return t.DaemonTimeout + headroom
}

// methodTimings is the timing authority for every method dispatched by the
// daemon. Keep policy and behavior in the daemon handlers; this catalog owns
// only the lifetime class and outer request budget shared by adapters.
var methodTimings = []MethodTiming{
	{Method: MethodAccountSummary, Lifetime: MethodLifetimeUnary, DaemonTimeout: 10 * time.Second},
	{Method: MethodAccountIntraday, Lifetime: MethodLifetimeUnary, DaemonTimeout: 5 * time.Second},
	{Method: MethodPositionsList, Lifetime: MethodLifetimeUnary, DaemonTimeout: 30 * time.Second},
	{Method: MethodPositionsRisk, Lifetime: MethodLifetimeUnary, DaemonTimeout: 30 * time.Second},
	{Method: MethodPortfolioSnapshot, Lifetime: MethodLifetimeUnary, DaemonTimeout: 35 * time.Second},
	{Method: MethodPortfolioPlan, Lifetime: MethodLifetimeUnary, DaemonTimeout: 150 * time.Second},
	{Method: MethodMarketSnapshot, Lifetime: MethodLifetimeUnary, DaemonTimeout: 35 * time.Second},
	{Method: MethodMarketHistory, Lifetime: MethodLifetimeUnary, DaemonTimeout: 35 * time.Second},
	{Method: MethodMarketTape, Lifetime: MethodLifetimeUnary, DaemonTimeout: 35 * time.Second},
	{Method: MethodMarketRead, Lifetime: MethodLifetimeUnary, DaemonTimeout: 35 * time.Second},
	{Method: MethodMarketBond, Lifetime: MethodLifetimeUnary, DaemonTimeout: 15 * time.Second},
	{Method: MethodQuoteSnapshot, Lifetime: MethodLifetimeUnary, DaemonTimeout: 10 * time.Second},
	{Method: MethodQuoteSubscribe, Lifetime: MethodLifetimeStreaming},
	{Method: MethodDisplaySubscribe, Lifetime: MethodLifetimeStreaming},
	{Method: MethodRevisionsSubscribe, Lifetime: MethodLifetimeStreaming},
	{Method: MethodChainFetch, Lifetime: MethodLifetimeUnary, DaemonTimeout: 50 * time.Second},
	{Method: MethodChainExpiries, Lifetime: MethodLifetimeUnary, DaemonTimeout: 50 * time.Second},
	{Method: MethodChainsRecorded, Lifetime: MethodLifetimeUnary, DaemonTimeout: 10 * time.Second},
	{Method: MethodChainsRecordedRows, Lifetime: MethodLifetimeUnary, DaemonTimeout: 30 * time.Second},
	{Method: MethodTechnical, Lifetime: MethodLifetimeUnary, DaemonTimeout: 75 * time.Second},
	{Method: MethodAddCallPlan, Lifetime: MethodLifetimeUnary, DaemonTimeout: 150 * time.Second},
	{Method: MethodAddMarket, Lifetime: MethodLifetimeUnary, DaemonTimeout: 120 * time.Second},
	{Method: MethodAddSearch, Lifetime: MethodLifetimeUnary, DaemonTimeout: 15 * time.Second},
	{Method: MethodAddPlan, Lifetime: MethodLifetimeUnary, DaemonTimeout: 90 * time.Second},
	{Method: MethodAddPreview, Lifetime: MethodLifetimeUnary, DaemonTimeout: 150 * time.Second},
	{Method: MethodSetupsEvaluate, Lifetime: MethodLifetimeUnary, DaemonTimeout: 150 * time.Second},
	{Method: MethodSetupsOptions, Lifetime: MethodLifetimeUnary, DaemonTimeout: 60 * time.Second},
	{Method: MethodSetupsCoverage, Lifetime: MethodLifetimeUnary, DaemonTimeout: 5 * time.Second},
	{Method: MethodSetupsMarkouts, Lifetime: MethodLifetimeUnary, DaemonTimeout: 10 * time.Second},
	{Method: MethodMarketCalendar, Lifetime: MethodLifetimeUnary, DaemonTimeout: 2 * time.Second},
	{Method: MethodDataHealth, Lifetime: MethodLifetimeUnary, DaemonTimeout: 10 * time.Second},
	{Method: MethodDataCheck, Lifetime: MethodLifetimeUnary, DaemonTimeout: 2 * time.Second},
	{Method: MethodStatusHealth, Lifetime: MethodLifetimeUnary, DaemonTimeout: 10 * time.Second},
	// A processor profile samples for up to ProfileMaxSeconds.
	{Method: MethodProfileTake, Lifetime: MethodLifetimeUnary, DaemonTimeout: (ProfileMaxSeconds + 10) * time.Second},
	{Method: MethodTradingStatus, Lifetime: MethodLifetimeUnary, DaemonTimeout: 5 * time.Second},
	{Method: MethodCashSweepPreferencesGet, Lifetime: MethodLifetimeUnary, DaemonTimeout: 5 * time.Second},
	{Method: MethodHoldingLocksList, Lifetime: MethodLifetimeUnary, DaemonTimeout: 5 * time.Second},
	{Method: MethodHoldingLocksReplace, Lifetime: MethodLifetimeUnary, DaemonTimeout: 5 * time.Second},
	{Method: MethodWatchlistList, Lifetime: MethodLifetimeUnary, DaemonTimeout: 5 * time.Second},
	{Method: MethodWatchlistReplace, Lifetime: MethodLifetimeUnary, DaemonTimeout: 5 * time.Second},
	{Method: MethodWatchlistAdd, Lifetime: MethodLifetimeUnary, DaemonTimeout: 5 * time.Second},
	{Method: MethodWatchlistRemove, Lifetime: MethodLifetimeUnary, DaemonTimeout: 5 * time.Second},
	{Method: MethodCashSweepPrioritySet, Lifetime: MethodLifetimeUnary, DaemonTimeout: 5 * time.Second},
	// The cash policy reads include the account read (10s) and the
	// statements the interest rates come from.
	{Method: MethodDeskExecutionCapabilities, Lifetime: MethodLifetimeUnary, DaemonTimeout: 5 * time.Second},
	{Method: MethodDeskExecutionLookup, Lifetime: MethodLifetimeUnary, DaemonTimeout: 10 * time.Second},
	{Method: MethodDeskExecutionSubmit, Lifetime: MethodLifetimeUnary, DaemonTimeout: 150 * time.Second},
	{Method: MethodDeskAuthorityStatus, Lifetime: MethodLifetimeUnary, DaemonTimeout: 10 * time.Second},
	{Method: MethodDeskAuthorityPrepare, Lifetime: MethodLifetimeUnary, DaemonTimeout: 10 * time.Second},
	{Method: MethodDeskAuthorityConfirm, Lifetime: MethodLifetimeUnary, DaemonTimeout: 20 * time.Second},
	{Method: MethodDeskAuthorityControl, Lifetime: MethodLifetimeUnary, DaemonTimeout: 10 * time.Second},
	{Method: MethodDeskOverridePrepare, Lifetime: MethodLifetimeUnary, DaemonTimeout: 10 * time.Second},
	{Method: MethodDeskOverrideConfirm, Lifetime: MethodLifetimeUnary, DaemonTimeout: 15 * time.Second},
	{Method: MethodCashPolicyGet, Lifetime: MethodLifetimeUnary, DaemonTimeout: 20 * time.Second},
	{Method: MethodCashPolicyCheck, Lifetime: MethodLifetimeUnary, DaemonTimeout: 20 * time.Second},
	{Method: MethodCashPolicyApply, Lifetime: MethodLifetimeUnary, DaemonTimeout: 20 * time.Second},
	{Method: MethodSettingsGet, Lifetime: MethodLifetimeUnary, DaemonTimeout: 5 * time.Second},
	{Method: MethodSettingsUpdate, Lifetime: MethodLifetimeUnary, DaemonTimeout: 5 * time.Second},
	{Method: MethodOrdersOpen, Lifetime: MethodLifetimeUnary, DaemonTimeout: 5 * time.Second},
	{Method: MethodOrdersHistory, Lifetime: MethodLifetimeUnary, DaemonTimeout: 5 * time.Second},
	{Method: MethodOrderStatus, Lifetime: MethodLifetimeUnary, DaemonTimeout: 5 * time.Second},
	{Method: MethodOrderPreview, Lifetime: MethodLifetimeUnary, DaemonTimeout: 55 * time.Second},
	{Method: MethodStrategyPreview, Lifetime: MethodLifetimeUnary, DaemonTimeout: 55 * time.Second},
	{Method: MethodStrategySpreads, Lifetime: MethodLifetimeUnary, DaemonTimeout: 120 * time.Second},
	{Method: MethodStrategySpreadPlan, Lifetime: MethodLifetimeUnary, DaemonTimeout: 150 * time.Second},
	{Method: MethodBreadthSPX, Lifetime: MethodLifetimeUnary, DaemonTimeout: 2 * time.Second},
	{Method: MethodGammaZeroSPX, Lifetime: MethodLifetimeUnary, DaemonTimeout: 55 * time.Second},
	{Method: MethodMacroSnapshot, Lifetime: MethodLifetimeUnary, DaemonTimeout: 2 * time.Second},
	{Method: MethodRegimeSnapshot, Lifetime: MethodLifetimeUnary, DaemonTimeout: 50 * time.Second},
	// The regime snapshot's own read; compacting it adds no wait.
	{Method: MethodRegimeMonitor, Lifetime: MethodLifetimeUnary, DaemonTimeout: 50 * time.Second},
	// The sum of its sequential reads: account, positions, regime, market
	// events, rules and the account P&L retry.
	{Method: MethodStressSnapshot, Lifetime: MethodLifetimeUnary, DaemonTimeout: 135 * time.Second},
	// The mandate verdict reads the account (10s) and the positions (30s)
	// before a simulation that takes milliseconds.
	{Method: MethodMandateRisk, Lifetime: MethodLifetimeUnary, DaemonTimeout: 55 * time.Second},
	// The core target measures the mandate as mandate.risk does, then reads
	// its own stores and runs a few dozen simulations for the headroom.
	{Method: MethodCoreTarget, Lifetime: MethodLifetimeUnary, DaemonTimeout: 55 * time.Second},
	{Method: MethodStrategyTarget, Lifetime: MethodLifetimeUnary, DaemonTimeout: 55 * time.Second},
	// Strategy one screens the S&P 500 constituents from the breadth
	// engine's memory and reads highs and lows for at most eight names.
	{Method: MethodStrategyOne, Lifetime: MethodLifetimeUnary, DaemonTimeout: 55 * time.Second},
	// The replay reads five years of daily bars once (the charts' 25 s
	// read) and runs the rule over about sixty month-ends.
	{Method: MethodStrategyReplay, Lifetime: MethodLifetimeUnary, DaemonTimeout: 55 * time.Second},
	// The resolver asks up to six contract-details forms, each bounded.
	{Method: MethodCoreResolve, Lifetime: MethodLifetimeUnary, DaemonTimeout: 55 * time.Second},
	{Method: MethodOrderPlace, Lifetime: MethodLifetimeUnary, DaemonTimeout: 15 * time.Second},
	{Method: MethodOrderStage, Lifetime: MethodLifetimeUnary, DaemonTimeout: 15 * time.Second},
	{Method: MethodStagingStatus, Lifetime: MethodLifetimeUnary, DaemonTimeout: 5 * time.Second},
	{Method: MethodStagingSet, Lifetime: MethodLifetimeUnary, DaemonTimeout: 5 * time.Second},
	{Method: MethodStagingClear, Lifetime: MethodLifetimeUnary, DaemonTimeout: 5 * time.Second},
	{Method: MethodOrderModify, Lifetime: MethodLifetimeUnary, DaemonTimeout: 15 * time.Second},
	{Method: MethodOrderCancel, Lifetime: MethodLifetimeUnary, DaemonTimeout: 15 * time.Second},
	// A client-0 control request: the inventory wait, then connect (10s),
	// bind (10s) and the broker's answer (5s), each bounded in pkg/ibkr.
	{Method: MethodOrderTWSCancel, Lifetime: MethodLifetimeUnary, DaemonTimeout: 40 * time.Second},
	{Method: MethodOrderTWSModify, Lifetime: MethodLifetimeUnary, DaemonTimeout: 40 * time.Second},
	{Method: MethodAlertCandidates, Lifetime: MethodLifetimeUnary, DaemonTimeout: 2 * time.Second},
	{Method: MethodAlertDeliveryProof, Lifetime: MethodLifetimeUnary, DaemonTimeout: 2 * time.Second},
	{Method: MethodRulesHistory, Lifetime: MethodLifetimeUnary, DaemonTimeout: 15 * time.Second},
	{Method: MethodReconEquity, Lifetime: MethodLifetimeUnary, DaemonTimeout: 15 * time.Second},
	{Method: MethodReportingStatus, Lifetime: MethodLifetimeUnary, DaemonTimeout: 5 * time.Second},
	{Method: MethodFX, Lifetime: MethodLifetimeUnary, DaemonTimeout: 30 * time.Second},
	{Method: MethodFXBackfill, Lifetime: MethodLifetimeUnary, DaemonTimeout: 30 * time.Second},
	{Method: MethodReportingPerformance, Lifetime: MethodLifetimeUnary, DaemonTimeout: 15 * time.Second},
	{Method: MethodReportingCosts, Lifetime: MethodLifetimeUnary, DaemonTimeout: 15 * time.Second},
	{Method: MethodReportingValidate, Lifetime: MethodLifetimeUnary, DaemonTimeout: 9 * time.Minute},
	{Method: MethodEdgeSnapshot, Lifetime: MethodLifetimeUnary, DaemonTimeout: 5 * time.Second},
	// The replay reads retained statements, recorded chains and the cached
	// daily history of each underlying; an uncached history is fetched once.
	{Method: MethodEdgeReplay, Lifetime: MethodLifetimeUnary, DaemonTimeout: 60 * time.Second},
	{Method: MethodEdgeLevels, Lifetime: MethodLifetimeUnary, DaemonTimeout: 60 * time.Second},
	// A read of the saved scorecard publication; the worker evaluates it.
	{Method: MethodScorecardRead, Lifetime: MethodLifetimeUnary, DaemonTimeout: 10 * time.Second},
	{Method: MethodLendingMarket, Lifetime: MethodLifetimeUnary, DaemonTimeout: 20 * time.Second},
	{Method: MethodShortInterestScreen, Lifetime: MethodLifetimeUnary, DaemonTimeout: 20 * time.Second},
	{Method: MethodLendingScreen, Lifetime: MethodLifetimeUnary, DaemonTimeout: 20 * time.Second},
	{Method: MethodFinancingFees, Lifetime: MethodLifetimeUnary, DaemonTimeout: 5 * time.Second},
	{Method: MethodMarketEventsSnapshot, Lifetime: MethodLifetimeUnary, DaemonTimeout: 20 * time.Second},
	{Method: MethodAutoTradeStatus, Lifetime: MethodLifetimeUnary, DaemonTimeout: 5 * time.Second},
	{Method: MethodRulesSnapshot, Lifetime: MethodLifetimeUnary, DaemonTimeout: 15 * time.Second},
	{Method: MethodBriefSnapshot, Lifetime: MethodLifetimeUnary, DaemonTimeout: 75 * time.Second},
	{Method: MethodNudgesSnapshot, Lifetime: MethodLifetimeUnary, DaemonTimeout: 5 * time.Second},
	{Method: MethodRiskPolicySnapshot, Lifetime: MethodLifetimeUnary, DaemonTimeout: 15 * time.Second},
	{Method: MethodRiskPolicyCapitalEvent, Lifetime: MethodLifetimeUnary, DaemonTimeout: 15 * time.Second},
	{Method: MethodRiskPolicyOverride, Lifetime: MethodLifetimeUnary, DaemonTimeout: 15 * time.Second},
	{Method: MethodRiskPolicyResetDrawdown, Lifetime: MethodLifetimeUnary, DaemonTimeout: 15 * time.Second},
	{Method: MethodRiskPolicyCorrectPeak, Lifetime: MethodLifetimeUnary, DaemonTimeout: 15 * time.Second},
	{Method: MethodReconSnapshot, Lifetime: MethodLifetimeUnary, DaemonTimeout: 15 * time.Second},
	{Method: MethodReconStatus, Lifetime: MethodLifetimeUnary, DaemonTimeout: 5 * time.Second},
	{Method: MethodReconCheck, Lifetime: MethodLifetimeUnary, DaemonTimeout: 5 * time.Second},
	{Method: MethodReconBacktest, Lifetime: MethodLifetimeUnary, DaemonTimeout: 15 * time.Second},
	{Method: MethodReconDismiss, Lifetime: MethodLifetimeUnary, DaemonTimeout: 15 * time.Second},
	{Method: MethodTradeProposalsSnapshot, Lifetime: MethodLifetimeUnary, DaemonTimeout: 5 * time.Second},
	{Method: MethodTradeProposalsRefresh, Lifetime: MethodLifetimeUnary, DaemonTimeout: 55 * time.Second},
	{Method: MethodTradeProposalsPreview, Lifetime: MethodLifetimeUnary, DaemonTimeout: 55 * time.Second},
	{Method: MethodTradeProposalsPrepare, Lifetime: MethodLifetimeUnary, DaemonTimeout: 55 * time.Second},
	{Method: MethodTradeProposalsPreparedStatus, Lifetime: MethodLifetimeUnary, DaemonTimeout: 5 * time.Second},
	{Method: MethodTradeProposalsSubmit, Lifetime: MethodLifetimeUnary, DaemonTimeout: 55 * time.Second},
	// A bundle prepares or sends up to five conversions in one call, each
	// bounded like a single prepare or submit.
	{Method: MethodTradeProposalsPrepareBundle, Lifetime: MethodLifetimeUnary, DaemonTimeout: 150 * time.Second},
	{Method: MethodTradeProposalsSubmitBundle, Lifetime: MethodLifetimeUnary, DaemonTimeout: 150 * time.Second},
	// A bundle's status reads each conversion's receipt from the order
	// journal, one read per conversion.
	{Method: MethodTradeProposalsPreparedBundleStatus, Lifetime: MethodLifetimeUnary, DaemonTimeout: 15 * time.Second},
	{Method: MethodTradeProposalsIgnore, Lifetime: MethodLifetimeUnary, DaemonTimeout: 5 * time.Second},
	{Method: MethodTradeProposalsVeto, Lifetime: MethodLifetimeUnary, DaemonTimeout: 5 * time.Second},
	{Method: MethodTradeProposalsVetoWindow, Lifetime: MethodLifetimeUnary, DaemonTimeout: 5 * time.Second},
	// queue_prepare refreshes the proposals like prepare; queue_arm reads the
	// broker's open-order inventory once for the settling baseline.
	{Method: MethodTradeProposalsQueuePrepare, Lifetime: MethodLifetimeUnary, DaemonTimeout: 55 * time.Second},
	{Method: MethodTradeProposalsQueueArm, Lifetime: MethodLifetimeUnary, DaemonTimeout: 20 * time.Second},
	{Method: MethodTradeProposalsQueueCancel, Lifetime: MethodLifetimeUnary, DaemonTimeout: 5 * time.Second},
	{Method: MethodTradeProposalsQueueList, Lifetime: MethodLifetimeUnary, DaemonTimeout: 5 * time.Second},
	{Method: MethodTradeProposalsQueueStatus, Lifetime: MethodLifetimeUnary, DaemonTimeout: 5 * time.Second},
	// request_stop resolves positions and runs a full proposal refresh, so it
	// carries the refresh budget, not the snapshot budget.
	{Method: MethodTradeProposalsRequestStop, Lifetime: MethodLifetimeUnary, DaemonTimeout: 55 * time.Second},
	{Method: MethodTradeProposalsReducePreview, Lifetime: MethodLifetimeUnary, DaemonTimeout: 55 * time.Second},
	{Method: MethodTradeProposalsReduceSubmit, Lifetime: MethodLifetimeUnary, DaemonTimeout: 55 * time.Second},
	{Method: MethodTradeProposalsReducePortfolioPreview, Lifetime: MethodLifetimeUnary, DaemonTimeout: 120 * time.Second},
	{Method: MethodTradeProposalsReducePortfolioSubmit, Lifetime: MethodLifetimeUnary, DaemonTimeout: 120 * time.Second},
	{Method: MethodOpportunitiesStatus, Lifetime: MethodLifetimeUnary, DaemonTimeout: 5 * time.Second},
	{Method: MethodOpportunitiesSnapshot, Lifetime: MethodLifetimeUnary, DaemonTimeout: 5 * time.Second},
	{Method: MethodOpportunitiesRefresh, Lifetime: MethodLifetimeUnary, DaemonTimeout: 55 * time.Second},
	{Method: MethodOpportunitiesPreviewExercise, Lifetime: MethodLifetimeUnary, DaemonTimeout: 55 * time.Second},
	{Method: MethodOpportunitiesExercises, Lifetime: MethodLifetimeUnary, DaemonTimeout: 5 * time.Second},
	{Method: MethodOpportunitiesReconcileExercise, Lifetime: MethodLifetimeUnary, DaemonTimeout: 55 * time.Second},
	{Method: MethodOpportunitiesSubmitExercise, Lifetime: MethodLifetimeUnary, DaemonTimeout: 55 * time.Second},
	{Method: MethodOpportunitiesIgnore, Lifetime: MethodLifetimeUnary, DaemonTimeout: 5 * time.Second},
}

var methodTimingByName = func() map[string]MethodTiming {
	out := make(map[string]MethodTiming, len(methodTimings))
	for _, timing := range methodTimings {
		out[timing.Method] = timing
	}
	return out
}()

// LookupMethodTiming returns the shared lifetime and daemon deadline for a
// stable method name.
func LookupMethodTiming(method string) (MethodTiming, bool) {
	timing, ok := methodTimingByName[method]
	return timing, ok
}

// MethodTimings returns a copy of the complete method timing catalog.
func MethodTimings() []MethodTiming {
	out := make([]MethodTiming, len(methodTimings))
	copy(out, methodTimings)
	return out
}
