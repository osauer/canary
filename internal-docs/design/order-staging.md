# Order staging

Canary writes one reviewed order to TWS with the transmit flag off. It waits
there as an untransmitted line until a person presses Transmit or deletes it.
For anyone touching `order.stage`, `staging.status`, `staging.set`, the
stage-only sender or the two MCP staging tools. Owner instructions
2026-12-15: 08:24 CET (stage in TWS, a person transmits there), 09:39 CET (in
the standard build, switched on, with an on/off switch in the CLI and MCP),
09:43 CET (caps of 5 waiting and 20 a day, in the policy file), 11:48 CET
(the account tie is set once, at first use). The domain review of the same
day added: only a person at a terminal moves the tie, a review ties nothing,
one order per instrument waits, and `staging.clear`.

Code: `pkg/ibkr/stage_order.go`, `internal/daemon/order_staging.go`,
`internal/daemon/order_staging_store.go`, `internal/cli/staging.go`,
`internal/mcp/staging.go`.

## Contract

- **Nothing transmits.** `StageOrderForSessionGuarded` builds its frame with
  an encoder that never sets `transmit` or `whatIf` (Order.proto fields 66
  and 65), and `requireHeldPlaceOrderFrame` refuses a frame that carries
  either before it is written. It always takes a fresh order ID.
- **One shape.** A stock or ETF (`STK`), `LMT` with an explicit price, `DAY`,
  regular hours, standing alone: no trail, attached stop, entry link,
  strategy group, bond, FX, adaptive priority or OCA group. The rule is
  checked on the request and again on the reviewed draft the token signs.
- **Its own token scope.** A review asked with `stage` mints a token of
  scope `stage`. No placing path accepts it and a placing token cannot
  stage. One review stages once; a replay is refused.
- **The preview's checks.** The review is `order.preview`: account and
  client pins, `[order_limits]`, the mandate, the broker's WhatIf. Staging
  then passes the same authorisation, risk binding and wire guard as a
  placed order, without the blocker that asks for a placing build. The freeze
  refuses it. A buy whose Add review carries warnings is refused, because a
  staged order has nobody to acknowledge them.
- **TWS only.** IB Gateway has no order window to transmit from; staging
  through it and through OpenD is refused (Gateway is recognised by its
  ports 4001 and 4002 only). TWS must have `Read-Only API` off, or it
  accepts no order frame; while the session's settings read reports it on,
  review and staging refuse and name the setting.
- **One order per instrument waits.** A waiting order is in neither the
  broker's reports nor an open journal row, so position effect, the cover
  rule and the WhatIf judge each order alone. A second order for a symbol
  and currency is refused at review and at staging while one waits.
- **No later order takes a staged ID.** Whether TWS counts an untransmitted
  order in `nextValidId` is unproven, so the daemon raises the connector's
  order-ID floor above every staged order it still follows (three days) when
  it builds a connector.
- **A staged ID is not a placed ID.** The sender does not record the order
  ID in `placedOrderIDs`: the change paths trust placed IDs without the
  broker's report, and a second `placeOrder` on a staged ID is what would
  transmit the held line.
- **Every build serves it.** `order.stage` is not behind the `trading` build
  tag. In a standard build it is the only write to the broker.

## Caps

`risk-policy.toml` `[order_limits]` holds `max_staged_waiting` and
`max_staged_per_day`, read from the file only
([risk-policy.md](risk-policy.md)). Both count orders staged in the last 24
hours; the first counts those still `waiting`. The daemon writes 5 and 20 at
start where the keys are missing, with the decision time, through the
existing policy migration. A missing key refuses staging and nothing else.
Allowed ranges are 1 to 100 and 1 to 1000.

TWS reports nothing about an untransmitted order, so one the person deleted
in TWS counts as waiting until 24 hours after it was staged, or until the
person runs `canary staging clear` (`staging.clear`, human terminal origin
only: an assistant that could clear the count could stage past the cap).
Cleared orders still count toward the 24-hour cap. A line older than 24
hours may still sit in TWS (unproven), so more than the cap can face one
Transmit All.

## The switch and the account tie

- The switch is in the staging state document, not a platform setting. It is
  on by default and `staging.set` accepts any origin: `canary staging
  on|off`, or MCP `canary_staging` with `action`. Off stops further staging
  and removes nothing from TWS.
- Where `config.toml` enables trading, its mode and pins stand. Where it
  does not, the first staged order ties staging to the account the connected
  session reports and records the origin that staged, in the stored step
  that takes the order's slot; a refused request ties nothing. A review ties
  nothing:
  it reads the connected account. The mode follows the account kind (a `DU`
  account is paper) and the client ID in use is the pinned one. This overlay
  is read on the staging gate only; every other gate still sees trading
  disabled.
