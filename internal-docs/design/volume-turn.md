# Intraday volume-turn observation

`canary setups` reads three things for one owner-selected US stock: a volume
spike that price confirmed, the listed standard calls on it, and how a displayed
quote moved after an actual fill. Read this before changing `internal/setups` or
the daemon's setup handlers.

State, checked against the code 2026-12-06 10:07 CET: built (`evaluate`,
`options`, `coverage`, `markouts`). It is read-only: no setting, risk policy,
notification or order changes, and there is no MCP tool. Desk owns the playbook,
the delivery record and the owner's settings.

## The volume turn

```sh
canary setups evaluate --spec PATH|- --symbol SYNTH --con-id 17 [--at RFC3339] --json
```

```json
{"version":1,"template":"volume_turn_v1","revision":"owner-v1","spike_multiple":3,"response_bars":2,"baseline_sessions":20}
```

- The rule compares completed five-minute regular-session volume with the mean
  of the same slot in 20 earlier sessions of the same length. `revision` is
  mandatory. The parameters are unvalidated observation defaults, not a tested
  signal.
- A spike confirms when its bar, or a following bar in the response window,
  closes at least as high as the completed close before it. A later decline
  invalidates the event for good.
- Missing bars, an incomplete baseline or stale data give `unavailable`. No slot
  is zero-filled, and an opening price never stands in for a prior close.
- An early-close session has no reading: 20 comparable sessions never fall
  inside the 120-day scan.
- Outside the session a live read answers with the last closed session
  (`evidence_kind: last_session`) and no setup is live (owner, 2026-10-29 21:41
  CET).
- `--at` reconstructs a past clock from history acquired now. It never certifies
  what was available then and must never enter the current delivery path.
- `setup_match` is independent of policy; `policy_checked` is always false.
- The volume is IBKR trade volume; the ratio makes no claim about buying
  pressure.
- Baselines live in memory and a restart discards them. A correction arriving
  after a session's read is not discovered while that session stays in the
  window.

## Historical-request budget

IBKR allows 60 historical requests per 10 minutes, shared across the daemon
(`pkg/ibkr/ratelimiter.go`). The current session is read at most once per
contract per completed bar; a baseline costs one request per contract each
morning and four or five cold; a failed baseline read is remembered for 15
minutes. Twenty watched names polled once per bar use 40 of the 60.

`canary setups coverage --json` shows evaluations, requests and slots covered
per contract and session. It is operational evidence, not a signal.

## Standard-call discovery

`canary setups options --symbol SYNTH --con-id 17 [--expiry YYYYMMDD] [--strike N] --json`

- These are owner-selected reads, not recommendations or order previews.
- Only the SMART standard class with multiplier 100 is accepted. There is no
  guessed strike grid; an ambiguous identity fails visibly.
- The strike list carries no prices (owner, 2026-10-03): pricing it would hold
  up to 21 option lines for prices the order preview reads again.
- The exact selected call returns one dated quote (owner, 2026-10-04). Anything
  not two-sided, positive and at most 60 seconds old is `{"status":"missing"}`;
  no zero is ever emitted as a price.

## Entry markouts

`canary setups markouts --json [--order-ref REF] [--since YYYY-MM-DD] [--symbol SYMBOL]`

Owner decision 2026-10-04. Every result is `kind: entry_diagnostic`: a displayed
quote marked against an actual fill. It is not a fill, a paper portfolio,
realised profit or accounting.

- Each execution of an order Canary placed through its own preview path
  schedules two targets: 30 regular-session minutes after the fill (`t30`) and
  the next regular close (`next_close`). Manual TWS orders are not scheduled.
- A target is `captured` only on a live, two-sided, uncrossed quote at most 60
  seconds old at the target, with displayed size at least the fill quantity. A
  buy is marked at the bid, a sale at the ask.
- Otherwise it is `missing` with the first failing reason: never a zero, an
  estimate or a midpoint, and never backdated from a later quote.
- Commission is excluded. Stock and option captures are never aggregated.
