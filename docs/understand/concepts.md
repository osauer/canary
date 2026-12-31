# Concepts

Updated: 2026-12-06 11:15 CET

What Canary's market, portfolio and risk measurements mean and where each one
can mislead. Definitions live in the [Glossary](glossary.md), freshness and
missing-data rules on [Sensors](sensors.md), and exact regime thresholds in the
[regime dashboard contract](../internals/regime-dashboard.md).

## Market calendars

Embedded official exchange calendars answer whether a market is in regular
session right now and when it next opens or closes, with no Interactive Brokers
(IBKR) socket call. Session state comes from the calendar, never from a quote's
feed state. Every calendar starts on `2026-01-01` and covers up to 400 days per
query; dates outside coverage return `state: "unknown"` rather than guessing
from weekdays.

| `--market` | Market (response token) | Local regular session | Coverage ends |
| --- | --- | --- | --- |
| `us` | US cash equities, NYSE/Nasdaq (`us_equity`) | 09:30-16:00 New York | 2028-12-31 |
| `us-options` | US listed options (`us_options`) | 09:30-16:15 New York | 2028-12-31 |
| `de` | Xetra cash equities (`de_xetra`) | 09:00-17:30 Frankfurt | 2028-12-31 |
| `uk` | London Stock Exchange, SETS (`uk_lse`) | 08:00-16:30 London | 2028-12-31 |
| `jp` | Tokyo cash equities (`jp_tse`) | 09:00-11:30, 12:30-15:30 Tokyo | 2027-12-31 |
| `hk` | Hong Kong cash equities (`hk_hkex`) | 09:30-12:00, 13:00-16:00 Hong Kong | 2027-12-31 |
| `sg` | Singapore securities, SGX (`sg_sgx`) | 09:00-12:00, 13:00-17:00 Singapore | 2027-12-31 |
| `au` | ASX cash equities (`au_asx`) | 10:00-16:00 Sydney | 2027-12-31 |
| `cn` | China A-shares, SSE/SZSE (`cn_ashares`) | 09:30-11:30, 13:00-15:00 Shanghai | 2026-12-31 |

For US equities (which trade almost overnight since 6 December 2026), `state`,
`is_open`, `open` and `close` describe the regular session while `extended`,
`phase` and `trade_date` (rolling at 20:00 New York) describe extended phases:

| Phase (`phase`) | New York time |
| --- | --- |
| `overnight` | 21:00 prior evening to 04:00 (none before a holiday or Friday 20:00 to Sunday 21:00; closed 20:00-21:00) |
| `pre_market` | 04:00 to 09:30 |
| `regular` | 09:30 to 16:00 (13:00 on early closes) |
| `post_market` | Regular close to 20:00 (17:00 on early closes) |

`canary calendar --symbol SPY` compares embedded hours against IBKR's contract
schedule. Auctions, non-US extended hours, unscheduled halts, futures, FX,
bonds, Eurex and per-class/overnight option hours are not modelled. China
A-shares trade via Stock Connect only when both Hong Kong and mainland venues
are open. Quotes attach `session_context` whenever calendar state explains a
frozen or absent print.

## Regime

Regime scores eight market-stress indicators into green, yellow or red bands
(tracking consecutive sessions as `streak`) and classifies one broad-market
stage:

1. VIX term structure (`VIX` vs `VIX3M` backwardation).
2. `VVIX` (demand for volatility options).
3. `HYG` vs `SPY` (high-yield credit weakening near equity highs).
4. Cash credit spreads (ICE BofA high-yield and investment-grade OAS from FRED).
5. Funding spread (90-day AA financial commercial paper minus 3-month T-bill).
6. `USD/JPY` weekly move (yen carry unwind proxy).
7. Dealer gamma ([Gamma](#gamma)).
8. S&P 500 breadth ([Breadth](#breadth)).

Interpretation rules:
- Red on one row is not confirmed stress: only volatility, funding and cash
  credit spreads act as witnesses that can open a warning on their own (plus an
  intraday tape move of `SPY` down >= 1.5% or `VIX` up >= 10%). `HYG/SPY`,
  `USD/JPY`, gamma and breadth only co-sign an active witness.
- `data_quality` means required evidence is missing or contradictory, never
  calm.
- Thresholds marked `heuristic` or `pending_backtest` are starting bounds, not
  calibrated forecasts.
- Gamma and breadth report `computing` while initial calculations run.

## Stress

Stress joins Regime with your account and holdings to return `stand_down`,
`watch`, `defend`, `rebalance`, `deploy` or `confirm_inputs`:

- `defend` requires confirmed market pressure, portfolio exposure to it, and
  current inputs; account losses or margin pressure alone produce `rebalance`
  or `watch`.
- `confirm_inputs` flags missing or stale inputs and overrides every other row.
- `portfolio.held_stress[]` flags held positions with large daily losses
  relative to net liquidation value (NLV), concentrated near-expiry option
  delta, or degraded quotes.
- Concentration, net exposure and margin headroom reuse rulebook rules 1, 15,
  16 and 19 directly ([The rulebook](rulebook.md#one-measure-each)).

## Mandate

When `risk-policy.toml` defines `[mandate]`
([Writing a risk policy](risk-policy.md#what-each-section-governs)),
`canary mandate` compares two whole-book figures:

- Loss measure: current value of long options (excluding hedge-listed index
  puts, which are shown separately as protection), plus cash loss to working
  stops/trails on covered share lines, plus a held index-hedge future's loss on
  a 10% adverse index move (or to its full-line working stop). Unstopped share
  lines contribute zero to this sum and are flagged explicitly.
- Loss room: `max_loss_pct` of the
  [budget base](glossary.md#capital-and-the-mandate) minus drawdown already
  taken.

The verdict reads `within` while loss measure stays inside loss room and no
issuer breaches its single-name gap cap, `reduce` when either breaches, and
`unknown` when an input is missing. Order effects:

- Risk-adding stock or ETF buys are refused (`mandate_budget`) when the verdict
  is `unknown` or older than 5 minutes, when the order breaches loss room or
  deepens a gap breach, when zero room remains at maximum loss, or when a
  [sleeve](glossary.md#capital-and-the-mandate) exceeds its risk allocation.
- Option buys are refused by premium caps (`mandate_premium`,
  [The rulebook](rulebook.md#limits-that-refuse-or-hold-orders)) and by
  `mandate_budget` when no verdict exists or it exceeds 5 minutes old, when
  zero room remains at maximum loss, or while the owner sleeve's stop is
  latched; `unknown` verdicts, room, gap breaches and sleeve allocation attach
  preview warnings without blocking option buys.
- Two consecutive scheduled `reduce` verdicts 5 to 15 minutes apart draft a
  forced-reduction batch to 95% of loss room, awaiting manual confirmation
  unless `mandate_reduction` is pre-authorised and armed
  ([Forced reduction](../operate/protection.md#forced-reduction)).

Separately, the read-only regime gate scores three settled US daily closes
(`SPY` above its 10-month average, > 50% of S&P 500 above their 50-day average,
`HYG` above its 50-day average: 3/3 full size, 2/3 half, <= 1 no new entries)
to size [`canary strategy-one`](../reference/cli.md#canary-strategy-one) (a
read-only momentum and leadership entry-plan screen holding no risk allocation
and placing no orders); no order-sending path reads it.

## Portfolio allocation

`canary portfolio` (`canary_portfolio`) reports signed market value by asset
class and GICS sector as a share of NLV (not directional exposure: a long put
has positive premium weight here, whereas `portfolio.exposure_base[].dollar_delta_base`
in `canary positions` reports directional delta):

- Sector resolution checks embedded fund tables (`SPY`, `QQQ`, `IWM`), broker
  fund type, Wikipedia S&P 500 sectors, and broker industry/category mappings
  before falling back to `Unclassified` (options inherit their underlying's
  sector; first-read lookups exceeding 20s resolve on the next call).
- Look-through decomposes only `SPY`, `QQQ` and `IWM` using dated embedded
  weights (`look_through[]`); other funds group under `Funds (no look-through)`.
- Stale prices or missing FX rates leave rows unvalued (`coverage_status: "partial"`),
  never zero; delisted or unquoted holdings appear in `defunct_excluded` /
  `unquoted_excluded` while remaining in `canary positions`.

## Market events

Market events annotate or block protection proposals on held or queried stocks
and ETFs; they never suggest opening trades. An empty flag list is conclusive
only when source health is current ([Sensors](sensors.md#market-events)), and
SEC Rule 201 short-sale restrictions are not read.

| Flag | Trigger | Proposal effect |
| --- | --- | --- |
| `borrow_inventory_tight` | IBKR shortable shares <= 10,000 (tight) or <= 1,000 (scarce) | Context for covering shorts |
| `borrow_fee_extreme` | IBKR short-stock FTP annualised fee >= 50% (never inferred from inventory) | Context for held shorts |
| `reg_sho_threshold` | Listed on Nasdaq's Reg SHO threshold list (other venues unread) | Context |
| `luld_pause` | Active or recent Limit Up-Limit Down volatility pause | Active blocks preview/submit; recent warns |
| `halt_regulatory_or_news` | Active or recent regulatory or news halt | Active blocks preview/submit; recent warns |

## Protective stops

If a partial manual sale in Trader Workstation (TWS) reduces a holding while a
resting stop keeps its original size, triggering that stop closes the remainder
and flips the position short. Canary flags oversized stops as critical and
proposes shrinking them to held shares. In trading builds, the daemon shrinks
or cancels stops Canary itself placed and links Canary sales via
one-cancels-all groups so the two never double-sell
([Protection](../operate/protection.md#protective-stop-exemption-and-guard));
manual TWS stops are reported and never modified automatically.

## Gamma

Modelled dealer gamma estimates option-hedging convexity (positive damps moves,
negative amplifies them, with no directional claim):

- Modelled, not observed: assumes dealers are net long calls and short puts
  from raw open interest, with zero rates/dividends on a sampled chain.
- Read the sign at spot rather than relative to a single zero-gamma crossing
  (profiles can cross zero multiple times; within 2% of a crossing is
  transitional).
- `SPX` is primary and `SPY` corroborates (kept on separate price scales; `SPY`
  alone is labelled a proxy). `0DTE`, `1-7d` and longer buckets can hold
  opposite signs; `gamma_total_abs` measures gross sampled 1%-move convexity
  and `top_strikes` lists single contracts.
- The ~30-day 25-delta put-minus-call implied-volatility skew is descriptive
  context and moves no threshold.

## Breadth

Computed from daily bars of S&P 500 constituents (since retail IBKR feeds omit
official breadth indices), excluding members with insufficient history from the
denominator:

- Percent above 50-day average: green > 55%, red < 40% (narrow rallies show < 40%
  near index highs).
- Percent above 200-day average and 52-week net new highs (`net_new_highs_pct`):
  companion context.
- Initial build takes roughly 75 minutes under IBKR history pacing and refreshes
  once after each US close (S&P 500 only).
