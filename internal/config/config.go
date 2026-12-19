// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/osauer/canary/v4/internal/discover"
)

// CashLedger configures a supplemental broker cash source. It is disabled
// without a URL and never logs in, switches mode, or starts a trading session.
type CashLedger struct {
	// URL is the existing authenticated Web API root ending /v1/api. Only loopback or verified https://api.ibkr.com is accepted. No default; the TWS session alone does not provide this HTTP connection.
	URL string `toml:"url"`
	// BearerTokenFile optionally names a private file containing a final SSO bearer token for an already authenticated supported session. Local Client Portal Gateway normally needs no token file. No token is stored in configuration or logs.
	BearerTokenFile string `toml:"bearer_token_file"`
	// CACertFile optionally trusts the operator's local Gateway certificate; hostname and certificate validation remain enabled. No insecure TLS fallback exists.
	CACertFile string `toml:"ca_cert_file"`
}

// Gateway holds the pinnable connection knobs and the broker's maintenance
// and restart schedule. Pointer fields distinguish "user wrote this value"
// (binding) from "field absent" (auto).
//
// Host is plain string because "" and "127.0.0.1" carry the same meaning:
// both name the loopback host discovery probes. Another host moves the port
// probe to that host; only a pinned Port skips probing.
//
// Account is plain string because empty already means "auto-detect via
// managedAccounts" in the SDK.
type Gateway struct {
	// Host pins the IB Gateway / TWS host; empty (the default) defers to auto-discovery on loopback (127.0.0.1), another host moves port discovery to that host; only a pinned port skips probing.
	Host string `toml:"host"`
	// Port pins the IB Gateway / TWS API port (typically 4001/4002 for IB Gateway live/paper, 7496/7497 for TWS live/paper); absent (nil) defers to port-probing during discovery.
	Port *int `toml:"port"`
	// ClientID pins the IBKR API clientID for the primary connection (default 15); collisions are treated as a stale-client/operator issue and are not auto-walked to neighboring reserved IDs.
	ClientID *int `toml:"client_id"`
	// BreadthClientID is the IBKR clientID used by the dedicated
	// historical-bar connector that backs the SPX breadth refresh.
	// Default 16 (one above the primary's default 15). Pinned to its
	// own connection so breadth's 503-name fan-out runs against a
	// separate 40-msg/sec and 60-historical/10-min rate-limit budget
	// rather than competing with interactive RPCs and the gamma
	// option-leg fan-out on the primary client. Collisions are treated
	// as stale-client/operator issues, not silently shifted to another
	// role's reserved ID.
	BreadthClientID *int `toml:"breadth_client_id"`
	// Account pins the IBKR account ID like "U1234567"; empty (default) defers to the gateway's managedAccounts list — fine for single-account logins, required disambiguator when the login carries multiple accounts.
	Account string `toml:"account"`
	// TLS pins TLS mode for the API socket: absent (nil) auto-tries plain first then TLS, true forces TLS-only with no plain fallback, false forces plain — setting the field disables fallback in either direction.
	TLS *bool `toml:"tls"`
	// MaintenanceWindows lists the broker's scheduled reset windows as "DAY[-DAY] HH:MM-HH:MM TZ" specs, e.g. "Sat-Thu 23:45-00:45 America/New_York". Backend-link losses inside a window are annotated as expected maintenance rather than incident evidence. Absent (nil) uses IBKR's documented North America schedule; an explicit empty list disables the annotation.
	MaintenanceWindows []string `toml:"maintenance_windows"`
	// RestartTime declares the owner-configured daily Gateway restart in 24-hour HH:MM. It only annotates observed local API outages; it never pauses reconnects or changes trading gates.
	RestartTime string `toml:"restart_time"`
	// RestartTimezone is the owner-confirmed Gateway IANA timezone (for example America/New_York). Empty or "local" remains unknown; Canary never substitutes the daemon host timezone.
	RestartTimezone string `toml:"restart_timezone"`
	// RestartGrace bounds the expected local restart observation window, as a Go duration (default 5m, maximum 1h). An outage that exceeds it remains visible as an overrun.
	RestartGrace string `toml:"restart_grace"`
}

