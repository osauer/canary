// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	brokerIBKR "github.com/osauer/canary/v5/internal/broker/ibkr"
	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/alertshadow"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/fxrates"
	"github.com/osauer/canary/v5/internal/daemon/gammazero"
	"github.com/osauer/canary/v5/internal/daemon/holdings"
	"github.com/osauer/canary/v5/internal/daemon/proposallog"
	"github.com/osauer/canary/v5/internal/daemon/quotes"
	"github.com/osauer/canary/v5/internal/dial"
	"github.com/osauer/canary/v5/internal/discover"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/productidentity"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// maxFrameBytes caps each newline-delimited JSON-RPC request the daemon will
// read from a single Unix-socket peer. Bound is generous (1 MiB) — every
// real CLI/MCP request is well under 10 KiB; the cap exists to prevent a
// hostile or buggy client from OOM'ing the daemon by sending a long
// newline-free byte stream that bufio.ReadBytes would otherwise grow into.
const maxFrameBytes = 1 << 20

// errFrameTooLarge is the sentinel returned by readBoundedLine when a peer
// sends more than maxFrameBytes without a terminating newline. The serve
// loop converts it to a CodeBadRequest response and closes the connection
// (we may be mid-frame and can't resync safely).
var errFrameTooLarge = fmt.Errorf("request frame exceeds %d bytes", maxFrameBytes)

// handshakeWatchdogDelay bounds how long the daemon waits for the IBKR
// handshake to complete before publishing a degraded-state hint to
// lastConnectError. pkg/ibkr's per-attempt budget is 10s; 12s is just past
// that so a healthy attempt always lands first, and a wedged gateway
// surfaces a verdict to `canary status` well inside its 25s budget.
const handshakeWatchdogDelay = 12 * time.Second

// perCandidateConnectBudget is the hard cap on one candidate's connect+
// handshake before the failover loop moves on. pkg/ibkr's plain-handshake
// path is bounded internally (~20s for 2 attempts), but its TLS-fallback
// retry uses tls.Conn.HandshakeContext — which only ends when ctx is
// cancelled. Against a host that accepts TCP but never replies to
// ClientHello (e.g. an IB Gateway that's stuck mid-startup, or any
// non-TLS listener), the retry hangs indefinitely and failover never
// advances. This deadline guarantees the loop reaches the alternate
// within a bounded time even in the worst case. 25s matches the
// `canary status` budget so a fresh status invocation triggers one full
// candidate attempt; the next status invocation sees the failover result.
//
// `var` (not const) so tests can drop it to milliseconds to exercise
// the deadline branch without sleeping for real.
var perCandidateConnectBudget = 25 * time.Second

// Server is the daemon process state.
type Server struct {
	// routes is the unary method table, built on first dispatch (routes.go).
	routesOnce sync.Once
	routes     map[string]route
	cfg        *config.Resolved
	socketPath string
	startedAt  time.Time
	version    string
	now        func() time.Time
	listener   net.Listener
	mu         sync.Mutex
	endpoint   discover.Endpoint // post-discovery, fully concrete; mutated on reconnect (issue: AUTO rediscover)
	connector  *ibkrlib.Connector
	streams    map[string]context.CancelFunc
	// serverCtx is captured at Start time so handlers can launch
	// reconnect goroutines whose lifetime tracks the daemon, not the
	// short-lived request ctx that triggered the rediscover.
	serverCtx    context.Context
	serverCancel context.CancelFunc
	// bgWG tracks every daemon-lifetime background worker launched from Start
	// (and its helpers) so stopServerContextAndWait drains them before
	// closeCoreStore closes SQLite.
	bgWG sync.WaitGroup
	// background owns the jobs that requests and loops start and leave behind.
	background backgroundWork
	// requests are the requests being answered, which a stop waits for.
	requests    runningRequests
	idleTimer   *time.Timer
	idleStop    chan struct{}
	activeConns int
	coreStore   *corestore.Store
	// shutdownStarted is Options.ShutdownStarted.
	shutdownStarted func()
	// connectorEpoch changes whenever the daemon publishes or removes the
	// primary connector. Rulebook cache/journal bindings use it to invalidate
	// evidence across reconnects even when account/mode text is unchanged.
	connectorEpoch uint64
	// brokerAdapter is the read seam over connector (internal/broker), one
	// per connector, built on first use by brokerReads and replaced when the
	// connector is; brokerGeneration counts the adapters built, so a binding
	// of an earlier adapter is never current on a later one.
	brokerAdapter    *brokerIBKR.Adapter
	brokerGeneration uint64
	lock             *dial.InstanceLock
	logger           *Logger
	// testSeams quarantines all daemon test-only hooks and injection seams.
	// Production always leaves every field zero/nil.
	testSeams serverTestSeams
	// gamma serves the dealer zero-gamma result and runs its compute; the
	// daemon builds it in installGamma and starts it after the first handshake.
	gamma *gammazero.Service
	// Domain runtime sub-structs (defined in server_state.go).
	breadthLane breadthRuntime
	alerts      alertRuntime
	edge        edgeRuntime
	flex        flexRuntime
	regime      regimeRuntime
	rules       rulesRuntime

	gateway       gatewayRuntime
	opendBroker   opendRuntime
	brokerWrites  brokerWriteRuntime
	orders        orderRuntime
	marketCaches  marketCacheRuntime
	accounts      accountRuntime
	policies      policyRuntime
	engines       engineRuntime
	setups        setupRuntime
	earningsState earningsRuntime
	storage       storageRuntime
	display       displayRuntime
	revisions     revisionRuntime
	sim           simulatorRuntime
}

