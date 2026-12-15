# Bond orders (government and investment-grade bonds by identifier)

Canary buys and sells one bill or bond named by ISIN or CUSIP, with a face
amount, through the same gated preview and place path a stock order uses. This
page is for anyone changing bond admission. State at 2026-12-06 10:05 CET:
built and on main since v3.19.0 (`bbeb5e96`). USD is proven by a live WhatIf;
EUR, GBP and CAD bond units are proof pending: first accepted WhatIf in each
market.

The record follows `.agents/docs/daemon-cli-trading-contract.md` and
`.agents/docs/risk-policy-contract.md`. Code: `internal/daemon/bond_evidence.go`,
`order_preview_bond_request.go`, `internal/rpc/bond.go`.

```
canary order preview buy|sell <ISIN|CUSIP> <FACE> --type BOND|BILL --currency CCY
canary order place --preview-token ...
```

`FACE` is the nominal amount in the bond's currency; the daemon computes the
order quantity.

## Owner decisions

- B1 (2026-10-06 20:17 CEST): "We should trade government bonds plus
  investment grade. On government, all five." The five are the United States,
  Germany, France, the United Kingdom and Canada.
- B2 (2026-10-06 20:17 CEST): a bond or bill buy matures at most 30 years
  ahead. The number lives in `risk-policy.toml`
  `[order_limits] max_bond_maturity_years`; daemon start writes 30 after a
  backup.
- B3 (2026-10-06, about 20:37 CEST): a non-government bond proves investment grade only by being
  on the ECB's list of eligible marketable assets ("ECB list only").
- B4 (2026-10-06, about 20:44 CEST): a UK gilt or Government of Canada bond is proven by
  OpenFIGI, with maturity and coupon matching IBKR's description of the same
  line. Any disagreement or outage refuses the buy.
- B5 (2026-10-06, about 20:54 CEST): ratings decide nothing until the owner names the agency and
  the lowest admitted rating. IBKR sends no ratings for bonds (checked
  2026-10-07), so this decision stays open and B3 stays the proof.
- B6 (2026-10-07 08:27 CEST): while `max_bond_maturity_years` is missing, only
  bond and bill buys are refused; every other order, exits and stops included,
  is judged as usual. This
  departs on purpose from the rule that a missing `[order_limits]` key refuses
  every preview, so a missing bond key cannot block an exit.
