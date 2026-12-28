// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rpc

import (
	"time"

	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/pkg/canaryrpc"
)

// ChainStrike is one strike row in a chain.
type ChainStrike struct {
	Strike float64 `json:"strike"`
	IsATM  bool    `json:"is_atm,omitempty"`

	CallBid       *float64 `json:"call_bid"`
	CallAsk       *float64 `json:"call_ask"`
	CallLast      *float64 `json:"call_last"`
	CallPrevClose *float64 `json:"call_prev_close,omitempty"`
	CallIV        *float64 `json:"call_iv"`
	CallDelta     *float64 `json:"call_delta"`
	// CallGamma, CallTheta and CallVega come from the broker's model tick,
	// per share; nil when the broker did not deliver that Greek.
	CallGamma *float64 `json:"call_gamma,omitempty"`
	CallTheta *float64 `json:"call_theta,omitempty"`
	CallVega  *float64 `json:"call_vega,omitempty"`
	CallOI    *int64   `json:"call_oi"`
	// CallVolume is the contract's volume today; nil when unobserved.
	CallVolume *int64 `json:"call_volume,omitempty"`
	// CallConID is the call's broker contract id when Canary resolved it.
	CallConID      int       `json:"call_con_id,omitempty"`
	CallAsOf       time.Time `json:"call_as_of,omitzero"`
	CallDataStatus string    `json:"call_data_status,omitempty"`
	CallIVStatus   string    `json:"call_iv_status,omitempty"`
	CallOIStatus   string    `json:"call_oi_status,omitempty"`

	PutBid        *float64  `json:"put_bid"`
	PutAsk        *float64  `json:"put_ask"`
	PutLast       *float64  `json:"put_last"`
	PutPrevClose  *float64  `json:"put_prev_close,omitempty"`
	PutIV         *float64  `json:"put_iv"`
	PutDelta      *float64  `json:"put_delta"`
	PutGamma      *float64  `json:"put_gamma,omitempty"`
	PutTheta      *float64  `json:"put_theta,omitempty"`
	PutVega       *float64  `json:"put_vega,omitempty"`
	PutOI         *int64    `json:"put_oi"`
	PutVolume     *int64    `json:"put_volume,omitempty"`
	PutConID      int       `json:"put_con_id,omitempty"`
	PutAsOf       time.Time `json:"put_as_of,omitzero"`
	PutDataStatus string    `json:"put_data_status,omitempty"`
	PutIVStatus   string    `json:"put_iv_status,omitempty"`
	PutOIStatus   string    `json:"put_oi_status,omitempty"`
}

// ChainExpiriesParams is the input for MethodChainExpiries.
//
// WithIV asks the daemon to fetch ATM implied volatility per expiry. The
// daemon caches results, picks the ATM strike per expiry, and runs the
// per-expiry subscribes through a bounded worker pool — first call costs
// a few seconds for a typical name, subsequent calls within the cache
// TTL are instant.
//
// AllExpiries lifts the default cap (the 12 nearest expiries). Off by
// default because the back-half LEAPS are rarely consulted and pay the
// IV-fetch cost for no decision value.
//
// MinDTE/MaxDTE/TargetDTE narrow expiry-list mode before any IV fan-out.
// TargetDTE returns the single listed expiry closest to the requested day
// count, after MinDTE/MaxDTE filtering when those are also set. This lets
// agents ask for "roughly 120 DTE" without fetching IV for every weekly.
//
// Empty Symbol → bad_request.
type ChainExpiriesParams struct {
	Symbol        string `json:"symbol"`
	WithIV        bool   `json:"with_iv,omitempty"`
	AllExpiries   bool   `json:"all_expiries,omitempty"`
	RequireLiveIV bool   `json:"require_live_iv,omitempty"`
	MinDTE        int    `json:"min_dte,omitempty"`
	MaxDTE        int    `json:"max_dte,omitempty"`
	TargetDTE     int    `json:"target_dte,omitempty"`
}