// Options configures a Server.
type Options struct {
	Config     *config.Resolved
	SocketPath string
	Version    string
	Logger     *Logger
	// StateDatabasePath overrides daemon.db for isolated tests and offline
	// verification. Production leaves it empty and uses the XDG state root.
	StateDatabasePath string
	// DisableMacroSources keeps offline embeddings and hermetic CLI test binaries
	// from starting public network readers, while retained records remain readable.
	DisableMacroSources bool
	// ConfigIssues names the parts of config.toml the daemon could not read;
	// each runs on Canary's default and is reported, never fatal.
	ConfigIssues []config.Issue
	// policyfiles.EnsureFiles writes missing policy files from Canary's templates
	// and migrates existing ones in place once the instance lock is held.
	// Only the real daemon entry point sets it, so a test server never
	// touches a home directory.
	EnsurePolicyFiles bool
	// ShutdownStarted is called once the serving loop has ended, before any
	// teardown step runs. The daemon entry point bounds the teardown from
	// there: once a teardown step waited without end on a lock the
	// connection held, the process kept its pid and instance lock with no
	// socket, and canary restart could not take over.
	ShutdownStarted func()
	// Simulator runs the daemon against the TWS simulator (pkg/ibkr/twssim)
	// for cmd/canary-sim and hermetic end-to-end tests; the installed binary
	// never sets it. Start refuses it unless the config pins a loopback,
	// non-IBKR port, a DU account and paper mode; simulation.go says what it
	// changes.
	Simulator bool
}

// envSimPreset names the simulator preset cmd/canary-sim runs. The daemon
// reads it only under Options.Simulator, where "showcase" enables non-flat
// synthetic regime curves for the demo. It is an environment value and not an
// Options field because canary-sim must also compile against the previous
// release's daemon: the store-compatibility gate lays this tree's canary-sim
// over that release, and a field it lacks stops the build.
const envSimPreset = "CANARY_SIM_PRESET"

