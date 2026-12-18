# The TWS simulator

`pkg/ibkr/twssim` is a simulated TWS: a broker and a market on a loopback TCP
port that speaks the TWS API at server version 203. The real daemon, its IBKR
connector and its wire codec run against it. `cmd/canary-sim` runs that daemon
as a process, so the real `canary` CLI and Desk can drive it. Read before
writing a scenario or changing the order path. State: built; updated
2026-12-18 08:11 CET (the broker checks orders, answers cancels with
faults, works stops and one-cancels-all groups, and breaks its link; the
tier runs in the gates, with harness assertions and clock and session
helpers).

## What it proves, and what it cannot

It proves sequencing, gates, evidence handling, recovery and what reaches the
wire. A scenario reads the broker's view (the simulator's book and every frame
the client sent) beside the daemon's record.

It does not prove that real TWS accepts a frame or answers as modelled:

- The client's placeOrder and cancelOrder are decoded by IB Gateway 10.50's
  own protocol-buffer field table (`schema.go`), so a field the broker would
  drop shows as `IgnoredByBroker`.
- Every frame the simulator sends is shaped to the layouts Canary's decoder
  reads. On those the simulator agrees with Canary by construction.
- Behaviours modelled from assumption are listed in
  `pkg/ibkr/twssim/doc.go`: fills at the touch, the WhatIf margin model, rests
  while closed, the combination execution shape, untransmitted parents held
  silently, every scripted fault, the error codes of its order checks, stop
  elections and one-cancels-all. Observed on a paper account (server
  version 203, 2026-12-15) and not assumed: an order sent with transmit off
  is in no open-order read, and after a person transmits it in TWS it is
  listed as Submitted under the client's ID. Still assumed: that TWS also
  pushes those reports unasked.
- What has no TWS source is seeded and named in
  `internal/daemon/simulation.go`: the regime's public series, a calm regime
  latch, and one reconcile event.

## Isolation

A simulated daemon (`daemon.Options.Simulator`) refuses to start unless:

- the gateway port is pinned, on loopback and off 4001/4002/7496/7497;
- the account is the placeholder `U1234567`;
- the mode is `live` (the live path is what real orders run, and paper mode
  cannot add: the capital store observes no paper equity);
- Flex is off and any cash-ledger service is on loopback.

It asks no public site. `canary-sim` writes only under `-dir`, refuses any
root outside it and refuses the operator's daemon socket. The installed
`canary` binary never sets `Simulator`, installs a simulated session or
moves the simulated clock: `TestInstalledBinaryNeverSimulates`
(`cmd/canary`) parses every package `go build ./cmd/canary` links, in both
build modes, and fails if one is the simulator, sets a `Simulator` field or
names a setter (`marketcal.SimulateSession`, `SimulateSessions`,
`SimulateSessionPhase`, `AdvanceSimulatedClock`). The daemon links the
calendar's and clock's readers; with no setter linked they read the official
calendar and the wall clock.

## Running it

```
go build -tags trading -o canary-sim ./cmd/canary-sim   # without the tag it previews but cannot place
canary-sim -dir /tmp/csim1 [-book FILE]
```

It prints the simulator's address and an `export` block (`CANARY_SOCKET`,
`CANARY_CONFIG`, `CANARY_LOG`, `HOME`, `XDG_*`). With those set, the real
`canary` CLI talks to the simulated daemon only.

Control it while it runs with `canary-sim ctl -dir D COMMAND`; `canary-sim -h`
lists the commands:

- `quote`
- `session MARKET open|closed|opens-in S|closes-in S` sets the simulated
  exchange and the daemon's calendar together. Markets: `us_equity`,
  `us_options`, `de_xetra`, `uk_lse`, `hk_hkex`. Sessions start as the
  official calendar has them now.
- `fault KIND` scripts the next order or WhatIf, or with `cancel-pending`,
  `cancel-fill` or `cancel-silent` the next cancel; `cancel-confirm ID`
  ends a cancel held pending.
