# IBKR Third-Party Services Reporting Application

What this is: the owner's ready-to-send application package to register Canary as a listed provider in Interactive Brokers' **Third-Party Services** (`Performance & Reports → Third-Party Reports → Third-Party Services`).

Who should read it: the owner, when submitting or following up on the IBKR Third-Party Services listing.

State: ready to send (audited against `internal/flexstmt/` and `internal/daemon/flex_fetch.go` on 2026-12-13; owner decision 2026-12-13 11:11 CET).

## Why apply

Today every new Canary user must manually create an Activity Flex Query with 8 core and up to 7 optional sections in IBKR Client Portal, choose Select All fields, set XML and date/time formats, enable Flex Web Service, and generate a 1-year token.

Once IBKR lists Canary as a Third-Party Services provider:
1. A user opens IBKR Client Portal → **Performance & Reports → Third-Party Reports → Third-Party Services**.
2. They check **Canary** and click **Save**.
3. IBKR automatically provisions Canary's predefined Activity Flex Query and displays a ready-made **Query ID** and **Token**.
4. Canary's existing `FlexStatementService.SendRequest` / `GetStatement` (`v=3`, with `fd`/`td` date-range overrides) works unchanged — no central Canary server, no hosted credential storage, no architectural change.

## Where to apply

- **Primary contact email:** `reportingintegration@interactivebrokers.com`
- **Backup / IBKR portal channel:** IBKR Client Portal → **Help → Secure Message Center → Create Ticket → Reporting / Flex Queries / Third-Party Services** (referencing the ticket from an existing IBKR client account can help route the request).
- **What IBKR sends back:** IBKR's **Third-Party Onboarding Questionnaire** (contact details, delivery method = **Flex Web Service pull by client**, and the exact Activity Flex Query template specification below).

## Owner checklist before sending

Fill in the bracketed placeholders in the draft email below:
- `[Your Full Name]`
- `[Your Email Address]`
- `[Optional: Legal Entity / Individual Developer Name]` (confirm with IBKR whether an individual/open-source maintainer can be listed or if a business entity is required)
- `[Optional: Your IBKR Account ID — only if sending via IBKR Secure Message Center; never publish in git]`

## Ready-to-send first email

Keep the initial email short. IBKR's team will reply with their onboarding questionnaire; keep the full field table below for that second step.

**To:** `reportingintegration@interactivebrokers.com`
**Subject:** Third-Party Services listing inquiry — Canary (local open-source IBKR tool)

> Hello IBKR Reporting Integration Team,
>
> I maintain Canary (`https://osauer.dev/canary/`, `https://github.com/osauer/canary`), an MIT-licensed desktop tool that Interactive Brokers clients run locally alongside IB Gateway or TWS for portfolio risk checks, reconciliation, and performance tracking.
>
> Right now our users have to build an Activity Flex Query by hand in Client Portal. I would like to ask about listing Canary under **Performance & Reports → Third-Party Reports → Third-Party Services**, so users can enable a predefined Activity Flex Query with a single checkbox and retrieve their Query ID and Token directly in Client Portal.
>
> A quick note on architecture: Canary runs entirely on the client's own computer and pulls read-only XML statements directly via Flex Web Service v3 (`SendRequest` / `GetStatement`). We do not run a central server, do not receive SFTP pushes, and never hold client tokens or account data.
>
> Could you send me the onboarding questionnaire and let me know:
> 1. What is required to list a local, open-source Flex Web Service client under Third-Party Services?
> 2. Whether a Third-Party Services Query ID supports `fd`/`td` date-range overrides on `SendRequest` (Canary requests both multi-day windows and single-day statements)?
>
> Happy to share our full Activity Flex Query specification once you let me know the right format.
>
> Best regards,
>
> `[Your Full Name]`
> `https://osauer.dev/canary/`
> `[Your Email Address]`

## Step 2 reference: Exact Flex Query template specification (`canary-reporting-flex-v2`)

Use this specification once IBKR replies with their Third-Party Onboarding Questionnaire (do not paste all of it into the first email). Audited against `internal/flexstmt/` (`manifest.go`, `flexstmt.go`, `edge_records.go`, `settlement.go`, `fx.go`, `financing.go`, `interest_tiers.go`) and `internal/daemon/flex_fetch.go`. Every section uses **Select All** fields and **empty filters**.

### General & delivery settings

| Setting | Binding requirement in Canary |
|---|---|
| Query Type | Activity Flex Query (not Trade Confirmation) |
| Format | Uncompressed XML (`<FlexQueryResponse>`, no XML namespace) |
| Web Service Protocol | Flex Web Service `v=3` (`SendRequest` / `GetStatement`) |
| Date Range Override | **Must accept `fd=YYYYMMDD` & `td=YYYYMMDD` overrides** (35-day rolling, 365-day backfill chunks, and single-day `fd=D&td=D` FX/interest pulls) |
| Default Period | `Last 365 Calendar Days` or `Custom Date Range` (with `fd`/`td` override enabled) |
| Accounts | Single account; real `accountId` (no alias substitution; not consolidated) |
| Models | None / unrestricted (`model=""` required by settlement, FX, lending, and interest-tier parsers) |
| Account Segment | All / unsplit (`accountSegment=""` or `"ALL"` required by `settlement.go`) |
| Breakout by Currency | **Yes** (native per-currency rows required in Cash Report & Interest Accruals; `BASE_SUMMARY` alone is skipped) |
| Date Format | `yyyyMMdd` |
| Time Format | `HHmmss` (24-hour) |
| Date/Time Separator | `;` (semicolon) |
| Filters | None (all empty) |