// New constructs a Server with the supplied options.
func New(opts Options) *Server {
	if opts.Logger == nil {
		opts.Logger = NewLogger(os.Stderr, opts.Config.Daemon.LogLevel)
	}
	s := &Server{
		shutdownStarted: opts.ShutdownStarted,
		cfg:             disableIBKRHosts(opts.Config),
		socketPath:      opts.SocketPath,
		version:         opts.Version,
		now:             time.Now,
		streams:         map[string]context.CancelFunc{},
		idleStop:        make(chan struct{}),
		logger:          opts.Logger,
		policies: policyRuntime{
			configIssues:      append([]config.Issue(nil), opts.ConfigIssues...),
			configIssuesAt:    time.Now().UTC(),
			ensurePolicyFiles: opts.EnsurePolicyFiles,
		},
		storage: storageRuntime{
			disableMacroSources: opts.DisableMacroSources || opts.Simulator,
		},
		sim: simulatorRuntime{
			simulator:         opts.Simulator,
			simulatorShowcase: opts.Simulator && strings.TrimSpace(os.Getenv(envSimPreset)) == "showcase",
		},
		opendBroker: opendRuntime{
			opend: newOpenDBroker(opts.Config, opts.Version),
		},
		marketCaches: marketCacheRuntime{
			expiryIVs:       quotes.NewExpiryIVCache(),
			quoteLiquidity:  quotes.NewLiquidityCache(),
			quoteHistory:    quotes.NewHistoryCache(),
			prevCloses:      quotes.NewPrevCloseCache(),
			classifications: holdings.NewClassificationCache[ibkrlib.ConnectorSessionBinding](),
			greeks:          quotes.NewGreeksCache(),
			fxRates:         fxrates.New(time.Now),
		},
	}
	if opts.StateDatabasePath != "" {
		s.storage.coreStorePath = opts.StateDatabasePath
	} else {
		s.storage.coreStorePath, s.storage.coreStorePathErr = dial.DefaultAuthorityPath()
		s.storage.productionStateDatabase = true
	}
	if s.storage.coreStorePathErr == nil {
		s.orders.decisions = newDecisionLog(s.storage.coreStorePath)
	}
	if s.opendBroker.opend != nil {
		s.opendBroker.opend.SetLineBudget(s.opendBroker.opendBudget.allowed)
	}
	s.gateway.attempterFactory = s.buildAttempter
	s.installSubs()
	s.installChains()
	s.installBreadthEngine()
	s.installMembersRefresher()
	s.installContractStore()
	s.installStreakStore()
	s.installStressDecisionJournal()
	s.installOrderJournalStore()
	s.installProposalOutcomeStore()
	s.installPlatformSettingsStore()
	s.installProtectionPolicyManager()
	s.installRulebookPolicyManager()
	s.installRiskPolicyManager()
	s.installRiskCapitalStore()
	s.installNudgeStateStore()
	s.installProposalEngine()
	s.installOpportunityPolicyManager()
	s.installOpportunityEngine()
	s.installMarketEventCache()
	s.installRegimeSeriesCache()
	s.installRegimeHistoryCache()
	s.installGamma()
	s.installFXRateCache()
	s.installEarningsCache()
	s.installEarningsTerminalStore()
	return s
}