- B7 (2026-10-07 19:39 CEST): TWS's API precautions for bonds are bypassed in
  TWS settings (the nominal-par-value notice, and "Bypass negative yield to
  worst confirmation for API orders": yes); otherwise TWS holds every bond
  WhatIf behind a dialog. Canary makes the negative-yield check itself: a buy
  whose limit is at least 100 plus the coupon for the years left is refused
  (`bond_negative_yield`), sweep bills included.
- Size: no separate face cap. The order cap in force of `[order_limits]`
  bounds every bond order named by identifier; a cash-sweep bill may instead
  pass up to the sweep's own cap (`cashSweepTradingCapExempt`).
- Technical numbers kept in code, acknowledged 2026-10-06 21:34 CEST ("Keep in
  code"): a buy maturing within 7 days is refused; the ECB list serves until 4
  days past its publication date; a TreasuryDirect or OpenFIGI answer serves
  24 hours.

## Contract

- No RPC caller can author bond terms. `OrderPreviewParams.BondOrder`
  (`identifier`, `face`) is the only serialised bond input; the daemon builds
  conventions and evidence.
- MCP has no bond tool, order staging refuses a bond, and the app has no
  bond order entry. A working bond
  order cannot be modified (cancel and preview again). The caller sets no
  limit price.
- Every order still needs the owner's transaction-specific instruction.
- A bond short or flip is refused. A sale of at most the confirmed held face
  is admitted like every other held-long exit; other sales of the line working
  at the broker do not reduce it (owner decision 2026-10-12 19:55 CEST,
  `validateOrderRiskAuthority`).
- The order is the cash sweep's shape: LMT DAY on the line's tick, priced from
  a live two-sided quote inside the line's own hours.
- Value for the order cap is face × price / 100, plus for a buy one year's
  coupon as the accrued-interest bound.
- The signed token binds the evidence, and place re-checks the maturity cap
  against the policy in force.

## Admission of a buy

A buy needs every step. A sell needs steps 1, 5 and 6.

1. Identity. IBKR resolves the identifier to one line on the preview's
   session. The line's identifiers must contain the requested one and none may
   contradict it.
2. Issuer evidence, from one source per issuer, keyed by the identifier the
   owner named:

   | Issuer | Source | Admits | Refuses |
   |---|---|---|---|
   | US Treasury (CUSIP 912…) | TreasuryDirect by CUSIP | security type Bill, Note or Bond | TIPS, FRN |
   | Any ISIN on the ECB list | ECB eligible marketable assets, daily file | bond, MTN, bill, covered bond; zero or fixed coupon | ABS, multi-cédulas, variable coupon |
   | UK gilt, UK Treasury bill | OpenFIGI by ISIN, checked against IBKR | ticker UKT or UKTB | UKTI (index-linked) |
   | Government of Canada | OpenFIGI by ISIN, checked against IBKR | ticker CAN or CTB | CANRRB (real return) |

   ECB issuer group IG2, TreasuryDirect, and the UK and Canada rows are class
   `government`; any other ECB row is `investment_grade`. Anything else is
   refused with the reason. A failed source refuses the buy. Every ISIN that
   is not a US Treasury is looked up on the ECB list first: a UK or Canadian
   ISIN the list carries is judged by the list alone, and OpenFIGI is asked
   only when the list lacks it or cannot be read (`bondBuyEvidence`).
3. Not indexed. A line IBKR flags with notice 2130 (factor-priced) is refused
   even when a source admits it, because its price is per 100 of indexed
   principal. The ECB codes inflation-linked bonds as fixed coupon, so the
   notice is the only signal on that path. The daemon remembers every flagged
   contract in memory, until it restarts.
4. Maturity lies after the next seven days and within
   `max_bond_maturity_years`. A maturity IBKR sends, or a coupon it sends
   other than zero, that differs from the evidence refuses.
5. Currency. `--currency` is required and must equal the line's currency and,
   on a buy, the evidence's. Only USD, EUR, GBP and CAD are admitted.
6. Quantity. The unit follows the line's type (`cashSweepBondConvention`). A
   BILL line counts as its sweep instrument does (assumption A5 of
   [cash-sweep.md](cash-sweep.md)): 1,000 of face in USD and EUR, 1 in GBP
   and CAD. A BOND line counts 1,000 of face in USD and 1 in EUR, GBP and CAD
   (`cashSweepBondFacePerUnit`). The face must be a whole number of units on
   the line's grid, and a buy's accepted WhatIf initial-margin change must lie
   within 0.005 to 1.2 of the order's value (`bond_unit_mismatch`).

## What still bounds risk

- Each order: the order cap in force, the 30-year limit, government or
  ECB-eligible issuers, fixed or zero coupon, no short, and the owner's
  instruction.
- The book: nothing caps total bond exposure, duration or issuer
  concentration. Repeated orders could move most of the account into 30-year
  bonds. A rate-risk or concentration rule needs an owner decision; the
  measures are in [bond-risk.md](bond-risk.md).

## Unproven

- That no asset kept ECB-eligible below BBB- by the 2020 pandemic measures is
  still on the list.
- That IBKR sends notice 2130 for every linker on its first lookup of a
  session.
- The unit band catches a 1,000-fold unit error; it does not catch an error of
  10 to 60 times in a margin account.
- The repository holds no record of the per-issuer preview after install (US
  note, Bund, OAT, gilt, Canada, one ECB-listed corporate).