// PortPinned reports whether the user pinned a port. Discovery skips the
// port-probe step when true and uses Port directly.
func (g Gateway) PortPinned() bool { return g.Port != nil }

// TLSPinned reports whether the user pinned a TLS mode. The SDK's
// EnableTLSFallback is set to false (no fallback) when true, regardless of
// which mode was pinned — matches the strict-on-explicit-set contract.
func (g Gateway) TLSPinned() bool { return g.TLS != nil }

// HostOrDefault returns Host if set, else 127.0.0.1.
func (g Gateway) HostOrDefault() string {
	if g.Host == "" {
		return "127.0.0.1"
	}
	return g.Host
}

// ClientIDOrDefault returns ClientID if pinned, else 15.
func (g Gateway) ClientIDOrDefault() int {
	if g.ClientID == nil {
		return 15
	}
	return *g.ClientID
}

// BreadthClientIDOrDefault returns the clientID for the bulk-historical
// breadth connector. Default 16 — one above the primary default — so a
// fresh install gets two non-colliding role-owned IDs without any config tweak.
func (g Gateway) BreadthClientIDOrDefault() int {
	if g.BreadthClientID == nil {
		return 16
	}
	return *g.BreadthClientID
}

// PortOrZero returns Port (dereferenced) or 0 if unset. Callers should
// check PortPinned first; the zero is a sentinel for "discover."
func (g Gateway) PortOrZero() int {
	if g.Port == nil {
		return 0
	}
	return *g.Port
}

// TLSOrFalse returns TLS (dereferenced) or false if unset. Callers should
// check TLSPinned first; the false is a sentinel meaning "auto, try plain
// first" — distinct from a binding tls=false.
func (g Gateway) TLSOrFalse() bool {
	if g.TLS == nil {
		return false
	}
	return *g.TLS
}

// Daemon holds runtime knobs for the daemon process.
type Daemon struct {
	idleTimeoutSet bool
	// IdleTimeout is how long the auto-spawned daemon stays alive between CLI calls (default 15m, accepts any Go duration string like "1h" or "0s"); set "0s" to disable idle-shutdown when running long cold-start jobs such as the first breadth fan-out under "canary daemon --foreground".
	IdleTimeout duration `toml:"idle_timeout"`
	// LogLevel is the daemon's log verbosity — one of "debug", "info", "warn" (default), or "error". The warn default keeps the log to actionable lines; set "info" to trace routine broker traffic.
	LogLevel string `toml:"log_level"`
	// LogCalendarMode controls gateway diagnostic quieting: "conservative" (default) retains warnings because cached positions/API orders cannot prove all manual or overnight duties. "scheduled" declares the configured markets and padding cover the operator's duties, allowing INFO outside them; live positions and orders can only widen that declaration, never veto it. Logging only; restart after editing.
	LogCalendarMode string `toml:"log_calendar_mode"`
	// LogMarkets sets the gateway diagnostic operating baseline: us_equity, us_options, de_xetra, uk_lse, jp_tse, hk_hkex, sg_sgx, au_asx, cn_ashares. Default is the first six, including Tokyo and Hong Kong; declare sg_sgx, au_asx or cn_ashares to add those hours. Use ["always"] for continuous warning relevance. Positions and automatic US analytics may only widen the baseline; this never grants trading permission. Restart after editing.
	LogMarkets []string `toml:"log_markets"`
	// LogBeforeOpenMinutes includes preparation and extended-hours work before each opening (default 360, range 0..720). Missing calendar coverage retains warnings.
	LogBeforeOpenMinutes *int `toml:"log_before_open_minutes"`
	// LogAfterCloseMinutes includes post-close and extended-hours work after each closing (default 240, range 0..720). Scheduled lunch breaks remain relevant.
	LogAfterCloseMinutes *int `toml:"log_after_close_minutes"`
}

