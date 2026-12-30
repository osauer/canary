# Trading policy

Updated: 2026-12-30 10:55 CET

Who decides each limit, which limits can refuse an order, and what never
becomes permission to send one.

You decide how much capital may be at risk. Canary records those decisions in
policy files, evaluates them against current evidence and enforces the limits
that are enforceable. Every order remains your decision: you confirm each
one, or you set up the authority it leaves under, a bucket you list as
pre-authorised and arm or an order you sign in advance
([Protection](../operate/protection.md), [Cash management](../operate/cash.md)).
Canary sends three things with neither. It shrinks or cancels a stop it placed
itself, when the position falls below the stop or another Canary sale needs
those shares. It puts such a stop back when that sale fails, for no more than is
still held and uncovered. It cancels a buy when IBKR refused the stop attached
to it and never confirmed the buy.

> A policy result, proposal or preview is never permission to submit an order.

Missing or unusable evidence is reported as unknown, never as a pass. Local
records explain what Canary saw and decided; only the broker's confirmations
and statements establish what executed.

Canary is built for one trader and one account. It has no named principals,
role permissions or second-person approval.

## Where controls live and who changes them

[![Who controls policy, settings, analytical models, and the broker safety path](../../site/diagrams/policy-authority.svg)](../../site/diagrams/policy-authority.svg)

