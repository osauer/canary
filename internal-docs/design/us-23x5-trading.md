# US 23/5 trading: impact review and migration plan

Status: partly built on branch `us-23x5` (2026-12-06 11:59 CET), on the owner's go of
2026-12-06 11:31 CET with decision 1 as recommended (no night orders).

Built: changes 1, 2, 3, 4, 5, 8 (the Edge decision date only), 12, the
simulator's phase controls from change 10, and the docs of change 11 in
English. Not built, and why:

- Change 6 (tape shocks by trade day): the VIX is not calculated between
  Sunday 21:00 and Monday 03:15, so what the shock row reads then has to be
  seen first (witness item 7).
- Change 7 (chart day): waits on witness item 4, as planned.
- Change 8, the statement-day fallback: it dates rows of every asset class
  on the statement clock; a US stock rule does not belong there.
- Change 9 (SPA chip): a visible change that needs its desktop render
  inspected; not done in this pass.
- Change 10, the rest: the simulator does not yet fill a marked order at
  night or serve hours strings in contract details.
- Changes 13 to 17: after Desk and after the witness, as planned.
- Desk's suite and `make broker-sim` against this branch were not run; the
  calendar's promise to Desk is pinned by a test in Canary instead
  (`internal/daemon/market_calendar_tradeday_test.go`).

Proof pending: the first night (2026-12-07 03:00 CET) for every behaviour
above that depends on the clock or on the broker.
Written: 2026-12-06 10:16 CET, against Canary `5ca14221` (v3.49.1 plus five
commits) and Desk pinned at Canary v3.49.1.
Revised: 2026-12-06 11:22 CET on first-hand sources (IBKR's own pages, the
exchange and data-plan texts, Cboe's and CME's hours pages) and on live
read-only readings from the connected gateway. What changed against the first
version: the schedule is now per instrument; index options turn out to trade
through the night already; the trailing-stop worst case was not supported by
IBKR's documentation and is withdrawn; the open-order check is done.

## What changes

From Sunday 2026-12-06 21:00 ET (Monday 03:00 CET) US exchanges trade stocks
23 hours a day, five days a week. The first trades carry trade date Monday
2026-12-07. Scheduled, not yet observed: at the time of writing it is Sunday
morning in New York.

| Phase | New York time | Notes |
| --- | --- | --- |
| Night (Nasdaq "Night Session", NYSE Arca "Overnight Session") | 21:00 to 04:00 | new; no opening auction; limit orders only |
| Pre-market | 04:00 to 09:30 | unchanged |
| Regular | 09:30 to 16:00 | unchanged; official close and closing auction unchanged |
| After-hours | 16:00 to 20:00 (17:00 on an early-close day) | unchanged |
| Pause | 20:00 to 21:00, Monday to Thursday | maintenance, corporate actions, trade-date roll |

- **Week.** Opens Sunday 21:00, ends Friday 20:00.
- **Trade date.** Runs 20:00 to 20:00. A trade after 20:00 carries the next
  day's trade date and settles one business day after that date. The data
  plan's text: the processor "will consider a trade date to start at 8:00
  p.m. ET on the day before Regular Trading Hours begin".
- **Holidays.** No night session on the evening before a holiday; trading
  resumes at 21:00 on the evening of the holiday, or Sunday when the holiday
  is a Friday. Arca's own rows: Thursday 2026-12-24 closes early at 17:00 and
  resumes Sunday 12-27 21:00; Friday 2027-01-01 resumes Sunday 01-03 21:00;
  Monday 2027-01-18 has no Sunday session and resumes Monday 21:00.
- **Price protection at night.** Static bands, 20% around the official close
  and the last sale as of 19:30, minimum 3 USD (1 USD under 1 USD). No
  automatic pause. A stock halted at night stays halted until the night
  session ends. A corporate-action halt (split, symbol change, dividend of 25%
  or more) is declared about 20:55 and lasts the whole night; the stock
  reopens by auction at 08:00, or after 09:30 if NYSE-listed.
- **Tape.** The consolidated tape runs Sunday 21:00 to Friday 20:00. Every
  trade outside 09:30 to 16:00 is marked as an extended-hours trade (".T"),
  counts towards volume and is left out of the day's high, low and last
  sale. Quotes are published at night; the old ban on a national best bid and
  offer before 04:00 and after 20:00 is deleted.