// Trading holds the local order-entry mode for experimental trading builds.
// The four per-order gates it once held are retired into risk-policy.toml
// [order_limits]; their keys stay parseable and are read only by the policy
// migration and the plausibility check.
// Standard (non-trading) builds refuse every direct order write; a missing
// [trading] section resolves to mode="disabled". TWS / Gateway broker
// permissions remain the final authority even after the local gates pass.
type Trading struct {
	// Mode selects the local order-entry state: "disabled" (default), "paper", or "live".
	Mode string `toml:"mode"`
	// MaxNotional is retired (owner decision 2026-10-05 19:56 CEST): the per-order notional cap lives in risk-policy.toml [order_limits] as max_order_floor_base, max_order_pct_nlv and max_order_ceiling_base. The key is still parsed so an old file loads, never read for a decision; "canary policy ensure" copies it into [order_limits] as the floor, and "canary policy check" warns while it remains and differs.
	MaxNotional *float64 `toml:"max_notional"`
	// MaxOptionContracts is retired (owner decision 2026-10-05 19:56 CEST): risk-policy.toml [order_limits].max_option_contracts decides. Still parsed so an old file loads, never read for a decision; "canary policy ensure" copies it into [order_limits].
	MaxOptionContracts *int `toml:"max_option_contracts"`
	// AllowStockShort is retired (owner decision 2026-10-05 19:56 CEST): risk-policy.toml [order_limits].allow_stock_short decides. Still parsed so an old file loads, never read for a decision; "canary policy ensure" copies it into [order_limits].
	AllowStockShort *bool `toml:"allow_stock_short"`
	// AllowOptionSellToOpen is retired (owner decision 2026-10-05 19:56 CEST): risk-policy.toml [order_limits].allow_option_sell_to_open decides. Still parsed so an old file loads, never read for a decision; "canary policy ensure" copies it into [order_limits].
	AllowOptionSellToOpen *bool `toml:"allow_option_sell_to_open"`
}

// Rulebook configures the owner's Rulebook policy file and operator-owned
// evidence inputs for the advisory trading rulebook. The evidence file is a
// startup import; the committed copy in daemon.db is the live authority.
type Rulebook struct {
	// PolicyFile points to the owner's Rulebook policy TOML (thresholds and rule modes); default rulebook-policy.toml in the policies directory under the XDG config root (~/.config/ibkr/policies). An absent file runs the compiled baseline.
	PolicyFile string `toml:"policy_file"`
	// TerminalEvidenceFile points to an optional JSON document of reviewed,
	// exact-contract terminal/non-reporting issuer evidence for rules 6-8 and 20. An
	// empty path leaves the retained daemon.db authority unchanged.
	TerminalEvidenceFile string `toml:"terminal_evidence_file"`
}

// AutoTrade configures advisory protection-proposal production and policy
// reloads. Despite the historical section name, these fields do not authorize
// automatic broker submission.
type AutoTrade struct {
	// ProposalsEnabled controls whether the daemon may produce advisory protection proposals; default true, and proposals are not broker orders unless separately submitted by an explicitly enabled trading path — the "auto_trade" section name is historical: nothing auto-trades, and the policy's auto_submit stays false.
	ProposalsEnabled *bool `toml:"proposals_enabled"`
	// PolicyFile points to the local protection-policy TOML; default protection-policy.toml in the policies directory under the XDG config root (~/.config/ibkr/policies).
	PolicyFile string `toml:"policy_file"`
	// HotReload controls whether policy changes are reloaded while the daemon runs; default true.
	HotReload *bool `toml:"hot_reload"`
	// ReloadInterval controls how often the daemon checks policy-file changes; default 30s.
	ReloadInterval duration `toml:"reload_interval"`
	// ProposalCadence controls how often the daemon refreshes protection proposals; default 30s.
	ProposalCadence duration `toml:"proposal_cadence"`
	// FastPathEnabled allows manual proposal preview/submit to use the immediate
	// revalidation path; default true so paper protection stops remain usable.
	// Trading write gates still own broker-submit authority.
	FastPathEnabled *bool `toml:"fast_path_enabled"`
}

