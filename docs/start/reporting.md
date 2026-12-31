# Set up broker reporting

Updated: 2026-12-13 12:10 CET

Reconciliation, statement equity, Canary Edge, FX contribution, broker cash
interest rates and stock-lending income read Interactive Brokers (IBKR)
Activity Flex statements. The live IB Gateway or Trader Workstation (TWS)
socket does not carry them. Create one Activity Flex Query in IBKR Client
Portal, generate a Flex Web Service token, and register both in Canary via
`canary setup reporting` (or ask Claude to set up Canary broker reporting).

The Flex token grants statement retrieval only, never order or account-change
authority. Never paste your Flex token or Account ID into chat, shell
arguments, screenshots, issue reports or `config.toml`.

[![IBKR Activity Flex Query setup checkpoints](../../site/diagrams/flex-reporting-setup.svg)](../../site/diagrams/flex-reporting-setup.svg)

## Single-session rule

IBKR permits one active brokerage session per username across IB Gateway, TWS
and Client Portal. Signing into Client Portal disconnects a Gateway/TWS session
sharing that username, and Gateway auto-reconnect can sign you out of Client
Portal mid-setup. Finish Steps 1-3, click `Log Out` in Client Portal so
Gateway reconnects, or create a dedicated second IBKR username for Gateway/TWS
in Account Management.

## 1. Create one Activity Flex Query

1. In Client Portal, open `Performance & Reports -> Flex Queries` (or
   `Menu -> Reporting -> Flex Queries`) and select the single account Canary
   reads.
2. Click `+` beside `Activity Flex Query` (never `Trade Confirmation Flex
   Query`, which lacks statement sections) and name it, e.g. `Canary Reporting`.

If your Portal offers `Configure with AI` (200-character limit), paste this
194-character prompt to select all core and FX sections:

```text
XML, last 365 days, all fields: Trades executions, Open Positions summary, Cash Transactions, Transfers, Corporate Actions, Option Exercises, Securities Info, NAV, Cash Report, Interest Accruals
```

> IBKR's AI drafter often leaves `Delivery Configuration -> Format` set to
> `CSV`. Click `Edit Manually`, switch `Format` to `XML` (and set `General
> Configuration -> Include Currency Rates?` to `Yes` if present), then save. If
> you ask an assistant to check a screenshot of the editor before saving, crop
> out your Account ID and never screenshot the Flex token screen.

### Sections to include

Enable every `Required` section below plus any `Optional` sections offered on
your account, clicking `Select All` in each field picker and leaving `Filters`
blank. Canary ignores unused fields, and missing optional sections leave
their specific features `unavailable` (never `0`). Full XML field contracts
live in the [reporting Flex query reference](../reference/edge-flex.md).

| Section in Client Portal | Detail | Level | Used by |
| --- | --- | --- | --- |
| Trades | Executions | Required | Edge, Scorecard, YTD realised P&L, exercise recon |
| Financial Instrument Information | All fields | Required | Contract metadata, option strikes and expiries |
| Open Positions | Summary | Required | Edge open snapshot, FX book, comparable equity |
| Options, Exercises, Assignments and Expirations | All fields | Required | Option lifecycle and exercise reconciliation |
| Corporate Actions | All fields | Required | Splits, mergers and exclusions |
| Transfers (ACATS, Internal) | All fields | Required | Capital-flow reconciliation and performance flows |
| Cash Transactions | Detail | Required | Deposits, withdrawals, dividends, interest, tax, fees |
| Net Asset Value (NAV) Summary in Base | All fields | Required | Daily equity series, reconciliation and Edge account P&L |
| Cash Report | Per-currency rows | Optional | FX contribution, currency levelling and cash-sweep baseline |
| Interest Accruals | Per-currency rows | Optional | FX contribution and measured currency-levelling rates |
| Currency Conversion Rate | All fields | Optional | FX contribution and dated non-base Edge horizons (not offered in all Portals; Forex Balances/P&L Details cannot substitute) |
| Interest Details (Tiers) | All fields | Optional | Broker credit/debit cash rates in `canary account`, cash sweep and policy check |
| Securities Borrowed/Lent | All fields | Optional | Managed stock loans in Positions and FX lending balances (if enrolled) |
| Securities Borrowed/Lent Activity | All fields | Optional | FX lending activity (if enrolled) |
| Securities Borrowed/Lent Fee Details | All fields | Optional | Stock-lending income in `canary lending fees` and Edge (if enrolled) |

## 2. Configure delivery and date format