// ChainExpiry is one row in MethodChainExpiries' response. IV is nil when
// --with-iv wasn't requested or when the per-strike IV fetch timed out;
// IVStatus disambiguates ("ok" | "unavailable" | "timeout"). IVSource names
// how the value was obtained ("live_model" | "cached" | "unavailable");
// IVQuality tells consumers whether to trust it for term-structure decisions
// ("live_model" | "cached" | "reused_fallback" | "unavailable").
//
// DTE is the integer day count from "today (local)" to the expiry date,
// inclusive of the expiry day (so a same-day expiry has DTE=0, next-day
// has DTE=1). Surfaced separately from ImpliedMove so consumers can
// derive their own term-structure math.
//
// ImpliedMove is the 1-σ expected dollar move by expiration, computed as
// spot × IV × √(DTE/365). Populated only when IV and spot are both
// available; otherwise nil. The matching ImpliedMovePct is the same value
// expressed as a fraction of spot (so 0.042 means 4.2%).
type ChainExpiry struct {
	Date           string    `json:"date"` // YYYY-MM-DD
	DTE            int       `json:"dte,omitempty"`
	IV             *float64  `json:"iv,omitempty"`
	IVStatus       string    `json:"iv_status,omitempty"`
	IVSource       string    `json:"iv_source,omitempty"`
	IVQuality      string    `json:"iv_quality,omitempty"`
	IVAsOf         time.Time `json:"iv_as_of,omitzero"`
	ImpliedMove    *float64  `json:"implied_move,omitempty"`
	ImpliedMovePct *float64  `json:"implied_move_pct,omitempty"`
}

// ChainExpiriesResult is MethodChainExpiries' payload. Expiries are sorted
// ascending and deduped across exchanges by the daemon.
//
// Spot is the underlying mid the daemon used to pick the per-expiry ATM
// strike and to compute ImpliedMove. Zero when the spot probe failed or
// WithIV wasn't requested. SpotSource names the selected-price source
// ("last", "mid", "prev_close", "historical_close", ...); SpotAsOf is the
// best timestamp known for that selected price.
type ChainExpiriesResult struct {
	Symbol         string        `json:"symbol"`
	Spot           float64       `json:"spot,omitempty"`
	SpotSource     string        `json:"spot_source,omitempty"`
	SpotAsOf       time.Time     `json:"spot_as_of,omitzero"`
	Expiries       []ChainExpiry `json:"expiries"`
	WarningDetails []DataWarning `json:"warning_details,omitempty"`
	AsOf           time.Time     `json:"as_of"`
}

// ChainLegSummary is a compact executable-leg descriptor used by chain
// liquidity summaries. It duplicates a subset of ChainStrike side fields so a
// consumer can answer "which leg should I inspect first?" without walking the
// whole grid.
type ChainLegSummary struct {
	Right     string   `json:"right"` // C | P
	Strike    float64  `json:"strike"`
	Bid       float64  `json:"bid,omitempty"`
	Ask       float64  `json:"ask,omitempty"`
	Mid       float64  `json:"mid,omitempty"`
	Spread    float64  `json:"spread,omitempty"`
	SpreadPct float64  `json:"spread_pct,omitempty"`
	OI        *int64   `json:"oi,omitempty"`
	Delta     *float64 `json:"delta,omitempty"`
}

// ChainTradableSummary is the top-level option-chain census a trader needs
// before reading strike rows. LiveBidAskLegs is the executable count; stale,
// model-only, subscribe-error, and no-quote counts explain why the rest are
// not immediately tradable.
type ChainTradableSummary struct {
	TotalLegs          int     `json:"total_legs"`
	LiveBidAskLegs     int     `json:"live_bid_ask_legs"`
	OneSidedLiveLegs   int     `json:"one_sided_live_legs"`
	StaleLegs          int     `json:"stale_legs"`
	ModelOnlyLegs      int     `json:"model_only_legs"`
	SubscribeErrorLegs int     `json:"subscribe_error_legs"`
	NoQuoteLegs        int     `json:"no_quote_legs"`
	OICoveredLegs      int     `json:"oi_covered_legs"`
	OICoveragePct      float64 `json:"oi_coverage_pct"`
	OptionsTradable    bool    `json:"options_tradable"`
	FeedGap            string  `json:"feed_gap,omitempty"` // stale_close_only | thin_contract | unknown_feed_gap
}

// ChainLiquiditySummary surfaces the decision-grade option-liquidity facts
// before the raw grid. Spread percentages are fractions (0.10 = 10%).
type ChainLiquiditySummary struct {
	LiquidityGrade           string           `json:"liquidity_grade"` // good | fair | poor | untradable
	ATMSpreadPct             *float64         `json:"atm_spread_pct,omitempty"`
	NearestLiveCall          *ChainLegSummary `json:"nearest_live_call,omitempty"`
	NearestLivePut           *ChainLegSummary `json:"nearest_live_put,omitempty"`
	MinSpreadLiveStrike      *ChainLegSummary `json:"min_spread_live_strike,omitempty"`
	OICoveragePct            float64          `json:"oi_coverage_pct"`
	RecommendedStructureHint string           `json:"recommended_structure_hint"` // stock_only | shares_or_spreads | calls_ok | untradable_chain
}

