# Concepts

Updated: 2026-12-06 11:15 CET

What each measurement means for your book and where it misleads. Terms are in
the [Glossary](glossary.md). How fresh a reading is and what a missing one
means is on [Sensors](sensors.md). The regime row thresholds are in the
[regime dashboard contract](../internals/regime-dashboard.md).

## Market calendars

A calendar answers one question: is this market in its official session now,
and if not, when does it resume? The schedules are embedded official exchange
calendars, so the answer needs no broker connection. The exchange calendar
decides whether a market is open; the gateway's quote state never does.

Every calendar starts on 2026-01-01.

| `--market` | Market (response token) | Local regular session | Coverage ends |
| --- | --- | --- | --- |
| `us` | US cash equities, NYSE/Nasdaq (`us_equity`) | 09:30–16:00 New York | 2028-12-31 |
| `us-options` | US listed options (`us_options`) | 09:30–16:15 New York | 2028-12-31 |
| `de` | Xetra cash equities (`de_xetra`) | 09:00–17:30 Frankfurt | 2028-12-31 |
| `uk` | London Stock Exchange, SETS (`uk_lse`) | 08:00–16:30 London | 2028-12-31 |
| `jp` | Tokyo cash equities (`jp_tse`) | 09:00–11:30, 12:30–15:30 Tokyo | 2027-12-31 |
| `hk` | Hong Kong cash equities (`hk_hkex`) | 09:30–12:00, 13:00–16:00 Hong Kong | 2027-12-31 |
| `sg` | Singapore securities, SGX (`sg_sgx`) | 09:00–12:00, 13:00–17:00 Singapore | 2027-12-31 |
| `au` | ASX cash equities (`au_asx`) | 10:00–16:00 Sydney | 2027-12-31 |
| `cn` | China A-shares, SSE/SZSE (`cn_ashares`) | 09:30–11:30, 13:00–15:00 Shanghai | 2026-12-31 |

US stocks also trade outside the regular session, and since 6 December 2026
through most of the night. The `us` calendar keeps `state`, `is_open`, `open`
and `close` for the regular session and adds the rest beside them:

| Phase (`phase`) | New York time |
| --- | --- |
| Night (`overnight`) | 21:00 the evening before to 04:00 |
| Pre-market (`pre_market`) | 04:00 to 09:30 |
| Regular (`regular`) | 09:30 to 16:00, to 13:00 on an early close |
| After-hours (`post_market`) | The close to 20:00, to 17:00 on an early close |

Each session date carries these windows as `extended`. The session for the
asked instant carries `phase` and `trade_date`, the session date a trade at
that instant belongs to; it rolls at 20:00. Nothing trades between 20:00 and
21:00 or from Friday 20:00 to Sunday 21:00, and there is no night session on
the evening before a holiday.
`canary calendar --symbol SPY` adds the hours the broker's own record lists
for that stock, to check the calendar against.

What the calendars leave out:

- A date outside coverage returns `state: "unknown"`. Canary does not guess
  from the weekday. A request covers at most 400 calendar days.
- Only ordinary cash sessions are modelled, with early closes and lunch
  breaks, and the US stock phases above. Auctions, other markets' extended
  sessions, unscheduled halts, futures, FX, bonds, Eurex and per-class or
  overnight option hours are not.
- China A-shares reach an IBKR account through Stock Connect, which trades
  only when Hong Kong and the mainland are both open. Check the HKEX Stock
  Connect calendar near a holiday.

A quote carries a `session_context` block when the session state explains why
it is frozen, old or missing.

## Regime

The regime result reads eight rows, each a different channel of market stress,
and classifies them into one regime stage.

1. **VIX term structure** (VIX against VIX3M). Short-dated volatility priced
   above three-month volatility is the stress pattern.
2. **VVIX.** Demand for options on volatility itself.
3. **HYG against SPY.** High-yield credit weakening while equities hold near
   their highs.
4. **Credit spreads.** ICE BofA high-yield and investment-grade spreads from
   FRED. Slower than HYG, and not an ETF price.
5. **Funding spread.** 90-day AA financial commercial paper minus the 3-month
   T-bill.
6. **USD/JPY weekly move.** A fast yen rise marks the unwinding of
   yen-funded positions.