// Opportunities configures advisory opportunity production and policy
// reloads. Broker submission remains subject to the independent trading path.
type Opportunities struct {
	// Enabled controls whether the daemon may produce advisory opportunities; default true, and opportunities are not broker writes unless separately submitted by an explicitly enabled trading path.
	Enabled *bool `toml:"enabled"`
	// PolicyFile points to the local opportunity-policy TOML; default opportunity-policy.toml in the policies directory under the XDG config root (~/.config/ibkr/policies).
	PolicyFile string `toml:"policy_file"`
	// RefreshCadence controls how often the daemon refreshes opportunities; default 2m.
	RefreshCadence duration `toml:"refresh_cadence"`
	// HotReload controls whether opportunity policy changes are reloaded while the daemon runs; default true.
	HotReload *bool `toml:"hot_reload"`
	// ReloadInterval controls how often the daemon checks the opportunity policy file for changes; default 30s.
	ReloadInterval duration `toml:"reload_interval"`
}

// Supported local trading modes.
const (
	TradingModeDisabled = "disabled"
	TradingModePaper    = "paper"
	TradingModeLive     = "live"
)

// PolicyFilePath returns the Rulebook policy path, defaulting beside the
// other policy files.
func (r Rulebook) PolicyFilePath() string {
	if r.PolicyFile == "" {
		return DefaultRulebookPolicyFile()
	}
	return r.PolicyFile
}

// PolicyDir is where the four policy files live: under the XDG config root
// config.toml resolves through, so an isolated stack keeps its own, and under
// the home directory otherwise, spelled with its tilde as these defaults always
// have been. A CANARY_CONFIG file override names one file, not a root, and moves
// nothing.
func PolicyDir() string {
	if v := os.Getenv("XDG_CONFIG_HOME"); v != "" {
		return filepath.Join(v, "ibkr", "policies")
	}
	return "~/.config/ibkr/policies"
}

// DefaultRulebookPolicyFile is where the owner's Rulebook policy lives unless
// [rulebook] policy_file says otherwise.
func DefaultRulebookPolicyFile() string { return PolicyDir() + "/rulebook-policy.toml" }

// WithDefaults returns the protection-proposal configuration with missing
// operational values resolved. It does not enable broker submission.
func (a AutoTrade) WithDefaults() AutoTrade {
	if a.PolicyFile == "" {
		a.PolicyFile = PolicyDir() + "/protection-policy.toml"
	}
	if a.HotReload == nil {
		v := true
		a.HotReload = &v
	}
	if a.ReloadInterval == 0 {
		a.ReloadInterval = duration(30 * time.Second)
	}
	if a.ProposalCadence == 0 {
		a.ProposalCadence = duration(defaultProposalCadence)
	}
	return a
}

// defaultProposalCadence is the protection-proposal refresh interval when
// [auto_trade].proposal_cadence is unset. A refresh costs one
// reqAccountSummary round-trip plus cache reads, so 30s keeps the panel
// fresh in fast markets while staying predictable; sustained-failure retries
// are governed separately by the engine's backoff cap.
const defaultProposalCadence = 30 * time.Second

// ProposalsEnabledResolved reports the effective advisory-proposal toggle;
// absence defaults to enabled.
func (a AutoTrade) ProposalsEnabledResolved() bool {
	if a.ProposalsEnabled == nil {
		return true
	}
	return *a.ProposalsEnabled
}

// Flex configures daily IBKR Flex statement ingestion for post-trade
// reconciliation (internal-docs/design/post-trade-truth.md). Read-only toward the
// broker: statements feed the recon report; nothing here can touch order
// entry.
type Flex struct {
	// Enabled turns the daily Flex statement fetch on; default false.
	Enabled bool `toml:"enabled"`
	// QueryID is the IBKR Activity Flex Query id to fetch. Reconciliation needs
	// the full generated reporting profile in
	// docs/docs/reference/edge-flex.md. Required when enabled; the same query
	// and token serve reconciliation, statement-derived equity, and Edge.
	QueryID string `toml:"query_id"`
	// TokenPath points to a file holding only the Flex Web Service token;
	// default ~/.config/ibkr/flex-token (mode 0600). The token itself never
	// belongs in config.toml, and no surface ever echoes it.
	TokenPath string `toml:"token_path"`
}