// Start runs discovery against the configured (possibly partial) gateway,
// opens the IB Gateway connection in the background, listens on the Unix
// socket, and blocks until ctx is cancelled or Stop is called. Returns
// the first fatal error encountered. Returns dial.ErrAlreadyRunning (without
// touching the gateway) if another Canary daemon holds the instance lock.
func (s *Server) Start(ctx context.Context) error {
	if s.sim.simulator {
		if err := checkSimulatorConfig(s.cfg); err != nil {
			return err
		}
		if s.testSeams.regimeSourcesForTest == nil {
			if s.sim.simulatorShowcase {
				s.testSeams.regimeSourcesForTest = new(simulatedShowcaseRegimeSources())
			} else {
				s.testSeams.regimeSourcesForTest = new(simulatedRegimeSources())
			}
		}
	}
	// Resolve [gateway] maintenance_windows before anything else starts: a
	// schedule typo is reported as a config issue, never silently ignored,
	// and the documented IBKR schedule classifies backend-link losses.
	if err := s.resolveMaintenanceWindows(); err != nil {
		return err
	}
	s.configureGatewayRestart()
	releaseStartup, err := dial.LockDaemonStartup(ctx, s.socketPath)
	if err != nil {
		return err
	}
	lock, err := dial.AcquireInstanceLock(s.socketPath)
	releaseStartup()
	if err != nil {
		return err
	}
	s.lock = lock
	if err := dial.CheckAutostart(s.socketPath); err != nil {
		lock.Release()
		s.lock = nil
		return err
	}
	// Authority verification (quick_check, foreign keys, a re-hash of every
	// stored payload) runs before the socket exists and scales with desk
	// history, so on a large authority it is effectively the whole pre-socket
	// window. Unlogged it is a silent gap in which a reader — human or the
	// waiting CLI — cannot tell a working daemon from a wedged one.
	authorityStartedAt := time.Now()
	if info, err := os.Stat(s.storage.coreStorePath); err == nil {
		s.logger.Infof("daemon authority: verifying %d MiB before opening the socket", info.Size()>>20)
	}
	if err := s.openCoreStore(ctx); err != nil {
		s.lock.Release()
		s.lock = nil
		return fmt.Errorf("%w; the daemon stays stopped so order safety state cannot roll back; recovery steps: %s", err, storageRecoveryDoc)
	}
	s.logger.Infof("daemon authority: verified in %s", time.Since(authorityStartedAt).Round(time.Millisecond))
	// One daemon per socket holds the lock, so exactly one writer materializes
	// and migrates the policy files. It runs only once the SQLite authority is
	// bound: the managers' rereads journal status transitions, and a journal
	// write before binding would land in the sealed pre-SQLite files.
	s.ensurePolicyFilesOnStart()
	// One idempotent teardown sequence serves every Start() exit path (idle
	// shutdown, context cancellation, startup error after lock+store bind, or
	// panic) and matches Stop() identically: close listener & streams, drain
	// all serverCtx workers, flush contract cache, tear down connectors, drain
	// setup coverage, close SQLite, and release the instance lock.
	defer s.Stop()

	// Discovery is fast: no probe at all when port+tls are pinned, and
	// 200ms-per-port TCP probes when not. We do this synchronously before
	// the socket comes up so handleStatusHealth can report the endpoint
	// the daemon will be talking to. Failure here only happens when the
	// user left port unpinned AND no IBKR ports respond — we still bring
	// the socket up so `canary status` can render the verdict.
	// Derive a cancellable child of the caller's ctx for background
	// goroutines (reconnect, watchdog). The deferred Stop below ensures
	// any reconnect goroutine launched late by a handler unwinds promptly
	// once Start returns — including the idle-shutdown path where the
	// caller ctx itself isn't cancelled.
	serverCtx, serverCancel := context.WithCancel(ctx)

	s.mu.Lock()
	s.serverCtx = serverCtx
	s.serverCancel = serverCancel
	// Claim the initial connect attempt together with the context, because the
	// context is what lets triggerReconnect run. Claimed any later, a read
	// arriving while Start still attaches its authorities starts reconnectFlow
	// against half-built state, and the initial attempt then opens a second
	// session under the same client ID.
	s.gateway.connectInFlight = s.opendBroker.opend == nil
	s.mu.Unlock()
	s.startGatewaySchedule(serverCtx)
	if err := s.attachRegimeSnapshotAuthority(ctx, serverCtx); err != nil {
		return fmt.Errorf("attach regime snapshot authority: %w", err)
	}
	if err := s.attachAlertShadowAuthority(ctx); err != nil {
		return fmt.Errorf("attach alert registry authority: %w", err)
	}

	var (
		ep   discover.Endpoint
		derr error
	)
	if s.opendBroker.opend != nil {
		// No IBKR discovery or connect: the client dials OpenD and no other port.
		ep = opendEndpoint(s.cfg)
	} else {
		ep, derr = discover.Resolve(serverCtx, partialFromConfig(s.cfg.Gateway))
	}
	s.mu.Lock()
	s.endpoint = ep
	if derr != nil {
		s.gateway.lastConnectError = derr.Error()
		// No initial attempt follows a failed discovery, so its claim ends
		// here: the next read may rediscover, and the failure is logged below
		// as an outage rather than as a dial still pending.
		s.gateway.connectInFlight = false
	}
	s.mu.Unlock()
	if derr != nil {
		s.logGatewayUnavailable(derr.Error())
	} else {
		s.logger.Infof("Endpoint resolved: %s:%d (port=%s, tls=%v %s, alternates=%v, rejecting=%v)",
			ep.Host, ep.Port, ep.PortOrigin, ep.TLS, ep.TLSOrigin, ep.Alternates, rejectingPorts(ep))
	}

	// With AUTO discovery, a startup with no IBKR running ends up with
	// derr != nil; we skip the connect attempt entirely. Triggering
	// reconnect later (via triggerReconnect) will run a fresh discovery
	// once the user starts IBKR. When discovery succeeded, the failover
	// loop below builds and publishes the connector itself — each
	// candidate endpoint gets its own attempter, and s.connector is set
	// to whichever one lands Connected first.
	if err := s.openSocket(); err != nil {
		return err
	}

	s.startedAt = time.Now()
	// A lifecycle marker (internal/loglevel): it reaches the log at any level,
	// so a log check can tell which build wrote the lines that follow.
	s.logger.Infof("canary daemon serving %s (build %s) on %s (gateway=%s:%d, clientID=%d)",
		s.version, productidentity.BuildRevision(), s.socketPath, ep.Host, ep.Port, ep.ClientID)
	s.evaluateRiskPolicyV3Reconciliation()
	s.prunePolicyBackupsAfterStart()
	s.pruneStoreEvidenceAfterStart()
	// The connect goroutine below is skipped when discovery already failed:
	// there's nothing to connect to. The socket is still up so `canary status`
	// renders the discovery error, and the next request will trigger a
	// rediscover. Otherwise the claim taken with serverCtx still stands, so
	// neither the read loops started here nor a queued status request can
	// launch reconnectFlow alongside the initial handshake.
	// The work log is set before any loop that composes a status reads it.
	s.startWorkReadings(serverCtx)
	s.startMacroSources(serverCtx)
	s.startCashSweepBillUniverse(serverCtx)
	s.startRegimeRefreshLoop(serverCtx)
	s.startRulebookCanonicalRefreshLoop(serverCtx)
	s.startBrokerPermissionChecks(serverCtx)
	s.startAlertShadowObservationLoops(serverCtx)
	s.startMarketHistoryRefresh(serverCtx)
	s.startMandateHistoryRefresh(serverCtx)
	s.startLendingMarketRefresh(serverCtx)
	s.startShortInterestRefresh(serverCtx)
	s.startMarketTapeCollection(serverCtx)
	s.startChainRecorder(serverCtx)
	s.startDataHealthChecks(serverCtx)
	s.startOutsideOpenerWatch(serverCtx)
	s.startDataRetentionLoop(serverCtx)
	s.bgWG.Go(func() { s.runCoreStoreRecoveryLoop(serverCtx) })
	s.bgWG.Go(func() { s.runAccountPnLAuthorityLoop(serverCtx) })
	s.bgWG.Go(func() { s.runAccountIntradayLoop(serverCtx) })
	s.bgWG.Go(func() { s.runAnswerPathSupervisor(serverCtx) })
	go s.acceptLoop(ctx, s.listener)
	if s.testSeams.initialAcceptLoopStartedForTest != nil {
		s.testSeams.initialAcceptLoopStartedForTest()
	}
	if s.opendBroker.opend != nil {
		s.bgWG.Go(func() { s.runOpenDSession(serverCtx) })
	} else if derr == nil {
		s.bgWG.Go(func() { s.runConnectAttempt(serverCtx, ep) })
	}
	if s.policies.protectionPolicies != nil {
		s.bgWG.Go(func() { s.policies.protectionPolicies.Run(serverCtx, s.logger.Infof) })
	}
	if s.policies.rulebookPolicies != nil {
		s.bgWG.Go(func() { s.policies.rulebookPolicies.Run(serverCtx, s.logger.Infof) })
	}
	if s.policies.opportunityPolicies != nil {
		s.bgWG.Go(func() { s.policies.opportunityPolicies.Run(serverCtx, s.logger.Infof) })
	}
	if s.policies.riskPolicies != nil {
		s.bgWG.Go(func() { s.policies.riskPolicies.Run(serverCtx, s.logger.Infof) })
	}
	s.bgWG.Go(func() { s.runFlexFetchLoop(serverCtx) })
	s.bgWG.Go(func() { s.runSetupMarkoutLoop(serverCtx) })
	s.bgWG.Go(func() { s.runFillQuoteLoop(serverCtx) })
	s.startEdgeWorker(serverCtx)
	s.startScorecardWorker(serverCtx)
	s.startFXWorker(serverCtx)
	s.startStressEvaluationLoop(serverCtx)
	if s.engines.tradeProposals != nil {
		s.engines.proposalsStarted.Do(func() {
			s.bgWG.Go(func() { s.engines.tradeProposals.Run(serverCtx) })
			if s.sim.simulator {
				// An advance of the simulated clock ends the executor's
				// wall-clock wait at once (simulation.go).
				stop := marketcal.OnSimulatedClockAdvance(s.engines.tradeProposals.Kick)
				context.AfterFunc(serverCtx, stop)
			}
		})
	}
	if s.engines.opportunities != nil {
		s.engines.opportunitiesStarted.Do(func() {
			s.bgWG.Go(func() { s.engines.opportunities.Run(serverCtx) })
		})
	}
	// Breadth scheduler launches from postConnectSetup behind a
	// sync.Once — the cold-start bootstrap fan-out depends on a live
	// gateway connector, and launching here would race against the
	// in-flight connect goroutine. Once Run() is up it survives
	// subsequent gateway disconnects via the fetcher's connector
	// thunk.
	s.runIdleWatcher(ctx)

	if s.shutdownStarted != nil {
		s.shutdownStarted()
	}
	s.closeListener()
	return nil
}

