// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"time"

	"github.com/osauer/canary/v4/internal/broker"
	"github.com/osauer/canary/v4/internal/daemon/alertshadow"
	"github.com/osauer/canary/v4/internal/daemon/stateio"
	"github.com/osauer/canary/v4/internal/marketcal"
	"github.com/osauer/canary/v4/internal/rpc"
	ibkrlib "github.com/osauer/canary/v4/pkg/ibkr"
)

// serverTestSeams quarantines every test-only hook and deterministic injection
// seam on Server. Production leaves every field zero/nil.
type serverTestSeams struct {
	stockAddEvidenceForTest func(context.Context, rpc.AddParams) (stockAddEvidence, error)
	// setupSourceForTest replaces the gateway connector behind setup
	// evaluations; nil reads the live connector.
	setupSourceForTest setupBarSource
	// backendLink overrides the connector's TWS-to-IBKR link report for tests;
	// nil reads the current connector.
	backendLink func() ibkrlib.BackendLinkReport
	// historicalFarmOutage overrides the connector's announced bar-farm
	// outage for tests; nil reads the current connector.
	historicalFarmOutage func() bool
	// initialAcceptLoopStartedForTest observes the exact startup boundary after
	// the RPC accept loop is exposed and before the initial connector goroutine
	// is launched. It lets the startup-order regression test assert that the
	// in-flight gate was already claimed at that boundary.
	initialAcceptLoopStartedForTest func()
	// brokerOrderReportsForTest replaces the bound connector's order-ID
	// reports (validateReportedOwnOrder) in tests whose broker is faked
	// below the connector.
	brokerOrderReportsForTest *brokerOrderReports
	// orderLifecycleRegisterAfterCapture is a deterministic test seam for a
	// registration delayed across same-pointer Connector republication.
	orderLifecycleRegisterAfterCapture func()
	// orderLifecycleSessionCurrentForTest lets daemon tests isolate publication
	// identity from pkg/ibkr's intentionally opaque socket receipt.
	orderLifecycleSessionCurrentForTest func(*ibkrlib.Connector, ibkrlib.ConnectorSessionBinding) bool
	// marketHistorySessionCurrentForTest lets daemon tests end or continue
	// the broker session a remembered definition verdict is bound to.
	marketHistorySessionCurrentForTest func(broker.SessionBinding) bool
	// snapshotPoisonedFn replaces Connector.OpenOrderSnapshotPoisoned in
	// tests; openOrderSnapshotProtocolTimeout shortens a real poisoning's
	// 15 s protocol deadline for the connectors this daemon builds.
	snapshotPoisonedFn func(*ibkrlib.Connector) (time.Time, error, bool)
	// saleWaitsFn replaces saleWaitsOnOpenOrders in tests.
	saleWaitsFn func(time.Time) bool
	// portfolioHoldFn replaces Connector.PortfolioHold in tests.
	portfolioHoldFn func(*ibkrlib.Connector) (ibkrlib.PortfolioHold, bool)
	// backendLinkFn replaces Connector.BackendLink in tests of the same.
	backendLinkFn func(*ibkrlib.Connector) ibkrlib.BackendLinkReport
	// orderSnapshotFn is the open-order snapshot seam for the reconcile
	// sweep; nil resolves to the live connector's SnapshotOpenOrders.
	orderSnapshotFn       func(context.Context) (ibkrlib.OpenOrderSnapshot, error)
	cashPolicyBookForTest func() cashPolicyBook
	// cashPolicyWriteFault, in tests, fails the protection file's write of a
	// two-file save after the constitution was written.
	cashPolicyWriteFault func(path string) error

	// openOrderInventoryForTest replaces brokerOpenOrderInventory whole in
	// hermetic tests that have no Connector; production leaves it nil.
	openOrderInventoryForTest func(ctx context.Context, fresh bool) (ibkrlib.OpenOrderSnapshot, stateio.BrokerScope, error)
	// protectiveStopGuardPositionsForTest replaces the guard's portfolio
	// projection read in hermetic tests; production leaves it nil.
	protectiveStopGuardPositionsForTest func(ctx context.Context, scope stateio.BrokerScope) ([]*ibkrlib.RawPosition, bool)
	// regimeSourcesForTest replaces the regime's public sources (FRED, the
	// Federal Reserve, Treasury, Cboe); nil reads the public sites.
	regimeSourcesForTest *regimeSources
	// protectiveOCAConfirmWaitForTest shortens how long a sale waits for the
	// broker to confirm the change to Canary's own stop; zero keeps
	// protectiveOCAConfirmWait.
	protectiveOCAConfirmWaitForTest time.Duration
	// Test-only final-boundary seams. Production leaves these nil. They run
	// after evidence assembly and immediately before the stable commit/CAS.
	orderReconcileBeforeCommit     func()
	orderReconcileBeforeLatchClear func()
	protectionBeforeCommit         func()
	orderIntegrityBeforeCommit     func()
	stableBrokerEvidenceForTest    func(daemonBrokerEvidenceBinding, func() error) (bool, error)
	// liveMarkFillsForTest replaces the journals' own fills a live entry's
	// kill mark is written with (strategy_kill_live.go). Tests only.
	liveMarkFillsForTest func() strategyFills
	// coreListingsForTest replaces the broker's listing lookup behind
	// core.resolve and the core's contract pin.
	coreListingsForTest func(context.Context, ibkrlib.ListingRequest) ([]ibkrlib.Listing, *ibkrlib.BondLookupTrace, error)
	// mandateHistoryFetchForTest replaces the broker history read and
	// mandatePositionsForTest the positions read behind the mandate.
	mandateHistoryFetchForTest func(context.Context, rpc.MarketHistoryParams, int, time.Time) (*rpc.MarketHistoryResult, error)
	// mandateBreachForTest replaces the proposals snapshot as the source of
	// the mandate reduction's state and open episode (mandate_episode.go).
	mandateBreachForTest    func() (state, episode string)
	mandatePositionsForTest func(context.Context) (*rpc.PositionsResult, error)
	// marketHistoryFetchForTest replaces the broker read behind the shared
	// bounded history request (market_cache.go). Tests only.
	marketHistoryFetchForTest func(context.Context, rpc.MarketHistoryParams, int, time.Time) (*rpc.MarketHistoryResult, error)
	// marketReadLookForTest replaces every quote look of market.read: an
	// index or share line, or a futures root, for which it also names the
	// dated contract.
	marketReadLookForTest func(context.Context, rpc.ContractParams) (broker.BriefQuote, string, error)
	// marketReadPositionsForTest replaces the positions read behind
	// market.read's held block. Tests only.
	marketReadPositionsForTest func(context.Context) (*rpc.PositionsResult, error)
	// replayHistoryFetchForTest replaces the broker history read behind the
	// Edge replay (replay_history.go) and stands in for an online gateway.
	replayHistoryFetchForTest func(context.Context, rpc.MarketHistoryParams) (*rpc.MarketHistoryResult, error)
	// Test-only deterministic seams. Production leaves all nil.
	nudgeScanCheckpoint   func(string)
	shadowBookkeepingHook func()
	// Test-only seams for the broker fetch and retained-statement projection.
	// Production leaves both nil and uses the concrete implementations.
	flexFetchOnceFn          func(context.Context, time.Time) (flexFetchOutcome, error)
	flexProjectionFn         func(context.Context) error
	flexRawDateRangeLockedFn func(context.Context, time.Time, time.Time, int, string, string) ([]byte, error)
	flexRetainRawFn          func([]byte) (flexFetchOutcome, error)
	edgeFetchBarsFn          func(context.Context, ibkrlib.Contract, int) ([]ibkrlib.HistoricalBar, error)
	edgeFetchMarketBarsFn    func(context.Context, string, int) ([]ibkrlib.HistoricalBar, error)
	edgeFlexFetchRangeFn     func(context.Context, time.Time, time.Time) (flexFetchOutcome, error)
	edgeScheduleRebuildFn    func(time.Duration)
	// previewSessionAt replaces the official calendar behind the preview
	// session gate and proposal readiness; nil reads marketcal.
	previewSessionAt func(marketcal.Market, time.Time) (marketcal.Session, error)
	// orderStockPhaseAt replaces the US stock trade-day phase behind the
	// outside-hours order rule (outsideHoursRefusal); tests only.
	orderStockPhaseAt func(time.Time) (marketcal.Phase, bool)
	// orderPreview* hooks let tests exercise the full preview gate/token path
	// without a live gateway. Nil hooks use the production connector-backed
	// implementations.
	orderPreviewQuote func(context.Context, rpc.ContractParams, time.Duration) (rpc.OrderQuoteSnapshot, error)
	// orderPreviewSidesQuoteForTest replaces the bid/ask quote a draft priced
	// from both sides reads (fetchPreviewSidesQuote); nil uses orderPreviewQuote.
	orderPreviewSidesQuoteForTest func(context.Context, rpc.ContractParams, time.Duration) (rpc.OrderQuoteSnapshot, error)
	// orderPreviewExactQuoteForTest replaces the exact-session read under a
	// broker authority, with whether it waits for both sides.
	orderPreviewExactQuoteForTest func(context.Context, rpc.ContractParams, time.Duration, bool) (rpc.OrderQuoteSnapshot, error)
	orderPreviewPositionImpact    func(context.Context, rpc.ContractParams, string, int) (rpc.OrderPositionImpact, error)
	orderRiskAuthorityForTest     func(context.Context, rpc.TradingStatus, rpc.ContractParams, string, int) (orderPositionAuthority, error)
	orderFXRateForTest            func(context.Context, string, string, time.Duration) (float64, time.Time, error)
	reconFXQuoteForTest           reconFXFetch
	orderContractResolverForTest  func(context.Context, rpc.ContractParams, time.Duration) (rpc.ContractParams, error)
	// addSearchForTest answers the broker's listing search.
	addSearchForTest        func(context.Context, string) ([]broker.Listing, error)
	orderBondDetailsForTest func(context.Context, int, string) ([]ibkrlib.BondContractDetails, error)
	// orderBondLookupForTest replaces the preview's bond lookup by identifier.
	orderBondLookupForTest func(context.Context, ibkrlib.BondContractRequest) ([]ibkrlib.BondContractDetails, error)
	// orderDeltaPositionsForTest replaces the positions read the
	// delta-reducing exit exemption measures its underlying from.
	orderDeltaPositionsForTest func(context.Context) (*rpc.PositionsResult, error)
	// Synthetic exact-position receipts and lifecycle frontiers for fill-lag tests.
	reduceFillSnapshotForTest   func(context.Context, time.Duration) ([]*ibkrlib.RawPosition, error)
	reduceFillGenerationForTest func() uint64

	// reducePositionsForTest replaces the positions read behind a reduce
	// preview, sweep and tokened submit (reducePositions).
	reducePositionsForTest func(context.Context) (*rpc.PositionsResult, error)
	// heldOptionRowsForTest replaces the option rows an exit plan reads its
	// line from (heldOptionRows).
	heldOptionRowsForTest func(symbol string) ([]rpc.PositionView, error)
	// optionUnderlyingCloseForTest replaces the quote read behind an
	// option-only underlying's close (prewarmOptionUnderlyingCloses).
	optionUnderlyingCloseForTest func(context.Context, rpc.ContractParams) (float64, bool)
	// reduceHedgeFutureForTest replaces the hedge plan's read of the front
	// Micro S&P future and its quote (reduceHedgeFuture).
	reduceHedgeFutureForTest func(context.Context) (rpc.ContractParams, *rpc.Quote, error)
	// reduceLegQuoteForTest replaces the exact-contract quote a reduce plan
	// reads for a leg whose position row has no two-sided quote
	// (reduceLegQuote).
	reduceLegQuoteForTest    func(context.Context, rpc.ContractParams) (*rpc.Quote, error)
	orderPreviewWhatIf       func(context.Context, rpc.OrderDraft) (rpc.OrderWhatIfResult, error)
	orderWritesEnabled       func() bool
	gatewayReadyForTrading   func() bool
	gatewayAccountForTrading func() string
	orderReserveBrokerID     func(context.Context) (int, error)
	orderPlaceBroker         func(context.Context, *ibkrlib.Contract, *ibkrlib.RawOrder) error
	// orderStageBroker replaces the stage-only sender in tests.
	orderStageBroker     func(context.Context, *ibkrlib.Contract, *ibkrlib.RawOrder) error
	orderCancelBroker    func(context.Context, int) error
	optionExerciseBroker func(context.Context, ibkrlib.OptionExerciseRequest) error
	// twsOrderControlRun replaces the client-0 control connection in tests;
	// nil runs ibkrlib.RunTWSOrderControl against the configured endpoint.
	twsOrderControlRun func(context.Context, ibkrlib.TWSOrderControlConfig, string, ibkrlib.TWSOrderControlTarget, ibkrlib.TWSOrderControlReplacement) (ibkrlib.TWSOrderControlReceipt, error)
	// orderWriteBindingForTest and orderWriteBeforeBrokerSend are deterministic
	// transaction-boundary seams for trading-tag tests. Production leaves both
	// nil; broker writes then require a real ready Connector session.
	orderWriteBindingForTest        func(rpc.TradingStatus) (*ibkrlib.Connector, uint64, ibkrlib.ConnectorSessionBinding, stateio.BrokerScope)
	orderWriteBeforeBrokerSend      func()
	orderWriteOriginBlockersForTest func(rpc.TradingStatus, string) []rpc.TradingBlocker
	// stressEvaluationSourceReaderForTest exercises the real evaluator against
	// typed source receipts without constructing a broker wire session.
	stressEvaluationSourceReaderForTest stressEvaluationSourceReader
	dataHealthObserveTest               func(context.Context, alertshadow.DataHealthInput) error
	// revisionBookCheckForTest observes each book comparison of the revision
	// stream.
	revisionBookCheckForTest func()
}