// WithDefaults returns the Flex configuration with its default token path.
func (f Flex) WithDefaults() Flex {
	if f.TokenPath == "" {
		f.TokenPath = "~/.config/ibkr/flex-token"
	}
	return f
}

// FastPathEnabledResolved reports whether manual proposal actions may use the
// immediate revalidation path; absence defaults to enabled.
func (a AutoTrade) FastPathEnabledResolved() bool {
	if a.FastPathEnabled == nil {
		return true
	}
	return *a.FastPathEnabled
}

// HotReloadEnabled reports the effective protection-policy reload toggle;
// absence defaults to enabled.
func (a AutoTrade) HotReloadEnabled() bool {
	if a.HotReload == nil {
		return true
	}
	return *a.HotReload
}

// ReloadIntervalDuration returns the effective protection-policy reload
// interval.
func (a AutoTrade) ReloadIntervalDuration() time.Duration {
	if a.ReloadInterval == 0 {
		return 30 * time.Second
	}
	return a.ReloadInterval.Std()
}

// ProposalCadenceDuration returns the effective advisory-proposal refresh
// cadence.
func (a AutoTrade) ProposalCadenceDuration() time.Duration {
	if a.ProposalCadence == 0 {
		return defaultProposalCadence
	}
	return a.ProposalCadence.Std()
}

// WithDefaults returns the opportunity configuration with missing operational
// values resolved. It does not enable broker submission.
func (o Opportunities) WithDefaults() Opportunities {
	if o.PolicyFile == "" {
		o.PolicyFile = PolicyDir() + "/opportunity-policy.toml"
	}
	if o.HotReload == nil {
		v := true
		o.HotReload = &v
	}
	if o.ReloadInterval == 0 {
		o.ReloadInterval = duration(30 * time.Second)
	}
	if o.RefreshCadence == 0 {
		o.RefreshCadence = duration(defaultOpportunityRefreshCadence)
	}
	return o
}

const defaultOpportunityRefreshCadence = 2 * time.Minute

// EnabledResolved reports the effective advisory-opportunity toggle; absence
// defaults to enabled.
func (o Opportunities) EnabledResolved() bool {
	if o.Enabled == nil {
		return true
	}
	return *o.Enabled
}

// HotReloadEnabled reports the effective opportunity-policy reload toggle;
// absence defaults to enabled.
func (o Opportunities) HotReloadEnabled() bool {
	if o.HotReload == nil {
		return true
	}
	return *o.HotReload
}

// ReloadIntervalDuration returns the effective opportunity-policy reload
// interval.
func (o Opportunities) ReloadIntervalDuration() time.Duration {
	if o.ReloadInterval == 0 {
		return 30 * time.Second
	}
	return o.ReloadInterval.Std()
}

// RefreshCadenceDuration returns the effective advisory-opportunity refresh
// cadence.
func (o Opportunities) RefreshCadenceDuration() time.Duration {
	if o.RefreshCadence == 0 {
		return defaultOpportunityRefreshCadence
	}
	return o.RefreshCadence.Std()
}

// WithDefaults returns t with default values applied without granting trading.
func (t Trading) WithDefaults() Trading {
	if t.Mode == "" {
		t.Mode = TradingModeDisabled
	}
	return t
}

// OrderEntryEnabled reports whether the configured trading mode can progress
// beyond read-only status/preview diagnostics.
func (t Trading) OrderEntryEnabled() bool {
	return t.Mode == TradingModePaper || t.Mode == TradingModeLive
}