- **Venues.** Nasdaq, NYSE Arca, Cboe EDGX, MEMX and 24X. NYSE, NYSE American
  and the other listing venues keep their hours, but their stocks trade at
  night on the five.

### Per instrument

New York time. "Changes tonight" means changed by 23/5, not by something
earlier.

| Instrument | Trades | Changes tonight | Known from |
| --- | --- | --- | --- |
| SPY, QQQ and every US-listed stock, ADR and ETF | Sunday 21:00 to Friday 20:00, pause 20:00 to 21:00 | yes: 21:00 to 04:00 is new | Arca FAQ ("All National Market System (NMS) securities"), data-plan text |
| The same, at IBKR only | also 20:00 to 21:00 Monday to Thursday and Sunday from 18:00, on IBKR's own "Early" session | yes: replaces the OVERNIGHT venue | IBKR API documentation and FAQ |
| Options on 29 stocks and ETFs (SPY, QQQ, IWM, GLD among them) | 07:30 to 09:25, 09:30 to 16:00, then to 16:15, on Cboe C1 and NYSE American Options | no: since 2026-10-19. No session between 16:15 and 07:30 | Cboe hours page, SEC order for NYSE American |
| All other stock and ETF options | 09:30 to 16:00 (some ETF classes 16:15) | no | Cboe hours page |
| SPX, XSP, VIX, RUT options | 20:15 to 09:25, 09:30 to 16:15, 16:15 to 17:00 | no: they already trade through the night | Cboe hours page |
| S&P 500 index value (SPX) | published during the regular session; the last value held by the broker today is Friday 15:59:59 | no change announced; no S&P statement read | live reading; inferred |
| VIX index value | calculated 03:15 to 09:25 and 09:30 to 16:15; the last value held by the broker today is Friday 16:15:01 | no change found | 2024 Cboe specification, second-hand; live reading |
| ES, NQ, RTY, YM futures | Sunday 18:00 to Friday 17:00, break 17:00 to 18:00 | no | CME contract specification page; live reading (last ES trade Friday 16:59:59) |
| Bonds, bills, currencies, non-US listings | own hours | no; inferred, the rules cover NMS stocks only | no source says otherwise |

The 29 names are listed in Cboe's launch notice of 2026-10-19; they are not
repeated here. Cboe: these options do not trade in the early session
on holidays, and a class does not open before its stock has.

What the table means for a hedge at night:

- A put on an ordinary stock cannot trade from 16:00 to 09:30. The stock
  could trade without it for 9.5 hours a day before; now for 16.5.
- A put on one of the 29 cannot trade from 16:15 to 07:30: about 7.3 hours
  before, about 14.3 now.
- An SPX or VIX option trades all night. It is shut only from 17:00 to 20:15,
  so the night session adds nothing; like a short future, it is live while
  the stocks are.

Canary's options calendar is 09:30 to 16:15 for every class and says it does
not model per-class or overnight hours; `rpc.IsOptionRTH` ends at 16:00. So
Canary reads index options as shut for the thirteen hours a night in which
they trade. That predates 23/5.

### Interactive Brokers

Read on IBKR's own pages (API documentation, 10.53 release notes, the 23/5
FAQ answers, the overnight trading page) on 2026-12-06.

- **An order marked "outside regular hours" on SMART now works from 21:00 to
  20:00 the next day.** Before, 04:00 to 20:00. IBKR now calls 21:00 to 09:30
  "pre-market". A SMART order placed at night rolls on into the day.
- **Which order types.** IBKR's table: the outside-hours mark "works on LMT
  and STP LMT with DAY, GTC or IOC". Market orders are generally not accepted
  outside regular hours, and "plain Stop orders do not work outside regular
  trading hours". Trailing stops are not mentioned either way.
- **The OVERNIGHT venue ended on 2026-12-06 at 02:00 ET.** Orders resting
  there were cancelled; its two time-in-force types are gone. Old API
  versions that still route to it are redirected to the new Early venue.
- **Early session.** IBKR's own venue for 20:00 to 21:00 Monday to Thursday
  and Sunday 18:00 to 21:00; none on Friday or before a holiday. It takes
  limit orders only, addressed to exchange `EARLY` or to SMART with the new
  `includeEarly` field (API 10.53.01 and later). An order merely marked
  outside regular hours is not active there.