// ChainResult is MethodChainFetch's payload. SpotSource names the selected
// underlying price source used to anchor ATM ("last", "mid", "prev_close",
// "historical_close", ...); SpotAsOf is the best timestamp known for that
// selected price.
type ChainResult struct {
	Symbol           string                 `json:"symbol"`
	TradingClass     string                 `json:"trading_class,omitempty"`
	Spot             float64                `json:"spot"`
	SpotSource       string                 `json:"spot_source,omitempty"`
	SpotAsOf         time.Time              `json:"spot_as_of,omitzero"`
	Expiry           string                 `json:"expiry"`
	DTE              int                    `json:"dte"`
	DataType         string                 `json:"data_type"`
	FeedType         string                 `json:"feed_type,omitempty"`
	SessionState     string                 `json:"session_state,omitempty"`
	TradableSummary  *ChainTradableSummary  `json:"tradable_summary,omitempty"`
	LiquiditySummary *ChainLiquiditySummary `json:"liquidity_summary,omitempty"`
	Strikes          []ChainStrike          `json:"strikes"`
	WarningDetails   []DataWarning          `json:"warning_details,omitempty"`
	AsOf             time.Time              `json:"as_of"`
}

// BackgroundTaskStatus names a daemon-internal long-running task that
// is currently executing or waiting for a scheduled retry. Used by
// canary status to surface activity that would otherwise be invisible
// — a fresh autospawned daemon mid-bootstrap looks identical to an
// idle one from outside. The surface deliberately carries no required
// state enum: presence in the HealthResult.BackgroundTasks list IS
// the state ("this task is still active"). Tasks that are
// idle/ready/cold are omitted entirely, keeping the wire payload
// bounded and the user-facing rendering compact.
//
// Current task names:
//   - "breadth-spx" — the SPX 50-DMA breadth engine is running a
//     refresh or waiting for a below-threshold bootstrap retry.
//   - "gamma-zero" — the SPX zero-gamma compute is fanning out
//     across option legs.
//
// Renderers should treat unknown names as informational rather than
// errors; new background tasks added in future versions are
// forward-compatible by design.
type BackgroundTaskStatus struct {
	// Name is a stable token identifying the task. Stable across
	// daemon versions; one of the documented values above.
	Name       string    `json:"name"`
	Status     string    `json:"status,omitempty"`
	Scope      string    `json:"scope,omitempty"`
	StartedAt  time.Time `json:"started_at,omitzero"`
	EtaSeconds int       `json:"eta_seconds,omitempty"`
	Progress   int       `json:"progress,omitempty"`
}

// DataWarning is [canaryrpc.DataWarning].
type DataWarning = canaryrpc.DataWarning

// SubsystemHealth is a compact status.health diagnostic for tool families
// that can degrade independently while the gateway remains connected.
type SubsystemHealth struct {
	Name        string    `json:"name"`
	Status      string    `json:"status"`
	Message     string    `json:"message,omitempty"`
	LastError   string    `json:"last_error,omitempty"`
	LastErrorAt time.Time `json:"last_error_at,omitzero"`
	StartedAt   time.Time `json:"started_at,omitzero"`
	EtaSeconds  int       `json:"eta_seconds,omitempty"`
	Progress    int       `json:"progress,omitempty"`
}

// DataQualityHealth is a compact status.health diagnostic for decision
// surfaces that can serve a snapshot while carrying degraded or stale inputs.
// It is intentionally higher-level than regime.warning_details or
// gamma.warning_details: status answers whether downstream reads need extra
// caution, not every low-level row that caused it.
type DataQualityHealth struct {
	Surface          string    `json:"surface"`
	Status           string    `json:"status"`
	CadenceState     string    `json:"cadence_state,omitempty"`
	Summary          string    `json:"summary,omitempty"`
	StaleClusters    []string  `json:"stale_clusters,omitempty"`
	PartialClusters  []string  `json:"partial_clusters,omitempty"`
	DegradedClusters []string  `json:"degraded_clusters,omitempty"`
	AsOf             time.Time `json:"as_of,omitzero"`
}

