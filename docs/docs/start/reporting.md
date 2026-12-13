# Set up broker reporting

Updated: 2026-12-13 12:10 CET

After this page Canary can fetch your account statements from Interactive
Brokers. Reconciliation, statement-based performance, Canary Edge, FX
contribution, broker cash interest rates and stock-lending income all read
them. A working Gateway connection does not provide them: you create one
Activity Flex Query in the IBKR Client Portal and give Canary its Query ID and
a token.

To start the setup:

- **In Claude Desktop:** ask Claude *"Set up my IBKR statements"* and approve
  the prompt. Canary opens a local setup page in your browser on `127.0.0.1`.
  You do not need Terminal or a Claude Desktop restart.
- **From a terminal:** run `canary setup reporting`. On macOS and Linux
  desktops it opens the same local browser page; over SSH or in headless shells
  it runs in the terminal instead (or pass `--terminal`).

The token only retrieves statements. It grants no order or account-management
authority. Keep it private: never paste it into a shell command, an AI chat, a
support message, a screenshot or Canary's TOML file.

[![IBKR Activity Flex Query setup checkpoints](../../diagrams/flex-reporting-setup.svg)](../../diagrams/flex-reporting-setup.svg)

## Before you start: IBKR's single-session rule

IBKR allows one active session per username across IB Gateway, TWS and Client
Portal. Logging into Client Portal with the same username disconnects IB
Gateway or TWS, and an auto-reconnecting Gateway can log you out of Client
Portal mid-setup.

- Complete Steps 1–3 below, click **Log Out** in Client Portal, and let IB
  Gateway reconnect.
- To avoid session handoffs altogether, create a second IBKR user login in
  Account Management dedicated to IB Gateway or TWS.

## 1. Create one Activity Flex Query

1. In Client Portal open **Performance & Reports → Flex Queries** (or **Menu →
   Reporting → Flex Queries**). If an account selector opens, pick only the
   account Canary uses.
2. Under **Activity Flex Query** click **+**. Do not use Trade Confirmation
   Flex Query: it does not contain the statement sections Canary needs.
3. Name it, for example `Canary Reporting`.

### Drafting sections with IBKR's "Configure with AI"

If your Client Portal shows **Configure with AI** on the Flex Queries page, you
can paste the prompt below to draft the sections, then open **Edit Manually**
to check detail levels, **Select All**, Delivery and General settings before
saving:

```text
Create an XML Activity Flex Query for one selected account (use the real Account ID, no account alias, no symbol or model filters) covering the Last 365 Calendar Days with Date Format yyyyMMdd, Time Format HHmmss, Date/Time Separator ; (semicolon), and Breakout by Currency enabled. Select all fields in each section: Trades at Executions detail, Financial Instrument Information, Open Positions at Summary detail, Options Exercises Assignments and Expirations, Corporate Actions, Transfers, Cash Transactions at Detail level, Net Asset Value (NAV) Summary in Base, Cash Report (with currency breakout), Interest Accruals (with currency breakout), Currency Conversion Rate, Interest Details (Tiers), Securities Borrowed/Lent, Securities Borrowed/Lent Activity, and Securities Borrowed/Lent Fee Details.
```

> IBKR's AI drafter sometimes omits fields or leaves Trades at Summary detail.
> Open **Edit Manually**, check the table below, and let `canary setup
> reporting` verify the saved query against IBKR.

### Checking the editor with a screenshot

If you use Claude Desktop or Claude Code, you can take a screenshot of the
**Activity Flex Query editor** (with your Account ID cropped or hidden) and ask
it to check your sections, detail levels and format settings before clicking
**Create**. Never share screenshots of the Flex Web Service token screen, and
never paste a token or Account ID into chat.

### Sections to include

Add every **Required** section below so reconciliation, performance and Edge
work, plus whichever **Optional** sections your account offers so you do not
have to edit the query later. In each section's field picker choose **Select
All**, then save the section. Canary ignores fields it does not use. Leave
**Filters** empty.