- **Trade date.** Trades after 20:00 count towards the next trade date. For
  SPX and VIX options IBKR starts the next session and trade date at 20:15.
- **Data.** IBKR says market data in the overnight session is free of
  charge. Its API can return an instrument's schedule (`tradingHours` and
  `liquidHours` in contract details, or a `SCHEDULE` history request).
- Not stated on any page read: how the account is margined and marked at
  night, and when daily P&L resets (the default is "instrument-specific").

### Sources and how well each is known

Read first-hand, in full or in the passages quoted:

- NYSE Arca extended-hours FAQ v5.0, November 2026.
- The data-plan amendment text in SEC release 34-104670 (hours, holiday rule,
  trade date, the ".T" mark).
- SEC release 34-104563, Nasdaq's proposed rule (session and Business Day
  definitions). The approval order was not read.
- IBKR: API documentation, API changelog, 10.53 release notes, 23/5 FAQ
  answers, overnight trading page.
- Cboe's US options hours page; CME's E-mini S&P 500 contract specification.
- SEC releases 34-106218 (NYSE American Options sessions) and 34-106469
  (options clearing in extended sessions).
- Live, through Canary, 2026-12-06 11:08 CET: the last prints held for SPY,
  SPX, VIX and ES, and the open-order read.

Second-hand: the data-plan vendor alerts (launch reminder of 2026-12-04, new
price-band flags), Cboe EDGX, MEMX and 24X details.

Sources that disagree, left as they stand:

- The index options' night session ends 09:25 on Cboe's page and 09:15 in
  IBKR's FAQ. Cboe is the exchange; IBKR's line looks old.
- NYSE's own hours page, the one Canary's calendar cites, still shows Arca
  from 04:00 to 20:00 with no night session on 2026-12-06. The Arca FAQ and
  the data-plan reminder both say tonight.