// Data cadence values summarize whether a decision surface has current,
// expected-but-not-due, missed, absent, or unclassified evidence.
const (
	DataCadenceCurrent       = "current"
	DataCadenceNotDue        = "not_due"
	DataCadenceMissedSession = "missed_session"
	DataCadenceNoLastGood    = "no_last_good"
	DataCadenceUnknown       = "unknown"
)

// DataFarmHealth is emitted on status.health only for data farms that
// currently need operator attention. Healthy farms are intentionally omitted
// to keep the normal status surface quiet.
type DataFarmHealth struct {
	Name    string    `json:"name"`
	Type    string    `json:"type,omitempty"`
	Status  string    `json:"status"`
	Code    int       `json:"code,omitempty"`
	Message string    `json:"message,omitempty"`
	AsOf    time.Time `json:"as_of,omitzero"`
}

// BackendLinkHealth counts TWS↔IBKR upstream-link losses (code 1100) and the
// paired restore outcomes (1101/1102) since the daemon's broker connection
// started. Durations are whole seconds. LossesInMaintenanceWindow is the
// subset of Losses that began inside a configured broker maintenance window
// (expected resets, not incident evidence).
type BackendLinkHealth struct {
	Down                      bool      `json:"down"`
	ChangedAt                 time.Time `json:"changed_at,omitzero"`
	Losses                    int       `json:"losses"`
	LossesInMaintenanceWindow int       `json:"losses_in_maintenance_window,omitempty"`
	LastOutageSeconds         int64     `json:"last_outage_seconds,omitempty"`
	LongestOutageSeconds      int64     `json:"longest_outage_seconds,omitempty"`
}

// MarketDataAccessHealth reports one route key the gateway is currently
// refusing market data for, so a missing subscription is legible in one place
// instead of being re-diagnosed per feature.
//
// This is an observation of a time-windowed rejection, never an entitlement
// record: nothing persists it, nothing may gate on it, and it can be wrong in
// both directions (a delayed-data fallback or a farm outage can produce a
// rejection for a name the account does hold, and a name never requested during
// the window produces no row at all). Consumers degrade loudly and keep serving
// — a cached result stays valid while a fresh fetch for the same key would be
// refused.
//
// Reason is derived from Code through MarketDataAccessReason. Message is
// deliberately absent: broker free text is untrusted and never reaches a typed
// field or a classification input.
type MarketDataAccessHealth struct {
	// FallbackDataType is populated only after a delayed price was observed.
	FallbackDataType string `json:"fallback_data_type,omitempty"`
	// FallbackReceivedAt is local receipt time, never the broker price time.
	FallbackReceivedAt time.Time `json:"fallback_received_at,omitzero"`
	// RouteKey is the connector's own subscription key — a bare symbol, or
	// the pipe-joined contract route for an explicitly routed request.
	RouteKey string `json:"route_key"`
	// Symbol is RouteKey's leading symbol component, for display.
	Symbol     string    `json:"symbol,omitempty"`
	Code       int       `json:"code"`
	Reason     string    `json:"reason"`
	ObservedAt time.Time `json:"observed_at,omitzero"`
	// RetryAt is when the suppression window lifts and the next request for
	// this key reaches the gateway again.
	RetryAt time.Time `json:"retry_at,omitzero"`
}

// Gateway phases distinguish the local TWS/Gateway API socket from the
// gateway's own upstream broker link. Connected remains the compatibility
// authority and must not be inferred from LastError prose. PortRejecting is
// a port whose listener accepts the TCP connection and closes or resets it
// before the API handshake: the app owns the port, but nothing reaches its
// API — a login or prompt it is waiting on, a trusted-IP rule, or an OS
// firewall resetting the connection.
const (
	GatewayPhaseConnecting      = "connecting"
	GatewayPhasePortDown        = "port_down"
	GatewayPhasePortRejecting   = "port_rejecting"
	GatewayPhaseAPINotReady     = "api_not_ready"
	GatewayPhaseBackendLinkDown = "backend_link_down"
	GatewayPhaseReady           = "ready"
)

