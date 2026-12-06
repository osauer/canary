# Securities lending

Canary reports the loans and lending fees the broker reports, in Positions and
in Edge account P/L. This page is for anyone changing that reporting. State at
2026-12-06 10:05 CET: built (first slice, 2 October 2026), read-only. Not
commissioned: no populated broker statement has confirmed the XML mapping.

Code: `internal/flexstmt`, `internal/financing` (pure aggregation),
`internal/daemon`, RPC `financing.fees`, MCP `canary_lending_fees`. The
research reads on borrowing fees are in
[lending-research.md](lending-research.md).

## Contract

- IBKR manages participation and loans. Canary has no enrollment control, no
  participation mode and no lending order.
- A loan report is a dated observation. It joins a position by the same
  account, account mode and exact contract id, never by symbol. A mismatch
  withholds the association; it is never clamped.
- A lent fraction needs the owned quantity of the same statement date.
  Yesterday's loan is never divided by today's holding.
- Missing sections or an unproved query read "unavailable", never zero. An
  incomplete fee range shows the known rows and withholds the total. Verified
  empty sections show `0.00` and do not prove non-enrollment.
- Account P/L stays ending equity minus starting equity minus external flows.
  The lending row explains it and cannot change it.
- Fees are the broker's customer net fees, including signed corrections, and
  are never halved again. Collateral and the return obligation are not income,
  exposure or cash-sweep funding.
- Substitute dividends stay separate from lending fees.
- Lending income is never inferred from indicative short-borrow rates.
- Broker account, loan and transaction ids stay inside retained evidence.
  Public history carries opaque ids and fingerprints. A loan transfer never
  becomes a trade.
- Missing lending sections do not invalidate Recon or Edge. Canary never edits
  the Flex query; the owner does.
- `financing.fees` is bounded: default 25 rows, at most 100, with an opaque
  cursor that is rejected after an account or generation change. Reads never
  contact Flex.

## Not proven or not built

- The managed-loan field mapping for this account, until a representative
  populated statement is read. Do not buy shares or enroll to test.
- Whether fees are included in the period's equity (the row reads
  `P/L reconciliation unavailable` until proven).
- Cash-credit matching and paid or unpaid claims. An unpaid balance is proven
  only by opening accrual + earnings + adjustments − credits = closing
  accrual.
- Borrow-cost attribution for short positions.

## Borrow-fee state: downgrade caution

The borrow-fee state document in daemon.db is version 4
(`marketEventBorrowFeesStateVersion`). Older binaries decode strictly and
cannot load it, so swapping only the executable is not a downgrade. A
downgrade needs a reviewed migration of that document, or recovery from a
SQLite-consistent backup followed by normal reconciliation, because restoring
the whole database also rewinds other authority.