| Control | Where it lives | What it does | How it changes |
|---|---|---|---|
| Personal risk policy | `~/.config/ibkr/policies/risk-policy.toml` | Capital and reconciliation evidence, the drawdown brake, order limits, mandate and allocation gates. These can refuse orders. | Write your numbers and raise `policy_version`; `canary policy override` for a bounded exception ([Writing a risk policy](risk-policy.md)) |
| Rulebook policy | `rulebook-policy.toml` | Every limit and mode behind `canary rules`. Advisory, with two exceptions ([The rulebook](rulebook.md#limits-that-refuse-or-hold-orders)). | `canary rules policy set KEY=VALUE`, or edit and raise `policy_version` |
| Protection and opportunity policies | `protection-policy.toml`, `opportunity-policy.toml` | Shape defensive proposals, option-exercise opportunities and the options `canary add` offers. | Edit and raise `policy_version` |
| Runtime settings | The daemon's store | Product features. No setting carries an order limit. | `canary settings set`; the freeze only from an interactive terminal |
| Analytical models | The installed binary | Calculate the Rulebook, Regime and Stress results. | A release |
| Broker safety controls | Code | Account and route pins, freeze, preview token, the broker's WhatIf, journal health and origin gating. They can block a broker write and no policy or setting weakens them. | A release |

The MCP server cannot send, change or cancel an order. It can stage one in
TWS for you to transmit ([Staged orders](../operate/orders.md#staged-orders)).
An agent may use the gated CLI only after your explicit instruction for that
one transaction.

## How policy versions behave

Within one running daemon:

1. A valid first file, or a valid file with a higher `policy_version`, is
   accepted.
2. Different content at the same or a lower version reports drift, and the
   last accepted version stays in force.
3. Bad syntax, an unknown key or a failed validation reports an error, and
   the last accepted version stays in force.
4. Removing the risk policy file reports `absent`. Deleting a file does not
   retire a policy.
5. A protection or opportunity file that failed at startup is accepted at any
   version once it reads again.

What a drifted or unreadable file does:

- It never blocks an exit, a trim or a read. Reduce-only proposals continue
  under the policy in force and can be submitted by hand.
- Pre-authorised submission pauses (`automation_paused`) until the protection
  file reads again.
- Option-exercise preview and submit stay blocked until the opportunity file
  is fixed, because an exercise is not an exit.

**A restart forgets the accepted version.** Accepted versions are held in
memory. A valid file edited at the same version while the daemon was stopped
is accepted at the next start. Raise the version for every material edit and
keep your own copy of each file you applied. Recorded events keep a policy's
id, version and content fingerprint, not its text.

The opportunity policy's `[add]` option-picker bands are the one exception to
the version rule: a valid edit applies on reload. They choose suggestions
and grant nothing.

## Policy files Canary writes for you

The installer runs `canary policy ensure`, and the daemon runs the same step
at every start.

- **A missing file is written** from Canary's defaults under
  `~/.config/ibkr/policies/`, readable by you only. It opens with
  `# Canary defaults, not yet reviewed.` and reads `default, unreviewed`
  until you delete that line. `canary policy default NAME` prints the same
  file.
- **Your numbers stay yours.** A new file carries no value for the capital
  numbers, the premium budget's caps, the `pre_authorised` list or automatic
  release of the drawdown brake. Each is a commented placeholder, and its
  feature stays off and says it needs your number. The cash sweep stays off
  until you write its table.
- **An existing file is migrated in place.** When a release adds keys, the
  daemon backs the file up (`<file>.bak-<release>-<time>`), writes each
  missing key at Canary's default with a comment, and comments out retired
  keys. It changes no value you wrote. It raises `policy_version` only when
  it writes missing order limits, cash sizing keys or mandate tables, so the
  new keys are adopted. It removes its own backups older than thirty days
  beyond the newest five per file.
- **A broken file is left alone.** The last good settings stay in force and
  the failure is reported.

```sh
canary policy ensure --dry-run
canary policy show
canary policy show --explain
canary policy show SECTION
canary policy show --json
```

`ensure --dry-run` shows what the next start will change. `show` lists each
file with its status and what waits for your number. `--explain` prints every
key in force with its unit, meaning and source. `SECTION` is `constitution` (the risk
policy's name in commands), `rulebook`, `protection`, `opportunity`, `trading` or `runtime`, or a table
such as `order_limits`.

| Source | Meaning |
|---|---|
| `file` | The file sets it. |
| `default` | Canary's default applies. |
| `machine` | Canary maintains or derives it. |
| `needs your number` | The feature holds until you write it. |
| `not written` | A cash sweep sizing number the file lacks. It is never filled from a default. |
| `unapproved` | A risk policy choice you have not made. |
| `retired` | A key an old file still carries. It has no effect. |
| `in force` | The order cap computed from `[order_limits]` and the book. |
| `config`, `runtime`, `build` | Where a runtime setting comes from. |

`--json` carries the same rows under `effective`.

## Configure the available controls

### Personal risk policy

[Writing a risk policy](risk-policy.md) covers every key. Its capital
numbers, drawdown levels and reconciliation tolerances have no defaults.
Mutating commands under `canary policy` are refused from an agent session;
the daemon accepts them from a human origin only, a terminal or a paired
device.

### Order limits

The per-order limits live in the risk policy as `[order_limits]`. The order
gate reads them from the file only. The older `config.toml` `[trading]` keys
and the `trading.limits.*` settings are retired and never read for a
decision.

| Key | Meaning | Value Canary writes |
|---|---|---|
| `max_order_floor_base` | Smallest notional cap in force, base currency | `[trading].max_notional`, else 10,000 |
| `max_order_pct_nlv` | Share of NLV that sets the cap between floor and ceiling | 10.0 |
| `max_order_ceiling_base` | Largest notional cap in force, base currency | 100,000 |
| `max_option_contracts` | Contracts in one option order, or each leg of a strategy order | `[trading].max_option_contracts`, else 10 |
| `allow_stock_short` | A stock or ETF order may open or flip a short | `[trading].allow_stock_short`, else false |
| `allow_option_sell_to_open` | An option order may sell to open | `[trading].allow_option_sell_to_open`, else false |
| `max_bond_maturity_years` | Longest maturity of a bond or bill buy, whole years from today | 30 |
| `reduce_allowance_pct` | How far a stock percent-reduction limit may sit beyond the bid or ask | 1.0 |
| `reduce_option_allowance_pct` | The same for options, at least one tick | 5.0 |
| `max_staged_waiting` | Most [staged orders](../operate/orders.md#staged-orders) waiting untransmitted in TWS, counted over 24 hours | 5 |
| `max_staged_per_day` | Most orders Canary stages in TWS within 24 hours | 20 |

```text
cap in force = min(max_order_ceiling_base, max(max_order_floor_base, max_order_pct_nlv / 100 × NLV))
```

| NLV | Cap in force with the values above | Bound by |
|---|---|---|
| 240,000 EUR | 24,000 EUR | 10% of NLV |
| 80,000 EUR | 10,000 EUR | the floor |
| 2,500,000 EUR | 100,000 EUR | the ceiling |
| cannot be read | 10,000 EUR | the floor, flagged |

How the cap is applied:

- **A missing common limit refuses every order preview** with
  `order_risk_limit` naming the key, until the next daemon start writes it.
  The bond maturity limit, the two reduce allowances and the two staging
  caps hold only their own paths: a missing staging cap refuses staging and
  nothing else.
- NLV is the last account read, at most 15 minutes old. A refusal names the
  cap and how it was bound.
- To use a fixed cap, set the ceiling equal to the floor.
- A one-shot override lifts the floor to the ceiling until it expires:
  `canary policy override --control order_limits.max_order_floor_base --reason "..." --hours 4`.
  The other order limits take no override.
- The bond limit has no exemption. A maturity Canary cannot read is refused.
  Selling a bond you hold is never limited by it.

**Four kinds of order pass the notional cap.**

- A protective stock stop that sells at most the long position, with no
  competing working sell.
- A same-currency sweep bill within the sweep's own cap, only when the
  protection policy writes `bills_exempt_from_trading_max_notional = true`.
- The index hedge future, when the order passes the hedge's own rule
  ([Index hedge](../operate/protection.md#index-hedge)). Any other futures
  order is refused.
- An order that reduces delta. It also passes the option contract cap, so a
  tight cap never blocks an exit that takes risk off.

Buying back the option contracts a staged sale sold the same day passes both
the option contract cap and the order cap. It is bounded by what that sale
filled ([Staged orders](../operate/orders.md#staged-orders)). Rolling a held
option into a later expiry passes neither: its size is the net price paid.

An order reduces delta when it only closes or shrinks a position you hold and
lowers the absolute net delta of both its underlying and your book. The book
is measured without its index-put protection, unless the order sells that
protection. **Some exits keep the cap:**

- Closing a long put, or buying back a short call, that hedges long stock
  raises the stock's delta.
- Any order keeps the cap while a line in your book has an old quote or no
  delta, spot or FX rate. An unknown delta never exempts.
- An exit that would leave a short option uncovered, such as selling the
  stock under a covered call or the long leg of a spread on its own.
- An exit that, with every other working order on the same contract, would
  sell more than you hold. Canary reads the broker's full open-order list,
  hand orders in TWS included; when the list cannot be read the cap applies.

The refusal says which of these applied.

**Shorting.** `allow_stock_short` and `allow_option_sell_to_open` judge only
an order that opens or flips a short. A sale of at most the position the
broker confirms you hold is a close, whatever else is working on the
contract. An old or incomplete position read refuses the order until the next
refresh.

### Protection and opportunity policies

Review each file, delete its `not yet reviewed` line and raise
`policy_version` with every edit. `canary policy default protection` and
`canary policy default opportunity` print Canary's current defaults for
comparison. Every key is in the
[configuration reference](../reference/config.md).

### Runtime settings

```sh
canary settings show
canary settings set <key>=<value>
canary settings set <key>=null
```

`null` removes an override. Each setting reports its source and whether it is
writable. No setting bypasses a broker safety control.

## Check a policy for plausibility

Loading a file validates each key alone. `canary policy check` reads the
values against each other, across `config.toml` and the four policy files,
and against the live book. It is read-only.

```text
canary policy check [--offline] [--config PATH] [--json]
```

Without a daemon, or with `--offline`, it runs the file-only rules and lists
the book rules it skipped. Each finding names the keys with their file and
value, what is wrong and a suggested value. The command exits 1 only on an
error. The same report is the `plausibility` field of the `policy.snapshot`
RPC and the MCP tool `canary_policy_check`.

| Severity | Meaning |
|---|---|
| error | An order path that can never work, or two limits that contradict each other. |
| warn | Implausible against the book or the economics. |
| info | A value nobody has reviewed, or a date about to end. |

| Rule | Severity | Needs the book | What it reports |
|---|---|---|---|
| `file_refused` | error | no | The loader refuses a policy file, so the previous policy or the defaults stay in force. |
| `order_limits_missing` | error | no | The risk policy does not write every `[order_limits]` key, or is missing, so every order preview is refused. |
| `cap_above_trading_max` | error | no | The cash sweep's cap lets a bill order exceed the order cap in force, which the gate refuses, unless `bills_exempt_from_trading_max_notional = true`. |
| `sweep_minimum_above_cap` | error | no | A sweep currency's smallest buy is above the sweep's cap, or above the order cap without the bill exemption. |
| `watch_act_inverted` | error | no | A watch level beyond its act level, a hedge band minimum above its maximum, or the drawdown warn level above block. |
| `regime_loosens_under_stress` | error | no | A budget higher, or a hedge band lower, in a worse regime set than in a calmer one. |
| `order_entry_off_for_active_bucket` | error | no | A bucket is active or pre-authorised while `[trading].mode` disables order entry. |
| `settlement_route_expired` | error | no | A sweep currency's `settlement_valid_through` has passed, so its bill orders hold. |
| `base_currency_mismatch` | error | yes | The risk policy's `base_currency` differs from the account's. |
| `mandate_keys_inconsistent` | error | no | `vol_target_pct` above `max_loss_pct`, a sleeve share above the target, or `started_at` after today. |
| `lot_above_trading_max` | error | yes | One contract of a held option line is worth more than the order cap in force and closing it would not pass as a delta-reducing exit, so no exit for it can pass. |
| `cap_without_fx_headroom` | warn | no | A cap sized in another currency sits within 2% of the order cap in force, so an FX move refuses an order sized at the cap. |
| `sweep_nothing_to_buy` | warn | no | The sweep is enabled while a currency it would invest has no bill to buy. |
| `order_cap_vs_nlv` | warn | yes | A per-order cap is under 2% or over 50% of NLV. |
| `order_cap_splits_reduction` | warn | yes | A cap splits a planned trim, or an option-line exit it still binds, into more than 5 orders. |
| `cash_reserve_vs_nlv` | warn | yes | The cash the sweep keeps back is under 2% or over 50% of NLV. |
| `protected_floor_vs_equity` | warn | yes | The protected floor is at or above equity, or leaves less than the declared risk capital above it. |
| `declared_risk_vs_nlv` | warn | yes | Declared risk capital is above NLV or under 2% of it. |
| `mandate_realised_drawdown` | warn | yes | The risk base is half or more of `max_loss_pct` below its high-water mark, or the daemon cannot measure the mandate's capital state. Needs a daemon. |
| `mandate_realised_volatility` | warn | yes | Realised volatility of the risk base over 20 or 60 daily samples is above 1.25 times `vol_target_pct`. Needs a daemon. |
| `sweep_buys_while_borrowed` | warn | yes | `no_buy_while_borrowed = false` while a currency's cash is negative, so the sweep may buy bills while the account pays margin interest. |
| `leveling_debit_inside_band` | warn | yes | A currency is borrowed but within currency leveling's `trigger_base`, so the loan stays. |
| `sweep_minimum_uneconomic` | warn | yes | The smallest bill buy earns less over the broker's cash rate than its commission. Skipped without the broker's rate. |
| `retired_trading_gate` | warn | no | `config.toml` `[trading]` still carries a retired order gate whose value differs from the `[order_limits]` key that decides. |
| `retired_cash_interest_key` | warn | no | A sweep table still writes `cash_interest_rate_upper` or `cash_interest_valid_through`, which nothing reads. |
| `version_not_bumped` | warn | daemon | A file changed without a higher `policy_version`, so the daemon keeps the old policy. |
| `dated_assumption_expired` | warn | no | A directional intent's `expires_at` has passed. |
| `dated_assumption_expiring` | info | no | One of those dates ends within 14 days. |
| `file_unreviewed` | info | no | A file still carries the "not yet reviewed" header. |
| `index_hedge_unplaceable` | info | no | The risk policy writes `[mandate]` but no `[mandate.index_hedge]` `max_contracts`, so the index hedge is priced and never placed. |
| `compiled_default_in_force` | info | no | A sweep sizing number is not written, so the sweep holds at `needs_your_number`. |
| `sweep_cap_exempt` | info | no | `bills_exempt_from_trading_max_notional` is declared, and whether the sweep's cap uses it. |
| `reduction_cap_above_order_cap` | info | no | A `risk_reduction` or `budget_reduction` cap is above the order cap in force, so its rows pass only as delta-reducing exits. |

The bounds in these rules (2% and 50% of NLV, 5 orders, 2% FX headroom, 14
days) are the check's judgement. Nothing enforces them. The economics rule
assumes bill yields and commissions, because no policy key carries them, and
the report lists each assumption. The cash rate is never assumed: it is the
broker's own, from the Flex statement.

## Change a policy safely

1. Run `canary policy show` and keep the current file, version and
   fingerprint.
2. Change only values you have decided.
3. Raise `policy_version`. Never reuse a version for different content.
4. Wait for the reload, then confirm the active version, fingerprint and
   values, and that no drift or error is reported.
5. Exercise the read or preview path the change affects.

## Identity, revisions and permission

`policy_version` orders your revisions. Comments, a version-only bump and
retired keys do not change a policy's effective settings, so a notice window,
a veto or a prepared action stays bound to the same decision across such an
edit and across a restart. A prepared action whose policy continuity cannot
be shown needs a fresh preview.