// GatewayRestartHealth annotates local API availability against an operator
// schedule. It is diagnostic only: no field grants readiness, suppresses alerts,
// changes broker configuration, or proves the cause of a disconnection.
type GatewayRestartHealth struct {
	State            string    `json:"state"`
	Reason           string    `json:"reason"`
	Source           string    `json:"source"`
	Freshness        string    `json:"freshness"`
	APIDiscovery     string    `json:"api_discovery"`
	Time             string    `json:"time,omitempty"`
	Timezone         string    `json:"timezone,omitempty"`
	TimezoneSource   string    `json:"timezone_source"`
	AsOf             time.Time `json:"as_of"`
	ConfigLoadedAt   time.Time `json:"config_loaded_at,omitzero"`
	ScheduledAt      time.Time `json:"scheduled_at,omitzero"`
	Deadline         time.Time `json:"deadline,omitzero"`
	OutageObservedAt time.Time `json:"outage_observed_at,omitzero"`
	RecoveredAt      time.Time `json:"recovered_at,omitzero"`
}

// PortRejectionHealth is the evidence behind GatewayPhasePortRejecting: the
// local API listener that accepted the TCP connection and ended it before
// the API handshake. App and PID name the IBKR process found on the host;
// both are absent when none was detected.
type PortRejectionHealth struct {
	Host string `json:"host"`
	Port int    `json:"port"`
	// Ended is "closed" (the listener sent FIN before reading a byte) or
	// "reset" (it sent RST).
	Ended string `json:"ended"`
	App   string `json:"app,omitempty"`
	PID   int    `json:"pid,omitempty"`
}

// Market-data access reasons classify a rejection by IBKR code alone.
const (
	MarketDataAccessNotSubscribed = "not_subscribed"
	MarketDataAccessRejected      = "rejected"
)

// MarketDataAccessReason maps an IBKR rejection code to its typed reason.
// Unknown codes classify as MarketDataAccessRejected rather than guessing.
func MarketDataAccessReason(code int) string {
	if code == 354 {
		return MarketDataAccessNotSubscribed
	}
	return MarketDataAccessRejected
}

// Account modes classify the connected broker account; they do not describe
// market-data freshness or grant broker-write authority.
const (
	AccountModeUnknown = "unknown"
	AccountModePaper   = "paper"
	AccountModeLive    = "live"
)

// OpenDAccountChoice is a real account detection could not settle on.
type OpenDAccountChoice struct {
	Account string   `json:"account"`
	Type    string   `json:"type,omitempty"`
	Markets []string `json:"markets,omitempty"`
}

// OpenDHealth is what OpenD says about itself, for the status rows.
type OpenDHealth struct {
	// ProgramStatus is OpenD's program status in OpenD's words; ProgramDetail its
	// description when it gave one.
	ProgramStatus string `json:"program_status,omitempty"`
	ProgramDetail string `json:"program_detail,omitempty"`
	ServerVersion int    `json:"server_version,omitempty"`
	BuildNo       int    `json:"build_no,omitempty"`
	// MinServerVersion is the lowest serverVer this build accepts.
	MinServerVersion int    `json:"min_server_version"`
	QuoteLoggedIn    bool   `json:"quote_logged_in"`
	TradeLoggedIn    bool   `json:"trade_logged_in"`
	Environment      string `json:"environment,omitempty"`
	ConnID           uint64 `json:"conn_id,omitempty"`
	// Markets are the markets the account list authorises for the pin.
	Markets []string `json:"markets,omitempty"`
	// AccountEnding is the last digits of an account detected from OpenD's list,
	// empty when [opend] account pins it.
	AccountEnding string `json:"account_ending,omitempty"`
	// AccountChoices are the login's real accounts when detection could not choose
	// one, in full: the owner pins one of them.
	AccountChoices []OpenDAccountChoice `json:"account_choices,omitempty"`
	// QuoteRights is the login's quote rights as OpenD reports them: market to level.
	QuoteRights map[string]string `json:"quote_rights,omitempty"`
	// Quotas are OpenD-wide, and zero until OpenD has said.
	SubscriptionsUsed int `json:"subscriptions_used"`
	SubscriptionQuota int `json:"subscription_quota"`
	HistoryUsed       int `json:"history_used"`
	HistoryQuota      int `json:"history_quota"`
	// NotServed names, in words, what this broker does not serve.
	NotServed []string `json:"not_served,omitempty"`
}

// BrokerCapabilities says what the daemon's broker can do, per broker.
type BrokerCapabilities struct {
	Broker         string `json:"broker"`
	Preview        string `json:"preview"`
	Unlock         string `json:"unlock"`
	Statements     string `json:"statements"`
	Reconciliation bool   `json:"reconciliation"`
	Edge           bool   `json:"edge"`
}

