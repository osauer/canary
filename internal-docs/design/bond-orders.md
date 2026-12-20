# Bond orders and bond risk (government and investment-grade bonds by identifier)

Canary can buy and sell one bill or bond, named by its ISIN or CUSIP, with a
face amount. The order goes through the same gated preview and place path a
stock order uses. Canary also measures the rate and credit risk of the bills
and bonds held.

USD is proven by a live WhatIf (IBKR's dry run of an order's margin and
commission). The EUR, GBP and CAD bond units are proof pending: first accepted
WhatIf in each market.

Authority and the policy file follow the root [AGENTS.md](../../AGENTS.md).
The code is in `internal/daemon/bond_evidence.go`,
`order_preview_bond_request.go` and `internal/rpc/bond.go`.

```
canary order preview buy|sell <ISIN|CUSIP> <FACE> --type BOND|BILL --currency CCY
canary order place --preview-token ...
```

`FACE` is the nominal amount in the bond's currency. The daemon computes the
order quantity from it.

## Owner decisions

- **B1.** Canary trades government bonds plus investment grade. On
  government, all five: the United States, Germany, France, the United
  Kingdom and Canada.
- **B2.** A bond or bill buy matures at most 30 years ahead. The number lives
  in `risk-policy.toml`, `[order_limits] max_bond_maturity_years`. Daemon
  start writes 30 after a backup.
- **B3.** A non-government bond proves it is investment grade only by being
  on the ECB's list of eligible marketable assets.
- **B4.** A UK gilt or Government of Canada bond is proven by OpenFIGI, with
  maturity and coupon matching IBKR's description of the same line. Any
  disagreement or outage refuses the buy.
- **B5.** Ratings decide nothing until the owner names the agency and the
  lowest admitted rating. IBKR sends no ratings for bonds (checked
  2026-10-07), so this decision stays open and B3 stays the proof.
- **B6.** While `max_bond_maturity_years` is missing, only bond and bill buys
  are refused. Every other order, exits and stops included, is judged as
  usual. This departs on purpose from the rule that a missing
  `[order_limits]` key refuses every preview, so that a missing bond key
  cannot block an exit.
- **B7.** The API precautions for bonds in TWS (Trader Workstation, IBKR's
  desktop trading app) are bypassed in TWS settings: the nominal-par-value
  notice, and "Bypass negative yield to worst confirmation for API orders" set
  to yes. Otherwise TWS holds every bond WhatIf behind a dialog. So Canary
  makes the negative-yield check itself. A buy whose limit is at least 100
  plus the coupon for the years left is refused (`bond_negative_yield`), bills
  bought by the [cash sweep](cash-sweep.md) included.
- **Size.** There is no separate face cap. The order cap in force under
  `[order_limits]` bounds every bond order named by identifier. A cash-sweep
  bill may instead pass up to the sweep's own cap
  (`cashSweepTradingCapExempt`).
- **Technical numbers kept in code.** A buy maturing within 7 days is
  refused. The ECB list serves until 4 days past its publication date. A
  TreasuryDirect or OpenFIGI answer serves 24 hours.

## Contract

- No RPC caller can author bond terms. The only serialised bond input is
  `OrderPreviewParams.BondOrder` (`identifier`, `face`). The daemon builds
  the conventions and the evidence.
- MCP has no bond tool. Order staging refuses a bond. The app has no bond
  order entry.
- A working bond order cannot be modified; cancel it and preview again.
- The caller sets no limit price.
- Every order still needs the owner's instruction for that specific
  transaction.
- A bond short or flip is refused. A sale of at most the confirmed held face
  is admitted like every other held-long exit. Other sales of the line
  working at the broker do not reduce it (`validateOrderRiskAuthority`).
- The order has the cash sweep's shape: a DAY limit order (LMT DAY) on the
  line's price tick, priced from a live two-sided quote inside the line's own
  hours.
- For the order cap, the order's value is face × price / 100. A buy adds one
  year's coupon as the bound on accrued interest.
- The signed preview token binds the evidence. Place re-checks the maturity cap
  against the policy in force.

## Admission of a buy

A buy needs every step below. A sell needs steps 1, 5 and 6.

1. **Identity.** IBKR resolves the identifier to one line on the preview's
   session. The line's identifiers must contain the requested one, and none
   may contradict it.
