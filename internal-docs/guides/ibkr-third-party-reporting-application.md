# IBKR Third-Party Services Reporting Application

What this is: the owner's ready-to-send application package to register Canary as a listed provider in Interactive Brokers' **Third-Party Services** (`Performance & Reports → Third-Party Reports → Third-Party Services`).

Who should read it: the owner, when submitting or following up on the IBKR Third-Party Services listing.

State: ready to send (checked against `internal/flexstmt/manifest.go` `canary-reporting-flex-v2` on 2026-12-13; owner decision 2026-12-13 11:11 CET).

## Why apply

Today every new Canary user must manually create an Activity Flex Query with 8 core + 7 optional sections in IBKR Client Portal, select all fields, set XML and date/time formats, enable Flex Web Service, and generate a 1-year token.

Once IBKR lists Canary as a Third-Party Services provider:
1. A user opens IBKR Portal → **Performance & Reports → Third-Party Reports → Third-Party Services**.
2. They tick **one checkbox: Canary** and click **Save**.
3. IBKR automatically provisions Canary's exact Activity Flex Query template and displays a ready-made **Query ID** and **Token**.
4. Canary's existing `FlexStatementService.SendRequest` / `GetStatement` pull works unchanged — zero central Canary server, zero hosted credential storage, zero architectural change.

## Where to apply

IBKR onboards third-party reporting software providers through its Reporting Integration team:

- **Primary contact email:** `reportingintegration@interactivebrokers.com`
- **Backup / IBKR portal channel:** IBKR Portal → **Help → Secure Message Center → Create Ticket → Category: Reporting / Flex Queries / Third-Party Services** (if emailing from an existing IBKR client account, referencing the ticket speeds up routing).
- **What IBKR sends back:** IBKR's **Third-Party Onboarding Questionnaire** (requesting company/project contact details, delivery method = **Flex Web Service / pull by client**, and the exact Activity Flex Query template specification below).

## Owner checklist before sending

Fill in the bracketed placeholders in the draft email below:
- `[Your Full Name]`
- `[Your Email Address]`
- `[Optional: Legal Entity / Individual Developer Name]` (IBKR accepts individual/open-source developers as well as companies; confirm if they require a business entity for public listing)
- `[Optional: Your IBKR Account ID — only if sending via IBKR Secure Message Center; never publish in git]`

## Ready-to-send email draft

**To:** `reportingintegration@interactivebrokers.com`
**Subject:** Third-Party Services Reporting Integration Request — Canary (Open-Source Local IBKR Portfolio & Risk Tool)

> Hello IBKR Reporting Integration Team,
>
> I am the creator of **Canary** (`https://osauer.dev/canary/` | `https://github.com/osauer/canary`), an MIT-licensed, local-first portfolio risk, performance, and reconciliation tool for Interactive Brokers clients.
>
> We would like to apply to list **Canary** under **Client Portal → Performance & Reports → Third-Party Reports → Third-Party Services**, so IBKR clients using Canary can enable our pre-configured Activity Flex Query with a single checkbox instead of manually assembling 15 Flex sections.
>
> **Architecture & Security Summary**
> - **Delivery model:** Client-side pull via IBKR's standard **Flex Web Service** (`FlexStatementService.SendRequest` / `GetStatement`).
> - **100% local execution:** Canary runs strictly on the client's own computer. We do **not** operate a central server, do **not** collect or store client tokens or account data, and do **not** request SFTP push delivery.
> - **Read-only reporting scope:** The Flex Query is used strictly for read-only post-trade reconciliation, performance series, FX attribution, cash interest rates, and historical review.
> - **Client flow:** The IBKR client enables Canary in Third-Party Services, receives the pre-configured Query ID and Flex Web Service Token in Client Portal, and enters them directly into their local Canary installation.
>
> Please send us the **Third-Party Services Onboarding Questionnaire** and let us know any requirements for listing a local, open-source Flex Web Service client.
>
> For reference, our required Activity Flex Query template (`canary-reporting-flex-v2`) is attached/summarized below:
> - **Query type:** Activity Flex Query
> - **Format:** XML (`Include Canceled Trades: No`, `Include Audit Trail Fields: No`, `Account ID: Real Account ID`, `Display Account Alias: No`)
> - **Period:** `Last 365 Calendar Days` (or `Last 30 Calendar Days` / daily statement; Canary handles both daily and 365-day windows)
> - **Date / Time / Separator:** `yyyyMMdd`, `HHmmss`, `;` (semicolon)
> - **Sections (Select All fields, no filters):**
>   1. Trades — Level of Detail: **Executions**
>   2. Financial Instrument Information
>   3. Open Positions — Level of Detail: **Summary**
>   4. Options, Exercises, Assignments and Expirations
>   5. Corporate Actions
>   6. Transfers
>   7. Cash Transactions
>   8. Net Asset Value (NAV) Summary in Base
>   9. Cash Report
>   10. Interest Accruals
>   11. Currency Conversion Rate
>   12. Interest Details (Tiers)
>   13. Securities Borrowed/Lent
>   14. Securities Borrowed/Lent Activity
>   15. Securities Borrowed/Lent Fee Details
>
> Best regards,
>
> `[Your Full Name]`
> Creator, Canary (`https://osauer.dev/canary/`)
> `[Your Email Address]`

