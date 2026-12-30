# Long-option exits: protect, harvest, time

This page lists what must be true when Canary manages a long option the owner
already holds, such as when it should be sold, trimmed or rolled. It states
requirements, not mechanics. How exits work today is in
[option-exit-policy.md](option-exit-policy.md).

Each exit has one of three jobs: protect, harvest or time. Two more groups
cover control and verification. Every requirement has an ID such as `LO-P1`.
Other projects cite these IDs, so they never change.

## Protect: cut what is wrong

| ID | Requirement | Canary today |
|---|---|---|
| LO-P1 | An exit fires when the stock breaks the idea, not when the option's price wobbles. Breaking the idea means a level on the underlying, or the event that was the thesis. | Partly. The owner can sign a cut level on the stock in an exit plan for one session (two five-minute closes; [queued-authorisations.md](queued-authorisations.md)). No rule proposes one. |
| LO-P2 | A last-resort loss on the premium backs it up. | Built. A full close at the [Rulebook](trading-rulebook.md) loss line, on owner approval or pre-authorised (LO-C1). |
| LO-P3 | A protect exit sells with a patient limit inside the spread, never at market. | Partly. Closes are patient limits. The rule-driven profit trail is a broker `TRAIL LIMIT`. |
| LO-P4 | Adding to a long option that is down more than 40% from its cost waits for a cooling-off until the next session. While it waits it shows the loss so far and the days left. It cannot be sent in the moment. The owner is not asked to give a purpose. | Not built. |

Not adopted: a shared premium limit for names that move together, because
the co-movement is likely a passing phase. It stays visible as each name's
share of risk on the mandate.

## Harvest: keep winners, take risk off

| ID | Requirement | Canary today |
|---|---|---|
| LO-H1 | A winner that grows past its share of the risk budget is trimmed back to it, and the rest stays on. Past its share means premium per name over 15% of NLV, net liquidation value (Rulebook `option_name_act_pct`). | Partly. The cap refuses option buys on the name (`mandate_premium`) unless the owner's one-shot override stands, and book-level budget reductions exist. There is no per-name trim. |
| LO-H2 | After a large gain, enough is sold to recover the cost, and the rest runs. | Partly. `recover_cost_gain_pct` (default 100) is in `[buckets.trailing_stop.options]` and the replay reads it. The exit itself is not built: every exit is a full close. |
| LO-H3 | A held long option can be rolled into a later expiry, at the same strike or another: sell it and buy the later one as one combination order at a net price paid. The roll keeps the direction for longer and adds the net price to the money at risk. The order gates judge it by that net price, which must fit the order cap in force. | Partly. Built on request, staged in TWS for a person's Transmit ([order-staging.md](order-staging.md), "What bounds a roll"). Canary proposes no roll itself, and one for a credit or into the same expiry is placed by hand. |
| LO-H4 | Any trail follows the stock and scales to how much the stock moves, so one big option day does not stop the position out. | Partly. An owner-signed exit plan trails a held long call on its stock, for one session or carried over, at the owner's percent. Scaling to the stock's range is not built: `stock_trail_range_multiple` (default 2.5) is read by the replay only, and the rule-driven trail is still on the premium. |

## Time: never let decay or expiry decide

| ID | Requirement | Canary today |
|---|---|---|
| LO-T1 | An in-the-money option is closed or rolled before expiry, so nothing is exercised by accident. | Built. An expiry close at the Rulebook's `runway_act_dte`, on owner approval. No roll. |
| LO-T2 | An option is rolled or closed before its last weeks, when decay speeds up, unless the owner keeps it on purpose. | Partly. The theta bucket (`theta_hygiene`, which closes an option whose remaining value is mostly time value) proposes closes. No roll. |

## Control and budget

| ID | Requirement | Canary today |
|---|---|---|
| LO-C1 | An armed exit acts after a short veto window. The owner can stop it, but cannot stall it. | Partly. `option_loss_exit` and `option_profit_trail` can be pre-authorised; whether they are is set in the owner's policy file. An automatic send also needs the device-confirmed standing authority, and waits `[authority] veto_window` (default 30 minutes; skipped while the drawdown brake is latched). The expiry close, profit take, unit exits and a sale of a hedge-listed put cannot be pre-authorised ([option-exit-policy.md](option-exit-policy.md) defines unit exits and hedge-listed puts). |
| LO-C2 | While its exit is armed, a position counts against the premium budget at its exit distance. Otherwise it counts at full premium. | Not built. |
| LO-C3 | Every exit says which job it does and why, in one line. | Partly. Proposals carry reasons, but no job label. |

## Verification

| ID | Requirement | Canary today |
|---|---|---|
| LO-V1 | Before a rule acts without the owner, it is replayed on the owner's own option trades and compared with what the owner did. The comparison is net of spread and fees, and every price is marked as recorded or modelled. | Built: `canary edge replay` (read-only) replays the rule sets and each rule alone. Not built: overlay runs, where the owner's exits are kept and the rule acts when it fires first, and parameter ranges. |

The replay gives the same answer later without the gateway. It reads
retained history before asking the broker, and keeps what it used. A name
whose history does not cover all its days leaves every run. It is listed
with the reason, and the result is marked `incomplete`. The sources and the
order they are read in are in `internal/daemon/replay_history.go`.

## Open

No rule is decided. An earlier replay of the owner's long options (its
verdicts are in Git history) found LO-H1 and LO-T1 to be candidates, LO-P2
the costliest, and LO-H4 unproven out of sample. Rerun the overlay backtest
on the current build before deciding any rule.