| Section in Client Portal | Detail | Level | Used by |
| --- | --- | --- | --- |
| **Trades** | **Executions** | Required | Edge, Scorecard, YTD realised P&L, exercise recon |
| **Financial Instrument Information** | All fields | Required | Contract metadata, option strikes and expiries |
| **Open Positions** | **Summary** | Required | Edge open snapshot, FX book, comparable equity |
| **Options, Exercises, Assignments and Expirations** | All fields | Required | Option lifecycle and exercise reconciliation |
| **Corporate Actions** | All fields | Required | Splits, mergers and exclusions |
| **Transfers (ACATS, Internal)** | All fields | Required | Capital flow reconciliation and performance flows |
| **Cash Transactions** | **Detail** | Required | Deposits, withdrawals, dividends, interest, tax, fees |
| **Net Asset Value (NAV) Summary in Base** | All fields | Required | Daily equity series, reconciliation and Edge account P&L |
| **Cash Report** | Per-currency rows | Optional | FX contribution, currency leveling and cash-sweep baseline |
| **Interest Accruals** | Per-currency rows | Optional | FX contribution and measured currency-leveling rates |
| **Currency Conversion Rate** | All fields | Optional | FX contribution and dated non-base Edge horizons *(not offered in all Portal variants; Forex Balances/P&L Details are not substitutes)* |
| **Interest Details (Tiers)** | All fields | Optional | Broker credit/debit cash rates in `canary account`, cash sweep and policy check |
| **Securities Borrowed/Lent** | All fields | Optional | Managed stock loans in Positions and FX lending balances *(if enrolled)* |
| **Securities Borrowed/Lent Activity** | All fields | Optional | FX lending activity *(if enrolled)* |
| **Securities Borrowed/Lent Fee Details** | All fields | Optional | Stock lending income in `canary lending fees` and Edge *(if enrolled)* |

Missing optional sections do not block setup or degrade core reporting status.
Features that need an unconfigured optional section read as unavailable, never
as zero. The exact XML attributes Canary checks are listed in the generated
[reporting Flex query reference](../reference/edge-flex.md).

## 2. Configure delivery and date format

Under **Delivery Configuration**:

- **Accounts:** the one account Canary uses, not a consolidated report.
- **Models:** unrestricted.
- **Format:** **XML** (not CSV or Text).
- **Period:** **Last 365 Calendar Days**.

Under **General Configuration**:

- **Date Format:** `yyyyMMdd`
- **Time Format:** `HHmmss` (24-hour)
- **Date/Time Separator:** `;` (semicolon)
- **Breakout by Currency:** **Yes** (so Cash Report and Interest Accruals carry native currency rows rather than Base Summary alone)
- Keep the real **Account ID** in the XML, not an alias.

Click **Continue**, then **Create**. On the Flex Queries page, click the
query's information (`i`) icon and copy its numeric **Query ID**.

## 3. Enable the Flex Web Service (set 1-Year expiry)

On the Flex Queries page open **Flex Web Service Configuration**, enable
**Flex Web Service Status**, save, and generate a token:

- **Token expiry:** change it from IBKR's **6 Hours** default to **1 Year** (or
  the longest period offered). Leaving the 6-hour default causes Canary to stop
  receiving statements the next morning.
- **IP restriction:** optional; if set, it must allow the machine running
  Canary.

Generating a new token invalidates the old one immediately. Copy the **Current
Token**, then click **Log Out** in Client Portal so IB Gateway / TWS can stay
connected.

## 4. Activate it in Canary

### Claude Desktop (`.mcpb`)

