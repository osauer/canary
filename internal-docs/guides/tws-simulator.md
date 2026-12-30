# The TWS simulator

The TWS simulator is a stand-in for TWS (Trader Workstation, IBKR's desktop
trading app) that the real daemon can trade against. `pkg/ibkr/twssim` runs a
broker and a market on a loopback TCP port and speaks the TWS API at server
version 203. The real daemon, its IBKR connector and its wire codec run
against it.

`cmd/canary-sim` runs that daemon as a process, so the real `canary` CLI and
Desk can drive it.

## What it proves, and what it cannot

It proves sequencing, gates, evidence handling, recovery and what reaches the
wire. A scenario reads the broker's view (the simulator's book and every frame
the client sent) beside the daemon's record.

It does not prove that real TWS accepts a frame, or that it answers as
modelled:

- The client's placeOrder and cancelOrder are decoded by IB Gateway 10.50's
  own protocol-buffer field table (`schema.go`). A field the broker would drop
  shows as `IgnoredByBroker`.
- Every frame the simulator sends is shaped to the layouts Canary's decoder
  reads. On those frames the simulator agrees with Canary by construction.
- Some behaviours are modelled from assumption. `pkg/ibkr/twssim/doc.go`
  lists them: fills at the touch, the WhatIf margin model, resting while
  closed, the combination execution shape, untransmitted parents held
  silently, every scripted fault, the error codes of its order checks, stop
  elections (a stop order triggering) and one-cancels-all.
- One behaviour was observed on a paper account (server version 203), not
  assumed. An order sent with transmit off is in no open-order read. After a
  person transmits it in TWS, it is listed as Submitted under the client's ID,
  and the reports are pushed unasked.
- Anything with no TWS source is seeded and named in
  `internal/daemon/simulation.go`: the regime's public series, a calm regime
  latch (the Rulebook's regime stage held at quiet), and one reconcile
  event.

## Isolation

A simulated daemon (`daemon.Options.Simulator`) refuses to start unless all of
these hold:

- the gateway port is pinned, on loopback and off 4001/4002/7496/7497;
- the account is the placeholder `U1234567`;
- the mode is `live`. Real orders run on the live path. Paper mode cannot
  add, because the capital store observes no paper equity;
- Flex is off, and any cash-ledger service is on loopback.

It asks no public site. `canary-sim` writes only under `-dir`. It refuses any
root outside it, and it refuses the operator's daemon socket.

The installed `canary` binary never sets `Simulator`, never installs a
simulated session and never moves the simulated clock. A test holds this:
`TestInstalledBinaryNeverSimulates` (`cmd/canary`) parses every package that
`go build ./cmd/canary` links, in both build modes. It fails if one of them is
the simulator, sets a `Simulator` field or names a setter
(`marketcal.SimulateSession`, `SimulateSessions`, `SimulateSessionPhase`,
`AdvanceSimulatedClock`).

The daemon does link the readers of the calendar and the clock. With no
setter linked, they read the official calendar and the wall clock.

## Running it

```
go build -tags trading -o canary-sim ./cmd/canary-sim   # without the tag it previews but cannot place
canary-sim -dir /tmp/csim1 [-book FILE]
```

It prints the simulator's address and an `export` block (`CANARY_SOCKET`,
`CANARY_CONFIG`, `CANARY_LOG`, `HOME`, `XDG_*`). With those set, the real
`canary` CLI talks to the simulated daemon only.

While it runs, control it with `canary-sim ctl -dir D COMMAND`.
`canary-sim -h` lists the commands:

- `quote`
- `session MARKET open|closed|opens-in S|closes-in S` sets the simulated
  exchange and the daemon's calendar together. The markets are `us_equity`,
  `us_options`, `de_xetra`, `uk_lse` and `hk_hkex`. Sessions start as the
  official calendar has them now. `canary-sim -session "us_equity open,
  us_options closed"` sets them before the daemon starts. A run whose result
  must not depend on the hour names every market there: the daemon reads the
  regime as it starts, before the first `ctl` command arrives.
- `fault KIND` scripts the next order or WhatIf. With `cancel-pending`,
  `cancel-fill` or `cancel-silent` it scripts the next cancel instead.
  `cancel-confirm ID` ends a cancel held pending.