// storageRecoveryDoc names the operator steps for a daemon.db or preview-key
// integrity failure at startup; the start error quotes it.
const storageRecoveryDoc = "docs/internals/storage.md#recover-from-a-failed-startup-check"

// partialFromConfig translates a config.Gateway (pointer-fielded user
// input) into the minimal struct discover.Resolve consumes.
func partialFromConfig(g config.Gateway) discover.PartialGateway {
	return discover.PartialGateway{
		Host:     g.HostOrDefault(),
		Port:     g.Port,
		ClientID: g.ClientID,
		Account:  g.Account,
		TLS:      g.TLS,
	}
}

// closeListener closes and forgets the listener under mu. Idempotent.
// On UnixListener, Close also unlinks the socket file.
func (s *Server) closeListener() {
	s.mu.Lock()
	l := s.listener
	s.listener = nil
	s.mu.Unlock()
	if l != nil {
		_ = l.Close()
	}
}

// requestStopGrace is how long a stop waits for the requests being answered.
// With entryWithdrawalStopGrace and the 3 s of saveUnsavedState the waits of
// Stop add up to 8 s of the 10 s the process gives its teardown.
const requestStopGrace = 2 * time.Second

// Stop closes the listener and IBKR connection. Safe to call multiple times.
// A Server that never reached openSocket (e.g. lock contention exit) must
// not touch the socket file — that would unlink the active peer's socket
// and break the running daemon.
func (s *Server) Stop() {
	s.stopDisplay()
	s.stopRevisions()
	// Notify any live streaming subscribers BEFORE we tear the listener
	// down: emits a daemon_shutdown error frame, lets the consumer render
	// a clean message, and unsubscribes the IBKR market-data lines so the
	// gateway doesn't carry zombie subs across daemon restarts.
	if s.marketCaches.subs != nil {
		s.marketCaches.subs.Close()
	}
	s.mu.Lock()
	for _, c := range s.streams {
		c()
	}
	s.streams = map[string]context.CancelFunc{}
	l := s.listener
	s.listener = nil
	s.mu.Unlock()
	if l != nil {
		_ = l.Close()
		_ = os.Remove(s.socketPath)
	}
	// Stop daemon-owned work before closing its persistence authority. Regime
	// publication is explicitly drained because it performs a SQLite CAS and
	// post-publish projections after an observing RPC may already have gone.
	s.stopServerContextAndWait()
	s.saveUnsavedState()
	// Capture the last minute of contract resolutions before tearing
	// the connectors down. The save loop runs every 60s; without this
	// final flush, anything resolved in the trailing tick would be
	// lost across the restart. Best-effort: a save error here just
	// logs, since shutdown shouldn't fail because a disk write
	// couldn't complete.
	s.saveContractCache()

	s.stopConnector()
	s.stopBreadthConnector()
	// The listener is closed and the broker sockets are gone, so a request
	// still running can send nothing more: it has its outcome to record.
	if left := s.requests.stopAndWait(requestStopGrace); len(left) > 0 {
		s.warnf("requests still running after %s: %s; the store closes now, and an order one of them sent is reconciled as of unknown outcome", requestStopGrace, strings.Join(left, ", "))
	}
	s.setups.setupCoverage.Drain(s.setupCoverageStore(), s.setupCoverageLog())
	if err := s.closeCoreStore(); err != nil {
		s.warnf("close daemon authority: %v", err)
	}
	s.releaseLock()
}

