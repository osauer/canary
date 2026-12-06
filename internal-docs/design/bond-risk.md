# Bond risk (interest rate, issuer credit, concentration)

Canary measures the rate and credit risk of held bills and bonds and shows the
facts a holder needs. This page is for anyone changing those measures or
proposing a bond limit. State at 2026-12-06 10:05 CET: phase 1 (measure and
show) and the bill and bond facts are built and on main; phases 2 and 3 wait
for owner numbers. No rate, credit or concentration threshold for bonds exists
in Canary; the only bond limits are the admission rules of a buy in
[bond-orders.md](bond-orders.md).

The record follows `.agents/docs/risk-policy-contract.md`. Bond orders are in
[bond-orders.md](bond-orders.md).

## Owner decisions

- 2026-10-06 21:34 CEST: "Design a proper handling solution for bonds - they
  have a different risk profile for example interest rate risk, counterparty
  risk (check issuer ratings!), ..."
- 2026-10-07 20:43 CEST: "Phase1 Go".
- 2026-10-11 14:07 CEST: "bills and bonds must show the price they trade at
  and their gain or loss from interest-rate and risk (spread) changes".
- 2026-10-11 15:39 CEST: the facts build approved.

## Contract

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

## Phase 1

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
- IBKR sends no ratings for bonds (checked 2026-10-07), so no rating is shown.
  Not built: the proposed fallback label "ECB-eligible, BBB- or better"; an
  ECB-listed line carries its class and evidence source instead.
- Not built: the brief does not show bond risk.

## Bill and bond facts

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

## Awaiting owner decisions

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