- `link break` breaks the link between TWS and IBKR (1100), and
  `link maintained|lost` restores it (1102 or 1101).
- `fill`, `endday`
- `cash`, `tick`
- `position SYM|CONID QTY [AVG]`
- `options SYM [STRIKES]`
- `frames [SINCE]`, `orders`
- `drop`, `account CODE`
- `withhold KEY [off]` leaves an account key, such as
  `LookAheadExcessLiquidity`, out of every account answer and ends every
  connection, so the daemon reads the account without it.
- `clock`, `clock advance SECS` and `clock to TIME` read and move the
  executor's simulated clock (see below).

Some synthetic instruments are worth knowing.

`SYNH` (contract id 900701) trades on SEHK in HKD. It has a board lot of 100,
the HKEX spread table and the Asia/Hong_Kong time zone.

- Its ADR, `SYNH` on NYSE in USD (900702), has the same company name, so a
  symbol search returns both.
- The book lists `USD.HKD` at 7.8 and holds no HKD. A buy on borrowed HKD
  (`buy_stock_on_borrowed_currency = true` in the protection policy) leaves a
  negative HKD cash row. `ctl cash HKD AMOUNT` funds the native case.
- Two things are assumed, not captured from IBKR: that the board lot arrives
  in the size fields, and that an order off the lot is rejected (error 201) on
  WhatIf and on place.
- `reqMatchingSymbols` answers stocks whose symbol or company name starts with
  the pattern, at most 16.

`SYNX` is a synthetic index fund at 600. It is listed as a hedge symbol in the
simulator's Rulebook. On the default book, the commands below make Rulebook
rule 12 pass on every day of the week. The put's expiry, and so its delta,
moves with the weekday: 30 to 32 percent of the gross long. With the same
commands, `add plan SYNA --currency USD --limit 50.10 --max` sizes a positive
maximum (168 shares on a Friday, when the put is longest):

```
canary-sim ctl -dir D position SYNA 600 48
canary-sim ctl -dir D options SYNX 520 535 560
canary-sim ctl -dir D position 910603 1 700   # the SYNX 535 put, 64-70 days out
```

`twssim.IndexProtectedBook` in `pkg/ibkr/twssim` builds this book and says
how. A test pins it inside rule 12's calm band (25 to 35 percent) on every
hour of two weeks.

## A book file

`-book FILE` starts from a JSON book instead of the default synthetic one. The
loader refuses unknown fields, and any account but `U1234567`. A book built
from a live read belongs in an untracked temp file, never in Git.

- Top level: `account`, `base_currency`, `cash` (currency to amount) and `fx`
  (currency to rate, in base per unit). Every non-base currency in the cash or
  in a position needs its rate. Each rate also lists its IDEALPRO pair against
  the base. The daemon quotes that pair to price an order against its cap.
- `positions[]`: `con_id`, `symbol`, `sec_type` (STK|OPT), `currency`,
  `exchange`, `primary_exchange`, `trading_class`, `quantity`, `avg_cost`,
  `last`, `bid`, `ask`.
- Options add `underlying_con_id`, `right`, `strike`, `expiry` and
  `multiplier`. The expiry is a date (YYYYMMDD) or `+Nw`. `+Nw` means the
  Friday N weeks after the first Friday after today (UTC), which never
  expires.
- Quantity 0 lists a contract without holding it.
- `daily_drift` is the trend of the daily bars per session into `last`.
  `-0.0005` puts the last close under its averages. Unset, the bars rise
  gently.
- `prior_close` is the close of the last settled session. Unset, the bars end
  on `last`.
- A stock the default catalogue already lists (SPY, SYNB) takes the
  catalogue's `con_id`.

For an example, see `pkg/ibkr/twssim/testdata/example-book.json` (SYN*
tickers, invented figures).

## Turnkey showcase demo

`canary-sim` also has temporary turnkey modes. They use its showcase preset:

- the book is `twssim.ShowcaseBook`;
- the regime's synthetic series are not flat. They come from
  `simulatedShowcaseRegimeSources` (`internal/daemon/simulation.go`), read
  when `CANARY_SIM_PRESET=showcase`, which `canary-sim` sets;