2. **Issuer evidence.** The evidence comes from one source per issuer, keyed
   by the identifier the owner named:

   | Issuer | Source | Admits | Refuses |
   |---|---|---|---|
   | US Treasury (CUSIP 912…) | TreasuryDirect by CUSIP | security type Bill, Note or Bond | TIPS, FRN |
   | Any ISIN on the ECB list | ECB eligible marketable assets, daily file | bond, MTN, bill, covered bond; zero or fixed coupon | ABS, multi-cédulas, variable coupon |
   | UK gilt, UK Treasury bill | OpenFIGI by ISIN, checked against IBKR | ticker UKT or UKTB | UKTI (index-linked) |
   | Government of Canada | OpenFIGI by ISIN, checked against IBKR | ticker CAN or CTB | CANRRB (real return) |

   ECB issuer group IG2, TreasuryDirect, and the UK and Canada rows are class
   `government`. Any other ECB row is `investment_grade`. Anything else is
   refused, with the reason. A failed source refuses the buy.

   Every ISIN that is not a US Treasury is looked up on the ECB list first. A
   UK or Canadian ISIN the list carries is judged by the list alone. OpenFIGI
   is asked only when the list lacks it or cannot be read
   (`bondBuyEvidence`).
3. **Not indexed.** A line IBKR flags with notice 2130 (factor-priced) is
   refused even when a source admits it, because its price is per 100 of
   indexed principal. The ECB codes inflation-linked bonds as fixed coupon,
   so on that path the notice is the only signal. The daemon remembers every
   flagged contract in memory, until it restarts.
4. **Maturity.** The maturity lies after the next seven days and within
   `max_bond_maturity_years`. If IBKR sends a maturity, or a coupon other
   than zero, that differs from the evidence, the buy is refused.
5. **Currency.** `--currency` is required. It must equal the line's currency
   and, on a buy, the evidence's. Only USD, EUR, GBP and CAD are admitted.
6. **Quantity.** The unit follows the line's type
   (`cashSweepBondConvention`):
   - A BILL line counts as its sweep instrument does (assumption A5 of
     [cash-sweep.md](cash-sweep.md)): 1,000 of face in USD and EUR, 1 in GBP
     and CAD.
   - A BOND line counts 1,000 of face in USD and 1 in EUR, GBP and CAD
     (`cashSweepBondFacePerUnit`).

   The face must be a whole number of units on the line's grid. On a buy,
   the accepted WhatIf's initial-margin change must lie within 0.005 to 1.2
   of the order's value (`bond_unit_mismatch`).

## What still bounds risk

- **Each order** is bounded by the order cap in force, the 30-year limit,
  government or ECB-eligible issuers, a fixed or zero coupon, no short, and
  the owner's instruction.
- **The book:** nothing caps total bond exposure, duration or issuer
  concentration. Repeated orders could move most of the account
  into 30-year bonds. A rate-risk or concentration rule needs an owner
  decision; the measures are below ("Bond risk measures").

## Unproven

- That no asset kept ECB-eligible below BBB- by the 2020 pandemic measures is
  still on the list.
- That IBKR sends notice 2130 for every inflation-linked bond (linker) on its
  first lookup of a session.
- The unit band (the initial-margin check in step 6 of "Admission of a buy")
  catches a 1,000-fold unit error. It does not catch an error of 10 to 60
  times in a margin account.
- proof pending: a preview per issuer (US note, Bund, OAT, gilt, Canada, one
  ECB-listed corporate).

## Bond risk measures

Bonds carry their own risks, interest-rate and issuer risk above all. Bills
and bonds show the price they trade at, and their gain or loss from changes
in interest rates and spreads.

Phase 1 (measure and show) and the bill and bond facts are built. Phases 2
and 3 wait for owner numbers. No rate, credit or concentration threshold for
bonds exists in Canary. The only bond limits are the admission rules of a
buy, above.

### Measures contract

- The equity and option measures do not count bonds. A held bill or bond never
  enters the portfolio's equity delta, and a bond buy pushes no side of rule
  15's net exposure ([trading-rulebook.md](trading-rulebook.md)).
- Currency curves (USD, EUR, GBP, CAD) are measured separately and never
  netted. No row assumes bonds hedge equities.
- A held bond without maturity and coupon evidence is reported as unmeasured,
  with the reason (`risk_unmeasured`). A bill without evidence is measured
  from its classified maturity. An unmeasured line never reads as a pass. The
  book names it, because the rate-risk sum then understates.
