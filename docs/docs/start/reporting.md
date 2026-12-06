# Set up broker reporting

Updated: 2026-12-06 09:53 CET

After this page Canary can fetch your account statements from Interactive
Brokers. Reconciliation, statement-based performance, Canary Edge and FX
contribution all read them. A working Gateway connection does not provide
them: you create one **Activity Flex Query** in the IBKR Client Portal and give
Canary its Query ID and a token.

The token only retrieves statements. It grants no order or account-management
authority. Keep it private: never paste it into a shell command, a support
message, a screenshot or Canary's TOML file.

## 1. Create the query

1. In Client Portal open **Performance & Reports → Flex Queries** (or **Menu →
   Reporting → Flex Queries**). If an account selector opens, pick only the
   account Canary uses.
2. Under **Activity Flex Query** click **+**. A Trade Confirmation Flex Query
   does not contain the sections Canary needs.
3. Name it, for example `Canary Reporting`.
4. Add each section below. In its field picker choose **Select All**, then
   save the section. Canary ignores fields it does not use.

| Section in Client Portal | Detail |
| --- | --- |
| Trades | Executions |
| Financial Instrument Information | All fields |
| Open Positions | Summary |
| Options, Exercises, Assignments and Expirations | All fields |
| Corporate Actions | All fields |
| Transfers (ACATS, Internal) | All fields |
| Cash Transactions | All fields |
| Net Asset Value (NAV) Summary in Base | All fields |

Leave **Filters** empty. A symbol filter hides account activity that Canary
must reconcile.

If the Portal offers **Currency Conversion Rate**, add it with all fields. It
supplies dated exchange rates for holdings outside the base currency; without
it Canary leaves an affected Edge result unscored. **Forex Balances** and
**Forex P/L Details** are different reports and do not replace it.

The exact fields Canary reads are listed in the generated
[reporting Flex query reference](../reference/edge-flex.md).

### Optional stock lending

If the account lends shares, add **Securities Borrowed/Lent** and
**Securities Borrowed/Lent Fee Details** with all fields. Canary then shows
the loans and the net fees you earned; see
[lending in Edge](../understand/edge.md#stock-lending-income). Without these
sections lending income reads as unavailable, never as zero, and nothing else
is blocked. Enrolment stays a setting at IBKR, and whether the sections are
offered depends on your account.

### Optional cash interest rates

Add **Interest Details (Tiers)** with all fields to see the broker's own credit
and debit rate on each currency's cash. Canary never assumes these rates.
Without the section, or when the latest rate is more than two business days
old, the rate reads as unavailable in:

- the **Cash interest** block of `canary account`;
- the benefit estimate on each invest row of the cash sweep;
- the sweep-economics rule of `canary policy check`, which is skipped for that
  currency.

## 2. Configure delivery

Under **Delivery Configuration**:

- **Accounts:** the one account Canary uses, not a consolidated report.
- **Models:** unrestricted.
- **Format:** XML.
- **Period:** Last 365 Calendar Days.

Under **General Configuration** choose date format `yyyyMMdd`, 24-hour time and
`;` as the date/time separator. Keep the real Account ID in the XML, not an
alias.

Click **Continue**, then **Create**. On the Flex Queries page, click the
query's information icon and note its **Query ID**.

## 3. Enable the Flex Web Service

On the Flex Queries page open **Flex Web Service Configuration**, enable
**Flex Web Service Status**, save, and generate a token. Choose a long expiry:
Canary stops receiving statements when the token expires. If you set an IP
restriction, it must allow the machine that runs Canary.

Generating a new token invalidates the old one at once. Rotate it only when
you are ready to give Canary the new value immediately.

## 4. Activate it in Canary

```sh
canary setup reporting
```

The wizard asks for the Query ID and reads the token with echo off: paste it
and press Return; nothing appears while you paste. Canary stores the token in
a private file, fetches a report with the new values, and switches to them
only if that report passes. A query that already works stays active until
then. On success the daemon restarts; `--no-restart` leaves that to you.

A period with no trades, transfers or corporate actions cannot show whether
you selected every field in those sections. An empty section is accepted as
no activity, and its fields are checked when the first row arrives. For a
section the report did not return at all, the wizard names the Portal section
to fix and asks before continuing; `--accept-unproved` skips that question. A
returned row that lacks a required field always stops activation. Do not
place a trade just to fill a section.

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
| `current` | Fresh statements satisfy every requirement the report can show. | Nothing. |
| `backfilling` | Canary is waiting for its first usable report or building the year of history. | Wait; it retries by itself. The first Edge review takes several minutes. |
| `configured` | Setup is sound, but a required section was not returned. | If the account had that activity, add the section with Select All and save. |
| `action_required` | A credential problem, a returned row missing a named field, or a broker response that needs attention. | Follow the named reason. |
| `unavailable` | Canary cannot read its local reporting settings. | Check the `[flex]` block and the token file. |

The reasons `token_expired`, `token_invalid`, `query_invalid`,
`service_inactive` and `ip_restricted` need a correction in the Portal or in
Canary. Other reasons are temporary and retried, including IBKR's Saturday
Flex maintenance.

To repair a query, edit it in the Portal and keep its Query ID. Canary checks
the next report and rebuilds its history by itself. Run
`canary setup reporting` again only for a new Query ID or token.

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

`canary reporting fx` shows how much of the portfolio's change came from
exchange rates, in the account's base currency, for the day, week, month and
year to date. It is computed from statements up to the last completed
reporting day. It is not live intraday P&L and not realised currency tax-lot
P&L. FX contribution plus other P&L equals the change in portfolio value after
external flows; the combined effect of a price change and a rate change is
counted as FX.

It needs three more sections in the same query, with all fields: **Cash
Report**, **Interest Accruals** and **Currency Conversion Rate**. If the
account lends securities, also add **Securities Borrowed/Lent** and
**Securities Borrowed/Lent Activity**. After saving the query, start the daily
history:

```sh
canary reporting fx --backfill
```

A period with a gap shows the known days and the missing dates and gives no
total. Missing evidence is named and never shown as zero. An account with no
foreign-currency exposure in the period gets a note and no chart. An agent
can read the same result through the `canary_reporting_fx` tool but cannot
start the backfill.

IBKR documents the Portal steps in
[Create an Activity Flex Query](https://www.ibkrguides.com/clientportal/performanceandstatements/activityflex.htm).
The `[flex]` keys are in the [configuration reference](../reference/config.md).
If reporting still does not advance, see [Troubleshooting](troubleshooting.md).
