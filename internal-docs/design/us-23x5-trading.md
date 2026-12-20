# US 23/5 trading

US exchanges trade stocks 23 hours a day, five days a week, starting Sunday
at 21:00 ET (US Eastern Time). The first trade date was Monday 2026-12-07.
This page holds the owner's decisions for that and the work still open. The
earlier impact review and migration plan are in this page's Git history
(`git log -- internal-docs/design/us-23x5-trading.md`).

## What holds

- The trade-day model lives in `internal/marketcal`. For any instant it gives
  the phase (night, pre-market, regular, after-hours, or the pause from
  20:00 to 21:00 ET) and the trade date. The calendar contract carries both
  to every reader. Each stock's own hours come from the broker's contract
  details.
- **No night orders** (owner decision 1). An order flagged for outside
  regular hours is sent only while the phase is pre-market, regular or
  after-hours. It is never sent at night, in the pause, on a weekend or on a
  holiday.
  - Trailing stops refuse the flag, because IBKR does not document how they
    behave outside regular hours.
  - The preview says in words until when the order works.
  - A flagged DAY order expires at the end of after-hours on its trade date.
- Halts are watched whenever the trade-day model says stocks can trade.
- Canary never routes to IBKR's OVERNIGHT venue, which IBKR has retired, and
  never sets `includeOvernight`. So it cannot address IBKR's Early session,
  which would need that field.

## Open

- **Owner decision 3, not taken.** The question is whether state that
  ratchets or sizes an order may move on a book whose options are not
  marked. That state is the drawdown peak, the mandate high-water mark,
  order sizing and a forced gamma run. The recommendation was no. The
  decision waits for the first-night witness. Until it is taken, the last
  group of unbuilt changes below stays unbuilt.
- Not built:
  - tape shocks dated by trade day (the VIX is not calculated between Sunday
    21:00 and Monday 03:15, so what the shock row reads then must be seen
    first);
  - the chart day starting at the night open;
  - the app's phase chip;
  - the simulator filling a flagged order at night and serving hours strings
    in contract details;
  - `trade_phase` and `stock_phase` `overnight`, ratchets and sizing on
    unmarked legs, the gamma spot with options shut, and per-class option
    sessions in the options calendar.
- Proof pending: the first-night witness is not recorded here. It covers
  every behaviour above that depends on the clock or the broker.