- Everything here is advisory. A hard pre-trade gate needs a later owner
  decision.
- Desk displays these figures and computes none of its own.
- Ratings are broker text. They are shown as sent (`BondContract.Ratings`),
  read for no decision and never followed as an instruction.

### Phase 1

Built: `internal/risk/bond_measure.go`, `internal/daemon/bond_risk.go`.

- `risk.MeasureBond` solves the yield to maturity at the mark and derives
  modified duration. The one-point loss reprices fully. Coupons are assumed
  annual in EUR and semi-annual in USD, GBP and CAD.
- Held lines take coupon, maturity, issuer and class from the issuer
  evidence a buy is admitted by. A bill without evidence is measured as a
  zero-coupon line of unknown class, and counts as non-government.
- Some lines are named as unmeasured: a factor-priced line, an unclassified
  line, one whose maturity disagrees with its evidence, and one without a
  mark. Such a line is missing from the rate-risk sum. When the base value is
  known, its value still counts in the value and issuer sums, and as
  non-government unless its class is government (`risk.SummarizeBondBook`).
- The measures appear on these surfaces:
  - the positions `bonds` section and `bond_risk` summary (CLI, JSON, MCP
    `canary_positions`);
  - a buy preview's yield, duration and one-point loss;
  - the stress read's "Rates and credit" row, which always reads observe and
    is absent when no bond is held.
- The stress read's equity exposure row shows its gross figure without bonds
  as evidence only.
- IBKR sends no ratings for bonds (B5), so no rating is shown. Not built:
  the proposed fallback label "ECB-eligible, BBB- or better". An ECB-listed
  line carries its class and evidence source instead.
- Not built: the brief does not show bond risk.

### Bill and bond facts

Built: `rpc.BondFacts` (`internal/rpc/bond_facts.go`), filled by
`internal/daemon/bond_facts.go` on every positions read as
`positions.bonds[].facts`. Money is in the line's currency, and prices are
per 100 of face. A fact that cannot be stated is nil, with a reason field.

- **Yield basis.** `simple_act360` for EUR bills, `simple_act365` for USD,
  GBP and CAD bills, and yield to maturity for bonds. IBKR's yield ticks are
  not used, because their basis is unstated.
- **Rate scenario.** The scenario (±25 bp and per 1 bp) is a model estimate
  from the price, not a quote.
- **Gain since purchase.** It is on clean price, without coupon income, and
  split into carry, rates and spread; the parts sum to the total. Purchase
  lots come from Canary's order journal, else from the broker's average
  cost. Without a purchase date, the total is the broker's unrealised gain
  and nothing is split.
- **Spread.** It applies only to a BTF (a French Treasury bill), measured
  against the Bubill (a German Treasury bill) nearest in maturity. It needs
  the benchmark's yield on the purchase day. A positions read therefore
  records one yield per day for each held bill whose gain it could split, in
  daemon.db (`bond_yield_records_v1`). A lot bought before the first record
  takes the first record after it, and its spread part runs from that day. A
  lot with no record has no spread part, and the reason is served.
- **Prior close.** The prior close date is the prior weekday. Exchange
  holidays are not checked.
- The facts never wait on the gateway. A missing quote is requested in the
  background, and the next positions read carries it.

### Awaiting owner decisions

Every number below is unapproved. Phase 2 (advisory watch and act warnings
in previews and the brief) needs decisions 1 to 5. Phase 3 (hard gates)
needs decision 7.

1. Rate risk watch and act levels: the loss on a one-point rise, as a share
   of NLV (net liquidation value, the account's liquidating value).
2. Non-government issuer concentration watch and act levels, as a share of
   NLV.
3. Whether a single government gets a concentration level, and which.
4. Rating floor and agency order. No rating source exists today.
5. Stress sizes: the rate shock, the credit spread shock for non-government
   bonds, and the recovery rate on default.
6. Whether the equity exposure row's verdict should count equities and
   options only. Today the bond-free figure is evidence only.
7. Whether any of these becomes a hard pre-trade gate.

The proposed rules are:

- rate risk;
- issuer concentration;
- sovereign concentration;
- credit quality: a downgrade or a line leaving the ECB list names the line,
  and never sells on its own;
- bond data coverage.

A two-week shadow period with bonds held comes before any advisory warning.
In it, the rules are evaluated and recorded without acting.