Not obtained: IBKR's schedule for SPY and SPX as the broker itself holds it
(its public product page shows none, and Canary has no read that returns the
broker's hours for a stock; change 12 adds one); Nasdaq's own launch notice;
any S&P statement on index hours; the options clearing memo; IBKR on margin
at night.

## What it does to Canary

Mapped by three read-only passes over Canary and Desk and spot-checked at the
lines named. Behaviour at night is derived from reading the code, not run.

### Can act

One thing changed what an order does, and it needs no Canary change to take
effect:

- `--outside-rth` on the explicit order path (CLI `internal/cli/order.go:76`,
  SPA `internal/app/apphttp/orders.go:173`) is passed to the broker unchanged
  (`internal/daemon/order_preview.go:757` only adds an info warning). The same
  flag now reaches the night session. An explicit limit needs no open session
  to preview (`previewNeedsOpenSession`,
  `internal/daemon/order_preview_refusal.go:104`), so one sent at night with
  the flag can fill in a thin book; one sent on a Saturday or a holiday would
  start working at 21:00 the evening before the next session; a flagged GTC
  limit works every night until it fills.
- Trailing stops: Canary's wire rules let a stock trailing stop carry the
  flag (`pkg/ibkr/place_order_proto.go`; only the fixed stop, futures and
  currencies refuse it). IBKR documents the flag for limit and stop-limit
  orders and says plain stops do not work outside regular hours; it says
  nothing on trailing stops. So what a flagged trailing stop does at night
  is `proof pending`, not known. The first version of this note called it
  the worst case; that was not supported.
- Every other order path refuses the flag: stock add, core rebalance, owner
  queue, owner exit plan, index hedge, currency leveling, bonds, option
  proposals, the fixed stop.
- Canary never routes to OVERNIGHT and never sets `includeOvernight` (the only
  mentions are a venue list in `pkg/ibkr/notice_misalignment.go:29` and the
  simulator's field table). The venue retirement breaks nothing. Canary
  cannot address the Early session either; it would need the new field.
- Nothing is working at the broker that tonight's open could wake: the open
  order read of 2026-12-06 11:11 CET, gateway connected, shows no journaled
  order and no order placed outside Canary, with that second list current.

A defect that predates the change and matters more with it:
`inferDayOrderExpiry` (`internal/daemon/order_read_model.go:758`) closes every
stock DAY order one hour after the 16:00 close. A DAY order with the flag
still works until 20:00, so from 17:00 to 20:00 Canary shows it as expired and
marks it not cancellable while the broker still holds it.

### Misreports

- **The calendar** (`internal/marketcal`) holds one 09:30 to 16:00 window per
  date and closes Saturday and Sunday by weekday (`calendar.go:181`). At night
  it says closed; on Sunday night it says weekend and next open Monday 09:30.
- **Trade phase of a print** (`internal/daemon/handlers.go:2448`): a 22:00
  print is "post_market" of the day that ended, a 01:00 print is "pre_market",
  a Sunday-night print is "closed".
- **Tape shocks** (`internal/rpc/history_index.go:2243`): a Sunday date is a
  closed date, which demotes SPY and VIX shocks. Monday to Thursday nights
  already count in full, so Sunday night is the odd one out.
- **Chart day** (`internal/daemon/market_history_store.go:133,264`): a US
  stock's day starts at 04:00 and is finished at 20:15; the night before it
  belongs to no day.
- **Fill dating.** `edgeDecisionSessions` and the fallback in
  `tradeStatementDay` date a fill by the New York calendar date, so a fill
  between 20:00 and midnight is dated a day early. Statements carry the
  broker's own date and are read first, so only the fallback is wrong.
- **SPA session chip** (`internal/app/web/shell.js:239`): "Outside regular cash
  session" and "Weekend closure" during a live night session.

### Blind

- **Halts** (`internal/daemon/data_health_collect.go:520`): watched only
  04:00 to 20:00 on session days. A halt during the night session, or the
  corporate-action halt declared at 20:55, is not due and not watched.
- **Option value at the stock's price**
  (`internal/daemon/option_value_at_stock.go:140`): computed only for
  pre-market and after-hours prints, so not for Sunday-night prints.

### Liquidity and volume

The tape counts night trades in the day's volume and leaves them out of its
high, low and last sale. What Canary reads splits in two.

Tied to the regular session, so unchanged: the SPY volume pace in the market
read (five-minute bars inside 09:30 to 16:00 only,
`internal/daemon/market_read_tags.go:131`); QQQ relative volume in the daily
tape (complete sessions); the stress read's wide-spread flags on held lines
(only while the regular session is open, `internal/stress/stress.go:660`);
spread checks on queued and proposed orders, which run when their session is
open.

Taken from the broker's running ticks, so they follow whatever IBKR does at
night (witness item 3): a quote's `volume` beside `avg_volume`, and
`day_high` and `day_low`, which the market read's held rows show as today's
regular-session range when the quote carries them
(`internal/daemon/market_read_held.go:341`). If IBKR's high and low ticks
take in night prints, those rows and their midpoint are mislabelled. The
volume label at night reads "post-market or regular session" or "pre-market
or prior session", by the calendar.

Canary does not measure night liquidity. A night quote is marked indicative
and nothing sizes against it, with one exception: an explicit limit order
needs no fresh quote to preview, which is part of owner decision 1.

Not inspected: the Edge level replay's use of the day's high and low
(`internal/edge/level_replay.go`), the technical read's volume figures.

### The hedged book at night

Canary's risk loops run around the clock on the broker's account figures and
on per-position sums. None of them knows a session. Until now the broker
re-marked stocks at 04:00 (`internal/daemon/mandate_capital.go:292`); if it
now re-marks them from 21:00, the hours in which a stock is live and its put
is frozen grow, on thinner prices: from 9.5 to 16.5 a day for an ordinary
stock option, from about 7.3 to about 14.3 for the 29 names with a 07:30
session, and not at all for index options, which trade through the night
(see "Per instrument"). The mechanism is not new (the 2026-10-19 hold came
from the 04:00 re-mark); the window and the price quality are. Whether the
broker does re-mark stocks at night, whether it delivers option marks in the
07:30 and overnight option sessions, and what it does to greeks, is witness
items 8 to 10.

So the exposure depends on what hedges the book. Stock and ETF puts are the
exposed case. Index puts and short index futures are live at night, and the
night reading of a book hedged with them should get better, not worse.
Canary does not know the difference: it treats every option as shut outside
09:30 to 16:15.

What mixes a live stock with a frozen option:

- **Broker net liquidation value**, read about once a minute at any hour
  (`internal/daemon/risk_capital_state.go:797`). It feeds the drawdown peak,
  which rises on a single reading with no confirmation (`:873`) and never
  falls; the brake latch (`:937`), which pages and refuses risk-adding
  previews; and the mandate high-water mark, which needs two readings five
  minutes apart (`mandate_capital.go:502`).
- **Dollar delta** (`internal/daemon/handlers.go:2016`): stock at its live
  mark, option at delta times the underlying from its last model tick. Feeds
  the hedge-integrity and net-exposure rules and stress.
- **Extrinsic value** (`internal/daemon/rulebook.go:968`): the frozen option
  mark less intrinsic at the live stock mark.
- **Per-name daily P&L**: stock leg live, option leg most likely not.
- **Mandate loss measure**: stock and future legs at live marks, option legs
  at the last model underlying or the previous close.

What can act or alert on that at night, in order of weight:

1. Drawdown brake: a night fall latches and pages on a loss the puts would
   partly offset; a night rally, or one thin print, raises the peak for good.
2. Mandate verdict (every two minutes), reduction rows, automatic records and
   their veto notices. Sends wait for the open.
3. Mandate hold when a large mark move cannot be recognised as one: no cash
   figure, or no portfolio update for five minutes.
4. Stress alerts: margin cushion, P&L shocks, the SPY tape shock.
5. Rulebook alerts from the rules that are not session-gated (hedge
   integrity, net exposure, extrinsic budget, margin headroom among them).
6. A pre-authorised stock trailing stop submitted at night takes its first
   stop level from the night bid (`internal/daemon/proposal_engine.go:1696`).
   No daemon proposal sets the outside-hours flag, so the stop itself should
   not trigger before 09:30 (broker behaviour, inferred).

A short index future or an index put is the opposite case: it was already
live at night while the stocks were frozen, so the two should now move
together. Inferred; it rests on witness items 8 and 9.

What is switched on in the owner's policy (files read 2026-12-06 10:42 CET,
modes only):

- `drawdown.release = "automatic"`: a latch set on a night reading releases
  itself once a verified reading is back under the block level, so it should
  clear when the puts re-mark at 09:30. Without that it would be promoted to
  confirmed, because the statement check dissolves a latch only when a cash
  flow explains it (`risk_capital_state.go:1255`). It still pages at night.
- The peak does not heal itself. The owner can correct it downward, journaled
  (`risk_capital_state.go:1004`).
- `[mandate.iv_fallback]` is written, so the mandate verdict can be measured
  at night.
- `pre_authorised` names the mandate reduction and the stock trailing stops,
  each after a 30-minute veto; stock trails are GTC. So items 2 and 6 can
  reach an order. (The daemon reported the reduction as not pre-authorised
  while the broker was down; not chased.)

Gamma. The scheduled run is unaffected: it happens only while the options
session is open (`internal/daemon/server.go:2607`), from each underlying's own
live price at that moment (`internal/daemon/gamma_zero_compute.go:1383`), and
every display uses that snapshot. Nothing compares a night price with a stored
gamma level, and nothing converts SPY to SPX. A forced run is different: it
may run with options shut (`internal/daemon/gamma_handler.go:96`), and would
now anchor on a live SPY night price beside option volatilities from the
close. Before, SPY was frozen then, so both were from the same time. For SPX
nothing moves: the index value is not published at night (the broker holds
Friday 15:59:59 today), so a forced SPX run anchors on the last regular
index value, as before, even though SPX options themselves trade then.

Also gated and unaffected: option exits, exercise eligibility, exit-plan
trails, the index-future preview and send, mandate cut steps.

### Left alone on purpose

- Regular-session logic stays as it is: readiness, queue windows, the
  closed-market preview refusal, daily P&L capture at the close, breadth,
  regime gates, Edge session stamps, settled daily bars (all read
  regular-hours daily bars and the 16:00 close, which did not change).
- Night stock quotes stay "indicative". Staleness is not left alone: a quote
  is never stale while its market is shut (`handlers.go:3611`), which is what
  lets a frozen option row pass the fresh-quote checks at night. That belongs
  to owner decision 3.
- Gateway logging stays quiet at night, and the broker maintenance window
  default stays, until the witness says otherwise.
- Option order gates, scheduled gamma, expiry caches, futures orders,
  currencies, bonds.

## Design

**One trade-day model in `internal/marketcal`.** Each US equity session date T
owns a trade day: night from 21:00 on the calendar day before T, pre-market
from 04:00, the regular window, after-hours to 20:00 (17:00 on an early
close). The trade date of an instant is the T whose trade day contains it,
with the roll at 20:00. This reproduces Arca's three holiday rows and Nasdaq's
definition ("the next calendar day is a Business Day") from the holiday table
Canary already embeds; no new table. Regular-session dates and keys do not
move, so stored keys stay valid. The model is for US stocks only: index
options roll their day at 20:15 and futures at 18:00, and neither is touched.
Canary keeps the exchanges' names (night, pre-market); IBKR's habit of
calling the whole of 21:00 to 09:30 "pre-market" is not adopted.

**The contract only grows.** A daemon installed from local main serves Desk
before Desk's pin moves, so every commit must be safe for Desk at v3.49.1.
Checked in Desk's code: the calendar decode ignores unknown fields; its two
strict decoders read its own web requests and Canary's cash-policy terms, not
sessions; its tool check compares names and the read-only mark, not tool
text. Not checked one by one: the decoders for quotes, positions and account
intraday, which also carry a session. Desk's suite and `make broker-sim`
against Canary HEAD run before the first commit lands, as the proof.
What Desk requires today, read in its code:

| Canary field | Desk's rule | Consequence |
| --- | --- | --- |
| calendar `state` | only `regular`, `early_close`, `closed`, `holiday`; anything else becomes unknown and drops the US pre-open, pre-close and close stages | no new state |
| calendar rows | one per date; two make the date unknown | no night row |
| calendar `open`, `close` | scheduled from as the regular session | stay 09:30 and 16:00 |
| calendar `windows` | must start at `open` and end at `close` | night cannot go there |
| market read `session.state` | only `pre`, `open`, `closed`; another value fails the whole read | no new value |
| signed queue terms | strict field allow-list; an unknown field refuses every queued order | no new field |
| readiness `code`, `session_state` | unknown code becomes not executable; only `after_close` ends a row | no new value |
| refusal wording "requires an open market session", "regular session is closed (…); it opens" | matched by text | wording stays |
| quote `trade_phase`, option `stock_phase` | unknown value drops the outside-hours line | new value only after Desk handles it |
| quote `session_context` | absence on SPY reads as "US open" | stays attached at night |

Additions, all optional fields:

- On each `MarketSession`: `extended` with `overnight`, `pre_market` and
  `post_market` windows.
- On the session for "now": `phase` (`overnight`, `pre_market`, `regular`,
  `post_market`, `closed`) and `trade_date`.
- `is_open` keeps meaning "the regular session is open"; the docs say so.
- Later, once Desk handles it: `trade_phase` and `stock_phase` gain
  `overnight`.

## Changes

Canary, safe for Desk at every commit:

1. Trade-day model in `internal/marketcal` (phase and trade date of an
   instant; extended windows per session date), US equities only, with the
   simulated-session override extended to match.
2. Calendar contract: the additive fields above in `internal/rpc`, the daemon
   handler, the `canary calendar` renderer and its golden, the MCP tool text.
3. Night-session order rule (owner decision 1). As recommended: a flagged
   order is sent only while the phase is pre-market, regular or after-hours
   (so not at night, in the pause, on a weekend or on a holiday, when it would
   start working at the next 21:00); the flag is refused on trailing stops,
   whose behaviour outside regular hours IBKR does not document; the preview
   warning says in words until when the order works.
4. `inferDayOrderExpiry`: a flagged DAY order's deadline is the end of
   after-hours on its trade date. Regression test first.
5. Halts watched whenever the trade-day model says stocks can trade, and from
   20:55 for corporate-action halts. Check that the halts parser
   (`internal/daemon/market_events.go`) carries a corporate-action reason; not
   inspected.
6. Tape shocks: an instant inside a trade day is on a trading date, by the
   trade-day model (Sunday night, and the evening of a weekday holiday such
   as Monday 2027-01-18). This changes when a regime stage can move: night
   prints on those evenings count in full, as weekday nights already do.
7. Chart day follows the trade day: starts at the night open. Depends on
   witness item 4.
8. Fill dating: the two places that date a fill by the calendar use the trade
   date instead: a fill's own session in `edgeDecisionSessions` and the
   fallback in `tradeStatementDay`. `mandateSessionDate` itself stays, because
   it also keys proposal renewal, the P&L reset check and statement coverage;
   only a call site that dates a fill changes. The forward-test record is not
   touched.
9. SPA chip reads `phase`: "Night session · regular session opens in …".
   Desktop render inspected.
10. Simulator (`pkg/ibkr/twssim`, `cmd/canary-sim`): phase controls added
    beside the existing open and closed ones, which keep working because
    Desk's `make broker-sim` drives them; the flag honoured; night ticks; real
    hours strings in contract details (shape from witness item 5).
11. Docs: session table in `docs/docs/understand/concepts.md`, the flag in
    `docs/docs/operate/orders.md`, market data, protection, the regime
    dashboard note, the localised editions, the plugin skill text.
12. The broker's own schedule for a stock. Every contract Canary resolves
    already comes back with IBKR's hours strings (`ResolvedOrderContract`,
    `pkg/ibkr/connector.go:3087`); only the option-call and bond paths read
    them. Return the parsed windows on an existing stock read that resolves
    the contract (the Add read does, `internal/daemon/add_contract_cache.go`;
    which read carries it is to verify, and it must not be a payload Desk
    decodes strictly). Present need: nothing in Canary can show what the
    broker says a stock's hours are, so the calendar cannot be checked
    against it.

