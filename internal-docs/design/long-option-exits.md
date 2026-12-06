# Long-option exits: protect, harvest, time

The requirements for running a long option once it is held, written
2026-10-24 08:05 CEST at the owner's instruction. They state what must be
true, not how. For anyone building an exit rule; the identifiers are cited
from outside this repository, so keep them. Canary state checked 2026-12-06 09:56 CET at 5ca14221.
Current mechanics: [option-exit-policy.md](option-exit-policy.md).

An exit has one of three jobs: protect, harvest or time. Two further groups
cover control and verification.

## Protect: cut what is wrong

| ID | Requirement | Canary today |
|---|---|---|
| LO-P1 | An exit fires when the stock breaks the idea (a level on the underlying, or the event that was the thesis), not when the option's price wobbles. | Partly: the owner can sign a cut level on the stock in an exit plan for one session (owner 2026-11-25: "Two 5-minute closes"; [queued-authorisations.md](queued-authorisations.md)). No rule proposes one. |
| LO-P2 | A last-resort loss on the premium backs it up. | Built: full close at the Rulebook loss line, on owner approval or pre-authorised (LO-C1). The mechanism needs refining (Findings). |
| LO-P3 | A protect exit sells with a patient limit inside the spread, never at market. | Partly: closes are patient limits; the rule-driven profit trail is a broker `TRAIL LIMIT`. |
| LO-P4 | Adding to a long option that is down more than 40% from its cost waits a cooling-off until the next session and shows the loss so far and the days left; it cannot be sent in the moment. No purpose is asked. (Owner 2026-10-24 08:33 CEST: 40%, cooling-off rather than a hard stop.) | Not built. |

Not adopted: a shared premium limit for names that move together (owner
2026-10-24 08:33 CEST: the co-movement is likely a passing phase). It stays
visible as each name's share of risk on the mandate.

## Harvest: keep winners, take risk off

| ID | Requirement | Canary today |
|---|---|---|
| LO-H1 | A winner that grows past its share of the risk budget (premium per name over 15% of NLV, Rulebook `option_name_act_pct`) is trimmed back to it; the rest stays on. | Partly: the cap refuses option buys on the name (`mandate_premium`, owner 2026-10-23 18:22 CEST) unless the owner's one-shot override stands, and book-level budget reductions exist. No per-name trim. |
| LO-H2 | After a large gain, enough is sold to recover the cost; the rest runs. | Partly: `recover_cost_gain_pct` (default 100) is in `[buckets.trailing_stop.options]` and the replay reads it (owner 2026-10-24 08:55 CEST). The exit is not built; every exit is a full close. |
| LO-H3 | A winner can be rolled up or out: sell it, buy a further strike or later expiry, keep the direction with less money at risk. The new leg reuses Add's discovery, pricing and sizing; the old leg uses the exit; both go as one combo order at a net price, and the order gates judge the roll by its net change, not as a fresh addition. (Owner 2026-10-24 08:44 CEST.) | Not built. A combo route closes multi-leg units; none closes and opens. |
| LO-H4 | Any trail follows the stock and scales to how much the stock moves, so one big option day does not stop the position out. | Partly: an owner-signed exit plan trails a held long call on its stock, for one session or carried over (2026-11-24), at the owner's percent. Scaling to the stock's range is not built: `stock_trail_range_multiple` (default 2.5) is read by the replay only, and the rule-driven trail is still on the premium. |

## Time: never let decay or expiry decide

| ID | Requirement | Canary today |
|---|---|---|
| LO-T1 | An in-the-money option is closed or rolled before expiry, so nothing is exercised by accident. | Built: expiry close at the Rulebook's `runway_act_dte`, owner approval. No roll. |
| LO-T2 | An option is rolled or closed before its last weeks, when decay speeds up, unless the owner keeps it on purpose. | Partly: the theta bucket proposes closes. No roll. |

## Control and budget

| ID | Requirement | Canary today |
|---|---|---|
| LO-C1 | An armed exit acts after a short veto window; the owner can stop it, not stall it. | Partly: `option_loss_exit` and `option_profit_trail` can be pre-authorised; whether they are is the owner's policy file. An automatic send also needs the device-confirmed standing authority and waits `[authority] veto_window` (default 30 minutes, skipped while the drawdown brake is latched). Expiry close, profit take, unit exits and a sale of a hedge-listed put cannot. |
| LO-C2 | A position counts against the premium budget at its exit distance while its exit is armed, at full premium otherwise. | Not built. |
| LO-C3 | Every exit says which job it does and why, in one line. | Partly: proposals carry reasons, no job label. |

## Verification

| ID | Requirement | Canary today |
|---|---|---|
| LO-V1 | Before a rule acts without the owner, it is replayed on the owner's own option trades and compared with what the owner did, net of spread and fees, every price marked as recorded or modelled. | Built: `canary edge replay` (read-only) replays the rule sets and each rule alone. Not built: overlay runs (the owner's exits kept, the rule acting when it fires first) and parameter ranges. |

The replay gives the same answer later without the gateway (owner request,
2026-10-25 16:34 CET): it reads retained history before the broker and keeps
what it used. A name whose history does not span its days leaves every run,
is listed with the reason, and marks the result `incomplete`. Sources and
their order: `internal/daemon/replay_history.go`.

## Findings (2026-10-24 and 25)

Replay of the owner's long options, 2025-11-25 to 2026-10-23, recorded
prices; single-rule runs replace all the owner's exits. No rule is decided.

- LO-H1 trim to cap: the only rule that stays within the book. Candidate.
- LO-H2 recover cost: near the owner's result only by letting option value
  grow well past NLV. Test beside the owner's exits, not instead of them.
- LO-T1 expiry close: helped where it fired. Candidate.
- LO-P2 premium loss exit: the costliest rule; no setting from 40 to 90% of
  cost, or from the high, won in both periods. Refine toward LO-P1.
- LO-H4 stock trail: the best value (2.5 × ATR20) failed out of sample.
  Unproven.
- Next: rerun the overlay backtest on the current build before deciding any
  rule.