7. **Dealer gamma.** See [Gamma](#gamma).
8. **S&P 500 breadth.** See [Breadth](#breadth).

Each row reads green, yellow or red and counts consecutive sessions in that
band as `streak`. How to read the result:

- **Red is not confirmed stress.** Among the rows, only volatility, funding
  and cash credit spreads can open a warning. The HYG/SPY proxy, USD/JPY,
  gamma and breadth count only beside one of those three. This stops one
  noisy proxy from setting the stage. The day's tape opens a warning without
  any row: SPY down 1.5% or more, or VIX up 10% or more.
- **`data_quality` is not calm.** It means required evidence is missing or
  contradictory.
- **The thresholds are starting assumptions.** Those marked `heuristic` or
  `pending_backtest` have not been calibrated against history.
- Gamma and breadth take minutes to hours to compute. Until a result exists
  they report `computing`, which is progress and not a reading.

## Stress

Stress asks whether today's market state matters for the book you hold. It
combines the regime result with your account and positions and returns an
action: `stand_down`, `watch`, `defend`, `rebalance`, `deploy` or
`confirm_inputs`.

- `defend` needs confirmed market pressure, a book that is exposed to it, and
  usable inputs. Your own losses or margin pressure never count as market
  confirmation; alone they give `rebalance` or `watch`.
- `confirm_inputs` means a required input is missing or old. Read that before
  anything else in the result.
- `portfolio.held_stress[]` lists held names with a large daily loss against
  NLV, a concentration of option delta near expiry, or a degraded quote. It
  covers existing positions only.
- Concentration, net exposure and margin headroom in the stress result are
  the rulebook's rules 1, 15, 16 and 19. Stress keeps no levels of its own
  ([The rulebook](rulebook.md#one-measure-each)).

## Mandate

The mandate bounds how much the whole book may lose. It runs only when the
risk policy has a `[mandate]` table
([Writing a risk policy](risk-policy.md#what-each-section-governs)).
`canary mandate` shows the verdict, the reduction's state and the regime gate.

It compares two figures.

- **Loss measure.** The value of every bought option, plus the cash loss to
  the stop of every share line that a working stop or trail covers, plus a
  held index-hedge future's loss in a 10% index move against it (or to its
  stop when a working stop covers the whole line). A long put on a
  hedge-listed index is protection: its value is shown beside the measure and
  left out. **A share line without a stop counts nothing**, and is named.
- **Loss room.** `max_loss_pct` of the
  [budget base](glossary.md#capital-and-the-mandate), less the drawdown
  already taken.

The verdict reads `within` while the measure is inside the room and no single
name breaches its gap cap, the loss allowed if that name gaps. It reads
`reduce` when either fails and `unknown` while an input is missing.

What the verdict does to orders:

- A stock or ETF order that adds risk is refused with `mandate_budget` while
  the verdict is `unknown` or more than five minutes old, when it would take
  the measure over the room or deepen a gap breach, when no room is left at
  the maximum loss, or when it takes a
  [sleeve](glossary.md#capital-and-the-mandate) over its risk allocation.
- An option buy is judged differently. The premium limits refuse it
  (`mandate_premium`, see
  [The rulebook](rulebook.md#limits-that-refuse-or-hold-orders)), and
  `mandate_budget` refuses it when there is no verdict or the verdict is more
  than five minutes old, when no room is left at the maximum loss, or while
  your own sleeve's stop is engaged. Everything else in the first bullet (an
  `unknown` verdict, the room, a gap breach, the sleeve's allocation) is a
  warning on the option buy's preview and does not stop it.
- Two consecutive scheduled `reduce` verdicts, between five and fifteen
  minutes apart, start a forced reduction: one batch of reduce-only orders
  that cuts the book to 95% of the room. The rows wait for your confirmation
  unless `mandate_reduction` is pre-authorised and an arming stands.
  [Forced reduction](../operate/protection.md#forced-reduction) has the
  order of cuts and what it never sells.

**Regime gate.** Three readings on the latest settled US close: SPY above its
ten-month average, more than half of S&P 500 stocks above their 50-day
average, and HYG above its 50-day average. Three on gives full size, two
half, one or none no new entries. `canary strategy-one`, a read-only screen
of trade plans, sizes them by it. No strategy that places orders reads it, so
it changes no order. It is not the regime stage.

## Portfolio allocation

`canary portfolio` and `canary_portfolio` show where the money sits: signed
market value by asset class and by sector, as a share of NLV, so the book
adds up with its cash.

- **This is not directional risk.** An option counts at its premium value, so
  a long put is a positive asset here. The delta-weighted figure is
  `portfolio.exposure_base[].dollar_delta_base` in the positions result.
- **Sectors** follow GICS. A name is classified by the first source that has
  an answer: the embedded fund table (SPY, QQQ, IWM), the broker's fund type,
  Wikipedia's sector for S&P 500 names, then a fixed map from the broker's
  industry and category. Anything else is Unclassified. Options take their
  underlying's sector.
- **Look-through** applies to SPY, QQQ and IWM only, at dated embedded
  weights. `look_through[]` names each fund's `as_of` and `source`. Every
  other fund is pooled as "Funds (no look-through)".
- **A row with a missing input shows no percentage.** A stale price or a
  missing currency rate is unvalued, never zero. `coverage_status` reads
  `partial` when that happens.
- Holdings the broker no longer quotes are left out and counted in
  `defunct_excluded` and `unquoted_excluded`. They stay in `canary positions`.
- On the first read of a broker session, names whose classification has not
  arrived within 20 seconds read Unclassified and resolve on the next call.

## Market events

Market events flag borrow, threshold-list and halt conditions on a held or
requested stock or ETF. The flags annotate or block a protection proposal.
They never produce a recommendation to open or add a position.

| Flag | Fires when | Effect |
| --- | --- | --- |
| `borrow_inventory_tight` | IBKR shortable shares are 10,000 or fewer (tight) or 1,000 or fewer (scarce) | Context for covering an existing short |
| `borrow_fee_extreme` | IBKR's short-stock file reports an annualised fee of 50% or more | Context for an existing short. Never inferred from low inventory |
| `reg_sho_threshold` | The symbol is on Nasdaq's Reg SHO threshold list | Context. Other exchanges' lists are not read, so absence is not proof |
| `luld_pause` | A LULD pause is active or recent | Active blocks proposal preview and submit; recent is a warning |
| `halt_regulatory_or_news` | A regulatory or news halt is active or recent | Active blocks; recent is a warning |

No flag does not mean no condition. An empty list is conclusive only when
each source's health shows current, complete coverage
([Sensors](sensors.md#market-events)). The short-sale restriction (Rule 201)
is not read.

## Protective stops

A stop protects only while its size matches the position. If you sell part of
a position elsewhere, for instance in TWS, the stop keeps its old size; when
it triggers it closes what is left and opens a position the other way.

Canary reports that state as critical and offers one fix: reduce the stop to
the quantity still held, through the normal preview and confirmation. For a
sell stop or trail that Canary itself placed, the daemon makes the same fix
on its own when trading is enabled, and a sale you send through Canary is
linked to that stop at the broker so the two never sell the line twice
([Protection](../operate/protection.md#protective-stop-exemption-and-guard)).
A stop placed by hand in TWS is reported and never adjusted.

## Gamma

Gamma estimates how option hedging responds to a market move. Positive
modelled gamma at the current price suggests moves are damped; negative
suggests they are amplified. It says nothing about direction.

Where it misleads:

- **It is a model, not an observed dealer book.** Calls are assumed to carry
  positive exposure and puts negative. Open interest does not show who holds
  which side.
- **Being above a zero-gamma level does not mean positive gamma.** A profile
  can cross zero several times. Read the sign at spot. Within 2% of the
  nearest crossing the reading is transitional.
- **SPX is the signal; SPY corroborates.** The two keep separate price levels
  and there is no combined figure. SPY alone is labelled a proxy.
- The 0DTE, 1–7 day and longer horizons each have their own sign. They can
  disagree: short-dated amplification inside a damping book.
- `gamma_total_abs` is gross sampled convexity for a 1% move, not net hedging
  flow. `top_strikes` are single contracts, not strike totals.
- The model uses zero rates and dividends and a sample of the chain.

The result also reports the gap between 25-delta put and call implied
volatility for the expiry nearest 30 days. A positive gap means downside
protection is priced richer. It is a price comparison, not a probability, and
it does not move any threshold.

## Breadth

Breadth shows whether an index move is broad or carried by a few large names.

- **Percent above the 50-day average** is the short-term reading. Above 55 is
  the green band and below 40 the red band, wherever the index stands. Below
  40 with the index near its highs is the narrow-rally pattern to look for;
  the band does not test for it.
- **Percent above the 200-day average** is the slower companion.
- **52-week new highs and lows**, and `net_new_highs_pct`, are context.

Canary computes all of these from the daily closes of the S&P 500
constituents, because the official breadth indices are not available on
retail data subscriptions. Each percentage carries its own denominator; a
stock without enough history is left out, not counted as below. The first
build on a new install takes about 74 minutes because of the broker's
history pacing, and the reading refreshes once a day after the US close.
Only the S&P 500 is covered.