- the `us_equity` and `us_options` sessions are open;
- a synthetic Flex statement is seeded in
  `$XDG_STATE_HOME/ibkr/statements/flex-showcase.xml`.

```sh
go run ./cmd/canary-sim demo [--json]       # run a showcase CLI tour and clean up
go run ./cmd/canary-sim exec <args...>      # run one canary command (brief, rules, edge, recon)
go run ./cmd/canary-sim mcp [--profile ...] # bridge stdio to `canary mcp` with quiet daemon logs
```

Every turnkey subcommand creates a temporary stack under `/tmp/canary-demo-*`.
It waits until the first simulator session, rulebook evaluation, regime
snapshot, Edge publication and proposals are ready. It then runs the real
`canary` CLI (`CANARY_BIN`, a sibling of the simulator, else one built from the
checkout you run it in; `PATH` and `go run` only outside a checkout), and removes the temporary directory on exit.

`canary-sim -preset showcase` starts the long-lived server with the same
showcase book and evidence.

## Writing a scenario

Scenarios are trading-tagged tests in
`internal/daemon/twssim_*_trading_test.go`.
`startSimDesk(t, twssim.Options{...}, true)` starts the real `Server.Start`
path against a fresh simulator. It has its own XDG roots and the synthetic
owner's reviewed policies.

- Drive the daemon through its RPCs (`d.plan`, `d.preview`, `d.place`,
  `d.status`).
- Script the broker with `d.sim.ArmFault`, `d.sim.ClearFaults`,
  `d.sim.Fill`, `d.sim.RejectWorking`, `d.sim.EndDay`, `d.sim.ConfirmCancel` and
  `d.sim.BreakLink` / `d.sim.RestoreLink`.
- `d.sim.HoldPortfolioRows(true)` makes the portfolio stream lag. A fill then
  reaches the daemon as its execution and order status, while the holdings
  still show the quantity from before; a positions request answers the book as
  it is. `HoldPortfolioRows(false)` streams the rows. How long a real TWS takes
  between the two is not on record.
- `d.sim.DelayFills` makes a marketable order work for a while before it fills,
  so that a fill arrives while the daemon is busy with its next order.
- `d.sim.SilenceDefinition` leaves the contract lookups of one contract
  unanswered for good.
- `d.sim.SpeakOfOrder` makes the broker name an order the daemon believes it
  never sent.
- `twssim.Options{MasterClientID: 15}` makes the daemon hear the executions of
  orders it did not place, as the Master API client ID of TWS does. Place one
  as a person would with `d.sim.AddOutsideOrder` and fill it with `d.sim.Fill`.
- Set a market's hours with `d.session(market, spec...)`. Like `ctl session`,
  it moves the daemon's calendar and the exchange together
  (`twssim.Server.SimulateSession`). `d.sim.SetSession` alone moves only the
  exchange.
- Assert the broker's book and `d.realPlaces()` (the transmitted frames).
- Wait for the event, never for time: a fixed sleep before an assertion that
  something has happened fails when the machine is busy. The simulator's book
  is ahead of the daemon, so wait for what the daemon holds (`d.waitHeld`,
  `d.waitStatus`), and for a frame to arrive before counting frames
  (`d.settleOnTheWire`). Wait only for a state the daemon must pass through,
  not for one that shows only if two timers fall a certain way.
- Once its daemon has stopped, every scenario also fails in two cases: the
  daemon sent a field the broker's parser drops (`IgnoredByBroker`), or it
  sent a request the simulator answers "not simulated"
  (`Recorder.Unsimulated`). Without this check both would pass silently, the
  second as a timeout the daemon waits out. Fix the daemon's frame or model
  the request; never exempt it.
- A scenario blocked by a known product defect skips and names the branch
  that fixes it.

Nothing in a scenario may depend on the weekday, the date or the real exchange
calendar:

- Option expiries come from `twssim.OptionExpiries`.
- Sessions are set with `d.session`. Before the daemon starts, set them with
  `marketcal.SimulateSession` beside `twssim.Options.ClosedMarkets`.
  `marketcal.SimulateSessions` installs consecutive sessions, so a carry-over
  plan crosses simulated nights in minutes.
