# Changelog

All notable changes to this project are documented here. The project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html), and release entries follow [Keep a Changelog](https://keepachangelog.com/en/1.1.0/) categories (Added / Changed / Deprecated / Removed / Fixed / Security).

## Unreleased

### Fixed

- Canary could offer, and accept, a budget sale of the wrong option while the Rulebook had no current result. This happened after a restart, and for up to a minute after any order. Such a sale is now held until the next check, so it cannot be previewed or sent, and then comes back, changes or goes away. The check now starts at once, and an order no longer makes the last result count as missing. A sale of a line that is over its own limit is not held.
- After a restart or a fill, Canary could offer a smaller budget sale in place of a larger forced reduction of the same option that was waiting for its next reading. The smaller sale now waits too, until that reading has come.

## v5.2.0 — 2026-12-31 14:05 CET

### What's new

- Canary puts its own stop back when the sale it made room for fails. Before a sale that cannot be linked to a stop, Canary makes that stop smaller or cancels it. When the sale then provably never left or IBKR rejected it, also after a part of it was filled, Canary restores the stop once, for the shares that are still held and not covered by another sell order. Before, the shares stayed without it and only a message said so. Every check of an ordinary order applies, the freeze included. Canary tries until the day of the sale ends. While it is unknown whether the sale reached IBKR, it places no stop. It also places none when you cancelled the sale or its day ended, when the stop was a fixed one attached to a purchase, when the stop has already sold a part, when the price has already reached it, so that a new one would sell at once, or when IBKR refuses the new one. Until the stop is back, the order's error, the log, the app and `canary positions --json` say how many shares are without it, at what price it stood and why; the plain `canary positions` counts the holding as less protected without the reason. If the message says that no stop was placed, place one yourself.
- If Canary stops while it is sending an order of a kind you pre-authorised that protects or reduces a position, and can prove that nothing left, it sends that order once more after the restart, after all the usual checks. Before, the order stayed unsent until its proposal changed or you acted. An order that may have left is never sent again, and a cash sweep is not either. Where the proof cannot be read yet, Canary waits until the end of that day; then, or when the proposal or your authority has changed, the order stays unsent.
- Both need the build that can trade. They are proven against the simulated TWS and have not yet been seen on a live account.
- You can stage the move of an option you hold into a later expiry as one order, with `canary staging roll` or through your assistant. It sells the contract you hold and buys a later one of the same kind on the same underlying, at the same strike or another, for a net price above zero. Before, you had to stage a sale and a purchase, and the drawdown brake could refuse the purchase. A roll that fits your order cap passes the brake; the option contract cap, the mandate's limits and every other check apply. Each roll is judged on its own, so several on one day are not added up. It works for US-dollar options of 100 shares a contract; place a roll at zero or for a credit yourself in TWS.
- You can stage the sale of an option and, once it has filled, buy the same contract back on the same day, for example to realise a loss and stay invested. Add `--replaces` and the sale's reference to the staged buy. It then passes the drawdown brake, the option contract cap and the order cap, because it only restores what you held. Those caps then do not catch a limit price typed too high, so read the total premium before you transmit. A buy that does not qualify is refused with the reason.
- A staged order still waits in TWS until you transmit it there. The roll and the buy-back are proven against the simulated TWS and have not yet been seen on a live account.
- Rule 1, the limit on what one company can cost you, no longer counts a long option as a hedge while the company's next earnings date is unknown. A missing, stale, conflicting or withdrawn date all count as unknown, and the position's line says "earnings date unknown". The worst-case loss of such a holding can therefore read higher, Canary can propose a trim although you changed nothing, and it can allow you to add less of the stock. Rules 8, 17 and 18 read the same loss. Options on SPX, SPXW, SPY, QQQ and IWM still count, and so do options on an ETF whose shares you hold. Options on another ETF whose shares you do not hold do not.
- Desk, a private project that can trade automatically through Canary, can no longer send a sale that rule 1 proposes. Canary refuses it and asks for your confirmation. Sending such a sale yourself works as before.
- Canary writes much less to disk. In quiet hours on one Mac, the rate by macOS's own count fell from 2.5 GB a day with v5.1.2 to about 0.5 GB; yours will differ. macOS allows a program about 2.1 GB a day before it files a report. The small file that names the newest save is now overwritten in place, and most records are saved when something in them changed or at a slower pace. You see new figures as soon as before.
- What a crash can cost changes with that; an orderly stop, a restart or an update still saves everything. After a crash these can be older until they are read again, each with its own time: borrow fees by a day, or after a crash in the evening until the market next opens; public calendars and feeds by 12 hours; the bars of a chart by two hours; the evidence behind an alert, the measured figures of an unchanged proposal and the last contact of a data source by one hour. Up to 119 of the 500 stocks behind the market breadth are read again, which takes about 20 minutes, and up to five minutes of setup evaluation counts are lost. Orders, fills, changed proposals and the state of an alert are still saved at once.
- The file `daemon.db.head` now keeps two records, so a power loss during a save cannot damage both. One bound remains, and it takes two faults at once: if a disk fault damages the newer record and the database has also lost its last save, Canary starts one save behind and cannot tell. A start that finds a record damaged logs a warning.
- On macOS, `canary setup claude-desktop` is now the first way to connect Claude Desktop: Claude then starts the Canary you installed and follows its updates. The `canary.mcpb` extension stays for those who do not want a terminal, and on Linux. It contains its own copy of Canary and does not update itself. The setup command tells you when the extension is installed as well, and `canary_status` says when it is older than the Canary running on your computer.

### Changed

- You can go back to v5.1.2: the format of the database has not changed. v5.1.2 then knows less about some things. An alert that returns after more than a week opens as new. Older daily valuations are missing from the drawdown backtest. A cash sweep that is waiting or that you vetoed counts as new: veto it again, or it can be sent. A roll that waits in TWS is not counted in your premium limits, and once you have transmitted it, other option purchases are refused while it works. If v5.2.0 had not yet put a stop back, v5.1.2 will not do it: place that stop yourself. A protective order that waited for its second try is not sent. A comparison with a broker statement that is more than a week late can stay open. After a crash, up to an hour of data source history is missing. The regime's gamma curves and the list of sweep decisions are empty until the first refresh. v5.1.2 cannot start while one of the two records in `daemon.db.head` is damaged; start v5.2.0 once, which writes both again.
- `canary positions` prints, below a stock without any value, what you can do about it; before, only `--json` and the assistant's tools said so. When IBKR offers to take over a worthless stock for USD 1, the line says how to hand it in through TWS and that this cannot be undone.
- After a restart, `canary regime --profiles` can lack its curves until the next refresh; `profiles_unavailable` says why. When one part of a regime update is refused, the last good regime stays, with its own time.
- `daemon.db-wal` can stay at about 33 MB while the daemon runs.
- The daemon log says why Nasdaq or Wall Street Horizon gave no earnings date, and counts the events in each Wall Street Horizon answer. It names no symbol there. A lost connection to TWS is always logged, once for each loss.

### Fixed

- With a `[mandate]` in your policy, Canary could crash and restart about once a minute. It happened when a position in a stock too new to have a full price history had been sold to zero, or when Canary worked out what selling all of it would change.
- With a Wall Street Horizon subscription, Canary never got a company's next earnings date. IBKR refused the request because of the way it named the company. It also asked for too little: IBKR lists reports from the oldest and stops at the number asked for, so the answer ended years ago. Canary now asks for reports from today on, and asks twice a day instead of once. A date stays current for a day after it was read, also when a later request fails. A date that Wall Street Horizon has not confirmed is marked as estimated, and the earnings rules use it like a confirmed one.
- A cash sweep you had vetoed could come back when two other proposals changed places in the list, and be sent after a new waiting period. A waiting sweep could start its period again in the same way. What a sweep buys or sells, and its limits, are unchanged.
- An order that changed while Canary was reading the open orders was listed twice, and the premium of an option order counted twice, until the next read.
- In a basket, a leg could be refused with "The broker did not answer the contract lookup in time" while Canary was still saving the reports of the leg before it. The lookup now waits as long as the preview's other reads, five seconds by default.
- If the daemon stopped while it placed a forced reduction, the sale stayed at its first price and no longer followed the market down. It now does so after the restart, never below the worst price set when it was placed.
- After a start before the connection to TWS stood, the first record of the market tape for a new session could be empty or incomplete.
- The source of borrow fees could read as unknown when a portfolio update arrived while the sources were being read.
- A cancel or change of an order entered by hand in TWS that ended after Canary had found the order kept the older text. It now reads "The request ended before the cancel or change was sent."
- The daemon log said at a stop that the last risk capital reading was lost, although it had been saved.

### Engineering notes

- For people who build Canary: `make check-static` runs every check of `make check` but its tests, without the gate lock, and names every failure. No gate starts with less than 20 GB of free disk. The store compatibility check starts the candidate once more after the previous release has run on its store. `make work-compare` reports what macOS counts as written by each build; it stops nothing by that figure yet.

## v5.1.2 — 2026-12-29 20:24 CET

### What's new

- This release could not wait: safety. It closes gaps in which a buy could be left in TWS without its stop, or the outcome of an order could be lost, because Canary stopped at the wrong moment.
- A buy with an attached stop (`canary add preview` with `--stop-price`) is no longer left standing without its stop because you stop, restart or update Canary at the wrong moment. When IBKR refuses the stop, Canary cancels the buy. Before, a daemon that was stopped just then recorded the cancel but did not send it, and the buy stayed in TWS, untransmitted. The daemon now sends the cancel first and waits up to three seconds for that. A cancel that certainly never left is sent again while the same daemon runs. If none could be sent, the order's record says that the buy may still stand in TWS, untransmitted and without its stop; before, it could say that the buy was withdrawn.
- An order that is being sent while the daemon stops keeps its recorded outcome. Before, the outcome could be lost, and an order that then filled while the daemon was down could stay `unknown_reconcile_required` and hold back Canary's own proposals on the same contract and side. The daemon now waits up to two seconds for requests that are still running and refuses new ones.
- Canary also records what became of a request to TWS when the request itself ends too early, because its time ran out or the daemon stops. Before, a cancel or change of an order you entered by hand in TWS could read `uncertain` for good, although TWS had confirmed it or nothing had been sent. An order sent by Canary Desk, a private project, could read `unknown` for good, and Desk could hold back automatic orders behind it. For an order staged in TWS only the log was wrong: it said that the order's number had not been recorded.
- These order fixes are proven against the simulated TWS and have not yet been seen on a live account. Three cases remain. If IBKR refuses the stop only after the daemon has begun to stop, the buy is not cancelled, and Canary cannot cancel it after the next start either: look in TWS and remove it there. If TWS had not answered a cancel or change of a hand-entered order when the request ended, it reads `uncertain`: check `canary orders open` before you repeat it. After a crash an outcome can still be missing; check the open orders then too. Nothing you relied on changed: what Canary sends for an order you confirm is the same.
- Canary writes less to disk. Several records are no longer written again when nothing in them changed: a chart when a read brings no new bar, IBKR's file of borrow fees when the same file is read again, the list of opportunities when only its times moved or you previewed an order. An intraday chart that Canary keeps up to date is saved at most once in 30 minutes for its new bars; you still see each bar as soon as it is read. An orderly stop takes up to three seconds to save what was waiting, so a restart shows the same data. That now includes the last reading of trading halts, of data health and of public economic sources such as the Federal Reserve's calendar, which used to be lost. After a crash the newest bars are missing until the next read brings them again.
- On a Mac, `canary status` shows an amber `Disk writes` row when macOS has reported Canary in the last 24 hours for writing more to disk than it allows a program in a day. macOS files such a report without telling you. The row says when, how fast the allowance was used up and which kind of record Canary saved most. In `--json` it is `disk_writes`.
- Once a day and after each start, the daemon log carries one line about what was saved in the last 24 hours, at any log level. Select it by `event=worklist.daily`; each figure is a field of its own that a program can read. [Troubleshooting](https://osauer.dev/canary/docs/start/troubleshooting.html) shows the format.

### Changed

- When only the figures behind an open alert move, the alert is saved every five minutes and at an orderly stop; before, it was saved at each change. You see the new figures at once, and a new, reopened, escalated or recovered alert is still saved at once.
- Stopping or restarting the daemon can take a few seconds longer while an order or another request is still running.
- You can go back to v5.1.1: the format of the database has not changed.

### Fixed

- While an order was waiting, the Rulebook's alerts could read as uncovered for up to a minute after IBKR reported on the order. They now keep their last verdict. After a fill whose new position has not arrived yet, that verdict can be the one from before the fill until the next evaluation, at most 75 seconds.
- The checks of data health and protection could be recorded as silent for a moment although they had reported on time.
- When a cancel or change of an order entered by hand in TWS ended early, its message was the program's own error text. It now reads "The request ended before anything was sent to TWS." or "The request was sent, but Canary stopped waiting before TWS answered. Check your open orders." A request that ends while Canary is still finding the order in TWS keeps the older text.
- While TWS waited at its login, each attempt to reconnect made Canary judge the rules again and save all alerts again, although nothing had changed.
- When a combination traded by hand in TWS filled, the log showed a warning about a quote that IBKR refuses to give. Canary no longer asks for it; the legs are quoted as before.

### Engineering notes

- For people who build Canary: a release now warns when a minor or major version comes too soon after the last one, and a patch must say in its entry why it could not wait. The vet check fails a direct write of a stored record outside a short list of files; other code saves through one function with a rule for each kind of record. `make work-compare` fails when a build saves more in a closed market than its limits allow, and the release runs it. `make store-compat-check` starts the previous release on the backup that a database upgrade takes, and names the rows an upgrade removes. A case of the regression spine follows code that only moved. The TWS simulator answers requests for 5-minute and 30-minute bars with bars of that size.

## v5.1.1 — 2026-12-28 11:45 CET

### What's new

- A reviewed reduce basket now places all its legs. Before, the fill of the first leg made Canary refuse every later one. A later leg is now checked once more against every limit and IBKR's margin answer, and goes out at exactly the terms you reviewed or not at all. Its result says `"sent_on": "recheck"`.
- The protection of sold calls has no gap after a fill any more. For a moment after an order filled, a sale by hand or in a reduction could sell the shares or the long call that covered a sold call, because the holdings still showed the old quantity. The same could happen after you sold a call in TWS. Canary now refuses such a sale until the holdings show the fill, and says so; try it again then. No order you relied on goes out differently.

### Changed

- Right after a fill, a sale on a stock with sold options, or a reduction of a line you just traded by hand in TWS, can be refused for a moment, also when it would have been harmless.
- The first start after an update from v5.0.0 or earlier also counts the temporary space the upgrade of the database needs. It can ask for more free space than v5.1.0 did, and names the disk that is too small.
- `canary proposals reduce --portfolio` says for a leg that ran out of time that nothing was sent for it.

### Fixed

- Large reduce baskets ran out of time: of 25 legs only some were placed. The whole account's quotes were read again for each leg.
- When a stock had a stop that a reduction could not be linked to, Canary made the stop smaller and then refused the sale. The sale now follows. With two such stops and other orders resting it can still be refused; the message names the stop's new size.
- An account with more than about 35 stock lines got no offer to close an in-the-money option near expiry, and its index puts always counted as protection.
- Regime alerts stopped on a long weekend, because the option gamma reading of the last session counted as too old.
- A day order that IBKR still reported after the close could show as expired that evening.
- Two calendars of the European Central Bank were saved every few minutes although nothing in them had changed.

## v5.1.0 — 2026-12-27 21:20 CET

### What's new

- This release cannot be undone. At its first start Canary changes the format of its database once and removes repeated records from it. After that neither v5.0.0 nor v4.6.4 can open the database. The first start takes longer than usual. Before you update, check that the disk has free space of twice the size of `~/.local/state/ibkr/daemon.db` plus 1 GB, or a little more for a database above 20 GB. With less, the daemon does not start, the database stays as it was, and the daemon log says how much is needed. A checked copy of the upgraded database stays in `~/.local/state/ibkr/backups/`.
- The database is smaller and grows more slowly. On one installation it shrank from 1,022 MB to 584 MB; yours will differ. What goes are repeats: portfolio stress results with the same verdict as the one before in the same hour, their detailed figures included; IBKR's unchanged answers about a waiting order, of which one every five minutes stays; and unchanged instrument details stored again with every daily statement. Every fill, send, change, cancel, error and changed decision stays.
- Canary does less work while nothing happens. With no page open, the app host refreshes about once a minute instead of every five seconds, and statement records are read once per report instead of with every brief. An open page updates as before, and alerts are still checked every minute.
- `canary status --details` ends with a `Saved to disk` list: how often Canary saved each kind of record in the last 24 hours and the last 7 days, beside the orders sent, the fills and the statements read in the same time, and how much of it was saved while the US market was closed. A kind saved thousands of times with no order sent and the market closed is work nothing called for. The list sets no limit and raises no warning. Canary keeps one count an hour for eight days in a small file beside its database; taking a count only reads the database.
- `canary profile cpu` records where the running daemon spends processor time over 30 seconds, and `canary profile heap` what holds its memory. Each writes one file under Canary's state directory, keeps the eight newest and prints the `go tool pprof` command that reads it. A profile holds function names and sizes and no account data.

### Changed

- An order preview or a quote on a newly requested instrument can take up to half a second longer. Canary waits until IBKR has settled whether the price is live, because it can call a line live and correct that a moment later.
- IBKR's unchanged answer about a waiting order is stored every five minutes; before, it was stored about once a minute. A week after an order closes, the daily cleanup keeps the first and the last of each unbroken run of these answers and one a day between, and thins out the movements of a trailing stop's price in the same way. The "Updated" time of an open order can therefore be about five minutes old; its status, fills and changes are still recorded as they arrive.
- Trade proposals that did not change are saved every five minutes; before, they were saved at every refresh, up to twice a minute. A changed row, quantity, holding or blocker, and a new high of a profit trail, is still saved at once. A stop, a restart or an update saves the latest first; only after a crash can the figures beside a proposal be up to five minutes older until the first refresh.
- An account reading that repeats the last one is saved every five minutes instead of every minute. A changed figure is saved as before.
- An Edge or scorecard document that is already stored with the same content is not written again.

### Fixed

- With the market closed, a frozen price could be shown as live and pass the order preview's check for live prices. Canary now waits for IBKR's correction, calls a price of unconfirmed freshness `unknown` and never works out an order price from one. A limit you type yourself still works, and nothing else you relied on changed.
- While the options market was open, Canary offered a loss exit or a profit trail on a single long option and then refused it when you approved it. Both can now be sent. If you pre-authorised `option_loss_exit` or `option_profit_trail`, Canary can now send these sales itself, after the veto window and inside the limits you set; to prevent that, take them out of `pre_authorised` before you update. Exits are off unless you turned them on.
- With a stock in the account, an in-the-money option close to expiry got no offer to close it, and an index put always counted as protection, however large it was. Both are now judged by the whole account. The sale of an index put still always needs your approval.
- The USD/JPY row of the market regime could switch between current and stale all weekend, and each switch was stored as a new decision.
- After a Mac woke from sleep, the app's alerts could wait up to a minute longer for their next check, also with a page open.
- Programs that follow the daemon's changes were told about twice a minute that the account, positions and orders had changed although only the trade proposals had been refreshed.

## v5.0.0 — 2026-12-26 13:00 CET

### What's new

- Version 5 closes gaps in how Canary tracks, limits and explains orders, and uses less memory and disk. Commands, configuration, policy files and stored state stay as they are, and you can go back to v4.6.4. `canary update` stays on version 4: to move, install Canary again the way you first installed it, as [Moving to a new major version](https://osauer.dev/canary/docs/start/updating.html#moving-to-a-new-major-version) describes. The npm launcher moves by itself unless your AI host's configuration names `@osauer/canary-mcp@4`. [Moving from v4 to v5](https://osauer.dev/canary/docs/reference/releases.html#moving-from-v4-to-v5) lists what can affect a script, an AI assistant or a Go program.
- A refused order now says why in a form a program can read. Beside the message there is a reason, such as `preview_token_expired` or `broker_session_changed`, and the list of checks that refused it. The code `trading_disabled` stays.
- With `--json`, a command that could not run leaves one JSON object on standard error: wrong flags, an unknown command and a daemon that cannot be reached included. When a cancel or a change of an order placed in TWS is refused, that is the command's answer: it is printed on standard output with `accepted` false, and the command exits 0. Only `canary app` still reports failures as text. The exit codes are unchanged.
- The daemon uses less memory and writes less to disk. Readers of the order history share it instead of copying it, alert records are saved when an alert changes and otherwise every five minutes, and a start no longer holds the whole decision history in memory. Nothing stored was removed.
- An AI assistant asks for the Model Context Protocol version it speaks, 2025-03-26 or 2025-06-18, and gets it. Tool descriptions say more clearly which of two similar tools to use, and the `desk` profile gets instructions for the tools it has.

### Changed

- An account amount that IBKR did not send is `null` in `canary account --json` and in the MCP tool `canary_account`; it was `0`. A real zero is still `0`.
- MCP tools refuse an argument they do not document and name the ones they accept; before, they ignored it.
- Raising an order you entered in TWS with `canary order tws-modify` must now pass your order limits, the drawdown brake and the mandate, like an order placed through Canary; before, only the quantity was limited. A change that keeps or lowers the value left to fill is not affected.
- In a staging review (`canary_staging_order`), the broker's own words, such as the reason it gives for refusing an order, are now under `untrusted_broker_text`; they were inside `what_if`. Canary's own warnings and the figures stay where they were.
- `canary app devices prune` now asks for confirmation when an AI coding assistant runs it, because it removes paired phones.
- The Go module is `github.com/osauer/canary/v5`. Some declarations in `pkg/ibkr`, `pkg/futu` and the two simulators changed; the page above has the list.
- The daemon no longer answers the RPC method `alerts.status`. No Canary command, MCP tool or app screen used it; a program of your own that called it gets "method not found".

### Fixed

- If IBKR confirmed a change to a working order and then refused it, Canary could show the order as rejected and closed although it was still working. It then left the list of open orders and could not be cancelled from Canary. The order now stays open on its old terms and is shown as `unknown_reconcile_required` until IBKR reports its state.
- Previewing a change to a working order showed the new price and quantity as if they were already in force. The order now keeps its terms until the change is sent.
- An AI assistant that misspelt `review_only` staged the order it was only asked to review. Nothing went to the market, because a staged order waits in TWS until you transmit it. The call is now refused.
- If IBKR sent the look-ahead margin but not the look-ahead excess liquidity, Canary could show a margin cushion of 0% that nobody had measured. It now shows none.
- The stress history recorded a change several hundred times a day although nothing had changed, because two parts of Canary read the rules differently. One part now records it.
- After the computer's clock was set back, even by two minutes, the daemon could refuse to start with "the daemon stays stopped so order safety state cannot roll back", although no order was involved. The cause was a stored currency rate, borrow fee or earnings date from those minutes. Canary now drops such an entry, says in the log how many there were, and asks the source again.
- When a data outage hid a confirmed market stress, the rules could stay on their calm limits although the inputs still working already showed an early warning. Each rule now applies the stricter of its calm and early-warning limits, and stock additions and portfolio plan entries wait, until the market stage can be read again. v4.6.4 has the same fix.
- If canceling an order placed by hand in TWS timed out at the moment it was being sent, every later settings change could hang until the daemon was restarted, a trading freeze included. A send that comes after its timeout is now refused and holds nothing up. v4.6.4 has the same fix.
- An order preview now ends with the broker session it was reviewed on, so a reconnect can no longer let an earlier session's preview token pass (`broker_session_changed`).
- A held bond can now be sold by CUSIP or ISIN, and a pending option exercise that IBKR refused shows IBKR's last error and can be released from the terminal with `canary opportunities reconcile-exercise --confirm-refused`.
- A saved Flex report that fails to parse no longer stops the daemon at start; it is left out and named in `canary status` and the log while performance reporting and Edge read degraded.
- When IBKR's file of borrow fees was behind, Canary downloaded the whole file again every 20 to 30 seconds and wrote about 10 MB to disk each time. It now waits 15 minutes before it asks again. Fees from an old file are still marked as old.
- The Claude Code plugin blocked every shell command in a folder with "canary" in its path when no `canary` program was installed.

### Security

- A web page open in a browser on the machine that runs `canary app` could reach the app's local controls, start a pairing and so pair a device of its own, which could then read your account and, where you have enabled trading, send orders. A page served from another port of the same machine could also act with an existing pairing. This affects every release from v1.7.0 up to v4.6.2; v4.6.3 closes it too. The local controls now answer only requests addressed to `localhost` or the machine's own IP address that do not come from another website's page, and every other route that changes something refuses requests from another site or port. Restart the app after the update with `canary restart --app` and look through your paired devices with `canary app devices`. If one is not yours, stop the app with `canary stop --app`, move its folder (normally `~/.local/state/ibkr/app`) away and start it again: that removes every device and the app's alert settings, and you pair your own phone anew.
- The paper-order methods of the Go library `pkg/ibkr` now check which accounts the connected login holds and send nothing unless all of them are paper accounts and the named one is among them. Before, they relied on the account name the calling program gave and could send a live order, even in a program built without `-tags trading`. Paper accounts are recognised by codes that start with DU; a login that lists any other code, such as an advisor's DF account, is refused. Canary itself checks the connected account separately and was not affected. v4.6.3 has the same check.

## v4.6.4 — 2026-12-26 07:10 CET

### What's new

- This release fixes two faults in Canary's safety rules. If you trade through Canary or rely on its rulebook, update now.

### Fixed

- A trading freeze could hang. If canceling an order placed by hand in TWS timed out at the moment it was being sent, every later settings change waited until the daemon was restarted, the freeze included. The timing has to be very unlucky. A send that comes after its timeout is now refused and holds nothing up. This affects every release since v3.22.2. If a freeze or another setting ever does not return, it was not saved: run `canary restart`, then set it again.
- When a data outage hid a confirmed market stress, the rules could stay on their calm limits although the inputs still working already showed an early warning. Each rule now applies the stricter of its calm and early-warning limits, and stock additions and portfolio plan entries wait, until the market stage can be read again. This affects every release since v3.42.0.

## v4.6.3 — 2026-12-25 07:19 CET

### What's new

- This release closes two security gaps. If you use the paired app (`canary app`), or if your own Go program sends paper orders through `pkg/ibkr`, update now. Restart the app after the update with `canary restart --app`. `canary update` stays on your major version, so from version 3 or older move to version 4.

### Security

- A web page open in a browser on the machine that runs `canary app` could reach the app's local controls, start a pairing and so pair a device of its own, which could then read your account and, where you have enabled trading, send orders. A page served from another port of the same machine could also act with an existing pairing, order actions included. This affects every release since v1.7.0, the first with the app. The local controls now answer only requests addressed to `localhost` or the machine's own IP address that do not come from another website's page, and every other route that changes something refuses requests from another site or port. After the update, look through your paired devices with `canary app devices`. If one is not yours, stop the app with `canary stop --app`, move its folder (normally `~/.local/state/ibkr/app`) away and start it again with `canary restart --app`: that removes every device and the app's alert settings, and you pair your own phone anew. A script that calls these controls itself must use `localhost` or an IP address, not the machine's name, and send any request body as `application/json`.
- The paper-order methods of the Go library `pkg/ibkr` relied on the account name the calling program gave. Connected to a live login, they could send a live order, even in a program built without `-tags trading`. They now check which accounts the login holds and send nothing unless all of them are paper accounts and the named one is among them. Update the module and rebuild your program. Paper accounts are recognised by codes that start with DU; a login that lists any other code, such as an advisor's DF account, is now refused. This affects every release since v1.7.0. Canary's own daemon checks the connected account separately and was not affected.

### Fixed

- With a long record of past trade proposals, the daemon rewrote a temporary file on every read, about 10 MB two or three times a minute in one case. It no longer does. What is stored has not changed.

## v4.6.2 — 2026-12-24 10:15 CET

### What's new

- Canary starts much faster if you have set up IBKR's Flex reports and collected many of them. Every start reads all stored reports before Canary answers, and that step now takes a fraction of the time and needs less memory. What is read from the reports has not changed.

### Fixed

- The daemon's start grew slower with every Flex report it kept, and could take most of a minute with several hundred reports stored.

## v4.6.1 — 2026-12-24 09:10 CET

### What's new

- If another program, or you in TWS, already has a buy order working that would close a short stock position, Canary no longer proposes a second one. This matters if a program of your own trades shorts in the same account as Canary.

### Fixed

- Canary proposed its own buy stop for a short stock position although a buy order placed outside Canary already covered it. Had both filled, you would have bought back too many shares and ended up holding the stock. The stop now waits while such an order covers the short, and also while IBKR's open orders cannot be read. It is offered again within about a minute once the other order is gone. Shares you own were already protected this way; nothing you relied on changed.

## v4.6.0 — 2026-12-24 08:05 CET

### What's new

- Go programs built with `-tags trading` can use the `pkg/ibkr` library to send a day limit short sale of a stock with a buy stop above it. The library does not check that the account is flat, that shares can be borrowed or what they cost. By IBKR's documentation the stop starts only once the sale has filled completely, so a partly filled short has no working stop. This has been tested against the simulator only, not with a live order.
- This release adds no short selling to the `canary` command, the app or the AI assistant tools. They open a short only where your own order limits already allow it, which is off by default.
- The `pkg/ibkr/twssim` simulator now handles futures. It lists the micro index futures MES, MNQ and M2K, needs margin instead of the full price, settles gains into cash at the end of the day, and can expire a contract. Canary's index hedge has been run against it from plan to buy-back; it had never been tested this way before. No hedge has been sent to a live account.
- The simulator also handles short positions, the shares left to borrow, the borrow fee as a figure to read, and margin. It refuses an order that the account's margin cannot carry, and a test can set the margin of one contract. It does not charge borrow fees, interest or dividends.

### Fixed

- If IBKR refused a change to a working order, or its cancellation, Canary could show the order as rejected and closed although it was still working at IBKR. The order now stays open and is shown as `unknown_reconcile_required` until IBKR reports its state. Until then Canary cannot change or cancel it; use TWS if it is urgent.
- If IBKR very quickly answered a new order with an error that does not end it, Canary could show the order as pending. It is now shown as `unknown_reconcile_required`.
- Memory use could jump by gigabytes when a new broker statement arrived, and grew with the number of statements kept. Trades and exchange rates that several statements repeat are now kept in memory once. What is stored has not changed.
- Accounts with a long order history used much more memory than needed, and every full read of that history was slow. Identical order updates are now held in memory once, and each read loads only new ones. What is stored has not changed.
- The `pkg/ibkr` library treated a short sale that was waiting for shares to borrow as rejected, although IBKR could still fill it. It now keeps following the order.

## v4.5.0 — 2026-12-23 20:35 CET

### What's new

- Canary now shows when a company is expected to report if no source gives a current date. Nasdaq refuses automated readers and IBKR's Wall Street Horizon calendar needs a paid subscription; without either, four trading rules could only read unknown (#149). For a US-listed holding without a current date, Canary takes the day the company announced the same quarter last year, adds 52 weeks and shows a window from about two weeks before to at least two weeks after. The window is marked as expected, not announced, and a published date always replaces it. Some companies get none, such as foreign companies without quarterly reports and recent listings.
- An expected date can only warn. It can move rules 6, 7, 8 and 20 from unknown to watch, never to pass or act, and it does not let an option count as protection. An order preview can carry the same warning. No limit changed.
- The past announcements come from SEC filings, in one file on the project website that is rebuilt from Tuesday to Saturday with the previous day's filings. While a holding needs it, Canary downloads the whole file about once a day and looks up your holdings on your own machine, so the request does not say what you hold. `canary rules` and the app show the expected dates; `canary data health` shows how recent the file is.
- `canary mcp --profile desk` offers an AI assistant 14 read-only tools for the account, positions, market, rules, stress, open orders and proposals. It is smaller than the default set and larger than `monitor`, which has two tools.
- An AI assistant can now run up to four read-only Canary tools at the same time; before, they ran one after another. Tools that change something still run one at a time. The list of tools it has to load is about 30% smaller.

### Fixed

- A new Wall Street Horizon subscription could go unnoticed for up to a day. Canary now asks IBKR again every hour.
- The rules and the data health report could show an old earnings error for a holding that no longer reports earnings.
- In the app, open rows closed and the keyboard focus was lost about once a second. Panels are now redrawn only when there is new data. If the connection drops, figures that get old are marked stale as before.
- An alert from rule 20, premium at risk near earnings, had no text, so it could not be sent to the phone and the app would show "Alert unavailable". It now has one. The other earnings alerts say "or may", because the date can be an expected one.
- `canary edge levels --days` stopped with "flag provided but not defined" instead of printing one line per stock and day.
- On the command line, words placed after `--` were still read as options.
- `canary edge levels` could print a result although some of the broker statements behind it could not be read. It now reports the error.
- Columns with amounts in currencies such as the euro or yen were out of line in the terminal.
- With moomoo OpenD, a new holding could stay on slower snapshot prices when two updates ran at the same moment.
- When Canary stopped, background work could still be running while its database closed. It now waits for that work first.

### Security

- The relay behind remote access (`canary app --remote`) let anyone who knew your relay address replace the key your Mac connects with, and so take your Mac's place at that address. The relay now refuses this. The hosted relay already runs the fix, whichever version you use. If you run your own relay, deploy it again.

### Changed

- `canary stress --json` no longer contains `established_alert_projection`, a second copy of the result that Canary no longer used. A script that reads it can use the main fields instead.
- The `npx @osauer/canary-mcp` launcher stops a download larger than 128 MB.
- Go programs can test for a client ID that is already in use with `ibkr.ErrClientIDInUse`.

## v4.4.1 — 2026-12-22 21:23 CET

### What's new

- This release tidies the repository and changes nothing in how Canary works: commands, trading rules, limits, stored data and order checks are the same as in v4.4.0. If you still run an older version and use remote access, update for the security fix in v4.4.0.

### Changed

- The example portfolio for the simulator (`canary-sim -book`) is now `pkg/ibkr/twssim/testdata/example-book.json`; its contents are the same. An unused moomoo OpenD message definition is gone, and three contributor pages and diagrams no longer mention tools that are not in the repository.

## v4.4.0 — 2026-12-22 19:56 CET

### What's new

- You can now see how much room is left before a limit, in JSON output. A rule that reports one measured value shows `remaining_room`, the distance to its next limit (negative once past the last one), and `consumed_pct` where the limit is a maximum. Some rules show it only once a limit is reached. The brief and the risk policy report show the distance to the drawdown warning and block levels, in percentage points and for the block level also in money. Missing or partial readings get no figure. No limit changed.
- The decision scorecard now shows what an option result would look like by luck alone, next to how far the stock moved compared with what the option price implied. The average option result also says how many separate groups of trades its range rests on; with fewer than two, no range is printed.
- Go programs that use `pkg/canary` can be told when something changed with `SubscribeRevisions` instead of polling, and can read market, planning, lending and short-interest data without starting a CLI process. The client can now also change the watchlist and the holding locks. No new call sends an order, but changing holding locks can change which automatic orders are allowed.
- An app or program that reads Canary's live price stream (`display.subscribe`) now also gets the stocks on your saved watchlist. Edits to the list show up without reconnecting. Your holdings come first when IBKR's limit on live prices is reached.

### Fixed

- About one queued order in 64 could not be cancelled or looked up by its ID, because the ID began with a dash and the command line read it as an option; the order stayed queued and could still be sent. New IDs never begin with a dash. This affects every release since v3.14.0. For an order queued before this version, put `--` before the ID or cancel all queued orders. Nothing you relied on changed.
- Earnings dates from IBKR were marked out of date or in conflict with an old Nasdaq date while Nasdaq refused requests. Accounts entitled to IBKR's calendar now keep using its dates, and the refusal is still shown (#149). If IBKR then reports no date for a company, that answer is accepted, so an earnings rule can be assessed where it was unknown. Other accounts still depend on Nasdaq.
- The currency-history download kept retrying an expired Flex token until IBKR refused all Flex requests, even with a new token. It now stops until you restart Canary or start the download yourself. After IBKR's code 1025 (too many failed attempts), automatic Flex requests wait six hours, and the setup and status texts tell you to wait.
- If you froze trading while an order preview was running, the preview could still come back marked ready to submit. It is now refused; ask for it again once trading is no longer frozen. Sending already checked the freeze once more, so such an order was not sent. Nothing you relied on changed.
- After a restart, charts could keep showing the previous session because the lending screen used up IBKR's limit on history requests. While a chart has to wait, the lending screen now makes at most one such request a minute.
- With moomoo OpenD, a stock could stay on slower snapshot prices after a lost connection. It now returns to live prices with the new connection.
- A change of the mandate's status could be missing from the audit journal when another capital entry was written at the same moment. The status itself was always right.
- When another part of the config file had an error, the daemon started without your `[broker]` and `[opend]` settings. They are now kept, and a misspelled key in either section stops the start instead of being ignored.
- Portfolio stress counted an option's days to expiry one short across the spring clock change.

### Security

- With remote access (`canary app --remote`) switched on, anyone who had your relay address could send a request with an altered path and reach controls meant only for the Mac itself, and so pair a phone of their own. This affects every release since v1.8.0, the first with remote access. The app now refuses such requests, and the relay connection no longer follows redirects. If you have used remote access, update, restart the app, then look through your paired phones with `canary app devices`. If one is not yours, stop the app, move its folder (`~/.local/state/ibkr/app`) away and start it again: that removes every phone and the app's alert settings, and you pair your own phone anew. Otherwise paired phones keep working, and pairing by scanning the code is unchanged. The fix is in Canary itself, so a relay you host yourself needs no update for it.
- A feedback report now also hides the names of holdings that the connected broker does not serve.

### Changed

- Option results in the scorecard are measured from one market close to another, for the option and the stock alike: from the close on the entry day to the last close of the period, or the last one before an earlier exit. Part of the reading used to start at the fill price, so earlier option figures are not comparable. Without a statement price for the entry day the result is unknown. After the upgrade the scorecard is rebuilt and shows as incomplete until that finishes.
- The scorecard now prints how many weeks are still ahead before a result can be judged (`weeks_remaining` in JSON). It used to print the whole span, including weeks already counted.

## v4.3.1 — 2026-12-21 13:10 CET

### What's new

- Broker reads interrupted while waiting behind a paused transport during a TWS/Gateway disconnect now report as an unavailable connection (`ErrIBKRUnavailable`) consistently with post-send session drops.
- Build and release checks are consolidated into typed Go subcommands with no `python3` or `jq` dependencies in the Makefile, and the release pipeline now runs fast local lint, docs, and link checks before pushing to the release branch.
- Trading rules, limits, SQLite storage, CLI/MCP surfaces, and broker-safety boundaries behave identically to v4.3.0.

### Fixed

- Outbound requests cancelled when a broker session ends while waiting behind a paused transport (`errOutboundSessionEnded`) now wrap `ErrIBKRUnavailable` so callers handling disconnects classify them consistently; nothing you relied on changed.

### Changed

- Consolidated repeated release guards and version checks in the Makefile, moved plugin/registry/hook/npm manifest lockstep checks into `internal/cmd/release-check`, folded Codex execpolicy verification into `internal/agentconfig`, and added pre-push lint and HTML verification to the release pipeline.

## v4.3.0 — 2026-12-21 10:05 CET

### What's new

- Completed the Phase-2 structural refactor of `internal/daemon`: extracted five focused subpackages (`stateio`, `coreupgrade`, `markettape`, `gammastore`, and `riskcapital`), grouped the remaining 141 flat `daemon.Server` fields into 13 domain runtime structs, and split the three largest catch-all daemon files into focused domain files.
- Trading rules, limits, SQLite storage, CLI/MCP surfaces, and broker-safety boundaries behave identically to v4.2.0.

### Changed

- Extracted `internal/daemon/stateio` to consolidate broker scope identity, private-state atomic file and watermark I/O, strict JSON decoding, opaque SHA-256 identities, fingerprint checks, NY session keys, and corestore market-state CAS helpers across `internal/daemon`, `regimecore`, `alertshadow`, and `earnings`.
- Extracted `internal/daemon/coreupgrade` (schema upgrade, maintenance receipts, space checks), `internal/daemon/markettape` (tape archival, session reading narrative, intraday `market.read` tags), `internal/daemon/gammastore` (Black-Scholes/GEX math and zero-gamma/expiry-grid/OI persistence stores), and `internal/daemon/riskcapital` (peak/drawdown state, mandate capital flow tracking, owner-sleeve stop logic).
- Grouped the remaining 141 flat fields on `daemon.Server` into 13 domain runtime structs in `internal/daemon/server_state.go` (reducing `Server` from 173 to 45 top-level fields) and split `handlers.go`, `proposal_engine.go`, and `server.go` into focused domain files without changing the wire protocol, SQLite schema, or broker-safety invariants.

## v4.2.0 — 2026-12-21 08:35 CET

### What's new

- Hardened the TWS wire client (`pkg/ibkr`) against stale tick-size updates, connection-pointer races during error handling and subscription cleanup, timer leaks on contract-details waits, and inconsistent log severity on timestamped indicative-disclaimer notices.
- Trading rules, limits, SQLite storage, CLI/MCP surfaces, and exported `pkg/ibkr` APIs behave as in v4.1.0.

### Fixed

- `Connector.handleTickSize` could apply late size/volume ticks from a retired request ID onto a newly resubscribed line; it now rejects mismatched `sub.ReqID` ticks under a single lock acquisition, matching `handleTickPrice` and `handleTickString`.
- Timestamped code-2129 indicative-disclaimer notices logged at `INFO` instead of `DEBUG` in `Connection.handleSystemNotificationAtEpoch`; both timestamped and untimestamped paths now share one severity switch.
- `Connector.handleIBKRErrorFrom` read `c.conn` outside `c.mu` when resolving request aliases and `Connector.detachSubscription` read `c.conn` under `c.subMu`; alias resolution now uses the receipt's `origin.connection` with a nil-safe `lookupReqAlias`, and `detachSubscription` reads `c.conn` under `c.mu.RLock()`.
- Contract-details wire waits (`fetchContractDetailsSymbolWire` and `fetchContractDetailsForContractWire`) used `time.After` inside loops and now stop a `time.NewTimer` on exit.

### Changed

- Split `pkg/ibkr/connection.go` and `pkg/ibkr/connector.go` into focused domain files with no exported API changes, deferred `handleTickPrice` tick-name formatting past the option-leg early return, and removed unused `Connection.orderStatus` and dead connector-level position/portfolio handlers.

## v4.1.0 — 2026-12-21 07:30 CET

### What's new

- The Claude Code PreToolUse safety hook now runs inside the compiled `canary` binary (`internal/agentguard`) instead of a 1,562-line Bash parser, and no longer requires `jq` to be installed. The plugin's shell script is now a 70-line fail-closed wrapper that hands inspection to `canary` and refuses to run if an older binary is installed.
- Claude Code and Codex agent permission files (`.codex/rules/canary.rules`, `examples/canary.settings.json`, and `claude-plugin/skills/canary/SKILL.md`) are now generated from the CLI command catalogue so newly added read-only commands and human-only write guards stay in sync across hosts.
- Trading rules, limits, SQLite storage, and order checks behave as in v4.0.3.

### Changed

- The Claude Code PreToolUse safety hook (`claude-plugin/hooks/canary-pre-tool-use.sh`) now delegates command-line inspection, wrapper/shell unwrapping, and broker-status checks to the compiled `canary` binary (`internal/agentguard`), removing the `jq` dependency and cutting the shell wrapper from 1,562 lines to 70 lines.
- Example Claude Code permissions (`examples/canary.settings.json`), the Claude Code skill's `allowed-tools` list (`claude-plugin/skills/canary/SKILL.md`), and the Codex execpolicy rules (`.codex/rules/canary.rules`) are now generated from `internal/cli.Catalog()` by `internal/cmd/docgen/agent-policy` and verified by `make docs-check`. Read-only surfaces such as `canary portfolio`, `canary market`, `canary chains`, `canary setups`, `canary macro`, `canary mandate`, `canary core`, `canary strategy`, `canary strategy-one`, `canary scorecard`, `canary policy check`, `canary recon status|backtest|equity`, `canary staging status`, and `canary app status|devices` are now included in the read allowlists, while human-only writes (`canary policy capital-event|override|reset-drawdown|correct-peak`, `canary recon dismiss`, `canary opportunities reconcile-exercise`, `canary settings set`) are listed explicitly in the Claude Code deny list.
- Internal daemon subsystems (`briefview`, `earnings`, `alertshadow`, and `regimecore`) are now separated into dedicated packages under `internal/daemon/`, and `daemon.Server` groups its domain runtime state and 80 test-only hooks into dedicated sub-structs without changing the daemon wire protocol, SQLite schema, or broker-safety boundaries.

## v4.0.3 — 2026-12-20 21:25 CET

### What's new

- `canary update` now follows GitHub release pagination so installs on older maintained major lines stay discoverable even after more than 100 newer releases have shipped. Current v4 installs still complete the check in one request, and trading, limits and order checks behave as in v4.0.2.

### Fixed

- `canary update` could report no release available for an older maintained major line once more than 100 newer releases pushed that line off the first page of GitHub's releases API; it now follows same-origin `Link` pagination headers up to 10 pages and stops as soon as the installed major is found.

### Changed

- Release validation, publication, and static Pages link checks now run from typed Go tooling (`internal/cmd/release-check` and `tools/docs-html`) rather than standalone shell and Node scripts, and stale documentation images and redundant smoke fixtures were removed.

## v4.0.2 — 2026-12-20 19:35 CET

### What's new

- The documentation site now publishes from one English handbook instead of separate landing pages and translated copies; every retired guide URL redirects to its handbook page. The installed binary, MCP tools, limits and order checks behave as in v4.0.1.

### Changed

- The comparison with IBKR's official MCP connector and the Go TWS API client guide now live inside the handbook (`docs/start/comparison.html` and `docs/internals/go-client.html`), and the six separate landing pages redirect to their handbook equivalents.
- `docs/llms-full.txt`, the Chinese documentation translations, and eight unused redirect pages were removed so public pages are maintained in one place.

## v4.0.1 — 2026-12-20 18:05 CET

### What's new

- This release closes gaps in the checks that keep an AI assistant from changing your Rulebook limits or running a broker command you did not ask for. Update if an assistant has shell access to Canary through Claude Code or Codex. The release changes none of your limits, and no order could get past the daemon's own checks, before this release or after it.

### Security

- `canary rules policy set` and `canary rules policy reset` changed your Rulebook limits for any caller, so an assistant with shell access could loosen a limit. Both now run only from an interactive terminal; run by an assistant, or without a terminal on standard input (a pipe, a scheduled job), they refuse and write nothing. Reading the limits with `canary rules policy` is unchanged. If an assistant has had shell access, compare `canary rules policy` with the limits you set.
- The check that the Claude Code plugin runs before an assistant's shell command could be passed by a broker command with a help word elsewhere on the line, with no spaces around `;` or `&&`, with a backslash or a variable inside a word, with a single-dash flag, with a redirection in the middle of the command, fed through `xargs`, handed to another program as code (`python3 -c`, `sh -c`), or on a very long line. The check now judges each command the shell would run, and where it cannot tell what a line that names Canary would run, it refuses the line unless it can show a read. An assistant's write command must now be the only command on the line, with no variable, environment prefix or wrapper such as `timeout`; such lines passed before and are now refused. Nothing else you relied on changed for orders: the daemon's authorisation, preview, journal and freeze checks applied to every order throughout.

### Changed

- `canary rules policy set` and `canary rules policy reset` run by an assistant or without a terminal are refused with a message that says where to run them. Before, they wrote the policy file.
- The permissions the Claude Code skill and the example settings suggest now allow six `canary rules` read patterns: five exact commands and `canary rules history` with its flags. Before, they allowed every command starting with `canary rules`; if you copied `Bash(canary rules*)` into your own settings, replace it with the list in `examples/canary.settings.json`.
- In a build without broker writes, with `trading.tws_order_control.enabled` on, `canary settings` reports TWS order control as unavailable on a paper account as well as a live one, and `canary orders open` no longer offers to cancel or change orders entered in TWS. Before, paper read as available although that build cannot send the request.
- A release on an older version line no longer becomes GitHub's latest release, and publishes to npm under `latest-v<major>` so that `latest` stays on the newest line.

### Fixed

- `canary data health` could show credit or funding as current while one of the two series behind the row had gone more than a day without an answer; the row now reports the worse of the two. Outside trading hours it now also reports when Cboe refuses the VIX3M close.
- A "refresh blocked" warning for proposals or opportunities could be logged after the refresh had already recovered.
- `canary update` could offer a release candidate that GitHub did not mark as a prerelease; a version with a prerelease suffix is now never offered.
- The npm launcher failed to start when its cache held a broken link; it now repairs the cache.
- `Connection.Connect` in `pkg/ibkr` panicked on a nil context; it now treats one as `context.Background`.
- The Go documentation for `pkg/canary` shows the value of each constant instead of a reference to another package.
- The MCP server card described most tools with out-of-date text; it now carries the descriptions the server itself gives.
- The command on the releases page that rewrites a Go program's imports from v3 to v4 failed on file names with spaces and could treat the start of one file as part of the previous file's import block.
- Public pages were out of date: the Go page said to import the root package and now names `github.com/osauer/canary/v4/pkg/canary`; `canary update` was said to follow the latest tag and stays on your installed major version; the Claude Desktop bundle was called signed; order staging did not say it needs TWS; and the description of IBKR's hosted connector now covers its order drafting and Autonomous Trading mode.

## v4.0.0 — 2026-12-20 11:10 CET

### What's new

- v4 moves its Go module to `github.com/osauer/canary/v4` and the Go client for the daemon to `pkg/canary`. If you use the CLI, the MCP server, the app or the Claude Code plugin, nothing changes in how you use them; `canary update` stays on the installed major version, so follow [Moving to a new major version](https://osauer.dev/canary/docs/start/updating.html#moving-to-a-new-major-version) to install v4. State migrations only go forward, so there is no way back to v3 afterwards. If a Go program of yours imports Canary, [Moving a Go program from v3 to v4](https://osauer.dev/canary/docs/reference/releases.html#moving-a-go-program-from-v3-to-v4) lists every import that moves and gives a command that rewrites them.
- v3 and v2 keep receiving safety, security, data-loss and broker-compatibility fixes.
- Your limits did not change, and no MCP tool can do more than before; the Claude Code plugin now blocks a few more broker commands (see Changed).

### Changed

- The Go module path is `github.com/osauer/canary/v4`. The daemon client is `pkg/canary`, its wire types `pkg/canaryrpc` and its test server `pkg/canarytest`; every exported name keeps its package name, so only import paths change. In the test simulators for Interactive Brokers' Trader Workstation (TWS) and Futu's OpenD (`pkg/ibkr/twssim`, `pkg/futu/futusim`), four declarations take types of their own: `twssim.CalendarMarkets` returns `map[string]string`, and `futusim.Options.ProgramStatus`, `futusim.Server.SetProgramStatus` and `futusim.Server.PushGatewayEvent` take `futusim.ProgramStatus` and `futusim.GatewayEvent`. The values are the same, but code that calls a method of the old types, such as `String`, must change, and `%v` prints the number where v3 printed the name.
- The Claude Code plugin's safety check now checks cancelling or changing an order entered in TWS (`canary order tws-cancel`, `canary order tws-modify`) like every other broker write, and refuses a staging command inside a chained shell command. Spellings that put a flag before the verb, such as `canary order --json place`, are checked the same way.
- Error messages, the `canary policy` help, two MCP tool descriptions and the reasons given for automatic sales no longer contain internal notes; the error for a retired `drawdown.block_enforcement` class now says the class "is retired".
- Keys the daemon adds to a policy file when it starts are commented `Canary's default` (`[order_limits]`) or `Canary's mandate default` (`[mandate]` tables) instead of a dated note. Files you already have keep their comments.
- The comparison with IBKR's own MCP connector now describes its Autonomous Trading mode, in which eligible accounts let the assistant place orders itself with cash set aside for it.

### Fixed

- A log kept at warning level showed when proposals, opportunities or a public macro source began failing to refresh but never when they recovered; the recovery is now logged at the same level as the failures.


---

Earlier releases (`v1.0.0` through `v3.57.1`) are archived in [docs/reference/changelog-archive.md](docs/reference/changelog-archive.md).