- `link break`, `link maintained|lost` break the link between TWS and
  IBKR (1100) and restore it (1102 or 1101).
- `fill`, `endday`
- `cash`, `tick`
- `position SYM|CONID QTY [AVG]`
- `options SYM [STRIKES]`
- `frames [SINCE]`, `orders`
- `drop`, `account CODE`
- `clock`, `clock advance SECS`, `clock to TIME` read and move the
  executor's simulated clock (below).

Synthetic instruments worth knowing:

- `SYNH` (contract id 900701) trades on SEHK in HKD with a board lot of 100,
  the HKEX spread table and the Asia/Hong_Kong time zone. Its ADR, `SYNH` on
  NYSE in USD (900702), has the same company name, so a symbol search returns
  both. The book lists `USD.HKD` at 7.8 and holds no HKD: a buy on borrowed
  HKD (`buy_stock_on_borrowed_currency = true` in the protection policy)
  leaves a negative HKD cash row, and `ctl cash HKD AMOUNT` funds the native
  case. Assumed, not captured from IBKR: that the board lot arrives in the
  size fields, and that an order off the lot is rejected (error 201) on
  WhatIf and on place. `reqMatchingSymbols` answers stocks whose symbol or
  company name starts with the pattern, at most 16.
- `SYNX` is a synthetic index fund at 600, listed as a hedge symbol in the
  simulator's Rulebook. On the default book these commands make Rulebook rule
  12 pass on every day of the week (the put's expiry, and so its delta, moves
  with the weekday: 30 to 32 percent of the gross long), and `add plan SYNA
  --currency USD --limit 50.10 --max` sizes a positive maximum (168 shares on a
  Friday, when the put is longest):

```
canary-sim ctl -dir D position SYNA 600 48
canary-sim ctl -dir D options SYNX 520 535 560
canary-sim ctl -dir D position 910603 1 700   # the SYNX 535 put, 64-70 days out
```

  The put's delta grows with its days to expiry, so the protection is 31.7
  to 33.4 percent of gross long over the week (`indexProtectedBook` in
  `internal/daemon` says how). With 600 SYNA it passed 35 percent on a
  Friday.

## A book file

`-book FILE` starts from a JSON book instead of the default synthetic one. The
loader refuses unknown fields and any account but `U1234567`. A book built
from a live read belongs in an untracked temp file, never in Git.

- Top level: `account`, `base_currency`, `cash` (currency to amount) and `fx`
  (currency to rate, in base per unit). Every non-base currency in the cash or
  a position needs its rate. Each rate also lists its IDEALPRO pair against
  the base, which the daemon quotes to price an order against its cap.
- `positions[]`: `con_id`, `symbol`, `sec_type` (STK|OPT), `currency`,
  `exchange`, `primary_exchange`, `trading_class`, `quantity`, `avg_cost`,
  `last`, `bid`, `ask`.
- Options add `underlying_con_id`, `right`, `strike`, `expiry` and
  `multiplier`. The expiry is a date (YYYYMMDD) or `+Nw`: the Friday N weeks
  after the first Friday after today (UTC), which never expires.
- Quantity 0 lists a contract without holding it.
- `daily_drift` is the trend of the daily bars per session into `last`
  (`-0.0005` puts the last close under its averages). Unset, the bars rise
  gently.
- `prior_close` is the close of the last settled session. Unset, the bars end
  on `last`.
- A stock the default catalogue already lists (SPY, SYNB) takes the
  catalogue's `con_id`.

Example: `pkg/ibkr/twssim/testdata/owner-mix-book.json` (SYN* tickers,
invented figures).

## Turnkey showcase demo

`canary-sim` also exposes turnkey ephemeral modes backed by `twssim.ShowcaseBook`, `SimulatorShowcase` non-flat regime curves, open `us_equity` and `us_options` sessions, and a seeded synthetic Flex statement in `$XDG_STATE_HOME/ibkr/statements/flex-showcase.xml`:

```sh
go run ./cmd/canary-sim demo [--json]       # run a showcase CLI tour and clean up
go run ./cmd/canary-sim exec <args...>      # run one canary command (brief, rules, edge, recon)
go run ./cmd/canary-sim mcp [--profile ...] # bridge stdio to `canary mcp` with quiet daemon logs
```

Every turnkey subcommand creates a temporary stack under `/tmp/canary-demo-*`, waits until the first simulator session, rulebook evaluation, regime snapshot, Edge publication, and proposals are ready, runs the real `canary` CLI (`CANARY_BIN`, sibling/repo `bin/canary`, `PATH`, or `./cmd/canary`), and removes the temporary directory on exit. `canary-sim -preset showcase` starts the long-lived server with the same showcase book and evidence.

## Writing a scenario

Scenarios are trading-tagged tests in
`internal/daemon/twssim_*_trading_test.go`.
`startSimDesk(t, twssim.Options{...}, true)` starts the real `Server.Start`
path against a fresh simulator with its own XDG roots and the synthetic
owner's reviewed policies.

- Drive the daemon through its RPCs (`d.plan`, `d.preview`, `d.place`,
  `d.status`).
- Script the broker with `d.sim.ArmFault`, `d.sim.ClearFaults`,
  `d.sim.Fill`, `d.sim.EndDay`, `d.sim.ConfirmCancel` and
  `d.sim.BreakLink` / `d.sim.RestoreLink`, and a market's hours with
  `d.session(market, spec...)`: the daemon's calendar and the exchange
  together, as `ctl session` does (`twssim.Server.SimulateSession`).
  `d.sim.SetSession` alone moves only the exchange.
- Assert the broker's book and `d.realPlaces()` (the transmitted frames).
- Every scenario also fails, once its daemon has stopped, when the daemon
  sent a field the broker's parser drops (`IgnoredByBroker`) or a request
  the simulator answers "not simulated" (`Recorder.Unsimulated`), each of
  which otherwise passes silently, the second as a timeout the daemon waits
  out. Fix the daemon's frame or model the request; never exempt it.
- A scenario blocked by a known product defect skips and names the branch
  that fixes it.

Nothing in a scenario may depend on the weekday, the date or the real exchange
calendar:

- option expiries come from `twssim.OptionExpiries`;
- sessions are set with `d.session`, or before the daemon starts with
  `marketcal.SimulateSession` beside `twssim.Options.ClosedMarkets`;
  `marketcal.SimulateSessions` installs consecutive sessions so a carry-over
  plan crosses simulated nights in minutes;
- a figure that follows an option's days to expiry (a delta, a premium)
  holds across the whole week: an expiry from `OptionExpiries` is a range
  of seven days out, not a day;
- a DAY order ends only when the scenario calls `EndDay`;
- a stop elects on any price change (`Book.SetPrice`, `SetQuote`,
  `MovePrice`, `SetTouch`, `SetSpread`) while its market is open: STP and
  TRAIL sell or buy at the touch, STP LMT and TRAIL LIMIT then work as a
  limit. A trail ratchets with the last price (`AddOutsideTrail` lists one
  entered in TWS); the ratcheted stop is reported as `trailStopPrice` in the
  next openOrder a client reads, and no frame is pushed when only the stop
  moves (assumed). A price move that crosses a working stop sells, so set
  prices with that in mind;
- a fill of a member of a one-cancels-all group cancels (type 1) or
  reduces (types 2 and 3) the group's other working members;
- a person pressing Transmit in TWS on a staged order is `TransmitHeld`, and
  `HeldOrders` lists what waits untransmitted, which no client read reports
  ([order staging](../design/order-staging.md)).

## The simulated clock