Ask Claude *"Set up my IBKR statements"* (or *"Check my broker reporting
setup"*). When you approve `canary_reporting_setup`, Canary opens a local setup
page in your browser on `127.0.0.1` with the IBKR prompt, Query ID and token
pointers, and a masked form. Never paste your Flex token or Account ID into
Claude chat. Once setup completes, return to Claude: you do not need to quit or
restart Claude Desktop, because `canary mcp` connects to the restarted daemon
on the next message.

### Command line

```sh
canary setup reporting
```

On macOS and Linux desktops, `canary setup reporting` opens the same local
`127.0.0.1` page in your browser. Over SSH or in headless shells it falls back
to the terminal prompt; pass `--web` or `--terminal` to pick explicitly.

### What Canary checks

Whether you enter the Query ID and token in the local browser page (which binds
strictly to `127.0.0.1` with a one-time link and closes once active or after 10
minutes idle) or in `--terminal` mode (echo off), Canary writes the token to a
private `0600` file, fetches a live test report in memory, and replaces your
local config only if validation passes. If IBKR returned CSV, a Trade
Confirmation query, the wrong date format, an inactive Flex service or a wrong
token or Query ID, Canary names the Client Portal setting to change.

A 35-day window with no transfers, corporate actions or option expirations
cannot prove the columns of those sections because IBKR omits enabled sections
that have no rows. When core account equity passes with no missing fields, the
browser page activates and lists any quiet sections; `--terminal` lets you
press Return (`[Y/n]`) to activate. A returned row missing a required field
always stops activation. Do not place a trade just to fill a section.

On success Canary restarts the daemon and starts fetching your first statement
right away rather than waiting for the `06:30 Europe/Berlin` daily window, then
paces the 365-day Edge backfill.

### Manual configuration fallback

The wizard needs an interactive terminal. Where it cannot run, store the
token yourself. This works in Bash and
Zsh, prompts without echo, and keeps the token out of the command line and
shell history. Cancelled or empty input leaves an existing token unchanged.

```sh
(
  set -eu
  umask 077
  mkdir -p "$HOME/.config/ibkr"
  chmod 700 "$HOME/.config/ibkr"
  printf 'Paste Flex token: '
  IFS= read -rs flex_token || { printf '\nToken unchanged: input cancelled.\n' >&2; exit 1; }
  printf '\n'
  case "$flex_token" in
    *[![:space:]]*) ;;
    *) printf 'Token unchanged: empty input.\n' >&2; exit 1 ;;
  esac
  token_tmp=$(mktemp "$HOME/.config/ibkr/flex-token.XXXXXX")
  trap 'rm -f "$token_tmp"; unset flex_token' EXIT
  trap 'exit 1' HUP INT TERM
  printf '%s\n' "$flex_token" > "$token_tmp"
  unset flex_token
  mv -f "$token_tmp" "$HOME/.config/ibkr/flex-token"
)
```

Then add this to the configuration file (`$CANARY_CONFIG` when set, otherwise
`${XDG_CONFIG_HOME:-$HOME/.config}/ibkr/config.toml`) and run `canary restart`:

```toml
[flex]
enabled = true
query_id = "YOUR_QUERY_ID"
token_path = "~/.config/ibkr/flex-token"
```

## 5. Check it

```sh
canary reporting status
canary recon show
canary edge
```

| Reporting state | Meaning | What to do |
| --- | --- | --- |
| `current` | Fresh statements satisfy every core requirement the report can show. | Nothing. |
| `backfilling` | Canary is fetching its first statement or pacing the year of history. | Wait; it retries by itself. The first Edge review takes several minutes. |
| `configured` | Setup is sound, but a required section was not returned. | If the account had that activity, add the section with Select All and save. |
| `action_required` | A credential problem, a returned row missing a named field, or a broker response that needs attention. | Follow the named reason. |
| `unavailable` | Canary cannot read its local reporting settings. | Check the `[flex]` block and the token file. |

The reasons `token_expired`, `token_invalid`, `query_invalid`,
`service_inactive` and `ip_restricted` need a correction in the Portal or in
Canary. Other reasons are temporary and retried, including IBKR's Saturday
Flex maintenance.

To repair a query, edit it in the Portal and keep its Query ID. Canary checks
the next report and rebuilds its history by itself. Run
`canary setup reporting` again only for a new Query ID, a rotated token, or an
immediate check.

In Edge, `insufficient_evidence` means the year's report came back without a
Trades section. If the account traded in that period, add Trades at Executions
detail to the query.

## See the fills you enter by hand

`canary reporting costs` and the decision scorecard measure the fills IBKR
reports to Canary's API client. TWS reports fills entered in TWS itself, or by
another API client, only to its master client. To include them, set **Global
Configuration → API → Settings → Master API client ID** in TWS to Canary's
client ID (`15` unless you set `[gateway] client_id`). The `Executions` row of
`canary status` reads `all clients` once such a fill has been seen. Until
then it reads `other-client fills not yet observed`, which does not mean the
TWS setting is wrong.

## FX contribution

If you included **Cash Report**, **Interest Accruals** and **Currency
Conversion Rate** (plus the lending sections if enrolled) in Step 1, the daemon
starts fetching the year's single-day FX statements automatically once
reporting is active. Under IBKR's pacing limits, a full year takes an hour or
more in the background; a period with a gap shows the known days and the
missing dates and gives no total.

If you add those FX sections to an existing query later — after Canary has
already fetched daily reports that lacked them — tell Canary to retry those
earlier days:

```sh
canary reporting fx --backfill
```

An agent can read the result through `canary_reporting_fx` but cannot trigger a
retry backfill.

IBKR documents the Portal steps in
[Create an Activity Flex Query](https://www.ibkrguides.com/clientportal/performanceandstatements/activityflex.htm).
The `[flex]` keys are in the [configuration reference](../reference/config.md).
If reporting still does not advance, see [Troubleshooting](troubleshooting.md).