### Core sections (8 — required)

| # | IBKR Section Name | XML Container / Row | Level of Detail | Notes from parser |
|---|---|---|---|---|
| 1 | Trades | `Trades` / `Trade` | **Executions** (`EXECUTION`) | Needs `Select All` (including `brokerageOrderID`, `ibOrderID`, `ibExecID`, `IBCommission`, `IBCommissionCurrency`, `fifoPnlRealized`) |
| 2 | Financial Instrument Information | `SecuritiesInfo` / `SecurityInfo` | All fields | Contract metadata, option strikes & expiries |
| 3 | Open Positions | `OpenPositions` / `OpenPosition` | **Summary** (`SUMMARY`) | Needs `Select All` (including `positionValue`, `position`, `multiplier`, `markPrice`, `costBasisPrice`, `costBasisMoney`, `fifoPnlUnrealized`) |
| 4 | Options, Exercises, Assignments and Expirations | `OptionEAE` / `OptionEAE` | All fields | Option lifecycle & exercise reconciliation |
| 5 | Corporate Actions | `CorporateActions` / `CorporateAction` | All fields | Splits, mergers & exclusions |
| 6 | Transfers | `Transfers` / `Transfer` | Detail (individual rows) | Capital flow reconciliation & performance flows |
| 7 | Cash Transactions | `CashTransactions` / `CashTransaction` | **Detail** (individual dated rows, not Summary) | Deposits, withdrawals, dividends, interest, tax, fees |
| 8 | Net Asset Value (NAV) Summary in Base | `EquitySummaryInBase` / `EquitySummaryByReportDateInBase` | All fields | Daily equity series (`reportDate`, `currency`, `total`, SLB direct fields) |

### Optional sections (7 — include in the template where IBKR supports them)

| # | IBKR Section Name | XML Container / Row | Level of Detail | Parser notes / verification status |
|---|---|---|---|---|
| 9 | Cash Report | `CashReport` / `CashReportCurrency` | **Per-currency rows** (Breakout by Currency = Yes; not `BASE_SUMMARY` only) | Verified in code (`settlement.go`, `fx.go`): needs `startingCash`, `endingCash`, `endingSettledCash`, SLB collateral fields |
| 10 | Interest Accruals | `InterestAccruals` / `InterestAccrualsCurrency` | **Per-currency rows** (Breakout by Currency = Yes; not `BASE_SUMMARY` only) | Verified in code (`fx.go`): needs `startingAccrualBalance`, `endingAccrualBalance`, `interestAccrued`, `accrualReversal`, `fxTranslation` |
| 11 | Currency Conversion Rate | `ConversionRates` / `ConversionRate` | All fields | Confirm availability across regional IBKR portals; Forex Balances / P&L Details are not substitutes |
| 12 | Interest Details (Tiers) | `TierInterestDetails` / `TierInterestDetail` | Per-currency rows, all fields | **Confirm with IBKR:** coded from IBKR Flex reference (`interest_tiers.go`); not yet observed in a live broker XML |
| 13 | Securities Borrowed/Lent | `SLBOpenContracts` / `SLBOpenContract` | All fields | Stock lending loan balances & FX lending attribution |
| 14 | Securities Borrowed/Lent Activity | `SLBActivities` / `SLBActivity` | All fields | Stock lending activity for FX attribution |
| 15 | Securities Borrowed/Lent Fee Details | `SLBFees` / `SLBFee` | All fields | Earned customer net stock-lending fees |

## After IBKR approves the listing

Once IBKR confirms Canary is live in Third-Party Services:
1. Test enabling Canary in IBKR Portal → **Performance & Reports → Third-Party Reports → Third-Party Services** and verify:
   - the issued Query ID + Token pass `canary setup reporting`,
   - `fd`/`td` date-range overrides work for both 35-day / 365-day Edge pulls and single-day `canary reporting fx --backfill` pulls, and
   - if `TierInterestDetails` appears in live XML, verify `internal/flexstmt/interest_tiers.go` against the real attributes.
2. Simplify Card 1 in `internal/reportingsetup/page.html` to a single step: *"Open IBKR Portal → Performance & Reports → Third-Party Reports → Third-Party Services, check **Canary**, click Save, and paste the Query ID & Token below."*
3. Keep the manual/AI Activity Flex Query path as a fallback for IBKR regional entities or accounts where Third-Party Services is restricted.