- A figure that follows an option's days to expiry (a delta, a premium) holds
  across the whole week. An expiry from `OptionExpiries` is a range of seven
  days out, not a day.
- A DAY order ends only when the scenario calls `EndDay`.
- A stop elects on any price change (`Book.SetPrice`, `SetQuote`,
  `MovePrice`, `SetTouch`, `SetSpread`) while its market is open. STP and
  TRAIL then sell or buy at the touch (the best bid or ask). STP LMT and
  TRAIL LIMIT then work as a limit.
- A trail ratchets with the last price. `AddOutsideTrail` lists one entered in
  TWS. The ratcheted stop is reported as `trailStopPrice` in the next
  openOrder a client reads. No frame is pushed when only the stop moves
  (assumed).
- A price move that crosses a working stop sells, so set prices with that in
  mind.
- A fill of a member of a one-cancels-all group cancels (type 1) or reduces
  (types 2 and 3) the group's other working members.
- A person pressing Transmit in TWS on a staged order is `TransmitHeld`.
  `HeldOrders` lists what waits untransmitted, which no client read reports
  ([order staging](../design/order-staging.md)).

### Futures

`canary-sim` and `twssim.FuturesBook` list the next four quarterly months of
the micro index futures MES, MNQ and M2K, at invented prices. A book file holds
one as `"sec_type": "FUT"` with its symbol and the month as `"+0q"` (the front
one) to `"+3q"`.

- A fill moves no cash but the commission. The open gain counts in the
  account's value as `FuturesPNL`, and `EndDay` (`ctl endday`) settles it into
  cash without moving that value.
- Margin is 10% of face value, long and short alike, unless `Book.SetMargin`
  sets the contract's own.
- Futures trade in their own session, `us_futures`, open until `SetSession`
  closes it, so one can fill while the stock market is shut.
- Orders are for whole contracts.
- `Server.ExpireFuture` settles a contract at a price, ends its orders and
  removes it, so a client can be driven through a roll or a missed one. Nothing
  expires by itself.

`twssim_index_hedge_trading_test.go` drives the daemon's index hedge from plan
to buy-back, its refusals, and a hedge the library alone sells and rolls. No
futures order has been sent to a live broker.

### Bills, bonds, conversions and exercise

`twssim.BondsBook` lists two USD bills, a USD note, a factor-priced USD note
and a French bill. A scenario seeds the two things with no TWS source before
any line is held or previewed: the bill list and the issuer evidence
(`bondDesk` in `twssim_bonds_trading_test.go`). A daemon that holds a bond
asks the issuer sources on a positions read, so `canary-sim` lists no bond
and a book file refuses one.

A CASH order on IDEALPRO moves both cash rows and opens no position. It works
in its own session, `twssim.MarketFX`, open until `SetSession` closes it. The
daemon's own conversion hours read the real calendar, so a leveling scenario
answers that one clock read itself.

`exerciseOptions` moves the option line, the shares at the strike and the
cash at once. No exercise has been sent to a live broker.

### An aged store

Every scenario starts on empty state unless it asks for an aged one:
`a := newAgedStore(t); d, stop := a.start()`
(`twssim_aged_store_helpers_trading_test.go`). The store is written through
the product's own stores before the daemon starts: 5,000 ended orders and
three working ones, 11,000 stress and regime decisions each, 11,450 proposal
outcomes, 200 alerts and 250 Flex reports, about 170 MB. Under the race
detector it is a fifth of that. Not aged: the observation ledger, spent
preview tokens and `events.jsonl`.

### The market stage

A simulated daemon latches the Rulebook's stage calm. `startRegimeDesk`
(`twssim_regime_helpers_trading_test.go`) turns the latch off, and the stage
is then the real projection's, moved by the simulator's VIX, VIX3M, SPY, HYG
and USD.JPY quotes and bars. Still seeded there: breadth reads four listed
stocks in place of the S&P 500, dealer gamma is never read (the simulator
lists no index option chains) and the official series stay at steady levels.
Only an in-process scenario can do this; `canary-sim` cannot.