Set `Delivery Configuration`:
- `Accounts`: the single account Canary reads (not consolidated)
- `Models`: unrestricted
- `Format`: `XML` (never CSV or Text)
- `Period`: `Last 365 Calendar Days`

Set `General Configuration`:
- `Date Format`: `yyyyMMdd`
- `Time Format`: `HHmmss`
- `Date/Time Separator`: `;` (semicolon)
- `Include Currency Rates?`: `Yes` (required for FX where no separate section exists)
- `Display Account Alias in Place of Account ID?`: `No`

Save the query, click its info (`i`) icon, and copy the numeric `Query ID`.

## 3. Enable the Flex Web Service (1-Year expiry)

Open `Flex Web Service Configuration`, enable `Flex Web Service Status`, and
change token expiry from IBKR's `6 Hours` default to `1 Year` so daily fetches
keep working past tomorrow. Allow Canary's host IP if IP restrictions are
enabled, save, copy the `Current Token` (generating a new token invalidates the
prior one), and click `Log Out` in Client Portal.

## 4. Activate in Canary

- From a Model Context Protocol (MCP) host (including Claude Desktop
  [`.mcpb` extension](hosts.md#without-a-terminal) installs): ask Claude to set
  up Canary broker reporting (`canary_reporting_setup`). Canary opens a one-time local
  browser page bound to `127.0.0.1` (auto-closing on completion or 30 idle
  minutes); no Claude Desktop restart is needed afterwards.
- From a terminal: run `canary setup reporting` (opens the `127.0.0.1` browser
  page on desktops, or prompts with echo off over SSH / `--terminal`; `--web`
  forces the browser flow).

Canary writes the token to a `0600` file, fetches a live validation report in
memory, and updates `config.toml` only when XML, account and schema checks
pass. If IBKR returns CSV, Trade Confirmation, the wrong date format or an
inactive service, Canary names the exact Portal setting to fix. Because IBKR omits empty
sections, quiet 35-day windows with clean core equity activate and note any
unexercised sections (`[Y/n]` in `--terminal`), whereas any returned row
missing a required column blocks activation. Never place trades solely to
populate a section. On activation, Canary restarts the daemon, fetches the
initial report immediately (instead of waiting for the `06:30 Europe/Berlin`
schedule), and paces the 365-day Edge backfill.

### Manual configuration fallback

Where no interactive terminal or local browser is available, write the `0600`
token file in Bash or Zsh without command-line or history exposure:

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

Add `[flex]` to `$CANARY_CONFIG` (default `${XDG_CONFIG_HOME:-$HOME/.config}/ibkr/config.toml`)
and run `canary restart`:

```toml
[flex]
enabled = true
query_id = "YOUR_QUERY_ID"
token_path = "~/.config/ibkr/flex-token"
```

## 5. Verify reporting status and manual-fill visibility

Check statement readiness and downstream views:

```sh
canary reporting status
canary recon show
canary edge
```

| Reporting state | Meaning | Next step |
| --- | --- | --- |
| `current` | Retained statements satisfy all core schema checks. | None. |
| `backfilling` | Initial fetch or paced 365-day backfill in progress. | Wait; retries run automatically. |
| `configured` | Setup valid, but an expected activity section had no rows. | If the account had that activity, add the section with `Select All`. |
| `action_required` | Credential error (`token_expired`, `token_invalid`, `query_invalid`, `service_inactive`, `ip_restricted`) or missing required column (`insufficient_evidence` in Edge if `Trades` at `Executions` detail is missing). | Fix the named setting in Client Portal or re-run `canary setup reporting` for a new Query ID or token (transient errors and IBKR Saturday maintenance retry automatically). |
| `unavailable` | Local `[flex]` config or token file unreadable. | Check `[flex]` keys ([config reference](../reference/config.md)) and file permissions. |

For `canary reporting costs` and `canary scorecard` to include orders entered
directly in TWS or other API clients, set TWS `Master API client ID` to
Canary's client ID ([status check](install.md#check-it-worked-canary-status)).

## FX contribution

When `Cash Report`, `Interest Accruals` and `Currency Conversion Rate` (plus
stock-lending sections if enrolled) are present, the daemon paces a 365-day
single-day statement backfill in the background (taking roughly an hour under
IBKR rate limits). Incomplete periods list known and missing dates without a
total. If you add FX sections to an existing query after daily reports were
already cached without them, trigger a retry from the CLI (`canary_reporting_fx`
is read-only):

```sh
canary reporting fx --backfill
```

Portal documentation:
[Create an Activity Flex Query](https://www.ibkrguides.com/clientportal/performanceandstatements/activityflex.htm).
Further diagnostics: [Troubleshooting](troubleshooting.md).