// Broker preview forms.
const (
	BrokerPreviewWhatIf      = "whatif"
	BrokerPreviewMaxQuantity = "max_quantity"
)

// HealthResult is the response to MethodStatusHealth.
//
// PortOrigin / TLSOrigin record how the daemon arrived at the values
// shown — "pinned" (user wrote them in config), "discovered" (probe found
// the gateway), or "default" (built-in fallback). Alternates lists other
// ports that responded during discovery but lost the first-hit race.
// Empty alternates is the common case (single gateway up).
type HealthResult struct {
	// OpenD is OpenD's own state, present only under that broker.
	OpenD *OpenDHealth `json:"opend,omitempty"`
	// Broker is the kind of broker this daemon serves, absent for IBKR; a client of
	// two daemons binds it as the order route.
	Broker        string            `json:"broker,omitempty"`
	Verdict       HealthVerdict     `json:"verdict"`
	DataHealth    *DataHealthResult `json:"data_health,omitempty"`
	DaemonVersion string            `json:"daemon_version"`
	DaemonStarted time.Time         `json:"daemon_started"`
	UptimeSeconds int64             `json:"uptime_seconds"`
	Account       string            `json:"account,omitempty"`
	// ConnectedAccount is the one account the connected TWS/Gateway session is
	// scoped to, never a list. It is the code the session advertises via
	// managedAccounts / accountSummary when that is a single account, and the
	// configured [gateway].account pin when the login holds several and the
	// advertised value is the comma-joined inventory. It is empty when neither
	// is one concrete account — an unpinned multi-account login has no account
	// to name. It differs from Account when [gateway].account is empty and the
	// daemon auto-detected the account after handshake. The session's full
	// inventory is not served here.
	ConnectedAccount string `json:"connected_account,omitempty"`
	// AccountMode is the daemon's best classification of the connected
	// endpoint/account: "paper", "live", or "unknown".
	AccountMode   string `json:"account_mode,omitempty"`
	GatewayHost   string `json:"gateway_host"`
	GatewayPort   int    `json:"gateway_port"`
	GatewayTLS    bool   `json:"gateway_tls"`
	NegotiatedTLS bool   `json:"negotiated_tls"`
	PortOrigin    string `json:"port_origin"`
	TLSOrigin     string `json:"tls_origin"`
	Alternates    []int  `json:"alternates,omitempty"`
	ClientID      int    `json:"client_id"`
	Connected     bool   `json:"connected"`
	// GatewayPhase classifies which connectivity boundary currently blocks
	// service. A backend_link_down phase can coexist with Connected=true: the
	// local API session is ready while TWS reports its IBKR backend link lost.
	GatewayPhase   string    `json:"gateway_phase"`
	GatewayPhaseAt time.Time `json:"gateway_phase_at,omitzero"`
	// PortRejection is present exactly while GatewayPhase is
	// GatewayPhasePortRejecting; LastError then carries the hint for the
	// app that owns the port.
	PortRejection *PortRejectionHealth `json:"port_rejection,omitempty"`
	// BackendLink summarizes TWS↔IBKR upstream-link flapping since the daemon
	// connected: loss count plus last/longest outage. Present once at least
	// one loss was observed or the link is currently down, so chronic
	// flapping is one counted observation instead of scattered warnings.
	BackendLink *BackendLinkHealth `json:"backend_link,omitempty"`
	// GatewayRestart is diagnostic context, independent of connectivity and data health.
	GatewayAPI     *GatewayAPIHealth     `json:"gateway_api,omitempty"`
	GatewaySetup   *GatewaySetupHealth   `json:"gateway_setup,omitempty"`
	GatewayRestart *GatewayRestartHealth `json:"gateway_restart,omitempty"`
	DataType       string                `json:"data_type,omitempty"`
	ServerVersion  int                   `json:"server_version,omitempty"`
	LastError      string                `json:"last_error,omitempty"`
	// BackgroundTasks lists daemon-internal long-running computes that
	// are running or waiting for a scheduled retry. Empty when nothing
	// is active. Always present on the wire (never omitted) so
	// consumers can rely on an empty list to mean "idle" without
	// inferring from absence:
	//
	//	len(result.background_tasks) == 0
	BackgroundTasks []BackgroundTaskStatus `json:"background_tasks"`
	// AnswerPath reports, per broker connection, whether the Gateway answers
	// what the connection asks.
	AnswerPath  []ConnectionAnswerPath `json:"answer_path,omitempty"`
	Subsystems  []SubsystemHealth      `json:"subsystems,omitempty"`
	DataQuality []DataQualityHealth    `json:"data_quality,omitempty"`
	DataFarms   []DataFarmHealth       `json:"data_farms,omitempty"`
	// Strategies is each register entry's state and its month's row as the
	// proposal engine last served it, the core first; absent while the
	// register is empty.
	Strategies []StrategyHealth `json:"strategies,omitempty"`
	// MarketDataAccess lists route keys the gateway is currently refusing
	// market data for. Empty is the normal case and the only claim absence
	// makes is that nothing was refused inside the window — not that every
	// name is entitled.
	MarketDataAccess []MarketDataAccessHealth `json:"market_data_access,omitempty"`
	// Members carries the runtime SPX-membership state: source
	// (cache vs embedded), count, as-of timestamp, refresh health.
	// Populated unconditionally — even when the daemon falls back
	// to the embedded list, the user needs to see WHICH list it's
	// using so silent parser rot / disabled-refresh shows up in
	// canary status. Zero-value Source means the daemon doesn't
	// know yet (engine construction failed); the CLI hides the row
	// in that case.
	Members MembersHealth `json:"members"`
	Trading TradingStatus `json:"trading"`
	// PushDelivery is the latest Web Push delivery proof the paired app host
	// reported: last push sent, last device acknowledgement, and why it is
	// silent. Absent when no app host has ever reported.
	PushDelivery *PushDeliveryStatus `json:"push_delivery,omitempty"`
	// Executions says which of the account's executions reach this daemon:
	// every client's once a fill from another API client or TWS has been seen,
	// otherwise this client's own orders only, with the TWS setting that widens
	// it. Absent when the fill-quote store is not bound.
	Executions *ExecutionVisibilityHealth `json:"executions,omitempty"`
	// Work is what the daemon saved and spent beside what happened on the
	// account, present when HealthParams.Work asked for it and the store
	// could be read.
	Work *WorkList `json:"work,omitempty"`
	// DiskWrites is the operating system's report that the daemon wrote more
	// than its daily allowance, as the last hourly reading found it.
	DiskWrites *DiskWriteReport `json:"disk_writes,omitempty"`
}