### Short stock and margin

A sale larger than the holding opens a short. `Book.SetBorrow` says what the
broker can lend of a stock; without it, the stock reports no borrow data and
shorts unchecked.

- `Borrow.Shares` answers generic tick 236. A short larger than it is held:
  error 404, status `Inactive` with `whyHeld` "locate". The order is still open
  and fills once `d.sim.LocateShares` finds enough. A client that reads
  `Inactive` as ended loses track of it.
- `Borrow.FeeRate` is served as `FEE_RATE` history.
- `Borrow.NotShortable` refuses the short with 201, on WhatIf and on place.
- An attached stop works only once its entry has filled whole.
  `Options.ChildOnParentCancel` chooses whether a cancelled entry takes its
  stop with it. IBKR does not document it, so prove a client under both.
- An order that would raise the initial margin above the account's equity is
  refused with 201. One that lowers the margin never is.

`Book.SetMargin` gives one contract its own initial and maintenance rates. A
fill that shorts uses up the shares to borrow, one that covers gives them back,
and a WhatIf for more than are left is accepted with a warning. No borrow fee,
interest or dividend is charged.

The daemon opens a stock short only where `[order_limits] allow_stock_short`
admits it, which is off by default. `twssim_library_short_trading_test.go` drives
`pkg/ibkr` alone: the entry with its stop, a cancelled and a partly filled
entry, a cover, the borrow read and the margin check. No short sale, BUY stop
or BUY trail has been sent live, so each is `proof pending: first live order`.

### Price history

`reqHistoricalData` is answered by the bar size it names:

- `5 mins` and `30 mins`, the sizes the daemon's intraday charts ask for: bars
  on that size's grid, dated by their start in seconds since 1970, inside the
  sessions of the instrument's market. The last bar is the one holding the
  broker's present, and it closes on the current price. An end date in the
  request is honoured.
- Every other size, the hourly one of option closes included: daily bars.

The sessions are the daemon's calendar's: a simulated session where one is
installed, and the official hours on the days before it, also when the market
is simulated closed. Currencies and futures get every hour of a weekday (UTC).
`N D` is N sessions, the one under way among them.

A completed bar follows from its start and the instrument's price, so the next
read repeats it and adds the new ones. The simulator keeps no record of past
prices: after `Book.SetPrice` the completed bars stand around the new price.

Not modelled: trading outside regular hours (`useRTH` 0 gets the regular
session too), a volume that grows inside a bar (every bar has the same),
`keepUpToDate`, and an intraday request that wants its dates as text
(`formatDate` 1), which is refused as not simulated. How a live TWS shapes the
bar under way has not been compared.

New bars come with the broker's clock, which is the wall clock. A scenario
that needs a later bar moves that clock and the daemon's together: one
function as `twssim.Options.Now` and as the daemon's `now`, set before it
starts (`twssim_chart_history_trading_test.go`). Moving only the broker's
makes the daemon refuse the bar as one from the future; moving only the
daemon's brings a read with no new bar. `ctl clock` moves neither, so with
`canary-sim` a new bar takes five minutes.

## The simulated clock

A simulated daemon's executor reads `marketcal.SimulatedNow`: the wall clock
plus every advance. The executor covers queued sends, exit-plan trails and cut
plans, and mandate cut steps: everything `proposalEngine.clock()` decides.

`canary-sim ctl clock advance SECS` moves the clock. In-process, use
`d.advance` or `d.advanceTo`. An advance works in four steps:

1. It waits for a daemon's executor to follow the clock.
2. It moves the clock forward.
3. It wakes the executor.
4. It returns once the executor has finished a pass that read the new time.

So a five-minute close, an opening wait, a 30-second re-price or a window's
end has already been acted on when the advance returns.

An executor that is still starting or restarting registers within seconds.
When none follows within a minute, the advance fails and the clock does not
move, since an advance nothing acts on proves nothing.

The minutes the product times are unchanged; only its reading of now moves.
The installed daemon never reads this clock. `Options.Simulator` alone wires
it, and tests in `internal/daemon` and `cmd/canary` hold both rules.

Three daemon timers follow the clock too, in a simulated daemon only:

- the order journal's sweep 45 s after a connect (`Server.after`);
- the 45 s reuse of the protection producer's open-order receipt
  (`timedNow`);
- the connector's 30 s account-updates repair
  (`Connector.SetAccountUpdatesClock`).

Only these move. Sessions set with `ctl session`, quote times and the
preview's own session gates stay on the wall clock. So:

- An open is not advanced. Open the session on the wall clock (`opens-in`
  waits it out), then advance through the opening wait inside it.
- To cross a close, re-install the session so that it closed just now
  (`planClosed`), and open the next one relative to the clock (`planOpenIn`),
  as the carry-over scenarios do.
- Keep the executor inside an open session. An advance past a window's close
  stops the executor there, while the preview still sees the session open.
- Evidence the server stamps (quotes, the account) ages by the advance on the
  executor's clock. Scenarios have sold with the executor about eleven minutes
  ahead, so keep the total advance within that unless a scenario proves more.
- A view that ages a quote against the executor's clock (the plan watch)
  calls it as old as the advance.
- The clock never moves backward. `ClearSimulatedSessions` returns it and the
  calendar to the wall clock and the official hours. The harness clears them
  once per scenario, after the scenario's daemon has stopped
  (`clearSimulationAtEnd`, registered by `startSim`). A clear registered after
  the daemon started would run before it stops.

## What the broker refuses

Every order, WhatIf or placed, is checked as a broker checks it. A scenario
that sends something the broker would refuse is told so; the order is not
filled. The simulator refuses:

- an order type or time in force that IBKR's API does not name (387, 201),
  and one it names that the simulator does not work;
- a price off the contract's grid: the limit, the stop, or a trail's starting
  stop, on the minimum tick in the order's currency or the HKEX spread table
  (110, as paper TWS refuses an option limit off its tick at review);
- a placeOrder on the id of an order that has ended (104 filled, 103
  cancelled or rejected). On a working order's id, a placeOrder is a modify.

A cancel of an unknown id is answered 10147. A cancel of an ended one is
answered 10148, with the order's state. An order pending a cancel still works
and can fill.

## Test tiers

- The daemon's trading leg runs only the scenarios listed in `simSmoke`.
- `make test-sim` runs every scenario (`CANARY_TEST_SIM=1`). `make check`
  runs it after its other legs when the change since local main touches the
  order path; on main itself, when a commit since the last release does. A
  release runs it before every tag. Hosted CI does not
  run the tier.
- The order path is every package the daemon's trading build links, read
  from the build by `scripts/test-sim-scope.sh`: a rule or a wire decoder
  decides an order as much as the file that sends it. Test files and
  `testdata` do not count, apart from the scenarios themselves. `make check`
  also fails when a file that sends the broker an order, a cancel, a staging
  or a WhatIf lies in a package the daemon does not link.
- `scripts/test-sim-orders.sh <old tree> <new tree>` compares every order and
  cancel the scenarios send in two source trees. Run it for a change that
  must not alter the order path.
- `scripts/test-sim.sh` runs `TEST_SIM_JOBS` copies of one test binary side by
  side: by default five for every two cores, at most 32. They start one after
  another, since a daemon's start computes and the rest mostly waits. Each
  scenario, or each subtest that starts its own daemon, runs in the first copy
  that claims it (`requireSimTier`). A scenario must keep its state to itself: its own daemon, simulator and
  temporary directories. The simulated calendar and clock are per process.
  The tier can finish no faster than its slowest scenario.
- Full gates wait for each other. `make check`, `make test` and
  `make test-sim`, from any worktree, take one machine-wide lock
  (`scripts/with-gate-lock.sh`). A second gate names the holder and waits,
  because two gates side by side fail timed scenarios. A gate refuses to start
  with less than 20 GB of free disk (`scripts/gate-disk-check.sh`).
- `make test-sim-race` runs the scenarios with the race detector on, twelve
  copies at a time; `RUN=<regex>` narrows it. No gate runs it. A scenario
  that times the daemon still runs there and judges no speed (`raceBuild`).
- `pkg/ibkr/twssim` has its own engine tests on a bare TCP client.
