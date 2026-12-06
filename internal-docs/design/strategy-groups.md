# Strategy groups and group orders

TWS reports positions as single contracts. A strategy group gives a multi-leg
option position one durable identity, so its loss, alerts, reductions and exit
are handled as one unit. Read this before changing
`internal/daemon/strategy_open.go`, `strategy_add.go`, `strategy_orders.go` or
`strategy_line.go`.

State, checked against the code 2026-12-06 10:07 CET: built. `canary strategies`
serves `list`, `close`, `reduce`, `add`, `open`, `spreads` and `spread-plan`.
Not built: a stored group registry, grouping by broker combination lineage or
by operator confirmation, rolling and free-form leg adjustment.

## Authority

- The daemon owns the groups. It keeps no registry: each positions read
  rebuilds them from the current book (`internal/strategy`) and from the
  strategy orders in Canary's order journal (`reconcileJournaledStrategyGroups`).
  The CLI and apps render them and never construct a group or a combination
  order.
- A group carries an id, a revision, exact contract ids, signed leg ratios and
  quantities, its source (`canary_lineage` or `inferred`) and a fingerprint of
  the positions it was read from. An operation names the id and the revision
  it expects.
- A held contract quantity is allocated at most once. Any remainder is a
  standalone line.
- Assignment, exercise, expiry or an outside trade changes the book. A recorded
  group whose legs no longer form whole units reads `review_required` and is
  not actionable; while the order journal cannot be read no group is.

## Grouping sources

In order of authority: Canary order lineage; reconstruction from current
contracts, only when exactly one decomposition exists (two legs, a butterfly,
an iron condor or iron butterfly, a covered call, a collar); standalone lines.
The design's broker combination lineage and one stored operator confirmation
are not built. A covered call is described, not actionable as a unit.

Several plausible decompositions are ambiguous, and Canary never picks the one
with the lowest risk number. Legs of one right that point the same way are
standalone lines, not a spread (2026-09-18). An ambiguous set is still evaluated
as one unit for exits; it has no combination route, and single-contract
proposal rows on its legs are blocked (`strategy_workflow_required`).

## Operations

Every operation is one IBKR `BAG` DAY limit order. Canary never falls back to
a sequence of single-leg orders. Only combinations under the guaranteed-route
policy can be previewed or submitted: every leg an exact USD option of 100
shares on SMART, on the US Eastern clock (`guaranteedUSOptionComboLeg`).

- **`close`** reverses every remaining leg in the group's ratio.
- **`reduce`** takes whole strategy units. An operation that would distort a leg
  ratio is refused.
- **`add`** opens every leg of a held group in its ratio as one order, judged
  once as that order (owner, 2026-11-22: "When adding, we add the strategy").
- **`open`** buys a new debit vertical from flat (owner, 2026-11-24 07:19 CET:
  "Yes, spreads only"): one option bought and one of the same underlying,
  expiry, right and class sold further out of the money, 1:1, at a net debit
  below the strike width. A credit spread, a ratio, a calendar, a diagonal and a
  naked sale are refused whatever the permission says.

Gating of an `open` or a covered `add` (`strategy_add.go`):

- The order cap, the mandate's premium limits and the loss measure read the net
  debit. Each leg meets `[order_limits].max_option_contracts`.
- The sold leg needs no `allow_option_sell_to_open`.
- A bear put spread on a Rulebook hedge symbol, or over held shares, is a hedge
  entry like a single put: it meets the order cap and the contract cap only,
  per order.
- An `add` that is not covered (a credit, a ratio, a sold leg no bought leg of
  the order caps) is an addition like any other: the order cap reads the gross
  premium of its legs, the sold legs need `allow_option_sell_to_open`, the
  brake applies, and the mandate refuses what it cannot measure.

After an `open`:

- The order records its lineage, so the fill is the group later operations act
  on. The sold contract must not be held already, nor the bought one held short.
- A sold leg the bought one no longer covers goes to review.
- While a group shares a contract with a standalone line, single-contract
  proposals on that contract stay blocked.
- The loss measure counts a held vertical at what the pair can still lose
  (`risk.SpreadPairs`).

The default sold strike's rule numbers live in the opportunity policy's
`[add].spread`; a file without the table uses Canary's default, marked
`canary_default`.

## Preview, submit and fills

- A preview token binds the whole draft (the group's id, revision and position
  fingerprint, every leg), the account, mode and client, the portfolio and
  trading-control generations, the quote and the WhatIf. Submit
  refuses it when any bound value changed. A token is evidence, not authority.
- A combination may fill fewer units than asked; that is valid while the legs
  keep their ratio. Repricing needs a fresh preview.
- After a leg imbalance the group reads `review_required` and is not
  actionable until the legs form whole units again. The design's operation
  state `reconcile_required` is not built.
- A roll done in TWS is observed as a position change.
