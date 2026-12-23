#!/usr/bin/env node
// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

import { withRegimeInsights } from "../internal/app/web/test/regime-insight-fixture.mjs";
import { withEdgeLearning } from "../internal/app/web/test/edge-learning-fixture.mjs";
import { marketTapeFixture } from "../internal/app/web/test/market-tape-fixture.mjs";
import { lendingFixture, lendingPositionFixture } from "../internal/app/web/test/lending-fixture.mjs";

import { readdir, readFile } from "node:fs/promises";
import { extname, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { createPairingSession, launchBrowser, loadPlaywright, parseArgs } from "./lib-app-browser.mjs";
import { runReadOnlyAppSmoke } from "./lib-app-read-only-smoke.mjs";

const args = parseArgs(process.argv.slice(2));
const baseURL = trimRight(args["base-url"] || "http://127.0.0.1:8765", "/");
const pairPublicURL = trimRight(args["pair-public-url"] || baseURL, "/");
const browserName = args.browser || "chromium";
const channel = args.channel || process.env.PLAYWRIGHT_CHANNEL || "";
const noNotification = args["no-notification"] !== "false";
const noWebCrypto = args["no-webcrypto"] === "true";
const mobile = args.mobile !== "false";
const round4Synthetic = args["round4-synthetic"] === "true";
const readOnly = args["read-only"] === "true";
const staleStressDomainCopyPattern = /\b(?:canary (?:snapshot|driver|drivers|trigger|market read|portfolio snapshot)|defensive canary action|canary as a market signal)\b/i;

const playwright = loadPlaywright("app-browser-smoke");

if (!playwright[browserName]) {
  console.error(`app-browser-smoke: unknown browser ${browserName}`);
  process.exit(2);
}

if (round4Synthetic && readOnly) {
  console.error("app-browser-smoke: --round4-synthetic and --read-only are mutually exclusive");
  process.exit(2);
}

if (round4Synthetic) {
  await runRound4SyntheticSmoke();
  process.exit(0);
}

const launchOptions = { headless: true };
if (channel) {
  launchOptions.channel = channel;
}

if (readOnly) {
  await runReadOnlyAppSmoke({
    assetRoot: args["asset-root"] || "",
    baseURL,
    browserName,
    browserType: playwright[browserName],
    canaryBin: args["canary-bin"] || "",
    expectedCommit: args["expected-commit"] || "",
    launchOptions,
    mobile,
    requireReady: args["require-ready"] === "true",
  });
  process.exit(0);
}

const pairing = await createPairingSession(baseURL, pairPublicURL);

async function runLendingSmoke(page, fixture, screenshotPath, positions) {
  await page.locator("#lendingIncome > summary").click();
  await page.waitForFunction(() => document.querySelectorAll(".lending-fee").length === 1);
  await page.locator(".lending-fee > summary").first().click();
  await page.locator(".lending-fee > summary").first().focus();
  await page.evaluate(async () => {
    const { state } = await import("/state.js");
    const { renderFinancing } = await import("/financing.js");
    renderFinancing(state.edgeResult.account.financing);
  });
  if (!await page.locator(".lending-fee").first().evaluate((node) => node.open && node.firstElementChild === document.activeElement)) throw new Error("fee refresh lost disclosure/focus");
  await page.locator("#lendingFeesMore").click();
  await page.waitForFunction(() => document.querySelectorAll(".lending-fee").length === 2);
  if (await page.locator("#lendingIncomeValue").textContent() !== "+$4.20") throw new Error("pagination changed full lending total");
  await page.locator("#accountPrivacyToggle").click();
  if (/\$18,000|\$2\.10|\$4\.20/.test(await page.locator("#lendingIncome").textContent())) throw new Error("lending income privacy leak");
  await page.locator("#accountPrivacyToggle").click();
  for (const width of [320, 360, 768]) {
    await page.setViewportSize({ width, height: 900 });
    if (await page.evaluate(() => document.documentElement.scrollWidth > document.documentElement.clientWidth)) throw new Error(`lending overflow at ${width}px`);
  }
  if (screenshotPath) await page.locator(".edge-account").screenshot({ path: screenshotPath });
  const states = await page.evaluate(async () => {
    const { state } = await import("/state.js");
    const { renderFinancing } = await import("/financing.js");
    const original = state.edgeResult.account.financing;
    const native = { ...original, earned_base: undefined, known_earned_base: undefined, reason: "base_conversion_unavailable" };
    renderFinancing(native);
    const missingFX = document.getElementById("lendingIncomeCoverage").textContent;
    renderFinancing({ ...native, state: "partial", covered_days: 1 });
    const partial = document.getElementById("lendingIncomeLabel").textContent;
    renderFinancing({ ...original, state: "unavailable", earned_base: undefined, known_earned_base: undefined, native: [], covered_days: 0, fee_count: 0 });
    const missing = document.getElementById("lendingIncomeValue").textContent;
    renderFinancing({ ...original, earned_base: 0, known_earned_base: 0, fee_count: 0, native: [] });
    const zero = document.getElementById("lendingIncomeValue").textContent;
    renderFinancing(original);
    return { missingFX, partial, missing, zero };
  });
  if (!states.missingFX.includes("Base conversion unavailable") || !states.partial.includes("partial period") || states.missing !== "Unavailable" || !states.zero.includes("0.00")) throw new Error("lending evidence states collapsed into a number");
  await page.locator("#tabPositions").click();
  await page.evaluate((positions) => {
    globalThis.__canarySmoke.applySnapshotPatch({ positions });
  }, positions);
  if (!(await page.locator(".lending-position-label").textContent()).includes("60 shares lent")) throw new Error("dated loan badge missing");
  await page.locator('[data-position-select="SYNTH-LEND"]').click();
  await page.locator('[data-lending-con-id="900901"]').click();
  await page.waitForFunction(() => document.getElementById("lendingFeesTitle").textContent.includes("SYNTH-LEND"));
  if (!await page.locator("#lendingFeesAll").isVisible()) throw new Error("exact contract fee route missing");
  await page.locator("#lendingFeesAll").click();
  await page.waitForFunction(() => document.getElementById("lendingFeesTitle").textContent === "Earned fee history");
  await page.setViewportSize({ width: 591, height: 844 });
}

async function runRound4SyntheticSmoke() {
  // WebKit stores but does not attach cookies to an intercepted `.invalid`
  // origin. Use a fully intercepted, non-listening loopback origin so the
  // synthetic auth exercise matches Canary's actual HTTP cookie context.
  const syntheticOrigin = "http://127.0.0.1:19876";
  const syntheticURL = `${syntheticOrigin}/?pair=expired-synthetic&nonce=synthetic-nonce&remote=synthetic-route`;
  const staticRoot = resolve(fileURLToPath(new URL("../internal/app/web/", import.meta.url)));
  const staticTypes = { ".css": "text/css", ".html": "text/html", ".js": "text/javascript", ".json": "application/json", ".webmanifest": "application/manifest+json" };
  const launchedSynthetic = await launchBrowser(playwright[browserName], browserName, { headless: true, ...(channel ? { channel } : {}) });
  const browser = launchedSynthetic.browser;
  const mutationRequests = [];
  let bootstrapRequests = 0;
  let deviceCookieRecoveries = 0;
  let deviceRecoveryRequired = false;
  let syntheticNewerMajor = false;
  let deviceRecoveryObservation = null;
  let successfulPairings = 0;
  let pairingAttempts = 0;
  let edgeReads = 0;
  const syntheticLending = lendingFixture();
  Object.assign(syntheticLending.summary, { from: "2025-08-25T00:00:00Z", to: "2026-08-24T00:00:00Z", base_currency: "USD", earned_base: 4.2, known_earned_base: 4.2, expected_days: 364, covered_days: 364 });
  syntheticLending.fees.forEach((row, i) => { row.value_date = `2026-08-${24-i}T00:00:00Z`; row.start_date = "2026-08-23T00:00:00Z"; row.base_amount = row.net_fee; row.fx_rate_to_base = 1; });
  const externalRequests = [];
  let attention = {
    unread_count: 1,
    high_water_seq: 4,
    read_through_seq: 2,
    unread_refs: [
      { display_id: "alert-0123456789abcdef", source: "canary", kind: "portfolio_risk" },
    ],
  };
  const now = new Date().toISOString();
  const freshUntil = new Date(Date.now() + 10 * 60_000).toISOString();
  const earlier = new Date(Date.now() - 60_000).toISOString();
  const alertSource = (source) => ({ source, status: "current", reason: "authoritative", evidence_health: "current", input_as_of: now, observed_at: now, evidence_as_of: now, fresh_until: freshUntil, covered: true });
  const alertOccurrence = (value) => ({
    display_id: value.display_id, source: value.source, kind: value.kind,
    presentation_code: value.presentation_code, title: value.title, body: value.body,
    state: value.state, severity: value.severity, evidence_health: "current", destination: "alerts",
    evidence_as_of: now, state_changed_at: now, first_seen_at: earlier, last_seen_at: now,
    ended_at: value.ended_at, end_reason: value.end_reason, attention_seq: value.attention_seq,
    disposition: "push_service_accepted",
  });
  let alerts = {
    schema_version: "alerts-v1", version: "alert-delivery-v4", initialized: true, generation: 1,
    as_of: now, current_state: "active",
    coverage: { state: "complete", freshness: "current", as_of: now, expected_sources: ["canary", "governance"], covered_sources: ["canary", "governance"] },
    sources: [alertSource("canary"), alertSource("governance")],
    occurrences: [
      alertOccurrence({ display_id: "alert-0123456789abcdef", source: "canary", kind: "portfolio_risk", presentation_code: "portfolio_stress", title: "Synthetic watch", body: "Review the current Canary alert.", state: "open", severity: "watch", ended_at: null, end_reason: null, attention_seq: 3 }),
    ],
    attention,
    delivery_health: { state: "healthy", class: "", updated_at: now, last_push_service_acceptance_at: now },
    push_delivery: {
      last_sent: { at: now, kind: "alert", class: "push_service_accepted", http_status: 201, accepted: true },
      last_alert_sent_at: now, silent_since: now,
      last_displayed: { at: now, kind: "alert", device: "iPhone" }, last_opened: null, witnessed: true,
      intake_rejected_since: null, subscription_expired_at: null, active_subscriptions: 1,
    },
  };
  const readyInput = { status: "ok", as_of: now };
  const syntheticSettings = {
    kind: "ibkr.platform_settings",
    as_of: now,
    display: { date_format: { value: "us_weekday", access: "write", source: "runtime" } },
    features: { stock_protection: { enabled: { value: true, access: "write", source: "runtime" } } },
    trading: {}, market_data: { quality: {} }, build: { channel: { value: "stable" } }, auto_trade: {},
  };
  const syntheticEdge = {
    schema_version: "canary-edge-v3",
    state: "current",
    as_of: now,
    window: "365d",
    horizon_sessions: 20,
    automatic_horizon: true,
    horizon_selection: { mode: "automatic", reason: "longest_adequately_covered", eligible_changes: 15, scored_changes: 7, coverage_pct: 46.6666666667, largest_action_sample: 3, minimum_sample: 3, minimum_coverage_pct: 25, adequate: true },
    headline: "Long adds: -453.00 USD price impact across 3 of 3 changes at 20 sessions; median -151.00 USD.",
    market_context: [
      { key: "spy", label: "S&P 500 proxy (SPY)", kind: "market_proxy", sample_count: 3, median_change_pct: 2.1 },
      { key: "qqq", label: "Nasdaq-100 proxy (QQQ)", kind: "market_proxy", sample_count: 3, median_change_pct: 3.2 },
      { key: "dia", label: "Dow proxy (DIA)", kind: "market_proxy", sample_count: 3, median_change_pct: 1.4 },
      { key: "vix", label: "CBOE VIX", kind: "volatility_index", sample_count: 3, median_change_pct: -8.5, median_change_points: -1.7 },
    ],
    market_context_missing: [],
    account: {
      base_currency: "USD",
      requested_from: "2025-08-25T00:00:00Z",
      actual_from: "2025-08-25T00:00:00Z",
      actual_to: "2026-08-24T00:00:00Z",
      starting_equity_base: 100000,
      ending_equity_base: 112500,
      external_flows_base: 10000,
      profit_loss_base: 2500,
      definition: "Ending equity − starting equity − statement-confirmed external flows.",
      financing: syntheticLending.summary,
    },
    action_rollups: [
      { action: "open", horizons: [{ sessions: 1, sample_count: 5, total_base: -39.5, median_base: -11 }, { sessions: 5, sample_count: 1, total_base: 14.5, median_base: 14.5 }, { sessions: 20, sample_count: 1, total_base: 24.5, median_base: 24.5 }] },
      { action: "add", horizons: [{ sessions: 1, sample_count: 3, total_base: -48, median_base: -16 }, { sessions: 5, sample_count: 3, total_base: -228, median_base: -76 }, { sessions: 20, sample_count: 3, total_base: -453, median_base: -151 }] },
      { action: "trim", horizons: [{ sessions: 1, sample_count: 2, total_base: 48, median_base: 24 }, { sessions: 5, sample_count: 2, total_base: 308, median_base: 154 }, { sessions: 20, sample_count: 2, total_base: 598, median_base: 299 }] },
      { action: "exit", horizons: [{ sessions: 1, sample_count: 5, total_base: 175, median_base: 39 }, { sessions: 5, sample_count: 5, total_base: 455, median_base: 79 }, { sessions: 20, sample_count: 1, total_base: 49, median_base: 49 }] },
    ],
    findings: [
      { change_id: "change_d189acf9efd2dfe8cf5f69fa", symbol: "GAMMA", action: "add", direction: "long", executed_at: "2025-11-10T15:00:00Z", horizon_sessions: 20, decision_notional_base: 825, decision_impact_base: -151, decision_impact_pct: -18.303030303030305 },
      { change_id: "change_5e36d28684e845ae516b45aa", symbol: "APEX", action: "trim", direction: "long", executed_at: "2026-03-02T15:00:00Z", horizon_sessions: 20, decision_notional_base: 3300, decision_impact_base: 299, decision_impact_pct: 9.06060606060606 },
      { change_id: "change_26831084647ab693cb83e3ab", symbol: "APEX", action: "add", direction: "long", executed_at: "2025-09-10T15:00:00Z", horizon_sessions: 20, decision_notional_base: 2100, decision_impact_base: -201, decision_impact_pct: -9.571428571428571 },
    ],
    options: {
      coverage: { execution_episodes: 3, opening_episodes: 1, opening_only_zero_episodes: 1, closing_episodes: 2, mixed_episodes: 0, unknown_episodes: 0, event_episodes: 0 },
      realized: {
        known_pnl_base: 40, positive_count: 1, negative_count: 1, flat_count: 0, complete_count: 2, partial_count: 0, unavailable_count: 0, total_count: 2, truncated: false,
        episodes: [
          { id: "option_exact_order", grouping: "exact_order", lifecycle: "closing", underlying: "APEX", activity_from: "2026-03-15T15:00:00Z", activity_to: "2026-03-15T15:01:00Z", realized_pnl_base: 90, pnl_status: "complete", missing_evidence: [], legs: [{ symbol: "APEX CALL", underlying: "APEX", expiry: "2026-09-18", strike: 100, put_call: "call" }, { symbol: "APEX PUT", underlying: "APEX", expiry: "2026-09-18", strike: 90, put_call: "put" }] },
          { id: "option_unlinked_loss", grouping: "unlinked_execution", lifecycle: "closing", underlying: "GAMMA", activity_from: "2026-04-20T15:00:00Z", activity_to: "2026-04-20T15:00:00Z", realized_pnl_base: -50, pnl_status: "complete", missing_evidence: [], legs: [{ symbol: "GAMMA PUT", underlying: "GAMMA", expiry: "2026-10-16", strike: 45, put_call: "put" }] },
        ],
      },
      open: {
        snapshot_date: "2026-08-24T00:00:00Z", known_pnl_base: -25, positive_count: 0, negative_count: 1, flat_count: 0, complete_count: 1, unavailable_count: 0, total_count: 1, truncated: false,
        positions: [{ id: "option_open_gamma", symbol: "GAMMA CALL", underlying: "GAMMA", snapshot_date: "2026-08-24T00:00:00Z", expiry: "2026-11-20", strike: 55, put_call: "call", open_pnl_base: -25, pnl_status: "complete", missing_evidence: [] }],
      },
    },
    coverage: {
      trade_changes: 17,
      eligible_changes: 15,
      scored_by_horizon: { 1: 13, 5: 10, 20: 7 },
      reason_counts: { intervening_change: 2 },
      present_sections: ["trades"],
      missing_sections: [],
    },
    method: {
      metric: "Decision price impact",
      counterfactual: "Leave the pre-trade position unchanged.",
      horizon_definition: "First, fifth, and twentieth available IBKR closes after execution.",
      headline_selection: "Most clean observations at the selected horizon; ties use open, add, trim, exit order.",
      finding_ranking: "Absolute decision impact percentage, then absolute base-currency impact, then opaque change ID.",
      materiality_gate: "Account-relative finding gates.",
      automatic_horizon: "Longest adequately covered horizon.",
      market_context: "Informational benchmark paths only.",
      account_definition: "Ending equity − starting equity − statement-confirmed external flows.",
      exclusions: "Distributions, financing, borrow, and market impact.",
      options_method: "Broker-reported realized episodes and the latest dated open-position P/L snapshot are separate.",
      no_causal_claim: true,
      no_predictive_claim: true,
      not_investment_advice: true,
    },
    fingerprint: "edge_synthetic_render",
    last_full_revalidation: now,
    not_execution: true,
  };
  withEdgeLearning(syntheticEdge);
  const syntheticEdgeChange = {
    id: "change_d189acf9efd2dfe8cf5f69fa",
    symbol: "GAMMA",
    asset_class: "etf",
    currency: "USD",
    action: "add",
    direction: "long",
    executed_at: "2025-11-10T15:00:00Z",
    delta_quantity: 15,
    position_before: 30,
    position_after: 45,
    execution_vwap: 55,
    multiplier: 1,
    direct_costs_base: 1,
    scores: [
      { sessions: 1, horizon_day: "2025-11-11T00:00:00Z", horizon_close: 54, horizon_fx: 1, decision_notional_base: 825, decision_impact_base: -16, decision_impact_pct: -1.9393939393939394 },
      { sessions: 5, horizon_day: "2025-11-15T00:00:00Z", horizon_close: 50, horizon_fx: 1, decision_notional_base: 825, decision_impact_base: -76, decision_impact_pct: -9.212121212121213 },
      { sessions: 20, horizon_day: "2025-11-30T00:00:00Z", horizon_close: 45, horizon_fx: 1, decision_notional_base: 825, decision_impact_base: -151, decision_impact_pct: -18.303030303030305 },
    ],
  };
  const syntheticEdgeOption = {
    id: "option_exact_order",
    kind: "realized_episode",
    episode: {
      id: "option_exact_order", grouping: "exact_order", lifecycle: "closing", underlying: "APEX", activity_from: "2026-03-15T15:00:00Z", activity_to: "2026-03-15T15:01:00Z",
      realized_pnl_base: 90, pnl_status: "complete", missing_evidence: [],
      legs: [
        { id: "option-leg_call", symbol: "APEX CALL", underlying: "APEX", expiry: "2026-09-18", strike: 100, put_call: "call", multiplier: 100, side: "sell", open_close: "closing", quantity: 1, execution_price: 3, currency: "USD", realized_pnl_base: 120, direct_costs_base: 1, missing_evidence: [] },
        { id: "option-leg_put", symbol: "APEX PUT", underlying: "APEX", expiry: "2026-09-18", strike: 90, put_call: "put", multiplier: 100, side: "buy", open_close: "closing", quantity: 1, execution_price: 2, currency: "USD", realized_pnl_base: -30, direct_costs_base: 1, missing_evidence: [] },
      ],
    },
  };
  const bootstrap = {
    auth: { authenticated: true },
    alert_settings: { mode: "watch_and_act" },
    alerts,
    settings: syntheticSettings,
    vapid_public_key: "",
    snapshot: {
      account: {},
      positions: {
        stocks: [], options: [], portfolio: {}, as_of: now,
        strategies: [{
          id: "strategy-synthetic-vertical", revision: 2, underlying: "SYN", kind: "vertical",
          source: "inferred", status: "current", units: 2, guaranteed_combo: true, actionable: true,
          position_fingerprint: "synthetic-position-fingerprint",
          legs: [
            { contract: { conid: 1101, symbol: "SYN", sec_type: "OPT", currency: "USD", expiry: "20260918", strike: 100, right: "C", trading_class: "SYN" }, quantity: 2, ratio: 1 },
            { contract: { conid: 1102, symbol: "SYN", sec_type: "OPT", currency: "USD", expiry: "20260918", strike: 105, right: "C", trading_class: "SYN" }, quantity: -2, ratio: -1 },
          ],
        }],
      },
      stress: { portfolio_fit: "low", portfolio: {}, fingerprint: { key: "synthetic-stress" } },
      brief: {
        as_of: now,
        brief_fingerprint: "sha256:synthetic-render",
        narrative: {
          overview: {
            assessment: [{ text: "Assessment incomplete. Portfolio risk: confirm inputs." }],
            attention: [{ runs: [{ text: "Capital", role: "watch", topic: "capital" }, { text: " · warn tier · shadow enforcement · observation time unavailable" }] }],
            context: [{ runs: [{ text: "Breadth · observed 17 Aug 16:00 UTC" }] }],
            coverage: [{ runs: [{ text: "Portfolio · unavailable: session P/L, attribution" }] }, { runs: [{ text: "Market · degraded: regime, dealer gamma" }] }],
          },
          lead: [{ text: "Synthetic desk ready.", role: "figure" }],
          review: [{ runs: [{ text: "Review synthetic process evidence.", role: "watch" }] }],
          ready: [{ runs: [{ text: "Act only on served synthetic evidence.", role: "act" }] }],
          coda: [{ text: "No account-derived data was loaded.", role: "" }],
        },
        review: { last_session: { session_date: "2026-08-17" }, rules: { status: "ok", pass: 10, watch: 0, act: 0, unknown: 0 } },
        ready: { stress: { severity: "watch" } },
      },
      trading: { mode: "paper", account: "SYNTHETIC-PAPER", can_preview: true, can_write: true },
      proposals: {},
      opportunities: {},
      sources: { nudges: { state: "current", updated_at: now, last_success_at: now } },
      nudges: {
        as_of: now,
        candidates: [{ title: "Synthetic process review", body: "Review the current process exception.", severity: "act", destination: "alerts" }],
        source_health: {
          aggregate: "degraded", policy: readyInput, reconciliation: readyInput, capital: readyInput,
          pins: readyInput, cadence: readyInput,
          confirmed_flow: { status: "ok", as_of: now },
        },
        context: { shadow: { count: 1 }, drawdown: { tier: "block", consumed_pct: 0 } },
        confirmed_flow_coverage: { coverage_from: earlier },
      },
      settings: syntheticSettings,
    },
  };
  bootstrap.snapshot.rules = {
    enabled: true, status: "degraded", as_of: now, policy_id: "synthetic-rulebook", policy_version: "2",
    rules: [
      { id: "long_option_loss", number: 13, title: "Long option loss limit", mode: "alert", status: "watch", observed: 48, threshold: 40, watch_threshold: 40, act_threshold: 60, unit: "% premium lost", evidence: "A long option has lost 48% of its premium; watch starts at 40%.", offenders: [{ symbol: "SYN", leg: "SYN synthetic option", note: "48% of premium lost." }] },
      { id: "concentration", number: 1, title: "Exposure to one underlying", mode: "alert", status: "unknown", observed: 17.3, threshold: 40, unit: "% NLV", evidence: "Exposure is incomplete because option delta is missing." },
      { id: "extrinsic_budget", number: 4, title: "Option time value at risk", mode: "alert", status: "unknown", evidence: "The underlying price needed to measure time value is missing." },
      { id: "hedge_integrity", number: 12, title: "Index protection size", mode: "alert", status: "unknown", evidence: "Protection size cannot be measured without option delta." },
      { id: "premium_position", number: 2, title: "Premium at risk in one option position", mode: "track", status: "act", observed: 12, observed_is_lower_bound: true, threshold: 10, watch_threshold: 5, act_threshold: 10, unit: "% NLV", evidence: "At least 12% of NLV is paid premium; some inputs are incomplete." },
      { id: "fx", number: 14, title: "Foreign-currency exposure", mode: "track", status: "info", evidence: "Foreign-currency exposure is above its tracking level." },
      { id: "cash", number: 3, title: "Premium budget", mode: "alert", status: "pass", observed: 12, threshold: 25, watch_threshold: 25, act_threshold: 35, regime_set: "calm", unit: "% NLV", evidence: "Option premium at risk is 12.0% of NLV, under the calm set's 25% budget." },
      { id: "expiry", number: 5, title: "Options nearing expiry", mode: "alert", status: "watch", observed: 2, threshold: 5, unit: "DTE", evidence: "An option has fewer days remaining than the reference threshold." },
      { id: "earnings_timing", number: 6, title: "Earnings timing", mode: "track", status: "not_evaluated", reason: "earnings_not_applicable", evidence: "Issuer earnings do not apply to the evaluated contracts.", exempt: [{ symbol: "SYN", note: "Broker-proven nonissuer." }] },
      { id: "earnings_short", number: 7, title: "Short options held through earnings", mode: "alert", status: "not_evaluated", reason: "earnings_not_applicable", evidence: "Issuer earnings do not apply to the evaluated contracts." },
      { id: "earnings_size", number: 8, title: "Position size near earnings", mode: "track", status: "pass", evidence: "No position exceeds the configured level." },
      { id: "divergence", number: 9, title: "Holding falls while the market rises", mode: "off", status: "not_evaluated", reason: "rule_off", evidence: "Turned off in the Rulebook policy." },
      { id: "winner", number: 10, title: "Large winner today", mode: "alert", status: "not_evaluated", reason: "pnl_unavailable", evidence: "Daily P/L is unavailable." },
      { id: "positive_risk", number: 11, title: "Positive day with urgent risks open", mode: "off", status: "not_evaluated", reason: "rule_off", evidence: "Turned off in the Rulebook policy." },
    ],
  };
  withRegimeInsights(bootstrap.snapshot, now);
  const context = await browser.newContext({
    viewport: { width: 390, height: 844 },
    isMobile: true,
    hasTouch: true,
    serviceWorkers: "block",
    // The render asserts US-formatted amounts. Chromium defaults to en-US;
    // WebKit takes the machine's locale and writes "US$" under a non-US one.
    locale: "en-US",
  });
  await context.addInitScript(() => {
    globalThis.__canarySmoke = { applySnapshotPatch: null };
    const nativeFetch = globalThis.fetch;
    globalThis.fetch = async (...args) => {
      const response = await nativeFetch(...args);
      const smoke = globalThis.__canarySmoke;
      if (smoke.holdNextBootstrap && new URL(String(args[0]), location.href).pathname === "/api/bootstrap") {
        smoke.holdNextBootstrap = false;
        await new Promise((resolve) => { smoke.releaseBootstrap = resolve; });
      }
      return response;
    };
    try { Object.defineProperty(globalThis, "Notification", { configurable: true, value: undefined }); } catch {}
    try { Object.defineProperty(globalThis, "EventSource", { configurable: true, value: undefined }); } catch {}
    try { Object.defineProperty(globalThis.crypto, "subtle", { configurable: true, value: undefined }); } catch {}
  });
  await context.route("**/*", async (route) => {
    const request = route.request();
    const requestURL = new URL(request.url());
    if (requestURL.origin !== syntheticOrigin) {
      externalRequests.push({ method: request.method(), origin: requestURL.origin, path: requestURL.pathname });
      return route.abort("blockedbyclient");
    }
    const requestPath = requestURL.pathname;
    const method = request.method();
    if (!['GET', 'HEAD'].includes(method)) {
      mutationRequests.push({ method, path: requestPath, body: request.postData() || "" });
    }
    const json = (body, status = 200) => route.fulfill({ status, contentType: "application/json", body: JSON.stringify(body) });
    if (method === "GET" && requestPath === "/api/bootstrap") {
      bootstrapRequests += 1;
      if (deviceRecoveryRequired) {
        // WebKit sends this cookie to a real loopback server, but hides it from
        // the Request exposed to a fulfilled route. The synthetic server uses
        // the context jar that the surrounding assertions also inspect.
        const cookieNames = new Set((await context.cookies(syntheticOrigin)).map((cookie) => cookie.name));
        deviceRecoveryObservation = {
          deviceCookieStored: cookieNames.has("ibkr_app_device"),
          sessionCookieStored: cookieNames.has("ibkr_app_session"),
        };
        if (!deviceRecoveryObservation.deviceCookieStored || deviceRecoveryObservation.sessionCookieStored) {
          return json({ error: "synthetic device-cookie recovery unavailable" }, 401);
        }
        await context.addCookies([{
          name: "ibkr_app_session",
          value: "synthetic-recovered-session",
          url: syntheticOrigin,
          httpOnly: true,
          sameSite: "Lax",
        }]);
        deviceCookieRecoveries += 1;
        deviceRecoveryRequired = false;
      }
      return json({ ...bootstrap, alerts });
    }
    if (method === "POST" && requestPath === "/api/pairing/complete") {
      pairingAttempts += 1;
      const body = request.postDataJSON();
      if (body.pairing_id === "expired-synthetic") {
        return json({ error: "synthetic pairing link expired" }, 410);
      }
      if (body.pairing_id === "fresh-synthetic" && body.nonce === "fresh-synthetic-nonce") {
        successfulPairings += 1;
        await context.addCookies([
          { name: "ibkr_app_device", value: "synthetic-device-cookie", url: syntheticOrigin, httpOnly: true, sameSite: "Lax" },
          { name: "ibkr_app_session", value: "synthetic-session", url: syntheticOrigin, httpOnly: true, sameSite: "Lax" },
        ]);
        return json({ device_id: "synthetic-device" });
      }
      return json({ error: "unexpected synthetic pairing request" }, 400);
    }
    if (method === "GET" && requestPath === "/api/alerts/attention") return json(attention);
    if (method === "GET" && requestPath === "/api/alerts") return json(alerts);
    if (method === "GET" && requestPath === "/api/market-tape") return json(marketTapeFixture());
    if (method === "GET" && requestPath === "/api/financing/fees") {
      if (requestURL.searchParams.get("fingerprint") !== syntheticLending.summary.fingerprint
        || requestURL.searchParams.get("from") !== "2025-08-25" || requestURL.searchParams.get("to") !== "2026-08-24") return json({ error: "stale synthetic lending period" }, 400);
      const conID = Number(requestURL.searchParams.get("con_id") || "0");
      const rows = conID && conID !== 900901 ? [] : syntheticLending.fees;
      const next = requestURL.searchParams.has("cursor");
      return json({ ...syntheticLending, con_id: conID, fees: rows.slice(next ? 1 : 0, next ? 2 : 1), filtered_count: rows.length, ...(rows.length && !next ? { next_cursor: "synthetic-page-2" } : {}) });
    }
    if (method === "GET" && requestPath === "/api/edge") {
      edgeReads += 1;
      const changeID = requestURL.searchParams.get("change");
      const optionID = requestURL.searchParams.get("option");
      if (changeID) {
        if (changeID !== syntheticEdgeChange.id || [...requestURL.searchParams.keys()].some((key) => key !== "change")) {
          return json({ error: "unexpected synthetic Edge detail query" }, 400);
        }
        return json({ ...syntheticEdge, change: syntheticEdgeChange });
      }
      if (optionID) {
        if (optionID !== syntheticEdgeOption.id || [...requestURL.searchParams.keys()].some((key) => key !== "option")) {
          return json({ error: "unexpected synthetic Edge option query" }, 400);
        }
        return json({ ...syntheticEdge, option: syntheticEdgeOption });
      }
      if ([...requestURL.searchParams.keys()].length !== 0) return json({ error: "Edge should use the automatic server review" }, 400);
      return json(syntheticEdge);
    }
    if (method === "GET" && requestPath === "/api/update" && syntheticNewerMajor) return json({
      schema_version: "app-update-v1",
      state: "current",
      current_version: "v3.0.2",
      latest_version: "v3.0.2",
      newer_major_version: "v4.0.0",
      available: false,
      checking: false,
      checked_at: now,
    });
    if (method === "GET" && requestPath === "/api/update") return json({
      schema_version: "app-update-v1",
      state: "available",
      current_version: "v3.0.1",
      latest_version: "v3.0.2",
      available: true,
      checking: false,
      checked_at: now,
    });
    if (method === "GET" && requestPath === "/api/orders/open") return json({
      as_of: now,
      orders: [{
        order_ref: "synthetic-order",
        symbol: "SYN",
        action: "SELL",
        quantity: 1,
        remaining: 1,
        order_type: "LMT",
        limit_price: 123.45,
        tif: "DAY",
        open: true,
        modify_eligible: false,
        cancel_eligible: false,
        lifecycle_state: "working",
      }],
    });
    if (method === "POST" && requestPath === "/api/strategies/preview") {
      const body = request.postDataJSON();
      if (body.strategy_id !== "strategy-synthetic-vertical" || body.expected_revision !== 2 || body.operation !== "close") {
        return json({ error: "unexpected synthetic strategy preview" }, 400);
      }
      return json({
        preview_token: "synthetic-strategy-preview-token",
        preview_token_scope: "strategy",
        token_minted: true,
        submit_eligible: true,
        executable: true,
        mode: "paper",
        account: "SYNTHETIC-PAPER",
        draft: {
          action: "SELL", order_type: "LMT", limit_price: 1.2, tif: "DAY", strategy: "group-close",
          contract: { symbol: "SYN", sec_type: "BAG", currency: "USD" },
          strategy_group: {
            strategy_id: "strategy-synthetic-vertical", strategy_revision: 2, operation: "close",
            units: 2, units_before: 2, units_after: 0, guaranteed_combo: true,
            legs: [
              { contract: { expiry: "20260918", strike: 100, right: "C" }, action: "SELL", quantity: 2, before: 2, after: 0 },
              { contract: { expiry: "20260918", strike: 105, right: "C" }, action: "BUY", quantity: 2, before: -2, after: 0 },
            ],
          },
        },
        notional_currency: "USD",
        what_if: { status: "accepted", available: true, margin: { commission: 1.15, commission_currency: "USD" } },
        as_of: now,
      });
    }
    if (method === "POST" && requestPath === "/api/alerts/attention/read") {
      const body = request.postDataJSON();
      if (Object.keys(body).length !== 1 || body.through_seq !== 4) return json({ error: "unexpected synthetic watermark" }, 400);
      attention = { unread_count: 0, high_water_seq: 4, read_through_seq: 4, unread_refs: [] };
      alerts = { ...alerts, generation: alerts.generation + 1, attention };
      return json(alerts);
    }
    if (!['GET', 'HEAD'].includes(method)) return json({ error: "synthetic mutation blocked" }, 503);
    if (requestPath.startsWith("/api/")) return json({});
    try {
      const relative = requestPath === "/" ? "index.html" : requestPath.slice(1);
      if (!/^[A-Za-z0-9._/-]+$/.test(relative) || relative.includes("..")) throw new Error("invalid path");
      let body;
      if (relative === "styles.css") {
        const stylesDir = resolve(staticRoot, "styles");
        const names = (await readdir(stylesDir)).filter((name) => name.endsWith(".css")).sort();
        const parts = await Promise.all(names.map((name) => readFile(resolve(stylesDir, name), "utf8")));
        body = Buffer.from(parts.join("\n"), "utf8");
      } else {
        body = await readFile(resolve(staticRoot, relative));
      }
      return route.fulfill({ status: 200, contentType: staticTypes[extname(relative)] || "application/octet-stream", body, headers: { "Cache-Control": "no-store" } });
    } catch {
      return route.fulfill({ status: 404, contentType: "text/plain", body: "not found" });
    }
  });
  const page = await context.newPage();
  const errors = [];
  const expectedPairingErrors = [];
  page.on("pageerror", (error) => errors.push(String(error?.message || error)));
  page.on("console", (message) => {
    if (message.type() !== "error") return;
    const text = message.text();
    const sourceURL = message.location()?.url || "";
    if (/Failed to load resource: the server responded with a status of 410/.test(text) && sourceURL.endsWith("/api/pairing/complete")) {
      expectedPairingErrors.push({ text, sourceURL });
      return;
    }
    errors.push(text);
  });
  try {
    await page.goto(syntheticURL, { waitUntil: "domcontentloaded" });
    await waitForAuthenticatedApp(page);
    await assertVisibleRenameContract(page);
    try {
      await page.waitForFunction(() => document.getElementById("alertUnreadBadge")?.textContent === "1", { timeout: 5000 });
    } catch (error) {
      throw new Error(`synthetic unread did not render: ${errors.join(" | ") || error.message}`);
    }
    const monitor = await page.evaluate(() => ({
      active: document.getElementById("tabMonitor")?.classList.contains("active"),
      badge: document.getElementById("alertUnreadBadge")?.textContent || "",
      label: document.getElementById("tabAlerts")?.getAttribute("aria-label") || "",
      route: location.pathname + location.search,
      remote: localStorage.getItem("ibkrRemoteRoute") || "",
      workspaceHeadings: [...document.querySelectorAll(".workspace-heading")].map((heading) => ({
        tab: heading.closest("[data-tab-panel]")?.getAttribute("data-tab-panel") || "",
        title: heading.querySelector("h2")?.textContent?.trim() || "",
      })),
    }));
    const initialViewport = page.viewportSize();
    await assertNoViewportOverflow(page);
    await page.setViewportSize(initialViewport);
    const rulesCard = await exerciseRulesCard(page);
    await page.locator("#stressRulesCard").click();
    const ruleTransition = await page.evaluate(async () => {
      const { renderRulesCard } = await import("/stress.js");
      const { state } = await import("/state.js");
      const original = state.snapshot.rules;
      const updated = structuredClone(original);
      const changed = updated.rules.find((rule) => rule.mode === "alert" && rule.status === "watch");
      const findRow = () => [...document.querySelectorAll("#stressRulesGrid .rules-row")].find((el) => el.dataset.ruleId === changed.id);
      const before = findRow();
      before.closest(".rules-group").open = true;
      before.open = true;
      before.querySelector("summary").focus();
      changed.status = "pass";
      renderRulesCard(updated);
      const after = findRow();
      const kept = after.open && after.closest(".rules-group").open && document.activeElement === after.querySelector("summary");
      renderRulesCard(original);
      return kept;
    });
    if (!ruleTransition) throw new Error("focused rule became inaccessible after moving from Watch to Pass");
    await page.locator("#rulesSheetClose").click();
    await page.locator("#regimeDetailToggle").click();
    const regimeDetail = await page.locator("#regimeIndicators").innerText();
    for (const expected of ["SPX · positioning context", "context_only for this snapshot", "0dte: short gamma", "1to7: unavailable", "term: long gamma", "richer downside protection", "positioning is unknown"]) {
      if (!regimeDetail.includes(expected)) throw new Error(`Regime detail lost ${expected}`);
    }
    if (await page.evaluate(() => document.documentElement.scrollWidth > document.documentElement.clientWidth)) throw new Error("Regime detail overflows mobile viewport");
    if (args["regime-screenshot"]) await page.locator("#regimeDetailPanel").screenshot({ path: args["regime-screenshot"] });
    await page.locator("#regimeDetailToggle").click();
    await page.waitForFunction(() => document.getElementById("updateAction")?.hidden === false, { timeout: 5000 });
    await page.locator("#marketTapePanel > summary").click();
    await page.waitForFunction(() => document.querySelectorAll("#marketTapePlots svg").length === 4);
    const tapeView = await page.locator("#marketTapeContent").innerText();
    if (!tapeView.includes("0.00%") || !tapeView.includes("QQQ reported volume")) throw new Error("Daily market tape lost observed values");
    if (!tapeView.includes("Price held; trend participation narrowed")) throw new Error("Daily market tape lost Canary's interpretation");
    await page.locator("#marketTapeSession").focus();
    await page.locator("#marketTapeSession").press("Home");
    if ((await page.locator("#marketTapeSelectedDate").innerText()).includes("23")) throw new Error("Tape session selector did not move");
    if (await page.evaluate(() => document.documentElement.scrollWidth > document.documentElement.clientWidth)) throw new Error("Market tape overflows mobile viewport");
    await page.locator("#marketTapePanel > summary").click();
    const update = await page.evaluate(() => {
      const button = document.getElementById("updateAction");
      const rect = button?.getBoundingClientRect();
      return {
        text: button?.textContent || "",
        enabled: button?.disabled === false,
        visible: Boolean(rect?.width && rect?.height),
        horizontal_overflow: document.documentElement.scrollWidth > document.documentElement.clientWidth,
      };
    });
    const attentionRead = page.waitForResponse((response) => (
      response.request().method() === "POST"
        && new URL(response.url()).pathname === "/api/alerts/attention/read"
    ), { timeout: 5000 });
    await page.locator("#tabAlerts").click();
    await attentionRead;
    await page.waitForFunction(() => (
      document.getElementById("alertsTab")?.hidden === false
        && document.getElementById("alertUnreadBadge")?.textContent === "1"
        && document.getElementById("alertUnreadBadge")?.hidden === false
    ), { timeout: 5000 });
    const alertsView = await page.evaluate(() => ({
      activeAlerts: document.getElementById("currentSignalList")?.textContent || "",
      authority: document.getElementById("alertAuthorityState")?.textContent || "",
      litTiles: document.querySelectorAll("#currentSignalList .alert-row.pd-tile--watch").length,
      authoritySeated: document.getElementById("lampTestDialog")?.contains(document.getElementById("alertAuthorityState")) === true,
    }));
    await page.locator("#settingsButton").click();
    const settings = await page.evaluate(() => ({
      modes: [...document.querySelectorAll("#alertSegments button")].map((button) => button.textContent.trim()),
      copy: document.querySelector(".settings-notification-card")?.textContent || "",
      pushState: document.getElementById("pushState")?.textContent || "",
      dateFormat: document.getElementById("dateFormatSelect")?.value || "",
      dateOptions: [...document.querySelectorAll("#dateFormatSelect option")].map((option) => option.value),
    }));
    if (edgeReads !== 0) throw new Error(`Edge detail loaded before the tab opened: ${edgeReads}`);
    const edgeRead = page.waitForResponse((response) => (
      response.request().method() === "GET"
        && new URL(response.url()).pathname === "/api/edge"
    ), { timeout: 5000 });
    await page.locator("#tabEdge").click();
    await edgeRead;
    await page.waitForFunction(() => document.getElementById("edgeResults")?.hidden === false, { timeout: 5000 });
    const edgeView = await page.evaluate(() => ({
      active: document.getElementById("edgeTab")?.hidden === false,
      status: document.getElementById("edgeStatus")?.textContent || "",
      account: document.getElementById("edgeAccountValue")?.textContent || "",
      headline: document.getElementById("edgeHeadline")?.textContent || "",
      learning: document.getElementById("edgeLearning")?.textContent || "",
      cycles: document.getElementById("edgeOptionCycles")?.textContent || "",
      matrixRows: document.querySelectorAll("#edgeMatrix .edge-matrix__row").length,
      findings: document.querySelectorAll("#edgeFindings .edge-finding").length,
      findingText: document.getElementById("edgeFindings")?.textContent || "",
      options: document.querySelectorAll("#edgeOptionList .edge-option-row").length,
      realizedOptions: document.querySelectorAll("#edgeOptionRealizedList .edge-option-row").length,
      openOptions: document.querySelectorAll("#edgeOptionOpenList .edge-option-row").length,
      optionText: document.getElementById("edgeOptionList")?.textContent || "",
      optionCoverage: document.getElementById("edgeOptionCoverage")?.textContent || "",
      methodCollapsed: document.getElementById("edgeMethod")?.open === false,
      explanationButtons: document.querySelectorAll("#edgeResults button.edge-finding, #edgeResults button.edge-option-row").length,
      explanationOnly: [...document.querySelectorAll("#edgeResults button")].every((button) => button.matches("button.edge-finding[type='button'], button.edge-option-row[type='button'], .lending-income button[type='button']")),
      controlsAbsent: !document.getElementById("edgeWindow") && !document.getElementById("edgeHorizon"),
      decisionFirst: (() => {
        const results = document.getElementById("edgeResults");
        const children = [...(results?.children || [])];
        return children.indexOf(results?.querySelector(".edge-impact")) < children.indexOf(results?.querySelector(".edge-account"));
      })(),
      horizontalOverflow: document.documentElement.scrollWidth > document.documentElement.clientWidth,
    }));
    if (!edgeView.learning.includes("Same decisions") || !edgeView.cycles.includes("SYN CALL")) throw new Error("Edge learning evidence did not render");
    if (args["edge-screenshot"]) {
      // Capture the production app from the same fully intercepted synthetic
      // fixture used by the assertions. Restore privacy and viewport afterwards.
      const screenshotViewport = page.viewportSize();
      await page.locator("#accountPrivacyToggle").click();
      await page.setViewportSize({ width: 821, height: 684 });
      await page.evaluate(() => new Promise((done) => requestAnimationFrame(() => requestAnimationFrame(done))));
      const edgeTop = Math.ceil((await page.locator("#edgeTab").boundingBox()).y);
      await page.setViewportSize({ width: 821, height: 684 + edgeTop });
      await page.screenshot({ path: args["edge-screenshot"], clip: { x: 0, y: edgeTop, width: 821, height: 684 }, animations: "disabled" });
      await page.setViewportSize(screenshotViewport);
      await page.locator("#accountPrivacyToggle").click();
    }
    await page.locator(".edge-analysis > summary").click();
    if (!await page.locator(".edge-analysis .edge-matrix-note").isVisible()) throw new Error("Horizon comparisons must show their different-samples qualification");
    await page.locator(".edge-analysis > summary").click();
    const edgeDetailRead = page.waitForResponse((response) => {
      if (response.request().method() !== "GET") return false;
      const url = new URL(response.url());
      return url.pathname === "/api/edge" && url.searchParams.get("change") === syntheticEdgeChange.id;
    }, { timeout: 5000 });
    await page.locator("#edgeFindings .edge-finding").first().click();
    await edgeDetailRead;
    await page.waitForFunction(() => document.getElementById("edgeChangePanel")?.hidden === false, { timeout: 5000 });
    await page.locator("#accountPrivacyToggle").click();
    const edgeDetailView = await page.evaluate(() => ({
      title: document.getElementById("edgeChangeTitle")?.textContent || "",
      summary: document.getElementById("edgeChangeSummary")?.textContent || "",
      scoreCount: document.querySelectorAll("#edgeChangeScores .edge-change-score").length,
      scores: document.getElementById("edgeChangeScores")?.textContent || "",
      expanded: document.querySelector("#edgeFindings .edge-finding")?.getAttribute("aria-expanded") || "",
      horizontalOverflow: document.documentElement.scrollWidth > document.documentElement.clientWidth,
    }));
    const edgeOptionRead = page.waitForResponse((response) => {
      if (response.request().method() !== "GET") return false;
      const url = new URL(response.url());
      return url.pathname === "/api/edge" && url.searchParams.get("option") === syntheticEdgeOption.id;
    }, { timeout: 5000 });
    await page.locator("#edgeOptionRealizedList .edge-option-row").first().click();
    await edgeOptionRead;
    await page.waitForFunction(() => document.getElementById("edgeOptionPanel")?.hidden === false, { timeout: 5000 });
    const edgeOptionView = await page.evaluate(() => ({
      title: document.getElementById("edgeOptionDetailTitle")?.textContent || "",
      summary: document.getElementById("edgeOptionDetailSummary")?.textContent || "",
      legs: document.getElementById("edgeOptionDetailLegs")?.textContent || "",
      legCount: document.querySelectorAll("#edgeOptionDetailLegs .edge-option-leg").length,
      expanded: document.querySelector("#edgeOptionRealizedList .edge-option-row")?.getAttribute("aria-expanded") || "",
      horizontalOverflow: document.documentElement.scrollWidth > document.documentElement.clientWidth,
    }));
    // Tab navigation can finish an outstanding bootstrap read. Keep the
    // served snapshot and the injected loan identical so that refresh cannot
    // erase the position while Playwright is clicking its disclosure.
    bootstrap.snapshot.positions = {
      ...bootstrap.snapshot.positions,
      by_underlying: [{ underlying: "SYNTH-LEND", stock: { symbol: "SYNTH-LEND", sec_type: "STOCK", con_id: 900901, currency: "USD", quantity: 100, mark: 300, lending: lendingPositionFixture(), quote_expectation: "none" }, options: [], group_daily_pnl_base: 20 }],
    };
    await runLendingSmoke(page, syntheticLending, args["lending-screenshot"], bootstrap.snapshot.positions);
    await page.locator("#tabMonitor").click();
    await page.waitForFunction(() => document.getElementById("dashboard")?.hidden === false, { timeout: 5000 });
    await page.evaluate(async () => {
      const { openAlertEvidence } = await import("/alert-inbox.js");
      openAlertEvidence({ presentation_code: "risk_policy_drawdown_latched" });
    });
    if (!await page.locator("#briefSections").isVisible()) throw new Error("Alert navigation must disclose its brief evidence");
    await page.locator("#briefDisclosure > summary").click();
    const briefView = await page.evaluate(() => ({
      narrative: document.getElementById("briefSections")?.classList.contains("brief-sections--narrative") === true,
      text: document.getElementById("briefSections")?.textContent || "",
      accountText: document.getElementById("accountLabel")?.textContent || "",
      sessionBridge: document.querySelector("#briefSections .pd-placard")?.textContent?.trim() || "",
    }));
    await page.locator("#briefDisclosure > summary").click();
    const fullBrief = page.locator(".brief-full-details");
    if (await fullBrief.getAttribute("open") !== null) throw new Error("Brief details did not start collapsed");
    if (!briefView.text.includes("Assessment incomplete.") || briefView.sessionBridge !== "Needs review") throw new Error("Brief overview lost its priority order");
    if (args["brief-screenshot"]) await page.locator("#briefPanel").screenshot({ path: args["brief-screenshot"] });
    await fullBrief.locator("summary").click();
    await fullBrief.locator(".brief-section").first().waitFor({ state: "visible" });
    await fullBrief.locator("summary").click();
    await page.setViewportSize({ width: 591, height: 844 });
    await page.locator("#tabOrders").click();
    await page.waitForFunction(() => document.getElementById("ordersOpenCount")?.textContent === "1 open", { timeout: 5000 });
    const ordersView = await page.evaluate(() => ({
      count: document.getElementById("ordersOpenCount")?.textContent || "",
      text: document.getElementById("ordersOpenList")?.textContent || "",
      active: document.getElementById("ordersTab")?.hidden === false,
      layout: (() => {
        const row = document.querySelector("#ordersOpenList .open-order-row");
        const identity = row?.querySelector(".open-order-row__main");
        const rowRect = row?.getBoundingClientRect();
        const identityRect = identity?.getBoundingClientRect();
        return {
          viewport_width: window.innerWidth,
          grid_columns: row ? getComputedStyle(row).gridTemplateColumns.trim().split(/\s+/).filter(Boolean) : [],
          row_width: rowRect?.width || 0,
          identity_width: identityRect?.width || 0,
          horizontal_overflow: document.documentElement.scrollWidth > document.documentElement.clientWidth,
        };
      })(),
    }));
    await page.locator("#tabPositions").click();
    await page.waitForFunction(() => document.getElementById("positionsTab")?.hidden === false, { timeout: 5000 });
    const positionsView = await page.evaluate(() => ({
      active: document.getElementById("positionsTab")?.hidden === false,
      underlyingsExpanded: document.getElementById("underlyingBookListPanel")?.hidden === false,
      reductionRoutes: document.querySelectorAll("#positionsTab .positions-route").length,
      strategiesSeated: Boolean(document.querySelector("#positionsTab #strategiesPanel")),
      strategiesCollapsed: document.getElementById("strategiesPanel")?.open === false,
      performanceFirst: Boolean(document.querySelector("#underlyingPanel .underlying-pnl-summary + #underlyingPnlBasis")),
      sortOptions: document.querySelectorAll("#positionsSort option").length,
    }));
    await page.waitForFunction(() => document.getElementById("strategiesCount")?.textContent === "1 group", { timeout: 5000 });
    await page.locator("#positionsOptionReduction").click();
    await page.waitForFunction(() => document.getElementById("strategiesPanel")?.open === true, { timeout: 5000 });
    const strategyBefore = await page.evaluate(() => ({
      count: document.getElementById("strategiesCount")?.textContent || "",
      text: document.getElementById("strategiesList")?.textContent || "",
      previewButtons: document.querySelectorAll("#strategiesList .strategy-preview").length,
    }));
    await page.locator("#strategiesList .strategy-preview").click();
    await page.waitForFunction(() => document.querySelector("#strategiesList .strategy-submit")?.textContent === "Send combo order", { timeout: 5000 });
    const strategyAfter = await page.evaluate(() => ({
      text: document.getElementById("strategiesList")?.textContent || "",
      submitEnabled: document.querySelector("#strategiesList .strategy-submit")?.disabled === false,
      submitRequests: globalThis.__canarySmoke?.fetches?.filter((item) => item.url.endsWith("/api/strategies/submit")).length || 0,
    }));
    if (!monitor.active || monitor.badge !== "1" || monitor.label !== "Alerts, 1 open" || monitor.route !== "/" || monitor.remote !== "synthetic-route") throw new Error(`synthetic unread/pairing recovery state failed: ${JSON.stringify(monitor)}`);
    if (JSON.stringify(monitor.workspaceHeadings) !== JSON.stringify([
      { tab: "monitor", title: "Monitor" },
      { tab: "positions", title: "Positions" },
      { tab: "edge", title: "Edge" },
      { tab: "alerts", title: "Alerts" },
      { tab: "orders", title: "Orders" },
      { tab: "settings", title: "Settings" },
    ])) throw new Error(`workspace heading hierarchy drifted: ${JSON.stringify(monitor.workspaceHeadings)}`);
    if (update.text !== "v3.0.2 available · Update" || !update.enabled || !update.visible || update.horizontal_overflow) throw new Error(`synthetic update footer failed: ${JSON.stringify(update)}`);
    if (!alertsView.activeAlerts.includes("Synthetic watch") || alertsView.authority !== "Active") throw new Error(`synthetic Alerts state failed: ${JSON.stringify(alertsView)}`);
    if (alertsView.litTiles !== 1 || !alertsView.authoritySeated) throw new Error(`synthetic annunciator log failed: ${JSON.stringify(alertsView)}`);
    if (JSON.stringify(settings.modes) !== JSON.stringify(["Off", "Action required", "Watch + action"]) || !settings.copy.includes("global for this app host and all paired devices") || !settings.copy.includes("Off stops phone notifications while current alerts remain visible") || !settings.copy.includes("Action required sends urgent items only") || !settings.copy.includes("Watch + action also sends review reminders") || !settings.copy.includes("not configured here") || !settings.copy.includes("shared across paired devices") || settings.pushState !== "unsupported" || settings.dateFormat !== "us_weekday" || JSON.stringify(settings.dateOptions) !== JSON.stringify(["us", "eu", "us_weekday", "eu_weekday"])) throw new Error(`synthetic Settings state failed: ${JSON.stringify(settings)}`);
    if (!edgeView.active || edgeReads !== 4 || edgeView.status || edgeView.account !== "******" || edgeView.headline !== "Account values hidden" || edgeView.matrixRows !== 5 || edgeView.findings !== 3 || !edgeView.findingText.includes("GAMMA") || !edgeView.findingText.includes("-18.30%") || !edgeView.findingText.includes("******") || edgeView.options !== 3 || edgeView.realizedOptions !== 2 || edgeView.openOptions !== 1 || !edgeView.optionText.includes("Exact Order") || !edgeView.optionText.includes("Open position") || !edgeView.optionText.includes("******") || !edgeView.optionCoverage.includes("opening-only zero-P/L") || !edgeView.methodCollapsed || edgeView.explanationButtons !== 6 || !edgeView.explanationOnly || !edgeView.controlsAbsent || !edgeView.decisionFirst || edgeView.horizontalOverflow) {
      throw new Error(`synthetic Edge rendered state failed: ${JSON.stringify({ edgeReads, edgeView })}`);
    }
    if (edgeDetailView.title !== "GAMMA · Add decision" || !edgeDetailView.summary.includes("30 → 45") || !edgeDetailView.summary.includes("$55.00") || !edgeDetailView.summary.includes("$1.00") || edgeDetailView.scoreCount !== 3 || !/-(?:US)?\$151\.00 · -18\.30%/.test(edgeDetailView.scores) || edgeDetailView.expanded !== "true" || edgeDetailView.horizontalOverflow) {
      throw new Error(`synthetic Edge calculation trail failed: ${JSON.stringify(edgeDetailView)}`);
    }
    if (edgeOptionView.title !== "APEX · Closing episode" || !/Broker realized P\/L\+(?:US)?\$90\.00/.test(edgeOptionView.summary) || edgeOptionView.legCount !== 2 || !edgeOptionView.legs.includes("qty 1") || !/at (?:US)?\$3\.00/.test(edgeOptionView.legs) || !/Costs \+(?:US)?\$1\.00/.test(edgeOptionView.legs) || edgeOptionView.expanded !== "true" || edgeOptionView.horizontalOverflow) {
      throw new Error(`synthetic Edge option trail failed: ${JSON.stringify(edgeOptionView)}`);
    }
    if (!briefView.narrative || !briefView.text.includes("Assessment incomplete.") || !briefView.text.includes("observation time unavailable") || briefView.accountText !== "Account unresolved" || briefView.sessionBridge !== "Needs review") throw new Error(`synthetic Brief state failed: ${JSON.stringify(briefView)}`);
    if (!ordersView.active || ordersView.count !== "1 open" || !ordersView.text.includes("SYN")) throw new Error(`synthetic Orders state failed: ${JSON.stringify(ordersView)}`);
    if (!positionsView.active || !positionsView.underlyingsExpanded || positionsView.reductionRoutes !== 2 || !positionsView.strategiesSeated || !positionsView.strategiesCollapsed || !positionsView.performanceFirst || positionsView.sortOptions !== 5) throw new Error(`synthetic Positions state failed: ${JSON.stringify(positionsView)}`);
    if (strategyBefore.count !== "1 group" || !strategyBefore.text.includes("SYN · Vertical spread") || !strategyBefore.text.includes("2 units") || strategyBefore.previewButtons !== 1) throw new Error(`synthetic strategy group failed: ${JSON.stringify(strategyBefore)}`);
    if (!strategyAfter.text.includes("$1.20 per strategy") || !strategyAfter.text.includes("Broker preview Accepted") || !strategyAfter.text.includes("0 remaining") || !strategyAfter.submitEnabled || strategyAfter.submitRequests !== 0) throw new Error(`synthetic strategy preview failed: ${JSON.stringify(strategyAfter)}`);
    if (ordersView.layout.viewport_width !== 591 || ordersView.layout.grid_columns.length !== 1 || ordersView.layout.identity_width < ordersView.layout.row_width * 0.8 || ordersView.layout.horizontal_overflow) {
      throw new Error(`synthetic Orders compact layout collapsed or overflowed: ${JSON.stringify(ordersView.layout)}`);
    }
    await page.setViewportSize({ width: 1280, height: 900 });
    await page.locator("#tabMonitor").click();
    const desktopLayout = await page.evaluate(() => ({
      viewport_width: window.innerWidth,
      active: document.getElementById("dashboard")?.hidden === false,
      nav_buttons: [...document.querySelectorAll("#bottomTabs button")].filter((button) => getComputedStyle(button).visibility === "visible").length,
      account_masked: document.getElementById("accountLabel")?.textContent === "Account unresolved",
      horizontal_overflow: document.documentElement.scrollWidth > document.documentElement.clientWidth,
    }));
    if (desktopLayout.viewport_width !== 1280 || !desktopLayout.active || desktopLayout.nav_buttons !== 5 || !desktopLayout.account_masked || desktopLayout.horizontal_overflow) {
      throw new Error(`synthetic desktop layout failed: ${JSON.stringify(desktopLayout)}`);
    }
    const protectionUI = await exerciseProtectionDisclosure(page, bootstrap);
    await exerciseCashSweepDisclosure(page, bootstrap);
    await page.setViewportSize({ width: 390, height: 844 });
    const mutationPaths = mutationRequests.map(({ method, path }) => `${method} ${path}`);
    if (JSON.stringify(mutationPaths) !== JSON.stringify(["POST /api/pairing/complete", "POST /api/alerts/attention/read", "POST /api/strategies/preview"]) || JSON.parse(mutationRequests[1].body).through_seq !== 4) throw new Error(`unexpected synthetic mutations: ${JSON.stringify(mutationRequests)}`);
    if (pairingAttempts !== 1 || expectedPairingErrors.length !== 1 || bootstrapRequests < 1) throw new Error(`synthetic pairing recovery did not execute exactly once: ${JSON.stringify({ pairingAttempts, expectedPairingErrors, bootstrapRequests })}`);

    await page.evaluate(() => localStorage.setItem("canaryActiveTab", "monitor"));
    const bootstrapBeforeReload = bootstrapRequests;
    await page.reload({ waitUntil: "domcontentloaded" });
    await waitForAuthenticatedApp(page);
    const reload = await page.evaluate(() => ({
      active: document.getElementById("tabMonitor")?.classList.contains("active") === true,
      route: location.pathname + location.search,
      remote: localStorage.getItem("ibkrRemoteRoute") || "",
      pairingHidden: document.getElementById("pairingPanel")?.hidden === true,
    }));
    if (!reload.active || reload.route !== "/" || reload.remote !== "synthetic-route" || !reload.pairingHidden || pairingAttempts !== 1 || bootstrapRequests <= bootstrapBeforeReload) throw new Error(`synthetic reload/auth continuity failed: ${JSON.stringify({ reload, pairingAttempts, bootstrapRequests, bootstrapBeforeReload })}`);

    await context.clearCookies();
    await page.evaluate(() => localStorage.clear());
    await page.goto(`${syntheticOrigin}/?pair=fresh-synthetic&nonce=fresh-synthetic-nonce`, { waitUntil: "domcontentloaded" });
    await waitForAuthenticatedApp(page);
    const freshPairing = await page.evaluate(() => ({
      deviceStored: localStorage.getItem("ibkrDeviceID") === "synthetic-device",
      route: location.pathname + location.search,
      pairingHidden: document.getElementById("pairingPanel")?.hidden === true,
    }));
    const pairedCookieNames = new Set((await context.cookies(syntheticOrigin)).map((cookie) => cookie.name));
    if (!freshPairing.deviceStored || freshPairing.route !== "/" || !freshPairing.pairingHidden || successfulPairings !== 1 || !pairedCookieNames.has("ibkr_app_device") || !pairedCookieNames.has("ibkr_app_session")) {
      throw new Error(`synthetic fresh pairing failed: ${JSON.stringify({ freshPairing, successfulPairings, cookieCount: pairedCookieNames.size })}`);
    }

    await context.clearCookies({ name: "ibkr_app_session" });
    const continuityCookies = new Set((await context.cookies(syntheticOrigin)).map((cookie) => cookie.name));
    if (!continuityCookies.has("ibkr_app_device") || continuityCookies.has("ibkr_app_session")) {
      throw new Error(`synthetic session clear did not preserve only the device credential: ${JSON.stringify({ cookieCount: continuityCookies.size })}`);
    }
    deviceRecoveryRequired = true;
    const recoveryBootstrapBefore = bootstrapRequests;
    await page.reload({ waitUntil: "domcontentloaded" });
    try {
      await waitForAuthenticatedApp(page);
    } catch (error) {
      const recoveryUI = await page.evaluate(() => ({
        pairingHidden: document.getElementById("pairingPanel")?.hidden === true,
        tabsHidden: document.getElementById("tabPanels")?.hidden === true,
        bottomTabsHidden: document.getElementById("bottomTabs")?.hidden === true,
      }));
      const cookieNames = (await context.cookies(syntheticOrigin)).map((cookie) => cookie.name).sort();
      throw new Error(`synthetic device-cookie auth recovery did not settle: ${JSON.stringify({ deviceRecoveryObservation, recoveryUI, cookieNames, bootstrapRequests, recoveryBootstrapBefore, errors })}`, { cause: error });
    }
    const recoveredCookieNames = new Set((await context.cookies(syntheticOrigin)).map((cookie) => cookie.name));
    const authRecovery = await page.evaluate(() => ({
      deviceStored: localStorage.getItem("ibkrDeviceID") === "synthetic-device",
      route: location.pathname + location.search,
      pairingHidden: document.getElementById("pairingPanel")?.hidden === true,
    }));
    if (!authRecovery.deviceStored || authRecovery.route !== "/" || !authRecovery.pairingHidden || deviceRecoveryRequired || deviceCookieRecoveries !== 1 || bootstrapRequests <= recoveryBootstrapBefore || !recoveredCookieNames.has("ibkr_app_session")) {
      throw new Error(`synthetic device-cookie auth recovery failed: ${JSON.stringify({ authRecovery, deviceRecoveryRequired, deviceCookieRecoveries, bootstrapRequests, recoveryBootstrapBefore, cookieCount: recoveredCookieNames.size })}`);
    }
    const finalMutationPaths = mutationRequests.map(({ method, path }) => `${method} ${path}`);
    if (JSON.stringify(finalMutationPaths) !== JSON.stringify(["POST /api/pairing/complete", "POST /api/alerts/attention/read", "POST /api/strategies/preview", "POST /api/pairing/complete"])) {
      throw new Error(`unexpected synthetic mutations after fresh pairing: ${JSON.stringify(mutationRequests)}`);
    }
    // A newer major version is a link to the update guide, never a one-tap
    // update: the app installs releases of the installed major only.
    if (args["update-guide-screenshot"]) await page.locator("#syncStrip").screenshot({ path: `${args["update-guide-screenshot"]}-update-strip.png` });
    syntheticNewerMajor = true;
    await page.reload({ waitUntil: "domcontentloaded" });
    await page.waitForFunction(() => document.getElementById("updateGuide")?.hidden === false, { timeout: 5000 });
    const updateGuide = await page.evaluate(() => {
      const guide = document.getElementById("updateGuide");
      const rect = guide?.getBoundingClientRect();
      return {
        text: guide?.textContent || "",
        href: guide?.href || "",
        visible: Boolean(rect?.width && rect?.height),
        button_hidden: document.getElementById("updateAction")?.hidden === true,
        horizontal_overflow: document.documentElement.scrollWidth > document.documentElement.clientWidth,
      };
    });
    if (updateGuide.text !== "v4.0.0 available · Update guide" || updateGuide.href !== "https://osauer.dev/canary/docs/start/updating.html#moving-to-a-new-major-version" || !updateGuide.visible || !updateGuide.button_hidden || updateGuide.horizontal_overflow) {
      throw new Error(`synthetic newer-major footer failed: ${JSON.stringify(updateGuide)}`);
    }
    if (args["update-guide-screenshot"]) {
      await page.locator("#syncStrip").scrollIntoViewIfNeeded();
      await page.screenshot({ path: `${args["update-guide-screenshot"]}-mobile.png` });
      await page.locator("#syncStrip").screenshot({ path: `${args["update-guide-screenshot"]}-mobile-strip.png` });
      await page.setViewportSize({ width: 1280, height: 800 });
      await page.locator("#syncStrip").scrollIntoViewIfNeeded();
      await page.screenshot({ path: `${args["update-guide-screenshot"]}-1280.png` });
      await page.locator("#syncStrip").screenshot({ path: `${args["update-guide-screenshot"]}-strip.png` });
    }
    if (externalRequests.length > 0) throw new Error(`synthetic browser attempted external requests: ${JSON.stringify(externalRequests)}`);
    if (errors.length > 0) throw new Error(`synthetic browser errors: ${errors.join("\n")}`);
    console.log(JSON.stringify({ ok: true, browser: browserName, mobile: true, isolated: true, synthetic_only: true, external_requests: 0, pairing: { expired_fallback: true, fresh_pairing: true, attempts: pairingAttempts }, monitor, rules: rulesCard, update, brief: briefView, alerts: alertsView, edge: edgeView, orders: ordersView, strategies: { grouped: strategyBefore, preview: strategyAfter, submit_clicked: false }, desktop_layout: desktopLayout, protection: protectionUI, settings, reload, auth_recovery: { device_cookie: true, session_reissued: true }, bootstrap_requests: bootstrapRequests, intercepted_mutations: mutationRequests.map(({ method, path }) => ({ method, path })) }, null, 2));
  } finally {
    await browser.close();
  }
}

async function waitForAuthenticatedApp(page) {
  await page.waitForFunction(() => (
    document.getElementById("pairingPanel")?.hidden === true
      && document.getElementById("tabPanels")?.hidden === false
      && document.getElementById("bottomTabs")?.hidden === false
  ), { timeout: 10000 });
}

const launched = await launchBrowser(playwright[browserName], browserName, launchOptions);
const browser = launched.browser;
const context = await browser.newContext({
  viewport: mobile ? { width: 390, height: 844 } : { width: 1280, height: 900 },
  isMobile: mobile,
  hasTouch: mobile,
});
// The operator's real unread attention is human-only evidence: this smoke
// POST before any page interaction, never forward it, and answer with the
// clients.claim), and WebKit never surfaces SW-controlled page fetches to
// see it; this route stays only as a second net for engines and windows
let attentionReadIntercepted = 0;
let attentionReadRouted = 0;
await context.route(`${baseURL}/api/alerts/attention/read`, async (route) => {
  if (route.request().method() !== "POST") {
    await route.fallback();
    return;
  }
  let throughSeq = 0;
  try {
    const parsed = JSON.parse(route.request().postData() || "{}");
    throughSeq = Number.isFinite(Number(parsed.through_seq)) ? Number(parsed.through_seq) : 0;
  } catch {
    // Malformed body still must not reach the real host; answer neutrally.
  }
  attentionReadRouted += 1;
  await route.fulfill({
    status: 409,
    contentType: "application/json",
    body: JSON.stringify({ error: "browser smoke diverted attention read", through_seq: throughSeq }),
  });
});
async function attentionReadInterceptedCount(page) {
  const diverted = await page.evaluate(() => globalThis.__canarySmoke?.attentionReadDiverted || 0);
  return diverted + attentionReadRouted;
}
if (noNotification) {
  await context.addInitScript(() => {
    try {
      Object.defineProperty(globalThis, "Notification", {
        configurable: true,
        value: undefined,
      });
    } catch {
      // Some engines make host globals non-configurable. The smoke still
    }
  });
}
if (noWebCrypto) {
  await context.addInitScript(() => {
    try {
      const proto = Object.getPrototypeOf(globalThis.crypto);
      Object.defineProperty(proto, "subtle", {
        configurable: true,
        get() {
          return undefined;
        },
      });
    } catch {
      try {
        Object.defineProperty(globalThis.crypto, "subtle", {
          configurable: true,
          value: undefined,
        });
      } catch {
        // The final JSON reports whether the fallback path was used.
      }
    }
  });
}
await context.addInitScript(() => {
  globalThis.__canarySmoke = {
    eventCounts: {},
    fetches: [],
    alertCursors: [],
    openedEvents: 0,
    attentionReadDiverted: 0,
  };
  const nativeFetch = globalThis.fetch.bind(globalThis);
  globalThis.fetch = async (...fetchArgs) => {
    const request = fetchArgs[0];
    const url = typeof request === "string" ? request : request?.url || "";
    const method = String((typeof request === "string" ? fetchArgs[1]?.method : request?.method || fetchArgs[1]?.method) || "GET").toUpperCase();
    if (method === "POST" && url.endsWith("/api/alerts/attention/read")) {
      // The QA page must never mark the operator's real unread as read.
      let throughSeq = 0;
      try {
        const raw = typeof request === "string" ? fetchArgs[1]?.body : await request.clone().text();
        const parsed = JSON.parse(raw || "{}");
        if (Number.isFinite(Number(parsed.through_seq))) throughSeq = Number(parsed.through_seq);
      } catch {
        // Malformed body still must not reach the real host.
      }
      globalThis.__canarySmoke.attentionReadDiverted += 1;
      globalThis.__canarySmoke.fetches.push({ url, status: 200, diverted: true, at: Date.now() });
      const current = await nativeFetch("/api/alerts", { credentials: "include" });
      return new Response(
        await current.text(),
        { status: current.status, headers: { "Content-Type": "application/json", "X-Smoke-Through-Seq": String(throughSeq) } },
      );
    }
    try {
      const res = await nativeFetch(...fetchArgs);
      globalThis.__canarySmoke.fetches.push({ url, status: res.status, at: Date.now() });
      if (res.ok && method === "GET" && (url.endsWith("/api/alerts") || url.endsWith("/api/alerts/attention"))) {
        res.clone().json().then((body) => {
          const attention = url.endsWith("/api/alerts/attention") ? body : body?.attention;
          globalThis.__canarySmoke.alertCursors.push({
            path: url.endsWith("/api/alerts/attention") ? "/api/alerts/attention" : "/api/alerts",
            unread_count: attention?.unread_count,
            high_water_seq: attention?.high_water_seq,
            read_through_seq: attention?.read_through_seq,
            unread_refs: Array.isArray(attention?.unread_refs)
              ? attention.unread_refs.map((ref) => `${ref.source}/${ref.kind}/${ref.display_id}`)
              : [],
          });
          if (globalThis.__canarySmoke.alertCursors.length > 8) globalThis.__canarySmoke.alertCursors.shift();
        }).catch(() => {});
      }
      if (res.ok && url.endsWith("/api/bootstrap")) {
        res.clone().json().then((body) => {
          globalThis.__canarySmoke.latestStressHeldStress = body?.snapshot?.stress?.portfolio?.held_stress?.length || 0;
        }).catch(() => {});
      }
      return res;
    } catch (err) {
      globalThis.__canarySmoke.fetches.push({ url, error: String(err?.message || err), at: Date.now() });
      throw err;
    }
  };
  const NativeEventSource = globalThis.EventSource;
  globalThis.EventSource = function smokeEventSource(url, options) {
    const es = new NativeEventSource(url, options);
    globalThis.__canarySmoke.openedEvents++;
    // Fixture phases freeze the live stream for the APP's listeners only: a
    // governance monthly-pulse assertion caught exactly that). The smoke's
    const nativeAdd = es.addEventListener.bind(es);
    es.addEventListener = (type, listener, ...rest) => {
      nativeAdd(type, (event) => {
        if (globalThis.__canarySmoke?.freezeLiveEvents && type !== "open") return;
        if (typeof listener === "function") listener.call(es, event);
        else listener.handleEvent(event);
      }, ...rest);
    };
    for (const type of ["snapshot", "status", "market_calendar", "account", "positions", "market_quotes", "stress", "rules", "nudges", "heartbeat"]) {
      nativeAdd(type, (event) => {
        globalThis.__canarySmoke.eventCounts[type] = (globalThis.__canarySmoke.eventCounts[type] || 0) + 1;
        if (type === "snapshot" || type === "stress") {
          try {
            const data = JSON.parse(event.data);
            const stress = type === "snapshot" ? data?.stress : data;
            globalThis.__canarySmoke.latestStressHeldStress = stress?.portfolio?.held_stress?.length || 0;
          } catch {
            // Smoke assertions below stay DOM-based when payload inspection fails.
          }
        }
        if (type === "snapshot" || type === "rules") {
          try {
            const data = JSON.parse(event.data);
            const rules = type === "snapshot" ? data?.rules : data;
            globalThis.__canarySmoke.latestRulesCount = rules?.rules?.length || 0;
          } catch {
            // DOM assertions still cover the card when payload capture fails.
          }
        }
      });
    }
    return es;
  };
  globalThis.EventSource.prototype = NativeEventSource.prototype;
});
const page = await context.newPage();
const consoleMessages = [];
const pageErrors = [];
page.on("console", (msg) => {
  if (msg.type() === "error" || msg.type() === "warning") {
    const text = msg.text();
    if (/ERR_INCOMPLETE_CHUNKED_ENCODING/.test(text)) {
      return;
    }
    consoleMessages.push(`${msg.type()}: ${text}`);
  }
});
page.on("pageerror", (err) => pageErrors.push(String(err?.message || err)));

try {
  await page.goto(pairing.url, { waitUntil: "domcontentloaded", timeout: 15000 });
  try {
    await page.waitForSelector("#bottomTabs:not([hidden])", { timeout: 15000 });
  } catch (error) {
    const pairingState = await page.evaluate(() => ({
      pairing_hidden: document.getElementById("pairingPanel")?.hidden !== false,
      pairing_text: document.getElementById("pairingText")?.textContent?.trim() || "",
      retry_visible: document.getElementById("retryAuthButton")?.hidden === false,
      path: location.pathname,
    }));
    throw new Error(`paired app did not authenticate: ${JSON.stringify({ ...pairingState, pageErrors, consoleMessages })}; ${error.message}`);
  }
  if (await page.locator("#dashboard").getAttribute("hidden") !== null) {
    await page.locator("#tabMonitor").click();
  }
  await page.waitForSelector("#dashboard:not([hidden])", { timeout: 15000 });
  await waitForSnapshotEvent(page, 0);
  const title = await page.title();
  if (title !== "Canary") {
    throw new Error(`unexpected app title: ${JSON.stringify(title)}`);
  }
  const connection = await page.waitForFunction(() => {
    const text = document.getElementById("connectionBadge")?.textContent?.trim() || "";
    return text && text !== "Connecting" ? text : "";
  }, { timeout: 15000 }).then((h) => h.jsonValue());
  const pushState = await page.locator("#pushState").textContent();

  // Visit primary workspaces without mutating operator state; the attention-read
  // guard above diverts any unread acknowledgement POST.
  const visitedTabs = [];
  for (const tabId of ["#tabMonitor", "#tabPositions", "#tabAlerts", "#tabOrders", "#tabEdge"]) {
    const tab = page.locator(tabId);
    if (await tab.count() > 0 && await tab.isVisible()) {
      await tab.click();
      await page.waitForTimeout(150);
      const overflow = await page.evaluate(() => document.documentElement.scrollWidth - window.innerWidth);
      if (overflow > 1) {
        throw new Error(`horizontal viewport overflow (${overflow}px) on ${tabId}`);
      }
      visitedTabs.push(tabId);
    }
  }
  const attentionReadFetches = await page.evaluate(
    () => globalThis.__canarySmoke.fetches.filter((item) => item.url.endsWith("/api/alerts/attention/read")).length,
  );
  attentionReadIntercepted = await attentionReadInterceptedCount(page);
  if (attentionReadFetches !== attentionReadIntercepted) {
    throw new Error(`attention read guard bypass suspected: page fetches=${attentionReadFetches} intercepted=${attentionReadIntercepted}`);
  }
  if (noNotification && pushState !== "unsupported") {
    throw new Error(`expected unsupported with Notification removed, got ${JSON.stringify(pushState)}`);
  }
  if (pageErrors.length > 0 || consoleMessages.length > 0) {
    throw new Error(`browser errors:\n${[...pageErrors, ...consoleMessages].join("\n")}`);
  }
  const smokeState = await page.evaluate(() => globalThis.__canarySmoke);
  const plaintextDeviceSecret = await page.evaluate(() => !!localStorage.getItem("ibkrDeviceSecret"));
  if (plaintextDeviceSecret) {
    throw new Error("ibkrDeviceSecret is set: the plaintext device-secret fallback was reintroduced");
  }
  console.log(JSON.stringify({
    ok: true,
    browser: browserName,
    channel: launched.channel || null,
    base_url: baseURL,
    mobile,
    notification_removed: noNotification,
    webcrypto_removed: noWebCrypto,
    plaintext_device_secret: plaintextDeviceSecret,
    title,
    connection,
    push_state: pushState,
    visited_tabs: visitedTabs,
    event_counts: smokeState.eventCounts,
    attention_read_intercepted: attentionReadIntercepted,
    pair_expires_at: pairing.expires_at,
  }, null, 2));
} finally {
  await browser.close();
}

async function waitForSnapshotEvent(page, previousCount) {
  await page.waitForFunction((count) => {
    return (globalThis.__canarySmoke?.eventCounts?.snapshot || 0) > count;
  }, previousCount, { timeout: 15000 });
}

function trimRight(value, suffix) {
  while (value.endsWith(suffix)) {
    value = value.slice(0, -suffix.length);
  }
  return value;
}

async function assertVisibleRenameContract(page) {
  const visible = await page.evaluate(() => {
    const wordmark = document.querySelector(".brand-copy h1");
    const stressNodes = [
      document.getElementById("stressHero"),
      document.getElementById("stressDetailPanel"),
      document.getElementById("marketQuoteStrip"),
      document.getElementById("protectionExposure"),
    ].filter(Boolean);
    return {
      title: document.title,
      wordmark: wordmark?.textContent?.replace(/\s+/g, " ").trim() || "",
      wordmarkLabel: wordmark?.getAttribute("aria-label") || "",
      stressText: stressNodes.map((node) => {
        const titled = [...node.querySelectorAll("[title]")].map((el) => el.getAttribute("title") || "");
        return [node.textContent || "", node.getAttribute("title") || "", ...titled].join(" ");
      }).join(" "),
      alertSourceText: [
        ...document.querySelectorAll(".alert-row__source"),
        ...document.querySelectorAll("#alertSourceList b"),
      ].filter(Boolean).map((node) => node.textContent || "").join(" "),
    };
  });
  if (visible.title !== "Canary" || visible.wordmark !== "Canary" || visible.wordmarkLabel !== "Canary") {
    throw new Error(`visible product identity should be simply Canary: ${JSON.stringify(visible)}`);
  }
  const stale = visible.stressText.match(staleStressDomainCopyPattern);
  if (stale) {
    throw new Error(`stress surface retains stale domain copy ${JSON.stringify(stale[0])}: ${JSON.stringify(visible.stressText)}`);
  }
  if (/\bcanary\b/i.test(visible.alertSourceText)) {
    throw new Error(`alert source metadata exposes the retained backend sensor id: ${JSON.stringify(visible.alertSourceText)}`);
  }
  return { title: visible.title, wordmark: visible.wordmark, wordmark_label: visible.wordmarkLabel };
}


async function assertNoViewportOverflow(page) {
  const sizes = [
    { width: 320, height: 740 },
    { width: 390, height: 844 },
    { width: 547, height: 919 },
    { width: 900, height: 900 },
    { width: 1280, height: 900 },
  ];
  const results = [];
  for (const size of sizes) {
    await page.setViewportSize(size);
    await page.waitForTimeout(120);
    const info = await page.evaluate(() => {
      const clientWidth = document.documentElement.clientWidth;
      const pageScrollWidth = Math.max(document.documentElement.scrollWidth, document.body.scrollWidth);
      const signalPanel = document.getElementById("signalPanel")?.getBoundingClientRect();
      const dashboard = document.getElementById("dashboard")?.getBoundingClientRect();
      // A tile the SPA hides (no rules payload yet) measures 0x0; drop it so
      const measured = (selector) => [...document.querySelectorAll(selector)]
        .map((tile) => tile.getBoundingClientRect())
        .filter((box) => box.width > 0);
      const regimeTiles = measured("#regimeSummaryCard > .pd-tile");
      const deskTiles = measured("#deskGrid > .pd-tile");
      const columns = (tiles) => new Set(tiles.map((tile) => Math.round(tile.left))).size;
		  const master = document.getElementById("masterAnnunciator")?.getBoundingClientRect();
		  const regimeGrid = document.getElementById("regimeSummaryCard")?.getBoundingClientRect();
		  const stress = document.getElementById("stressHero")?.getBoundingClientRect();
		  const marketSelect = document.getElementById("marketSelect");
      // Panel Dark: the master annunciator spans the panel above two fixed
      const signalLayout = regimeTiles.length > 0 ? {
        regimeTiles: regimeTiles.length,
        regimeColumns: columns(regimeTiles),
        deskTiles: deskTiles.length,
        deskColumns: columns(deskTiles),
        masterFullWidth: !!(master && regimeGrid) && Math.abs(master.width - regimeGrid.width) <= 4,
        masterHeight: master ? Math.round(master.height) : 0,
        masterAboveGrid: !!master && master.top < regimeTiles[0].top,
        deskBeforeRegime: !!stress && stress.top < regimeTiles[0].top,
        signalPanelFullWidth: !!(signalPanel && dashboard) && Math.abs(signalPanel.width - dashboard.width) <= 4,
      } : null;
      const offenders = [...document.querySelectorAll("body *")]
        .filter((el) => {
          const style = getComputedStyle(el);
          if (style.display === "none" || style.visibility === "hidden") return false;
          if (style.overflowX === "auto" || style.overflowX === "scroll") return false;
          return el.scrollWidth > el.clientWidth + 1;
        })
        .slice(0, 8)
        .map((el) => ({
          tag: el.tagName.toLowerCase(),
          id: el.id || "",
          className: typeof el.className === "string" ? el.className : "",
          scrollWidth: el.scrollWidth,
          clientWidth: el.clientWidth,
        }));
		  return {
			clientWidth,
			pageScrollWidth,
			offenders,
			signalLayout,
			marketSelectWidth: marketSelect ? Math.round(marketSelect.getBoundingClientRect().width) : 0,
			usOptionsLabel: [...(marketSelect?.options || [])].find((option) => option.value === "us-options")?.textContent?.trim() || "",
		  };
    });
    results.push({ ...size, ...info });
    if (info.pageScrollWidth > info.clientWidth + 1) {
      throw new Error(`page overflows at ${size.width}px: ${JSON.stringify(info)}`);
    }
    const layout = info.signalLayout;
    if (!layout || layout.regimeTiles !== 6 || layout.regimeColumns !== 1 || layout.deskTiles < 3 || layout.deskColumns !== 1) {
      throw new Error(`Regime should render a readable list of six market conditions (one window per daemon cluster) and portfolio attention a readable list at ${size.width}px: ${JSON.stringify(layout)}`);
    }
    if (!layout.masterFullWidth || !layout.masterAboveGrid || !layout.deskBeforeRegime || !layout.signalPanelFullWidth) {
      throw new Error(`Master annunciator should span a full-width combined panel above the regime grid, with portfolio attention preceding supporting market conditions, at ${size.width}px: ${JSON.stringify(layout)}`);
    }
		if (layout.masterHeight > 240) {
		  throw new Error(`Master annunciator should remain a compact hierarchy signal at ${size.width}px: ${JSON.stringify(layout)}`);
		}
		if (info.marketSelectWidth > 52 || info.usOptionsLabel !== "US opt.") {
		  throw new Error(`Market selector should stay narrow with the abbreviated options label at ${size.width}px: ${JSON.stringify(info)}`);
		}
  }
  return results;
}


async function exerciseRulesCard(page) {
  // The rules card renders only once snapshot.rules arrives (stress
  const hasPayload = await page.evaluate(() => (globalThis.__canarySmoke?.latestRulesCount || 0) > 0);
  const visible = await page.locator("#stressRulesCard").evaluate((el) => !el.hidden).catch(() => false);
  if (!visible) {
    if (hasPayload) {
      throw new Error("snapshot.rules payload present but #stressRulesCard is hidden");
    }
    return { exercised: false, reason: "no rules payload yet" };
  }
  const counts = (await page.locator("#stressRulesCounts").textContent())?.trim() || "";
  if (!counts || counts === "--") {
    throw new Error("rules card visible without a counts summary");
  }
  const initiallyOpen = await page.locator("#stressRulesDetailPanel").evaluate((el) => !el.hidden);
  if (initiallyOpen) {
    throw new Error("rules detail should be collapsed by default");
  }
  // The checklist lives in a tap-through sheet now: the Monitor Rules window
  await page.locator("#stressRulesCard").click();
  await page.waitForFunction(() => {
    const panel = document.getElementById("stressRulesDetailPanel");
    return Boolean(document.getElementById("rulesSheet")?.open) && panel && !panel.hidden &&
      (document.querySelectorAll("#stressRulesGrid .rules-row").length || 0) >= 12;
  }, { timeout: 5000 });
  const grid = await page.evaluate(() => {
    const cards = [...document.querySelectorAll("#stressRulesGrid .rules-row")];
    return {
      cards: cards.length,
      tally: document.getElementById("rulesSheetTally")?.textContent?.trim() || "",
      disclosures: cards.filter((c) => c.tagName === "DETAILS" && c.querySelector(".rules-row__detail")).length,
      unknown_as_pass: cards.some((c) => c.dataset.ruleStatus === "unknown" && c.classList.contains("ok")),
      monitor_as_alert: cards.some((c) => c.dataset.ruleMode === "track" && (c.classList.contains("warn") || c.classList.contains("risk"))),
    };
  });
  if (grid.unknown_as_pass) {
    throw new Error("a rules row renders unknown status with a pass tone — unknown must never read as pass");
  }
  if (grid.monitor_as_alert || grid.disclosures !== grid.cards) {
    throw new Error(`rules must expose full evidence and retain neutral monitor-only states: ${JSON.stringify(grid)}`);
  }
  if (!grid.tally || grid.tally === "--") {
    throw new Error(`rules sheet should open on the served breach tally: ${JSON.stringify(grid)}`);
  }
  const firstGroup = page.locator("#stressRulesGrid .rules-group").first();
  if (!(await firstGroup.evaluate((el) => el.open))) await firstGroup.locator(".rules-group__heading").click();
  const firstRule = firstGroup.locator(".rules-row").first();
  if (!(await firstRule.evaluate((el) => el.open))) await firstRule.locator(".rules-row__line").click();
  await firstRule.locator(".rules-row__evidence").waitFor({ state: "visible" });
  await firstRule.locator(".rules-row__line").focus();
  const disclosureState = await page.evaluate(async () => {
    const { renderRulesCard } = await import("/stress.js");
    const { state } = await import("/state.js");
    const first = document.querySelector("#stressRulesGrid .rules-group[open] .rules-row[open]");
    const id = first?.dataset.ruleId;
    renderRulesCard(state.snapshot?.rules);
    const row = [...document.querySelectorAll("#stressRulesGrid .rules-row")].find((el) => el.dataset.ruleId === id);
    return Boolean(row?.open && row.closest(".rules-group")?.open && document.activeElement === row.querySelector("summary"));
  });
  if (!disclosureState) throw new Error("rule evidence or keyboard focus was lost during a snapshot render");
  await page.locator("#rulesSheetClose").click();
  await page.waitForFunction(() => !document.getElementById("rulesSheet")?.open, { timeout: 5000 });
  return { exercised: true, counts, cards: grid.cards, tally: grid.tally };
}


async function exerciseProtectionDisclosure(page, bootstrap) {
  await exerciseProtectionRiskRendering(page, bootstrap);
  await page.locator("#protectionTile").click();
  const readLayout = () => page.evaluate(() => {
    const sheet = document.getElementById("protectionSheet");
    const row = sheet.querySelector(".protection-row");
    const close = document.getElementById("protectionSheetClose");
    return {
      width: innerWidth,
      rows: sheet.querySelectorAll(".protection-row").length,
      review_open: row.open,
      duplicate_repair: [...sheet.querySelectorAll(".protection-repair__copy b")].some((el) => el.textContent === "SMOKE"),
      staged_unprotected: row.querySelector("summary").textContent.includes("No active stop-loss · Proposal staged"),
      fallback_visible: Boolean(row.querySelector("summary .protection-row__fallback")),
      close_width: close.getBoundingClientRect().width,
      close_height: close.getBoundingClientRect().height,
      repair_targets_sized: [...sheet.querySelectorAll(".protection-repair__request")].every((el) => el.getBoundingClientRect().height >= 44),
      horizontal_overflow: sheet.scrollWidth > sheet.clientWidth || document.documentElement.scrollWidth > document.documentElement.clientWidth,
      trim_in_own_sheet: Boolean(document.querySelector("#portfolioTrimSheet #protectionDerisk")),
    };
  });
  const layouts = [];
  for (const width of [390, 1280]) {
    await page.setViewportSize({ width, height: 900 });
    const layout = await readLayout();
    if (layout.rows !== 3 || layout.review_open || layout.duplicate_repair || !layout.staged_unprotected || !layout.fallback_visible || layout.close_width < 44 || layout.close_height < 44 || !layout.repair_targets_sized || layout.horizontal_overflow || !layout.trim_in_own_sheet) {
      throw new Error(`Protection overview failed: ${JSON.stringify(layout)}`);
    }
    layouts.push(layout);
    if (args["protection-screenshot"]) await page.locator("#protectionSheet").screenshot({ path: `${args["protection-screenshot"]}-${width}.png` });
  }
  await page.setViewportSize({ width: 390, height: 844 });
  await page.locator(".protection-row__summary").first().click();
  const review = page.locator(".protection-row").first();
  await review.locator(".protection-review__execution").waitFor({ state: "visible" });
  await review.locator(".protection-preview").waitFor({ state: "visible" });
  const before = await review.evaluate((row) => ({
    execution: row.querySelector(".protection-review__execution").textContent,
    calculation_hidden: !row.querySelector(".protection-row__calculations").open,
    comparison_is_table: row.querySelector(".protection-row__ladder").tagName === "TABLE",
    action_sizes: [...row.querySelectorAll(".protection-row__actions button")].map((button) => ({ width: button.getBoundingClientRect().width, height: button.getBoundingClientRect().height })),
  }));
  if (!before.execution.includes("fill price can differ") || !before.calculation_hidden || !before.comparison_is_table || before.action_sizes.some((size) => size.width < 44 || size.height < 44)) {
    throw new Error(`Protection review lost decision evidence or touch targets: ${JSON.stringify(before)}`);
  }
  if (args["protection-screenshot"]) await page.locator("#protectionSheet").screenshot({ path: `${args["protection-screenshot"]}-review.png` });
  await review.locator(".protection-row__calculations > summary").click();
  await review.locator(".protection-row__calculations > summary").focus();
  await page.evaluate(() => globalThis.__canarySmoke.applySnapshotPatch({}));
  const retained = await page.evaluate(() => {
    const row = document.querySelector(".protection-row");
    return row.open && row.querySelector(".protection-row__calculations").open && document.activeElement === row.querySelector(".protection-row__calculations > summary");
  });
  if (!retained) throw new Error("Protection lost disclosure or keyboard focus during snapshot refresh");
  await page.locator("#protectionTrimRoute").click();
  await page.waitForFunction(() => document.getElementById("portfolioTrimSheet")?.open && !document.getElementById("protectionSheet")?.open);
  const trimControl = await page.locator("#protectionDeriskPercent").evaluate((el) => ({ height: el.getBoundingClientRect().height, disabled: el.disabled }));
  if (trimControl.height < 44 || trimControl.disabled) throw new Error(`Trim percentage must remain usable for the eligible fixture: ${JSON.stringify(trimControl)}`);
  if (await page.locator("#portfolioTrimSheet .protection-derisk__submit").count()) throw new Error("Opening portfolio trim must not expose Submit before a basket preview");
  if (args["protection-screenshot"]) await page.locator("#portfolioTrimSheet").screenshot({ path: `${args["protection-screenshot"]}-trim.png` });
  await page.locator("#portfolioTrimSheetClose").click();
  await page.locator("#protectionTile").click();
  await page.keyboard.press("Escape");
  await page.waitForFunction(() => !document.getElementById("protectionSheet")?.open);
  return { layouts, execution_warning_visible: true, comparison_is_table: true, disclosure_and_focus_retained: retained, trim_separate: true, broker_actions_clicked: false };
}


async function exerciseCashSweepDisclosure(page, bootstrap) {
  const priorServerSweep = bootstrap.snapshot.proposals.cash_sweep;
  const sweep = await page.evaluate(async () => {
    const { state } = await import("/state.js");
    const { renderCashSweepPanel } = await import("/cash-sweep.js");
    globalThis.__sweepPriorPrivacy = state.accountValueVisible;
    state.accountValueVisible = true;
    const sweep = { mode: "shadow", currency_priority: "usd_first", reserve_cushion_eur: 10000,
      reserve_state: "unavailable", reserve_reason: "reserve_calibration_required: operational funding is not commissioned", trace_state: "recorded",
      operational_funding: { source: "live_partial", state: "partial", gaps: ["stressed_margin_unavailable"], currencies: [{ currency: "USD", gaps: ["exact_option_deliverable_unavailable"] }] },
      calibration_studies: [{ sessions: 1, source: "live_partial", state: "unavailable" }, { sessions: 2, source: "live_partial", state: "unavailable" }, { sessions: 5, source: "live_partial", state: "unavailable" }],
      currencies: [{ currency: "USD", state: "hold", cash: 50000, committed: 0, keep_cash: 5000, reason: "Calibrated funding evidence required" }],
      decision_trace: [{ at: "2099-01-05T12:00:00Z", policy_id: "synthetic", policy_version: 1, currency_priority: "usd_first",
        currencies: [{ currency: "USD", action: "hold", reason: "Calibrated funding evidence required" }] }] };
    globalThis.__sweepPriorValue = state.snapshot.proposals.cash_sweep;
    state.snapshot.proposals.cash_sweep = sweep;
    renderCashSweepPanel(sweep);
    document.getElementById("protectionSheet").showModal();
    return sweep;
  });
  // Slow CI/parallel gates may trigger a scheduled synthetic snapshot refresh.
  bootstrap.snapshot.proposals.cash_sweep = sweep;
  for (const width of [320, 390, 1280]) {
    await page.setViewportSize({ width, height: 900 });
    const evidence = await page.locator("#cashSweepPanel").evaluate((panel) => ({
      text: panel.textContent, disclosure_closed: !panel.querySelector("#cashSweepDecisionLog").open,
      horizontal_overflow: panel.scrollWidth > panel.clientWidth || document.documentElement.scrollWidth > document.documentElement.clientWidth,
    }));
    if (!evidence.text.includes("USD first") || !evidence.text.includes("reserve Unavailable") || !evidence.text.includes("free Unavailable") || !evidence.disclosure_closed || evidence.horizontal_overflow) {
      throw new Error(`Cash sweep panel failed: ${JSON.stringify(evidence)}`);
    }
    if (args["cash-sweep-screenshot"]) await page.locator("#cashSweepPanel").screenshot({ path: `${args["cash-sweep-screenshot"]}-${width}.png` });
  }
  await page.locator("#cashSweepDecisionLog > summary").click();
  if (!(await page.locator("#cashSweepHistory").innerText()).includes("Calibrated funding evidence required")) throw new Error("Cash sweep history disclosure failed");
  await page.locator("#cashSweepFundingEvidence > summary").click();
  if (!(await page.locator("#cashSweepFundingDetails").innerText()).includes("gross obligations Unavailable")) throw new Error("Cash sweep partial funding disclosure fabricated a value");
  await page.evaluate(async () => {
    const { state } = await import("/state.js");
    state.accountValueVisible = globalThis.__sweepPriorPrivacy;
    state.snapshot.proposals.cash_sweep = globalThis.__sweepPriorValue;
    document.getElementById("protectionSheet").close();
  });
  bootstrap.snapshot.proposals.cash_sweep = priorServerSweep;
}


async function exerciseProtectionRiskRendering(page, bootstrap = null) {
  if (bootstrap) {
    // Force the formerly intermittent race: the existing fallback response
    // arrives after the local fixture patch and replaces its entire snapshot.
    await page.evaluate(async () => {
      const { state } = await import("./state.js");
      const { refreshBootstrapIfSSEUnavailable } = await import("./lifecycle.js");
      while (state.fallbackRefreshBusy) await new Promise((resolve) => setTimeout(resolve, 10));
      const smoke = globalThis.__canarySmoke;
      smoke.holdNextBootstrap = true;
      smoke.pendingFallback = refreshBootstrapIfSSEUnavailable();
    });
    await page.waitForFunction(() => typeof globalThis.__canarySmoke.releaseBootstrap === "function", { timeout: 5000 });
  }
  const fixture = await page.evaluate(() => {
    const positionsCoverage = {
      status: "review",
      counts: { unprotected: 1, orphaned_order: 1 },
      unprotected_notional_base: 123,
      unprotected_notional_base_currency: "USD",
      by_underlying: [{
        underlying: "SMOKE",
        state: "unprotected",
        position_quantity: 10,
        unprotected_quantity: 10,
        unprotected_notional_base: 123,
        unprotected_notional_base_currency: "USD",
      }, {
        underlying: "PART",
        state: "partial",
        position_quantity: 40,
        protected_quantity: 25,
        unprotected_quantity: 15,
        unprotected_notional_base: 456,
        unprotected_notional_base_currency: "USD",
        orders: [{
          symbol: "PART",
          order_type: "TRAIL",
          tif: "GTC",
          stop_price: 31.5,
        }],
      }, {
        underlying: "COVER",
        state: "covered",
        position_quantity: 8,
        protected_quantity: 8,
        orders: [{
          symbol: "COVER",
          order_type: "TRAIL",
          tif: "GTC",
          stop_price: 50,
        }],
      }],
      largest_unprotected: [{
        underlying: "SMOKE",
        state: "unprotected",
        unprotected_notional_base: 123,
        unprotected_notional_base_currency: "USD",
      }],
      orphaned_orders: [{
        symbol: "OLD",
        order_type: "TRAIL",
        remaining: 100,
        reconciliation_state: "position_mismatch",
        last_message: "current position 0 no longer supports close-only protective order remaining 100; broker reconciliation required",
      }],
    };
    const stressCoverage = {
      status: "review",
      counts: { unprotected: 1 },
      unprotected_notional_base: 999,
      unprotected_notional_base_currency: "USD",
      largest_unprotected: [{
        underlying: "CANARY",
        state: "unprotected",
        unprotected_notional_base: 999,
        unprotected_notional_base_currency: "USD",
      }],
    };
    const apply = globalThis.__canarySmoke?.applySnapshotPatch;
    if (!apply) {
      throw new Error("smoke snapshot patch hook is unavailable");
    }
    const patch = {
      account: { base_currency: "USD" },
      positions: {
        authority: { availability: "available", freshness: "current", scope: { account_id: "SYNTHETIC-PAPER", account_mode: "paper" } },
        stocks: [{ symbol: "SMOKE", con_id: 9000, quantity: 10 }],
        portfolio: { base_currency: "USD", dollar_delta_base: 1000 },
        protection_coverage: positionsCoverage,
      },
      stress: {
        portfolio_fit: "low",
        portfolio: { protection_coverage: stressCoverage },
        protection_coverage: stressCoverage,
      },
      proposals: {
        account_id: "SYNTHETIC-PAPER", account_mode: "paper",
        as_of: new Date().toISOString(),
        counts: { total: 3, actionable: 3, trailing_stop: 2, option_loss_exit: 1 },
        proposals: [{
          key: "smoke-trail",
          revision: "smoke",
          bucket: "trailing_stop",
          state: "generated",
          symbol: "SMOKE",
          sec_type: "STK",
          action: "SELL",
          quantity: 10,
          max_quantity: 10,
          position_quantity: 10,
          position_effect: "close",
          order_type: "TRAIL",
          tif: "GTC",
          contract: { con_id: 9000, symbol: "SMOKE", sec_type: "STK", currency: "USD" },
          trail: { trailing_percent: 10, initial_stop_price: 90 },
          trail_sizing: { chosen_pct: 10, fallback: true, policy_min_pct: 2, policy_max_pct: 15 },
          execution_semantics: {
            reference_side: "bid",
            trigger_method_label: "last",
            trigger_effect: "market_order_when_triggered",
            price_guarantee: "stop_price_is_not_execution_price",
          },
          stop_risk: {
            estimated_loss_base: 100,
            base_currency: "USD",
            estimated_loss_pct_nlv: 0.5,
            gap_scenario: {
              gap_pct: 7.5,
              estimated_loss_base: 145,
              estimated_loss_pct_nlv: 0.7,
            },
          },
          stop_ladder: [{
            label: "5%",
            kind: "fixed_5pct",
            percent: 5,
            stop_price: 95,
            estimated_loss_base: 50,
          }, {
            label: "10%",
            kind: "fixed_10pct",
            percent: 10,
            stop_price: 90,
            estimated_loss_base: 100,
          }, {
            label: "policy chosen",
            kind: "policy_chosen",
            percent: 10,
            stop_price: 90,
            estimated_loss_base: 100,
          }, {
            label: "ATR candidate",
            kind: "atr_candidate",
            percent: 12,
            stop_price: 88,
            estimated_loss_base: 120,
          }],
        }, {
          key: "smoke-option-loss",
          revision: "smoke",
          bucket: "option_loss_exit",
          state: "generated",
          symbol: "SYNLOSS",
          sec_type: "OPT",
          action: "SELL",
          quantity: 2,
          max_quantity: 2,
          position_quantity: 2,
          position_effect: "close",
          order_type: "LMT",
          tif: "DAY",
          contract: { con_id: 9001, symbol: "SYNLOSS", sec_type: "OPT", currency: "USD", expiry: "20260918", strike: 100, right: "C" },
          option_exit: { kind: "loss_exit", intent: "directional", economic_role: "directional", dte: 31, return_pct: -62, loss_exit_pct: 60 },
        }, {
          key: "smoke-option-profit",
          revision: "smoke",
          bucket: "trailing_stop",
          state: "generated",
          symbol: "SYNPROFIT",
          sec_type: "OPT",
          action: "SELL",
          quantity: 1,
          max_quantity: 1,
          position_quantity: 1,
          position_effect: "close",
          order_type: "TRAIL LIMIT",
          tif: "DAY",
          contract: { con_id: 9002, symbol: "SYNPROFIT", sec_type: "OPT", currency: "USD", expiry: "20260918", strike: 100, right: "C" },
          option_exit: { kind: "profit_trail", intent: "directional", economic_role: "directional", dte: 31, return_pct: 55, profit_arm_gain_pct: 50, locked_gain_pct: 5, initial_locked_gain_pct: 7 },
		  trail: { offset_type: "percent", trailing_percent: 30, initial_stop_price: 1.1, limit_offset: 0.05 },
          trail_sizing: { method: "option-profit-lock-v1", chosen_pct: 30, selected_by: "policy_default", policy_min_pct: 20, policy_max_pct: 50 },
          execution_semantics: { reference_side: "bid", trigger_method_label: "broker default", trigger_effect: "limit_order_when_triggered", price_guarantee: "stop_limit_can_leave_position_unfilled" },
        }],
      },
    };
    apply(patch, { protectionOpen: true, portfolioDetailOpen: true, stressDetailOpen: true });
    return patch;
  });
  // Publish the fixture to the intercepted server, drain the older response,
  // then render the new server snapshot. Updating the response object alone
  // cannot invalidate an already serialized fallback response.
  if (bootstrap) {
    for (const [key, value] of Object.entries(fixture)) bootstrap.snapshot[key] = { ...bootstrap.snapshot[key], ...value };
    await page.evaluate(async () => {
      const smoke = globalThis.__canarySmoke;
      smoke.releaseBootstrap();
      await smoke.pendingFallback;
      const { bootstrap: refresh } = await import("./lifecycle.js");
      if (!await refresh({ quiet: true })) throw new Error("synthetic fixture bootstrap failed");
      smoke.releaseBootstrap = null;
      smoke.pendingFallback = null;
    });
  }
  await page.waitForFunction(() => {
    const portfolio = document.getElementById("portfolioDetailList")?.textContent?.toLowerCase() || "";
    const stress = document.getElementById("stressDetailGrid")?.textContent?.toLowerCase() || "";
    return document.querySelector(".protection-row__risk-ticket") &&
      document.querySelector(".protection-row__ladder") &&
      document.querySelector(".protection-coverage-ledger") &&
      portfolio.includes("protection coverage") &&
      stress.includes("protection coverage");
  }, { timeout: 5000 });
  const info = await page.evaluate(() => ({
    noStop: document.getElementById("protectionNoStopExposure")?.textContent?.trim() || "",
    riskTicket: document.querySelector(".protection-row__risk-ticket")?.textContent?.replace(/\s+/g, " ").trim() || "",
    ladder: document.querySelector(".protection-row__ladder")?.textContent?.replace(/\s+/g, " ").trim() || "",
    coverageLedger: document.querySelector(".protection-coverage-ledger")?.textContent?.replace(/\s+/g, " ").trim() || "",
    optionRows: [...document.querySelectorAll(".protection-row")]
      .map((row) => row.textContent?.replace(/\s+/g, " ").trim() || "")
      .filter((text) => text.includes("Option loss exit") || text.includes("Option profit trail")),
	optionStockStopArtifacts: [...document.querySelectorAll(".protection-row")]
		.filter((row) => /Option (loss exit|profit trail)/.test(row.textContent || ""))
		.filter((row) => {
			const ticket = row.querySelector(".protection-row__risk-ticket")?.textContent || "";
			return Boolean(row.querySelector(".protection-row__ladder")) || /est\. loss|gap .*NLV|trigger becomes market/i.test(ticket);
		}).length,
    portfolioDetail: document.getElementById("portfolioDetailList")?.textContent?.replace(/\s+/g, " ").trim() || "",
    stressDetail: document.getElementById("stressDetailGrid")?.textContent?.replace(/\s+/g, " ").trim() || "",
  }));
  await assertVisibleRenameContract(page);
  if (!info.noStop.includes("123") || info.noStop.includes("999")) {
    throw new Error(`Protection no-stop exposure should use positions.protection_coverage, not stress context: ${JSON.stringify(info)}`);
  }
  for (const text of ["trigger bid / last", "est. loss", "7.5% gap", "trigger becomes market"]) {
    if (!info.riskTicket.includes(text)) {
      throw new Error(`Protection risk ticket missing ${JSON.stringify(text)}: ${JSON.stringify(info.riskTicket)}`);
    }
  }
  for (const text of ["Stop ladder", "5%", "10%", "Policy", "ATR"]) {
    if (!info.ladder.includes(text)) {
      throw new Error(`Protection ladder missing ${JSON.stringify(text)}: ${JSON.stringify(info.ladder)}`);
    }
  }
  if (info.optionRows.length !== 2 || !info.optionRows.some((text) => text.includes("Option loss exit") && text.includes("DAY limit close") && text.includes("Preview exit")) ||
		!info.optionRows.some((text) => text.includes("Option profit trail") && text.includes("armed at +50.0%") && text.includes("native 30.0% premium trail") && text.includes("Preview trail"))) {
    throw new Error(`Option exit rows did not render approved semantics: ${JSON.stringify(info.optionRows)}`);
  }
	if (info.optionStockStopArtifacts !== 0) {
		throw new Error(`Option exit rows must not inherit stock-stop loss ladders: ${JSON.stringify(info)}`);
	}
  const coverageLedgerLower = info.coverageLedger.toLowerCase();
  for (const text of ["smoke", "unprotected", "part", "partial", "cover", "covered", "old", "reconcile required"]) {
    if (!coverageLedgerLower.includes(text)) {
      throw new Error(`Protection coverage ledger missing ${JSON.stringify(text)}: ${JSON.stringify(info.coverageLedger)}`);
    }
  }
  const portfolioDetailLower = info.portfolioDetail.toLowerCase();
  for (const text of ["protection coverage", "largest unprotected", "stale protective orders"]) {
    if (!portfolioDetailLower.includes(text)) {
      throw new Error(`Portfolio protection coverage detail missing ${JSON.stringify(text)}: ${JSON.stringify(info.portfolioDetail)}`);
    }
  }
  if (!info.stressDetail.toLowerCase().includes("protection coverage")) {
    throw new Error(`Stress detail does not include protection coverage context: ${JSON.stringify(info.stressDetail)}`);
  }
  return info;
}