// saveUnsavedState stores what the paced saves have held back. It runs once
// the loops that produce it have stopped and before the store closes; a
// failure is logged and never holds up the stop.
func (s *Server) saveUnsavedState() {
	if s.coreStore == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := s.engines.tradeProposals.saveUnsaved(ctx); err != nil {
		s.warnf("the last served proposals were not saved at the stop; a restart shows them up to %s older: %v", proposallog.ProposalsIdlePersistInterval, err)
	}
	if err := s.alerts.alertEpisodes.SaveUnsaved(ctx); err != nil {
		s.warnf("the alert register was not saved at the stop; a restart reads evidence up to %s older: %v", alertshadow.EpisodeIdlePersistInterval, err)
	}
	if err := s.policies.riskCapital.SaveUnsaved(); err != nil {
		s.warnf("the last risk capital reading was not saved at the stop: %v", err)
	}
	// The broker can supply these again, the states above it cannot.
	if err := s.charts().SaveUnsaved(ctx); err != nil {
		s.warnf("the newest intraday chart bars were not saved at the stop; the next read brings them again: %v", err)
	}
	// Last, so that what the parts above still save is written too.
	if err := s.coreStore.SaveHeldDocuments(ctx); err != nil {
		s.warnf("documents that waited for their save pace were not saved at the stop; a restart reads their last stored reading times: %v", err)
	}
}