Then, after Desk handles the new value:

13. Emit `trade_phase` and `stock_phase` `overnight`; option value at the
    stock's price covers night prints.

After the witness, and only on owner decision 3 (all three also change what
happens in today's pre-market and after-hours, where the same mix exists):

14. State that ratchets (the drawdown peak, the mandate high-water mark)
    advances only on a reading taken while the options session is open, when
    every leg is marked. Figures shown outside that window say so.
15. Order sizing does not rest on an unmarked leg: an option row outside its
    session is not a fresh quote for the mandate reduction and the budget
    rows, and a trailing stop is not seeded from a night quote.
16. A forced gamma run with options shut takes its spot from the last
    options-session price Canary holds, so spot and volatilities are from the
    same time.

Separate from 23/5, after witness items 9 and 10, and only if the broker
delivers those sessions:

17. Per-class option sessions in the options calendar: the overnight and
    curb sessions of index options and the 07:30 session of the 29 names.
    With it, the option value at the stock's price
    (`internal/daemon/option_value_at_stock.go:192`), which assumes an
    option's mark dates from the stock's regular close: for the 29 names
    that fails between 07:30 and 09:25 if the broker delivers live marks.
    Until then "option market shut" in changes 14 to 16 is wrong for index
    options at night, in the safe direction: it holds state still while the
    hedge is in fact marked.

Desk (its own repository, its own session):

- Label `overnight` in the menu watch, the web phase helper, the option
  panel and the Swift self-check.
- Read Canary's `phase` instead of deriving "Pre-market" and "Post-market"
  from open and close; stop labelling night bars "pre_market".
- Briefing prompts: the night session is exchange trading, not only futures.
- Pin to the release with `make pin-canary`.

Not needed: any wire change. `includeEarly` matters only if IBKR's Early
session (20:00 to 21:00, Sunday from 18:00) is wanted; it would need the
10.53 API definitions (10.37.02 is installed locally) and a protocol bump.
The installed TWS is a 10.50 build dated 2026-12-03; IBKR asks for versions
released around 2026-12-01 and names 10.53 for the new field. That the
installed build is recent enough is inferred from its date.

Not inspected, each a line item to read before its change: the localised
docs, `skills/` and `claude-plugin/`, the OpenD connector and its simulator
(hard-coded 09:30 to 16:00), `proposal_automatic.go`, `strategy_orders.go`,
exercise and assignment reconciliation, the earnings rules, core rebalance
sizing from current marks, most of `internal/mandate`, the alert episode
registry, and the `aviary` and `lab` consumers (they read `canary brief --json`, daily
bars and the scorecard, none of which changes shape).

## Tests

- Unit, table-driven, for the trade-day model: the Sunday open, Arca's three
  holiday rows, a mid-week holiday, an early close, the 20:00 roll.
- Regression tests that fail on today's code: flagged DAY order read as
  expired at 18:00; halts not watched at 22:00; Sunday 21:30 print "closed";
  Sunday 21:30 a closed tape date.
- A contract test in Canary that pins the promise to Desk: for every US row,
  `state`, `open`, `close` and `windows` are what v3.49.1 served.
- Goldens: `canary calendar`, the order preview warning.
- `make test-sim` scenarios: a flagged limit at night, and one on a weekend
  afternoon (refused, or working from 21:00 if decision 1 goes the other
  way); a plain DAY order placed at night rests
  until 09:30 and is not read as expired; a flagged DAY order placed
  pre-market stays open and cancellable until 20:00.
- Desk: its full suite and `make broker-sim` against Canary HEAD before the
  Canary install, again after the pin bump.
- Gates: `make test`, `make check`, `make test-sim`, release tier (an order
  gate changes). `make store-compat-check` and the Edge baseline diff if
  change 8 alters what is stored.

## First-night witness

Read-only, with the gateway connected, from Sunday 18:00 ET (Monday 00:00
CET), when IBKR's Early session and the futures open, through the first night
session (from Monday 03:00 CET) to the regular open. Each observation settles
a choice above. The witness is not free of effect: a connected gateway at
night is also what lets the peak rise on a night mark and the pre-authorised
rows run. A wrong peak can be corrected downward afterwards; read the risk
journal for `adjusted_peak_advanced` entries from the night before trusting
the peak.

Baseline, read 2026-12-06 11:08 CET with everything shut: SPY's last print is
Friday 19:59:57 and Canary labels it after-hours; SPX holds Friday 15:59:59,
VIX 16:15:01, the front ES future 16:59:59; the calendar says weekend, next
open Monday 09:30; no order is open.

1. Did the session open at all: does SPY print after Sunday 21:00, and does
   it print between 18:00 and 21:00 on IBKR's Early session?
2. Do SMART quotes tick at night on existing subscriptions, and does the
   close tick flip at 20:00? Settles the basis of the change figure and the
   prev-close cache.
3. When do the volume, high and low ticks and the broker's daily P&L reset?
   The tape leaves night trades out of the day's high and low; does IBKR?
   Settles the mandate P&L reset check
   (`internal/daemon/mandate_capital.go:178,292`).
4. How are 21:00 to midnight bars delivered and dated, and do regular-hours
   daily bars stay put? Settles change 7.
5. What do `tradingHours` and `liquidHours` say for a US stock now? Needs
   change 12 or a debug log line. Settles the simulator shape and gives a
   cross-check for the calendar.
6. Does the broker's 23:45 to 00:45 reset still happen? Settles the
   maintenance default and night logging.
7. What does the tape-shock row do with real night prints on SPY?
8. Do net liquidation value, position marks and per-position P&L move at
   night? Settles whether "The hedged book at night" is real and changes 14
   and 15.
9. Do option marks, model greeks and the model underlying update at night,
   and do SPX and VIX option quotes tick in their overnight session? Does
   the SPX index value itself tick then? Settles how large the mixed-mark
   error is and change 17.
10. Do option quotes on SPY and the other 28 names tick between 07:30 and
    09:25? Settles change 17.
11. Do excess liquidity and the margin figures change at night?
12. Is the halts feed served at night? It is now due whenever stocks can
    trade; if the source is quiet between 20:00 and 04:00 the data-health
    row will read limited every night, and the watch needs the feed's own
    hours rather than the trade day's.

Proof pending after release: the first Flex statement holding a night fill
(trade date); what a trailing stop marked for outside regular hours does at
night (not to be tried live: change 3 refuses it); and, only if night orders
are allowed, the first live night order.

## Sequence

1. Witness, from Sunday 18:00 ET (Monday 00:00 CET) through Monday's open.
2. Canary changes 1 to 12 on local main, in that order; each leaves Desk at
   v3.49.1 working.
3. Desk changes, proven against Canary HEAD.
4. Canary change 13.
5. `make release RELEASE_VERSION=v3.50.0`, then the Desk pin.
6. After a week of nights: whether the morning read should use night prices.

## Owner decisions

1. May an order flagged for outside regular hours work in the night session?
   Recommended: no. Today the broker already lets it; what bounds it is the
   order cap, the limit price, the explicit flag behind a preview, and the
   exchange's 20% band. Worst case as it stands, on IBKR's documented
   behaviour: a flagged limit fills at its limit price in a thin night book,
   and a flagged GTC limit is exposed to that every night.
2. The release go, at release time.
3. After the witness: may state that ratchets or sizes an order move on a
   book whose options are not marked (changes 14 to 16)? Recommended: no. It
   loosens the brake in one case only: a high reached outside the options
   session and gone by 09:30 is never recorded, so the drawdown is read from
   the earlier peak. The brake latch itself stays live at any hour, because a
   real fall should still stop additions, and it releases itself under the
   owner's `release = "automatic"`.