// SPX holds the SPX-related daemon knobs. Currently just the members
// auto-refresh toggle; grouping under [spx] gives future SPX-scoped
// configs (e.g. fetcher concurrency, sweep tunables) a natural home
// without proliferating top-level TOML sections.
//
// When MembersAutoRefresh is true (default) the daemon fetches
// Wikipedia's constituent list daily at 02:30 ET plus on startup if
// the cached file is stale; when false it loads whatever is on disk
// (or the binary's embedded fallback) and never reaches out.
//
// Use case for pinning off: regulated traders running reproducibility
// audits, air-gapped boxes, anyone debugging breadth drift. The
// CANARY_SPX_MEMBERS_AUTO_REFRESH env var overrides this field at
// runtime: "1" force-enables, "0" force-disables, anything else
// (including unset) defers to the TOML value. Symmetric semantics —
// the env is a bidirectional override, not a one-way kill switch.
type SPX struct {
	// MembersAutoRefresh controls whether the daemon refreshes the S&P 500 constituent list from Wikipedia daily at 02:30 ET (default true; set false to pin the embedded baseline) — overridden symmetrically by the CANARY_SPX_MEMBERS_AUTO_REFRESH env var ("1" force-on, "0" force-off).
	//
	// Pointer type lets the daemon distinguish an explicit "members_auto_refresh = true" from "field absent" — both enable the refresher today, but a future "user opted in" vs "default behaviour" distinction stays additive.
	MembersAutoRefresh *bool `toml:"members_auto_refresh"`
}

// MembersAutoRefreshEnabled returns the resolved value of
// [spx] members_auto_refresh. Defaults to true when the field is
// absent — the refresher is opt-out, not opt-in.
func (s SPX) MembersAutoRefreshEnabled() bool {
	if s.MembersAutoRefresh == nil {
		return true
	}
	return *s.MembersAutoRefresh
}

// Broker selects the one broker this daemon serves.
type Broker struct {
	// Kind is the broker: "ibkr" (the default) or "opend". A daemon serves one; two brokers side by side are two daemons with their own XDG roots and sockets.
	Kind string `toml:"kind"`
}

// OpenD configures the Futu OpenD gateway, read only when [broker] kind is "opend".
type OpenD struct {
	// Host is the OpenD host; empty is loopback.
	Host string `toml:"host"`
	// Port is OpenD's api_port; absent is 11111.
	Port *int `toml:"port"`
	// Account is the id of the Futu or moomoo account this daemon reads, as OpenD shows it; leave it out to use the login's only real account, and set it when there are several or none.
	Account string `toml:"account"`
	// ClientID is the clientID string sent in InitConnect; default "canary".
	ClientID string `toml:"client_id"`
}

// IsOpenD reports whether this daemon serves OpenD.
func (r *Resolved) IsOpenD() bool {
	return r != nil && strings.EqualFold(strings.TrimSpace(r.Broker.Kind), "opend")
}

// HostOrDefault is the OpenD host, loopback when unset.
func (o OpenD) HostOrDefault() string {
	if host := strings.TrimSpace(o.Host); host != "" {
		return host
	}
	return "127.0.0.1"
}

// PortOrDefault is OpenD's API port.
func (o OpenD) PortOrDefault() int {
	if o.Port != nil {
		return *o.Port
	}
	return DefaultOpenDPort
}

// ClientIDOrDefault is the label sent to OpenD.
func (o OpenD) ClientIDOrDefault() string {
	if id := strings.TrimSpace(o.ClientID); id != "" {
		return id
	}
	return "canary"
}

// DefaultOpenDPort is the API port OpenD listens on unless configured otherwise.
const DefaultOpenDPort = 11111

// ValidateBroker refuses a broker configuration a daemon cannot start with.
func (c *Config) ValidateBroker() error {
	switch kind := strings.ToLower(strings.TrimSpace(c.Broker.Kind)); kind {
	case "", "ibkr":
		return nil
	case "opend":
		if account := strings.TrimSpace(c.OpenD.Account); account != "" {
			if _, err := strconv.ParseUint(account, 10, 64); err != nil {
				return fmt.Errorf("[opend] account %q is not a Futu account id: it must be the number OpenD lists as accID", account)
			}
		}
		if c.OpenD.Port != nil && slices.Contains(discover.StandardPorts, *c.OpenD.Port) {
			return fmt.Errorf("[opend] port %d is an IBKR API port: set the api_port OpenD listens on, 11111 unless you changed it", *c.OpenD.Port)
		}
		return nil
	default:
		return fmt.Errorf("[broker] kind %q is not a broker this build serves: use \"ibkr\" or \"opend\"", c.Broker.Kind)
	}
}

