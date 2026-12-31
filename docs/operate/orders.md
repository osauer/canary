# Gated orders and the trading build

Updated: 2026-12-30 10:55 CET

Standard `canary` builds compile out every path that transmits an order to the
market. Once `[trading].mode` is `paper` or `live`, standard builds can run
order previews while refusing every `place`, `modify`, `cancel`, `exercise` and
`submit` with `trading_disabled`. The only broker write in a standard build is
an untransmitted [staged order](#staged-orders) in Interactive Brokers (IBKR)
Trader Workstation (TWS). Transmitting orders requires downloading and
[verifying](../reference/releases.md#verifying-a-download) the separate
`canary-trading-vX.Y.Z-<os>-<arch>.tar.gz` binary (never selected by
`install.sh`, Homebrew, `@osauer/canary-mcp` or `canary update`).

Four invariants hold in every build:

- Previews never transmit: `canary order preview` runs an IBKR WhatIf margin and
  commission check and mints a single-use 10-minute signed preview token (never
  submit authority).
- Orders transmit only on your current-turn instruction for that exact trade,
  or under an authority you configured and armed on a paired device via Canary
  Desk (private; open-source installs confirm per order; pre-authorised
  protection/sweep buckets, live strategies or signed queued authorisations;
  [Protection](protection.md#pre-authorised-buckets)). Three automatic
  maintenance writes need no instruction: shrinking or cancelling Canary's own
  stop when held shares fall,
  [restoring that stop](protection.md#when-a-sale-fails-after-its-stop-was-changed)
  once on the same day if the associated Canary sale fails, and cancelling an
  unconfirmed buy whose attached stop IBKR refused.
- Shell-capable agents run the same gated CLI: Canary enforces limits rather
  than chat intent ([Agentic trading](../start/agentic-trading.md#what-it-takes-to-send-an-order)).
- The Model Context Protocol (MCP) server exposes no tool to mint submit
  tokens, place, modify, cancel or exercise orders; only `canary_staging_order`
  and `canary_staging` touch staging.

## Staged orders

Every build can review a draft and write it to TWS as an untransmitted regular-hours
DAY limit line (nothing reaches the market until you press Transmit in TWS, or
delete it there). Staging ships enabled; `canary staging on|off` and
`canary_staging` toggle it, except that running `canary staging off` in a
terminal locks out MCP re-enabling until you run `canary staging on` in a
terminal:

```sh
canary staging order buy SAP 10 --limit 180 --market de --review
canary staging order buy SAP 10 --limit 180 --market de
canary staging order buy AAPL 1 --limit 2.35 --expiry 2027-01-15 --strike 250 --right C --review
canary staging order buy AAPL 1 --limit 2.35 --expiry 2027-01-15 --strike 250 --right C --replaces ORDER_REF
canary staging roll AAPL 1 --from-expiry 2027-01-15 --from-strike 250 --to-expiry 2027-06-18 --to-strike 260 --right C --limit 4.50 --review
canary staging
canary staging clear
```

MCP assistants call `canary_staging_order` under the same rules:

- Permitted shapes: a stock or ETF, a single option contract (`--right C|P`,
  `--class` where multiple classes such as `SPX`/`SPXW` exist), or a two-leg
  debit roll of a held USD long option (`SMART`, 100-share multiplier) into a
  later expiry on the same underlying and right (`limit > 0` net debit per
  share). Option reviews print the resolved contract and total premium
  (`contracts * limit * multiplier`). Other multi-leg combinations,
  credit/zero-cost rolls, non-USD or non-100-multiplier option rolls, bonds,
  futures, stops, brackets, edits and cancels are refused.
- Short options, same-day buy-backs and rolls: selling an unheld option is
  refused unless `[order_limits] allow_option_sell_to_open = true` (closing a
  held option is allowed). Buying back the exact option contracts a staged sale
  filled earlier the same day via `--replaces ORDER_REF` (each filled contract
  replaceable once with no intervening position change; non-qualifying drafts
  refuse outright) bypasses the drawdown brake, `max_option_contracts` and the
  notional cap; check total premium in the review and TWS limit carefully. A
  held long-option debit roll counts its net debit as notional size: if within
  the order cap, it passes the drawdown brake while still enforcing
  `max_option_contracts` per leg, `[mandate]` caps and every other gate.
- TWS and API setting: refused on IB Gateway (no order-transmit UI) and OpenD.
  Requires TWS Global Configuration -> API -> Settings -> `Read-Only API`
  unticked (which permits any local program reaching the TWS socket to send API
  orders).
- Review, risk capital and caps: runs full `[order_limits]`, rulebook and IBKR
  WhatIf checks (stock adds to existing holdings run a second enlarged-position
  check and refuse if new warnings appear). Once `[capital]` and `[drawdown]`
  are configured ([Risk policy](../understand/risk-policy.md)), risk-adding
  staged buys refuse when the loss limit is reached or capital/statement
  evidence is stale/missing (warning if capital is unconfigured; closes,
  qualifying `--replaces` buy-backs and order-cap-fitting debit rolls
  unaffected). `[order_limits]` enforces `max_staged_waiting` (default `5`) and
  `max_staged_per_day` (default `20`) over rolling 24h windows
  ([Order limits](../understand/policy.md#order-limits)), and waiting option
  buys count toward `[mandate]` premium caps.
- Single underlying, single account, single review and freeze: while a draft
  waits on an underlying, Canary refuses both new staged drafts and new order
  previews on that underlying (stock or option) until transmitted, deleted and
  cleared via `canary staging clear`, or aged past 24h. Staging binds to
  `[gateway].account` or the first TWS account used (switching accounts
  requires terminal `canary staging on`). Transmitting a draft on a later day
  sends it without a fresh Canary review; delete unwanted lines in TWS (and
  check TWS before retrying if the socket dropped mid-write). `trading.freeze`
  blocks staging.

| State in `canary staging` | Meaning |
|---|---|
| `waiting` | Written to TWS and untransmitted (invisible to `canary orders`; manual deletes in TWS remain `waiting` for 24h unless cleared via `canary staging clear`). |
| `transmitted` | Transmitted in TWS and working at IBKR (also visible in `canary orders`; modify/cancel in TWS). |
| `filled` | Executed at IBKR. |
| `ended` | Rejected on transmit, cancelled/deactivated afterwards, or cleared locally. |

## What the trading build can send

In `canary-trading` ([CLI reference](../reference/cli.md#canary-order)):
- Single stock, ETF or option orders (`canary order preview`, then
  `place --preview-token TOKEN` or `modify ID --preview-token TOKEN`) and cancels
  of Canary-placed orders (`canary order cancel ID`).
- Government or investment-grade bill/bond buys and sales ([Bond orders](#bond-orders)).
- Protection closes/trims (`canary proposals submit`, `canary proposals reduce`),
  Micro E-mini S&P 500 index hedges, and paired-device-signed queued
  authorisations ([Protection and risk reduction](protection.md)).
- Cash-sweep bill orders and IDEALPRO currency-levelling repayments
  ([Cash management](cash.md)).
- Risk-reducing exercises of held options ([Exercise reconciliation](#exercise-reconciliation)).
- Option-strategy combination orders (`canary strategies`: close, reduce, add
  whole units, or open a debit vertical).

`--outside-rth` permits US stock limit orders only between `04:00` and `20:00`
New York on session days (`17:00` on early closes), refusing night-session,
weekend, holiday and trailing-stop requests at both preview and place time.

Single-leg orders, queued orders and full-position trailing stops are refused
whenever they would uncover a held short option (counting resting sell orders
and ignoring unfilled cover buys; close spreads/covered calls as a combination
or buy back the short leg first). Proposed stock stops size solely on shares
not covering short calls (blocking when all shares cover short calls; active
regulatory/news halts and LULD pauses block proposals).

## Required authority

Every broker write requires:
- Pinned `[gateway].account`, `[gateway].client_id` and `[trading].mode`
  (`paper` or `live`) matching the IBKR handshake (plus pinned endpoint if set).
- Valid `[order_limits]` in `~/.config/ibkr/policies/risk-policy.toml`
  ([Order limits](../understand/policy.md#order-limits); missing core keys
  refuse all previews with `order_risk_limit`; retired `config.toml` `[trading]`
  limit keys are ignored).
- Current preview token or proposal revision, healthy order journal, and
  `trading.freeze=false`. Set `canary settings set trading.freeze=true` from an
  interactive terminal (rejected from agents and paired devices) to halt all
  new orders and modifications immediately; cancels remain permitted if other
  gates pass.

Merge `[gateway]` and `[trading]` from
[`examples/config.toml.trading`](https://github.com/osauer/canary/blob/main/examples/config.toml.trading)
into `~/.config/ibkr/config.toml` and verify on paper first:

```sh
canary restart
canary trading status
canary policy check
```

`canary trading status` reports pins, freeze, active order cap, blockers
(`order_writes_unavailable` in standard builds), and learned IBKR product
permissions (futures probed daily via a non-marketable Micro E-mini S&P 500
WhatIf; stocks, options and bonds learned from your opening previews, holding
opens/adds with `broker_permission_not_enabled` after an IBKR refusal while
allowing closes). Put purchases count as protective only against held shares
net of working/held puts and working share sales/stops (defaulting to ordinary
additions when evidence is incomplete).

## Bond orders

Preview and place regular-hours DAY limit bond/bill orders priced between live
bid and ask (`FACE` in nominal currency units; user limit prices, outside-RTH
and in-place modifications are unsupported):

```text
canary order preview buy|sell ISIN|CUSIP FACE --type BOND|BILL --currency CCY
```

Buys require external issuer verification (US Treasuries via `TreasuryDirect`;
ECB-eligible bonds via `European Central Bank`; UK gilts/bills and Canadian
government bonds/bills via `OpenFIGI` matching IBKR coupon and maturity) and
refuse inflation-linked/floating-rate/ABS issues, non-ECB USD corporates,
maturities `< 7` days or `> max_bond_maturity_years`, and prices `>= 100 + remaining coupons`
(zero/negative yield). Notional cap valuation adds up to 1 year of accrued
coupon to `face * price / 100`. Sales are bounded to held face net of working
sells. `canary positions` and `canary stress` display bond yield, duration and
DV01 informationally.

## Order origins and manual TWS order control

`canary orders open --json`, `canary orders history` and `canary order status ID`
tag Canary orders with `origin`: `human-tty`, `human-paired-device`, `agent`,
`daemon-preauthorised`, `daemon-owner-queued`, `desk-automatic` or
`daemon-protective-guard`. Manual TWS orders appear under `untracked`
(conclusive when `untracked_status: "current"`); IBKR-deactivated orders show
`deactivated` (blocking competing orders without counting as protection; manage
in TWS).

To cancel any manual TWS order with a permanent ID or modify a manual stock/ETF
DAY limit order (positive limit price; whole quantity `<=` current and `>`
filled; raising remaining notional, such as by raising the limit price, re-runs
`[order_limits]`, drawdown brake and mandate gates; modifies respect
`trading.freeze`, cancels bypass it), enable TWS order control from an
interactive terminal (live accounts remain locked until proven once on paper;
dialling transient TWS client ID `0` binds every open manual order TWS lists as
an API order for that TWS session):

```sh
canary settings set trading.tws_order_control.enabled=true
canary orders open
canary order tws-cancel PERM_ID
canary order tws-modify PERM_ID --quantity 60 --limit 149.50
```

Outcomes: `confirmed`, `pending` (check `canary orders open`), `refused`
(`tws_client0_busy` if another client holds ID `0`), or `uncertain` (inspect
`canary orders open`; never auto-retried).

## Exercise reconciliation

Canary exercises only held options where exercise reduces or closes risk, and
locks both the option and underlying shares across restarts until reconciled
from an interactive terminal (rejected from agents and MCP). Inspect pending
exercises and imported Flex exercise records:

```sh
canary opportunities exercises --json
canary opportunities reconcile-exercise REQUEST_REF REVISION --evidence EVIDENCE_ID --confirm-complete --json
canary opportunities reconcile-exercise REQUEST_REF REVISION --confirm-refused --json
```

`--confirm-complete` requires an unused post-request Flex exercise record
matching account, option, underlying, whole quantity and current holdings, and
sends no broker frame. Because refused exercises generate no Flex row (and TWS
can batch accepted exercises until evening), verify in TWS that nothing is
pending before running `--confirm-refused` (accepted only if option and share
holdings match pre-request quantities).

## Connection failover

Without a pinned `[gateway].port`, Canary re-discovers IB Gateway or TWS after
30 seconds offline (re-verifying every account/mode pin; re-preview after any
switch). Because IBKR permits one session per login, quit whichever local
gateway app you are not using.