## Exact Flex Query template specification (`canary-reporting-flex-v2`)

Use this table verbatim when filling out IBKR's Third-Party Onboarding Questionnaire. Every section uses **Select All** fields and **empty filters**.

### General settings

| Setting | Value |
|---|---|
| Query Type | Activity Flex Query |
| Format | XML |
| Period | Last 365 Calendar Days |
| Date Format | `yyyyMMdd` |
| Time Format | `HHmmss` |
| Date/Time Separator | `;` (semicolon) |
| Account ID | Real Account ID (do not substitute account alias) |
| Profit and Loss | Default / FIFO |
| Filters | None (all empty) |

### Core sections (8 — required)

| # | IBKR Section Name | XML Container / Row | Level of Detail |
|---|---|---|---|
| 1 | Trades | `Trades` / `Trade` | **Executions** |
| 2 | Financial Instrument Information | `SecuritiesInfo` / `SecurityInfo` | Default |
| 3 | Open Positions | `OpenPositions` / `OpenPosition` | **Summary** |
| 4 | Options, Exercises, Assignments and Expirations | `OptionEAE` / `OptionEAE` | Default |
| 5 | Corporate Actions | `CorporateActions` / `CorporateAction` | Default |
| 6 | Transfers | `Transfers` / `Transfer` | Default |
| 7 | Cash Transactions | `CashTransactions` / `CashTransaction` | Default |
| 8 | Net Asset Value (NAV) Summary in Base | `EquitySummaryInBase` / `EquitySummaryByReportDateInBase` | Default |

### Optional sections (7 — recommended in the template so FX, cash rates, and stock lending work out of the box)

| # | IBKR Section Name | XML Container / Row | Unlocks |
|---|---|---|---|
| 9 | Cash Report | `CashReport` / `CashReportCurrency` | FX contribution, currency-leveling balances, cash-sweep settlement baseline |
| 10 | Interest Accruals | `InterestAccruals` / `InterestAccrualsCurrency` | FX contribution and currency-leveling interest rates |
| 11 | Currency Conversion Rate | `ConversionRates` / `ConversionRate` | FX contribution and non-base-currency Edge horizons |
| 12 | Interest Details (Tiers) | `TierInterestDetails` / `TierInterestDetail` | Broker cash credit/debit rates in account & cash-sweep checks |
| 13 | Securities Borrowed/Lent | `SLBOpenContracts` / `SLBOpenContract` | Stock lending loan balances and FX lending attribution |
| 14 | Securities Borrowed/Lent Activity | `SLBActivities` / `SLBActivity` | Stock lending activity for FX attribution |
| 15 | Securities Borrowed/Lent Fee Details | `SLBFees` / `SLBFee` | Earned stock-lending fees |

## After IBKR approves the listing

Once IBKR confirms Canary is live in Third-Party Services:
1. Test enabling Canary in IBKR Portal → **Performance & Reports → Third-Party Reports → Third-Party Services** and verify the issued Query ID + Token pass `canary setup reporting` cleanly.
2. Simplify Card 1 in `internal/reportingsetup/page.html` to a single instruction: *"Open IBKR Portal → Performance & Reports → Third-Party Reports → Third-Party Services, tick **Canary**, click Save, and paste the Query ID & Token below."*
3. Keep the manual/AI Activity Flex Query path as a fallback for IBKR regional entities or accounts where Third-Party Services is restricted.