A simulated daemon's executor (queued sends, exit-plan trails and cut
plans, mandate cut steps: everything `proposalEngine.clock()` decides) reads
`marketcal.SimulatedNow`: the wall clock plus every advance. `canary-sim ctl
clock advance SECS` (in-process: `d.advance`, `d.advanceTo`) waits for a
daemon's executor to follow the clock, moves it forward, wakes the executor
and returns once the executor has finished a pass that read the new time,
so a five-minute close, an opening wait, a 30-second re-price or a window's
end has already been acted on. An executor still starting or restarting
registers within seconds; when none follows within a minute the advance
fails and the clock does not move, since an advance nothing acts on proves
nothing. The minutes the product
times are unchanged; only its reading of now moves. The installed daemon
never reads this clock (`Options.Simulator` alone wires it, and tests in
`internal/daemon` and `cmd/canary` hold both rules).

Three daemon timers follow the clock too, in a simulated daemon only:
- the order journal's sweep 45 s after a connect (`Server.after`);
- the 45 s reuse of the protection producer's open-order receipt
  (`timedNow`);
- the connector's 30 s account-updates repair
  (`Connector.SetAccountUpdatesClock`).

Only these move. Sessions set with `ctl session`, quote times and
the preview's own session gates stay on the wall clock, so:

- an open is not advanced: open the session on the wall clock (`opens-in`
  waits it out), then advance through the opening wait inside it;
- to cross a close, re-install the session to have closed just now
  (`planClosed`), and open the next one relative to the clock
  (`planOpenIn`), as the carry-over scenarios do;
- keep the executor inside an open session: an advance past a window's
  close stops the executor there while the preview still sees it open;
- evidence the server stamps (quotes, the account) ages by the advance on
  the executor's clock; scenarios have sold with the executor about eleven
  minutes ahead, so keep the total advance within that unless a scenario
  proves more;
- a view that ages a quote against the executor's clock (the plan watch)
  calls it as old as the advance;
- the clock never moves backward; `ClearSimulatedSessions` returns it and
  the calendar to the wall clock and the official hours. The harness clears
  them once per scenario, after the scenario's daemon has stopped
  (`clearSimulationAtEnd`, registered by `startSim`); a clear registered
  after the daemon started would run before it stops.

## What the broker refuses

Every order, WhatIf or placed, is checked as a broker does; a scenario that
sends something the broker would refuse is told so, not filled:

- an order type or time in force IBKR's API does not name (387, 201), and
  one it names that the simulator does not work;
- a price off the contract's grid: the limit, the stop, a trail's starting
  stop, on the minimum tick in the order's currency or the HKEX spread table
  (110; paper TWS refused an option limit so at review on 2026-12-16);
- a placeOrder on the id of an order that has ended (104 filled, 103
  cancelled or rejected); on a working order's id it is a modify.

A cancel of an unknown id is answered 10147, of an ended one 10148 with its
state. An order pending a cancel still works and can fill.

## Test tiers

- The daemon's trading leg runs only the scenarios listed in `simSmoke`.
- `make test-sim` runs every scenario (`CANARY_TEST_SIM=1`). `make check`
  runs it after its other legs when the change since local main touches the
  order path, and the release body runs it before every tag. The order path
  is listed once, in `scripts/test-sim-scope.sh`; `make check` also fails
  when a file that sends the broker an order, a cancel, a staging or a
  WhatIf lies outside it. Hosted CI does not run the tier. `scripts/test-sim.sh`
  runs `TEST_SIM_JOBS` copies of one test binary (32 by default) side by
  side, and each scenario, or each subtest that starts its own daemon, runs
  in the first copy that claims it (`requireSimTier`). A scenario must keep
  its state to itself (its own daemon, simulator and temporary
  directories); the simulated calendar and clock are per process. The tier
  took 62 s for 142 scenarios on 2026-12-18; its floor is the slowest
  scenario.
- Full gates wait for each other: `make check`, `make test` and `make
  test-sim`, from any worktree, take one machine-wide lock
  (`scripts/with-gate-lock.sh`); a second gate names the holder and waits,
  since two side by side failed timed scenarios (2026-12-18).
- `pkg/ibkr/twssim` has its own engine tests on a bare TCP client.