func (s *Server) releaseLock() {
	s.mu.Lock()
	lock := s.lock
	s.lock = nil
	s.mu.Unlock()
	if lock != nil {
		lock.Release()
	}
}

// gatewayConnector returns the live IBKR connector if one is constructed
// AND fully connected, or nil otherwise. All read handlers go through
// this — taking the snapshot under mu prevents the race where a handler
// reads s.connector as non-nil, stopConnector nils it, then the handler
// dereferences it for a method call.
//
// When the daemon is degraded (no connector, or connector not connected),
// this kicks off a background rediscover+reconnect via triggerReconnect.
// The current handler still returns ErrIBKRUnavailable to its caller —
// the next call to the daemon will see the result of the reconnect. This
// is what closes the AUTO-discovery hole where the daemon would stay
// pinned to a stale port after the user moved between Gateway and TWS.
func (s *Server) gatewayConnector() *ibkrlib.Connector {
	if s.opendBroker.opend != nil {
		return nil
	}
	s.mu.Lock()
	c := s.connector
	s.mu.Unlock()
	// IsReady, not IsConnected: handlers also need to be armed. A connector
	// in {ready=false, conn=true} can't serve data — return nil so the
	// caller surfaces ErrIBKRUnavailable, while triggerReconnect rebuilds.
	if c == nil || !c.IsReady() || c.BackendLink().Down {
		s.triggerReconnect()
		return nil
	}
	return c
}

// brokerReads returns the read seam over the live IBKR connector, or nil
// exactly when gatewayConnector does: the same readiness rule and the same
// reconnect arming. Callers that store the result in an interface must test
// this pointer for nil first. One adapter is kept per connector and built on
// first use rather than at the publication site, because tests seat
// s.connector directly; a rebuilt connector gets a new adapter with the
// next generation, so a binding of the old one is never current on it.
func (s *Server) brokerReads() broker.Reads {
	if s.opendBroker.opend != nil {
		if !s.opendBroker.opend.Connector().IsReady() {
			return nil
		}
		return s.opendBroker.opend
	}
	c := s.gatewayConnector()
	if c == nil {
		return nil
	}
	return s.adapterFor(c)
}

// brokerSession returns the session seam of the broker this daemon serves,
// ready or not, and never arms a reconnect: for a caller that only asks how
// the session stands. It is nil while no IBKR connector is published.
func (s *Server) brokerSession() broker.Session {
	if s.opendBroker.opend != nil {
		return s.opendBroker.opend
	}
	s.mu.Lock()
	c := s.connector
	s.mu.Unlock()
	if c == nil {
		return nil
	}
	return s.adapterFor(c)
}

// sessionHealth is brokerSession's health, and whether a session is held.
func (s *Server) sessionHealth() (broker.SessionHealth, bool) {
	session := s.brokerSession()
	if session == nil {
		return broker.SessionHealth{}, false
	}
	return session.Health(), true
}

// adapterFor returns the adapter over c, building it when c is not the
// connector the current adapter wraps.
func (s *Server) adapterFor(c *ibkrlib.Connector) *brokerIBKR.Adapter {
	if c == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.brokerAdapter == nil || !s.brokerAdapter.Wraps(c) {
		s.brokerGeneration++
		var logf func(string, ...any)
		if s.logger != nil {
			logf = s.logger.Infof
		}
		s.brokerAdapter = brokerIBKR.New(c, s.brokerGeneration, logf)
	}
	return s.brokerAdapter
}

// sessionOf is the seam view of an adapter for the data-health recorder: a
// nil adapter is a nil Session, never an interface holding a nil pointer.
func sessionOf(a *brokerIBKR.Adapter) broker.Session {
	if a == nil {
		return nil
	}
	return a
}