// Config is the on-disk shape of ~/.config/ibkr/config.toml.
type Config struct {
	Gateway       Gateway       `toml:"gateway"`
	Daemon        Daemon        `toml:"daemon"`
	Trading       Trading       `toml:"trading"`
	Rulebook      Rulebook      `toml:"rulebook"`
	AutoTrade     AutoTrade     `toml:"auto_trade"`
	Opportunities Opportunities `toml:"opportunities"`
	Flex          Flex          `toml:"flex"`
	SPX           SPX           `toml:"spx"`
	CashLedger    CashLedger    `toml:"cash_ledger"`
	Broker        Broker        `toml:"broker"`
	OpenD         OpenD         `toml:"opend"`
}

// Resolved is the validated, defaults-applied view a daemon actually uses.
// Gateway carries the raw (pointer-fielded) user input; discovery happens
// later in internal/discover and produces concrete values.
type Resolved struct {
	Gateway       Gateway
	Daemon        Daemon
	Trading       Trading
	Rulebook      Rulebook
	AutoTrade     AutoTrade
	Opportunities Opportunities
	Flex          Flex
	SPX           SPX
	CashLedger    CashLedger
	Broker        Broker
	OpenD         OpenD
}

// duration is a time.Duration that decodes from a TOML string ("5m").
type duration time.Duration

// UnmarshalText implements encoding.TextUnmarshaler.
func (d *duration) UnmarshalText(text []byte) error {
	v, err := time.ParseDuration(string(text))
	if err != nil {
		return err
	}
	*d = duration(v)
	return nil
}

// Std returns the underlying time.Duration.
func (d duration) Std() time.Duration { return time.Duration(d) }

// SetIdleTimeout overrides the daemon's idle timeout. Used by --foreground
// (set 0 to disable idle-shutdown) and by tests that want a fast-firing
// idle watcher; the underlying field type is unexported so callers outside
// this package cannot construct it directly.
func (d *Daemon) SetIdleTimeout(t time.Duration) {
	d.IdleTimeout = duration(t)
}

// DefaultPath returns the canonical config path for the current user.
func DefaultPath() string {
	// docgen:env CANARY_CONFIG | Override the config.toml path. Defaults to `$XDG_CONFIG_HOME/ibkr/config.toml` or `$HOME/.config/ibkr/config.toml`.
	if v := os.Getenv("CANARY_CONFIG"); v != "" {
		return v
	}
	if v := os.Getenv("XDG_CONFIG_HOME"); v != "" {
		return filepath.Join(v, "ibkr", "config.toml")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "ibkr", "config.toml")
}

// Load reads and parses the config file at path. A missing file yields a
// zero-value Config — every field nil/empty, meaning "fully auto."
func Load(path string) (*Config, error) {
	if path == "" {
		path = DefaultPath()
	}
	cfg := &Config{}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return cfg, nil
		}
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	md, err := toml.Decode(string(data), cfg)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	cfg.Daemon.idleTimeoutSet = md.IsDefined("daemon", "idle_timeout")
	// Reject unknown keys instead of silently dropping them. The previous
	// behavior masked stale-schema configs (e.g. `[profiles.live]` from an
	// older proposal) as "fully auto" — the daemon then probed all ports
	// and the user's pinned settings were silently ignored.
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, len(undecoded))
		for i, k := range undecoded {
			keys[i] = k.String()
			if msg, ok := removedKeys[keys[i]]; ok {
				return nil, fmt.Errorf("config %s: key %s was removed: %s", path, keys[i], msg)
			}
		}
		return nil, fmt.Errorf("config %s: unknown key(s): %s (supported sections: [gateway], [daemon], [trading], [rulebook], [auto_trade], [opportunities], [flex], [spx], [cash_ledger])", path, strings.Join(keys, ", "))
	}
	return cfg, nil
}