- While TWS is logged in to another account than the tie, review and staging
  refuse. The tie moves only when a person at a terminal runs `canary
  staging on`. The MCP switch turns staging on and off and never touches the
  tie.

## The record

Staged orders live in the state document `order_staging` (version 1), not
the order journal. The journal's reconcile sweep closes a row the broker
does not list after ten minutes, and an open send-attempted row counts as an
uncertain order elsewhere; an untransmitted order is never listed, so it
would trip both.

- The order ID is written into the record through the wire guard, before
  the frame. The connector keeps the IDs it staged and delivers a broker
  error for one, marked `Staged`; a refusal (codes 103, 110, 200, 201, 202,
  321) ends a waiting record and is not journalled, and any other code
  leaves the record waiting, so a warning never frees a place under the caps. After a restart that set is empty, so a late refusal of
  an older line is not heard and the record waits out its 24 hours.
- A record the daemon cannot read at start (a newer version, a corrupt
  document) refuses staging and nothing else.
- The record is written before the frame. A definite non-send removes it; an
  uncertain send keeps it and the caller is told to look in TWS before
  staging again.
- States: `waiting`, then `transmitted`, then `filled` or `ended`
  (refused at transmit, cancelled, inactive, or cleared by the person). They
  move on the order callbacks, matched before the journal pairs them, and
  `staging.status` makes one open-order read of at most 3 seconds when a
  record could have moved. A callback is matched by order ID, client ID,
  account and order reference; a status or error without a reference only
  where the ID already names a record that has not ended; none after three
  days, because order IDs repeat after a TWS reset. On a configuration that
  enables no trading the journal binds those reports to the staging gate's
  account and mode, the scope the review's row was written under (until
  2026-12-15 17:27 CET it bound them to the mode "disabled", every append
  failed and the journal was left uncertain; found on paper). An order transmitted and
  filled while the daemon was down stays `waiting` until it ages out.
- The document keeps the last 200 orders. A build that finds a newer version
  refuses to load it, so an unknown switch is never read as on.
- The review leaves its `previewed` journal event, as every review does.
  While the order waits that row is not open and nothing counts it. Once a
  person transmits, the broker's first openOrder names the order by its
  reference. No open journal row pairs with it (the review's row never was
  a broker order), so the lifecycle handler journals it on the staging
  record's match (reference, order ID, client, account); from then on the
  journal follows the order like a placed one. The scenario asserts it open
  while it works, then filled, closed and never send-attempted. Until
  2026-12-15 14:45 CET the handler dropped that first report and the order
  appeared in `orders.open` only once it filled.

## Surfaces

- CLI: `canary staging [status]`, `canary staging on|off|clear`, `canary
  staging order buy|sell SYMBOL QTY --limit PRICE [--review]`. On, off,
  clear and order are confirm-class in the catalogue: an agent asks the user
  before running them, and the daemon refuses `clear` and a moved tie from
  any origin but a human terminal.
- MCP: `canary_staging_order` (review, then stage; `review_only` returns the
  review alone; the token is never returned to the assistant; origin
  `agent`) and `canary_staging` (status, on, off). With
  `canary_reporting_setup` these are the three MCP tools that do not only
  read.
- The app has no staging screen (`web/app` carries no staging call).

## Proof

- Paper account, server version 203, 2026-12-15: an untransmitted order
  showed in TWS with a Transmit button, appeared in no API read before or
  after a reconnect, and after the person transmitted it was listed as
  Submitted under Canary's client ID.
- Simulator: `TestSimulatedTWSStagedOrderWaitsForAPersonsTransmit` in
  `internal/daemon/twssim_staging_trading_test.go` drives the daemon and
  wire client: a held frame without transmit, nothing listed or filled, no
  open order, the staging token refused on place, a second order in the
  instrument refused, the record and the journal following `TransmitHeld`
  to filled, the freeze refusing. The simulator's start guard demands a
  pinned account and live mode, so the configuration that enables no
  trading is proven by the unit tests to the sender seam, not by a
  scenario.
- Paper, isolated standard-build daemon with no `[trading]` table,
  2026-12-15 13:02 CET: the caps were written at first start; status, the
  switch and the refused clear from an agent origin behaved as specified; a
  buy review was refused by the drawdown brake ("Capital
  evidence is missing", then "stale" once the capital keys were declared
  without a reconciliation). No line was written to TWS in that run: the
  brake's reconciliation evidence needs broker statements or a person's
  sign-off. The daemon path to a held line on real TWS is therefore proven
  only in the simulator; the held frame itself was proven on paper by the
  earlier probe.