// Trading status values describe MCP exposure and live-override readiness;
// readiness is local evidence, not broker permission or submit authority.
const (
	TradingMCPDisabled = "disabled"

	TradingLiveOverrideBlocked = "blocked"
	TradingLiveOverrideReady   = "ready"
)

// TradingBlocker is [canaryrpc.TradingBlocker].
type TradingBlocker = canaryrpc.TradingBlocker

// TradingStatus is the local order-entry readiness surface. It is deliberately
// separate from broker permission: TWS / IB Gateway can still reject writes
// after all local gates pass.
type TradingStatus struct {
	// BrokerCapabilities is what this broker can do; the Capabilities row reads it.
	BrokerCapabilities *BrokerCapabilities `json:"broker_capabilities,omitempty"`
	// Broker is the broker kind of the account below, absent for IBKR so a record
	// written before the second broker keeps its bytes.
	Broker string `json:"broker,omitempty"`
	// AccountMode is the paper or live mode the broker session reported for the
	// account, under a broker whose mode a port and a prefix cannot tell.
	AccountMode    string           `json:"account_mode,omitempty"`
	Mode           string           `json:"mode"`
	Endpoint       string           `json:"endpoint,omitempty"`
	GatewayHost    string           `json:"gateway_host,omitempty"`
	GatewayPort    int              `json:"gateway_port,omitempty"`
	PortOrigin     string           `json:"port_origin,omitempty"`
	Account        string           `json:"account,omitempty"`
	AccountOrigin  string           `json:"account_origin,omitempty"`
	ClientID       int              `json:"client_id,omitempty"`
	ClientIDOrigin string           `json:"client_id_origin,omitempty"`
	MCPTrading     string           `json:"mcp_trading"`
	CanPreview     bool             `json:"can_preview"`
	CanWrite       bool             `json:"can_write"`
	WriteBlockers  []TradingBlocker `json:"write_blockers,omitempty"`
	OpenOrders     int              `json:"open_orders,omitempty"`
	LastOrderEvent string           `json:"last_order_event,omitempty"`
	LiveOverride   string           `json:"live_override,omitempty"`
	Blocked        bool             `json:"blocked"`
	Blockers       []TradingBlocker `json:"blockers,omitempty"`
	// Freeze mirrors the runtime trading.freeze setting in every trading
	// mode: true while new broker writes are frozen and only cancels pass.
	// It reports the setting; WriteBlockers and CanWrite carry its effect.
	Freeze bool `json:"freeze"`
	// TradingControlGeneration is the platform-settings generation of the
	// runtime trading control, the freeze (the runtime limit overrides it once
	// also covered are retired). It advances on every change, so a reader
	// comparing two observations sees a freeze set and lifted in between even
	// when Freeze reads the same.
	TradingControlGeneration uint64 `json:"trading_control_generation"`
	// OrderLimits is the risk constitution's [order_limits] in force: the
	// order cap every preview and broker send is judged by and how it is
	// bound, or the missing keys that refuse every preview. Absent while
	// order entry is disabled.
	OrderLimits *risk.OrderLimitsInForce `json:"order_limits,omitempty"`
	// BrokerPermissions is what IBKR's own previews showed about the
	// account's trading permission per product class. IBKR offers no read of
	// the permissions, so each state is evidence: a preview the broker
	// accepted or refused for want of permission. Futures carry a row
	// always; another class once a preview has shown it.
	BrokerPermissions []BrokerPermission `json:"broker_permissions,omitempty"`
}

