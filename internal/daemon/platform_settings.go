// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/settingsdoc"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

type platformSettingsStore struct {
	path     string // legacy importer/test helper only; live daemon binds core
	core     *corestore.Store
	revision int64
	mu       sync.RWMutex
	data     settingsdoc.Data
}

type platformSettingsUpdateEventV1 struct {
	Version                     int                        `json:"version"`
	Keys                        []string                   `json:"keys"`
	Before                      map[string]json.RawMessage `json:"before"`
	After                       map[string]json.RawMessage `json:"after"`
	ExpectedRevision            int64                      `json:"expected_revision"`
	NewRevision                 int64                      `json:"new_revision"`
	OldTradingControlGeneration uint64                     `json:"old_trading_control_generation"`
	NewTradingControlGeneration uint64                     `json:"new_trading_control_generation"`
}

func defaultPlatformSettingsPath() (string, error) {
	return stateio.DefaultTradingStatePath("platform-settings.json")
}

// bindCore switches the live store to SQLite authority. The legacy path is
// deliberately ignored after binding; cutover imports happen before this
// method and runtime never falls back to the old file.
func (s *platformSettingsStore) bindCore(ctx context.Context, core *corestore.Store) error {
	if s == nil || core == nil {
		return fmt.Errorf("platform settings SQLite authority is unavailable")
	}
	doc, ok, err := core.GetStateDocument(ctx, stateio.DaemonStateScope, stateKindPlatformSettings)
	if err != nil {
		return fmt.Errorf("load platform settings from SQLite: %w", err)
	}
	if !ok {
		return fmt.Errorf("platform settings are missing from SQLite; cutover bootstrap was not completed")
	}
	// A stored version-1 document is upgraded in memory here and rewritten in the
	// new shape by the next settings write; the daemon reports the operator's
	// stored preference from the first read either way.
	data, err := settingsdoc.Decode(doc.JSON)
	if err != nil {
		return fmt.Errorf("decode platform settings from SQLite: %w", err)
	}
	revision := doc.Revision
	s.mu.Lock()
	s.core = core
	s.revision = revision
	s.data = data
	s.mu.Unlock()
	return nil
}

