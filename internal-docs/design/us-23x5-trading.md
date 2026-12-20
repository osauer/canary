# US 23/5 trading

US exchanges trade stocks 23 hours a day, five days a week, from Sunday
21:00 ET (the first trade date was Monday 2026-12-07). This page holds the
owner's decisions for that and the work still open. The impact review and
migration plan it replaced are in Git (`git log -- internal-docs/design/us-23x5-trading.md`).

## What holds

- The trade-day model lives in `internal/marketcal`: an instant's phase
  (night, pre-market, regular, after-hours, pause) and its trade date. The
  calendar contract carries both to every reader; each stock's own hours come
  from the broker's contract details.
- **No night orders** (owner decision 1). An order
  flagged for outside regular hours is sent only while the phase is
  pre-market, regular or after-hours, never at night, in the pause, on a
  weekend or a holiday; trailing stops refuse the flag, because IBKR does not
  document their behaviour outside regular hours; the preview says in words
  until when the order works. A flagged DAY order expires at the end of
  after-hours on its trade date.
- Halts are watched whenever the trade-day model says stocks can trade.
- Canary never routes to IBKR's OVERNIGHT venue (retired by IBKR) and never
  sets `includeOvernight`; it cannot address IBKR's Early session, which
  would need that field.

## Open

- **Owner decision 3, not taken.** May state that ratchets or sizes an
  order (the drawdown peak, the mandate high-water mark, order sizing, a
  forced gamma run) move on a book whose options are not marked? The
  recommendation was no; it waits for the first-night witness. Until it is
  taken, the last group of unbuilt changes below stays unbuilt.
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
- Proof pending: the first-night witness (every behaviour above that depends
  on the clock or the broker) is not recorded here.
