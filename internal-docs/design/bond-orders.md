# Bond orders and bond risk (government and investment-grade bonds by identifier)

Canary buys and sells one bill or bond named by ISIN or CUSIP, with a face
amount, through the same gated preview and place path a stock order uses, and
measures the rate and credit risk of the bills and bonds held. This page is
for anyone changing bond admission or those measures, or proposing a bond
limit. USD is proven by a live WhatIf; EUR, GBP and CAD bond units are proof
pending: first accepted WhatIf in each market.

Authority and the policy file follow the root [AGENTS.md](../../AGENTS.md).
Code: `internal/daemon/bond_evidence.go`, `order_preview_bond_request.go`,
`internal/rpc/bond.go`.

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
  measures are below ("Bond risk measures").

## Unproven

- That no asset kept ECB-eligible below BBB- by the 2020 pandemic measures is
  still on the list.
- That IBKR sends notice 2130 for every linker on its first lookup of a
  session.
- The unit band catches a 1,000-fold unit error; it does not catch an error of
  10 to 60 times in a margin account.
- proof pending: a preview per issuer (US note, Bund, OAT, gilt, Canada, one
  ECB-listed corporate).

## Bond risk measures

Phase 1 (measure and show) and the bill and bond facts are built; phases 2
and 3 wait for owner numbers. No rate, credit or concentration threshold for
bonds exists in Canary; the only bond limits are the admission rules of a buy
above.

### Owner decisions on bond risk

- 2026-10-06 21:34 CEST: "Design a proper handling solution for bonds - they
  have a different risk profile for example interest rate risk, counterparty
  risk (check issuer ratings!), ..."
- 2026-10-07 20:43 CEST: "Phase1 Go".
- 2026-10-11 14:07 CEST: "bills and bonds must show the price they trade at
  and their gain or loss from interest-rate and risk (spread) changes".
- 2026-10-11 15:39 CEST: the facts build approved.

### Measures contract

- The equity and option measures do not count bonds: a held bill or bond
  never enters the portfolio's equity delta, and a bond buy pushes no side of
  rule 15's net exposure.
- Currency curves (USD, EUR, GBP, CAD) are measured separately and never
  netted. No row assumes bonds hedge equities.
- A held bond without maturity and coupon evidence is reported as unmeasured
  with the reason (`risk_unmeasured`); a bill without evidence is measured
  from its classified maturity. An unmeasured line never reads as a pass, and
  the book names it because the rate-risk sum then understates.
- Everything here is advisory. A hard pre-trade gate needs a later owner
  decision.
- Desk displays these figures and computes none of its own.
- Ratings are broker text: shown as sent (`BondContract.Ratings`), read for
  no decision and never followed as an instruction.

### Phase 1

Built: `internal/risk/bond_measure.go`, `internal/daemon/bond_risk.go`.

- `risk.MeasureBond` solves the yield to maturity at the mark and derives
  modified duration; the one-point loss reprices fully. Coupons are assumed
  annual in EUR and semi-annual in USD, GBP and CAD.
- Held lines take coupon, maturity, issuer and class from the issuer evidence
  a buy is admitted by. A bill without evidence is measured as a zero-coupon
  line of unknown class and counts as non-government. A factor-priced line, an
  unclassified line, one whose maturity disagrees with its evidence, or one
  without a mark is named as unmeasured: it is missing from the rate-risk sum,
  and its value still counts in the value and issuer sums, and as
  non-government unless its class is government, when the base value is known
  (`risk.SummarizeBondBook`).
- Surfaces: the positions `bonds` section and `bond_risk` summary (CLI, JSON,
  MCP `canary_positions`); a buy preview's yield, duration and one-point loss;
  the stress read's "Rates and credit" row, which always reads observe and is
  absent when no bond is held.
- The stress read's equity exposure row shows its gross figure without bonds
  as evidence only.
- IBKR sends no ratings for bonds (B5), so no rating is shown.
  Not built: the proposed fallback label "ECB-eligible, BBB- or better"; an
  ECB-listed line carries its class and evidence source instead.
- Not built: the brief does not show bond risk.

### Bill and bond facts

Built: `rpc.BondFacts` (`internal/rpc/bond_facts.go`), filled by
`internal/daemon/bond_facts.go` on every positions read as
`positions.bonds[].facts`. Money is in the line's currency, prices per 100 of
face. A fact that cannot be stated is nil with a reason field.

- Yield basis: `simple_act360` for EUR bills, `simple_act365` for USD, GBP and
  CAD bills, yield to maturity for bonds. IBKR's yield ticks are not used
  because their basis is unstated.
- The rate scenario (±25 bp and per 1 bp) is a model estimate from the price,
  not a quote.
- Gain since purchase is on clean price without coupon income, split into
  carry, rates and spread; the parts sum to the total. Purchase lots come from
  Canary's order journal, else the broker's average cost. Without a purchase
  date the total is the broker's unrealised gain and nothing is split.
- Spread applies only to a BTF, measured against the Bubill nearest in
  maturity. It needs the benchmark's yield on the purchase day; a positions
  read records one yield per day for each held bill whose gain it could split,
  in daemon.db
  (`bond_yield_records_v1`). A lot bought before the first record takes the
  first record after it and its spread part runs from that day; a lot with no
  record has no spread part and the reason is served.
- The prior close date is the prior weekday; exchange holidays are not
  checked.
- The facts never wait on the gateway: a missing quote is requested detached
  and the next positions read carries it.

### Awaiting owner decisions

Every number below is unapproved. Phase 2 (advisory watch and act warnings in
previews and the brief) needs decisions 1 to 5; phase 3 (hard gates) needs
decision 7.

1. Rate risk watch and act levels: loss on a one-point rise, as a share of
   NLV.
2. Non-government issuer concentration watch and act levels, as a share of
   NLV.
3. Whether a single government gets a concentration level, and which.
4. Rating floor and agency order. No rating source exists today.
5. Stress sizes: rate shock, credit spread shock for non-government bonds, and
   the recovery rate on default.
6. Whether the equity exposure row's verdict should count equities and options
   only. Today the bond-free figure is evidence only.
7. Whether any of these becomes a hard pre-trade gate.

The proposed rules are rate risk, issuer concentration, sovereign
concentration, credit quality (a downgrade or a line leaving the ECB list
names the line and never sells on its own) and bond data coverage. A two-week
shadow period with bonds held precedes any advisory warning.