- Owner instruction 2026-12-15 17:00 CET ("Warn, don't refuse"): a staged
  risk-adding order on a policy that declares no risk capital carries the
  warning `capital_not_declared` instead of the brake's refusal, at the
  review, at admission and at the final send check
  (`riskPolicyBrakeFor`). Nothing else about the brake changed: a placed
  order is refused as before, and with capital declared a latch, a breach
  and stale or missing evidence refuse a staged order too; a latch refuses
  whatever the policy declares. What still bounds a staged buy without
  declared capital: the order limits, the two staging caps, one waiting
  order per instrument, the broker's WhatIf and the person's Transmit.
  Paper, same isolated daemon, 17:03 CET: the review of a one-share buy
  passed with that warning and the broker's WhatIf accepted; review only,
  no line written.
- Paper, same isolated daemon (no `[trading]` table, no declared capital),
  2026-12-15, on the owner's go for that one order: 17:18 CET the daemon
  staged a one-share buy far below the market; the record read `waiting`,
  `orders.open` was empty and the owner saw the untransmitted line in TWS.
  17:26 CET he pressed Transmit: the record read `transmitted (broker:
  Submitted)`. The journal did not follow (the defect above); with the fix,
  after a daemon restart, 17:28 CET: `orders.open` lists the order and the
  journal row reads Submitted, with no warning in the log. The daemon path
  to a held line and its follow after Transmit are thereby proven on real
  TWS, paper. 17:40 CET he cancelled the order in TWS: the record read
  `ended (broker: Cancelled)`, `orders.open` was empty and the journal row
  read Cancelled, with no warning in the log. First live order: proof
  pending.
- Owner, 2026-12-15 18:01 CET ("Ack, the new wording is fine"): the public
  pages no longer call the assistant side read-only. Left the pages:
  "Read-only by default", "Read-only MCP tools", "The read-only boundary",
  "Local and read-only", "No order tool for the assistant", "with no order
  tools" on the server card, the plugin keyword "read-only", and order
  drafting as something only IBKR's connector does. The changelog names
  this at release.
- Owner, 2026-12-15 18:11 CET: the full simulator tier is a development
  tool, not a landing gate; this branch landed on the staging scenario and
  the full tier's green run at 8f1d80b5. The simulated daemon always runs
  with a `[trading]` table, so the tier cannot see the default
  configuration; both defects of that afternoon were found on paper.
- Standard build as a process, 2026-12-15 13:16 CET: `canary-sim` built
  without the `trading` tag, the untagged `canary` CLI and `canary mcp`
  against it. The CLI and the MCP tool each staged an order through the real
  WhatIf and the real sender; `review_only` staged nothing and returned no
  token; `canary-sim ctl transmit ID` (the person's Transmit) took the record
  and `canary orders history` to filled; an unknown order tool was refused.
  That stack pins its account in the configuration, so the account tie at
  first use stays proven by unit tests and unproven on real TWS.
- Rollback: the release before this one reads `risk-policy.toml` strictly
  and refuses the two new keys. The migration that writes them keeps its
  backup beside the file (`risk-policy.toml.bak-<release>-<time>`); a
  rollback restores it. The previous release starts and serves on a store
  that holds the `order_staging` document (checked 2026-12-15 13:19 CET
  against v3.53.3). The release notes must say so.
- Open owner decision: whether staging, where a person transmits in TWS,
  should treat undeclared capital as a refusal (today, by the 2026-10-09
  rule for orders Canary sends) or as a warning in the review.
- Not proven: cancelling an untransmitted order through the API, whether a
  staged line survives a TWS restart, whether TWS pushes the reports unasked
  after Transmit, and anything on a live account. `proof pending: first live
  order`.

## Open at landing (2026-12-15 18:25 CET)

On local main since de39f6cd; not installed, not pushed, not released.

- First live order: proof pending. Installed on the live daemon on
  2026-12-15 18:26 CET (trading build, `store-compat: OK` against v3.53.3);
  the caps were written to the policy with a backup and staging read on.
  A review of a one-share buy was refused by the engaged drawdown brake, as
  specified for declared capital. The owner skipped a live staged line
  (18:27 CET), so no line has been written to a live TWS.
- Release notes must say: a rollback to v3.53.3 needs the risk-policy backup
  written at the first start restored, because that build rejects the two
  staging cap keys.
- Before a push: rerun the account-data gate with the live daemon connected
  (its money check was skipped while paper TWS held the session), and
  re-translate the four zh-Hant pages and four landing strings that are
  behind their English source.
- Known and left (second defect review, rated P2): the order-ID floor is 0
  when the staging record is unreadable, drops records older than 72 hours
  and is read once when the connector is built, which matters only if TWS
  does not count a held line in nextValidId; the status view reads "on"
  while the record is unreadable, though staging refuses; a broker error
  that arrives after a connector rebuild is not heard and the record waits
  out its 24 hours; the account tie survives a send that staged nothing.
- An assistant can switch staging back on after a person switched it off.
- The simulated daemon cannot run without a `[trading]` table, so no
  scenario covers the default configuration.