// Broker permission classes and states.
const (
	BrokerPermissionFutures = "futures"
	BrokerPermissionOptions = "options"
	BrokerPermissionStocks  = "stocks"
	BrokerPermissionBonds   = "bonds"

	BrokerPermissionEnabled    = "enabled"
	BrokerPermissionNotEnabled = "not_enabled"
	BrokerPermissionUnknown    = "unknown"

	// BrokerPermissionNotEnabledCode is the blocker of an order or plan in a
	// class IBKR refused for want of permission.
	BrokerPermissionNotEnabledCode = "broker_permission_not_enabled"
)

// BrokerPermission is one product class's trading permission at IBKR as the
// broker's last preview showed it. CheckedAt is when; Source says which
// preview (Canary's daily check or the trader's own); Detail carries the
// broker's refusal text, or why the state is still unknown.
type BrokerPermission struct {
	Class     string    `json:"class"`
	State     string    `json:"state"`
	CheckedAt time.Time `json:"checked_at,omitzero"`
	Source    string    `json:"source,omitempty"`
	Detail    string    `json:"detail,omitempty"`
	Action    string    `json:"action,omitempty"`
}

// MembersHealth is the wire shape for the SPX-members surface
// rendered in canary status. Distinct from BreadthSPXResult: that
// carries the COMPUTED breadth value; this carries metadata about
// the constituent LIST.
//
// Source is "cache" when the daemon loaded the runtime-refreshed
// file, "embedded" when it fell back to the binary's compiled-in
// baseline. AsOf is the date the active list was generated.
// RefreshState is one of the spx.RefreshState constants ("healthy",
// "network_failed", "parse_failed", "disabled (config)", "disabled
// (env)"). Healthy is the steady-state; renderer omits the
// "refresh:" segment when healthy.
type MembersHealth struct {
	Source       string    `json:"source"`
	AsOf         time.Time `json:"as_of"`
	Count        int       `json:"count"`
	RefreshState string    `json:"refresh_state"`
}

// StrategyHealth is one register entry on canary status: its effective
// stage and, from the proposal engine's last generation, whether its row is
// served (with the order and its state) or why none is.
type StrategyHealth struct {
	ID     string `json:"id"`
	Sleeve string `json:"sleeve"`
	State  string `json:"state"`
	// Row is the served row, nil while none stands; Why the first reason
	// none is (or what blocks it), from the generation's status.
	Row *StrategyHealthRow `json:"row,omitempty"`
	Why string             `json:"why,omitempty"`
}

// StrategyHealthRow is a served strategy row in brief.
type StrategyHealthRow struct {
	Key       string `json:"key"`
	Action    string `json:"action"`
	Quantity  int    `json:"quantity"`
	Symbol    string `json:"symbol,omitempty"`
	Session   string `json:"session,omitempty"`
	State     string `json:"state"`
	Readiness string `json:"readiness,omitempty"`
}