func (s *platformSettingsStore) snapshot() settingsdoc.Data {
	if s == nil {
		return settingsdoc.Data{Version: settingsdoc.Version}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.data
}

// tradingControlSnapshot returns base with the exact control generation
// observed under the same lock. Freeze is intentionally not a config.Trading
// field, but every freeze change advances the returned generation so a caller
// binding a preview or admission to it sees the change.
func (s *platformSettingsStore) tradingControlSnapshot(base config.Trading) (config.Trading, uint64) {
	if s == nil {
		return base, 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return base, s.data.TradingControlGeneration
}

// lockTradingControlSnapshot acquires the short final-wire read lease. The
// caller must invoke release after the protected broker send returns. Runtime
// settings remain fully concurrent while an order waits in pacing; only the
// final authority check plus frame write/flush excludes a control commit.
func (s *platformSettingsStore) lockTradingControlSnapshot(base config.Trading) (cfg config.Trading, generation uint64, frozen bool, release func()) {
	if s == nil {
		return base, 0, false, func() {}
	}
	s.mu.RLock()
	frozen = s.data.Trading.Freeze != nil && *s.data.Trading.Freeze
	return base, s.data.TradingControlGeneration, frozen, s.mu.RUnlock
}

func (s *platformSettingsStore) updateWithAudit(ctx context.Context, at time.Time, origin string, requestedKeys []string, fn func(*settingsdoc.Data) error) error {
	if s == nil {
		return errBadRequest("runtime settings store is unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if at.IsZero() {
		at = time.Now().UTC()
	} else {
		at = at.UTC()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.data
	if next.Version == 0 {
		next.Version = settingsdoc.Version
	}
	if err := fn(&next); err != nil {
		return err
	}
	if err := settingsdoc.AdvanceTradingControls(s.data, &next); err != nil {
		return err
	}
	keys := append([]string(nil), requestedKeys...)
	sort.Strings(keys)
	keys = slices.Compact(keys)
	before := make(map[string]json.RawMessage, len(keys))
	after := make(map[string]json.RawMessage, len(keys))
	changed := keys[:0]
	for _, key := range keys {
		oldValue, err := settingsdoc.Value(s.data, key)
		if err != nil {
			return errBadRequest(err.Error())
		}
		newValue, err := settingsdoc.Value(next, key)
		if err != nil {
			return errBadRequest(err.Error())
		}
		if bytes.Equal(oldValue, newValue) {
			continue
		}
		changed = append(changed, key)
		before[key] = oldValue
		after[key] = newValue
	}
	if len(changed) == 0 {
		return nil
	}
	if s.core == nil {
		if err := s.saveLocked(next); err != nil {
			return err
		}
		s.data = next
		return nil
	}
	rawState, err := json.Marshal(next)
	if err != nil {
		return err
	}
	event := platformSettingsUpdateEventV1{
		Version: 1, Keys: append([]string(nil), changed...), Before: before, After: after,
		ExpectedRevision: s.revision, NewRevision: s.revision + 1,
		OldTradingControlGeneration: s.data.TradingControlGeneration,
		NewTradingControlGeneration: next.TradingControlGeneration,
	}
	rawEvent, err := json.Marshal(event)
	if err != nil {
		return err
	}
	input := corestore.EventInput{
		ScopeKey:    stateio.DaemonStateScope,
		EventKey:    stateio.CoreEventKey(coreEventPlatformSettings, at, rawEvent, int(event.NewRevision)),
		Type:        coreEventPlatformSettings,
		Action:      coreEventActionUpdate,
		Origin:      normalizedWriteOrigin(origin),
		OccurredAt:  at,
		PayloadJSON: rawEvent,
	}
	saved, _, err := s.core.CompareAndSwapStateDocumentWithEvents(ctx, corestore.StateDocumentCAS{
		ScopeKey: stateio.DaemonStateScope, Kind: stateKindPlatformSettings,
		ExpectedRevision: s.revision, JSON: rawState,
	}, []corestore.EventInput{input})
	if err != nil {
		return fmt.Errorf("persist platform settings and audit event in SQLite: %w", err)
	}
	s.revision = saved.Revision
	s.data = next
	return nil
}

func (s *platformSettingsStore) saveLocked(next settingsdoc.Data) error {
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if s.core != nil {
		saved, err := s.core.CompareAndSwapStateDocument(context.Background(), corestore.StateDocumentCAS{
			ScopeKey: stateio.DaemonStateScope, Kind: stateKindPlatformSettings,
			ExpectedRevision: s.revision, JSON: raw,
		})
		if err != nil {
			return fmt.Errorf("persist platform settings in SQLite: %w", err)
		}
		s.revision = saved.Revision
		return nil
	}
	// This branch exists only for legacy importer/unit-test constructors.
	pretty, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return err
	}
	return stateio.WritePrivateStateAtomic(s.path, append(pretty, '\n'))
}

func (s *Server) handleSettingsGet() (*rpc.PlatformSettings, error) {
	health := s.handleStatusHealth()
	out := s.platformSettingsSnapshot(&platformSettingsObserved{
		DataQuality:     health.DataQuality,
		MarketDataReady: platformHealthMarketDataReady(health),
		ObservedAt:      s.orderNow(),
	})
	return &out, nil
}

func (s *Server) handleSettingsUpdate(ctx context.Context, req *rpc.Request) (*rpc.PlatformSettings, error) {
	if len(bytes.TrimSpace(req.Params)) == 0 {
		return nil, errBadRequest("settings patch body is required")
	}
	var patch map[string]json.RawMessage
	if err := json.Unmarshal(req.Params, &patch); err != nil {
		return nil, errBadRequest("decode settings patch: " + err.Error())
	}
	origin := ""
	if raw, ok := patch["origin"]; ok {
		delete(patch, "origin")
		if err := json.Unmarshal(raw, &origin); err != nil {
			return nil, errBadRequest("decode settings origin: " + err.Error())
		}
	}
	if len(patch) == 0 {
		health := s.handleStatusHealth()
		out := s.platformSettingsSnapshot(&platformSettingsObserved{
			DataQuality:     health.DataQuality,
			MarketDataReady: platformHealthMarketDataReady(health),
			ObservedAt:      s.orderNow(),
		})
		return &out, nil
	}
	if err := s.applyPlatformSettingsPatch(ctx, patch, origin); err != nil {
		return nil, err
	}
	health := s.handleStatusHealth()
	out := s.platformSettingsSnapshot(&platformSettingsObserved{
		DataQuality:     health.DataQuality,
		MarketDataReady: platformHealthMarketDataReady(health),
		ObservedAt:      s.orderNow(),
	})
	return &out, nil
}

func (s *Server) applyPlatformSettingsPatch(ctx context.Context, patch map[string]json.RawMessage, origin string) error {
	flat, err := settingsdoc.Flatten(patch)
	if err != nil {
		return errBadRequest(err.Error())
	}
	specs := settingsdoc.Keys()
	for _, key := range slices.Sorted(maps.Keys(flat)) {
		if err := settingsOriginRefusal(specs[key], origin); err != nil {
			return err
		}
	}
	keys := make([]string, 0, len(flat))
	for key := range flat {
		keys = append(keys, key)
	}
	return s.policies.platformSettings.updateWithAudit(ctx, s.orderNow(), origin, keys, func(next *settingsdoc.Data) error {
		for key, raw := range flat {
			if err := settingsdoc.Apply(next, key, raw); err != nil {
				return errBadRequest(err.Error())
			}
		}
		return nil
	})
}

// settingsOriginRefusal judges one key's class against the write's origin,
// deny by default (internal-docs/design/strategy-register.md, "Settings:
// classes the daemon enforces"). Safety keys, the freeze and TWS order
// control, are terminal-only in every mode: a paired device is a human
// broker-write origin, but it is not authorized to change the controls that
// govern later writes. The owner's keys (the protection control, the
// collection off switches and the preferences) take a human terminal or the
// owner's paired device; an agent or a missing origin is refused. Collection
// keys govern market-data reads only and take any origin.
func settingsOriginRefusal(spec rpc.SettingsKeySpec, origin string) error {
	switch spec.Class {
	case rpc.SettingsClassCollection:
		return nil
	case rpc.SettingsClassOwner:
		if origin == rpc.OrderOriginHumanTTY || origin == rpc.OrderOriginPairedDevice {
			return nil
		}
		return errBadRequest(spec.Key + " is the owner's setting: change it from an interactive human terminal or the paired console; an agent may change only the collection settings (chains.recorder.symbols)")
	default:
		if origin == rpc.OrderOriginHumanTTY {
			return nil
		}
		return errBadRequest("trading safety settings are terminal-only; use an interactive human terminal to change the freeze")
	}
}

func (s *Server) platformSettingsSnapshot(observed *platformSettingsObserved) rpc.PlatformSettings {
	data := s.policies.platformSettings.snapshot()
	autoTrade := config.AutoTrade{}.WithDefaults()
	if s.cfg != nil {
		autoTrade = s.cfg.AutoTrade.WithDefaults()
	}
	status := s.currentTradingStatus()
	stockProtectionEnabled := true
	if data.Features.StockProtection.Enabled != nil {
		stockProtectionEnabled = *data.Features.StockProtection.Enabled
	}
	rulebookEnabled := true
	if data.Features.Rulebook.Enabled != nil {
		rulebookEnabled = *data.Features.Rulebook.Enabled
	}
	limits := s.orderLimitsInForce("")
	out := rpc.PlatformSettings{
		Kind:      "ibkr.platform_settings",
		CashSweep: s.platformCashSweepSettings(data),
		Display: rpc.PlatformDisplaySettings{
			DateFormat: settingsString(settingsdoc.DateFormat(data), rpc.SettingsAccessWrite, rpc.SettingsSourceRuntime, "calendar-date presentation only; timestamps and market-session authority are unchanged"),
		},
		Features: rpc.PlatformFeatureSettings{
			StockProtection: rpc.StockProtectionSettings{
				Enabled: rpc.SettingsBool{Value: stockProtectionEnabled, Access: rpc.SettingsAccessWrite, Source: rpc.SettingsSourceRuntime},
			},
			Rulebook: rpc.RulebookSettings{
				Enabled: rpc.SettingsBool{Value: rulebookEnabled, Access: rpc.SettingsAccessWrite, Source: rpc.SettingsSourceRuntime},
				EarningsOverrides: rpc.SettingsStringMap{Value: data.Features.Rulebook.EarningsOverrides,
					Access: rpc.SettingsAccessWrite, Source: rpc.SettingsSourceRuntime,
					Reason: "SYMBOL to YYYY-MM-DD (optional Tamc/Tbmo); authoritative over fetched earnings for rules 6-8 and 20"},
			},
		},
		Trading: rpc.PlatformTradingSettings{
			Freeze:               settingsBool(s.tradingFrozen(), rpc.SettingsAccessWrite, rpc.SettingsSourceRuntime, "runtime brake: true blocks new broker writes; cancels stay allowed"),
			Mode:                 settingsString(status.Mode, rpc.SettingsAccessRead, rpc.SettingsSourceConfig, `set [trading].mode in config.toml to "disabled", "paper", or "live"`),
			Account:              settingsString(status.Account, rpc.SettingsAccessRead, rpc.SettingsSourceConfig, "set [gateway].account in config.toml"),
			Endpoint:             settingsString(status.Endpoint, rpc.SettingsAccessRead, rpc.SettingsSourceObserved, "observed from daemon gateway discovery/config"),
			ClientID:             settingsInt(status.ClientID, rpc.SettingsAccessRead, rpc.SettingsSourceConfig, "set [gateway].client_id in config.toml"),
			MCPTrading:           settingsString(status.MCPTrading, rpc.SettingsAccessRead, rpc.SettingsSourceBuild, "no MCP tool sends, changes or cancels an order; an assistant can stage one for you to transmit in TWS"),
			LiveOverride:         settingsString(status.LiveOverride, rpc.SettingsAccessRead, rpc.SettingsSourceConfig, `computed from [trading].mode and active blockers; "ready" only on an unblocked live route`),
			BuildWritesAvailable: settingsBool(orderWritesAvailable, rpc.SettingsAccessRead, rpc.SettingsSourceBuild, "controlled by the Canary build"),
			Limits:               tradingLimitSettingsFrom(limits),
			TWSOrderControl:      s.twsOrderControlSettings(status.Mode),
		},
		AutoTrade: rpc.PlatformAutoTradeSettings{
			ProposalsEnabled: settingsBool(autoTrade.ProposalsEnabledResolved(), rpc.SettingsAccessRead, rpc.SettingsSourceConfig, "set [auto_trade].proposals_enabled in config.toml"),
			FastPathEnabled:  settingsBool(autoTrade.FastPathEnabledResolved(), rpc.SettingsAccessRead, rpc.SettingsSourceConfig, "set [auto_trade].fast_path_enabled in config.toml"),
			PolicyFile:       settingsString(autoTrade.PolicyFile, rpc.SettingsAccessRead, rpc.SettingsSourceConfig, "set [auto_trade].policy_file in config.toml"),
			HotReload:        settingsBool(autoTrade.HotReloadEnabled(), rpc.SettingsAccessRead, rpc.SettingsSourceConfig, "set [auto_trade].hot_reload in config.toml"),
			ReloadInterval:   settingsString(autoTrade.ReloadIntervalDuration().String(), rpc.SettingsAccessRead, rpc.SettingsSourceConfig, "set [auto_trade].reload_interval in config.toml"),
			ProposalCadence:  settingsString(autoTrade.ProposalCadenceDuration().String(), rpc.SettingsAccessRead, rpc.SettingsSourceConfig, "set [auto_trade].proposal_cadence in config.toml"),
		},
		Regime: rpc.PlatformRegimeSettings{
			Journal: rpc.RegimeJournalSettings{
				Enabled: settingsBool(settingsdoc.RegimeJournalEnabled(data), rpc.SettingsAccessWrite, rpc.SettingsSourceRuntime, "forward regime decision-event collection in daemon.db (calibration corpus); safe to disable"),
			},
		},
		Stress: rpc.PlatformStressSettings{
			Journal: rpc.StressJournalSettings{
				Enabled: settingsBool(settingsdoc.StressJournalEnabled(data), rpc.SettingsAccessWrite, rpc.SettingsSourceRuntime, "forward portfolio-stress decision-event collection in daemon.db (calibration corpus); safe to disable"),
			},
		},
		Chains: chainRecorderPlatformSettings(data),
		History: rpc.PlatformHistorySettings{
			Rotation: rpc.HistoryRotationSettings{
				Enabled:       settingsBool(false, rpc.SettingsAccessRead, rpc.SettingsSourceBuild, "retired: daemon.db stores decision events directly and has no journal-rotation layer"),
				KeepRawMonths: settingsInt(0, rpc.SettingsAccessRead, rpc.SettingsSourceBuild, "retired with the legacy JSONL history-index rotation layer"),
			},
		},
		MarketData: rpc.PlatformMarketDataSetting{Quality: observedMarketDataQuality(observed)},
		Build: rpc.PlatformBuildSettings{
			Channel:                settingsString(buildChannel(), rpc.SettingsAccessRead, rpc.SettingsSourceBuild, "controlled by the Canary build"),
			TradingWritesAvailable: settingsBool(orderWritesAvailable, rpc.SettingsAccessRead, rpc.SettingsSourceBuild, "controlled by the Canary build"),
		},
		AsOf: s.orderNow(),
	}
	if orderWritesAvailable {
		out.Build.ExperimentalTradingNote = "experimental trading build; runtime limit overrides are writable only when [trading].mode is paper or live"
	} else {
		out.Build.ExperimentalTradingNote = "stable read-only build; trading limit edits are disabled"
	}
	return out
}

func buildChannel() string {
	if orderWritesAvailable {
		return "experimental-trading"
	}
	return "stable"
}

func settingsBool(value bool, access, source, reason string) rpc.SettingsBool {
	return rpc.SettingsBool{Value: value, Access: access, Source: source, Reason: reason}
}

func settingsFloat(value float64, access, source, reason string) rpc.SettingsFloat {
	return rpc.SettingsFloat{Value: value, Access: access, Source: source, Reason: reason}
}

func settingsInt(value int, access, source, reason string) rpc.SettingsInt {
	return rpc.SettingsInt{Value: value, Access: access, Source: source, Reason: reason}
}

func settingsString(value, access, source, reason string) rpc.SettingsString {
	return rpc.SettingsString{Value: value, Access: access, Source: source, Reason: reason}
}

// tradingLimitSettingsFrom reports the order limits in force as read-only
// settings sourced from the policy: the notional field carries the cap in
// force and its reason says how it is bound.
func tradingLimitSettingsFrom(l risk.OrderLimitsInForce) rpc.TradingLimitSettings {
	reason := "risk-policy.toml [order_limits]: " + l.Summary
	optionUnset := slices.Contains(l.Missing, risk.OrderLimitsTable+"."+risk.OrderLimitMaxOptionContracts)
	options := settingsInt(l.MaxOptionContracts, rpc.SettingsAccessRead, rpc.SettingsSourcePolicy, reason)
	options.Unset = optionUnset
	bond := settingsInt(l.MaxBondMaturityYears, rpc.SettingsAccessRead, rpc.SettingsSourcePolicy, reason)
	bond.Unset = l.BondMaturityUnset
	return rpc.TradingLimitSettings{
		MaxNotional:           settingsFloat(l.CapBase, rpc.SettingsAccessRead, rpc.SettingsSourcePolicy, reason),
		MaxOptionContracts:    options,
		AllowStockShort:       settingsBool(l.AllowStockShort, rpc.SettingsAccessRead, rpc.SettingsSourcePolicy, reason),
		AllowOptionSellToOpen: settingsBool(l.AllowOptionSellToOpen, rpc.SettingsAccessRead, rpc.SettingsSourcePolicy, reason),
		MaxBondMaturityYears:  bond,
	}
}

func (s *Server) effectiveTradingControlSnapshot() (config.Trading, uint64) {
	tr := config.Trading{}.WithDefaults()
	if s == nil {
		return tr, 0
	}
	if s.cfg != nil {
		tr = s.cfg.Trading.WithDefaults()
	}
	return s.policies.platformSettings.tradingControlSnapshot(tr)
}

//lint:ignore U1000 Used by the trading-tagged physical write guard.
func (s *Server) lockEffectiveTradingControlSnapshot() (config.Trading, uint64, bool, func()) {
	tr := config.Trading{}.WithDefaults()
	if s == nil {
		return tr, 0, false, func() {}
	}
	if s.cfg != nil {
		tr = s.cfg.Trading.WithDefaults()
	}
	return s.policies.platformSettings.lockTradingControlSnapshot(tr)
}

func (s *Server) effectiveTradingConfig() config.Trading {
	tr, _ := s.effectiveTradingControlSnapshot()
	return tr
}

func (s *Server) stockProtectionEnabled() bool {
	data := s.policies.platformSettings.snapshot()
	if data.Features.StockProtection.Enabled == nil {
		return true
	}
	return *data.Features.StockProtection.Enabled
}

// tradingFrozen reports the runtime trading brake. Default (unset/null) is
// not frozen; only an explicit trading.freeze=true engages it.
func (s *Server) tradingFrozen() bool {
	if s == nil {
		return false
	}
	data := s.policies.platformSettings.snapshot()
	return data.Trading.Freeze != nil && *data.Trading.Freeze
}

type platformSettingsObserved struct {
	Quotes          map[string]rpc.Quote
	DataQuality     []rpc.DataQualityHealth
	MarketDataReady bool
	ObservedAt      time.Time
}

func platformHealthMarketDataReady(health *rpc.HealthResult) bool {
	if health == nil {
		return false
	}
	for _, subsystem := range health.Subsystems {
		if subsystem.Name == "quote" && subsystem.Status == "ready" {
			return true
		}
	}
	return false
}

func observedMarketDataQuality(observed *platformSettingsObserved) rpc.PlatformMarketDataQuality {
	out := rpc.PlatformMarketDataQuality{
		Status:  "unknown",
		Summary: "no observed market-data snapshot yet",
		Access:  rpc.SettingsAccessRead,
		Source:  rpc.SettingsSourceObserved,
		Reason:  "observed from quote, position, chain, and status surfaces; entitlements are never stored",
	}
	if observed == nil {
		return out
	}
	out.DataQuality = append([]rpc.DataQualityHealth(nil), observed.DataQuality...)
	out.ObservedAt = observed.ObservedAt
	counts := map[string]int{}
	for _, q := range observed.Quotes {
		key := strings.TrimSpace(q.DataType)
		if key == "" {
			key = rpc.MarketDataLive
		}
		counts[key]++
	}
	if len(counts) > 0 {
		out.QuoteCounts = counts
	}
	switch {
	case len(out.DataQuality) > 0:
		out.Status = "degraded"
		out.Summary = "observed decision surfaces report degraded data quality"
	case len(counts) == 0 && observed.MarketDataReady:
		out.Status = "ok"
		out.Summary = "a recent successful quote confirms the market-data path"
	case len(counts) == 0:
		out.Status = "unknown"
		out.Summary = "no quote feed state observed yet"
	case counts[rpc.MarketDataDelayed] > 0 || counts[rpc.MarketDataDelayedFrozen] > 0:
		out.Status = "delayed"
		out.Summary = "one or more observed quotes are delayed"
	default:
		out.Status = "ok"
		out.Summary = "observed quotes look live or usable"
	}
	return out
}