// removedKeys maps once-valid config keys to a targeted load error. A failed
// load kills the autospawned daemon and with it every CLI command, so a
// leftover key from an older schema deserves "removed, delete it" rather
// than the generic unknown-key message.
var removedKeys = map[string]string{
	"trading.allow_live":        "live trading needs only [trading].mode = \"live\" plus the [gateway] pins — delete this key",
	"trading.live_ack_account":  "live trading needs only [trading].mode = \"live\" plus the [gateway] pins — delete this key",
	"trading.live_ack_endpoint": "live trading needs only [trading].mode = \"live\" plus the [gateway] pins — delete this key",

	"trading.allow_option_market_orders": "option market orders are not a supported local knob — delete this key",
	"trading.mcp_enabled":                "MCP broker-write controls are not exposed — delete this key",
	"trading.mcp_mode":                   "MCP broker-write controls are not exposed — delete this key",
	"trading.mcp_nonce_ttl":              "MCP human nonces are not a supported surface — delete this key",
	"auto_trade.enabled":                 "autonomous auto-trading is not a supported config surface — delete this key",
	"auto_trade.auto_submit":             "autonomous submit is not a supported config surface — delete this key",
}

// Resolve applies daemon-level defaults and returns the Resolved view.
// Gateway is passed through verbatim (pointer fields preserved) so
// discovery can see what was pinned vs. left auto.
func (c *Config) Resolve() (*Resolved, error) {
	if err := c.ValidateBroker(); err != nil {
		return nil, err
	}
	dae := c.Daemon
	if err := dae.validateLogging(); err != nil {
		return nil, err
	}
	if dae.IdleTimeout == 0 && !dae.idleTimeoutSet {
		// 15 min default (was 5 min). Combined with the persistent option
		// contract cache (PrewarmOptionChain) and the soft-TTL gamma
		// refresh, the cost of a daemon restart is now multi-minute
		// recompute — short idle windows cost more than they save.
		dae.IdleTimeout = duration(15 * time.Minute)
	}
	if dae.LogLevel == "" {
		dae.LogLevel = "warn"
	}

	return &Resolved{
		Gateway:       c.Gateway,
		Daemon:        dae,
		Trading:       c.Trading.WithDefaults(),
		Rulebook:      c.Rulebook,
		AutoTrade:     c.AutoTrade.WithDefaults(),
		Opportunities: c.Opportunities.WithDefaults(),
		Flex:          c.Flex.WithDefaults(),
		SPX:           c.SPX,
		CashLedger:    c.CashLedger,
		Broker:        c.Broker,
		OpenD:         c.OpenD,
	}, nil
}

// SPXMembersAutoRefreshFromEnv resolves CANARY_SPX_MEMBERS_AUTO_REFRESH
// as a bidirectional override of the [spx] members_auto_refresh TOML
// field:
//
//   - "1"               → returns (true, true): explicit force-on.
//   - "0"               → returns (false, true): explicit force-off.
//   - unset / other     → returns (false, false): defer to TOML.
//     Garbage values are silently ignored rather than rejected; env-var
//     typos are a CI friction we'd rather not fail-loud on, and there's
//     no realistic compliance posture that wants "fail when the env is
//     present but malformed."
//
// The second return ("forced") distinguishes "env actively overrode
// the TOML" from "env unset, TOML governs." The status renderer uses
// this to pick the "disabled (env)" vs "disabled (config)" suffix.
//
// Lives next to the SPX type so the precedence rules don't have to be
// re-derived at every call site.
func SPXMembersAutoRefreshFromEnv() (enabled bool, forced bool) {
	// docgen:env CANARY_SPX_MEMBERS_AUTO_REFRESH | Symmetric override of `[spx] members_auto_refresh`. `1` force-enables, `0` force-disables, unset / other defers to TOML.
	switch os.Getenv("CANARY_SPX_MEMBERS_AUTO_REFRESH") {
	case "1":
		return true, true
	case "0":
		return false, true
	default:
		return false, false
	}
}
