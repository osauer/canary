# Changelog

All notable changes to this project are documented here. The project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html), and release entries follow [Keep a Changelog](https://keepachangelog.com/en/1.1.0/) categories (Added / Changed / Deprecated / Removed / Fixed / Security).

## v5.0.0 — 2026-12-24 13:30 CET

### What's new

- Version 5 closes gaps in how Canary tracks, limits and explains orders, and uses less memory and disk. Commands, configuration, policy files and stored state stay as they are, and you can go back to v4.6.2. [Moving from v4 to v5](https://osauer.dev/canary/docs/reference/releases.html#moving-from-v4-to-v5) lists what can affect a script, an AI assistant or a Go program.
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
- When a data outage hid a confirmed market stress, the rules could stay on their calm limits although the inputs still working already showed an early warning. Each rule now applies the stricter of its calm and early-warning limits, and stock additions and portfolio plan entries wait, until the market stage can be read again.
- If canceling an order placed by hand in TWS timed out at the moment it was being sent, every later settings change could hang until the daemon was restarted, a trading freeze included. A send that comes after its timeout is now refused and holds nothing up.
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

## v3.57.1 — 2026-12-19 17:50 CET

### What's new

- Canary now says so when a public source behind the market regime stops answering, and asks that source less often while it refuses. Since 19 December 2026 FRED has refused the download Canary reads credit spreads from, and `canary data health` went on showing the row as current. Your limits and what an assistant can do did not change.

### Fixed

- A public source that refuses one of the regime's official daily series (credit spreads from FRED, funding rates from the Federal Reserve and the U.S. Treasury, VVIX from Cboe) is asked again after 15 minutes, then at doubling intervals up to four hours; its first answer restores the normal schedule, and a daemon restart keeps the wait. Before, every regime refresh asked again, about 14 times an hour for each series.
- `canary data health` names the refusal on the credit, funding and VVIX rows and gives the time of the last answer. After a day without an answer the row counts as a source concern in `canary status`. Before, the row was judged by the age of its values alone and read current while every read failed.
- A connection to TWS or IB Gateway whose connect deadline ended during the last steps of the handshake could hand back a session that was already closed; the next read then reconnected. The attempt now either fails with the deadline's error or keeps the session.

## v3.57.0 — 2026-12-19 09:47 CET

### What's new

- Canary now shows when earnings dates stop refreshing. `canary data health` lists earnings dates as a source, and `canary status` reads ATTENTION once Nasdaq, the source of these dates, has not answered for more than a day. Nasdaq has refused Canary's requests since 17 December 2026, so expect that status after updating, until Nasdaq answers again; the dates Canary already holds stay in use (#149).
- `canary update` and the app's footer now say when a newer major version exists and link to the guide for moving to it. An update still stays on the installed major version.
- Your limits and what an assistant can do did not change.

### Added

- An "Earnings dates" row in `canary data health`: current while the last answer is under a day old, flagged as a source concern once it is older (#149).
- "Moving to a new major version" on the Updating page, which the new update notices link to.
- A self-contained copy of the Claude Code plugin in the repository's `claude-plugin/` folder, with a README that lists every network connection the plugin makes.

### Changed

- Canary doubles its wait after each refused earnings-date request, from 15 minutes to a 4-hour cap, and returns to the daily refresh on the first answer. Before, it asked every 15 minutes for as long as the source refused (#149).
- When the installed major version no longer appears among GitHub's newest releases, `canary update` says so and names the newer major version. It replaces "could not reach GitHub releases API", which was wrong.
- The MCP tools that are not read-only (`canary_staging_order`, `canary_staging`, `canary_reporting_setup`) now state that they are not destructive. Before, they stated nothing, which the MCP specification has a host read as destructive.
- The plugin's messages for a missing or older binary link to the Install and Updating pages. They replace a command that piped the install script into a shell.

## v3.56.1 — 2026-12-18 19:30 CET

### What's new

- Canary's entry in the MCP Registry now names Interactive Brokers in its title, so directories that list servers from the registry show it to people searching for IBKR. The installed binary behaves as in v3.56.0; your limits and what an assistant can do did not change.

### Changed

- The MCP Registry title is now "Canary IBKR MCP", and its description lists the readings Canary offers beyond account access. It replaces "Canary MCP", which named no broker.
- The `pkg/ibkr/twssim` simulator for Go library users now runs on a clock a test can advance, checks the orders it receives, works stop orders and can answer a cancel badly on cue. Before, a test had to wait real minutes and every order and cancel was simply accepted.

## v3.56.0 — 2026-12-17 17:46 CET

### What's new

- Any MCP host with Node 20 or newer can now start Canary's MCP server from one configuration entry, `npx -y @osauer/canary-mcp`, with no separate install. It fetches the standard binary of its own release, checks the release signature and checksum, and never installs the trading binary.
- You can try Canary without a broker login. With the Go toolchain and a clone of the repository, `go run ./cmd/canary-sim demo` tours the CLI against a simulated broker; every figure it shows is invented.
- In the trading build, Canary no longer changes its own stop on a holding before the sale beside it is ready to send, and it now refuses such a sale when the broker's open orders cannot be read.
- Your limits and what an assistant can do did not change.

### Added

- `@osauer/canary-mcp` on npm, for macOS, Linux and WSL. It runs only Canary's MCP server; add `--profile monitor` for the entry that offers just `canary_brief` and `canary_status`.
- `go run ./cmd/canary-sim demo`, `... exec <command>` and `... mcp` run the CLI or an MCP server against a simulated broker with an invented account, without touching your configuration or state. The simulator needs the Go toolchain and is not part of the installed binary.
- Runnable examples for the Go `pkg/ibkr` connector and its simulator, shown on pkg.go.dev.

### Fixed

- In the trading build, selling shares that Canary protects with its own stop could shrink or cancel that stop before the sale was ready to send, so a sale that then failed left the holding with a smaller stop or none. Canary now leaves the stop alone until the sale has its broker order ID, refuses the sale when open orders cannot be read, and names the changed stop if a sale still fails afterwards; nothing you relied on changed for a sale that goes through.

## v3.55.2 — 2026-12-17 07:41 CET

### What's new

- Two fixes: an unreadable Rulebook policy file no longer lets option buys through on built-in limits, and a slow contract answer from the broker is filed under the symbol you asked for. What an assistant can do did not change.

### Fixed

- When the Rulebook policy file could not be read at daemon start, option buys were judged against Canary's built-in premium limits while the status said the previous policy stayed in force. Option buys are now refused until the file reads, and the policy status names the built-in limits as the ones in force.
- A contract answer that IBKR returned after Canary's wait had ended was cached under IBKR's own symbol, which for a currency pair is its base currency. It is now cached under the symbol requested, so it cannot answer a later lookup of a share with that ticker.
- Registry publication after a release retries a network call that never reached the server; a single timeout failed the v3.55.1 publication until it was re-run.

## v3.55.1 — 2026-12-16 14:48 CET

### What's new

- Five fixes for staged orders, share cover on pending sold calls, and live option-chain reads introduced in v3.55.0. Your limits and what an assistant can do did not change.

### Fixed

- Currency-leveling plans treated cash committed by staged purchases waiting in TWS as free; they now count it as committed and make no plan while the staged-order record cannot be read.
- `canary reduce` and stock trailing-stop proposals could sell or stop out shares needed to cover a call being sold by a working or waiting staged order; they now reserve those shares.
- A staged purchase whose quantity, price, order type, time in force, outside-RTH setting, or algorithm was edited in TWS—or transmitted on a later day—no longer reuses its original review's commission bound in `canary add` and `canary_add`.
- `canary staging`, its daily and waiting caps, and `canary staging clear` now count and clear only the active account's lines instead of mixing paper and live sessions.
- Repeated `canary_chains_live` reads on an expiry IBKR already listed no longer re-query the full expiry contract list when a requested strike is absent.

## v3.55.0 — 2026-12-16 06:52 CET

### What's new

- Your assistant can now take an option idea from a name to an order waiting in TWS. It can find the listing, list the expiries, read the chain with premiums and Greeks, and stage one call or put as a limit order for the day. As with a staged stock order, nothing reaches the market until you press Transmit on the line in TWS.
- Orders that wait in TWS now count against your limits the way working orders do, so several waiting orders cannot each pass a limit that they exceed together.

### Added

- MCP tool `canary_add_search`: finds stock and ETF listings by symbol or company name, at most 12, with the contract id, currency and exchange the other tools take. The command `canary add search` has done this since v3.45.0.
- MCP tool `canary_chains_expiries`: lists the option expiries of one underlying, the nearest 12 with at-the-money implied volatility and the one-sigma implied move.
- MCP tool `canary_chains_live`: reads one expiry's strikes, up to 15 either side of the spot or of a strike you name, with bid, ask, last, implied volatility, delta, gamma, theta, vega, open interest, volume and the contract id. A value IBKR did not send is empty, never zero. A read opens up to 32 option quotes at once and never takes the last 20 of IBKR's market-data lines; while those are in use it is refused with "try again in a moment".
- `canary_staging_order` and `canary staging order` stage a single option contract. On the command line: `canary staging order buy|sell SYMBOL QTY --limit PRICE --expiry YYYY-MM-DD --strike K --right C|P [--class CLASS]`. The quantity is contracts and the limit is the premium per share; the review states the total premium, the exact contract IBKR resolved and whether the order opens or closes a position.
- `canary staging` shows the contract of each staged option.

### Changed

- One staged order per underlying waits at a time: a stock order and an option on the same name exclude each other. Before, the rule read "per instrument" and only stocks could be staged. The refusal names the order that waits.
- While a staged order waits in TWS, an order you place yourself or through an assistant on the same stock, or on an option on it, is refused until you transmit or delete the waiting line. Cancelling an order, or making a working order smaller, is never held back. Before, the two were checked separately, and two sales of one holding could together open a short position your policy forbids. `canary reduce` and `canary strategies` are held back the same way; Canary's own protective orders and budget cuts are not.
- A staged option that would be sold to open is refused unless `allow_option_sell_to_open` in `[order_limits]` of `risk-policy.toml` allows it, the same rule as for an order placed in a trading build. Spreads, rolls, stops, bonds and changes to an order still cannot be staged.
- A staged purchase that waits in TWS counts as committed: an option's premium against your premium limits, a stock purchase against free cash and the limit on stock as a share of the account. Your limits themselves did not change.
- A staged purchase you have transmitted counts in `canary add` and `canary_add` with the commission bound from its review, so further additions can still be sized while it works.
- If Canary cannot read its record of staged orders, it now also refuses an option purchase and holds a stock addition, because what waits in TWS is unknown. Before, it refused staging only.

### Fixed

- A put bought while a staged sale of the same shares waited in TWS could still count as protecting those shares, which exempted it from your premium limits. Orders that wait in TWS are now counted in that check.
- A sale of shares was not refused when it took the cover from a sold call that was still working and not yet a position in the account.
- Cash sweep plans treated the cash of a staged purchase waiting in TWS as free. They now count it as committed, and make no plan while the record of staged orders cannot be read.
- A line staged on one account blocked staging the same stock on another account for up to 24 hours, for example after switching from a paper to a live session.
- A staged stock purchase was refused at the last step with "Add modification needs a new review" when `risk-policy.toml` uses the stock-entry admission contract. It is staged now.
- `canary add search` was missing from the command reference and from `canary add --help`'s usage line.

### Engineering notes

- Rollback to v3.54.1: that version starts on the staged-order record this one writes, but drops the option details at its first write. A waiting staged option then reads as a stock order on its underlying and its premium is no longer counted. Transmit or delete waiting staged options before rolling back.
- Proven on a paper account on 2026-12-16: a staged option reviewed, staged, transmitted in TWS and followed to Submitted, and a staged line discarded in TWS. IBKR rejects a limit that is not on the contract's price increment at the review, so no such line is staged. Not yet proven: a staged option on a live account. The refusal of a placed order beside a waiting staged one is proven against the simulated TWS only. The speed of the chain read is measured on the next regular US session.

## v3.54.1 — 2026-12-15 19:30 CET

### What's new

- Canary's entry in the MCP registry and its Claude Desktop extension no longer call it read-only. Since v3.54.0 an assistant can stage an order in TWS for you to send, and both listings now say so.

### Fixed

- The MCP registry description and the Claude Desktop extension's description in v3.54.0 still said "read-only" and "no broker-write tools", although that version lets an assistant stage an order in TWS. Both now say that it can stage one for you to transmit and has no tool that sends, changes or cancels an order. Nothing in the program changed.

### Added

- The homepage and the MCP server page show the Homebrew install line, `brew install osauer/tap/canary`.

## v3.54.0 — 2026-12-15 18:55 CET

### What's new

- Your assistant can now prepare an order for you in TWS. It stages a stock or ETF limit order as a line in TWS that is not sent (TWS calls it untransmitted), after Canary has checked it against your limits and IBKR has evaluated it. Nothing reaches the market until you press Transmit on that line in TWS, and you can delete it there instead.
- Staging is switched on after this update, in the standard version too. It works only while `Read-Only API` is unticked in TWS; while that box is ticked nothing can be staged. `canary staging off` in a terminal switches staging off for good: later updates leave it off, and the assistant's tool cannot switch it back on.
- A new page compares Canary with IBKR's own MCP connector, row by row.

### Added

- `canary staging order buy|sell SYMBOL QTY --limit PRICE` and the MCP tool `canary_staging_order` stage one order shape: a stock or ETF, at a limit price, for the day, in regular trading hours. `--review` and `review_only` show Canary's review and stage nothing.
- `canary staging` shows the switch, the account staging is tied to, the caps, and every staged order with what IBKR last reported: waiting, transmitted, filled or ended. Once you transmit an order, `canary orders` lists it as an open order while it works.
- `canary staging on` and `canary staging off` switch staging, and so does the MCP tool `canary_staging`. Switching off removes no line that already waits in TWS. `canary staging clear`, in a terminal only, stops counting waiting lines you deleted in TWS.
- Two caps in `[order_limits]` of `risk-policy.toml`: `max_staged_waiting` (5) and `max_staged_per_day` (20), each counted over 24 hours. One order per instrument waits at a time.
- Staging needs TWS with Global Configuration → API → Settings → `Read-Only API` unticked. Canary refuses to stage while it is ticked. It also refuses through IB Gateway, which has no order window, and through OpenD.
- A staged purchase is checked against your risk capital, the amount you declared in `risk-policy.toml` as what you put at risk. It is refused while the loss limit on that amount is reached or cannot be checked. If you never declared one, the purchase is staged and Canary's review warns that no loss limit was checked. A sale that reduces a holding is never held back by this.
- A page comparing Canary with IBKR's official MCP connector, with a Markdown version for assistants. The pages on connecting Claude, the MCP server and the Go client have Markdown versions too.
- Homebrew installs the standard version: `brew install osauer/tap/canary`.

### Changed

- The website and the plugin listing no longer describe Canary's assistant tools as read-only, because an assistant can now stage an order. They say instead that no MCP tool sends, changes or cancels an order in any build.
- Three MCP tools are not marked read-only: `canary_staging_order`, `canary_staging` and, as before, `canary_reporting_setup`.

### Security

- Staging gives an assistant one write to your broker session that it did not have: an order line in TWS that is not sent. An assistant misled by text it has read can stage orders, up to the two caps and one per instrument. It can switch staging off, and back on only if it was the one that switched it off. Its tools cannot transmit, change or cancel an order or change the caps. If you do not want staging, run `canary staging off` in a terminal after updating.
- You are the control. TWS shows the staged order but not Canary's review or its warnings, so read each line before you press Transmit. Canary cannot see or remove a waiting line. One you neither transmit nor delete stays in TWS, stops counting against the caps after 24 hours, and still works at its limit if you transmit it on a later day. Delete the lines you do not want.
- Unticking `Read-Only API` in TWS lets every program connected to the TWS API on your computer send orders, not only Canary. With the standard version, leave it ticked if you do not use staging: Canary then stages nothing and everything else works as before. The trading version already needs it unticked.
- The terminal-only steps (`canary staging on` after your own off, `canary staging clear`, moving the account tie) are a safety interlock, not a security boundary: a program that runs commands as you with a terminal of its own can do what you can.
- Staging is tied to one account: the one in `config.toml`, or else the one TWS was logged in to when the first order was staged. While TWS is logged in to another account, staging is refused. Only `canary staging on` in a terminal moves the tie.
- The order paths of the trading version are unchanged: placing, changing and cancelling pass the same gates as before. A staging review cannot be used to place an order, and a placing review cannot stage one.
- The first start after the update adds the two cap keys to `risk-policy.toml` and keeps the previous file in the same folder as `risk-policy.toml.bak-<version>-<time>`. v3.53.3 and earlier reject a policy file that holds those keys: before going back to an older version, copy that backup over `risk-policy.toml`.
- A staged order has not been tried on a live account before this release. It was driven on an IBKR paper account in TWS, from staging through Transmit to a cancel.

## v3.53.3 — 2026-12-14 09:36 CET

### What's new

- Previewing or preparing an order no longer waits several seconds on cash and currency rows it does not need.

### Fixed

- A preview or preparation of a proposal waited 3 to 11 seconds because Canary first recomputed the cash-sweep and currency-leveling rows. Preparing any other row now keeps those rows as the last refresh served them. A submit still rebuilds everything first; nothing you relied on changed.
- Every proposal refresh fetched the German issuer's factsheet again for each listed EUR bill, which cost about 3 seconds, and about 10 seconds on every refresh while the issuer's site did not answer. A factsheet is now read once a day and a failed read is retried after 15 minutes. Bill dates and order checks are unchanged.

## v3.53.2 — 2026-12-13 18:24 CET

### What's new

- Statement times are read on IBKR's own clock, so a statement no longer looks four or five hours older than it is.

### Added

- A documentation page on using Canary's Go client for the Interactive Brokers TWS API.

### Fixed

- IBKR writes a statement's generation time in New York time without saying so, and Canary read it as UTC. `canary recon show` therefore showed the statement four or five hours early, the report-age limit counted from that earlier time, and an exercise could wait for a later statement although the one that proved it had arrived. The time is now read as New York time wherever it meets a clock. No money figure changes; the reconciliation report id changes once.

## v3.53.1 — 2026-12-13 15:49 CET

### What's new

- One fix for a book that holds the same symbol on two stock lines, such as a dual listing, with sold calls over it.

### Fixed

- With one symbol held on two stock lines under sold calls, each line counted the other's shares as the cover, so the proposed stops and reduce could together sell shares the calls needed. Each line now keeps the full number of shares the options need, up to its own size; a book with one line per symbol is unchanged.

## v3.53.0 — 2026-12-13 15:08 CET

### What's new

- Connecting IBKR statements now happens on a page in your browser, and from Claude Desktop without a terminal at all. `canary setup reporting` opens the page, served only on this machine (`127.0.0.1`): it gives you the text to paste into IBKR's query builder, takes the Query ID and the Flex token, tests them against IBKR and tells you what to fix when the report is not usable. In Claude Desktop, ask "Set up Canary broker reporting" and the new `canary_reporting_setup` tool opens the same page; the token never passes through the chat. Over SSH, on a machine without a display, or with `--terminal`, the wizard runs in the terminal as before.
- After setup Canary fetches the first statement at once instead of waiting for the next morning. Until statements are connected, `canary status` now reports broker statements as `Not set up · run canary setup reporting` instead of `Action required`.

### Added

- `canary reporting status` and `canary_reporting` list the optional statement sections (cash report, interest tiers, stock lending and others) and whether your query returns each. A missing optional section never blocks setup.
- When a negative cash balance comes from a trade that has not settled, `canary account` says the loan is not charged yet and names the day interest starts; `--json` carries that day as `charged_from` on the debit side.

### Changed

- One MCP tool is no longer a pure read: `canary_reporting_setup` takes no input and opens the local setup page. Until now every MCP tool was read-only; as before, none can preview or send an order or change a limit.
- The automatic FX backfill asks IBKR again only for days that have no report or that a newer report can repair. Before, it asked at every daemon start for days whose report it had already read and could not use. `canary reporting fx --backfill` still retries those.

### Fixed

- A manual statement refresh could turn a current statement status into a half-hourly retry that said the daily report was not published yet, when IBKR had only re-sent the report Canary already held.
- With several hundred retained statements the daemon stayed above one CPU core for ten minutes or more after a restart, and one new report held up other writes for about 14 seconds; the restart load is gone and the hold is about a second.
- The paired app's reconciliation alerts told you to edit the config file by hand. They now point to `canary setup reporting`.
- The permission template `settings/canary.settings.json` lacked the read commands `canary reporting status`, `performance` and `costs`.

## v3.52.2 — 2026-12-12 16:58 CET

### What's new

- Three faults are fixed: a broker session that could no longer send, a quote read that could cancel a price stream in use, and stock stops proposed from night-session quotes.

### Fixed

- When the Gateway did not take a send within the time limit, the daemon kept the broker session although nothing more could be sent on it, and requests failed until the session was restarted. The session now ends and the daemon reconnects. How a failed order send is reported did not change; nothing you relied on changed.
- A one-off quote read could cancel a live price stream that another reader was still using, when the two arrived at the same moment. The stream is now kept for as long as anyone uses it.
- A trailing stop on a US-listed stock or ETF was still proposed from the thin quotes of the US night session. Such a row is now shown blocked during the night session and says why; it returns in extended and regular hours.

## v3.52.1 — 2026-12-12 07:30 CET

### What's new

- The files that ship beside the program were checked against today's commands and corrected: the privacy statement, the example prompts, the trading config template and the permission template for Claude Code. No behaviour of the daemon, the CLI or the MCP server changed.

### Fixed

- The permission template `settings/canary.settings.json` allowed every command starting with `canary rules`, which also covered `canary rules policy set` and `reset`. Both are now denied in the template, and ten read commands it lacked are allowed. If you copied the template, copy it again.
- `PRIVACY.md` did not mention the OpenD connection, the bond lookups at TreasuryDirect and OpenFIGI, the FINRA short-interest file, who runs the default remote relay, or the launchd agent file on macOS. It now does, and it stops the daemon with `canary stop`.
- The two example prompts asked for fields the brief no longer has and said that regime, stress and calendar had no tools.
- `examples/config.toml.trading` listed six of the nine order-limit keys and named a paper smoke test that no longer exists.
- Two English start pages were missing from the site map, and an old address redirected twice.

### Removed

- Four diagram PNGs that no page used; the pages embed the SVGs. An unused search-engine key file was removed from the site.

## v3.52.0 — 2026-12-11 21:15 CET

### What's new

- The daemon writes far less to its store. A document whose content has not changed is no longer written again: market data, the contract cache, borrow inventory, proposals and opportunities. Unchanged exchange rates are saved every 30 minutes and unchanged trading halts every 15. The data-health clocks are saved at most every ten minutes and the equity reading behind the drawdown brake at most once a minute; every change the brake acts on is still saved at once. After a crash the last equity reading can be up to a minute old and a feed's last-success time up to ten minutes old.
- Reduce, the portfolio reduce and the stock stop leave the shares that cover an option you have sold, also when the options on a name have different contract sizes. Protection armed on a full position is refused when it would sell such shares; protection already armed is left as it is.
- Once a day the daemon removes stored proposals that were never acted on and used preview tokens, both older than 30 days. The record of what Canary observed and decided, the order history and the option-chain history are never pruned. Nothing is removed when the machine's clock is far ahead of everything stored.

### Changed

- The first start of this version upgrades the store and keeps a backup of it from before the upgrade. v3.51.0 and earlier refuse the upgraded store, and there is no supported way back to them.
- A change to an order placed by hand in TWS and marked for outside regular hours is refused at night, on weekends and on holidays, as a new order of that kind already is. Until now the change was sent. A cancel is still allowed.
- While US options are closed the drawdown peak and the mandate's high-water mark no longer rise, because option marks are stale then; the drawdown brake itself still works around the clock. Proposals that size an option listed in the US wait for US options hours; an option on a non-US exchange is not held back.
- With the option budget on the Rulebook basis, it counts a debit spread at what it can lose, not at the premium of its long leg, and counts protection puts in the total without ever proposing to sell them. Until now each long leg counted in full and protection puts were left out.
- A long put now counts in the mandate's test of a sharp rise. A put on one of the Rulebook's hedge symbols does not, held or in an order you are previewing. A debit spread without a mark counts at its cost in the mandate's loss measure.
- A sale that would uncover an option you have sold is refused also when an order already working has used up the cover. Until now such a second sale passed.
- The long-option rule reads unknown, no longer passing, when a long option cannot be measured, and the currency exposure rule reads unknown, no longer zero, for a currency that holds only options and has no net-liquidation figure from the broker. A trailing stop's size is no longer understated against the order cap, and a change to a trailing stop's stop price passes the same check as a new stop.
- After five historical-data pacing errors in quick succession, history requests pause for ten seconds; nothing else is held. A history request the broker has answered as unavailable or not entitled is not asked again at once.

### Fixed

- A send to the broker whose caller gave up at the last moment could leave the trading-settings lock held, and the next settings change, a freeze included, then waited forever. Such a send is now refused before anything is written.
- A contract the broker had replaced with a new identity came back from the cache after each reconnect and was rejected again. The replacement is now kept.
- After a restart the cash sweep still holds a new bill purchase while a bill sale from the previous business day has not settled.
- A stock outside the US was judged on US night hours when its own exchange's hours were not yet known. It is now checked again once the listing is resolved.
- A crash at the wrong moment while the store's watermark was written could leave it unreadable, and the daemon then refused to start. The watermark is now safely on disk before it replaces the old one.
- `canary restart` no longer waits 25 seconds when the Gateway refuses the connection outright.
- The file of carried open interest behind the gamma read grew every trading day with expired contracts; it now keeps only what a read would use.

### Security

- Canary is built with Go 1.27.5, which fixes six standard-library vulnerabilities in 1.27.4 (GO-2026-7037, GO-2026-7038, GO-2026-7039, GO-2026-7049, GO-2026-7051, GO-2026-7052). The tool that packs the Claude Desktop bundle uses node-forge 1.4.4.

## v3.51.0 — 2026-12-07 00:06 CET

### What's new

- A stop Canary proposes on a stock is sized on the shares that cover no option you have sold. With 300 shares and one call sold against them the stop is for 200; sold on a trigger, the other 100 would leave the call uncovered. When every share covers a sold call the row is shown blocked and says why. A stop already working at the broker is left as it is.
- The rule that keeps a short option covered counts the orders already working on the same name. With a sale of the shares resting at the broker, the long call beside them is the only cover left, and a hand-placed sale of it is refused; the refusal says it counted the working orders. An order that would add cover is never counted before it fills.

### Changed

- A long option now offsets a short option of the same name only when the short one expires no later. A long put or call that expires first leaves the short one standing alone afterwards, so issuer concentration, the rules built on it and the size `canary add` suggests no longer treat such a pair as hedged. Until now any long option that passed the minimum-days test was set against every short option of the name. A name that holds no such pair reads exactly as before.
- An order on a line the broker quotes in a fraction of its currency (a London share, quoted in pence) is refused, and so is one on a line whose price unit the broker did not state. Until now a limit meant in pounds was sent as it was on a line quoted in pence. Canary does not convert such prices yet.
- A protective stop that would take the cover from a short option no longer passes the order notional cap. Shrinking a stop that is already working is never held back.

### Fixed

- After a daemon restart, or one unreadable market snapshot, during confirmed market stress, the stress alert was closed as recovered and sent again a moment later. It now stays open and is not sent twice.
- A book whose base currency is not the euro, and a strategy signal line measured in another currency, asked the broker for some exchange-rate histories the wrong way round (USD.EUR for EUR.USD); the series never arrived, the mandate stayed unknown and the strategy entry was held. A euro-base book's mandate was not affected.
- The currency exposure rule read 0% and passed when the broker had sent cash or stock in a currency but no net liquidation for it. It now reads unknown.
- A partial fill of one leg of a combination order could give the order that leg's contract, mark it filled before it was, or leave it open to a change the broker would refuse; a resting combination close was flagged for reconciliation although its legs were held. Nothing was sent or changed at the broker by this.

## v3.50.2 — 2026-12-06 19:29 CET

### What's new

- The rule that keeps a short option covered now also holds for an order you queue for the open.

### Fixed

- A sale you wrote while the market was closed, and queued for the open, was sent even when it took the cover from a short option; v3.50.1 refused the same sale only when placed during the session. The queue now refuses it when you queue it and checks it again when it is sent. A stop or an exit plan you armed is not held back by this rule; nothing else you relied on changed.

## v3.50.1 — 2026-12-06 18:20 CET

### What's new

- A single order you place yourself can no longer leave a short option without its cover.

### Changed

- A single order you preview and place yourself is refused when it would take the cover from a short option: selling the long leg of a spread on its own, or closing the stock that covers a call or put you are short. The refusal is `uncovered_short_option`, at preview and again when the order is sent or modified, and it says how many options would be left uncovered. Close the legs together as one combo order, or buy the short options back first. Until now only orders Canary proposes were held to this (since v3.44.0); an order that leaves the cover as it is goes through as before.

## v3.50.0 — 2026-12-06 14:04 CET

### What's new

- US exchanges trade stocks 23 hours a day from Sunday 6 December 2026, 21:00 New York. The calendar read now describes the whole trade day of a US stock: for each session date an `extended` block with the night session (from 21:00 the evening before to 04:00), pre-market and after-hours windows, and for the asked instant its `phase` (`overnight`, `pre_market`, `regular`, `post_market`, `closed`) and `trade_date`, which rolls at 20:00. `state`, `is_open`, `open`, `close` and `windows` still describe the regular session only; nothing you relied on changed.
- `canary calendar --symbol SPY`, and the calendar tool's `symbol`, add the hours the broker's own record lists for that stock, so the calendar can be compared with what the broker will do.

### Changed

- An order marked to work outside regular hours (`--outside-rth`) on a US stock is sent only between 04:00 and 20:00 New York on a session day (17:00 when the exchange closes early). At night, in the 20:00 pause, on a weekend or on a holiday it is refused with `outside_hours_not_allowed`, at preview and again when it is sent or modified. Until now the mark was passed on unchanged, and from this week the broker would work such an order through the night session. The mark is refused on a trailing stop, where the broker does not document it.
- Protection premium counts in the premium budget, the per-name premium limit and the option buy check again, and the premium budget names protection's share in a note. This returns to the rule in force before v3.44.0; a spread is still counted at what the pair can lose.
- The trading-halts feed is watched whenever US stocks can trade, at night too. A past decision in `canary edge` made after 20:00 New York is dated by the trade date it belongs to, from the first night session on; earlier decisions keep their dates.

### Fixed

- An order marked to work outside regular hours and good for the day read as expired, and could not be cancelled through Canary, from an hour after the 16:00 close while the broker still held it until 20:00. Nothing was sent or changed at the broker.
- The cash sweep did not hold new bill purchases while a bill sale was still settling. It now waits for the sale to settle.
- A protection sale that Canary sends without a per-order confirmation could touch a line you had reserved for your own decisions. Such a line is now left to you on that path too.
- The text that explains a stock addition named the wrong rules as binding. It now names the rules the check holds on, and those that only warn.
- After the broker came back during a session, the breadth reading could publish nothing until the next session rolled. A refresh owed for a missed session now keeps to completed closes.
- Saving one new statement could hold up alerts and order updates for 20 to 40 seconds on a store with many statements. The wait is now under a second, and what is stored is unchanged.
- A held stock whose shares the issuer had cancelled was asked for at the broker every five minutes, with a warning each time. A failing Treasury bill download repeated its warning in the same way. Both now warn once.

### Security

- HyperServe v2.3.0, which requires the Go release that fixes a crash in Go's HTTP server (GO-2026-6859). Canary already built with that Go release.

## v3.49.1 — 2026-12-01 16:36 CET

### What's new

- Canary now reconnects its second connection to the broker, the one that downloads price history in bulk, after Trader Workstation or IB Gateway loses its own link to IBKR. Until now that connection could stay refused until Canary was restarted, and readings built on that history, such as market breadth, stopped updating.

### Fixed

- A bulk-history connection attempt that ran past its time limit was left running. It could later claim the connection's client id, the number IBKR uses to tell connections apart, with nothing using it, and every new attempt was then refused as a duplicate (IBKR error 326). Canary now ends an attempt past its limit before it starts the next.

## v3.49.0 — 2026-12-01 08:40 CET

### What's new

- Add, the flow that sizes a new option position, can list the other strikes of one expiry date. An add market request with `ladder` (an expiry and a strike to centre on) returns up to nine listed strikes nearest that strike, each with its quote and the delta range Canary suggests for that expiry. A strike outside the range can be picked: the range decides only which strike Canary suggests. Order limits and checks apply to such a pick as to any other.
- Before the US open and after the close, the positions read gives each held US option an `at_stock_price` block: a model value per share at the price its stock last traded then, the change against the option's last price, and that change in money for the contracts held. It is an estimate, not a quote, and nothing in Canary decides on it.
- The volume signal gives a newly watched stock its first reading sooner. The 20 earlier sessions it compares with now come in one broker request, not five.

### Changed

- When an index opens beyond the prior day's range, the market read says the session has added to that gap, or given it back, only after two five-minute closes in a row. Until now one close decided, and the reading could switch between `gap_holds` and a breakout tag with every bar.
- The short-interest screen answers `pending` while it fetches FINRA's latest report, when the saved one was fetched more than 48 hours ago. Until now the first read after days without a reader showed the old report as `stale` seconds before the new one arrived. `stale` now means the latest fetch failed or FINRA's own report is old.
- After a session that closed early, the volume signal says that it has no reading because no earlier sessions of the same length exist to compare with (`comparable_baseline_sessions_unavailable`). Until now a weekend read reported `outside_regular_session`, which hid the cause.

### Fixed

- A proposal held back by an order you queued kept saying it waited for that order to be placed after the order had reached the broker. It is now judged again as soon as the queued order is sent, ends or expires.

## v3.48.1 — 2026-11-29 20:53 CET

### What's new

- An exit plan can carry a cut level. A touch of the level sells nothing: the rest of the position is sold after two five-minute closes in a row under it. A touch of the plan's stop level, which lies beneath the cut level, sells at once. A close back at or above the cut level starts the count again, and so does a five-minute period whose close could not be read. A restart between the two closes resumes the count. A cut plan ends with the session it was set for.
- For a held stock, the market read reports the cut level (`cut`): the low of the first 60 minutes, how many five-minute closes in a row are under it, when two closes in a row first held under it, and how often the stock traded under it and closed back above. It is a reading only, and nothing sells on it.
- `canary edge levels` names, beside each money-weighted figure, the single day that moves it most and the figure without that day (`largest_day_money`, `pct_without_largest_day`).

### Changed

- Before going back to an earlier version, cancel any cut plan: an earlier version ignores it and will not sell.

### Fixed

- `canary edge levels` valued a call five sessions on without the time it had left, and valued an expired call as if it still traded. A later value is now modelled with the time left to expiry, an expired call is worth its intrinsic value at the expiry day's close, and a value that cannot be priced is left out, and the number left out is reported.

### Security

- An order field too large for the broker's 32-bit wire format is now refused with the field's name before anything is sent. Until now such a value would have been cut down to 32 bits and sent as a different number. This covers the order id, contract ids, combination legs and the order's other whole-number fields, and a negative contract id is refused too. No order within the valid range changes: its bytes on the wire are the same as before.
- An inbound message id outside 32 bits is rejected, and a Futu frame above the 16 MiB limit is refused when it is built. Canary already refused such a frame when sending it.

## v3.48.0 — 2026-11-28 14:07 CET

### What's new

- Tools read through `canary mcp` and the Go client now pass on every field the daemon serves, including fields added after the client was built. Until now a client older than the daemon dropped such fields without saying so. Order tools are the exception for assistants: they still return only the fields the client's own version knows, and broker free text stays withheld.
- `canary edge levels` values each result on the long calls held, sets your own trades beside holding and beside the rule, and weights the figures by money. `--every-session` replays the rule on every session of a period, including sessions before Canary's calendar starts.
- Before the US open, the market read places a held stock's pre-market trade against the prior session's range (`indicated_position`). It is read from thin prints and disappears once the session opens.

### Changed

- The compact regime view is now built by the daemon (`regime.monitor`). A client talking to an older daemon builds it itself, as before.
- In the Go client, open orders may carry fields newer than the client. Decode the fields you use and ignore the rest.
- Release testing only, with no change to how Canary runs: the start check before a release now passes on days without a US session.

### Fixed

- A health read during the broker handshake could read the server version while it was being written.

## v3.47.0 — 2026-11-27 20:05 CET

### What's new

- The regime's HYG/SPY credit row now states the 50-day average it is judged against and, when it is red, why the red holds. It gives HYG's distance from its 50-day average (`hyg_vs_50dma_pct`) and how long HYG's daily closes have been on one side of that average (`hyg_50dma_run`: which side, since when, how many sessions, and the last session counted). The row turns red when HYG closes below its average while SPY is near its 52-week high, and it stays red until HYG closes at or above its average, even if SPY has fallen away from its high in the meantime. While that is the case the row carries `red_held`. The monitor reading, `canary regime` and the stress view lead with this in one short line, and the row's band reason carries the rest: HYG's last close against the average and the length of the run, SPY against its 52-week high with its day change, and why the red began.

- `canary edge levels` is a new read-only review command. For every past session in which you held a long call on a US stock or fund, it replays the level rule for a losing call on the stock's five-minute bars and compares holding the call, selling part of it at once and following the rule. It uses stock prices only, and every sale price in it is modelled.

### Changed

- The regime's HYG/SPY credit row judges its band on settled daily closes only: HYG's latest settled close against its 50-day average, and SPY's close of the same session against its 52-week high, counted as 252 sessions (`hyg_close`, `spy_close`, `spy_close_52w_high`, `close_session`). This applies to turning red and to leaving red. A session that has not settled is never part of the average. Until now the row was judged on the last price, so it could change band during a session. The live quotes stay on the row, the reading shows HYG's current price beside its close, and the row is dated by the session of that close.
- Going back from this version is possible to v3.46.3 only. Earlier versions refuse to start on the regime state this version saves.

### Removed

- The monitor reading of the HYG/SPY row no longer lists SPY's price and day change, which are now in `band_reason`, or HYG's position in its 52-week range in percent (`hyg_range_52w.pos`).

## v3.46.3 — 2026-11-27 18:10 CET

### What's new

- Going back to this version after running a later one is possible in one more case: when the later version reads a market-regime indicator from different market data, for example a settled close where this version uses the last price. At start, Canary compares the indicator streaks and regime decision records it finds saved with what it works out itself from the saved regime snapshot, and until now any difference made it refuse to start. It now replaces a streak's saved last value with its own reading, and it accepts a decision record that a later version wrote in a newer record format when that record belongs to the same snapshot. Every other difference still stops the start, and a decision record in this version's own format is still compared exactly. Saved decision records are left as they are. v3.46.2 and earlier are unchanged and still refuse to start in this case.

### Changed

- Release testing only, with no change to how Canary runs: the start check before a release now runs with the simulated US market open and a last price that differs from the prior close, and the simulated broker's option quotes keep their midpoint on a valid price on every weekday.

## v3.46.2 — 2026-11-27 11:10 CET

### What's new

- A later version that adds a detail to the stored market-regime snapshot no longer stops this version from starting. Until now, a newer version saving one more detail there would have made every earlier version refuse to start (`json: unknown field`), and going back to the earlier version would have meant restoring the database. From this version on, Canary skips details it does not know in that snapshot and checks everything it does know as before, the snapshot's checksum of its classified state included. This covers the regime snapshot only, and it does not reach back: v3.46.1 and earlier still refuse such a snapshot.

### Fixed

- `canary market read` could count too few leaders under their prior lows. A leader without an opening price was left unjudged even while it traded under its prior low, so the count could read 4 of 4 with more leaders below. A leader under its prior low is now counted from its last price and that low alone. Its opening gap stays unmeasured until an open is known, which Canary now reads in the background during the session.

### Changed

- Before a release is published, it must start on data written by the previous release, and the previous release must start on data the new one wrote, both against a simulated broker. A release that fails either start is not published.

## v3.46.1 — 2026-11-25 07:47 CET

### What's new

- `canary market read` reads the names you hold. A new `held` block gives one row per held stock or option underlying (at most twelve): the prior session's high, low and close, today's regular-session high and low with their midpoint (`day_mid`, from today's five-minute bars or the quote), the last price against the prior range (`position`), and the open and gap state the leaders use. Before the open only the prior session and the last price are given; after the close, the finished session. The read now names held underlyings, never quantities or values, and answers only in the account it was read in. It still answers within its five seconds: a held name is priced from the line Canary already holds, and any other takes one quote look in a pool of its own.

- `canary market read` gives every leader and held row its day change, `change_pct`, the last price against the prior close, beside the opening gap. Before the open it is the pre-market indication of the day, after the close the session's close.

### Fixed

- During the session the S&P 500 and SPY lines of `canary market read` could go more than twenty minutes without new bars while VIX stayed current. Canary refreshed the charts it follows one after another in a fixed order, and with dozens followed a round took longer than the bars' five-minute cadence. A chart someone is reading now comes round first. Bars that are late are no longer dropped: they are shown, marked `bars_stale` with when they were read (`bars_as_of`), and draw no tags.
- Before the open `canary market read` placed the S&P 500 index inside, above or below its prior range from the previous session's last print, whenever that print differed from the official close. Before the open the index now has no position (`position_unavailable: "the session has not opened"`); the position the futures indicate is in `indicated`. A last trade timed before the session's day reads `last_source: prior_close` with its real time, for the index, VIX and the leaders; a trade of the same day, such as VIX's pre-market trade, stays current.
- The daemon's store could refuse writes for minutes while the machine was busy. After each write it read the new head back through its one connection under a five-second limit; when that read ran late, the store treated its own durable write as unproven and blocked writes while it checked the whole database. The head is now read inside the write's own transaction, so the late second read that caused this no longer happens. A write that meets a blocked store is refused at once and does not wait for the database check to finish; that wait had also delayed broker order messages.
- On a busy machine the daemon could fail to open its store with `learn the authority's log: context deadline exceeded`. Opening no longer applies the 200 ms limit that belongs to the periodic check.
- When TWS was restarted under a running daemon and answered the account subscription without position rows, Canary treated the positions as incomplete until `canary restart`. The repair now ends the account subscription before it subscribes again, which the simulated TWS answers with the whole book; a live TWS has not yet been seen to. If the positions are still incomplete after two minutes, Canary reconnects, at most once every 15 minutes and never while an order is being sent. The condition is reported after one minute and every five minutes while it lasts, not once after ten, and `canary status` shows the portfolio as degraded.
- Recording an alert could hold up the broker's order, error and account messages for many seconds, because it held them back while it waited for the alert and wrote the store. It now checks what the alert rests on first and writes afterwards, so these messages no longer wait for that write. A store write already under way can still briefly delay an update to an order Canary placed.

### Changed

- The options-positioning reading in `canary regime` is the figures alone, at most 100 characters (for example `SPX short gamma $6,119-$8,279; SPY zero-gamma $733.73 (transition gamma)`), so a monitor can print it whole. The explanations it used to carry remain in the regime row's notes and the per-index gamma result. The breadth reading names the member count once (`coverage 502/500/500 of 503`).

## v3.46.0 — 2026-11-24 13:22 CET

### What's new

**A read of today's session against yesterday's.** `canary market read --json` and the MCP tool `canary_market_read` place the S&P 500 index against the prior session's high and low with today's five-minute bars, SPY volume against the same time of day in the prior sessions Canary recorded, VIX against its 25 line and its prior close, and the largest companies (one share line each) against their opening gaps. Tags such as `continuation`, `breakout_thin_volume`, `bounce_failed`, `rally_fading`, `selling_on_volume`, `stress_rising`, `fear_easing`, `leaders_hold`, `leaders_fading` and `leaders_breaking_down` name a condition only once it holds for two completed five-minute closes; each carries its numbers and when it began. After the close the read keeps the session's final tags and the leaders' states at their closing prices. `tag_events` traces when each index, volume and VIX condition began and ended over the session. `fear_easing` needs VIX to have come down from at or above its line, or to have fallen at least 5%, so a calm day drifting lower does not raise it. A session that opens beyond the prior range and holds there without adding to the move reads `gap_holds` (or `gap_down_holds`), not `continuation`; a close beyond the prior high or low that has not yet held reads `testing_prior_high` or `testing_prior_low`, so `inside_prior_range` always means the latest close is inside the range; holding below the prior low on heavy volume reads `breakdown_on_volume`; most leaders under their prior low reads `leaders_breaking_down`, and the leader block counts them as `below_prior_low`; VIX above its line but down at least 5% reads `stress_easing`; and once VIX holds one side of its line it needs two closes half a point beyond it to cross back, so trading at the line does not swap tags. Every threshold is returned and marked heuristic, and a value that could not be measured is absent with a reason. The read uses the daemon's existing chart history and transient quotes and keeps nothing on disk. It answers within a few seconds: history it does not yet hold is marked unavailable and read in the background for a later read, a recent read answers while the next is in flight, and one read serves every caller for 30 seconds. A leader whose daily bar is missing takes its prior close from the quote's previous close and says so (`prior_close_source`); before the open, a price that is the previous close carries that close's time (`last_source`). It is not served under OpenD.

Before the open the read says what the open is indicated to do, kept apart from the tags because nothing there has held and pre-market trade is thin: `indicated` sets the ES front future's change against SPX's prior close and range (`implied_level`, `implied_position`), the NQ front future beside it, and the leaders by their pre-market prices (`indicated_gap_pct` on each row; counts up, down, flat, near and below their prior lows), and `indications` names `indicated_gap_up` / `indicated_gap_down`, `indicated_above_prior_high` / `indicated_below_prior_low`, `leaders_indicated_up` / `leaders_indicated_down`, `leaders_near_prior_low` and `nasdaq_indicated_weaker` / `nasdaq_indicated_stronger`. Before the open `index.position` is no longer drawn from the prior close. During the session, leaders that gap down and hold it read `leaders_gap_down_hold` and those that win back the prior close `leaders_reclaiming` (the leader block counts `gapped_down` and `holding_gap_down`), and `relative` sets the Nasdaq 100's day change beside the S&P 500's, with `nasdaq_lagging` and `nasdaq_leading` tags. New thresholds `near_low_pct`, `near_low_share` and `relative_gap_pct` are returned with the rest.

**Index puts sized as protection for the book.** `canary add market` and `canary add call-plan` with `right` set to `P` size a put on a Rulebook hedge symbol, such as an index fund, against the book's long exposure under rule 12's over-hedge line, not against shares held. `index_protection` carries that measurement, each row says how many more contracts fit under the line (`hedge_room_contracts`), and `cover_capped` says when the line, not the budget, set the size. When the book's long exposure cannot be measured, the put is still offered, held to the option contract cap and the budget, with the reason.

**A debit spread opens as one order.** `canary strategies spreads` takes one option you would buy and lists the strikes you could sell against it in the same expiry, each with the net price, the most a spread can gain and lose, its breakeven and how much of the premium it takes back, and proposes one. `canary strategies spread-plan` sizes the spread for a budget from the broker's previews of the whole combination and says what held the size. `canary strategies open --units N --limit DEBIT` previews a bull call spread or a bear put spread as one combination order, both legs together, and sends it only with `--submit` after the broker accepts the preview. Only debit verticals open this way: credit, ratio, calendar and uncovered shapes are refused, and the sold leg is allowed because the bought leg covers it. A name that already holds other options can open one. A held spread counts at its net value in the loss measure and the premium figures. No spread has yet been opened this way at a live broker, so check the legs and the limit on the first preview before you send.

**Exit plans for a long call.** An exit plan is a pair of orders you sign in advance for one held call: an optional first sale after the open, near the mid and never below a minimum if you set one, and an exit line on the underlying stock that follows the stock's high and sells the call when the stock falls back to it. The line triggers only after two price checks at least five seconds apart are both at or below it; a halted stock or an unusable quote never triggers it. The sale then starts at the mid and steps down to the bid until the call is sold. If the option's quote is wider than the spread limit you approved, the sale waits at the mid and steps down no further than the price a quote at that limit would bid. A plan approved during the session starts at once or up to 120 minutes later. `validity` keeps the line for the day, for a number of sessions (`3d`) or until cancelled (`gtc`, which ends at the latest on the option's last trading day). The high and the line carry over the night and restarts, and a sale unfinished at the close resumes at the next session from the mid. If the broker never confirmed how an earlier session's sale ended, Canary first reads what was filled, then sells what is still held. Buying more of the call never withdraws the plan: the line sells the whole position held when it triggers. When a Canary spread holds some of the same calls, the plan, like a reduction, sells only the calls outside the spread. Exit plans have run against the simulated broker only, so read the first plan's terms closely before you approve it.

**Orders say when they are a combination, and where a trailing stop stands.** The open-orders view, order status and history show a combination's shape, operation, units and legs, a combination placed in TWS included. A trailing stop shows where the broker says it triggers now, with when that was read, not only where it started.

### Added

- `quote.snapshot` returns the session's opening price as `day_open` when the broker quotes it.
- A `1D` history read keeps the earlier days of five-minute bars the broker already sends with it, so an intraday series retains its prior sessions after one read. The selection served is unchanged.
- The regime's HYG/SPY row says when HYG is at its 52-week low (`hyg_at_52w_low`, and "at its 52w low" in the row). Bands are unchanged.
- `canary strategies spreads`, `canary strategies spread-plan` and `canary strategies open`.
- `add market` and `add call-plan`: `index_protection`, `hedge_room_contracts` and `cover_capped` for puts on a Rulebook hedge symbol, and `unanswered_strikes` on a row chosen before every strike answered.
- `exit_plan` in `canary proposals queue prepare --stdin`, with `validity` and `start_in_minutes`; `canary proposals queue arm --stdin` arms every order of a plan or none.
- Orders carry `combination` and, for a trailing stop, `trail.stop_price`, `stop_price_at` and `stop_price_source`.
- The mandate verdict's capital carries `hold` (`code`, `raised_at`, `reason`) while a cash flow is suspected, and `short_history` names a line charged at its whole value.
- `canary-sim` (source tree only): per-contract quote feeds and spread overrides, outside orders, and trailing stops that move with the price.

### Fixed

- A normal `canary market tape` read could find SPY, VIX and the leader basket missing once the chart cache had dropped their histories to make room for other series, and then archived that poorer capture over the complete one taken after the close. The tape now reads a dropped history again through the bounded history request, and a capture with fewer measured legs never replaces a fuller one for the same session.
- The mandate went unknown while a name held only long had too little price history. Such a line is now charged at its whole value in every scenario and named in the verdict.
- The day's first fills could leave the mandate's capital held as a suspected cash flow. The fills now explain the equity move, and the hold clears at the next poll.
- The daily statement check could fail while processing a statement it had already downloaded, with nothing in the log, and wait 30 minutes to try again. Processing now has the check's whole budget, a failure is logged as a warning, and one that failed locally is retried in five minutes.
- Call discovery in `add market` took up to 13 seconds before the open. Contract lookups are now kept for the day and option chains for 15 minutes, planning quotes no longer wait for displayed sizes, and a strike the broker never quotes no longer holds the others.
- `add market` could answer a horizon whose expiry read failed with no horizon or days to expiry, and the whole answer was refused.
- A stock Add was refused at random in market hours as changed while sizing, though nothing it sized from had changed. It is now refused only when a buy, an order on its contract, cash beyond a small tolerance, a position, a policy, the regime stage or the broker session changed. A missing commission bound now says why it is missing.
- With a long order history, the broker's open-order snapshot could miss its deadline, leaving the open orders unread and every reduction held. Order updates are now folded in without rereading the whole history.
- After a second failed open-order read within the hour, the open orders stayed unread until the hour passed. While a sale waits on them, the read is now retried at most once a minute.

## v3.45.0 — 2026-11-23 08:30 CET

### What's new

**Add finds a listing for you.** `canary add search PATTERN` looks a stock up by symbol or company name through Interactive Brokers' own symbol search, so a Hong Kong stock code finds the Hong Kong line and its US depositary receipt side by side. Each listing names its currency and the exchange Add will ask on. The search places no order and works on an IBKR connection only.

**A stock add keeps to the exchange's board lot.** Where the broker trades a stock in lots, as Hong Kong does, a plan or preview for a quantity off the lot is held with `add_lot_size` and says which multiple to choose, and `--max` sizes in whole lots. A stock that trades in single shares sizes exactly as before.

**A stock add can borrow its own currency, if you allow it.** A new `[cash.sweep]` setting, `buy_stock_on_borrowed_currency`, is off unless you write it. With it on, a purchase that its own currency's cash cannot pay may borrow the rest in that currency, as long as the account's free cash in every currency, after floats, open purchases and the reserve, still covers it. Each such order carries the warning `add_borrowed_currency` with the amount borrowed, which you accept with the order, and `--max` never borrows. While a debit stands you pay IBKR's interest on it and carry the exchange-rate move until you convert, and the cash sweep's bill buys wait. With it on, a debit that other cash covers no longer holds the next add.

**An entry the broker never acknowledged is withdrawn when its stop is refused.** When the broker refuses the protective stop of a protected add and never acknowledged the entry, Canary now cancels the entry once instead of leaving it waiting at the broker, where it could be sent by hand without its stop. Only a cancel is ever sent for it. An order record the broker never acknowledged also no longer stays pending forever: the reconcile sweep binds it if the broker holds it, and otherwise closes it as never acknowledged, unless the send itself may have reached the broker unseen.

The order fixes below were driven end to end against a simulated TWS that decodes each order by IB Gateway's own field table. The option and combination orders have not yet been sent to a live broker, so check the legs and the limit on the first preview before you send. Listing search and board lots were checked only against the simulator; check the lot on your first Hong Kong preview.

### Fixed

- An option entry sized with `add` failed with "the Adaptive algorithm requires a SMART stock LMT DAY order". The sizing preview is now a plain limit, and asking for Adaptive on an option is refused at the preview with a sentence saying why.
- `canary strategies add` previews answered "trading disabled: invalid strategy position binding".
- Strategy close, reduce and add previews failed before reaching the broker with "finite explicit limit price required for combo limit orders".
- Option and future orders reached the broker without their contract multiplier, which was written in a form the broker skips. Orders and previews still named the contract by its id.
- Every order carried an empty attached-orders field that the broker can answer with error 10354 on some accounts. It is no longer sent.
- A spread add or close could be refused by a broker rule (10123) because its legs were marked open or close. Legs now go as "same", with IBKR's default leg fields.
- A stock buy queued from the paired phone app was held at the open by any standing warning. The signed terms now carry the warnings of its plan, and an order whose warnings match the signed ones word for word, figures included, goes out; any difference still holds it.
- A gamma refresh in the seconds after the open could centre its whole profile on the previous session's close and keep it until the next open.
- Regime readings showed the previous session's close as a current price, with a day change of exactly zero. They now read "previous close" and report the day change as missing. Bands and thresholds are unchanged.

### Changed

- After each successful start the daemon keeps the newest two damaged-store copies and any younger than seven days, and the newest schema-upgrade backup, and removes older copies it wrote itself. Files you put there by hand are never touched.

### Added

- `canary add search PATTERN [--json]`.
- `add` market detail carries `min_size` and `size_increment` for the listing.
- `[cash.sweep] buy_stock_on_borrowed_currency`.
- `canary-sim` and `make test-sim` (source tree only): the real daemon against a simulated TWS, for testing order paths without a broker.

## v3.44.1 — 2026-11-22 18:30 CET

### What's new

**A spread pairs only options of one class.** Some indexes list two option classes that can expire on the same day and settle on different prices. On the third Friday, monthly SPX options settle on a value computed from each stock's opening trade that morning; SPXW options expiring the same day settle on the closing price. A bought SPXW put against a sold SPX put of that day can therefore lose more than the premium paid: if the index opens low and rallies by the close, the sold put pays out and the bought one expires worthless.

Until this release, Canary treated such a pair as a spread. It counted the premium at risk as the net premium, and for a put on an index you use as protection it counted less protection than the bought put gives on its own. In premium at risk and in the size of your index protection, a sold option of another class no longer offsets a bought one: the bought option counts in full. Since v3.44.0, adding units to a strategy counts as a covered combination only when its legs share one class.

What this means for you: if you hold such a mixed pair, its premium at risk reads higher than in v3.44.0, and for a put pair on a protection index the protection size does too. A pair within one class reads as before.

### Fixed

- Premium at risk and the index protection size paired a bought option with a sold option of another class on the same symbol and expiry.

## v3.44.0 — 2026-11-22 17:20 CET

### What's new

**A held option strategy trades as whole units, and you can add units to one.** Canary groups option positions that belong together and now names them as a trader would: bear put spread, short strangle, long call butterfly. `canary strategies add ID REVISION --units N` buys more units of a strategy you hold as one combination order, every leg in the held ratio, at a day limit. It sits beside `close` and `reduce`. Without `--submit` the command only previews; with it, the order is sent once the broker's preview accepts it. An add is sent only from the command line. No proposal sends one, and the paired phone app closes and reduces only.

An add is judged once, as that order, never leg by leg:

- A covered combination is one where every sold contract is capped by a bought contract of the same kind, expiry, size and trading class nearer the money. It can lose the premium paid and no more. The order cap reads that net premium and its sold legs need no `allow_option_sell_to_open`. Unless it is a hedge entry, the drawdown brake, the premium limits and the mandate's loss limits can still refuse it.
- A covered put combination on a hedge symbol, or one whose bought puts cover no more shares than you hold, is a hedge entry. The drawdown brake and the mandate leave it open, as they leave a single protective put open. Such an order meets the order cap and the option contract cap, each per order. Nothing adds up the premium of repeated hedge entries when an order is checked.
- Any other combination adds risk like any addition: the order cap reads the gross premium of its legs, its sold legs need `allow_option_sell_to_open`, the brake applies, the mandate measures the book with every leg added, and its bought contracts meet the premium limits. A leg Canary cannot price refuses the order.

An add has not yet been sent to a live broker. Check the legs and the limit on the first preview before you send.

**No proposal trades one leg of a strategy, and no reduction or exercise takes a long option away from a sold one.** Selling the long put of a put spread by itself leaves the short put uncovered. The protection trim could propose exactly that. Now every proposal for one contract that is a leg of a strategy, or that sits on an underlying whose option legs Canary cannot group, is blocked with `strategy_workflow_required` and names the strategy's close or reduction, and the protection trim proposes whole units of the strategy. The exception is a pair of long options you declared separate exits for. The reductions you start yourself follow the same rule: `canary proposals reduce`, with or without `--portfolio`, leaves out a long option that is held against a sold one, and an exercise opportunity for such an option is listed blocked.

**Spreads and protection are measured by the pair.** Until now a bought option counted at its whole price even with a sold option against it, and a bought index put was sized alone. Two things change:

- Premium at risk counts a spread at what the pair can lose: the premium paid less the premium received, or the pair's value today when that is higher. This is the figure the premium budget, the per-line and per-name limits and the option buy check read.
- Index protection is sized by the pair. A put spread's short delta is the bought put's less what the sold put gives back, so a spread no longer reads larger than the book it protects.

Protection premium is no longer counted in the premium budget, the per-name premium limit or the option buy check; the premium budget shows it in a note. What still reports on the size of your protection: the hedge tier of the per-line premium rule, and the protection-size rule with its over-hedge line. Neither refuses an order. The mandate's loss measure is unchanged and still counts a bought option whole.

What this means for you: on the same positions the premium figures can read lower than before, so an option buy that was refused can now pass. A put spread that read as a directional short can now read as protection.

### Added

- `canary strategies add ID REVISION --units N [--limit PRICE] [--submit]`: buys whole units of a held strategy as one combination order.
- Strategies carry a name (`name` in JSON) beside `kind`: for example bear put spread, short strangle, long call butterfly.
- Grouping of a butterfly, an iron condor and an iron butterfly, on an exact match only. A short call written against the shares is listed as a covered call, and a long put with a short call beside the shares as a collar. The shares are named and join no order.

### Changed

- `canary strategies list` shows the name of the position where it showed its shape: a row that read "vertical" now reads, for example, "bull call spread", "bear put spread" or "put ratio spread", and a "risk reversal" reads "bullish risk reversal", "bearish risk reversal", at equal strikes "synthetic long" or "synthetic short", or beside covering shares "collar". In JSON a long put with a short call beside covering shares has `kind` `collar` where it had `risk_reversal`.
- The strategy preview row "Ready to submit true" reads "Can submit yes". The `--limit` help says "least received" and "most paid" where it said credit and debit.
- Premium at risk counts a bought option with a sold option of the same kind, expiry and size further out of the money at what the pair can lose. A sold option nearer the money, of another expiry or without a known premium offsets nothing.
- Protection premium is no longer counted in the premium budget, the per-name premium limit or the option buy check. A put with no long position to protect, and index puts past the over-hedge line, still count.
- `canary rules`: the premium budget no longer lists protection puts line by line; it shows their total in a note.
- The rule on premium at risk near earnings reads the same pair figure.
- A covered add passes without `allow_option_sell_to_open` for its sold legs and is held to the order cap on its net premium. What still bounds it: it can lose that premium and no more, and each leg stays inside `max_option_contracts`.
- A working combination order whose bought legs only buy back sold options no longer holds back other option buys at the premium check.
- `canary proposals reduce` refuses a long option held against a sold one with `strategy_workflow_required`. `canary proposals reduce --portfolio` leaves such an option out and lists it among the untouched positions.

### Fixed

- The protection trim could propose a sale of the long puts of a put spread alone, leaving the short puts uncovered.
- `canary proposals reduce --portfolio` could select the long leg of a spread on its own, and an exercise opportunity could be raised for a long option held against a sold one.
- While a strategy close or reduction with a sold leg was working, a protective put on shares you hold was treated as an ordinary addition and could be refused by the brake or the mandate.
- The safety hook for AI assistants recognised a strategy order only with the verb directly after `strategies`. `canary strategies --units 1 reduce ...` runs too and is now recognised.

## v3.43.0 — 2026-11-22 11:00 CET

### What's new

**On macOS the daemon is now started by launchd, so it no longer belongs to the app that started it.** The daemon is the background program that holds your broker connection and watches your orders. macOS ends the processes an app started when that app quits or updates itself. A daemon started from an app, or from a terminal inside one, went down with it and left no line in its log. With an order working and no command running, nothing would have started it again.

`canary restart`, and the restart after `canary update`, now install a per-user launchd agent, and from then on `canary` starts the daemon through it. Three things change for you. The daemon starts when you log in, and exits again after the idle time if nothing uses it. If it crashes or is force-killed, launchd starts it again within seconds, and it serves again after its usual start of about half a minute. A stop you asked for stays a stop. macOS lists the agent among its background items in System Settings. The agent keeps the proxy settings and time zone of the shell that ran the restart.

What is not shown yet: that the daemon stays up through an app update. On the test machine it now runs outside the app's process group, which is what macOS goes by, and the next update of that app is the proof.

A program that was already running before the update, such as an AI assistant with Canary connected, keeps starting the daemon the old way until that program is restarted. Linux is unchanged.

**With a mandate, the drawdown brake and the mandate measure the same fall.** The brake stops new risk once the fall from the account's peak has used a set share of your declared risk capital. Its peak rose on any single reading of the account value. The mandate's high needs a second reading at least five minutes later and takes the lower of the two. So the two measured the fall from different highs, and the brake could block before the mandate's maximum loss was reached. With a `[mandate]` table the brake now uses the mandate's confirmed high.

What this means for you: the brake counts only the fall since the mandate's high, so a fall from a peak before the mandate began no longer counts, and the peak Canary shows becomes the mandate's high. The change can only move a block later, never earlier. The warn and block percentages, your declared risk capital, how a block clears and the mandate's own limits are unchanged, and without a mandate nothing changes.

### Added

- macOS: a per-user launchd agent for the daemon, `~/Library/LaunchAgents/com.osauer.canary-daemon.plist`, installed by `canary restart` and by the restart after `canary update`.
- `canary daemon --remove-agent`: removes the agent once the daemon is stopped. The daemon then starts the old way until the next restart or update.

### Changed

- macOS: the daemon starts at login once the agent is installed, and launchd restarts it after a crash or a forced kill. There is one agent per user, for the configuration that installed it; a daemon in another configuration, one with its own `CANARY_SOCKET`, and one started over SSH without a desktop session are started directly as before.
- With a `[mandate]` table the drawdown brake's peak is the mandate's confirmed high. A peak you lowered yourself with `reset-drawdown` or `correct-peak` still applies while it is the lower one. The first reading that uses the mandate's high writes a `brake_peak_source_changed` line to the risk-policy journal.

### Fixed

- macOS: a daemon started from an app, or from a terminal inside one, stopped without a line in its log when that app quit or updated itself. It is now started by launchd, outside the app.

## v3.42.1 — 2026-11-22 08:15 CET

### What's new

**Confirmed stress no longer drops on a schedule.** Regime is Canary's reading of market stress. It reads confirmed stress when indicators from two different groups, such as volatility and credit, are red and have held long enough to count. Some indicators have hours in which no new reading can exist. USD/JPY pauses for a quarter of an hour at 17:00 New York and over the weekend. Dealer gamma has no new reading from the options close until the next open. In those hours a confirmed stress that rested on one of them fell back to "Stress signal present", and on a trading day that relaxed the Rulebook's limits until the reading returned. An indicator that had confirmed now keeps its confirmation through those hours. A reading that is late or stale still loses it, and so does one older than a few days: over a long holiday weekend the kept confirmation ends before the market reopens.

One gap remains. From the open until gamma's first calculation of the day, a confirmation that rests on gamma can still fall back to "Stress signal present".

One consequence to know: an indicator that confirmed at its last reading can confirm a new stress signal before its next one, for example Friday's gamma on Monday before the open. That reads stricter, never calmer, and ends when the new reading arrives. It can also change the headline while markets are shut: with three groups confirming where two did before, "Confirmed stress regime" reads "Broad stress regime".

### Changed

- A Regime row is shown as a current rating only while its reading is no older than a few days (three to seven, by indicator group). Before, a reading from a closed market counted as current however old it was.
- A Cboe volatility file (VVIX or VIX3M) that has been overdue for more than four days counts as a concern on `canary status`, with the advice to check the publisher's file. A shorter wait stays an expected delay.

### Fixed

- `canary edge tests`: a test that needs its decisions on separate days showed today as the date its count would be complete when it had enough decisions on too few days. It now waits for the missing days.

## v3.42.0 — 2026-11-22 06:50 CET

### What's new

**`canary status` and `canary edge` answer first.** Status now says whether you can trade directly under its headline, then groups the rest under Broker, Trading and Canary. The phone push row is one line: pushes work, or the one thing in the way. `canary status --details` adds the broker's API settings.

`canary edge` fits one screen. It opens with a bottom line: what the account made, how many graded stock decisions helped or hurt, how many closed option positions made or lost money, and the one finding the review singles out. Below that are your option trades by kind, the three largest single decisions and how much of your history is scored. `canary edge --details` is the full review in the same order, with the evidence last.

**Edge counts its forward tests.** A forward test is a question about your own trading, fixed as a written rule before the trades that answer it. Edge now carries seven and counts the decisions of five of them since each was registered. The other two, option buys against the premium budget and option sales after a move against you, are registered but cannot be counted in this version, and the screen says so. `canary edge tests` shows each test's question, its count and when it is expected to be full. Canary counts and does not answer: no verdict, warning or order depends on a test.

**Regime reads a shut market correctly.** On a weekend or overnight, a row whose market is closed showed as stale and "not a current rating" although nothing newer could exist. Friday's close is now the current rating until the market reopens. Separately, when an input outage hides a confirmation, the stage is blanked for data quality and no longer reads calmer than before the outage.

### Added

- `canary edge --details`: the full review. `--change`, `--option` and the paging flags show it too; it now opens with the bottom line and puts the evidence last.
- `canary status --details`: the broker's API settings, read on a separate short-lived connection.
- `canary edge tests [RULE] [--all] [--json]`, and `forward_tests[].sample` in `canary edge --json` and `canary_edge`: each rule's counted decisions by group, and the expected date.
- A seventh forward test: whether option sales made after the underlying moved against you come too early. It is registered and not yet counted.
- A forward test about sales says how many of its counted sales Canary's protection sent.
- An option spread is left out of the forward tests that read options, because one leg alone misreads a spread.
- `canary regime --json --view monitor`: each row carries `current`.
- `rules.snapshot`: each held name's earnings row carries `sessions_until` and `window`.

### Changed

- `canary edge` without flags prints the summary. Evidence, the by-month table, the decisions-by-action table, the per-decision verdict rows, lending income and the option position, episode and open-position rows are in `canary edge --details`. JSON, the MCP tool and the app are unchanged.
- `canary status`: the API protocol row shows only with `--details`. The plain TWS row and the note on encryption and how the port was chosen (`tls=`, `pinned`) show with `--details` or when the connection is in trouble. Daemon, Subsystems and SPX members are now Version, Services and S&P 500 list. The colour legend is one footer line. The push delivery history is on `canary app status`.
- Six forward tests are reworded and registered again with a new date, so only decisions after that date count.
- The daemon records each US session's Regime stage and premium budget level itself. Before, a session was recorded only if something read Regime between the close and midnight New York.
- One instrument failing no longer marks the quote or history feed unhealthy while the service answers other requests.
- An expected delay alone no longer makes `canary status` read ATTENTION. `canary data health` describes such a row as on the provider's schedule.
- A broker statement that is waiting for Canary's morning check is on schedule while every earlier statement is in. Before, it counted as a concern from midnight New York until the check ran.
- The trading-halts feed is not due while US markets are closed. IBKR's Saturday Flex maintenance is an expected delay for the statement it delays, not an action for you.

### Removed

- `canary status --gateway-diagnostics`. Use `canary status --details`.

### Fixed

- On an install that had run for some weeks, Edge could no longer tell which of your sales Canary's protection had sent, and said so on every reply.
- When a position download after a reconnect ended incomplete, each retry discarded the rows already received. Canary now keeps them, so rows that arrive late can complete the book. This does not help when the broker application sends no positions at all after its nightly restart, which is what the last three nights showed; the positions then stay unavailable until it does.
- After a daemon start, or a quiet stretch with no chart open, `canary status` read ATTENTION with the history source "Not checked". The data-health check now reads a week of SPY closes itself.

## v3.41.0 — 2026-11-20 16:47 CET

### What's new

**If your daemon's `XDG_CONFIG_HOME` is not `~/.config`, Canary adopts the policy files it left behind in v3.35.0.** Canary keeps four policy files: the risk policy, the Rulebook policy, the protection policy and the opportunity policy. Through v3.34.1 they lived in `~/.config/ibkr/policies`, whatever `XDG_CONFIG_HOME` said. v3.35.0 moved them into `ibkr/policies` under the directory `XDG_CONFIG_HOME` names, so that two daemons can keep separate policies, and stopped reading the old directory. A daemon whose environment sets `XDG_CONFIG_HOME` to another directory, updated across v3.35.0 without the manual copy those notes asked for, found no files there, wrote Canary's defaults and has run on them since. Your limits have not applied in that time, and orders your protection policy lets Canary place by itself (`pre_authorised`) were not placed. Both are in force again as soon as your files are adopted, so read your protection policy before you update.

At its first start on v3.41.0 the daemon copies your files from the old directory to the new one and logs a line per file that begins "policy file" and says "adopted". It does this only when its own record shows that it ran on those files, so a second daemon you gave its own config directory keeps its own policies. That record covers the risk policy and the Rulebook policy. If the only files you changed were the protection or the opportunity policy, nothing is copied: copy `~/.config/ibkr/policies/` to `$XDG_CONFIG_HOME/ibkr/policies/` yourself and restart the daemon.

Where the new directory holds Canary's untouched defaults, your files replace them and the defaults are kept beside them as a backup. Where the file in the new directory already carries a setting of yours, Canary replaces neither: that file stays in force, the old one is still not read, and the log and `canary policy show --explain` name both. Copy the settings you want from the old file yourself. The old directory is only read.

After the first start on v3.41.0, look in the daemon log for the "adopted" lines. If your files were in the old directory and no line says "adopted", nothing was copied. That happens when you edited a file in the old directory after updating past v3.34.1, or when the daemon never restarted on your last edit before that update. Copy the directory yourself and restart the daemon. `canary policy show` tells you which files are in force. A file that reads `default, unreviewed` still carries the first header line Canary wrote: open it and check that the values are yours.

Two cases to know. If `XDG_CONFIG_HOME` is unset or is `~/.config`, nothing changes. And a second daemon that already ran before v3.35.0, when every daemon read the one directory, and still has untouched defaults in its own directory gets those shared files back: they are what it ran on then.

**Edge registers forward tests.** Edge is Canary's review of your past trades. A pattern found by looking back can be fitted to what already happened; a rule written down first, with the time it was written, cannot. Edge now carries six such rules: stock sales against a nearby day, entries into a position against a nearby day, option buys against the Rulebook's premium budget, option buys after a Regime warning session, final option sales against the contract's close five sessions later, and a floor under what is left after a partial sale. The daemon records when each rule was registered for your account the first time it builds your Edge review on this version; if Flex statements are not set up yet, that is the first build after you set them up. Only a decision made after that moment belongs to a rule's sample. The record is kept apart from everything Edge can rebuild, so an update, a restart and a rebuilt review leave the dates where they are.

`canary edge` prints how many rules are registered and since when; the MCP tool `canary_edge` returns each rule's text and date, and the detail of a decision names the rules it was made after. Canary registers the rules and does not read them: no verdict, grade, warning or order depends on them. If a later release changes a rule's text, that rule is registered again with a new date and the others keep theirs.

Two of the rules need what Canary said on the day, which cannot be worked out afterwards. Regime is Canary's reading of market stress, and its stage is the result. The Rulebook's premium budget act level is the share of the account in option premium at which the Rulebook asks you to cut back. The first time Regime is read after a US close and before midnight New York, the daemon now records the stage it served and that act level, once per session and never rewritten. The detail of a decision shows the record for its own session and for the session before; a session in which nothing read Regime in that time has no record and says so.

**An option's sessions are counted on its own market's days.** Edge scores a decision by what the changed quantity was worth 1, 5 and 20 trading sessions later. For an option it counted a session on every day any other instrument in your account had a closing price, so a US holiday on which a European stock traded counted as a session and the fifth session landed one session early. For an option listed on a US exchange, Edge now counts the days SPY, QQQ or DIA has a close. Scores taken across a US holiday move to the correct session, and a score whose corrected session has no close for the contract goes away. Edge has no calendar for other exchanges and does not borrow one: an option whose statement names no US option exchange, and any option while Canary holds no SPY, QQQ or DIA close, has no 1, 5 or 20-session score and gives the reason `session_calendar_unavailable`. No grade of an option position changes, and stock scores are untouched.

### Added

- `canary edge` and the MCP tool `canary_edge`: `forward_tests`, each rule with its text, `rule_hash` and `registered_at`. `forward_tests_unavailable` says why the list is empty when the daemon could not read its record for a reply.
- `canary edge --change` and the decision detail of `canary_edge`: `forward_tests` names the rules the decision was made after; `prior_session` and `decision_session` carry Regime's stage and the premium budget act level recorded at those US closes, or `missing: not_recorded`.

### Changed

- An option's 1, 5 and 20-session scores are counted on US market days for an option listed on a US exchange. An option whose statement names no US option exchange has none (`session_calendar_unavailable`). Before, any day another instrument of the account had a close counted as a session.
- A stock quote read waits up to 250 ms for the rest of a new market-data line's bid, ask and last before it answers. Before, it answered at the first price it saw. Every caller of this read gets the fuller quote, about 250 ms later at most, including the price checks Canary makes when it places a reduction, a hedge sale or a trailing stop. The checks are unchanged but now more often see both sides: a reduction or hedge sale that was refused for a missing bid or ask can go through, and the trailing-stop guard makes a comparison it used to skip. Option quotes and the order preview quote are not changed.
- `canary policy ensure` writes no default policy file where `~/.config/ibkr/policies` still holds that file and `XDG_CONFIG_HOME` names another directory. It reports the file as left to the daemon, which decides at its next start.
- The daemon's warning that the broker reader is behind lists message kinds by the time their frames took, as in "message 3: 9 frames, 36s". Before, it listed them by frame count.

### Fixed

- With `XDG_CONFIG_HOME` set to a directory other than `~/.config`, a daemon updated across v3.35.0 ran on Canary's default policy files in place of yours. Your files are adopted at the first start on this version, and the orders your protection policy pre-authorises come back with them; you still copy by hand when you changed only the protection or the opportunity policy, when both directories hold settings of yours, or when no "adopted" line appears; see What's new.
- `canary add` could price a stock from its bid alone while the rest of the quote was still arriving.
- A background read of account data could stop the daemon from reading any broker message, price updates included, for as long as a slow write to its store took. Order status, error and account-summary messages can still wait behind a slow store write.
- When the broker sent account values but no positions, the daemon logged the same warning every 30 seconds; it now warns once and, after ten minutes, says what it asked for and what came back. If it reports that no positions came back, check TWS for an open dialog or restart it.

## v3.40.0 — 2026-11-19 20:26 CET

### What's new

**Edge now scores option decisions: a closed option position gets one grade, and a stock or ETF decision gets a verdict.** Edge is Canary's review of your past trades. For each buy or sale it asks what the changed quantity was worth 1, 5 and 20 trading sessions later, compared with having left the position alone. Each of the three numbers is a score for the decision. Until now only stock and ETF decisions had scores; for an option, Edge showed the profit or loss IBKR booked and nothing about the decision.

An option decision is now scored the same way. While you hold a contract, the price at each of the three sessions is the closing value IBKR's daily statement gives it that day. Once a contract has left your account the statement no longer lists it, so Canary reads its closing bid/ask midpoint from IBKR: about six months back the first time, and after every US close from then on. A midpoint is a quote, not a traded price. IBKR's price history has no daily bars for options, and a thinly traded contract has no trade on most days. Where a day has both a statement value and a midpoint, the statement value counts. No option price is estimated, and each score says which of the two it rests on. IBKR deletes an option's price history when it expires, so a contract that had already expired when you first ran this version has no score after its last day in the account.

A stock or ETF decision now carries a verdict: helped, hurt or no difference, with the money behind it. The verdict uses the 5-session score after costs and nothing else. A decision with no 5-session score, one less than five sessions old included, has no verdict and says why. A price move within the decision's own costs, in either direction, is no difference.

An option decision gets no verdict of its own. For an option, what counts is whether the whole position made money, from the first contract bought or written until none is left. Once a position is closed it gets one grade, made money, lost money or flat, from the sign of the result IBKR booked for all of its trades, costs included. An expiry is how a position ended, not a decision: it has no line of its own, and the position's result includes it. A position that ended by exercise or assignment has no grade, because IBKR books only the option's side of it, and a position still open has none yet.

Each option decision states a fact instead. A trade that opened or added to the position is compared with the average price its contracts were closed at; contracts still held count at the latest statement value. A trade that reduced or closed it is compared with the position's average entry price. `canary edge` prints this as a sentence, for example "sold 14.0% below the position's average cost". What a contract's price did after you sold it is a score and never a grade: judged by that price, selling a position at a profit would read as a mistake whenever the contract rose afterwards.

`canary edge` prints the verdict counts for stocks and ETFs, how many closed option positions made money, and the ten newest decisions. The MCP tool `canary_edge` returns the counts and the 20 newest.

**Edge totals from v3.39.0 and earlier cannot be compared with the new ones.** Edge used to drop a decision's score if you traded the same stock or ETF again before the session the score is taken on. Whether you trade again depends on how the decision is going, so the old totals left out a skewed set of decisions. A later trade no longer removes a score; a transfer, a corporate action, or an option exercise, assignment or expiry reported without a trade still does. Your stock totals moved for that reason alone. Option decisions now also count in the coverage percentage, the table of decisions by action, the findings and the headline. Nothing in your account changed.

**What Edge still does not tell you.** A contract that left your account more than about six months before the first read has no score for its earliest sessions. A position whose booked result is incomplete has no grade. The trades of a position that ended by exercise or assignment, or whose opening is not in the statement history, have no price comparison. An exercise or assignment is still listed as a decision; an expiry is not. Verdict money is per decision and is never added up. The app's Edge tab shows the new totals but not the verdicts or grades, which are in `canary edge` and `canary_edge`. And Edge reviews price outcomes only: it does not measure skill, and it takes no part in any order.

**Regime warns on far fewer days.** Regime reads eight market measures, one per row, and each row is green, yellow or red. From the rows it votes a stage; the ones this change touches are quiet, early warning, confirmed stress and panic. One row caused most warnings. The ETF credit proxy compares the high-yield bond fund HYG with SPY, and any red row opened an early warning. Replayed over 1,003 trading sessions to 2026-11-17, that row was red on 30% of them and the old vote read early warning on 40% and quiet on 47%.

Rows now have one of two roles. Four are stress witnesses: the VIX term structure, VVIX, the funding spread and cash credit spreads. A red witness starts a warning. The other four are co-signs: the ETF credit proxy, USD/JPY, dealer gamma and breadth. A red co-sign counts only while a witness is red and confirmed at the same time; alone it is shown as context. A red row is confirmed when its reading is current and has been deep and lasting enough to count. Panic now needs SPY down 4% or more on the day beside a confirmed red, or 7% by itself. Three confirmed reds on a flat market read confirmed stress. Over the same 1,003 sessions the new vote reads early warning on 13% and quiet on 78%.

Three rules keep the quieter vote from missing things. If a witness row cannot be read while a co-sign is yellow or red, the stage is early warning, never quiet. Cash credit spreads that widened by 0.50 percentage points or more over the last 20 readings open an early warning by themselves. And when one of the two volatility rows (VIX term structure or VVIX), funding and cash credit spreads are all confirmed red, Canary sends its stress alert to your paired phone even if SPY has not moved.

**If you use the trading rulebook, its regime-dependent limits are looser on more days.** The rulebook holds three sets of limits for the option premium budget, the size of index protection and net market exposure: calm, early warning and confirmed. Regime picks the set, and it now picks calm more often: in the replay the early-warning set or a stricter one applied on 21% of sessions, down from 53%. The limits in each set are unchanged. To keep the tighter limits on quiet days, write the `regime_early_warning` values into `regime_calm` in your rulebook policy.

**A stuck dealer-gamma recompute no longer blocks the next ones.** Dealer gamma is the Regime row that says whether option dealers' hedging steadies or amplifies market moves, and it is recomputed through the US session. After the daemon reconnected to the broker, that recompute could wait without end and block every later one, so the row stayed hours old until the daemon was restarted. A waiting request now ends with its broker session, and a compute that has not finished in 30 minutes is abandoned and started again. If the row still goes hours old after a reconnect, restart the daemon.

### Added

- `canary edge` and the MCP tool `canary_edge`: a `verdict` on each stock and ETF decision, `none` with a reason where it has no 5-session score. `verdicts.counts` counts them by asset class and `verdicts.recent` lists the 20 newest decisions of every kind.
- `canary_edge`: `grade` on each completed option position in `options.cycles`, `none` with `grade_reason` where it has no grade, with counts in `made_money`, `lost_money`, `flat` and `ungraded`.
- `canary_edge`: `position` on each option decision, the comparison with its own position, and `options.decisions`, the same comparisons counted by action.
- `canary_edge`: `close_source` on each score says what its closing price is: `daily_bar`, `statement_mark` or `closing_quote`.
- `canary regime`: `row_standings` says for each red row whether it counts, waits on its own confirmation, or is context. Each indicator carries `role`, `red` and `note`.
- The stress read serves `market.warning_openers`, `market.unconfirmed_signals` and `market.context_note`: what opened a market warning and what is only context.

### Changed

- The VVIX row turns red at 120 and leaves red below 115. It was 110 and 105.
- A red co-sign row with no red witness beside it no longer opens a warning. Before, any red row did.
- For such a row `canary regime` prints AMBER with "Context, not a stress reading on its own" where it printed RED. The headline reads "Normal regime" where it read "Watch: one unconfirmed stress signal", and the stress read no longer reports an early warning for it.
- Panic is entered only on a fall in SPY. Before, three confirmed reds on a flat market read panic; they now read confirmed stress.
- The trading rulebook applies its calm limits on days Regime now reads quiet. Before, its early-warning limits applied on those days.
- The Edge coverage line reads "eligible changes" where it read "eligible stock/ETF changes", and the no-trades headline no longer says "stock or ETF". Options are in the count.
- In Edge, the reason `intervening_change` now means a transfer, or an option exercise, assignment or expiry reported without a trade, before the scored session. Before, it also meant a later trade.
- For programs that read the JSON: `lifecycle.fingerprint` is `lifecycle-fp-v3`, `lifecycle.confirmed_by` can name `tape`, `lifecycle.suppressed` lists co-sign reds in every stage, and the VVIX threshold set is `vvix_daily_v3`. A co-sign row's `band` stays `red` when it is only context; read `red` or `row_standings` to tell the two apart.
- Go module: `rpc.RegimeClusterBands.ProvisionalRedCount` is removed. `rpc.RegimeWarningOpeners` and `rpc.RegimeRowStandings` serve what it counted.

### Fixed

- Dealer gamma could stay hours old in the US session until the daemon was restarted.
- A market data line whose cancel did not reach the broker stayed open, and counted against the account's lines, until the next reconnect.
- A first gamma compute with no earlier value to show could read "computing" until a restart or the next session.
- An unfilled forced reduction could have its limit moved toward the bid when it should have kept it. The defect arrived with v3.39.0 and applies only with `[mandate.reduction] unfilled_steps` written. A forced reduction is a sale Canary places itself, under your standing authorisation, when the book is over its risk budget. Three cases are closed: a part of `config.toml` that could not be read had paused such automatic orders; the daemon had restarted, or its refresh of proposals was failing, so the risk-budget overrun behind the order could no longer be confirmed; you had changed the order's limit yourself through Canary. In each case the move only lowered the limit of one sale already working, never below the worst price it was placed under, and at most `unfilled_steps` times; a trading freeze or a withdrawn authorisation still stopped it. No new order could be placed this way, and nothing else on the order path changed. Canary cannot see a limit you change in TWS itself and may still move it; change it through Canary to keep your price.

## v3.39.0 — 2026-11-17 21:38 CET

### What's new

**The daemon no longer goes silent after a burst of order messages.** When the broker sent a flood of open-order messages, the daemon marked that read unusable and tried to reconnect. The reconnect, the message reader and an account read could then each wait for a lock another one held, and the daemon stopped reading the broker until it was restarted. The reader now takes its locks in the same order for order, error, notice and option messages as it already did for account messages, so the reconnect goes through.

**`canary restart` can always replace a daemon that hangs while stopping.** A daemon that had begun to stop could wait without end on that same lock. It kept its process and its instance lock but served nothing, and `canary restart` gave up waiting for it. A stop now has ten seconds; after that the daemon writes its state to the crash log and exits.

**A cash sweep can be sent while the drawdown brake is on.** The sweep proposes buying a government bill with idle cash, and the brake then refused that purchase as adding risk. The mandate gate has let bill purchases through since v3.22.0; the brake now does too. A bond is still refused, and the sweep's own reserve, order cap, maturity window and `no_buy_while_borrowed` still apply.

**A forced reduction that stays unfilled moves toward the bid.** A cut the scheduler placed used to rest at its first limit all session. With `[mandate.reduction] unfilled_step_after_minutes` and `unfilled_steps` written, its limit moves to the current bid after that many minutes, at most that many times, and never below the worst price the order was placed under. Orders you confirmed yourself are never moved.

**One put is no longer offered for sale twice.** When the budget governor and the trim of index protection both asked to sell the same contracts of one put, `canary proposals` listed two rows. It now lists one, the trim, with both reasons.

### Added

- `[mandate.reduction] unfilled_step_after_minutes` and `unfilled_steps` in the risk constitution. The daemon adds them once to a written `[mandate.reduction]` table and raises `policy_version`; unwritten, a placed cut keeps its limit.

### Changed

- The drawdown brake passes a purchase of a line IBKR names `BILL`. Before, only the mandate gate did. Nothing else the brake refuses has changed.
- A trim of index protection carries a sale of the same put that asks for the same or fewer contracts; the other row reads `covered_by_proposal`. Beside a row that asks for more, the trim stays its own row as before.
- A session's daily bar is kept only from a read taken half an hour or more after its scheduled close. Before, a bar read in the first minute could still carry the last print before the closing auction.

### Fixed

- The daemon could stop reading the broker after a flood of open-order messages and never reconnect.
- A daemon that hung while stopping kept its instance lock, so `canary restart` failed with "reserve daemon startup".
- `pkg/ibkr` reads IBKR's trading hours on a host whose zone database lacks the legacy names IBKR uses, such as `US/Eastern`. The package now carries the zone data itself; the `canary` binary always did.

## v3.38.0 — 2026-11-15 20:09 CET

### What's new

**The Go module is now `github.com/osauer/canary/v3`, so `go get` returns the current code.** The module path was `/v2`, but releases have been tagged v3 since v3.0.0. Go accepts only v2 tags on a `/v2` module, so `go get github.com/osauer/canary/v2@latest` and pkg.go.dev kept serving v2.8.5 from August 2026, which has `pkg/ibkr` but not the daemon client, and `/v3` did not resolve at all. From this release, every release tag is also a Go module version: `go get github.com/osauer/canary/v3@latest` gives the daemon client and `pkg/ibkr` as released, and pkg.go.dev shows them. The `canary` program, its commands and the MCP tools behave as they did in v3.37.0.

### Changed

- The module path is `github.com/osauer/canary/v3`. A Go program that imports `github.com/osauer/canary/v2/...` must change its import paths to `/v3` to move past v2.8.5. Several exported names in `pkg/ibkr` were removed after v2.8.5, among them the market scanner calls, so check your build after switching.
- The `/v2` path ends at v2.8.5 and receives no further releases.
- Install the `canary` binary with the signed installer. `go install github.com/osauer/canary/v3/cmd/canary@latest` also builds it, unsigned, without a release stamp and without the trading capability.
- The module needs Go 1.27.4 or later; an older `go` command downloads that toolchain or stops with an error.

## v3.37.0 — 2026-11-15 13:16 CET

### What's new

**The mandate's loss measure counts a bought option at what it is worth today.** The mandate is Canary's whole-book risk budget: it compares what the book can still lose (the loss measure) with how much it may lose (the loss room). Before, a bought option counted at whichever was higher, its purchase price or its current value. A loss already taken out of the loss room was therefore counted a second time in the measure.

**Index protection is shown beside the measure until it outgrows the book.** A long put on an index from your hedge list is protection. `canary mandate` shows its value beside the measure, not in it. The forced reduction, which sells positions to bring the book back under the loss room, sells calls and shares but never these puts. After it has sold enough, the puts can protect more than is left. Your policy sets a hedge band for how large the protection may be, and an over-hedge line at `overhedge_multiple` times the band's top. Puts past that line count in the measure, and `canary mandate` names them. With no long position left, every such put counts. A put with no delta, price or exchange rate makes the verdict unknown, and an unknown verdict refuses orders that add risk. When you buy options, the puts still count in full against your premium budget, so a fall in their value does not let you buy more.

**`canary proposals` offers to trim protection that has outgrown the book.** The offer sits among the risk-reduction proposals. It sells puts back down to the band's top, nearest expiry first, in whole contracts rounded down, and each order is held to your usual order caps. It is never sent without your confirmation, even if you have pre-authorised automatic orders. It appears only when the positions read is current and complete, every position has a value, and some long positions remain.

**Forced reductions are no longer held to the option contract cap by your own hedge.** The order gate lifts the money and contract caps for a sale that lowers the book's net delta. Index puts made the book net short after the first calls were sold. From then on, each further call sale raised the book's absolute net delta, so the cap applied and the reduction went out a few contracts at a time. The gate now judges such a sale against the book without the hedge-list puts; a sale of one of those puts is still judged against the whole book. The forced reduction, the budget governor and the policy check size each order with the gate's own test, so none asks for more than the gate admits. What still bounds these sales: orders sent without your confirmation stay within the money caps and carry a limit price, and you can veto each one before it goes. The net short position the puts leave can lose no more than the puts cost.

**Open orders are read again once TWS's link to IBKR returns.** When TWS loses its connection to IBKR, it answers no request for open orders. Before, the daemon spent its one reconnect an hour in the first minute of the outage, then left open orders unread for the rest of the hour, which blocked every reduction. It now waits out the outage and reconnects once the link is back. This has been tested against simulated outages, not yet during a live one.

### Added

- `canary mandate` and `canary_mandate`:
  - `verdict.loss.protection_base`: the hedge-list puts' value, shown beside the measure.
  - `verdict.loss.protection_excess_base`: the part past the over-hedge line, counted in the measure.
  - The loss line names both.
- The offer to trim protection, among the risk-reduction proposals (`canary proposals`, `canary_proposals`).
- `pkg/ibkr`:
  - `ErrAccountSummaryBusy`.
  - `ReaderLoad` and `ReaderLoadMessage`: the share of time the reader spends processing messages from TWS.
  - `BackendLinkReport.Broken`: TWS reported its link to IBKR broken (code 2110).
  - `MarketData.Currency`: the currency of a subscription's prices.

### Changed

- When both of IBKR's account-summary subscriptions (two per client) are in use, a third read now waits for one to end, within its own timeout. Before, IBKR refused it with code 322.
- The daemon warns when its reader spends more than half of a minute processing messages. An open-order read that times out reports that share, so the log shows whether late answers queued in TWS or in Canary.
- Canary offers to exit an index put that your whole book shows is not working as a hedge, with no declaration from you. The preview of that exit still asked for one, so the exit could not be sent. The preview now follows the same rule as the offer. A declaration you made that has since expired still stops the exit.
- The order gate counts a held index future at its contract value. Before, a single hedge future left the book without a value, and every forced cut was held to the option contract cap.
- The README and the protocol page explain how to get the Go module at a release tag (`canary--vX.Y.Z`).

### Fixed

- A share held in Hong Kong or Singapore, quoted by its bare symbol, returned its local price labelled USD. The quote now names the price's own currency. This has not been tested on a live account holding such a share.
- Index puts in an account whose base currency differs from the option's were measured too large or too small by the exchange rate.
- An account-summary read could wait for a free subscription longer than its caller's timeout: up to about 8 seconds for a 3-second read on the order path.
- When the puts past the over-hedge line made up the loss measure, the reduction status named an index future you did not hold. It now names the puts and the offer to trim them.
- The forced reduction could size an order that the order gate then refused, because it judged an earlier sale of a hedge put against the book without its puts, while the gate judged it against the whole book. The gate refused those orders, so none was sent oversized.
- On OpenD (experimental):
  - Every price was marked live, however old it was. A price not updated for 15 minutes now reads as frozen, so a closed market's last price no longer passes for a live one.
  - The regime's daily price history was shared with an IBKR daemon using the same state folder, so one broker's history could answer for the other. Each broker now keeps its own.
- The portfolio stress row for the index tape said "No direct SPY/VIX overnight tape shock" even when VIX was never read, as on OpenD. It now says that VIX was not read.
- Suppose orders had stopped because a database write could not be confirmed, and another program opened `daemon.db` in the meantime. Orders could resume once the write was confirmed. They now stay stopped until a restart, just as they do when another program opens the file at any other time.

## v3.36.1 — 2026-11-13 04:37 CET

### What's new

The documentation catches up with v3.36.0; the `canary` program behaves as it did in v3.36.0. Troubleshooting now covers orders stopped by a storage fault (`lost_write`, `outside_opener`), `database is locked` from another program, and a request refused for an unknown field. The README and the moomoo and Futu guide say that the regime, portfolio stress and the market overview answer in part on OpenD. SECURITY.md says that `canary app` listens on your network in unencrypted HTTP, and how to keep it to the machine itself.

### Changed

- Documentation only: troubleshooting, the README, the moomoo and Futu guide and SECURITY.md describe what v3.36.0 changed. No command, tool or setting behaves differently.

## v3.36.0 — 2026-11-12 05:10 CET

### What's new

**What changes for Interactive Brokers users.** Positions, quotes, the regime, the market overview, and previews and orders on US, Xetra and London listings work as before. Four things differ:

- Orders on Tokyo, Sydney, Hong Kong, Singapore and China A-share listings follow their own market's hours.
- Hong Kong and Singapore orders go to their own exchange as plain limit orders.
- No other program can open `daemon.db` while the daemon runs.
- A request with a field the daemon does not know is refused.

**One cause of orders stopping with `lost_write` is removed.** Sending orders could stop with `lost_write` in `canary status` until a restart, while the daemon log said a saved change was missing or the commit counter went back. A helper file beside the database, `daemon.db-shm`, which indexes the database's write-ahead log, had been replaced by an older copy, so the daemon read an older state than the one it had just saved. In the one case traced end to end nothing was lost, and the restart recovered every saved change. What replaced the file was not identified. The daemon now keeps that index in its own memory and holds `daemon.db` exclusively while it runs, so there is no `daemon.db-shm` left to replace.

Because the daemon holds the file exclusively, another program normally cannot open it: `sqlite3` and similar tools get `database is locked`, and the daemon carries on. Backup and sync tools that only copy the files do not disturb it. In the rare case another program does get in, the daemon stops sending orders and `canary status` shows `outside_opener` until a restart. Orders already at the broker stay there; change or cancel them in TWS meanwhile, as `canary status` advises. The daemon then keeps a copy of its database files in `damaged/outside-opener-<time>/` in its state folder (`~/.local/state/ibkr/` by default). That copy contains your account data, so delete it when you are done with it. To read the database yourself, use `canary` commands or stop the daemon first. If you go back to v3.35.0, it opens the database this release wrote, also after a daemon stopped without closing, with every saved change.

**Hong Kong and Singapore orders on IBKR.** These orders have not been tested on a live account, only against a simulated broker, so check the exchange, the order type and the price in the preview before you confirm. An order for an SEHK or SGX share, preview included, now goes to that listing's own exchange, because IBKR's SMART router, which picks an exchange for you, does not reach these listings. They go as plain limit orders. IBKR's Adaptive order type, which works the price for you, runs only through SMART, so asking for it on these listings is refused with the reason. While the market is closed, lunch break included, a preview Canary prices from a live quote is refused before anything goes to the broker, and the refusal gives the next opening time. A cross-currency order in HKD or SGD is checked against your per-order limit with a live quote from IDEALPRO, IBKR's currency market. Where IDEALPRO lists no pair (HKD or SGD against NZD or CHF, SGD against CAD), the order is refused and the preview says why.

**Experimental: more of Canary works on OpenD, in part.** This has been tested only against a simulated OpenD, not a live login. On a daemon set to OpenD, the regime reads HYG and SPY from OpenD, but OpenD has no VIX term structure, USD/JPY or gamma, so with those three inputs missing its headline always reads "Market state undefined — data incomplete". Portfolio stress now runs from that regime. Its rows cover only the stocks and ETFs Canary analyses through OpenD, and its market context lacks the same three inputs, so its input health shows as degraded. The market overview shows prices for your held names and the US ETF references, marks the index and futures rows as missing, and draws no price history for OpenD rows. When your login lacks a market-data permission (OpenD calls it a quote right), the regime says which. Orders still cannot be sent through OpenD. `canary status` and the brief no longer list the regime and the market overview under "Not on OpenD". [Canary with moomoo and Futu](docs/docs/start/moomoo-opend.md) has the details.

### Changed

- Orders on Tokyo, Sydney, Hong Kong, Singapore and China A-share listings follow that market's hours. Before, their previews were checked against New York's hours, so one could be refused while its own market was open. Other listings outside the US, apart from Xetra and London, keep New York's hours as before.
- The daemon refuses a request that carries a field its method does not declare, with `bad_request` and "decode params: json: unknown field". Before, the field was dropped and the request ran without it, so a misspelt filter or limit was silently ignored. Update the `canary` command, the MCP plugin and the daemon together, and check any scripts of your own that call the daemon.
- At its first start after the update, the daemon removes the `daemon.db-shm` an earlier version left. If another program still has that file open, the daemon does not start and its `start:` line gives that program's process id: close the program and start the daemon again.
- On OpenD, adding a market, option setups and a bond lookup now say they need Interactive Brokers, instead of reporting the OpenD connection as unavailable. The MCP tools pass on the daemon's reason for every request OpenD does not serve.

### Security

- Canary is built with Go 1.27.4, which fixes GO-2026-6859: an HTTP/1 server in Go's `net/http` can crash from a race when a request body goes over its size limit. In Canary that server is `canary app`, the server the paired phone app talks to, which listens on all network interfaces at port 8765 by default, so a device on your network could crash it. The daemon and the MCP server do not serve HTTP. Go before 1.26.11 and Go 1.27.0 to 1.27.3 are affected; `go version $(command -v canary)` shows which Go built your copy. Update to get the fix.

## v3.35.0 — 2026-11-07 17:02 CET

### What's new

The index hedge now stays available when a book has used all of its loss room, and a forced reduction buys back what the hedge no longer needs. If you hold no index hedge, no order of yours changes. Asking for several reduction plans at once no longer fails. On accounts where the broker reports an exchange rate of 1, reconciliation and the check on position downloads now use a real rate.

**Hong Kong and Singapore shares on IBKR.** Canary now reads SEHK and SGX listings on their own exchange in HKD and SGD: `canary technical 700 --market hk`, `canary technical D05 --market sg`, quotes and history. These reads failed before with "No security definition". Reads of a share you hold follow the same rule, which has not been tested on a live account holding one. Orders on SEHK and SGX listings, previews included, aren't supported yet: Canary doesn't reliably refuse them, so don't rely on a preview and use TWS or the IBKR app.

**Experimental: Canary can read a Futu or moomoo account through OpenD, Futu's local gateway.** A daemon set to OpenD shows account balances and stock and ETF positions, and quotes for the Hong Kong and US markets where your OpenD login has the quote rights, in the terminal and the MCP tools. No other market's quotes have been read. Reading balances and holdings, order and fill history, and converting to the base currency have been tested only against a stand-in for OpenD written for Canary's tests, so check what Canary shows against your broker. [Canary with moomoo and Futu](docs/docs/start/moomoo-opend.md) has the details. Canary cannot place, change or cancel orders through OpenD: it refuses the request and sends nothing to your broker.

If your daemon's environment sets `XDG_CONFIG_HOME` to anything other than `~/.config`, act before you update or your limits stop applying (see Changed). Check the environment the daemon runs in, which can differ from your shell's.

### Added

- `pkg/ibkr`: `ConnectionConfig.FXRateToBase` lets the caller supply a currency's rate when the broker reports a unit rate, for the position download check.
- **Experimental OpenD support.** Set `kind = "opend"` under `[broker]`; OpenD's host and port default to this machine and 11111. Canary uses the login's one real account; with several, it picks none, `canary status` lists them and you set `account` under `[opend]` to its id. A simulated account is never picked: to use one, set `account` to its id. Each daemon serves one broker; to keep IBKR running, give the OpenD daemon its own XDG directories and `CANARY_SOCKET`.
- Through OpenD, Canary reads positions and runs exposure and limit checks for stocks and ETFs only. Options, futures and anything else in the account appear in a separate list as held but not analysed, at the value OpenD reports, unconverted and not checked by Canary. Canary's exposure figures and checks against your limits do not count them, so those figures do not cover your whole account. Holdings outside the account's base currency are converted at a rate worked out from OpenD's own account totals, not a quoted rate; where that is not possible they are not measured, and the checks against your limits report that they cannot judge them. A holding in a market your OpenD login has no quote right for shows the price OpenD reports with the holding, not a market quote, and the brief and quote lookups name the missing right. Daily P&L, the regime, portfolio stress, Edge, reconciliation, statement reporting, borrow availability, earnings, breadth, gamma, the cash sweep, the market overview, the market tape, technical analysis and option chains are not available, and every order is refused. `canary status` lists most of these, and shows OpenD's login state, markets, quotas and quote rights.
- `pkg/futu` is a Go client for the OpenD protocol, and `cmd/opend-sim` is the simulator it is tested against.
- The daemon's `quote.snapshot`, `market.history` and `add.plan` methods take an optional `instrument`, which names a stock by broker and that broker's id, such as `opend` and `HK.00700`.
- `canary technical --market` takes `hk` and `sg`.

### Changed

- **One rule decides an index hedge sale.** A sale is admitted when it lowers the loss in a 10% fall without passing neutral and does not turn a 10% rise into a loss or deepen one; the loss room and the index gap cap no longer refuse it. A hedge sale still needs your confirmation on a paired device and stays within your contract cap. It is a limit at the bid, good for the day, in US regular hours only.
- **A forced reduction buys back a hedge that has passed neutral**, meaning one larger than the book it covers. The buy-back has the reduction's veto window and is a limit at the ask in US regular hours, so a short does not outlive the calls it covered. This is the only automatic hedge order, and a hedge never makes the reduction sell more.
- **A hedge is sized with working sales counted as sold.** A working sale of a line you hold long counts for what remains of it, if selling that line lowers the loss in the fall. A working sale Canary cannot read holds the hedge sale back.
- When Canary blocks broker writes because a committed change is missing from its store, the log names the document and a copy of the store is kept under `damaged/lost-write-<time>/`. Canary also blocks them when the store's commit counter reads older than a commit it saw land. What causes a missing commit is not yet known. Open that copy read-only, because a read-write open empties its write-ahead log; the [storage page](https://osauer.dev/canary/docs/internals/storage.html) says what to do.
- The protection page says that a standing authority needs the daemon: while the machine sleeps, nothing is checked or sent.
- The agentic trading guide starts with how to connect to Interactive Brokers.
- The Chinese start pages use a more readable term for the cash sweep and keep the English term beside it.
- An option without its own implied volatility no longer holds a forced reduction or an index hedge once the loss is over the room. A verdict that is the same at both ends of its volatility band stands; one that differs stays unknown. Inside the room `[mandate.iv_fallback]` decides as before. While such an option is priced on its mark, a hedge sale is sized on the end that loses less.
- Policy files follow `XDG_CONFIG_HOME` as `config.toml` already does, so two daemons can keep separate policies. If your daemon's environment sets `XDG_CONFIG_HOME` to anything other than `~/.config`, copy `~/.config/ibkr/policies/` to `$XDG_CONFIG_HOME/ibkr/policies/` before you update. If you don't, the daemon writes new default policy files there and uses them in place of your limits.
- The `Capabilities` row of `canary trading status` names the kind of preview: `preview=true (what-if)`.

### Fixed

- Several reduction plans requested together no longer fail with "another positions snapshot is in progress". They now wait their turn, and give up only when the request's own deadline passes.
- Choosing Fully armed during a mandate breach is now refused before your device is asked to sign, with the same message the confirmation gives.
- Reconciliation no longer rejects the daily sample as incomplete on an account where the broker reports an exchange rate of 1. The sample takes a live two-sided quote from the same broker session and keeps its source and time, and the log says once when that quote stops or starts working.
- On those accounts a position download missing part of the book could pass the completeness check and be published as current. The check now uses the daemon's stored rate.
- Reads of SEHK and SGX listings no longer fail on IBKR: a resolved listing moves to SMART only when the broker's list of routes for it includes SMART.
- A Tokyo bar IBKR dates to the next session is no longer reported as the close by `canary technical`.

## v3.34.1 — 2026-11-05 11:28 CET

### What's new

Automatic protection can resume after a change of arming blocks an order before it leaves Canary. Existing limits, the drawdown-brake exception and safeguards against duplicate orders stay in force.

### Fixed

- Changing from Fully armed to Protection during an automatic submission no longer leaves the proposal permanently failed when the authority check proves nothing was sent. It receives a new veto window under the existing protection rules; uncertain sends are never retried.

## v3.34.0 — 2026-11-05 09:18 CET

### What's new

**If you have not listed anything under `[authority].pre_authorised` or `[cash].pre_authorised` in your protection policy, nothing changes for you here.** If you have, Canary now also needs a standing authority, a one-time confirmation on a paired device called Protection or Fully armed, before it places those orders itself. Until then they wait for you to confirm them, and `canary proposals status` names them. Today only the Desk console can give that confirmation, so an install without Desk cannot arm yet. An order already at the broker stays there.

### Added

- The Hong Kong and Singapore guide says how IBKR writes a Hong Kong stock code and that HKEX trades through severe weather.
- `auto_trade.pre_authorised_disarmed` in `canary proposals` and a row in `canary proposals status` list the orders waiting for an arming.
- `pkg/ibkr` can ask the broker for earlier days' executions: `FetchExecutionsFiltered` takes an `ExecutionsFilter` whose `LastNDays` fills the filter field Trader Workstation (TWS) API 10.30 added. On TWS server version 203 it returned up to seven calendar days including today, and an empty answer with no broker notice above seven.
- Fills that landed while the daemon was down reach the execution record at the next connect: the first executions poll of each broker session also asks for the last seven days. They count in the record, and `canary reporting costs` shows them as found after their day, never as a cost.
- The `pkg/ibkr` statement-coverage report is published at https://osauer.dev/canary/coverage/pkg-ibkr.html.

### Changed

- **Pre-authorised orders need an arming.** The daemon's scheduler and its final check before the broker both read the standing authority. With nothing armed there is no automatic record and no send. The veto window is the time you have to stop an order before Canary places it: arming starts a full one for every row, disarming ends every running one, and a window from before an arming never carries over, even if the disarm and the new arming both land between two scheduler passes.
- **The forced reduction never sells a long put on an index in the rulebook's hedge list.** The forced reduction is the batch that cuts the book back when its mandate's loss limit is passed. These puts stay whatever they measure as, in a new batch or one held over from before, and their premium still counts against the limit, so the reduction alone may not bring the book back inside it. A row from the premium budget may still name one, and that row waits for you.
- The reduction's send order (nearest expiry first) holds across veto windows. A row whose window has closed waits for a better-ranked row still inside its own, for at most one more window, and not once that line has sold since the row fell due.

### Fixed

- A veto window carried back into the batch could run past its length, which let a newer, later-ranked row go first. It now ends at most one window after the row's return.
- A holding you share with a strategy read as a change to the book, because the mandate's reading splits it while the broker holds it whole, and that held every row of the forced reduction. Quantities are now compared per broker contract.
- A long book with incomplete data no longer makes index puts read as directional bets: the reduction leaves them alone until the data is complete.
- A held row in the paired app said an order outside Canary was working, even when the cause was missing broker data or an unavailable mandate reading. It now gives the daemon's own reason.
- After a crash, recovery no longer reuses a database it cannot verify, and keeps trading authority intact when it rebuilds.

## v3.33.1 — 2026-11-03 21:44 CET

### What's new

The mandate's pre-authorised cuts reach the broker again. An option cut is
sized to the contract cap the order gate applies, its price is judged by the
live bid and ask rather than the last trade, and a row that drops out of the
batch for a moment keeps the veto window it was already given, paused while
it was out. Hong Kong sessions now run through 2027, the industry split
reads State Street's current SPY holdings, and the calendar, broker
reporting and architecture pages describe the product as it is.

### Changed

- The portfolio's industry split spreads SPY over State Street's holdings of 2 Nov 2026 (it was 17 Sep), and `make refresh-fund-sectors` rebuilds that split from State Street's daily SPY holdings workbook and the S&P 500 sector table, refusing to write when fewer than 480 holdings resolve or their weights sum below 99%. QQQ and IWM keep their hand-collected splits and dates: Invesco and iShares refuse scripted downloads. (#45)
- `canary calendar --market hk` and the brief read Hong Kong sessions through 2027 from HKEX's published 2027 holiday schedule (circular CT/077/26), with the half days on Lunar New Year's Eve, Christmas Eve and New Year's Eve; dates in 2027 no longer read as unknown. Tokyo stays covered through 2027 until JPX publishes its 2028 market holidays. (#134)
- [Market calendars](docs/docs/understand/concepts.md#market-calendars) lists all nine embedded calendars with each one's session and the date its coverage ends, and the architecture, updating and Hong Kong and Singapore pages point to it instead of naming three or six markets. (#136)
- [Set up broker reporting](docs/docs/start/reporting.md#sections-to-include) asks for the optional **Interest Details (Tiers)** Flex section and names what reads unavailable without it: the cash interest block of `canary account`, the cash sweep's benefit estimate, the sweep-economics policy check and the cash management rates. (#137)
- The architecture page documents the broker seam as it is: one concrete IBKR connector in the daemon, the per-feature interfaces that slice it for tests, and what a second broker would have to supply. (#138)
- The terminal output of `canary macro`, `canary rules`, `canary rules history`, `canary data health`, `canary reporting status`, `canary reporting performance`, `canary account`, `canary orders open` and the single-order status read is now pinned by golden render tests, so a lost label, column or colour fails the build instead of shipping. (#139, #140, #141, #142, #143)

### Fixed

- An option cut of the mandate's forced reduction is held to `[order_limits].max_option_contracts` per order, as it already was to the money caps. Selling long calls in a book that leans short raises its absolute delta, so the order gate kept the contract cap and refused a cut sized past it at every send; the rest goes in the next cycle.
- A bounded-limit order (the pre-authorised cut's price) reads the exact session's live bid and ask received after the request and is dated by them. Before, its freshness was the last trade's, and a thinly traded option with a live market was refused `quote_stale` at every send.
- A mandate row served again within its breach after it dropped out of the set, was blocked, or was refused at send because it had moved on (`stale_revision`) keeps the veto clock its notice started, by the same one-lot rule as a re-sized row, paused while the row was out so the owner keeps the whole veto window; a row the owner ignored, or that left because proposals were switched off, starts afresh. Before, each such blip, a broker reconnect or a refresh among them, gave it a fresh 30 minutes, and the batch never went. A clock started before the session the row would be sent in still restarts at that session.

## v3.33.0 — 2026-11-03 20:10 CET

### What's new

Canary now serves accounts that trade from Asia: Singapore, ASX and China
A-share calendars beside Hong Kong and Tokyo, a brief whose session row
follows the exchange holding most of the book, every position figure in its
own currency, and a start page for Hong Kong and Singapore accounts. `canary
feedback` turns a Canary defect into a redacted report and a link that opens
the GitHub bug form prefilled. The regime gate and strategy one's screen
arrive as readings; no strategy trades on them yet. Six fixes in the TWS
wire client correct how legacy order status frames, position multipliers,
delayed-data notices and stale quote refreshes are read.

### Added

- Better support for trading from Asia with an Interactive Brokers account. `canary calendar` carries the Singapore (`sg`), ASX (`au`) and China A-share (`cn`, via Stock Connect) sessions beside Hong Kong and Tokyo, with lunch breaks, half days and the exchanges' published holidays for 2026 and 2027 (A-shares 2026 only, until the 2027 arrangement is published). The brief's session row follows the exchange holding most of the book's value, so an account of SEHK, SGX, Tokyo or ASX shares gets its own open, lunch and close at an Asian morning, and a US-weighted book keeps the US session. Position rows show every money figure in the row's own currency; yen and won carry no minor units anywhere. A new start page, [Hong Kong and Singapore accounts](docs/docs/start/ibkr-hong-kong-singapore.md), covers the identical gateway steps, base currency in HKD, SGD and yen, and when to run the brief. `[daemon].log_markets` accepts the three new calendars; the default duty hours are unchanged.
- `canary feedback` and the `canary_feedback` MCP tool compose a redacted diagnostic report (Canary version and build, OS and architecture, daemon and gateway state, the data health summary as source coverage, and an optional error text) and print the GitHub link that opens the bug report form prefilled with it. The "Where did this happen?" dropdown is picked by hand, since GitHub fills only text fields from a link. They file nothing, write nothing and start no daemon, and the report never carries an account id, balance, holding, order reference, host name, user name or home path. The redaction rules the scheduled log monitor applies now live in one shared package that both use. An error that is Canary's own fault (a recovered handler panic, an internal inconsistency) ends with ``run `canary feedback` ``; configuration and gateway errors do not.
- A history read IBKR refuses for want of a market data permission is read again in delayed mode, where IBKR serves the exchange's bars to an account without its subscription. The strategy evaluator sizes a Xetra-listed line on its delayed closes. A line IBKR serves neither live nor delayed still holds its entry, named.
- An earnings override whose date has passed no longer reads as a known date: the name resolves from the providers as if no override were set, and the rules result discloses the elapsed pin. An override for today stays in force.
- Rule 20, "Premium at risk near earnings", acts when a held name carries any long option premium at risk within `earnings_freeze_sessions` of its earnings date, whatever the issuer's size; rule 8 kept freezing only issuers already at rule 1's watch level. The row stays unknown, never pass, while a name with premium has no current date. It alerts by default; the upgrade writes `modes.earnings_premium_freeze` into the owner's policy file at that default. An option buy on such a name carries an advisory preview warning.
- Canary keeps every earnings date a provider publishes, after the day and after the provider stops publishing it. A held name whose date has passed reads "reported on" that date in `canary rules` and the brief until the next date is published, instead of "no date published"; a date the vendor pulls before the day reads withdrawn.
- The regime gate (owner decisions 2026-11-03): three readings on the latest settled US close, SPY above its ten-month average read daily, more than half of S&P 500 stocks above their 50-day average, HYG above its 50-day average. Three on: on, full scale; two: half; one or none: off, no new entries and no adds. A reading flips only after two consecutive closes agree; one more than a session old, or missing, counts off. `canary mandate` and `mandate.risk` (`regime_gate`) show it. The upgrade writes `[mandate.regime_gate]` (breadth 50%, half scale 50%, one session, two closes) and `[mandate.reduction]` into the owner's policy file once, with the decision's date. No strategy in the register reads the gate yet.
- Strategy one's screen, `canary strategy-one` and `strategy.one` (rule `strong-names-v1`; owner decisions 2026-11-03): over the S&P 500 constituents the breadth engine keeps, eligible names (price at least 10, 20-session dollar volume at least 20 million, volatility at most 70% a year) in a rising trend are ranked by their 126-session return over SPY's. The top 20 make the watch list, the top 8 the leading set; a leader 3% to 12% under its 10-session high gets a trade plan, sized to lose 0.5% of the risk base at a stop 2.5 average true ranges under the entry, at most 5% of it per name, times the regime gate's scale. The rule's numbers are compiled with it. No register entry names the rule, so it holds no risk allocation and every plan buys nothing.
- The Go client exposes `VetoProposal` (`trade_proposals.veto`), so Desk's console and companion can stop a pre-authorised submission on the owner's act. It stays outside the MCP catalogue.

### Changed

- The mandate's forced reduction cuts the cheapest relief first: the most of the loss measure removed per unit of market value given up, so a deep out-of-the-money option is cut before a dated one and both before shares (owner, 2026-11-03). It replaces the largest premium at risk per name. The batch is sent nearest expiry first, options before shares, the cheaper relief first within one expiry; expiry cuts still lead. A pre-authorised cut gives half the way from the mid toward the bid after the open, within the line's spread cap and a worst price 25% from its mark, and goes at the mid beyond them. An option cut whose spread is beyond its cap goes at the bid when that gives at most 2% of the loss measure the cut removes (`[mandate.reduction] cheap_leg_give_pct_of_loss`); otherwise at the mid.
- The optional Wall Street Horizon earnings feed is checked once for the account, at startup and then daily. While the account holds no WSH subscription, no symbol sends a WSH request and Nasdaq answers alone; a subscription added later is found at the next daily check. Before, an unentitled account paid one contract lookup per held name every five minutes.
- `canary rules` and the brief no longer tell the trader to type an earnings date with `canary settings`. An unresolved name reads its outcome and that rules 6-8 and 20 stay unknown, never pass. The settings key remains for the owner and is documented in the settings reference only.
- The hold on Fully armed reads the mandate: each breach episode of the mandate's loss room holds full automatic scope at protection (`held_by: "mandate_breach"`) until the owner confirms full again on a device once the book is back within the room, and confirming full is refused while an episode is open. The `[capital]` ladder's drawdown brake no longer gates arming; it still blocks hand orders that add risk (owner, 2026-10-31: one loss ladder).

### Fixed

- Order status frames in the legacy layout (API server versions below 203) are read in the broker's field order: the last fill price and the client id come after the parent order id. Before, a bracket child with no fill recorded its parent's order id as its fill price, and a working child could read as a manual TWS order.
- A market data type notice (live, frozen, delayed) reaches the handlers registered for it, so snapshot reads report whether the quote was delayed instead of an unknown type.
- A stock, cash or bond row in a `reqPositions` answer carries one unit as its multiplier, as the streaming portfolio rows do. Before, every such row read a multiplier of 100 because the broker sends the option slots empty for every security type.
- A market data line refreshed after going stale forgets its cancelled request id. Before, a "no security definition" or "not subscribed" answer queued for the cancelled request was read as the verdict on the replacement, which then stood as absent for up to thirty minutes.
- A paper order gate that names its connection by endpoint alone is checked against the connected host and port. The daemon always supplied host and port as well, so no order was affected.
- A WhatIf preview answered in the legacy openOrder layout (API server versions 145 to 202) is matched to its order by the server version instead of a guess at a version field, which took the preview's conId for the order id and let the preview time out.

Order limits and explicit broker-confirmation requirements are unchanged;
the mandate's reduction pricing above is the one change on an order path.
Standard binaries and all MCP tools remain read-only.

## v3.32.1 — 2026-10-31 09:03 CET

### What's new

Canary checks completed fills from other trading clients before granting
protective-put coverage and records opening permission only when the
preview’s position evidence stays valid. `canary status` now names Canary's
overall health and puts the reason for attention first.

### Fixed

- Protective-put checks now catch completed share sales and put purchases from other trading clients, so old position data cannot grant too much coverage.
- Opening-permission checks no longer mistake a closing preview for permission to add exposure when positions change or lag. Older replies cannot replace newer evidence; a later denial blocks opening or increasing orders before transmission.
- Failed background history refreshes retain their full retry interval after the request finishes. Replies from a previous broker session cannot clear the current session’s stalled-history state.
- History requests for options, unsupported security types or undated futures now return `bad_request` with an explanation.
- NY Fed calendar reads follow the published previous-month link when the landing page advances before the current month ends.

### Changed

- `canary status` replaces the "IBKR Gateway" headline with "Canary" and "Next concern" with a "Reason" immediately below it. The colour legend describes overall status; existing diagnostic rows and warning colours remain.
- Old phone-delivery reports begin with "Current delivery unknown" and keep their dated evidence. They no longer tell you to enable notifications based solely on an old report; current reports keep that instruction.
- The execution row states the required Master API client ID without implying it is misconfigured merely because no other-client fill has arrived.
- Updated the HTTP server dependency to HyperServe v2.2.2.

Trading limits and explicit broker-confirmation requirements are unchanged.
Standard binaries and all MCP tools remain read-only.

## v3.32.0 — 2026-10-30 18:52 CET

### What's new

Protective puts now account for puts already ordered and shares already
scheduled for sale before they qualify as protection. The mandate measures
an index hedge against the index funds it protects, and statement refreshes
stop storing duplicate copies of unchanged rows. Older supported databases
can complete their upgrade and start the daemon. Standard binaries and all
MCP tools remain read-only.

### Changed

- The mandate's index gap now moves broad index funds and their index futures hedge together and applies the gap cap to their net loss. A hedge can reduce the measured index gap; hedging past neutral remains constrained.
- Daily statement refreshes no longer reassign every unchanged row to the newest Flex report. Statement dates and coverage still follow the newest report.
- The database stores each distinct statement-row version once. The first start after upgrading removes duplicate copies and compacts the database, so startup can take longer for a large database; distinct corrections and retained original reports are preserved.

### Fixed

- Multiple put purchases can no longer reuse the same shares to bypass option-addition limits. Pending put buys and share sales, including stops, reserve that coverage; uncertain order or fill evidence prevents the exemption. Properly covered puts remain eligible under the existing rules, and no policy limit changes.
- Add's put sizing now uses the same remaining share coverage as the order checks, including working orders. When that evidence cannot be read, Add reports coverage as unavailable.
- Upgrading an older supported database no longer stops daemon startup with `prepared schema maintenance has invalid target version`.
- Order and policy guides now describe the opening direction of daily permission checks, protective-put coverage, and the reload rules for Add's selection bands. Earlier storage notes now distinguish removal of Canary's own database readers from protection against arbitrary readers, and a WAL reset from a checkpoint.

### Security

- Updated the relay development tooling's undici dependency to 7.30.1, addressing five upstream advisories affecting response parsing, TLS, WebSockets and caching.
- Selecting a paper account can no longer replace the saved live-account holdings list used by the repository privacy check.
- Broker messages reject out-of-range message codes and empty frames before sending bytes. FINRA publication discovery validates complete link targets, and website copy checks decode character entities once.

## v3.31.0 — 2026-10-30 09:03 CET

### What's new

Add now offers protective puts for shares you hold, and the call and put
bands it uses live in your opportunity policy, where you can change them.
You can lift the volatility budget from Desk's console after confirming on
your paired device. Canary's own privacy check and log monitor no longer
open the daemon's database. The daemon recovers from a lost save without a
restart and limits the database log retained after a reset. Standard
binaries and all MCP tools remain read-only.

### Added

- You can lift the volatility budget from Desk's console: Desk shows the exact override, you confirm it with Touch ID or Apple Watch, and Canary checks that signature against your paired device before granting it. It covers `mandate.vol_target_pct` only, expires like any override, and `canary mandate` says it was granted from the console. `canary policy override` in a terminal still works as before.
- Add offers protective puts. `canary add market` with `"right": "P"` lists, for each horizon, the put whose delta sits nearest its band, and `put_cover` says how many of your shares are still uncovered. `canary add call-plan` sizes a put within those shares and says so with `cover_capped`. The order gates are unchanged.

### Changed

- An override of `mandate.vol_target_pct` now also lifts the premium limits on your own option buys while it runs. The drawdown brake at the 30% maximum loss, the owner sleeve's stop, every order cap and the override's expiry still apply.
- `canary setups evaluate` outside the regular session now answers with the last session that closed, read at its close (`evidence_kind` `last_session`), instead of an unavailable result. No setup is live in such an answer; a replay (`--at`) outside the session stays unavailable.
- The horizons and delta bands Add uses for calls and puts now live in `opportunity-policy.toml` under `[add]`. Canary writes today's values there at startup when the file has none, and uses yours once you change them. An edit applies at the next reload and needs no higher `policy_version`. A band Canary cannot use is reported, and Add keeps Canary's bands until it is fixed. Each row's `delta_band` now also carries its `target`.

### Fixed

- Canary's pre-commit account-data check and log monitor no longer open `daemon.db`; the check asks the running daemon instead. The daemon warns once, naming the process, if another program opens the database. This removes the known Canary readers; it does not prevent arbitrary external readers.
- Buying a put that protects shares you hold is no longer refused as an option addition when the book's premium is over its budget. Such a put counts as a hedge as long as your long puts on the name cover no more shares than you hold.
- A strategy or mandate line whose daily history IBKR refuses for want of a market data permission is no longer asked for every 15 minutes and after every reconnect or restart. Canary warns once, says to add the exchange's market data subscription at IBKR, and asks again once each trading session.
- Futures that IBKR once refused for want of permission no longer stay refused after you enable them. The daily check can be turned down for another reason, such as its price; that answer no longer confirms the old refusal, so the index hedge's own preview asks IBKR again.
- An accepted preview that only reduces or closes a position no longer shows its product class as enabled. IBKR lets an account close what it can no longer open, so only an opening preview shows the permission.
- Selling part of a share line that a stop covers only in part now counts the uncovered shares as sold first. Plans and the forced reduction had counted the stop's loss falling with every share sold, though it stays whole until the sale reaches the covered shares.
- The index hedge plan counts hedge sales already working as sold. It had sized on the held book alone and could offer a sale that placement then refused as past neutral.
- After a daemon restart that lost its last save, Canary could stop saving its drawdown and capital state until the next restart. It warned every few seconds, and the high-water mark stayed where it was. It now reloads the saved state when that happens and saves again. It warns once when saving fails and once when saving works again.
- The daily futures permission check could show futures enabled while you held a short Micro S&P future. Its one-contract buy then closed the short, and IBKR accepts a close the account may no longer open. With a short held, the check now previews a sale, which opens.
- A quote for a stock IBKR no longer knows asked IBKR for its daily history six times every five minutes. IBKR's "Unknown contract" answer now counts as having no definition for the contract: Canary asks once, tries a renewed identity, and asks again for that quote after thirty minutes.
- The daemon limits the database log (`daemon.db-wal`) retained after a WAL reset to 64 MiB. Active readers or transactions can keep it larger between resets; a checkpoint alone does not guarantee a smaller file. The daily statement refresh also writes less to the log.

## v3.30.0 — 2026-10-29 12:50 CET

### What's new

You can now close an index hedge from Canary:
`canary proposals reduce --con-id ID --include-hedges` buys back held
Micro E-mini S&P 500 futures. The hedge plan only suggests a sale Canary
will accept, and tells you what's holding it back. The daemon also clears
out its own old policy backups, and `canary app` cleans up after a crash.

### Added

- The daemon deletes policy backups it made more than 30 days ago, keeping the newest five for each file (owner decision 2026-10-29 10:59 CET). Backups you made yourself are never touched.
- `canary app` deletes temporary files left behind when a save was cut off by a crash or power loss.

### Changed

- The `canary_trading_status` MCP tool now explains the broker permission fields it returns.

### Fixed

- If you deleted the `[mandate.index_hedge]` table from your risk policy, v3.29.1 could add it back at the next start. It now stays deleted.
- Buying back a held hedge with `--include-hedges` failed at the preview step in v3.29. It works now.
- The hedge plan (`--mode hedge`) could suggest more contracts than Canary would then let you sell. It now stops at what your mandate limits allow and names the limit.

Nothing else in the order path changed.

## v3.29.1 — 2026-10-29 09:00 CET

### What's new

Canary learns from IBKR which product classes the account may trade, starting
with the futures used by the index hedge, and refuses an opening order in a
class IBKR does not allow before it reaches the broker. Index-hedge orders in
Micro E-mini S&P 500 futures now reach IBKR; in v3.29.0 they stopped inside
Canary.

Daemon start also writes the volatility fallback and a 25-contract hedge cap
into a risk constitution that already has a mandate. Standard binaries and all
MCP tools remain read-only.

### Added

- Canary learns the account's trading permission per product class from IBKR's answer to a preview (owner decision 2026-10-29 07:14 CET). The daemon checks futures at each start and then daily with a preview of one Micro E-mini S&P 500 contract that sends no order; options, stocks and bonds are learned from your own previews. `canary trading status` shows each class and `canary status` a `Broker access` line, in yellow while a class is not enabled. An opening or increasing order in such a class, the index hedge included, is refused before the broker with `broker_permission_not_enabled`.
- When the futures check gets no answer from IBKR, `canary status` shows why and the daemon tries again ten minutes later. The first check after a start no longer waits ten minutes when the gateway connects late.
- A stored refusal for options, stocks or bonds no longer blocks your own preview of an opening order in that class. The preview still asks IBKR; an accepted answer marks the class enabled, and a refused or missing answer keeps the refusal.

### Changed

- Daemon start writes `[mandate.iv_fallback]` (bands 65, 15 and 8; tiers 5 and 20) and `[mandate.index_hedge] max_contracts = 25` once into a risk constitution with a written `[mandate]`, after a backup and with a higher `policy_version` (owner decision 2026-10-29 07:06 CET). A commented-out proposal of either table is activated in place; a table the owner wrote is kept, and one deleted afterwards is not written again. Placing a hedge still needs the trader's request and device confirmation.

### Fixed

- A Micro E-mini S&P 500 limit order for the day now reaches IBKR. In v3.29.0 the index-hedge review and sale stopped inside Canary with an unsupported security type error. Other futures order shapes are still refused before the broker, and nothing else in the order path changed.

## v3.29.0 — 2026-10-29 06:55 CET

### What's new

Compare reduction plans against both index directions, remaining loss room and
quoted trading costs. An index-hedge plan prices whole Micro E-mini contracts.
Optional IV-fallback policy can retain a mandate measurement when a held
option lacks its own volatility, with the source and uncertainty shown.

This release also fixes current premium-cap enforcement, partly filled option
modifications, mandate stop coverage and unavailable proposal measurements.
Standard binaries and MCP remain read-only; broker writes retain their gates.

### Added

- Optional `[mandate.iv_fallback]` policy judges mark-implied volatility using two band-edge scenarios and the owner's uncertainty limits (owner instruction 2026-10-28 08:51 CET). CLI and MCP report the source, optional source clock, endpoint outcomes and tier. Without the table or a required key, the earlier unknown result remains.
- Portfolio and named-proposal plans compare an index fall and rise, the loss measure against remaining room, and quoted half-spread trading costs (owner decision 2026-10-28 13:13 CET). Missing figures retain their reasons; a missing quote makes total trading cost unknown.
- `canary proposals reduce --portfolio --mode hedge --plan` sizes a Micro E-mini S&P 500 hedge to offset the modeled index-fall loss in whole contracts, using the front quarterly outside its expiry week (owner decision 2026-10-28 13:17 CET). Plans cannot submit an order.
- Optional `[mandate.index_hedge] max_contracts` records the owner's maximum hedge size for placement (owner decision 2026-10-28 20:07 CET). The installation template leaves it commented out; the hedge plan can price without it. Opening or increasing a hedge requires that written limit, the ordinary authority and confirmation gates. Installation does not activate the table.
- Authorized index-hedge sales can be reviewed and submitted through the existing gated CLI path. Reviews use a DAY limit at the bid during US regular hours; held hedges can be bought back through an explicit single-holding reduction. Other futures orders remain unsupported.
- Held-hedge reviews report when a roll is due or the unhedged book no longer needs the hedge. These flags take no automatic action.

### Changed

- Held Micro E-mini futures count at their contract multiplier in index stress, net delta and the mandate loss measure (owner decision 2026-10-28 20:07 CET). Without full stop coverage, their adverse-shock loss spends loss room; effective full stops use their distance at the multiplier.

### Fixed

- Hedge sales that increase the loss measure retain risk-addition gates; reducing the index-fall loss alone does not grant a drawdown-brake exemption.
- Futures submissions recheck permitted session hours and aggregate pending hedge commitments at the final send boundary.
- Hedge plans use the held contract's valuation when sizing an increase, so a newer quote cannot push the modeled book past neutral. Selecting a contract outside expiry week no longer changes the ordinary front-contract cache.
- IV-fallback reporting identifies the two band-edge outcomes and their half-spread, rather than presenting the half-spread as an error bound around the base estimate.
- Futures measurements retain missing contract evidence as unavailable, and planned changes to stopped positions use the same loss measure as the equivalent held book.
- Option purchases apply the current per-name and portfolio premium caps after a policy or configured regime change, including at the final send check. Previously, a retained exposure could keep the earlier caps until its next measurement. (#128)
- Partly filled option purchases can change their remaining limit price when holdings agree with the broker fill evidence. Staging a modification no longer mistakes its own journal update for a new fill. (#129)
- Root CLI help describes the mandate's loss-room headline, matching the command output, dedicated help and MCP description. (#130)
- In the mandate loss measurement, mutually cancelling stop orders no longer count as independent protection for the same shares. Uncovered shares remain identified. (#131)
- Named proposal plans report rows as unpriced when the required mandate measurement is unavailable, including their counts and per-row blockers. (#132)
- Option-plan trading costs use quotes for each exact contract when position rows lack bid and ask.
- Option-only underlyings can provide their regular-session close as position context; close lookups preserve listing currency and known index identity.
- Hedge-unwind flags retain long futures when assessing the book without short hedges.
- Net reduction sizing counts locked core holdings when choosing direction and size, while leaving them untraded (owner decision 2026-10-28 12:04 CET). Locked hedges remain excluded from that direction, preserving the earlier owner decision; longs and all modes retain their behavior.
- Net reduction reviews identify the direction-setting scope and state that locked holdings are never traded.
- Sales in named-proposal scenarios preserve the per-unit premium or stop loss of the remaining holding rather than diluting it.

## v3.28.0 — 2026-10-28 08:22 CET

### What's new

Compare historical option-exit rules against statement trades, inspect option
results beyond the first page, and read the current and previous session's
account-value history. Missing history and reconciliation limits remain visible;
a replay is a historical simulation, not a forecast or an order instruction.

Holding locks now cover a whole name across its contracts. Proposal reviews
show an index-fall comparison when the required evidence is available.

This release includes the owner's previously approved risk-policy changes
below. Installing it does not arm automatic trading. Standard binaries and
every MCP tool remain read-only; broker writes retain their separate gates.

### Added

- Historical option-exit replay through `canary edge replay`, with dated market evidence, retained inputs and explicit missing-history and reconciliation results. Live option rolling and cooling-off remain design work, not execution features in this release.
- Option-list pagination in CLI and MCP. `canary edge --all-options --json` retrieves all rows while counts and known totals cover the entire result.
- Intraday account-value history for the current and previous US equity sessions. It is display evidence, not an input to trading decisions.
- Proposal index-loss estimates and `canary proposals reduce --portfolio --plan --proposal KEY` to price a selected group. Stops and trails remain unknown because their execution depends on a trigger; plans cannot be submitted.
- Mandate exposure by underlying and in total, including delta, beta-adjusted delta, gamma, theta, vega and premium at risk. Unavailable figures retain their reasons.

### Changed

- Holding locks apply to every held contract of a name, including a later rolled contract (owner decision 2026-10-28 06:41 CET). A lock on a name no longer held remains recorded and is labeled accordingly; direct single-holding reductions retain their existing behavior.
- The mandate headline now compares option premium at risk plus losses to working stock stops against remaining maximum-loss room (owner decision 2026-10-27 19:50–19:52 CET). Unstopped shares are named rather than assigned an invented stop loss; volatility remains visible for sizing.
- Forced loss-budget reductions target the largest premium at risk per name until the book fits 95% of loss room, superseding the former allocation order under that same owner decision. Gap, expiry, sleeve-stop, veto and device-confirmation gates remain binding.
- Risk-adding option purchases use the premium limits; a loss-room or volatility judgment remains a warning when those limits permit the buy (owner decision 2026-10-23 18:22 CEST). The migration writes the new per-name `option_name_act_pct` policy key at 15. Held protection premium counts in the name and portfolio measurements (owner decision 2026-10-27 19:52 CET); the existing protective-put entry exemption remains.
- An owner override of `mandate.vol_target_pct` can lift the additions gate until expiry. Other applicable loss, premium and order limits, sleeve stops and device confirmation still bind, with existing hedge and reduction exceptions retained; installation creates no override.

### Fixed

- Mandate evaluations are bound to the broker account, session and position evidence that produced them. Reconnects and book changes invalidate old readings before admission or reduction uses them.
- Risk-adding option purchases count pending buy commitments against the existing premium caps, including uncertain sends. Unresolved fills and unpriceable pending combo exposure hold further additions until the evidence is sufficient.
- Held, deactivated or not-yet-activated stop children no longer count as effective stock protection.
- Proposal index-loss comparisons become unavailable when their retained mandate evaluation exceeds the existing freshness limit, including previously cached figures.
- CLI reduction reviews show the projected after-delta and untouched holdings, with explicit unlocked-book scope for net reductions.
- Partially stop-covered shares now contribute the covered loss to the mandate while the uncovered portion remains identified.
- Reductions capped by working orders report relief for the quantity actually reviewed rather than the original larger allocation.
- Option-exit replay refuses an explicit date window when its required baseline is missing. A reopened position no longer inherits a previous closed cycle's profit-trail high; historical adds reset that high when the position changes.
- Reconciliation uses the single-day statement's closing basis and tolerates sub-cent closing dust without requiring an unrelated live currency reading.
- Edge retains statement evidence through nightly reports, includes the final statement day's executions, and counts option closures by expiry, exercise or assignment without moving the same quantity twice. Option-leg results do not include the resulting stock position.
- Cash-sweep selection compares earnings after fees with leaving the money in cash, and remembers fee evidence across daemon restarts.
- Broker transport sends waiting behind a pause end with their session; the next account-summary read retries a failed cancellation. Closed-session US cash-index quotes preserve the regular close and its predecessor.
- MCP order-status sanitization now covers attached protective stops while preserving typed state and error codes.

### Security

- Updated `golang.org/x/net` to v0.62.0 for GO-2026-6860.

## v3.27.1 — 2026-10-23 12:16 WEST

### What's new

Canary keeps option quantities and underlying position capacity reserved while
an exercise is unresolved. The human-only reconciliation command
requires a matching IBKR statement record, updated holdings and confirmation
that the exact request is fully resolved. Uncertain requests stay blocked.
Older exercise requests without the required record remain blocked; this
command cannot clear them.

Existing trading limits are unchanged. Standard binaries and all MCP tools
remain read-only.

### Fixed

- Budget reductions exclude locked holdings while still counting their exposure. Automatic budget reductions recheck the keep list before sending and stop if it cannot be read.
- Selling a holding cannot cancel an attached protective stop while its entry is still unfinished, including after a partial fill.
- Changing a partly filled order preserves the requested remaining quantity when converting to IBKR's total quantity. A fill arriving during review invalidates the change before sending.
- Automatic strategy pricing requires current, live quotes during each leg's trading session. Delayed, frozen or old quotes cannot authorize an automatically priced order.
- Pending exercises reserve capacity across restarts and block competing orders, including combo legs and unacknowledged orders. A fill notification alone cannot free capacity before holdings reflect the exercise.
- Exercise recovery consumes matching broker evidence only once and refuses incomplete or ambiguous evidence. CLI help, JSON errors and documentation explain how to inspect unresolved requests and reconcile a completed exercise.
- EUR bill quantities now use IBKR's units of EUR 1,000 face value, keeping cash-sweep sizing, previews and holdings valuation consistent.
- Missing IBKR order-preview figures remain unknown instead of becoming zero. A commission-only broker preview can bound the fee when supplied in the cash currency with no commission range.

## v3.27.0 — 2026-10-23 08:14 WEST

### What's new

Review a stock addition with optional protection for the added shares, discover
long calls across four horizons, and size a selected call against a budget.
The Add CLI now includes request fields and copyable JSON examples.

Choose holdings to keep out of bulk and automatic reductions. Plan a trim of
net exposure, long positions, a sector or higher-beta holdings before creating
an order review. A plan cannot be submitted.

Existing written limits are preserved. The policy migration adds missing
reduction-allowance fields and advances the policy version. Standard binaries
and every MCP tool remain read-only; order previews and execution retain their
separate authority gates.

### Added

- Stock Add plans and exact previews support an optional attached stop for the added shares. The stop stays held until the entry fills completely; it does not replace protection for existing shares.
- Call discovery resolves actual broker contracts and respects each option class's session. Outside the session, it labels frozen broker quote evidence as planning data rather than an executable quote.
- Holding locks exclude chosen hedge and core lines from portfolio sweeps and automatic reductions. An explicit single-holding reduction remains available.
- Portfolio reductions support net, long-only and all-position plans, with sector and beta filters. JSON responses identify untouched holdings and report the estimated index-loss comparison.

### Changed

- Percentage reductions now use a worst-price limit instead of the earlier midpoint band: the new policy fields default to 1% for stocks and ETFs, and 5% for options with at least one tick of allowance. Review that limit before confirming.
- Call discovery targets delta 0.50–0.70 through 21 days to expiry, 0.35–0.50 from 22–45 days, and 0.25–0.40 beyond 45 days. Longer horizons therefore select lower-delta calls.

### Fixed

- Reductions reserve quantities committed by Canary's working orders, including combo legs, and wait when known fills and position evidence disagree. Ordinary order placement enforces the same reduction-token quantity and reviewed-price checks.
- Saving holding locks waits for an in-flight broker transaction, and automatic reductions wait if the keep list cannot be read. Saving a lock does not cancel orders already sent.
- Add discovery retains complete slow replies, searches farther when nearby calls are unsuitable, and stops when its caller disconnects. Stock quote reads preserve native currency.
- Statement reconciliation compares equity using statement-closing prices and FX while retaining broker precision.
- Add subcommand help now shows its own JSON request schema and examples without reading stdin or contacting the daemon.

### Security

- Updated the HTTP/2 dependency to golang.org/x/net v0.60.0.

## v3.26.3 — 2026-10-21 08:06 CEST

### What's new

Installation now explains when your terminal still selects an older Canary, and app restarts preserve paths containing spaces and refuse to cross profiles.

**Upgrading from v3.26.2 or earlier:** if your app uses spaced paths or separate HOME/XDG profiles, run `canary update --no-restart`, then run the newly installed `canary restart` from the original app profile. The older updater's in-process restart logic cannot acquire this fix during activation.

### Fixed

- The installer warns when an older executable wins on PATH and gives an absolute command for the installed version (#122).
- MCP setup preserves a validated stable launcher symlink across managed version-directory upgrades. Existing affected configurations need `canary setup claude-desktop` once through that launcher, then a full host restart (#123).
- App restart preserves argument boundaries, including paths with spaces, and gives an exact app recovery command when resume fails (#124).
- Readonly shell startup files no longer abort installation after replacing the binary; the installer prints the manual PATH step and continues initialization (#125).
- Troubleshooting no longer advertises unsupported native Windows Claude Desktop setup (#126).
- App lifecycle commands refuse a different or unverified HOME/XDG profile before stopping processes. Saved supervisor recovery now checks profile identity; older records need explicit recovery with `canary setup app` from their original profile (#127).

### Security

- Builds require Go 1.27.3, which fixes the certificate-verification vulnerability GO-2026-6809 in the Go standard library.

## v3.26.2 — 2026-10-20 21:34 CEST

### What's new

MCP clients can now select the existing UK market route for technical analysis.

### Fixed

- Technical analysis now advertises the supported UK route in its MCP schema and CLI flag help, including the London exchange and currency defaults in MCP (#121).

## v3.26.1 — 2026-10-20 15:57 CEST

### What's new

The daemon keeps managing its protective stops after it moves between TWS and IB Gateway and after a restart: it can resize a stop, resize it again and cancel it, whichever app or daemon process placed it.

A live strategy's kill rule now measures only its own account's evidence.
Each decision's mark is kept for one account, its paper or live mode, the
strategy and the traded line, so a mark another account, the other mode or
another line left for the same month no longer counts as this one's. Marks
kept by earlier releases name no account; they stay in the daemon's event
log for audit and are not counted, so after the upgrade each live entry's
drawdown is measured afresh from its current account's own fills.

`canary status` on a gateway that is not connected now prints the daemon's
own verdict on its last connect attempt as a `Last attempt` row: no IBKR app
running, a refused port with the setting to check or the port to pin, a
handshake that did not finish, or a port that drops connections, each with
the next step. `canary strategies list` and the `canary_strategies` MCP tool
now say when the account's positions could not be read, and why, instead of
reporting that no strategies exist.

On Linux, `canary stop`, `canary restart` and the restart after `canary
update` now read which process holds the daemon's lock from `/proc` instead
of running `ps`, so they work on Alpine and other BusyBox systems and on
images without `ps`. The identity check is unchanged: Canary still signals
only a process that runs `canary daemon` and refuses an unrelated or
unreadable one. The security policy and help now say plainly what the
standard build does: it previews orders and refuses to place, change or
cancel them.

### Fixed

- A status arriving during an order-change preview no longer disappears. Canary marks the result uncertain, blocks the stale change and refreshes broker inventory before another preview; it never treats an ambiguous preview callback as a real cancellation or fill.

- Order changes and their previews recheck broker identity immediately before sending. Conflicting reports during preview now block a change, and an order refused before sending no longer counts as placed. Existing account, client, freeze and confirmation gates remain binding.

- After the daemon moved between TWS and IB Gateway, a stop it had placed through the other app could be changed once and then no more: the broker's acknowledgement of the change was dropped because it arrived on the other socket, the order stayed "send attempted", and the next resize or the owner's cancel was refused as "order is not cancel-eligible"; a fill reported after the move landed on a second journal row. v3.25.4's note that such stops "can be changed or cancelled after the daemon moves" held only for the first change. Now the broker's acknowledgements, status and fills for that order reach its one journal row, so a stop can be resized, acknowledged, resized again and cancelled after the move, in both directions. They are matched only on exact broker evidence: the same account, trading mode and client ID, and the order's permanent ID (or, before the broker first acknowledged it, its order reference and order ID), with nothing else in the journal contradicting them; hand orders, other clients' orders and anything ambiguous are never adopted. An order the broker never acknowledged takes its permanent ID only from the broker's open-order report naming its order reference, never from a status or fill matched by order ID alone, which could belong to another order (the v3.25.4 review's finding 2).
- After a daemon restart, changing an open order an earlier daemon process placed, such as the protective stop guard resizing a stop placed the day before, failed with "explicit order ID is behind the consumed request/order frontier". An order the broker reports on the current connection for the daemon's client ID and account may now be changed, when the report names the journal row's permanent ID, account and order reference; the broker connection compares them again when the change, and its preview, are sent, and a cancel is checked again at the send. A change or cancel of an order an earlier process placed waits, refused in plain words, until the broker has reported it on the current connection, and nothing changes for a daemon on client ID 0, where hand orders report the same client ID (#120).
- A live strategy's kill rule could read 0.00 K, not breached, past its
  bound: its marks were kept by strategy and month alone in a state database
  that outlives an account change, so account A's mark of a month marked
  account B's month and B's own drawdown was never measured (the v3.25.4
  review's finding 1). Marks and their lookup now bind to the account, its
  paper or live mode, the strategy and the line's contract id; a month is
  still marked once within its scope, and marks read back after a restart
  under their own scope only. While the account or its mode is not resolved
  nothing is measured or kept and a live entry holds, naming the account.
  Unscoped marks from earlier releases are kept as written and never count
  for any account. A mark is no longer kept while its entry's order journal
  cannot be read.
- `canary status` no longer hides the known repair instruction on a first
  run: the OFFLINE view showed only `Broker data connection unavailable`
  although the daemon had already named the missing IBKR app or the refused
  pinned port and what to do (the v3.25.4 review's finding 3). The
  `Last attempt` row prints that verdict as written for every disconnected
  phase, not only a rejecting port; a handshake still in flight shows it in
  place of the generic checklist, so the advice appears once. Exit codes and
  `status --json` are unchanged. The no-app hint now says Canary will
  reconnect, as the troubleshooting guide already quoted it, instead of the
  retired executable name.
- `canary strategies list` and `canary_strategies` no longer read an
  unavailable positions read as an empty book (the v3.25.4 review's
  finding 4). With no account selected, a mismatched or conflicting account,
  an unfinished portfolio download or a stale receipt, the list printed "No
  option strategies can be grouped safely." and the JSON and MCP result held
  `null` strategies and a zero time with no reason. Both now carry the
  positions read's `authority` block (scope, availability, freshness,
  reason) and a `strategies` list that is never `null`; the text view prints
  the data note and `Option strategies unavailable.`, keeps rows a stale read
  retained under that note, and names the account. Like `canary positions`,
  an unavailable read exits 0: the read worked and says what it could not
  establish.
- `canary stop` and `canary restart` failed on Alpine Linux (BusyBox `ps`
  rejects `-p` and `-axo`) and reported only `exit status 1`; the daemon kept
  running. Linux now reads `/proc`; macOS still uses `ps`. When a process
  cannot be inspected, the refusal names the cause, including `ps`'s own
  error, and says that nothing was signalled. Under qemu-user emulation the
  daemon is recognised through its interpreter, which the kernel names;
  other emulators are refused. The v3.25.4 review's finding 5.
- SECURITY.md, the README and the order guides said the standard build has
  no order preview. It has: `canary order preview` asks the gateway for a
  what-if check, which creates no order, and it and the proposal and
  opportunity previews mint tokens only a trading build can submit. The owner kept
  preview in the standard build (2026-10-20); the docs now say so, and so do
  `canary --help`, `canary order --help` and `canary proposals --help`. In
  the standard build `order place`, `modify` and `cancel` now refuse with
  "order writes are unavailable in this standard build" instead of a bare
  "trading disabled". MCP still has no preview or execution tool, now
  checked by the methods each tool can call. The v3.25.4 review's finding 6.

## v3.26.0 — 2026-10-20 13:50 CEST

### What's new

`canary status` now says in plain words which TWS or IB Gateway settings
differ from what Canary needs. A few seconds after each connect the daemon
reads the application's API settings once, on the same separate short-lived
connection `--gateway-diagnostics` uses, and prints the result as a
`Gateway setup` row: `as expected`, or one short sentence per difference,
each naming the setting as the application labels it and what it costs
(`Master API client ID is not 15: orders and fills from TWS or other apps
stay unseen.`). It checks Read-Only API, the master client id, open-order
download, rate-limit rejection, loopback trust, the API log level and
market-data logging, and the daily auto restart. Canary never changes a
setting.

It also carries a recovery fix. When IB Gateway answered the daemon's request for the open
orders after its deadline, as it did during IBKR's nightly reset on 20
October, the daemon could not read open orders on that connection again: the
order reconcile and the protection alerts read nothing until a restart. The
daemon now redials its connection when that happens. A late answer to the
executions poll is named as such instead of logged as an unknown message.

### Added

- The `Gateway setup` status row and its `gateway_setup` JSON field (`state`
  as_expected, attention or unknown; `notes`; `as_of`), read once per session
  after the connect. A setting the broker does not report is never a
  difference.
- `status --gateway-diagnostics` also reports the master client id,
  localhost-only mode with whether a loopback address is trusted, the API
  message log with its level, the order-precaution bypasses that are on, and
  the Lock and Exit schedule as the application reports it. The trusted-IP
  list itself is reduced to that one fact and never kept.
- Troubleshooting documents the row, and that IB Gateway's encrypted logs and
  settings file have no documented off switch: plain-text copies come from the
  Gateway's File menu export.

### Fixed

- When the open-order read is left without its answer, the daemon redials its broker connection at once, at most once an hour and never while an order is being placed or changed, so the order reconcile, the protection alerts and the proposals read open orders again; the log names the first failure and says once when open orders read again, and a redialled connection that loses the read again is reported as the Gateway needing a restart (#119).
- A late answer to the executions poll is logged with how late it was, at WARN in the logging schedule's duty hours and INFO outside them, instead of "Unhandled message ID 55" (#119).

## v3.25.4 — 2026-10-20 08:29 CEST

### What's new

The daemon changes and cancels its own stops from TWS or IB Gateway alike. Since the move to the Gateway on 2026-10-19 it had refused to touch the stops it placed through TWS.

### Fixed

- A stop the daemon placed through TWS can be changed or cancelled after the daemon moves to IB Gateway, and the other way round: the socket an order was placed through no longer counts as part of its identity, only its account, mode and client id do, and the order keeps one journal row across the move (protective-stop-guard.md, 2026-10-20).

## v3.25.3 — 2026-10-19 23:35 CEST

### What's new

Three defects an independent review of the strategy path found on
2026-10-19, fixed before anything else is built: the kill rule's bound now
binds the sleeve as it is invested at its stage, a row served "for your
review" is the owner's alone, and a live strategy's buy is judged by its
own sleeve's allocation, as the order gate judges an order. The live
`[mandate.core]` writes no kill bound, so after this release the core holds
(buys stop; a sale its rule wants goes to the owner) until the owner writes
`kill_drawdown_k`; the trend fund's bound is written and binds at its scale.

### Fixed

- The kill rule scales with the stage. `kill_drawdown_k` was measured against the full allocation (K = S / 0.15) while the entry trades at `scale_pct`, so at scale 25 a 0.35 K bound was a loss of 140% of the invested amount and could not fire in time. The drawdown is now in units of the sleeve's capital at its stage (K × scale), on own fills and on the shadow record alike; each kept mark records the scale it was sized at, and a mark kept by v3.25.1 reads the entry's current scale. `canary strategy ID` prints the bound "of the sleeve at scale 25%" (strategy-evaluator.md §3).
- A live entry whose kill rule cannot fire does not trade on it: a live entry without a written bound holds, named ("kill_drawdown_k is unwritten in [mandate.strategies.<id>], so the kill rule cannot fire: buys stop until the bound is written"), as any unwritten key holds; a written bound of 1 K or more (the whole invested sleeve) refuses the policy file at load, and the last good policy stays. A shadow entry runs on the note, since it sends nothing. The live core is measured on its line's holding marked at each decision close (every unit of its line is the core's whoever bought it, so its rows' own fills would miss a hand-built holding, and its shadow record is not written while it is live), each change of holding taken at the previous mark's close, the decision close the rule acted on, and holds the same way until `[mandate.core]` writes its bound; marks that cannot be read hold a live entry rather than silence its kill rule (strategy-evaluator.md §3, strategy-register.md).
- "For your review" means the owner's review. A sale served while the entry holds (a data hold, the kill rule: the sale to zero its frozen month wants) said it went to the owner for review while Desk's controller took it as a candidate under the standing mandate and the daemon sent it. The row now carries `core.owner_review`, its details say the standing mandate never sends it, and `desk.execution.submit` refuses it under the mandate with `owner_review` before journaling (nothing is spent; the row stays served for the device) and again at the wire on the revalidated row; such a row stays out of the same-contract merge, so a forced reduction of the line is never covered by it (desk-execution.md; owner, 2026-10-19).
- A strategy's buy honours the per-sleeve rule (owner, 2026-10-18 15:31 CEST). The decision step refused a buy on any mandate verdict but `within` ("the mandate verdict reads reduce"), against the rule that a sleeve inside its own allocation adds while the book is over budget: on 2026-09-30 it held the core's October row that way. The step now judges the buy on the standing verdict by the order gate's own reading, one function for both (`mandateVerdictHolds`): over budget the buy is sized while its sleeve is inside its allocation, by use and on its own risk, the whole-book margin not binding it, with no gap-cap breach created or deepened, its own gap at most at 95% of its cap and its sleeve inside its allocation with the buy; an unknown verdict holds the entry; at the maximum loss nothing is sized. The row builder no longer serves a buy blocked while the forced reduction's breach episode is open; a reduction row of the entry's own line still blocks it. The shadow record's paper decision reads the same way (mandate-risk-budget.md, "The gate").

### Changed

- `register.Table` names an entry's policy table; the policy template's `kill_drawdown_k` example reads 0.35 and says what the unit is.

## v3.25.2 — 2026-10-19 23:45 CEST

### What's new

A connection fix. Since v2.3.0 the daemon could not connect to TWS or IB
Gateway while the account held four or more open orders and the app
downloads open orders on connection: the session start read only the
broker's first ten messages, and each open order adds two ahead of the one
that opens the session. No test connected with open orders, and this
account first held four at a connect on 19 October; the daemon then redialled
all evening while its warning blamed the Gateway's API settings.

### Fixed

- The daemon connects whatever the number of open orders, and every open order downloaded at the connect still reaches the order book; a connect no longer waits a second for the start to go quiet (#118).
- A Gateway that accepts the API connection and answers while the session does not start is reported as that, with the attempt's own error, at WARN whatever the logging schedule, instead of "not responding to TWS handshake; check 'Enable ActiveX and Socket Clients'" (#118).
- `canary order tws-cancel` and `tws-modify` wait for TWS's answer to their own bind when TWS downloads open orders at connect, so a request TWS never answers reads uncertain; a modify could read pending on the bind's own status.

## v3.25.1 — 2026-10-19 13:30 CEST

### What's new

The strategy replay: `canary strategy ID --replay FROM TO` runs a register
entry's rule over the month-ends of its instrument on the daemon's own
five-year daily history and prints the lab's decision table, so the lab's
`replay-compare` can hold the daemon's decisions against the backtest it
implements, month-end by month-end (strategy-evaluator.md §9). Read-only:
nothing is frozen, recorded or sent.

### Added

- `strategy.replay` and `canary strategy ID --replay FROM TO [--json]`: the entry's decision table (close, ten-month average, trend, volatility, target and the paper action under a fixed, printed sizing and the entry's band and minimum) over the span, with the series it ran on and any bar dated on a closed day; the owner's monthly "did we build the right thing" check beside the lab's table.

### Fixed

- The mandate's cash-flow check no longer holds the room when the broker re-marks the book while its daily P&L figure still reads zero (IBKR's pre-market open at 04:00 New York): the reading that would raise a suspicion also reads the account's total cash and a fingerprint of the book's quantities from the portfolio cache, and an equity move that neither the cash nor the quantities carry is the positions' marks, journaled `mandate_mark_move`, never a hold. On 2026-10-19 at 08:01 UTC such a reading held every machine sleeve, the standing reductions and the owner's additions until the next statement. A deposit spent on a purchase in the same reading, a transfer in kind, an assignment, a cash-carried move, and any reading without the cash figure or a current positions cache are held as before; cash and quantities are read only at that reading, never to clear a hold (mandate-risk-budget.md).

## v3.25.0 — 2026-10-19 09:45 CEST

### What's new

Every live strategy in the register now trades, not only the core. Each
`[mandate.strategies.<id>]` entry written live turns its month's decision
into one row of its own on its own fund line, with the core's terms: a DAY
limit at the live mid for a named session in the first five sessions the US
also trades, sent from fifteen minutes after the US cash open. It goes
through the same proposal path, the same gates and the same standing-mandate
submit as the core's row, and its fills count in its own sleeve. A strategy
whose traded share class is too young for its trend window reads the trend
on an older class of the same fund until its own closes fill the window. The
managed-futures trend fund, on its EUR-hedged Xetra line, is the register's
second entry. This release also keeps automatic submission's receipts
through a broker outage, holds a cash-flow check correctly across a second
deposit, and words execution visibility as unproven until it is observed.

### Added

- `strategy_rebalance` rows: a live register entry's monthly buy, sale or sale to zero of its own line, keyed by its id and sleeve (`core.strategy`, `core.rule`, `core.sleeve`; episode `strategy:<id>:<account>:<mode>:<YYYY-MM>`), never pre-authorisable and never queued to the open; `desk.execution.submit` classifies its buy as a strategy addition.
- An entry's units of its line are the ones its own rows filled, read from Canary's journals; your units of the line stay yours and hold the entry, named, until sold.
- A live entry's kill rule is measured on its own fills at each decision close (`kill.source: own_fills`); past `kill_drawdown_k` it holds and serves no row.
- `signal_isin`, `signal_currency` and `signal_in` let an entry read its trend on another share class of the same fund, converted at the previous session's final IDEALPRO rate, until its traded line's closes fill the window; the mandate measures the young line on that class's returns meanwhile.
- `canary status` lists each strategy in the register with its stage and its row, or why none stands (`strategies` in `--json` and on `canary_status`); `canary strategy ID` shows a live entry's row, its last decision and its signal series.

### Changed

- An entry written `stage = "live"` runs live. A policy file that writes an entry live on a rule this build serves no rows for, or two strategies on one fund line, is refused at load, naming them; until now such an entry ran as shadow.
- While an entry is live, a hand buy of its fund line is refused; sales stay open. Write the entry `suspended` to trade the line by hand.
- A standing automatic mandate sends strategy buys only under the register it was armed with; after any register edit it sends none until you confirm it again on your device. Its sales and protection still go.
- A registered strategy's line it holds alone is outside protection's automatic sales, as the core's is; the mandate's forced reduction still covers it.
- Lines on Xetra's second segment (`IBIS2`) quote, and build their rows, on the Xetra calendar; they fell through to the US calendar.

### Fixed

- Automatic submission replays durable receipts before checking current strategy readiness; a broker outage no longer turns an accepted or unknown send into a definitive refusal. Replayed unknown outcomes also block later new additions in the same batch (#115, #116).
- An existing cash-flow hold retains a second deposit offset by a market loss when only the first deposit is declared. An ambiguous P&L reset during an existing hold waits for a covering statement, including after restart. The owner's retained net-equity admission rule and its reset heuristic remain unchanged; this fixes cumulative recovery only (#111; #109 closed as the owner's documented decision).
- Status and reporting describe other-client execution visibility as unproven until observed, with guidance to check the TWS setting instead of claiming it is misconfigured (#112).
- Core MCP descriptions document both per-order device confirmation and authorized standing-mandate submission, including Fully armed scope for buys; reading either tool still submits nothing (#117).

## v3.24.2 — 2026-10-18 23:40 CEST

### What's new

The core sleeve's monthly row on its London line can be previewed, prepared
and sent. Since v3.23.0 the quote contract had refused the `uk` market, so no
preview of the row could have succeeded on 2 November, by hand or under the
standing mandate; a behavioural test that drives the core's buy through the
production write path found it and now guards it.

### Fixed

- A `core_rebalance` row on a London line can be previewed, prepared and sent: the quote contract accepts the `uk` market (`london`, `lse`: SMART with the line's venue and currency; a bare London request defaults to LSE in GBP). Before, every preview, prepare or submit of the row was refused `preview_failed: unsupported quote market "uk"` (#114).
- Under the standing mandate a strategy row whose quote is stale, delayed or missing, or whose spread the preview refuses, is refused before journaling with its readiness code, so its session's episode stays free for the controller's next pass; a withdrawn row or a stale revision is journaled as before.
- A frozen core month another writer kept first is re-read from the store rather than served from memory.

## v3.24.1 — 2026-10-18 23:25 CEST

### What's new

Three corrections to what v3.24.0 shipped the same evening: the owner
sleeve's stop releases with hysteresis so a drawdown oscillating around it
cuts the sleeve once, the scorecard reads the statement's trade times on the
broker's Eastern clock so each decision meets the quote retained at its fill,
and the core's monthly row waits for the US cash open plus fifteen minutes
before it is ready to send.

### Changed

- `canary proposals` says "earliest send" for a row only a hand would send and "default send" where a queue, a pre-authorisation or the standing mandate sends it.
- The owner sleeve's drawdown stop releases with hysteresis: engaged, it holds its pinned target (half the sleeve's risk at the stop) until the drawdown is back under the stop's release, five points under the stop (`verdict.owner_stop.release_pct`; a 25% stop releases under 20%), so a drawdown oscillating around the stop cuts the sleeve once instead of re-engaging at half of the halved use; a new engagement after a release pins anew, the journal records the hold, and `canary mandate` and the gate name the release.
- Scorecard: the placebo also requires the shuffled spread within 1.2 of the assumed noise, so an understated null no longer establishes; a half-spread without an FX rate is reported under `fx_unavailable`; index-stream units overlap fully; one retained quote binds to one decision; `canary scorecard` shows the placebo spread on its consistency line.

### Fixed

- The core's row is ready only from its due time, fifteen minutes after the US cash open of its session, computed from the US calendar; before it, readiness reads `opening_window` with that time as `default_send_at`, the preview, the prepared submit and the standing-mandate controller hold the row with `core_before_due_time`, and a row served on a London session the US does not trade waits for its own session. Before, a confirmation at the London open sent the row at the live mid of the pre-US-open spread.
- `canary core` reads a core row's send that landed before the month's record was re-stamped; the record then reads submitted and is final.
- Scorecard: statement trade times are read on the broker's Eastern clock, as the statement writes them, so the fill-quote match within five minutes meets the retained record instead of missing it by hours and labelling decisions `execution_not_observed`; decision ids are unchanged.
- The CLI's `canary scorecard` golden fixture is arithmetically consistent with the method it shows.

## v3.24.0 — 2026-10-18 22:45 CEST

### What's new

The desk's arming reaches the strategies. Canary now serves
`desk.execution.submit` for the standing automatic mandate the owner confirms
once on their device: Desk's controller can send a served proposal row, the
core sleeve's monthly buy included, through the one order path with every
gate re-checked at the preview and the mandate re-read at the wire, one
request per row and session, refusals journaled and never retried blindly.
Nothing is sent until Desk presents that mandate; until then a live
strategy's row still waits for the owner's tap.

The decision scorecard can now conclude. One unit of evidence per name and
entry week, the overlap of horizons charged to an effective sample, the
market taken out on SPY and the name's sector fund, a sign-shuffle placebo
and a futility test: a true directional score of 0.10 across six names a
week reads established in a median of about five years instead of never,
and a true edge is killed on at most 3% of paths. Each scored decision
carries the half-spread it paid from the quote retained at its fill.

The owner's sleeve has a drawdown stop of its own: at 25% below its own
high-water mark the forced reduction cuts it, reduce-only, to half its risk,
inside the existing episode and veto window. Absent the key nothing changes.

### Added

- `desk.execution.submit` under the standing automatic mandate (design `desk-execution.md`, `desk-automatic-authority.md`, core-sleeve.md "Phase 3 as built"): the daemon verifies the mandate's terms, capability hash, generation, preferences and armed scope before journaling, classifies the row itself (`class_mismatch` otherwise), refuses an addition under Protection-only arming, binds a strategy row to one request per row and session, and decides the outcome from the order journal; origin `desk-automatic`; Go client `SubmitDeskExecution`. `core_rebalance` stays outside the pre-authorised vocabulary.
- The owner sleeve's drawdown stop: `[mandate.sleeves] owner_stop_pct` (optional). The sleeve's equity-like measure is the book's cash-flow-adjusted equity less the machine sleeves' marked P&L, against its own high-water mark; at the stop the forced reduction cuts the owner's sleeve alone to half its risk (reduce-only, inside the episode and veto window, pre-authorisation as for the reduction) and refuses its additions until the drawdown is back under the stop; `canary mandate` shows the sleeve's drawdown, high-water mark and stop state (`verdict.owner_stop`).
- Scorecard schema `canary-scorecard-v2`: `units`, `effective_units`, `weeks`, `directional_score`, `p_score_above_0`/`_0_05`/`_0_10`, `futility_e_value`, `units_to_establish`, `weeks_to_establish`, `placebo`, `slippage` per stream and per decision, `entry.market_adjustment` with the sector fund; the daemon collects one series per S&P 500 sector on the history lane, after SPY, once a session.
- `policy.snapshot` carries `mandate_realised` (the capital state, drawdown, room and the risk base's 20- and 60-day realised volatility), so `canary policy check` runs the mandate's realised drawdown and volatility checks against a daemon; a daemon from before the field is named as the reason for the skip.

### Changed

- The scorecard's gate: established at an anytime-valid 5% (E ≥ 20) with at least 60 effective name-weeks over 26 entry weeks, P(score > 0) ≥ 0.975, the same sign in both halves and in rising and falling markets, and a sign-shuffle placebo that passes at most 5% of 200 replicates; futile when a no-information likelihood against a score of 0.05 reaches 20. The measure is the "directional score" in CLI, JSON and `canary_scorecard`; `mean_z`, `clusters`, `p_ic_above_*`, `clusters_to_establish` and the per-horizon slippage keys are deprecated and stay one release. The design record holds the power table and the proposed thresholds for the owner.
- The owner queue refuses the core's `core_rebalance` row (`queue_bucket_not_queueable`): the row is sent in session at the live mid, never queued at the last close, so Desk's closed-market routing shows that refusal for a core row.
- `canary core` Last decision follows the row served later in the decision window and is final once the row is submitted; before, a "no buy" recorded on the decision day stood while a buy row was served and sent.
- `canary strategy ID` with an unknown id names the register's ids, and a rule's id names the strategy running it.
- Scored decisions after 2026-10-18 without a retained quote read `execution_not_observed` or the record's own reason; `no_fill_quote` stays for fills before that date.

### Fixed

- The executions poll's request carries the two filter fields TWS API 10.30 and later read after `side` (lastNDays unset, no specific dates); the gateway had read the next request's bytes as them and refused that request with "Reading request error … 'MART'" about once a minute since the poll shipped, losing one market-data, contract or history read each time (#113).
- A strategy held on an unknown mandate capital named the capital's reason once, not twice.
- Forced reduction rows kept from the last cycle say so with their own size; the clause read "(the batch asks for 150; )" once the order cap stopped binding, and "hold one order to 111" beside an order of 110.

## v3.23.2 — 2026-10-18 22:00 CEST

### What's new

This patch binds risk history to the instrument being measured, preserves captured fills through storage recovery, and repairs installation, upgrade activation and command-line errors on macOS and Linux.

### Fixed

- The mandate's flow check no longer carries the clearing rule for records from before the equity-move rule: the one such record cleared on the v3.23.1 install, and the rule could also have cleared a real flow the market later offset. A suspicion raised by a real equity move now clears only when it is explained or a statement covers its day.
- The flow check keeps the rules the owner approved on 2026-10-18: a suspicion needs an equity move beyond the threshold, the broker's P&L reset is read from the figures as well as the session date, and a record from before those rules no longer clears on a flat equity (the one such record cleared on the v3.23.1 install). A flat-equity jump of the broker's P&L figure is journaled as `mandate_pnl_basis_jump`, never held. The alternative raised as #109, #110 and #111, holding every ambiguous reset until a statement reconciles it, was declined because it holds every machine addition for a trading day after each daemon restart; its price (a flow exactly offset by a market move within one two-minute reading gap waits for the next statement) is stated in the design record. Thresholds and order authorization are unchanged.
- Mandate risk checks reject history from a different contract or exchange-rate pair, including retained history after restart; ambiguous same-symbol holdings stay unmeasured (#92).
- Execution-cost reports recover the original captured fill quote after a transient storage failure, without recording a later quote or duplicating the fill (#93).
- An interrupted self-update leaves a complete executable available; unsupported update operands are rejected before a trailing `--check` can be ignored (#94, #95).
- MCP status compares host and daemon versions and offers an explicit, scoped activation command for a verified upgrade with matching build capabilities; MCPB users can activate without a shell-installed binary (#96).
- Installation verifies that the candidate runs from its destination before replacing an existing installation, and fresh shells work with commented PATH examples and unexported Zsh configuration directories (#98, #100).
- Repeated app setup preserves each original LaunchAgent in a unique backup (#99).
- Malformed help requests return a usage error without starting a daemon or panicking; strategy requests with missing or extra IDs return a failure status (#102, #105).
- Core decision outcomes use only the matching account and mode; Hong Kong history remains available through its final covered trading session (#104, #103).
- Reporting instructions honor custom config paths; upgrade notes explain that existing live-core declarations take effect in 3.23, and the strategy MCP description identifies the live core's confirmation-required proposal rows (#101, #106, #107).

### Security

- The installer accepts only the pinned primary signing key and rejects additional keys before trusting a release manifest. Verification no longer starts GPG's agent, so long writable Linux temporary paths work too (#108, #97).

### Added

- `canary status` carries an `Executions` row: `this client's own orders only · set TWS Master API client ID to N to see hand and other-client fills` until the daemon has seen a fill from another API client or TWS, then `all clients (proven HH:MM)`; `--json` and `canary_status` carry the same facts under `executions` (`visibility`, `proven_at`, `client_id`, `setting`, `action`), read from the execution poll the cost report already reports. `canary reporting costs` names the proving poll's time beside its visibility verdict (`observation.proven_at`). The reporting, install and first-session pages explain the setting.

## v3.23.1 — 2026-10-18 21:30 CEST

### What's new

The mandate no longer mistakes the broker's P&L clock for money. A daemon
reconnect or the weekend reset can move the broker's daily P&L figure by a
whole day's P&L while the account's equity stands still; the flow check read
that jump as an undeclared deposit or withdrawal and held the room, and with
it every machine addition, until a statement covered the day. A flow moves
equity, so the check now needs an equity move beyond its threshold before it
suspects one, and a suspicion from before this rule clears on the next
reading when the equity has not moved since. A real deposit or withdrawal is
still caught.

### Fixed

- The mandate verdict read unknown after a daemon restart or over a weekend although no money moved: the flow check charged a jump in the broker's daily P&L figure as a cash flow while the equity was unchanged. It now requires an equity move beyond the flow threshold, journals the equity move with every suspicion (`equity_move_base`), and clears a record from before this rule when the equity has not moved since (`legacy_flat_equity`). Nothing changes for a real deposit or withdrawal, which still holds the room until it is declared or a statement covers its day.

## v3.23.0 — 2026-10-18 21:10 CEST

### What's new

One evaluator now runs every machine strategy in the register. The core
sleeve's rule was the first and is unchanged; a second strategy is a table in
the risk policy that names its fund, a signal from the library and the owner's
numbers, and `canary strategy ID` shows what it would trade. Every entry runs
in shadow at most: nothing is proposed or placed.

The core sleeve can go live at a small stage. On each decision day (the
last session of the month on the fund's London listing), a core written
`stage = "live"` in `[mandate.core]` turns its month's decision into one
`core_rebalance` proposal row: the rule's buy, sell or sale to zero toward
the frozen target, sized by the band, the minimum and the mandate's headroom,
a DAY limit at the live mid, for the first five sessions after the decision
that the US also trades. You confirm the row on your device through the
prepared-proposal path; Canary's gates re-check it at preview, prepare and
submit, and the daemon never sends it by itself. In shadow nothing changes:
the same decision reaches only the shadow record. The live policy runs the
core in shadow until you write the stage.

### Added

- The strategy evaluator (plan item 4 of the review of 2026-10-18; `internal-docs/design/strategy-evaluator.md`): one evaluator runs every entry of the strategy register and serves the verdict shape `core.target` has served since phase 1, so the mandate gate, the forced reduction, the shadow record and Desk's controller read one number per strategy. The core is its first instance and is unchanged: `canary core` renders byte for byte as before, and the lab's parity fixture and its pin stand. A later entry names its fund by `isin` and `currency` (the account's base currency in this build; `con_id` and `exchange` are optional pins), a `signal` from the library (`trend-sma10m`, the core's ten-month filter on month-end closes), `band_pct`, `min_order_base` and `max_value_pct` under the parameterised rule `timed-holding-v1`; it is sized against its sleeve's risk allocation at its scale, its contract is resolved by ISIN on the background lane, its series is read after the verdict under its own key (`strategy:<id>:con:<contract id>`, never in the book's verdict), its month is decided and its shadow record written beside the core's. An unwritten key, a filter the library lacks, another currency, an unresolved contract or a missing series holds that entry and names why. `canary strategy ID [--refresh] [--json]` (`strategy.target`, `canary_strategy`) shows any entry, the core included, and `canary mandate`'s register names each entry's fund and signal. The rule sends nothing, so every entry runs in shadow at most: no proposal, no order, no reservation.
- The kill rule's drawdown test: a register entry, `[mandate.core]` included, may write `kill_drawdown_k`, the bound in units of sleeve capital the lab's design run writes. The evaluator marks the paper sleeve's equity at each decision on the shadow record and, past the bound, holds the strategy and names it: buys stop, a sale the rule wants goes to the owner, and the owner suspends. Unwritten, the kill rule cannot fire, as the lab spec says, and the verdict says so.
- The core's monthly rows (`core_rebalance`, core-sleeve.md phase 2): one row
  a month while the core is live, with the decision's figures, the session it
  is for and the window on it; a buy passes `close_reduce_only` under its own
  typed exception, bound to the core's contract, the sized quantity (never
  more than the frozen target leaves to buy) and a limit within 10% of the
  decision close; a core sale is an ordinary reduction. A buy is served
  blocked while the mandate's breach episode is open or a reduction of the
  line stands, and any row while an order for the contract works, the owner's
  included; a data hold stops buys and still serves the sale to zero the
  frozen month wants, for review. The bucket is never pre-authorisable.
- `canary core` and `canary_core` show the pending row (key, order, session,
  window, state, blockers, readiness) and the last decision made live with
  what became of its row (served, sent after your confirmation with the order
  reference, or the latest refusal); `canary proposals` carries the row's
  `core` figures and the snapshot its `core_rebalance` status.
- The shadow intent carries the order terms its live row would, from the one
  row builder, and is for the first window session.
- The scorecard keeps a `core_rebalance` fill in the `core` sleeve under its
  rule, never in the owner's and never in the generic rule sleeve.
- A London line (`LSE`, `LSEETF`) reads the London calendar for readiness
  and the preview's closed-session refusal; it read the US one.

### Changed

- `canary core --json` and `strategy.target` name the sizing's allocation `allocation_pct` where `sizing.frozen_on` and `sizing.current_on` said `core_vol_pct`: the same number, the sleeve's risk allocation, for every strategy. The human render is unchanged.
- The core's rule sends in the catalogue, so a core written `live` runs live
  and reserves its scale; `canary core` reads `read_only` false while live
  and its closing line says the row needs your confirmation. The window (five
  sessions) and the limit's distance from the decision close (10%) are
  compiled with the rule, as its input window is, not policy keys.

## v3.22.3 — 2026-10-18 19:28 CEST

### What's new

This patch fixes unattended command detection, protects credentials in MCP setup backups, and repairs account-cost history, completed-session prices, and installation across macOS and Linux.

### Fixed

- Redirecting input from `/dev/null` no longer counts as a human terminal; reaching EOF at the update restart prompt cancels the restart (#80).
- Execution costs accept a confirmed auto-discovered account and retain that account's fills when trading controls change; visibility evidence is scoped to the account and client (#81, #85).
- Manual order review retains the broker's contract ID, so a changed contract cannot bypass the reviewed identity check (#83). Existing order authorization and execution gates remain in place.
- Daily price history excludes unfinished session bars, including cached bars retained across upgrades, and fetches the completed close after the session ends (#84).
- Linux installation honors a writable `TMPDIR`; fresh Bash login shells and Zsh configurations using `ZDOTDIR` find Canary on PATH (#82, #88).
- Updates from custom installations require an explicit `CANARY_INSTALL_DIR` when the default destination differs; trading builds refuse the standard read-only update channel and explain how to preserve trading capability (#86, #87).
- `canary mcp --help` and `-h` exit without starting the server (#89).
- The manual reporting-token recipe works in Bash and Zsh and preserves an existing token when input is cancelled or empty; plugin recovery instructions explicitly build read-only binaries (#90, #91).

### Security

- MCP setup creates credential-bearing Claude Desktop configuration backups with owner-only permissions and unique names. After upgrading to v3.22.3, running `canary setup claude-desktop` also restricts existing regular backup files created by earlier versions. Earlier backups may have been readable by other local users: rerun setup, and rotate credentials if another user could have accessed those files.

## v3.22.2 — 2026-10-18 18:05 CEST

### What's new

This patch fixes installation failures on fresh macOS and Linux systems, preserves custom MCP setups across configuration updates, and makes execution-cost reports explicit about currency and quote quality. Manual TWS order changes recheck authority at transmission and preserve supported order terms.

### Fixed

- Manual TWS modifications now stop when trading authority changes before transmission; cancellation retains its freeze exemption and respects the manual-control switch (#59).
- Manual TWS modifications preserve OCA groups and Adaptive settings, and refuse broker terms that cannot be preserved faithfully (#60).
- Release archives omit macOS metadata that broke Linux installation; signature verification uses a short private GnuPG path on macOS (#61, #62).
- Execution costs require one concrete account and keep historical base currencies separate; delayed, frozen and unknown feeds remain visible but do not count as measured costs (#63, #67, #68).
- MCP bundle daemons can be stopped and restarted, including bundles already running before an upgrade; Linux binaries include timezone data for minimal installations (#64, #65).
- Mandate and core history refresh on each completed market session without requiring a broker reconnect, including recovery after exhausted retries (#66).
- MCP setup preserves custom environment and integration options; help and invalid arguments leave configuration untouched, and invalid JSON objects fail without a panic (#69, #70, #77).
- Offline status returns failure consistently in JSON and text, and an explicit zero idle timeout disables idle shutdown (#71, #72).
- Core mandate risk and budget amounts use the account base currency, independently of the fund's currency (#73).
- Installation and update documentation identify source-build capability; mandate documentation describes enforced sleeve allocations; reporting setup states its terminal requirement; path documentation distinguishes XDG config from policy locations (#74, #75, #78, #79).
- Fresh fish installations create their configuration directory and honor XDG_CONFIG_HOME (#76).

### Changed

- Execution-cost text shows each quote's feed and each converted amount's currency; the v2 cost-report schema prevents older clients from interpreting mixed currencies as one total (#67, #68).

## v3.22.1 — 2026-10-18 17:35 CEST

### What's new

A sleeve that is inside its own risk allocation keeps trading while the book
is over budget, the way a pod inside its loss limit keeps trading while the
risk desk cuts the pod that breached. Before, any sleeve over its allocation
stopped every sleeve, so a machine strategy stood still whenever the owner's
own book was over. The holds that protect the whole book stay: a verdict that
cannot be measured, a gap-cap breach and the maximum loss still refuse every
addition, and the forced reduction keeps cutting the sleeve furthest over.

### Changed

- A sleeve inside its risk allocation keeps adding while the book is over budget (owner decision 2026-10-18 15:31 CEST, to "Should a sleeve inside its own allocation keep adding while another sleeve is over its own?": "yes, it should. unless you advise differently"). Before, no sleeve could add while the whole book was over budget, so a machine sleeve stood still whenever the owner's sleeve was over its allocation. Now, while the verdict reads over or reduce, a risk-adding order passes when its own sleeve is inside its allocation and stays inside it with the order, measured both as the sleeve's use and as its standalone risk, and the forced reduction keeps cutting the sleeve furthest over its allocation; three holds stay for every sleeve: an unknown or stale verdict, a gap-cap breach the order would create or deepen, and the maximum loss, where no sleeve adds. Nothing else in the order path changed; within the budget every rule binds as before.

## v3.22.0 — 2026-10-18 17:00 CEST

### What's new

Canary now runs the owner's mandate. An optional `[mandate]` table in the risk
policy sets a maximum loss after a tax reserve and a yearly volatility target;
the daemon measures the book against that budget every two minutes by
historical simulation with full revaluation of every stock, option and
currency leg. While the book is over the budget, orders that add risk are
refused at the preview, at admission and at the wire, and a pre-authorised
forced reduction brings the book back inside it after a 30-minute veto
window. The budget is divided into risk allocations, one for the owner's
sleeve and one per machine strategy.

Every decision is scored. The decision scorecard reads the account's
statements, lists every position change per sleeve and scores it against the
name's own history with sequential evidence, so neither the owner nor a
strategy is called skilled before the evidence says so. A quote is kept at
every order Canary previews, sends or fills and at every fill it finds on the
account, and `canary reporting costs` shows the half-spread each fill paid.

Machine strategies have one register. `[mandate.core]` and
`[mandate.strategies.<id>]` in the risk policy name each strategy's compiled
rule, the lab spec it implements, its sleeve, its allocation and its stage;
the core sleeve's rule runs read-only in shadow (`canary core`), and the
option-chain recorder saves the chains that holdings and registered
strategies declare once a session.

Hand orders placed in TWS can be cancelled or changed from Canary once the
owner enables it. A sale of what you hold is admitted whatever else is
working, two Canary orders never sell the same shares twice, and a reviewed
reduction is placed at exactly its reviewed terms, Adaptive on a limit at the
mid. Cash interest rates are the broker's own, read from the statement, and
held bills and bonds show the price they trade at, their yield, what a rate
move costs and their gain since purchase. Existing policy files load
unchanged; standard binaries and MCP remain read-only.

### Added

- Canary keeps the exact-contract quote (bid, ask, sizes, last, its time) at every order preview, send and fill it places, and at every fill it finds on the account by polling the broker's executions every minute, orders placed by hand in TWS included where the broker shows them to this client; quotes live in daemon.db keyed by execution id, and a quote that cannot be read in time is recorded as unavailable with the reason, never delaying an order (`internal-docs/design/fill-quotes.md`).
- `canary reporting costs [--month YYYY-MM] [--json]` (`reporting.costs`, `canary_reporting_costs`) reports the half-spread each fill paid against the retained mid, in the contract's currency and in base at the fill's FX, with totals by month, source (Canary-placed or observed) and instrument class, coverage, and whether the broker shows other clients' executions to Canary's client (`observation.visibility`; the TWS setting that makes it so is the owner's: Global Configuration → API → Settings → Master API client ID).
- `canary order preview` quotes carry the displayed bid and ask sizes.
- `canary scorecard` lists the names whose history read last failed, with the broker's answer, the closes kept and the next retry time (`history.failures` in `--json`); the daemon log warns once per name per day.
- `canary mandate` and `mandate.risk` carry `status_since`, when the verdict's status last changed, kept across restarts and journaled on every change.
- The strategy register (owner decision 2026-10-18 09:01 CEST: "one register for all machine strategies, the ladder stage in Canary's risk policy, shadow on the production path, and strategies declaring the data Canary collects"; `internal-docs/design/strategy-register.md`). Every machine strategy is one owner-written entry in `risk-policy.toml`: `[mandate.core]` is the first, kept under its name, and every later one a `[mandate.strategies.<id>]` table naming its compiled rule, the lab spec hash it implements, its sleeve, its risk allocation, its stage (`shadow`, `live` or `suspended`) and the scale it sizes at (25, 50 or 100). A missing key holds that strategy and names the key; a rule this Canary does not carry, or a spec hash that is not the rule's, holds it; a file that contradicts itself (two entries for one sleeve or rule, allocations above `vol_target_pct`) is refused and the last good policy stays. A machine sleeve's risk allocation is reserved only while its entry is live and its rule sends orders, at its scale; a live entry on hold keeps its reservation while its sleeve holds positions. `[mandate.core]` takes two optional keys, `spec_hash` and `stage`: unwritten, the core runs in shadow as before and the compiled rule's spec stands, so a file written before them keeps its behaviour and its fingerprints; the core goes live only with both written. `canary mandate` lists the register (`register` in `--json` and `canary_mandate`), and `canary core` shows the core's stage.
- `canary core resolve [--isin ISIN] [--currency CCY] [--json]` (`core.resolve`) lists every listing IBKR knows for the core's ISIN, by ISIN on SMART and with no exchange and by symbol on IBIS, IBIS2 and SMART with Xetra as the primary exchange: contract id, symbol, local symbol, venue, primary exchange, currency, trading class, long name and the forms that found it, with each form's answer from IBKR. It never chooses a listing and writes nothing; it marks the line the core uses, and `con_id` is needed only to choose among several.
- The core sleeve's target, read-only (`canary core`, `canary_core`, `core.target`; design `internal-docs/design/core-sleeve.md`). An optional `[mandate.core]` table names the compiled rule (`core-ibcf-v1`: the EUR-hedged S&P 500 fund, ISIN IE00B3ZW0K18, held while its month-end close is above its 10-month average, sized at `[mandate.sleeves]` `core_vol_pct` of the budget base × room over the larger of its 63-day EWMA, its 252-day and a 15% volatility, capped at `max_value_pct`), the fund by ISIN and currency, the scale ramp, the no-trade band and the minimum order; the core also needs `index_gap_shock_pct` and holds without it. The daemon keeps the fund's own closes (the line IBKR lists under the ISIN, read on its primary exchange, fresh on that exchange's calendar, never read by the book's verdict), decides each month at that exchange's last session's close on a fixed 253-session window, freezes the month with the digest of its inputs (a later reading that differs holds), cuts a buy to the mandate's headroom (the book at most at 95% of the budget, the core's gap at most at 95% of its cap) and shows what the rule would trade and why. It creates no proposal and places no order. The rule is parity-tested against the lab's implementation on a shared synthetic fixture. Absent the table nothing changes.
- A daily option-chain recorder, off until the owner sets `chains.recorder.enabled=true`: 30 minutes before the US close (12:30 on an early-close day, never on a holiday) it records the two nearest standard monthlies and the nearest weekly of SPX, SPY and QQQ (`chains.recorder.symbols`) and of every held option underlying, at most 12 names, strikes within ±20 % of spot, at most 40 per expiry: one row per contract with bid, ask, sizes, last, volume, model IV and greeks, open interest and their receipt times, appended to `option-chains.db` beside `daemon.db`. It holds at most 4 market-data lines, keeps 20 free for the live display, rides the background pacing lane, backs off on pacing errors and records what it did not reach instead of retrying. `canary chains recorded [--symbol S] [--date D] [--json|--csv]` shows each run's coverage and exports the rows as CSV (`chains.recorded`, `chains.recorded_rows`).
- The mandate risk budget (owner decisions 2026-10-14 06:26-06:52 CEST; `internal-docs/design/mandate-risk-budget.md`). An optional `[mandate]` table in `risk-policy.toml` (`max_loss_pct`, `vol_target_pct`, `tax_reserve_base`, `started_at`, `gap_shock_pct`, `gap_room_pct`, recorded `[mandate.sleeves]`) makes the daemon measure the book's ex-ante volatility by historical simulation over the last 252 shared daily returns, with full revaluation of every stock and option leg (Black-Scholes at the position's IV, one day of decay) and currency moves, against a budget of the volatility target times the high-water mark of the risk base (equity after the tax reserve, cash-flow adjusted, counted from the start date) times the room left under the maximum loss. The verdict (`canary mandate`, `canary_mandate`, `mandate.risk`) is within, over, reduce or unknown, with Euler risk contributions per position and underlying, betas, a one-name gap stress against a gap cap and an index stress; it rests on decision-grade daily closes the daemon keeps for every held underlying, SPY and the base currency's pairs, refreshed once per name per broker session on the background lane, and reads unknown, never within, on any missing or stale input. While the verdict is not within, every risk-adding order is refused with `mandate_budget` at the preview, at admission and at the wire guard, with exactly the drawdown brake's exemptions (closes, reductions, cancels, Rulebook hedge puts), and an addition that would take the risk over the budget is refused on its own; release is automatic with the next verdict within. `canary policy check` adds `mandate_keys_inconsistent`, `mandate_realised_drawdown` and `mandate_realised_volatility`. Absent the table nothing changes, and a file written before it keeps its fingerprints.
- Orders placed by hand in TWS can be cancelled or changed from Canary once the owner enables `trading.tws_order_control.enabled` (`canary order tws-cancel PERM_ID`, `canary order tws-modify PERM_ID --quantity N --limit PRICE`): the daemon opens a separate client-0 connection for that one request, binds the manual orders, finds the order by permanent id and the reviewed terms, acts, waits for TWS's answer and disconnects; its own connection is unchanged. The order becomes an API order in TWS. Every outcome is confirmed, pending, refused or uncertain and is journaled under `bound_from_tws`; a busy client-0 slot, a changed order or an unfinished bind refuse without touching it, and an unanswered request is reported uncertain and never retried. The live account waits for the daemon-recorded paper proof (`trading.tws_order_control.paper_proven_at`). `canary orders open` marks the reachable rows eligible and reports `untracked_control` (owner decision "TWS B", 2026-10-11).
- Positions carry each held bill's and bond's console facts (`bonds[].facts`): the price it trades at (bid, else the mark) with the quote's clock, its yield on a named basis (simple actual/360 for EUR bills, actual/365 for USD, GBP and CAD bills, yield to maturity for coupon bonds), the change since the prior close in basis points, the value change for ±25 bp and per basis point, what it pays at maturity, and its clean gain since purchase split into carry, rates and spread that sum to it. Purchases come from Canary's order journal, else the broker's average cost; the spread reads a BTF against the nearest Bubill and needs the benchmark yield Canary records daily from this release on, so it is reported unavailable with the reason until a record exists. The CLI prints them as "Bill & bond facts" records.
- The account read (`canary account`, `canary_account`, the display stream) carries `interest` per currency: the broker's credit and debit rate from the Flex statement's Interest Details (Tiers) section, with the tier, the value date, the statement's generation time and every tier of the day, or `unavailable` with the reason and the last value date seen.
- The policy check names a sweep currency that still writes the retired `cash_interest_rate_upper` or `cash_interest_valid_through` (`retired_cash_interest_key`).
- A reduce preview (`canary proposals reduce`, single and `--portfolio`) returns a signed preview token per order with the exact terms it binds (`preview_token`, `terms`: contract, side, quantity, order type, limit, TIF, algorithm, expiry and the price bound), and `--submit --preview-token TOKEN` places exactly those terms, one `--preview-token` per leg under `--portfolio`, each leg on its own. Nothing is re-sized or re-priced: a stale or already-used token, a position that no longer holds the reviewed quantity on the reviewed side, a mid outside the reviewed bound (±0.5% for stocks, ±2% for options per the owner's 2026-10-13 decision, stated in every preview) or any refusing gate refuses that order with the reason and sends nothing. `--request-ref REF` names a submission so a retry replays the recorded result instead of sending again. The paired app's and the hand `--submit` without a token, which previews at the live book and places in one call, are unchanged and now report the terms they sent.
- Reductions carry IBKR's Adaptive algorithm at Normal priority on a limit at the mid for a US stock or ETF routed SMART; `--adaptive-priority Patient|Urgent|none` chooses otherwise. An option, a non-USD line or a directed route sends a plain limit at the mid and the terms say "Adaptive not supported for this contract" (owner instruction 2026-10-12 19:35 CEST: "lean towards limit, mid-price, IBALGO").
- Two orders Canary placed never sell the same shares twice. Every stop or trail Canary places is born in its own broker one-cancels-all group (`oca_group`, `oca_type` on the order and in `canary orders open --json`); a sale of the same line sent through Canary while that stop works, where the two together would sell more than is held, joins the group, so the broker reduces the other order by whatever fills first, partial fills included, and routes one at a time (decision log `protective_oca.link`). A stop placed before this release has no group and cannot be put into one, so Canary shrinks it to what the sale leaves, or cancels it, waits for the broker's answer and only then sends the sale; a refused, uncertain or unconfirmed change refuses the sale and leaves the stop as it is (`protective_oca.shrink`, `.cancel`, `.refuse`). Hand orders in TWS are never linked or changed. This closes the double-sell window left open by the held-long admission of 2026-10-12 (owner decision 2026-10-12 19:55 CEST; the owner's boundary: a hand order placed in TWS is the owner's problem, two orders Canary placed or admitted must never double-sell).

### Changed

- A decision whose statement names no underlying contract reads `underlying_unknown` in the scorecard instead of `history_unavailable`.
- `canary recon status` names what holds the automatic extension (`evaluation.detail`; `report_stale` for a statement past `recon.max_report_age_days`, `evaluation_pending` for a clean report not yet judged) instead of a bare `evaluation_failed`, and a revised policy or a dismissed exception is judged again at once.
- The option-chain recorder runs without a switch and records what holdings and registered strategies declare (owner decision 2026-10-18 09:01 CEST; `internal-docs/design/strategy-register.md`, section 4): held option underlyings first, then the chains registered strategies declare, then research names (`chains.recorder.symbols`, which any origin may change, an agent session included), at most 12, each with its source. `chains.recorder.enabled` is now the owner's off switch: unset runs, `false` stops it. The research list's default is empty, where it was SPX, SPY and QQQ (s1's names; s1 was dropped). After installing this release the recorder records the held option underlyings once a session, 30 minutes before the US close, inside its line and pacing limits; with nothing declared and no option held it opens nothing. `canary chains recorded` lists the declarations.
- The mandate gives each sleeve a risk allocation inside the whole-book budget (owner decision 2026-10-18 08:06 CEST: "give the machine its own seat (replacing D1 and largest-contributor-first)"; `internal-docs/design/mandate-risk-budget.md`, "Risk allocations"). A machine sleeve's `[mandate.sleeves]` allocation is reserved only as far as it runs: its stage times that allocation while it sends orders, and nothing while it does not: in this release the core sends none and the overlay has no strategy, so your allocation is the whole budget and nothing you can trade changes. A sleeve's use is the sum of its legs' Euler contributions, so the uses add up to the book's risk; the verdict lists each sleeve's allocation, use and standalone risk (`verdict.allocations`, a Risk allocations section in `canary mandate`). Every whole-book rule binds as before; an addition is also refused while its sleeve is over its allocation or would be with the order. The core's contract is the core's whoever buys it. The forced reduction cuts the sleeve furthest over its allocation first, within it the largest contributor, and never stops short where the old order reaches the target. Machine allocations above `vol_target_pct` are refused; `owner_vol_pct` is recorded and not read.
- The core sleeve takes its contract, venue and calendar from IBKR's record for the fund's ISIN in the policy's currency (owner decision 2026-10-18 08:06 CEST): `[mandate.core]` needs only `isin` and `currency`, and a file that still writes `con_id` or `exchange` keeps loading (a written `con_id` must be one of the ISIN's lines and chooses among several; a written `exchange` must be a venue IBKR lists the line on, else the core holds and says so). The series is read for that contract on its primary exchange and judged on that exchange's calendar: London SETS for the fund's London EUR line, which IBKR lists as the only line, so decision days, sessions and freshness follow London, not Xetra. The core holds and names every candidate when IBKR lists more than one line in the currency, and holds when it lists another line than the one last used, until `con_id` chooses; a refused series read is named in the hold with IBKR's answer and its time instead of "no daily history yet". `canary core` shows the contract, its venue and calendar. The mandate matches the fund's lines by contract, so a held London line takes the broad index gap and SPY's returns as IBCF does.
- Protection's automatic sales leave out the core sleeve's contract (owner decision D5, 2026-10-18 08:06 CEST): a pre-authorised trailing stop or budget reduction on it is still served for your hand but never submits itself, a waiting one is superseded, and the mandate's forced reduction still covers the line.
- The mandate budget gate lets a bill purchase through while the verdict reads over, reduce or unknown: a BUY of a line IBKR names `BILL` adds no risk the mandate counts, as a held bill is already measured as cash-like (owner, 2026-10-17 06:47 CEST: "If cash like investments do not count against it, I'm fine with 15/30"). A bond purchase (`BOND`, including a bill IBKR lists as a bond) is still refused, since its interest-rate risk is not measured; bond funds are measured as before, and the drawdown brake still refuses a bill purchase while engaged.
- The mandate measures IBCF, the EUR-hedged S&P 500 fund, on SPY's local-currency returns on the US close rather than on its own Xetra close four and a half hours earlier, which understated its correlation with US holdings; the book reads no IBCF series, so none can make the verdict stale.
- The mandate stresses a broad index fund or index by its own gap (owner decision D4, 2026-10-14: "12% for broad index funds"): an optional `index_gap_shock_pct` in `[mandate]` applies to the compiled list of broad index instruments (SPY, SPX, XSP, QQQ, NDX, IWM, RUT, DIA, IBCF and the UCITS S&P 500 and world funds, matched on symbol and currency), single names keep `gap_shock_pct`, and absent the key nothing changes. `canary mandate` shows each name's gap.
- The protective stop guard also keeps Canary-placed option trails (the Rulebook's profit lock) to the contracts held, and counts a Canary sale working beside one of its stops without a link against the position, shrinking the stop to the rest; `canary order modify` and the replacement preview accept option orders, which the guard needs for that.

- A sale of at most the position the broker confirms you hold in that exact contract is admitted as the close or reduction it is, for a stock, ETF, option, bill or bond and any order type, whatever else is working on the contract: Canary's own protective stop and orders placed by hand in TWS no longer block it, and the open-order list is no longer needed to admit it. `allow_stock_short` and `allow_option_sell_to_open` now judge only an order that opens or flips a short; the bond-sale rule "cancel a working sale first" is gone. A stale or incomplete position read still refuses the order, and the order cap and the option contract cap still apply (owner decision 2026-10-12 19:55 CEST: "if my confirmed (through API) position size is 70, one must be able to sell 70"). Before this, the Rulebook proposed a held option's exit and the gate refused it as a sell-to-open.
- A cash sweep invest row carries `cash_interest`, the broker's credit rate its benefit estimate forgoes, and names it in its details; without a live rate the estimate reads "rate unavailable" with the reason instead of assuming a number. The `sweep_minimum_uneconomic` check reads the same rate and is skipped as `rate unavailable` without it.
- The Cash settings currency rows (`policy.cash.get`) show the broker's own credit and debit rate with its value date, or no rate with the reason and the last value date seen, instead of currency leveling's measured blend or a stand-in from the other side; `rates_source` and `rates_through` name the source and the latest value date. Leveling's own figures are labelled as measured wherever they appear.
- The daemon log tells an outage once. While the broker link is down or settling after a restore, contract-definition misses, regime dependency warnings and gamma retries log at debug under the outage owner; a data-farm break or recovery is logged once per TWS, not once per client; a gamma failure warns once per streak with its cause and once when it recovers.

### Removed

- `cash_interest_rate_upper` and `cash_interest_valid_through` are retired and no longer read; the file still loads with them. `dated_assumption_expired` no longer reads `cash_interest_valid_through`.

### Fixed

- The decision scorecard scored nothing: one failed history read replaced a name's cached closes with an empty series stamped as fetched today, so a timeout behind the start-up fan-out cost the name its day and every earlier close, and the market proxy lost its closes the same way. A failed read now keeps the last closes and is retried after one pass, then with a doubling wait up to a day; a gateway that is away ends the pass without a mark against any name.
- The mandate's verdict read unknown from Friday night to Tuesday: the flow check charged a whole trading day's P&L to a suspected cash flow when the broker's daily P&L reset to zero before the New York date turned, and the statement that would have cleared it was matched by UTC date, so Friday's statement, fetched Saturday, never covered a suspicion raised after UTC midnight. The reset is now read from the figures themselves and a suspicion is covered by the statement for the New York date of the reading that raised it; a flow landing in the same reading is still caught.
- An agent can no longer change the owner's runtime settings. Every settings key now has a class the daemon judges by the write's origin (`internal-docs/design/strategy-register.md`, "Settings: classes the daemon enforces"): the safety controls (`trading.freeze`, `trading.tws_order_control.enabled`) take a human terminal only, as before; the owner's settings (`features.stock_protection.enabled`, the collection off switches `chains.recorder.enabled`, `regime.journal.enabled` and `stress.journal.enabled`, and the preferences) take a human terminal or the paired console; only the collection setting `chains.recorder.symbols` takes any origin. Before, the daemon checked the origin of `trading.*` keys only, and the agent hook refused `settings set` only when the two words were adjacent, while the CLI finds the verb after any flag (`canary settings --json set …`), so an agent session could switch off stock protection actions or the journals. The hook now reads a settings write as the CLI does and lets an agent's through only for a collection assignment; the Codex rules also refuse the flag-first form.
- The mandate's incremental check no longer passes an option order it cannot price. An option sale whose limit gives no volatility (a limit of 0, below intrinsic value, past expiry, a trailing order) is refused with `mandate_budget`; an option buy is judged by a bound that needs no volatility (its premium at the limit on the gap, the underlying's full daily moves on the risk) and refused without a limit. Before, such an order skipped both the budget and the gap check.
- The mandate's incremental check refuses an addition that would create or deepen a gap-cap breach, as it refuses one over the volatility budget (`mandate_budget`: "with this order a −25% gap in X would lose …, over the gap cap …"). Before, an addition inside the volatility budget passed with a one-name gap over its cap, and the forced reduction then sold it back.
- A "market data is not subscribed" refusal (IBKR 354) now warns once per instrument per 24 hours, as decided on 2026-10-08. A refusal that arrived after a short probe had released its line, and every option line, was neither recognised as a repeat nor remembered, so each repeat warned again and the daemon kept an empty record. The daemon log check names the refused contract per signal, as it does for code 200 (owner instruction, 2026-10-12).

## v3.21.1 — 2026-10-11 12:16 CEST

### What's new

Clearer CLI help, colour and spacing, plus more reliable chart and option reads
when several clients use Canary or the broker reconnects. Trading safeguards
and CLI JSON output are unchanged.

### Changed

- CLI help uses plain language, clearer spacing and colour, lists order and proposal actions, includes option-order syntax and shows flag value placeholders.
- Order previews lead with submission eligibility and retain token details and approval requirements. Stress output always shows when the assessment was generated.
- Long CLI rows wrap beneath their values. Narrow bond tables keep comparable figures together, with identifiers and notes beneath each row; very wide rows switch to labelled records. Trading permissions use plain language.

### Fixed

- Completed history-cache entries no longer block new chart and research reads while fetch capacity is idle. Active request and broker pacing limits remain unchanged. Fixes #57.
- Quote requests waiting across a broker reconnect no longer leak market-data capacity. Overlapping option readers share one subscription until the last reader leaves, and finishing an older request cannot cancel a newer subscription. Fixes #58.
- Alert recording respects its deadline while waiting for another writer and distinguishes that wait from a storage failure.
- Scheduled log checks count the known macOS allocator startup diagnostic separately from crash output and disclose first-read coverage and unknown event times.

### Maintenance

- Release verification accepts exact, approved notes corrections while retaining tag, signature and asset checks.
- Updated the website and release notes to describe order management and the scope of TWS / IB Gateway 10.50 compatibility fixes.

## v3.21.0 — 2026-10-11 09:10 CEST

### What's new

Approved order queues, Adaptive priority, trailing stops that follow the whole
position, corrected volume readings and API settings diagnostics.

These changes address TWS / IB Gateway 10.50 compatibility. Live checks passed
on TWS; Gateway 10.50 still needs end-to-end validation.

### Added

- Read-only broker API settings diagnostics with `canary status --gateway-diagnostics`, including protocol capabilities, volume units and reconnect order retention. The main TWS connection keeps its tested protocol.
- Owner-confirmed queues for exact stock and single-leg option purchases and sales, priced at the send-time midpoint within an approved maximum buy price or minimum sell price.
- Explicit Adaptive priority on stock/option limit previews and stock Add previews, bound to the same exact-order confirmation.
- Whole-position stock trailing-stop mandates that wait for broker acceptance and follow position increases and reductions without resetting or loosening the broker trail. Confirmed closure ends the mandate.

### Fixed

- Large market-data volumes retain their broker-reported decimal value instead of being divided by one million. Invalid and overflowing sizes are rejected. Fixes #56.
- Deactivated orders remain visible, block competing orders and do not count as active protection; reactivation happens outside Canary. Reconnect recovery keeps retained orders and lost acknowledgements from causing duplicate submissions.
- Queued purchases check fresh shared capacity at execution; attempted and uncertain orders remain commitments, and ambiguous sends are reconciled before another attempt.
- Gamma calculations retain valid model ticks arriving late within the existing collection window, even when open interest arrived first.

## v3.20.1 — 2026-10-10 17:46 CEST

### What's new

- **Lower CPU and memory-allocation overhead while monitoring your account.** Routine status reads, statement refreshes and lending screens reuse more of their unchanged work.

### Fixed

- Repeated FX, cash and statement-refresh reads no longer copy complete unchanged XML files into new buffers.
- Health polling avoids decoding unused position and financing data and rebuilding retained reports for every page.
- Market-calendar queries reuse timezone rules, and lending screens reuse symbol validation instead of compiling it for every candidate.

### Maintenance

- Added allocation and concurrency regressions for the optimized paths, alongside existing statement-acceptance, session and DST checks.

## v3.20.0 — 2026-10-10 13:30 CEST

### What's new

- **Size a stock purchase before approving it.** Choose an exact number of shares or ask for the largest supported quantity, whether adding to a holding or opening a stock position. The plan shows funding, fees, margin and risk checks; it creates no permission to trade.
- **Compare the next action across your portfolio.** Read-only planning selects one next action from holdings and the accepted watchlist against explicit, expiring owner targets. It reserves no funds and avoids treating independent size estimates as one funded batch.
- **Lower CPU use during routine monitoring.** Repeated statement, order-history and analytical-publication reads reuse verified work while continuing to check for changed evidence.

### Added

- Stock sizing and portfolio planning through the CLI and read-only MCP. An incomplete sizing search reports its limits instead of claiming a proven maximum.
- Device-confirmed automatic mandate records and request lookup for Desk, a private investment console. Execution submission is not yet exposed by this integration; installing the release does not activate automatic trading.

### Changed

- The drawdown brake blocks orders that add risk when engaged or when required evidence is missing or stale. Reductions, closes and policy-classified hedges remain eligible under their other checks.
- After a drawdown brake engages, a full automatic mandate remains limited to protection until the owner confirms full scope again in Desk. Confirmation is refused while the brake is engaged.
- A stock or ETF sale can pass the short-sale recheck when current, complete inventory proves that it and all working sales fit within the held long position. Other order limits and execution checks still apply.

### Fixed

- Routine status and background reads no longer repeatedly decode unchanged statements, replay the full order history or decode every analytical window. Interrupted statement scans retain completed, verified parses for the next attempt.
- Stock sizing and planning recognize the canonical stock positions returned by the broker and preserve their quantity and currency.
- A failed account read no longer replaces dated equity evidence with an undated value.
- The website follows the saved System, Dark or Light theme across navigation.

### Maintenance

- Adaptive-order terms are preserved and checked through previews, broker encoding and order records; unsupported combinations and changed terms are refused.
- Go analysis checks both standard and trading builds, rejects failed analyzers and isolates source-path caches across worktrees. The build toolchain is Go 1.27.2.

### Upgrade notes

- For `drawdown.block_enforcement`, `shadow` and `advisory` are refused; `hard` is the supported value and an omitted value now means `hard`. A configured but unseeded capital ladder does not establish a drawdown threshold.
- Stock allocation ceilings apply when configured. Exact manual quantities distinguish advisory warnings, which require explicit acceptance, from hard funding and margin blocks.
- Existing policy values are preserved. Standard binaries and MCP remain read-only; orders still require the existing gated trading path.

## v3.19.2 — 2026-10-08 08:24 CEST

### What's new

- **The nightly TWS restart no longer holds up the S&P 500 breadth refresh.** The refresh used to wait two minutes for an answer the restart had cut off, then warn. It now resumes as soon as TWS is back.

### Fixed

- After the nightly TWS restart, the daemon log no longer warns two minutes later that the breadth connection is not ready or that its reads were cut off. The restart is logged once, as the connection's own loss and recovery.
- A chart or price-history request in progress when the IBKR connection drops now ends at once instead of waiting out its full timeout.

## v3.19.1 — 2026-10-08 07:48 CEST

### What's new

- **A daemon log that warns only when something needs you.** A nightly TWS restart, a known missing data subscription, a settled earnings answer or a routine daemon stop no longer produce a burst of warnings. Real outages during the hours your logging schedule covers still warn, once.

### Fixed

- `canary restart` no longer leaves the app stopped when another command starts the daemon during the restart (#55).
- A TWS or IB Gateway restart is logged once when the connection drops and once when it returns, instead of a burst of disconnect warnings and errors from each connection. Outside the hours your logging schedule covers, both lines are informational.
- "Market data not subscribed" now warns once per instrument per 24 hours, as intended since 3.19.0. A data-farm alert had stopped Canary remembering earlier warnings, and repeated order-preview quotes each counted as new.
- Broker notices about a currency pair name the pair, such as EUR.USD, instead of the base currency alone.
- Earnings lookups no longer warn every morning that the account lacks a Wall Street Horizon subscription. The first answer per symbol still warns, and earnings dates still come from Nasdaq.
- Stopping or restarting the daemon no longer logs chart refreshes and gamma calculations as failed.
- The FX backfill no longer warns in the seconds after the daily statement download. A failure that persists now names its cause.

### Maintenance

- The log monitor shows how often each sampled warning occurred and how many different messages were cut, and it redacts broker order references in message text.

## v3.19.0 — 2026-10-07 21:54 CEST

### What's new

- **Repay borrowed currencies from cash earning less elsewhere.** Currency leveling compares interest savings with conversion costs, preserves each paying currency's cushion and presents one repayment for your approval. It starts disabled and cannot be pre-authorised.
- **Trade bills and bonds by ISIN or CUSIP.** Preview a purchase or sale by face value through the existing gated CLI. Purchases require external issuer evidence, fixed or zero coupons, permitted maturity, valid size increments and an accepted broker WhatIf; sales stay within the held face less other working sales.
- **See bonds' rate and issuer risk.** Positions and buy previews show yield, duration and estimated loss from a one-percentage-point rise. Positions also show sensitivity to a one-basis-point yield move. Portfolio totals include issuer and currency concentration; stress adds a Rates and credit row. Unmeasurable bonds are named. These measurements introduce no new warning thresholds or trading blocks.

### Added

- One preparation and approval for a repayment containing several conversions: `canary proposals prepare-bundle`, `submit-bundle` and `bundle-status`. Review terms name every conversion and its bounds; receipts distinguish sent, refused, not sent and unknown outcomes. A repeated submission cannot send the repayment again.
- Cash-setting reads, draft checks and recorded saves for Desk, a private project that serves as Canary's console. Cautious, Balanced, Aggressive and Custom reflect the policy files' values. Order-limit changes require device confirmation verified by Canary; saves keep backups and provenance and report partial completion.
- Setup evaluation includes trade counts, usual volume and trade activity by time of day, recent average trade size, reconstructed rule-state changes and four previous sessions in hourly bars. The setup rule is unchanged; a reconstruction does not prove what was known at the original decision.

### Changed

- Cash management uses `[cash.sweep]` and `[cash.leveling]`, with separate cash pre-authorisation. Existing sweep configuration migrates after a backup, preserving values and comments.
- An exit may exceed notional and option-contract caps when it reduces absolute net delta for both its underlying and the whole portfolio, fits beside existing working orders and satisfies the option-cover checks. Missing evidence retains the caps. This also applies to already pre-authorised exit buckets after their existing notice and veto window: the maximum consequence is a larger single exit of the held position. Limit pricing, broker checks, freeze and the other admission gates remain.
- Sweep quantities move on a policy-controlled money grid: purchases round down and redemption targets round up, reducing approval invalidation from small account-value movements.
- Cash-setting saves without additional broker consequences may reuse a recent confirmation from the same Desk console. Changes that increase broker consequences require fresh confirmation; order-limit changes always require it.
- Policy explanations and settings describe exit exemptions, borrowing restrictions, sweep behavior and bond-maturity limits. Unwritten option and bond limits display not set.

### Fixed

- Competing-exit checks include journaled orders not yet visible in a broker snapshot, actual combination-leg ratios and directions, and option expiry when determining cover.
- Reused broker session identifiers match journal records only when contract, side and quantity agree, avoiding false matches and double counting.
- The sweep and currency repayment planner reserve remaining bond principal and accrued interest. Missing or inconsistent obligations prevent reuse of that cash.
- Bills and bonds no longer inflate equity-delta measurements or incorrectly trigger equity-exposure warnings.
- Bond quotes retain the required symbol while order requests use the resolved contract ID. Timeout diagnostics identify broker responses received, and bond lookup exposes trading class and market name.
- Bond and bill purchases are refused when their limit price reaches or exceeds the estimated remaining principal and coupon payments; sales are unaffected.
- Repayment receipts retain every conversion's identity and preparation. Waiting submissions, transport uncertainty, consumed references and partial sends no longer produce misleading prepared or nothing-sent results.
- Invalid prices outside a requested lending-history window no longer discard valid observations inside it. Refused observations identify the affected bar.
- Disabled order entry is attached to the relevant settings rows. Missing alert coverage says stress or order integrity instead of internal source identifiers.

### Maintenance

- Startup reads and historical-data timeouts share the relevant connection or data-farm incident instead of producing repeated warnings. Unknown lending contracts remain remembered across restarts for 30 days, missing-subscription observations survive restarts and lifecycle logs identify the running build. Overnight behavior still needs observation at its next real occurrence.
- Registry publication waits longer for visibility and reports and retries transient query failures.
- Privacy checks inspect account-value and cash figures, and a pre-commit hook checks the actual staged content.
- Regression checks avoid an intermittent archive-pipe failure. Builds share path-independent cache entries and reclaim older Go-cache entries when space is low.
- Claude receives the Canary skill through its plugin only, avoiding duplicate installation.

### Upgrade notes

- Startup migration backs up affected policy files and adds missing settings. Currency leveling remains off. The new feature's written defaults are a 10,000 base-currency trigger, a 250 base-currency cushion, a 2-basis-point slippage limit and a 30-day cost-recovery window; each is read from the policy file.
- Newly written defaults include a 1,000 base-currency sweep step, a 10-minute cash-settings confirmation window and a 30-year maximum bond maturity. Purchases within seven days of maturity, inflation-linked bonds, floating-rate notes and asset-backed securities are not admitted by the new bond path.
- New or missing order-limit defaults become 10% of net liquidation value and 10 option contracts, previously 5% and five. Existing written values are preserved. The 100,000 base-currency order ceiling is unchanged; applying a preset is a separate device-confirmed decision.
- Moving cash policy changes proposal revisions once; pending proposals may need renewed review. Older binaries may not read the new policy sections; retain the migration backups when planning a rollback.
- Standard binaries and MCP remain read-only. Currency repayments cannot be pre-authorised, and no MCP broker-write tools are added.

## v3.18.1 — 2026-10-06 06:57 CEST

### What's new

- **Policy files need no action on upgrade.** When it starts, the daemon now writes the policy keys a release adds, after backing up each file it changes, so the 3.18 order limits and cash-sweep sizing reach an upgraded install without a reviewed plan.

### Changed

- Daemon start migrates existing policy files in place: it backs up each file it changes, writes missing keys at their defaults, comments out retired keys and keeps every setting you wrote. It also applies the format conversions earlier releases left optional. `canary policy ensure` still writes only missing files, and `--dry-run` previews the migration.

### Fixed

- After a restart, 3.18.0 kept serving its last saved protection proposals instead of refreshing them. Every refresh failed with "proposal state is malformed", and `canary status` showed proposals degraded.
- After upgrading from 3.17, protection proposals no longer read blocked and order previews are no longer refused with `order_risk_limit` until a reviewed policy plan is applied.
- `canary policy help ACTION`, `canary recon help ACTION`, `canary reporting help` and a bare `help` such as `canary order help` no longer start the daemon just to print help.

### Upgrade notes

- From 3.17 or earlier, or 3.18.0 without the plan applied, the first start of 3.18.1 writes `[order_limits]` into `risk-policy.toml`. Your `max_notional` becomes the floor, `max_order_floor_base` (10,000 if you never set it), with a 5% of net liquidation scale and a 100,000 base-currency ceiling, so your order cap can rise to 5% of net liquidation value, up to the ceiling. To return to a fixed cap, set `max_order_ceiling_base` equal to `max_order_floor_base` and raise `policy_version`.
- An existing cash sweep gains its sizing defaults, including `no_buy_while_borrowed = true` and `bills_exempt_from_trading_max_notional = true`. The second lets a same-currency bill order exceed the order cap, up to the sweep's own cap: the larger of `max_order_notional` (written as 50,000) and `max_order_pct_nlv` (written as 10%) of net liquidation value. Each backup sits beside its file as `<file>.bak-<release>-<time>`.
- A daemon older than 3.18.0 cannot read protection proposals saved by 3.18.1.
- Standard binaries and the MCP server remain read-only.

## v3.18.0 — 2026-10-06 06:09 CEST

### What's new

- **See every limit in force and check that it adds up.** `canary policy show --explain` prints every limit, policy and runtime setting in force with its value, unit, source and meaning. `canary policy check` reads your config and policy files against each other and, through the daemon, against your live account (`--offline` checks the files alone), and names each implausible value with a reason and, where one applies, a suggested fix. MCP clients get the same report from `canary_policy_check`.
- **Order limits that follow the account.** The per-order limits now live in the risk constitution, `risk-policy.toml`, under `[order_limits]`. The order-value cap scales with net liquidation value between a floor and a ceiling you set, and a temporary larger cap is one override that Canary records in its journal.
- **A cash sweep sized from the account.** The cash kept back follows net liquidation value and planned needs, and each bill order stays between a minimum and a maximum size, so none is too small to earn back its commission. Bill buys wait while any currency is borrowed, because a bill earns less than the margin interest on the loan.
- **Protective stops that can be placed and stay the right size.** In trading builds, the order-value cap and the short-sale check (which treats any stock sale as a possible short) no longer refuse a broker-side stop that, with your other working sell orders for the same stock or ETF, sells no more than you hold. When you hold fewer shares than one of Canary's own stops would sell, Canary shrinks or cancels that stop on its own.

### Added

- `canary policy show SECTION` prints one policy file, table or settings group.
- `canary policy check --offline` runs the file checks without the daemon and names the account checks it skipped. Errors exit 1; warnings and notes exit 0.
- Cash-sweep status and rows show the cash kept back, the order bounds in force and any borrowing hold, with the action that clears it.

### Changed

- The order gates move from `config.toml` `[trading]` to `risk-policy.toml` `[order_limits]`. `max_notional` becomes `max_order_floor_base`, beside `max_order_pct_nlv` and `max_order_ceiling_base`; `max_option_contracts`, `allow_stock_short` and `allow_option_sell_to_open` keep their names. The `[trading]` keys still parse but no longer apply, and `canary policy check` warns while they differ.
- `canary setups coverage`, `options` and `markouts` print readable output instead of JSON; `--json` returns the previous output.
- Status, market, macro, proposal and data-health views fit ordinary terminal widths and lead with what needs attention. `canary macro --details` and `canary proposals list --details` keep the complete evidence, data health keeps every source row and `--json` is unchanged.
- The daemon now produces the portfolio stress verdict and the position risk flags. The CLI, MCP tools, app and Go client show the installed daemon's answer instead of computing their own.

### Deprecated

- The cash sweep's per-currency `min_tranche`, in favour of `min_order_notional`. A written `min_tranche` still raises that currency's smallest buy until you delete it.

### Removed

- The runtime settings `trading.limits.*`. For a temporary larger cap, `canary policy override --control order_limits.max_order_floor_base --reason TEXT --hours N` lifts the cap to `max_order_ceiling_base` until it expires; it needs `[override].max_duration_hours` in `risk-policy.toml`.

### Fixed

- The regime no longer reports confirmed stress when a high-yield bond fund (HYG) and market breadth trail a rising index while the official credit spread is fresh and calm. Only a red reading from volatility, funding, currency carry or dealer gamma can now overrule that spread.
- Confirming a prepared proposal such as a trailing stop no longer fails as stale when another proposal changes between review and submit, for example a cash-sweep order re-sized as account value moves.
- Trailing-stop proposals no longer read ready when the order gates would refuse them; they name the reason, such as a competing sell, missing order data or a quantity above the position.
- After a restart of the Mac, the log monitor no longer reports old log lines as new. Logging stays quiet through a scheduled overnight gateway outage, and delisted names still on the broker's short-stock list no longer log warnings every few minutes.
- `canary order --help`, `canary policy default --help` and `canary policy ensure --help` print their usage instead of an error or a bare list of flags.

### Upgrade notes

- Existing policy files are not rewritten on upgrade. Read the proposed changes with `canary policy ensure --dry-run`, save them with `canary policy ensure --dry-run --json > plan.json`, then run `canary policy ensure --apply-plan plan.json`, which backs up each file first. The plan adds `[order_limits]` to `risk-policy.toml`: your current `max_notional` becomes the floor, with a 5% of net liquidation scale and a 100,000 base-currency ceiling (or your current cap, if higher). Applying it can raise your order cap to 5% of net liquidation value, up to the ceiling.
- For an existing cash sweep the plan also adds the new sizing keys with `no_buy_while_borrowed = true` and `bills_exempt_from_trading_max_notional = true`. The second lets a same-currency bill order exceed the order cap, up to the sweep's own cap: the larger of its `max_order_notional` and `max_order_pct_nlv` of net liquidation value.
- Until the plan is applied, every protection proposal reads blocked and trading builds refuse every order preview with `order_risk_limit`. A configured cash sweep holds at `needs_your_number`, and `canary policy check` reports the missing order limits as an error.
- In trading builds the protective stop guard writes to the broker on its own. It only shrinks or cancels stock and ETF sell stops that Canary placed, after two checks at least 20 seconds apart on current position and order data; stops placed by hand are reported and never changed. It has no separate switch: trading mode and every other write gate apply as for any order, and a freeze holds a shrink but lets a cancel through.
- A proposal you prepared with `canary proposals prepare` before the upgrade must be prepared again.
- Standard binaries and the MCP server remain read-only.

## v3.17.0 — 2026-10-04 21:32 CEST

### What's new

- **Keep one watchlist and inspect volume turns.** A durable owner watchlist holds up to 20 US stock underlyings. Read-only setup evaluation compares completed five-minute bars with comparable prior sessions, exposes missing evidence and supports historical reconstruction.
- **Research borrowing fees and short interest.** CLI and MCP add named borrowing-rate reads, broader lending discovery, price and liquidity context, and a FINRA short-interest screen. Filters apply before the result limit; source dates, partial coverage and unavailable fields stay visible. Borrower costs are not lender yields, and short interest is twice-monthly reporting, not a live signal.
- **Review entry prices after a fill.** Canary schedules two quote-based markouts for qualifying stock and option fills it placed through its preview path. The read-only ledger shows captured or missing evidence; these diagnostics exclude commissions and never replace account P/L.

### Added

- `canary setups options` lists standard-call expiries and strikes, then reads one dated quote for the exact call the owner selects. Listings stay unquoted; delayed, frozen and missing quote states remain explicit.
- `canary setups coverage` reports completed-bar coverage, evaluation states and historical requests across retained sessions. Setup evaluation, options, coverage and markouts are available through CLI and typed Go reads, with no MCP setup tools.
- Lending screens include retained fee-date history and bounded market enrichment. FINRA screens add reported short shares, days to cover and listed-only filters; percentage of free float remains unavailable.

### Changed

- Setup reads reuse completed-bar observations, roll baseline sessions forward and resolve underlyings once per broker session, reducing repeated broker requests while preserving acquisition clocks and failure states.
- Known outages and repeated source failures now produce incident and recovery summaries instead of repeated warnings. Crash dumps use a separate log while log monitoring still reports them.

### Fixed

- `canary restart` restores the app service it stopped, including after an earlier daemon restart failed.
- Fractional option strikes no longer share quotes or Greeks with neighbouring whole-dollar strikes. Fractional-strike quote identifiers now preserve their decimals.
- Ordinary broker no-data messages containing exchange names no longer appear as parser-corruption errors.
- Fresh shared FX quotes no longer trigger false degradation warnings, an empty current-month Treasury publication no longer breaks an otherwise available series, and log-monitor cursor recovery no longer double-counts replayed days.

### Upgrade notes

- Setup parameters are observations, not validated trading signals. Historical reconstructions do not prove what was available at the original decision; missed markout targets stay missing and are never backfilled from later quotes.
- This release adds no broker-write authority or automatic submission. Watchlist edits change local preferences only; standard binaries and MCP remain read-only, and trading builds retain account pins, previews, approvals, journaling, policy and freeze gates.

## v3.16.1 — 2026-10-03 21:46 CEST

### What's new

- **Responsive status checks and reliable stopping.** Health polling no longer reparses retained reports, and background clients respect an explicit daemon stop.

### Fixed

- Fixed excessive CPU and memory use during repeated status polling by reading the committed statement summary instead of reparsing Flex XML. (#54)
- Report parsing is limited to one report at a time and honours cancellation during XML decoding. (#54)
- MCP pings, cancellation and shutdown remain responsive while a tool call waits for the daemon; queued work is bounded and excess calls receive a busy response. (#54)
- `canary stop` now keeps the daemon stopped until `canary restart`, including when background MCP or app clients attempt to start it again. (#54)

Broker-write permissions, trading limits and retained account evidence are unchanged.

## v3.16.0 — 2026-10-02 22:08 CEST

### What's new

- **See what currency moves contributed.** Completed-day FX contribution separates investments, currency cash and accrued interest across Day, Week, Month and YTD, with reconciled backfill and explicit evidence gaps in the CLI and MCP.
- **Read stock-lending income.** Positions show dated shares on loan; Edge, CLI and MCP show customer net-fee history. Missing sections and partial periods stay explicit. Fees are not added to account P/L, and payment and equity linkage still need broker commissioning.
- **More control over bill sweeps.** Whole-order minimums, fixed fee bounds and advisory purchase gains account for spread, fees and cash interest forgone. An audited runtime preference orders currencies, while Canary maintains supported settlement routes and holds expired or incomplete evidence.
- **Native settled-cash evidence.** Canary reads TWS's per-currency settlement schedule and can use an optional read-only Web API ledger connection. Flex Cash Report estimates and sanitized settlement diagnostics show coverage gaps without granting spending authority.

### Added

- Passive cash-field receipts and opt-in settlement probes report sanitized broker responses; ordinary account and risk reads keep priority.
- Cash-sweep reserve studies include native cash, borrowing and funding obligations, with current-session evidence and a durable decision trace.

### Changed

- Cash sweeps require broker-observed settled cash per currency. Account-wide figures, historical cash and journal estimates cannot authorize funding; unknown working-buy costs hold the sweep.
- Pending Canary DAY buys retain exact principal and fee reservations through restart and partial fills. Changed terms, stale bounds and unacknowledged buys still hold.
- Reconnect reports when no IBKR app is running, slows retries to once a minute and reconnects when an app starts.
- Held US bills and German Bubills with missing broker maturities use exact issuer records; missing or conflicting evidence holds the currency.

### Fixed

- A settlement schedule received before a confirmed fill can no longer fund a sweep, even when offsetting trades leave the final cash balance unchanged. Independently current native or Web API evidence remains usable.
- Bill purchases and redemptions respect whole-order minimums and the previewed order-value cap. Top-ups show fee-adjusted proceeds and the remaining gap without automatic resizing or repeated previews.
- Missing or malformed bill trading hours no longer fall back to assumed weekday windows; supported USD/EUR payment calendars include holidays and require reviewed, unexpired settlement routes.
- Ambiguous cash totals, invalid callback values and late subscription updates cannot replace verified native-currency funding evidence.
- Flex Cash Reports without a row report date use their exact statement-matched period end; conflicting dates remain refused.
- Large cash-sweep histories fit the observer read budget while retaining complete audit records in SQLite.
- Cash-sweep and budget status stay bound to the current account and paper/live mode, including when no proposals exist.
- Ignoring a proposal no longer reports success when the daemon refuses it.
- Option batches stop subscription churn while TWS has lost its IBKR backend link, and reviewed terminal holdings avoid repeated unsuccessful quote probes until their evidence expires.

### Security

- Updated the remote-relay development dependency Undici to address reported vulnerabilities. This release does not deploy the Cloudflare relay.

### Upgrade notes

- Existing private policy settings are unchanged. Cash-sweep activation still requires calibrated reserves and commissioned bill routes. Standard binaries and MCP remain read-only; trading builds retain account pins, previews, approvals, journaling and freeze gates.
- `min_net_gain` remains compatible and is advisory; missing or expired cash-interest assumptions affect advice only. Review the new sweep controls before activation. Portfolio stress calibration and buffer allocation remain open, tax review stays advisory and ETF fallback stays inactive.

## v3.15.0 — 2026-09-30 21:34 CEST

### What's new

- **Rule 3 is the premium budget.** Long option premium at risk, as a share of net liquidation value, replaces the available-funds reserve. The watch level follows the regime at 25, 20 and 15 percent, and the cap stays at 35 percent in every regime. While rule 3 or rule 15 is at watch or act, the Rulebook reports sell-only and order previews warn on buys.
- **Rule 15 has regime bands.** Net exposure watches and acts at 100/150, 100/130 and 75/100 percent from calm to confirmed stress, and the stress read takes rule 15's own verdict.
- **Rule 12 watches a long book with no index protection.** A long book without protection now reads watch as unhedged instead of passing.
- **Rule 19 watches margin headroom.** It reads the worse of current and look-ahead excess liquidity as a share of net liquidation value, with watch below 30 percent and act below 15. The stress read's margin row uses it, and while it is low, previews warn on buys and on sales that open a short.
- **The premium budget governor sells what fixes the most.** It sells the line that relieves the most open rules first, then the one with the most time value, then the largest loss. Every row names its place in the plan, the rules it relieves and the next candidates, and `canary proposals`, JSON and MCP show the top candidates and the whole plan. The governor follows the mode you configured and names the Rulebook file's review state instead of holding rows.
- **Cash sweep.** Idle cash above a per-currency float can go into same-currency bills on a ladder. `[buckets.cash_sweep]` is absent and off by default; US bills come from TreasuryDirect's public list, EUR, GBP and CAD bills from ISINs you list, with an ETF fallback you name. Bills are resolved, quoted and ordered as IBKR's BILL security type, a preview refuses a bill whose broker cost disagrees with its face unit, and the bucket can be pre-authorised with the full veto window.
- **A confirmed-stress open gives discretionary sales more time.** Budget, theta and issuer-trim option reductions wait 30 minutes after the open, stops keep 15, and readiness says which applies.

### Added

- `canary market --symbol <ISIN|CUSIP> --type BILL|BOND` looks up a bill or bond, and with `--json` its `attempts` name every request form tried and IBKR's answer to each.
- `canary positions` lists bills and bonds in their own section.
- The cash sweep status reports cash, cash equivalents and their sum per currency, the source of settled cash, and the bill it resolved.
- Rulebook results carry `sell_only`, and the budget governor's status carries `rulebook_review`.

### Changed

- Rule 3 measures long option premium at risk instead of available funds, and rule 15's bands live in the regime tables. A policy file that still sets a retired key loads with a note, `canary rules policy reset KEY` removes it, and the regime tables carry the new keys at their defaults.
- The Rulebook baseline is `rulebook-v5`.
- Settled cash per currency is derived from Canary's order journal, because IBKR's SettledCash is one account-wide figure.
- The tax review of bill rolls is advisory and holds no sweep row.

### Removed

- The `cash_reserve_min_pct` policy key and the top-level `net_exposure_watch_pct` and `net_exposure_act_pct` keys. Nothing else user-visible was removed.

### Fixed

- A US bill looked up by CUSIP or ISIN never resolved, because contract answers without a maturity or currency were dropped without a trace.
- The base currency's settled cash could show IBKR's cached account-wide SettledCash figure instead of that currency's own.
- The budget governor's rulebook basis measured available funds, so its limit relaxed as long calls lost value.
- Nothing changed in the order path of the buckets you already run: the same account pins, previews, approvals, journal and trading freeze apply, and only the ranking and stress-open timing described above differ.

## v3.14.0 — 2026-09-30 08:25 CEST

### What's new

- **Queue an approved reduction for the next open.** A governor, theta or issuer-trim reduction approved before the market opens can now be queued with fixed terms: the exact contract, a maximum size, a DAY limit between mid and bid with a price floor, and a send window shortly after the open. The owner signs the terms in Desk; inside the window the daemon sends the order through every gate a manual submit passes. A changed position, policy or account cancels the queue, and an unclear send is never repeated. Queues have no MCP surface.
- **Proposals say why they cannot act yet.** Every proposal, and every refused preview, prepare or submit, carries a readiness code such as market closed, opening window, unusable quote, wide spread, halted, broker unavailable or trading frozen, with the next open. A patient limit previewed before the open is refused at once instead of timing out on a quote.
- **A Gateway that stops answering is caught.** When the Gateway accepts history requests but answers none, Canary declares the stall once, holds further requests behind a probe every five minutes, and shows the stalled connection in `canary status`. After ten minutes it redials that connection, at most once an hour and never during a broker write. Data-farm breaks and recoveries now log warnings.

### Added

- `status.health.answer_path` reports each broker connection's requests in flight, last answer, recent timeouts and whether it is answering or stalled.
- Optional `[gateway] restart_time`, `restart_timezone` and `restart_grace` declare a daily local Gateway restart, so status can tell an expected restart from an unexpected outage. The annotation is diagnostic and never pauses reconnection.
- SPY and QQQ are quoted as their own market references for pre-market reads while the cash indices are frozen.
- In-the-money long options are proposed for a DAY limit close from the Rulebook's expiry act level, as `option_expiry_close`, so nothing is exercised by accident.
- Each preview, prepare and submit appends one line to a local event log in the state directory, with codes and ids but never tokens, order references or account numbers.

### Changed

- The option loss exit keeps working until expiry; only the profit trail keeps the `min_dte` floor (default 14). Single-leg profit trails carry their high water.
- Proposals that would sell the same contract merge into one row sized to the largest single requirement, never the sum; the others show as covered. Theta, issuer-trim and budget reductions wait while a same-side order for that contract is working or not yet acknowledged.
- Preview failures carry typed blocker codes instead of a single `preview_failed`. The RPC error class is unchanged.
- The broker heartbeat counts only received answers, so a session silent for two intervals is dropped and redialled.

### Fixed

- Approving two proposals for the same contract could send two sell orders whose sizes added up.
- `canary stop` and `canary restart` refused to recognise a daemon installed under a path containing spaces.
- Contract-detail lookups could wait out their full deadline with the answer already received, and a burst of details could block all inbound broker messages.
- A security IBKR re-listed under a new contract id failed every daily history read. Canary now resolves the new identity, retries once and warns.
- An option expiry rejected on every route no longer slows or aborts the gamma computation through per-leg retries.
- A budget reduction's reason now names the quantity the row will sell and the order-size limit that held it back.
- A held stock whose equity was cancelled, with current reviewed terminal evidence, is no longer probed for market data after every reconnect.

### Upgrade notes

- If directional-option exits are enabled, loss exits now apply below `min_dte` and in-the-money long options near expiry produce close proposals. Review `[buckets.trailing_stop.options]` after upgrading.
- Restart Desk and other consuming clients after upgrading. Queued authorisations need a Desk and companion that know their terms.
- This release does not enable automatic submission or grant broker-write permission. Standard binaries and MCP remain read-only; trading builds keep account binding, fresh evidence, confirmation or scoped pre-authorisation, journaling and freeze gates.

## v3.13.0 — 2026-09-26 21:34 CEST

### What's new

- **A daily market tape.** Review price moves, participation, volume pressure and fixed market leaders across completed sessions in the CLI, MCP and app. Retained daily observations show subsequent price changes; the tape is descriptive and has no forecasting or trading authority.
- **Issuer loss across the whole position.** The Rulebook combines related positions into issuer-loss scenarios, with same-issuer hedge credit, liquidity bands and a takeover scenario. New delta-swing, cluster-stress and loss-budget checks share their evidence with the brief, stress view and protection proposals.
- **Keep the exact action you reviewed.** Prepared proposals retain the reviewed order and preview through submission. Cosmetic policy edits preserve otherwise-valid preparations, while changed terms, revoked authority, stale evidence and consumed tokens still require the appropriate refusal or fresh review.

### Added

- Push status now distinguishes transport acceptance from device receipts, shows the latest delivery evidence and exposes a diagnostic push command. A receipt is evidence of the reported device stage, not proof that the owner read a banner.
- Order status identifies Canary-origin and untracked broker orders alongside the trading freeze. Pre-authorised proposals wait behind new hand-entered orders and retain deferred or held notices for later review.

### Changed

- Rule 1 now measures modelled issuer loss rather than gross exposure: the default watch/act bands are 30%/40% of account equity, trimming toward 30%, with 20%/30% bands for illiquid issuers. Review these limits after upgrading; unknown evidence remains explicit.
- Rules 16 and 17 start in tracking mode; rule 18 starts in alert mode. Cluster checks need owner-defined groups. Each offender shows its own limit and band, and the brief ranks attention across the Rulebook.
- Policy templates explain effective settings and default provenance. New files use `canary.*` kinds; corresponding `ibkr.*` kinds remain readable. Supported constitution revisions above 4 keep current reminder semantics, and the new format separates those semantics from the document revision.
- Startup creates missing policy templates without treating them as owner approval. Existing files remain untouched; `canary policy ensure --dry-run --json` previews an exact conversion, and `--apply-plan FILE` verifies the reviewed hashes, backs up originals and preserves effective settings.
- Healthy alert sources establish delivery independently of missing or stale sibling sources. Existing conditions do not generate a backlog push, and stored receipts continue to prevent duplicate delivery.
- HyperServe is updated to v2.2.0. Public Go clients retain additive source-health evidence, and socket timeouts at a caller's deadline report that deadline.

### Deprecated

- Opportunity `profile` selects no preset. The ineffective `exercise_reduce_only`, `allow_no_option_bid` and Rulebook `earnings_stale_days` controls are diagnosed as retired and omitted from new templates. Automatic opportunity exercise remains unsupported; `auto_submit = true` is rejected.

### Fixed

- A slow CLI startup version check can no longer supply the response to the following command. (#51)
- Market-data subscription saturation no longer opens the broker pacing circuit for unrelated reads. (#52)
- Completed or rejected gamma prewarms no longer remain stuck, and retained option-resolution evidence survives resets and partial restores. (#53)
- Breadth and chart recovery make progress without one failing symbol starving other work; delayed index data, closed sessions and futures sessions without trades retain their proper coverage and freshness meaning.
- Official macro and borrow-data reads preserve valid feed entries, provider clocks and failure evidence. Repeated broker failures and lost log-monitor coverage are reported without flooding each attempt into a separate incident.
- A malformed protection policy no longer blocks an independently authorised exit or trim. A budget governor missing an owner-chosen number switches only itself off; a broken terminal-evidence import is reported without preventing startup.
- A malformed configuration stops daemon startup only when broker connection pins cannot be read safely. Policy-file and optional-input failures stay visible on their own surfaces.
- Reopened alerts remain actionable when recovery fell between polls. Existing automatic-proposal veto windows, notices and consumed submissions survive a proven policy-identity upgrade.

### Upgrade notes

- Install the new reader before converting policy files. An older prepared action whose identity cannot be proved needs fresh review; an unproven automatic revision follows the existing notice and veto rules. Keep daemon/app state and notification receipts intact.
- This release does not enable automatic submission or grant broker-write permission. Standard binaries and MCP remain read-only; trading builds retain account binding, fresh evidence, confirmation or scoped pre-authorisation, journaling and freeze gates. New risk calculations can change verdicts and the proposals produced by already-enabled workflows.

## v3.12.1 — 2026-09-24 07:34 CEST

### What's new

- Portfolio reductions now wait for complete exposure data, the budget governor distinguishes missing cash data from an observed zero, and live app prices retain stream updates during refreshes. Trading limits, freeze settings, and broker-write authorization are unchanged.

### Fixed

- Portfolio risk reduction no longer chooses a direction from an incomplete book, which could increase net exposure when stale holdings or missing Greeks or FX concealed an offsetting position. (#48)
- The Rulebook budget governor no longer proposes cash-reserve sales when available funds or other required account evidence are unavailable. (#49)
- Live market prices and stream errors no longer revert to an older snapshot when an app poll completes. (#50)

### Changed

- Updated HyperServe to v2.1.6 for its WebSocket header and origin validation, request parsing, and server cleanup fixes.

## v3.12.0 — 2026-09-23 22:48 CEST

### What's new

- **Choose how the drawdown brake lets go.** Once engaged, the brake stays on until you release it with `canary policy reset-drawdown`, and that remains the default. Add `release = "automatic"` under `[drawdown]` in your risk policy and it also lets go by itself once fresh, verified figures show your loss back below the block line. Your high-water mark and loss history stay as they were, and stale or unverified figures never release it.

### Changed

- **The limits screen shows the over-hedge multiple.** `canary rules policy` now ends rule 12's line with the multiple in force, for example "act above 2× the band's top".

### Fixed

- **Untrustworthy equity readings no longer move the drawdown ladder.** Readings that are not finite numbers, are dated in the future, are older than the last one, or no longer match the connected account are ignored, and a risk policy with a non-finite floor or limit is refused.

## v3.11.1 — 2026-09-23 22:18 CEST

### What's new

- **Choose when an oversized hedge needs action.** Rule 12 compares your index puts with a target range and flags them when they exceed it. Two further points were fixed at twice the top of that range: where the flag becomes a call to act, and where Canary stops treating the puts as protection and counts them as a bet on a falling market. `canary rules policy set overhedge_multiple=1.5` now moves both. The default is still 2, so nothing changes unless you set it.

### Changed

- **A setting that did nothing is gone.** `cash_sell_only_pct` was listed among the Rulebook limits, but no rule ever read it. Canary now refuses to set it and drops it the next time you change your limits. Policy files that still contain it, such as those written by `canary policy default rulebook`, keep working, and `canary rules policy` notes that the line is ignored.
- **Sign-off pins keep matching.** The compiled Rulebook is still `rulebook-v3`. Rulebook fingerprints are now labelled `rulebook-fp-v5` and change once, because the list of settings changed; no limit changed its value.

## v3.11.0 — 2026-09-23 08:51 CEST

### What's new

- **Your Rulebook limits are yours to set.** `canary rules policy` shows every limit in force and whether it comes from the compiled baseline or your file. `canary rules policy set cash_reserve_min_pct=70` changes a limit, `modes.<rule>=off|track|alert` turns a rule off or up, and `canary rules policy reset` returns to the baseline. Your file, `~/.config/ibkr/policies/rulebook-policy.toml`, holds only what you changed, so every other limit keeps following the baseline. Without a file nothing changes. Agent sessions can read the limits but not edit them.
- **Net market exposure.** Rule 15 measures how far the whole book moves with the market: every position's stock-equivalent exposure, index protection included, as a share of NLV. It watches at 100% and acts above 150%. It is tracked by default and raises no alert until you set it to `alert`.
- **The premium budget can follow your Rulebook.** With `basis = "rulebook"` under `[buckets.budget_reduction]`, the governor proposes reductions whenever an option position exceeds the Rulebook's per-position limit or available funds fall below its cash reserve, without waiting for the drawdown brake. Rows start in shadow mode, as before.

### Changed

- Rule 2 counts a losing option position at the price paid rather than its lower value, so a fall in value no longer frees room to buy more of it. A gaining position still counts at its value.
- The compiled Rulebook baseline is now `rulebook-v3`. If your risk policy pins it under `[inventory.rulebook]` with `require_signoff = true`, update the pin to `rulebook-v3`, version `3`.

### Fixed

- After a TWS restart, Canary could report positions as current while only part of the book had arrived. It now waits until the downloaded positions account for the account's gross position value. (#47)
- An option exit that could not read a quote now says why, with `option_quote_broker_unavailable` or `option_quote_request_failed`, instead of asking for a live quote while the options session is open.
- `canary status` now names a Gateway or TWS that accepts the connection and drops it before the API handshake, instead of reporting a generic connection failure.
- Daily P&L for positions in a currency other than the account's base currency appears again in portfolio feeds.
- The IBKR code 1100 log line now describes a lost link to IBKR, not an order refusal.

## v3.10.0 — 2026-09-22 09:15 CEST

### What's new

- **Optional protection scheduling with a veto window.** Trading builds can schedule explicitly pre-authorised close/reduce proposals, with a default thirty-minute window and a veto action in the CLI and app. Automation is off by default; installation does not enable a bucket or change the owner's policy.
- **Budget reductions can be evaluated in shadow.** An optional governor proposes reductions against owner-defined option-risk budgets while preserving protection legs. Shadow proposals cannot submit. The daily brief also shows the constitution's warning/block levels and risk-capital figures.
- **Gateway logging can follow configured operating hours.** Cached calendars cover US equities/options, Xetra, London, Tokyo and Hong Kong, with preparation and post-close time. Conservative logging remains the default; scheduled quieting is opt-in and uncertain coverage retains warnings.

### Changed

- Repeated gateway failures and dependent history, proposal and gamma warnings share a bounded incident with reminders and a recovery summary.
- The daemon publishes protection alerts for consuming apps; it does not confirm phone delivery. For opted-in automation, a latched drawdown brake can bypass the notice and veto wait for eligible protection buckets; budget-reduction rows keep the full window.

### Fixed

- Delayed recovery work from a retired broker connection could disturb the current P&L subscriptions. Recovery and incoming frames now remain bound to the originating session; failed requests remain retryable. Broker-write gates, positions and balances are unchanged by this fix.

## v3.9.2 — 2026-09-20 20:18 CEST

### What's new

- **The daily statement check follows the exchange calendar.** Canary asks IBKR for a statement only after a US session day, and `canary reporting` names when the next check is due. Weekends and exchange holidays stay current on the last session's statement instead of starting a check that cannot succeed.

### Changed

- **`canary edge` reads like the other desk views.** The review is laid out as Evidence, Account P/L, Decisions by action, Findings and Options, every amount uses the house money format, coverage is stated once, and rows wrap without separating a currency from its amount. It replaces the single-block rendering.

### Fixed

- **`canary status` reported broker statements as "Action required" every Sunday.** The Sunday check asked for a range ending on Saturday, which IBKR answers with the undocumented Flex code 1025, and retried every thirty minutes until Tuesday. Reconciliation, positions and orders were never affected; Friday's statement was already retained.
- **An Edge headline without a selected pattern quoted a gate that had passed.** It now names the evidence gate that failed (coverage, scored count or action sample), and one session, one month or one date reads in the singular.

## v3.9.1 — 2026-09-20 16:08 CEST

### What's new

- **The Russell 2000 index is back on the market view.** RUT quotes and price history load in the CLI, the app and the MCP tools; the row had been empty since the index was first listed.

### Changed

- **The S&P sector map survives a daemon restart.** The map parsed from the daily membership refresh is kept in daemon.db beside the member list and restored at start, so allocation no longer falls back to the release baseline until the next refresh. A stored map older than the release baseline is ignored, and the database schema is unchanged.
- **A remembered chart series pauses once the broker says it has no definition.** The background history refresh no longer re-asks the broker about a delisted holding on every attempt; it pauses that series for the rest of the broker session and at least thirty minutes, logs the verdict once, keeps serving the recorded history, and resumes after a read that returns bars.

### Fixed

- **Russell 2000 (RUT) quote and chart never loaded; the broker answered "no security definition".** Canary described the index on CBOE, where only its options are listed; it now describes it on the RUSSELL exchange, as it does NDX on NASDAQ. Nothing about positions, orders or valuation changed. (#46)

## v3.9.0 — 2026-09-20 09:24 CEST

### What's new

- **Read Canary from your own Go program.** The module root package `github.com/osauer/canary/v2` runs the same read-only tool catalogue as `canary mcp` over the daemon socket, one connection per call and under the same per-tool budgets, so results and redaction match the MCP server exactly. `canarytest` serves the wire types on a temporary socket for tests. The daemon keeps every policy and broker gate.
- **Statement performance series.** `canary reporting performance`, the `reporting.performance` method and the `canary_reporting_performance` tool return the retained statement closes in the base currency, dated external flows (deposits, withdrawals, position transfers) and year-to-date sums of realised P&L, commissions, dividends, interest, withholding tax and fees, so a consumer can compute cash-flow-adjusted returns itself. No return is computed, a missing report date stays a gap, and the envelope names no account.
- **Sector allocation under GICS with fund look-through.** `portfolio.snapshot` classifies S&P 500 names by their GICS sector and other stocks by the broker's industry, and spreads SPY, QQQ and IWM over a dated sector-weight table whose as-of date travels in `look_through`. Both tables are signed market value over net liquidation, so they add up with cash. Holdings the broker no longer quotes and zero-mark rows awaiting a verdict are counted in `defunct_excluded` and `unquoted_excluded` rather than drawn. Classification is remembered per broker session and no longer stops at twelve names.
- **Option hedges are listed beside the proposals.** The proposal snapshot carries `option_hedges`: one record per held long option the exit engine holds as protection, with what it covers, the Rulebook's role and how that role was established, days to expiry, cost basis per contract unit, mark and market value. A hedge is a standing fact, so the record carries no threshold, premium return or order terms, and `counts.option_hedges` is separate from the proposal counts. A hedge's detail sentence now says that the whole-book check is Canary's own work and asks nothing of the owner.

### Changed

- **A single-name long put follows the same rule as a long call.** It is protection when it covers a long stock of its own underlying, otherwise directional. Before, its purpose stayed unconfirmed and the missing quote surfaced as blockers the owner could never clear; a leg no standing rule covers now gets no quote request and reports no quote blocker. Hedge-listed puts under the protection default are unchanged.
- **Discovery tries a logged-out listener last.** When IB Gateway and TWS both answer, the port that accepted a connection but never completed the handshake is tried last on the next cycle, the daemon warns once naming the port it tries first, and every failover is logged at WARN. Before, a logged-out Gateway on 4001 was tried before TWS on every cycle for the full handshake budget. Pinned ports and a sole listener are never reordered.
- **The broker's "no security definition" answer is remembered.** The connector, a quote's closed-market context, the allocation tables and the breadth sweep each keep the verdict for as long as it can stay true, and `canary restart` clears them all. Before, a delisted holding was asked about on every snapshot and the log repeated the same refusal every few minutes.
- **Broker-write authority is unchanged.** Hedge records and allocation tables place no order. Portfolio protection, fresh exact-contract evidence, and transaction-specific human authority remain binding.

### Fixed

- **Closed-market quote context no longer exhausts the history allowance.** The daily bars behind a quote's close, ranges and volume are read once per contract and kept until the market's next close, so other history reads stop waiting or timing out behind them.
- **Remembered chart series grow again.** A refresh now reads on the background lane and waits for its turn instead of timing out behind the interactive deadline, so a long series asked for by Desk fills in past its first window.
- **CME futures charts stand over the weekend.** A futures series read after Friday's close is not refreshed until Sunday evening New York time, and a venue without a calendar serves its last traded day on a one-day range instead of an error.
- **Quieter logs.** A socket the daemon closed itself is no longer logged as a read error, and a market-data request by contract description is no longer reported as a protocol misalignment.

## v3.8.0 — 2026-09-19 10:40 CEST

### What's new

- **Multi-leg option positions are reviewed as one unit.** Every recorded strategy and every underlying whose legs have no single decomposition appears as a `strategy_exit` proposal row valued as one position: net premium paid against the net close value at fresh leg quotes, the Rulebook loss line applied to that net figure, and a profit trail Canary manages from the unit's high-water close value. The row names its route, `canary strategies close` for a recorded strategy or a combo order at the broker; single-leg preview and submit refuse a unit with `strategy_workflow_required`. Legs of a unit raise no per-leg question.
- **Position rows report the listing venue.** `primary_exchange` carries the venue IBKR reports for each held contract (IBIS, NASDAQ, NYSE, ...), so a consumer that scopes work by venue no longer sees every holding as unmapped. The field is additive; existing fields are unchanged.

### Changed

- **Option purpose and grouping follow the book, not per-leg declarations.** Two long calls or two long puts of one underlying are standalone positions under the standing purpose defaults, not a spread that required operator declarations. Only opposite-signed legs reconstruct into a spread.
- **A hedge-listed put follows its measured whole-book role.** The protection default applies only while the role cannot be measured. A put the Rulebook classifier finds directional is exit-managed as directional and the record says so; a protection or unclassified role keeps the hedge and produces no exit row.
- **A long call counts as a hedge only over a short it can cover.** That is a short stock of its own underlying or, for an index call, any short stock in the book. A short elsewhere is unrelated exposure.
- **Broker-write authority is unchanged.** Unit rows place no order. Portfolio protection, fresh exact-contract evidence, and transaction-specific human authority remain binding.

## v3.7.0 — 2026-09-17 21:09 CEST

### What's new

- **Data health explains missing or restricted inputs.** The app, CLI and MCP show source availability, original observation times and automatic retry state; a bounded check can recheck required ordinary quote feeds.
- **Exchange calendars cover London, Tokyo and Hong Kong.** Sessions include lunch breaks and early closes, with explicit limits on published coverage.

### Changed

- **Automatic connections can select Gateway or TWS while keeping the account bound.** Account, client ID and trading-mode pins remain required; switching sessions requires fresh order evidence.
- **Approved standing option-purpose settings cover routine classifications.** Standard ungrouped long calls can be directional and hedge-listed puts protective, while exact declarations, strategy membership and economic conflicts keep precedence.
- **Usable delayed quote feeds are informational in service health.** Each quote retains its mode and timestamps; source failures and unknown modes remain visible.
- **Stress results identify their account scope only when account and position sources agree.** Broker-write authority, risk thresholds, execution evidence and freeze controls remain binding.

### Fixed

- **Statements no longer remain unverified when a received section has no activity.** Empty sections count as zero activity; missing sections and invalid populated fields still require evidence. (#44)
- **Ordinary quotes recover delayed data when live access is unavailable.** Retained delayed prices remain dated while live access is retried. (#43)
- **One-day charts retain completed-session context across weekends and closures.** (#42)
- **Current option bid/ask quotes no longer inherit an old last trade's time.**
- **Healthy idle app streams stay connected, while stalled writes remain bounded.**

### Security

- **App request logs omit query credentials.**

## v3.6.0 — 2026-09-12 21:15 CEST

### What's new

- **Continuous desk displays can follow broker updates.** `canary market --watch --json` streams account, position, P/L, and quote updates with explicit account scope and separate source times.
- **Charts retain validated history through feed outages and daemon restarts.** Saved data keeps its original dates and coverage, and a failed refresh cannot replace a usable series with missing data.

### Changed

- **Option-exit reviews distinguish ready, waiting, and blocked conditions.** Independently managed option pairs retain separate reviews, while hedge-listed puts require current evidence from the complete portfolio before qualifying for a directional exit.
- **Broker-write authority, trading limits, and freeze controls are unchanged.** Readiness is advisory; portfolio protection and fresh exact-contract evidence remain binding.

### Fixed

- **Held options no longer disappear from review when grouping or required evidence is unresolved.**
- **Broker trade times no longer appear newer because another update arrived.** Market-session labels follow the original trade time.
- **Stock fields that apply only to options no longer falsely block the complete-portfolio check.** Closed-session reviews can wait for live data without displaying an exit price or return.

### Security

- **The relay development image decoder dependency is updated.** The deployed Worker bundle is unchanged.

## v3.5.0 — 2026-09-12 08:57 CEST

### What's new

- **Market context is available to continuous desk workflows.** New read-only CLI and MCP tools provide benchmark and held-underlying quotes, bounded price history, portfolio composition, reconciliation status, and exchange sessions and closures. Quotes and charts retain their actual instruments, source times, price basis, and missing-data states.
- **Official macro calendars and publications are cached by the daemon.** BLS, BEA, Federal Reserve, ECB, and New York Fed calendars support bounded date windows, with separate publication feeds and visible source health. Failed downloads retain dated last-good data and retry automatically.

### Changed

- **Regime supports compact reads for agent workflows.** Full evidence and source quality remain available through the detailed view.
- **Risk decisions and broker-write authority are unchanged.** Portfolio composition reports current valuation; it does not replace risk exposure or statement performance.

### Fixed

- **Volatility no longer appears overdue during a US holiday before the next publication is due.** The latest completed close remains dated, nonconfirming context. (#41)
- **Official calendar downloads handle BLS timezones, BEA XML feeds, and New York Fed month transitions correctly.** BLS downloads use a tested browser-compatible request header.
- **Price history preserves month-end ranges and rejects oversized responses during acquisition.**
- **Gamma diagnostics distinguish an incompatible saved snapshot from a snapshot that has never been computed.**

### Security

- **Public-data downloads no longer send the owner's personal GitHub link in User-Agent headers.** A shared destination policy preserves each source's compatible request identity without adding personal contact details.

## v3.4.1 — 2026-09-06 10:00 CEST

### What's new

- **Brief puts assessment, findings, and coverage first.** The terminal and app share a compact overview with dated context. Use `canary brief --details` or expand the app's full brief for supporting evidence and source diagnostics.

### Changed

- **Regime and Stress are easier to scan.** Readings wrap to terminal width, recorded Regime evidence is qualified, and Stress separates risk findings from missing inputs. Detailed thresholds and transport errors remain available explicitly.
- **Risk decisions and broker-write authority are unchanged.** JSON and MCP retain full evidence, including unavailable values and source quality.

### Fixed

- **Brief no longer says everything else holds when checks are incomplete, and stale Regime bands no longer look current.** (#40)

## v3.4.0 — 2026-09-06 08:30 CEST

### What's new

- **Regime and portfolio Stress are back in the terminal and MCP.** `canary regime` shows all eight market indicators; `canary stress` shows margin, exposure, concentration, options, protection, and supporting risk evidence. Both support detailed human output and JSON, with matching read-only MCP tools. Brief remains the summary and points to these drill-downs.
- **Edge explains the evidence behind a decision review.** The automatic review now includes decision coverage, comparisons of the same decisions across holding horizons, monthly consistency, concentration, completed exact-contract option positions, and available local protection provenance. These are historical observations, not trading forecasts or proof of skill.

### Changed

- **The app makes portfolio protection easier to read.** Stop-loss coverage distinguishes individual protection from whole-portfolio reductions, proposal reviews are simpler, daily P/L sits below the market quotes, and rule evaluations explain their evidence.
- **Regime gamma describes local modeled response and expiry horizons.** Current-price exposure, zero-crossing depth, 0DTE and longer horizons, and 25-delta skew retain their coverage and quality limits; options positioning is descriptive and never a directional forecast.
- **Restored drill-downs preserve the existing risk decisions.** Broker-write gates, trading limits, and freeze authority are unchanged. Retired Regime/Stress history and forced-refresh controls remain unavailable.

### Fixed

- **Edge no longer overstates realized option results or hides an incomplete execution price.** Missing broker fields remain explicit, and account P/L requires adequate equity history. (#36, #37)
- **Regime breadth no longer manufactures annual highs or complete moving averages from insufficient history.** Invalid or incomplete observations remain unavailable. (#38)
- **Regime gamma no longer calls a negative current-price exposure stabilizing.** Classification follows the measured local profile and preserves stale, partial, and unrankable evidence. (#39)
- **Funding history includes both required months at month ends.** A failed monthly read cannot silently become a complete comparison.
- **Read-only previews no longer offer protection mutations.** Deployment verification accepts the isolated read-only preview while rejecting non-read browser requests.

## v3.3.2 — 2026-08-27 22:09 CEST

### What's new

- **Canary's public entry point now starts with the problem, then the right surface.** The README routes agent/MCP, CLI JSON, paired-app, and lower-level Go users from one local authority and shows the current automatic Edge review with synthetic data.

### Changed

- **The README and Pages now use one current Canary Edge capture.** The retired Brief/Settings gallery and its deleted regeneration command are gone; the replacement shows the automatic one-year review, 1/5/20-session matrix, findings, and historical-not-predictive boundary.
- **The Go example now requires a caller-chosen TWS client ID.** It warns direct library users not to reuse an ID already owned by Canary or another client.

### Fixed

- **Public safety copy no longer says the standard binary or MCP can preview broker actions.** The README, security policy, site, social card, and repository description now state the actual boundary: the standard binary has no broker-write path, and MCP has no preview or execution tools.

## v3.3.1 — 2026-08-27 21:05 CEST

### What's new

- **Edge now arrives with accurate discovery and a release-proven update path.** Public MCP copy names options, Reporting, and retrospective Edge review, while the release pipeline proves the prior signed standard binary can install the new public binary without touching a broker or restarting a process. Account data, Edge calculations, and order authority are unchanged.

### Changed

- **Binary activation is explicit for every installation path.** The updating guide distinguishes `canary update`, source `make install`, and manual binary replacement, including when `canary restart`, `make restart-daemon`, or an MCP-host relaunch is required.
- **Release verification now exercises the real public self-updater.** After GitHub, both tags, and the registry are verified, the prior same-major standard binary must install the exact new tag commit in isolated temporary roots with `--no-restart`.

### Fixed

- **The MCP Bundle and landing page no longer omit options, Reporting, or Edge or describe retired preview-only drafts.** Hand-maintained tool counts are rejected outside the generated inventory so this public surface cannot silently drift again. ([#35](https://github.com/osauer/canary/issues/35))
- **The historical regression spine can no longer run from a shallow CI checkout.** Every job that invokes it must fetch full history, with a negative contract fixture covering that requirement.

## v3.3.0 — 2026-08-27 19:38 CEST

### What's new

- **Canary Edge shows what the broker-confirmed record says about past decisions.** Without an intent journal or analysis form, it automatically reviews retained 365-day history: account return after confirmed external flows; adequately sampled stock and ETF opens, adds, trims, and exits versus leaving the prior position unchanged; fixed SPY, QQQ, DIA, and VIX context; and separate broker-reported realized option episodes and dated open option P/L. Market context is explanatory and never changes the score, while missing or incomplete evidence stays explicit.
- **Edge is available wherever review happens.** Run `canary edge`, open Edge in the paired app, or use the read-only `canary_edge` MCP tool; stock, ETF, and option rows expand into the exact facts and coverage behind the result without exposing a trading control.
- **This release changes retrospective analysis, not broker-write authority.** Current account balances, positions, order paths, trading limits, confirmation requirements, and freeze semantics are unchanged.

### Added

- **One broker-reporting setup now serves Edge and reconciliation.** `canary setup reporting` validates the shared IBKR Activity Flex Query, while `canary reporting status` and the read-only `canary_reporting` MCP tool report setup, backfill, section, and field evidence without exposing the Query ID or token.
- **Edge keeps stock and option evidence honest by using different review models.** Stock and ETF decisions use a fixed price-path comparison with materiality and sample gates; options report broker actuals and lifecycle coverage without inventing historical option marks, strategy names, intent, Greeks, or return on risk.

### Changed

- **An existing v3.2 database upgrades once before its first v3.3 broker connection.** The recoverable upgrade adds current and immutable Edge projection tables, requires temporary disk headroom for verified recovery artifacts, refreshes retained Flex XML into the current projection, and deletes no broker XML or account data; no manual cleanup is required.
- **Edge evidence refreshes automatically.** Canary requests a paced one-year statement backfill, revalidates it monthly, builds exact-contract daily-bar context in the background, and publishes one coherent fingerprinted snapshot rather than asking the trader to maintain analysis inputs.

### Fixed

- **A completed report with no Trades section no longer looks like an endless backfill.** Edge reports insufficient evidence, while a present but empty Trades section returns a valid zero-decision review.
- **Option results no longer turn absent evidence into zeroes.** Realized episodes and dated open snapshots preserve missing broker fields, and a proven-empty open snapshot remains distinct from no snapshot.
- **Changing the saved Flex query no longer lets old evidence certify the new query.** Canary invalidates the retired query generation and rebuilds the projection and backfill proof from the replacement.
- **A usable broker-history path no longer appears degraded merely because IBKR did not replay an informational connected notice.** Only an explicit farm failure marks it failed.
- **MCP help and discovery no longer omit Reporting or Edge or advertise stale tool counts.** The generated reference and server card remain the exact inventory; public prose describes capabilities without duplicating a number that can drift.

## v3.2.2 — 2026-08-24 11:40 CEST

### What's new

- **Failures now stop at the boundary that understands them.** The paired app reports stable source states, history reads respect caller deadlines, and routine earnings verdicts stay out of warning logs. Account values, positions, and trading controls are unchanged.

### Changed

- **Rulebook and reconciliation history now say where their evidence comes from.** Text output names `daemon.db` as the direct authority and no longer describes a separate ingest index that the current read path does not use.
- **The README now gets a new operator to a first proof sooner.** It leads with `canary status` and `canary brief`, separates product and Go-library boundaries, and points deeper setup and troubleshooting details to the handbook.
- **Release CI now pins the cross-compile job's exact commands.** Changes to any platform or trading build command are rejected unless the checked-in release contract moves with them.

### Fixed

- **Rulebook and reconciliation history reads no longer continue after their request deadline.** SQLite calls now receive the RPC context, so cancelled or timed-out clients release the work instead of leaving it running in the daemon.
- **Ordinary earnings results no longer look like provider failures.** `no date published` and unsupported-security verdicts stay in typed earnings state without warning; genuine provider failures still warn with their symbol and failure classification.

### Security

- **The paired app no longer includes internal boundary errors in public snapshots.** A failed source now carries a stable unavailable state and allowlisted message; raw broker, transport, daemon, and storage errors remain local.

## v3.2.1 — 2026-08-23 21:31 CEST

### What's new

- **The paired-app server now has an explicit ownership boundary.** It cannot inherit unrelated HyperServe settings from the process, and it shuts down through the lifecycle owned by the Canary command.

### Changed

- **The paired-app server now has one caller-owned shutdown path.** Canary owns Unix signal handling and passes its context to HyperServe, which performs one graceful shutdown when that context is cancelled.

### Fixed

- **Oversized or ambiguous paired-app requests now fail at the HTTP boundary.** JSON bodies stop at 1 MiB, trailing values are rejected, and an SSE connection exits when a socket write or flush fails instead of retaining a stale stream.

### Security

- **Ambient HyperServe configuration can no longer widen Canary's app server.** Canary uses HyperServe v1.6's deterministic option snapshot, leaving generic TLS, health, MCP, CORS, and filesystem-root capabilities off unless Canary explicitly adopts them.

## v3.2.0 — 2026-08-23 11:54 CEST

### What's new

- The guarded CLI order workflow is available again for exact single-leg stock, ETF, and option drafts, with the daemon's existing preview tokens and admission gates still binding.
- The paired app now has one workspace hierarchy and a desk-wide US or European date format, with optional weekdays and clearer last-close context in the daily brief.
- Canary's shipped Go dependency graph is smaller: updater signatures and Web Push use Go's standard library, relay WebSockets come from HyperServe, and build/documentation tools no longer enter the product module.

### Added

- **The gated free-form order path is back in the CLI** (operator decision, reversing part of the v3 reduction): `canary order preview buy|sell` mints a tokenized single-leg stock/ETF or option draft and runs the broker WhatIf without transmitting, and `canary order place` / `modify` redeem a submit-eligible token for that exact draft. Every daemon admission gate is unchanged and binding — mode/account/client pins, notional and quantity caps, short/sell-to-open authority, `trading.freeze`, origin policy, journaling, and the 10-minute one-shot token. The daemon side never left; only the CLI verbs were removed in v3. Protective stops, protection proposals, strategy close/reduce, and option exercise keep their existing constrained flows.
- **Calendar dates can use US or European order, with an optional weekday.** The preference applies across the paired app without changing typed timestamps, timezones, relative freshness, or market-session authority.

### Changed

- **A changed sibling policy no longer demands a second signature — or an audience.** The risk constitution's `[inventory]` pins stay factual in the typed JSON, but by default they are bookkeeping the desk surfaces keep to themselves: `canary policy show`, the brief row, its narrative, and the paired app mention pins only when a live policy identity cannot be read, no nudge is raised, and the monthly pulse completes on its own. The sibling file edit is itself the operator's decision; the pin update was a ritual and the daily disclosure was noise. Regulated desks restore the strict posture — visible comparison section, attention row, policy-drift nudge, monthly pulse held until the pin is updated — with the new v4 policy key `inventory.require_signoff = true`, documented in the risk-policy reference and visible in `canary policy show --explain`.
- **A greeks-driven unknown now says when it is expected.** Rulebook rows that go unknown because option greeks are missing (single-name exposure, time-value budget, hedge integrity) carry an explicit note while the session is closed: model ticks pause off-session, the gap normally fills at the open, and the unknown is the expected closed-market state rather than a fault. The status itself stays unknown — expected is still not clean.
- **The earnings row now names the one action that resolves a vendor date gap.** When no provider has published a date for a held name, the brief's earnings detail says to record the date with the `features.rulebook.earnings_overrides` settings key once the issuer announces it, instead of reading as an unactionable fault.
- **Monitor, Positions, Alerts, Orders, and Settings now share one workspace hierarchy.** The daily brief also names the completed session by weekday instead of repeating raw dates and generic last-close labels.
- **The product module now contains runtime dependencies only.** Go 1.27 modernization, isolated tool and documentation modules, HyperServe's WebSocket client, and a dependency allowlist keep analyzers and replaced protocol libraries out of shipped Canary builds.

### Fixed

- **The daily brief no longer contradicts itself about the optional Wall Street Horizon feed.** An account without the WSH research subscription saw two suffixes in one earnings row: the correct "feed unavailable, Nasdaq remains active" explanation next to a per-symbol "retained provider issue … retry=scheduled" note for the same permanently-unusable feed, every session, forever. The retained-issue note is now suppressed for a provider the code itself classifies as permanently unentitled, and for other non-retryable failures it discloses the real daily probe cadence (`retry=daily`) instead of claiming a scheduled retry.
- **Held-option "options closed" context now follows the official options calendar.** The warning was gated on a holiday-blind weekday clock, so on an exchange holiday option positions showed stale closed-session marks and missing greeks with no explanation. The official calendar (holidays and early closes included) now drives the flag, and its text says plainly that missing greeks on a thinly quoted leg are expected off-session.

### Security

- **The self-updater no longer ships an OpenPGP implementation.** Current binaries require the compact Ed25519 release signature and verify it with Go's standard library; releases still publish the PGP signature for older binaries, manual checks, and `install.sh`.
- **Phone alerts no longer depend on a general Web Push and JWT stack.** Canary now owns only the RFC 8291 encryption and VAPID ES256 surface it uses, backed by protocol vectors, malformed-input tests, and the existing typed delivery-result contract.
- The agent safety hook and Codex execution rules now cover `canary strategies close|reduce`: the strategy combo path previews and, with `--submit`, places a broker order, but neither guard matched the verbs, so an agent could reach a broker write without the prompt boundary every other write verb has. Both guards now treat the strategy verbs like the proposal and opportunity write verbs.

## v3.1.0 — 2026-08-14 08:50 CEST

### What's new

- **Option positions now behave like strategies.** Canary conservatively groups current option legs, previews close or reduce actions as one combo, and keeps broker submission behind the existing confirmation, policy, and freeze gates.
- **Protection covers more of the repair path.** Uncovered stock positions can request a governed stop proposal immediately, while eligible standalone long options can receive distinct loss-exit and profit-lock proposals without weakening hedge or intent classification.
- **The paired app is clearer and easier to maintain.** Current alerts explain their evidence and destination, the Monitor separates live findings from data gaps, logs are quieter and bounded, and an exact-version footer action can run the signed updater.

### Added

- Current option strategies are available in the CLI and paired app, with exact grouped combo previews for closing or reducing a position.
- Protection can request a trailing-stop proposal for an uncovered whole-share stock or ETF position, then reuse the ordinary preview and explicit-submit path.
- Eligible standalone long options can receive a fresh-bid loss exit or a separately armed native `DAY TRAIL LIMIT` profit lock. Both remain advisory proposals until explicitly submitted.
- `[gateway] maintenance_windows` configures scheduled broker resets. `canary status` and its JSON form now report backend-link loss episodes, maintenance attribution, and the last and longest outage.
- `CANARY_APP_LOG_LEVEL` sets the app server's log verbosity with the same four values as the daemon's `[daemon] log_level` config key.
- **The paired app now offers one-tap signed updates.** When a newer stable release exists on the installed major line, the footer names its exact version; one tap runs the existing verified updater, restarts the app and daemon in their safe order, and reconnects to prove the newly served version.

### Changed

- Alerts now present only current occurrences as the active list, explain the evidence behind each item, and keep routine housekeeping monitor-only. Rulebook paging follows the composite decision instead of leaf noise.
- Confirmed statement cash flows now resolve routine reconciliation confirmations automatically. A drawdown latch starts provisional, dissolves when a confirmed withdrawal explains it, and otherwise promotes fail-closed to the existing durable latch.
- VVIX and Funding amber bands now mean transitions rather than broad zones, healthy regime windows are explicit, and market-data gaps no longer read as failed portfolio measurements or actions.
- Breadth now defers cheaply while the broker historical-data farm is down, wakes on reconnection, and keeps paced retries until coverage recovers. Status reports degraded coverage and the next attempt instead of sleeping until the following session.
- The daemon's `[daemon] log_level` default moved from `info` to `warn`. Process-lifecycle markers (broker session established, app start/stop) still reach the log at any level so restart history stays reconstructable.
- Daemon and app logs now rotate at 64 MiB while running. Broker backend-link flaps are summarized as episodes, while an active-session loss or an outage past five minutes still warns immediately.
- The regime dashboard's overnight "HYG spot delivered no tick" warning is reserved for regular US trading hours, when a dead feed is a real fault; overnight thin tape is recorded on the typed data-quality surface without a log line.

### Security

- The Go toolchain moved to 1.26.6, picking up the upstream standard-library fixes govulncheck flags on 1.26.5 (XML/asn1 recursion limits, net/http idna handling, and related).

### Fixed

- **Development builds can no longer be mistaken for older releases.** Ahead-of-tag `git describe` versions, dirty builds, commit-only builds, and newer installed releases now fail closed instead of being ranked as downgrade candidates; `--force` remains the explicit manual replacement path.
- A held symbol whose contract the broker can no longer resolve now backs off after the definitive broker response instead of retrying at full poll rate.
- After the broker reports subscriptions lost (code 1101), the daemon no longer sends cancel requests for request IDs the broker already dropped; each futile cancel drew an error 300 ("Can't find EId") into the log.
- The app's source-health stamp no longer counts the derived Regime row as another failed source beside its stale inputs; it names the inheritance chain and uses the served freshness budget. (#34)
- Funding no longer caches a half-fetched Treasury series as fresh. Its two-month input is all-or-error, older observations cannot replace newer cache data, and late publication is named at write time.
- Public handbook pages and legacy redirects are restored after the v3.0.0 Pages publisher change. (#32)
- The command hook now treats quoted shell separators as argument data, so safe read-only commands are not rejected while actual retired-command invocations remain blocked. (#33)

## v3.0.1 — 2026-08-09 15:51 CEST

### What's new

- **The v3 brief now reports the desk's current evidence without inflating missing-data counts.** Dealer gamma reads the completed current snapshot, and Rulebook totals distinguish checks that do not apply from evidence that is genuinely unknown.

### Fixed

- **A completed dealer-gamma reading now appears in the daily brief.** The brief no longer performs an empty ad-hoc lookup that discarded Friday's cached result and incorrectly said no gamma data was available. (#30)
- **Rulebook summaries now preserve every canonical status.** Terminal stock-only checks are marked not evaluated when exact current holdings prove they do not apply, while stale, conflicting, option-bearing, or incomplete evidence remains fail-closed. The brief exposes not-evaluated and informational totals instead of folding them into unknown. (#31)
- **Release recovery now follows the version's owning branch.** v2 recovery controllers prove exact `release/2.x` state while v3 controllers prove exact `main` state, so maintaining the stable v2 line cannot be blocked by a hard-coded v3 branch assertion.

## v3.0.0 — 2026-08-09 12:34 CEST

### What's new

- **Canary 3 is a smaller, focused risk desk.** The daily brief, Action Queue, current and recovered alerts, typed account and position authority, protection proposals, constrained option exercise, order-lifecycle reads, settings, and the public Go TWS API remain. Broad scanners, historical dashboards, the terminal UI, and duplicate CLI/MCP adapters no longer ship.
- **Upgrading keeps the stable 2.x bridge explicit.** Install v3 from the signed release assets; existing v2 installations remain on the maintained `/v2` Go-module and updater line. When an older state root needs conversion, start the latest stable 2.x daemon once before v3.

### Changed

- **Major upgrades now cross an explicit stable-branch bridge.** Version 3 accepts current daemon and alert state or a genuinely fresh state root. An older installation must start the latest stable 2.x daemon once; v3 fails closed, preserving unsupported alert ledgers byte-for-byte, instead of carrying historical decoders in every startup. Current databases still use the out-of-place, verified, crash-resumable schema upgrade path, so future migrations and data cleanups remain first-class.
- **Verification now follows the product's safety boundaries instead of every historical implementation branch.** The retained spine covers broker-write admission and transport, account/data authority, option exercise, protection and reductions, current alert lifecycle, risk policy, Flex post-trade truth, current schema upgrades, paired-app routes, IBKR protocol contracts, integration lifecycle, and release containment. Superseded migration fixtures and overlapping package-local micro-tests are no longer maintained.
- **The daily brief is now a pure read and reports current policy adherence.** Opening it no longer acknowledges, stamps, or completes a process artefact. The post-trade Review movement summarizes current pass/watch/act/unknown rulebook evidence, while routine monthly evidence completes automatically when its due instant and current policy pins are proven. Missing or conflicting evidence remains an exception in the Action Queue.

### Removed

- **Historical migration code has moved out of the v3 runtime.** The legacy order, capital, settings, market-cache, decision-journal, alert-ledger and alert-registry importers, their historical binary corpus, and the retired Regime/Stress history RPC contracts are no longer shipped in v3. Stable 2.x remains the supported conversion route; current SQLite migration and cleanup machinery and fail-closed alert quarantine are retained.
- **Routine desk attestations are gone.** The brief acknowledgement RPC, paired-app reconciliation sign-off, manual morning/EOD/weekly `policy artefact` verb, presentation baseline state, and their compatibility tests were removed. Exceptional reconciliation repair remains available through the explicit human-only policy path; broker-write authority and trading guardrails are unchanged.
- **The two obsolete release smoke implementations are consolidated.** The `release-verify` and `release-smoke` targets remain as compatibility entry points, but both now use the retained isolated read-only wire smoke instead of scripts that called retired v2 CLI commands.

## v2.8.4 — 2026-08-08 11:26 CEST

### What's new

- **Risk-policy actions now explain themselves before you use them.** `canary policy --help` starts with the current state and lists every human-only action, while `canary policy help <action>` and each action's `--help` explain when to use it, what it changes and what it leaves alone. Drawdown reset now says plainly that it clears the retained latch and re-bases the high-water mark without changing limits, declared risk capital, trading freeze or broker-write guardrails. Reconciliation has the same group and per-action help, including why routine clean reports need no manual sign-off.
- **An active alert now opens into a plain-English explanation on the phone.** The detail names what Canary measured or could not prove, when it was observed and where to inspect the underlying evidence, instead of leaving terse labels such as “Option premium limit” unexplained.

### Changed

- **Every production app log record now carries an explicit severity.** Startup, argument, authentication and relay paths emit one structured physical line with a `level` field, and the binding app/release checks reject production logging paths that bypass that contract. Daily log monitors can classify these records without silently ignoring unlevelled failures.

### Fixed

- **Regime price freshness no longer advances on size- or volume-only traffic.** A subscription can remain alive while its price has stopped moving, so Canary now keeps a separate accepted-price clock for regime evidence; borrow inventory carries its own field observation time for the same reason. Stopped prices and old shortable-share readings no longer look newly measured merely because another tick arrived. (#15)
- **A working quote path no longer lights “Market-data farm issue” merely because TWS did not replay an informational farm-connected notice.** A recent successful broker quote now proves the path is ready; only an explicit broken or disconnected farm state lights the alert, while unavailable evidence remains unknown rather than reassuring.
- **Drawdown and option alerts now name the state they actually represent.** “Drawdown latch open” means a prior breach is still retained, not that current drawdown remains over the line or trading freeze is on. “Option-line exposure” means one non-hedge option line is above its advisory share-of-NLV threshold. Current typed Rulebook rows also retire the obsolete unnamed “Trading rule” compatibility alert.
- **A slow daily-history read no longer reads as missing official closes.** It now gets the same timeout as comparable reads and says plainly when cached bars are served, why the live read failed, when the cache was fetched, and the last session it covers.

## v2.8.3 — 2026-08-07 18:15 CEST

### What's new

- **Regime history now grows with decisions, not refreshes.** Stable market readings leave an hourly heartbeat instead of a full row every four minutes, while current measurements continue updating normally.

### Fixed

- **A quote no longer loses its first symbol when another IBKR session owns the live feed.** Canary now replays the request that triggered error 10197 after switching to delayed data, so a multi-symbol read no longer leaves that first result unavailable while later symbols succeed. (#27)
- **Regime history no longer stores the same decision on every four-minute refresh.** Canary still commits every complete snapshot, including fresh raw values and streak progress, but adds an append-only decision row only for the first reading, a semantic change, a re-enabled journal, or the hourly heartbeat. A durable receipt distinguishes an intentional skip from a crash so startup recovery remains fail-closed. This removes the duplicate growth called out in v2.8.0 without another history clear-out. (#29)

## v2.8.2 — 2026-08-07 10:51 CEST

### What's new

- **Canary can now tell which part of a gateway or alert path needs attention.** `canary status` distinguishes a closed local API port, an unfinished API handshake, and a lost TWS backend link. The new local-only `canary app status` separately reports app liveness, daemon alert coverage, and notification delivery health.

### Fixed

- **Dealer gamma can now use delayed data when IBKR rejects the live SPY or SPX spot feed with error 354.** During regular US option hours, Canary retries that underlying once and accepts the result only when spot and every option-model tick share the delayed clock. Text says `15m delayed`, JSON carries `data_type: "delayed"`, and delayed-frozen or mixed-clock inputs remain unavailable. (#27)
- **A transient authority-head timeout no longer leaves storage blocked until the daemon restarts.** Canary reopens mutations only after SQLite integrity, authority identity, monotonic-head, and external-watermark proofs all pass. Corruption, rollback, I/O, disk, read-only, and other failures stay fail-closed.
- **Concurrent lookups for the same unresolved contract no longer fan out into duplicate broker requests and warning lines.** One bounded request is shared across callers while each caller keeps its own timeout, reducing contract-definition churn without changing terminal failures or inactive-symbol safeguards.

## v2.8.1 — 2026-08-07 07:44 CEST

### What's new

- **Canary is listed in the MCP Registry again.** v2.8.0 reached GitHub but never reached the registry, so clients that install from it stayed on the previous version. This release restores the listing. Installing v2.8.0 directly from GitHub was unaffected, and nothing else about it changes.

### Fixed

- **A too-long server description can no longer reach a published release.** v2.8.0's registry description ran to 118 characters against the registry's 100-character cap, and that cap was checked only during publication — after the tag and the GitHub release were already public, where nothing could be corrected. The description is now shorter, and the limit is checked beside the version stamps, so an over-long one fails before it can be tagged or published.

## v2.8.0 — 2026-08-06 07:53 CEST

### What's new

- **Before you upgrade: the first start on this version deletes most of Canary's stored analytical history, and it cannot be undone.** Copy `daemon.db` out of Canary's state directory while the daemon is stopped if you want to keep any of it. `canary rules history` will be empty from this version on and does not refill. The full inventory of what goes and what stays is under **Changed** below.
- **AI clients can read Canary's daily brief in one call.** The new read-only `canary_brief` MCP endpoint returns the same assembled Review and Ready result as `canary brief`, including the inputs Canary could not read, instead of asking an assistant to rebuild the desk view from several smaller tools. It cannot sign off the morning or end-of-day brief, stamp an artefact, acknowledge anything, place an order, or change process state.
- **Account and position results say exactly what they know.** Both JSON results now name one account and paper/live mode, the source, whether the result is available, and whether it is current, stale, or of unknown age. Account results also say which individual fields the broker supplied. Existing numeric fields remain in place for compatibility, but a zero counts as a real zero only when its field is marked available. The terminal and paired app use the same information, so unavailable money shows as unavailable and an old or incomplete empty position list cannot read as an empty book. A base currency the broker has not proven is no longer assumed to be USD: it reads `—`, and the money rows that depend on it read unavailable rather than in a currency nobody confirmed.
- **`canary status` has a `Market access` row, so a missing market-data subscription is visible in one place.** The row names what the gateway refused, the IBKR code, when it happened, and when Canary will ask again. The paired app's Data quality row names the same cause instead of reporting a refused symbol as a plain "quote unavailable". It is an observation with a thirty-minute window, not an entitlement record: features holding a cached result keep serving it, nothing is switched off because of it, and the row is absent when the gateway has refused nothing.

### Changed

- **Starting this version clears most of Canary's stored analytical history, once.** Canary's beta releases kept every raw market refresh and every analytical event forever, and the authority grew to hundreds of megabytes carrying them. The first start on this version removes: every cached market snapshot Canary can re-fetch — contract details, FX rates, trading halts, borrow inventory, breadth and option-chain data — the rule, stress and alert analytical events, the dealer-gamma compute and skew-diagnostic corpora, earnings provider outcomes, history imported from pre-SQLite journals, and all but the two most recent regime readings. What the desk runs on is kept: current state, broker and order evidence, preview-token tombstones and order-ID floors, capital, risk-policy, statement and reconciliation records, earnings-identity proofs, submitted and ignored proposals, and anything Canary does not recognize. **There is no way back once the daemon has started, so take that copy first.** The upgrade does take a verified copy of the old database, but deletes it once the new one is published and its own backup verified. What survives on disk afterwards is a copy of the already-pruned database, so the removed history cannot be recovered from it.
- **Three history commands lose their stored rows, and one of them stays empty.** `canary regime history` and `canary stress history` are emptied by the clear-out above and begin accumulating again from the first start. `canary rules history` is emptied and **does not refill**: rule transitions are no longer written at all, so the command keeps working but has nothing to return. Current rule state is unaffected — it lives in the rulebook and every surface that shows rules reads that, not the transition log. This is a one-time reset, not a retention setting: nothing is trimmed on any later start.
- **A multi-account login without an account pin is now refused rather than answered.** `canary account` previously returned figures with an unavailable marker when it could not resolve which account it was reading; it now says it needs one selected account and asks you to configure an account pin. Capital events, reconcile dismissal and brief sign-off refuse on the same grounds. A single-account login and any pinned login are unaffected.
- **Canary no longer pretends to be a web browser when it looks up an earnings date.** The Nasdaq request now sends no user-agent, origin, or referrer rather than claiming to be Nasdaq's own web app. Earnings dates are unaffected, verified against the live endpoint after the change.

### Fixed

- **The daily brief and app no longer describe unavailable account data as clean.** Brief rows refuse zero-premium and zero-hedge claims until current account and position data is proven, and the app footer reports Data gaps rather than Live. Order paths and trading limits are unchanged.
- **Reconciliation no longer combines Flex statements from sibling accounts.** A report now uses only statements belonging to the selected account, says how many sibling statements it skipped, and stays unavailable when it cannot resolve one account or no retained statement belongs to it. Report identities include the account scope, and storage or parse failures leave the public result with a short, fixed reason instead of exposing raw file or provider text.
- **Switching accounts no longer reuses another account's capital history.** This is the per-account re-keying v2.7.0 deferred to this release. Equity peaks, drawdown latches, capital events, and reconciliation state are stored separately for each account and paper/live mode. The first read safely adopts an older single-account record only when that record already proves the same account, with live mode inferred where the record predates the mode field; unresolved scope is refused rather than guessed.
- **Slow MCP reads no longer fail before the daemon has finished them.** Several tools gave up before the daemon had finished: history, order preview, proposal refresh and opportunity refresh had a 35-second limit in front of a 55-second daemon limit, and `canary_status`, `canary_calendar`, `canary_breadth` and `canary_regime` sat at budgets equal to or below the daemon's, where the two race and the daemon's own typed timeout can be lost. Every daemon method now has one shared timing record, and CLI and MCP callers add their own small margin to it. Tests compare the real daemon dispatch table and every MCP tool against that record, so a new method cannot quietly recreate the mismatch.
- **A regime indicator no longer goes blank when the gateway stops feeding it.** One missed price tick blanked a whole row, so the credit reading went dark 131 times in a fortnight — once for four and a half hours, through most of a US session, while TWS had lost its link to IBKR. The market had not moved; only our sight of it had. Each row now keeps showing its last measured reading, labeled as held and dated, instead of erasing it. A held reading can never confirm stress, earn eligibility, or bank a session towards persistence. It is still a ranked reading, so it can hold the board above the floor where a blank row would have forced a data-quality verdict — which is the point of keeping it. `canary status` still names the lane under Data quality so the outage stays visible. Rows recompute the moment their inputs return, and a row with nothing measured yet still says so. Substituting daily closes for the missing tick was tried and rejected: replayed over the same fortnight it would have understated credit stress in 94 of 131 cases.
- **Dealer gamma no longer presents an old failure as if it were happening right now.** When a compute fails and the options session then closes, the daemon deliberately does not retry until the next open — but the surface kept quoting the original gateway error, so a Friday-afternoon failure read as a broken gateway all weekend. The failure is still reported, now with the time it happened and when the next attempt is due. A desk that has never computed gamma at all now says that too, instead of rendering a blank card with no reason. The underlying spot step also stopped discarding the gateway's own rejection, so an account not subscribed to SPY or SPX data no longer gets the same "no live tick" wording as a gateway that was merely quiet — IBKR 354 is named in the reason, and it is the one cause the account holder can act on directly. (#26)
- **A red dealer-gamma reading can no longer be talked out of counting by the calmer index.** The combined SPY+SPX row decides its color by weighting each index by the gamma actually sitting on it, so SPX normally decides. The depth test that then asks whether the red is deep enough to count towards stress did not, and a calm SPY cancelled out an alarming SPX in two separate ways. It averaged the two gaps without weighting them, so a book reading SPX 2.5% below its zero-gamma with ten times SPY's gamma on it came out at −0.05% — the wrong side of the crossing — and was refused as too shallow. And when the heavier index had no zero-gamma crossing at all — dealers short gamma across the entire modeled range, the most amplifying reading this indicator has — it had no gap to average, so it was dropped from the test altogether and the calm index decided alone. That second case read red and was refused as too mild, while the strictly worse book, both indexes short across the range, counted normally. The test now averages what each index's reading is worth rather than the distance it happens to have measured, weighted the way the color was. Same thresholds throughout — the desk stops discarding reds it had already recognized. (#28)
- **The dealer-gamma band and gate now describe themselves accurately.** Every surface spelling out the red band said "spot below gamma-zero" when the reading is red only more than 2% below it — the same sentence's yellow band already claimed everything within ±2%. `canary regime --explain` also named the gate as "gamma gap ≤−0.5% below γ-zero" without saying which gap of the two indexes it meant. Both now say what they measure.
- **A regime cluster getting worse can no longer make the alarm quieter.** **This reaches confirmed stress in situations that previously read early warning, so expect act-grade escalation where you used to get watch.** That is the intended direction: the rule exists to catch a bad tape with corroborating weakness, and a red corroborates at least as well as an amber. Two of the stress rules counted the clusters sitting at yellow. A cluster that deteriorated from yellow to red left that count, and if its red was not yet deep or persistent enough to confirm, it joined no other count either — so the rule stopped matching and the reported stage fell. On a 5% down day with VIX up 40%, breadth and gamma amber and everything else calm, the desk read confirmed stress; moving gamma alone from amber to red made it read early warning instead. Nothing had improved. Those rules now count clusters at amber *or worse*, a number that cannot fall when the market deteriorates.
- **Backtest output no longer describes four regime thresholds as stricter than they are.** The backtest builder carried its own copy of the threshold wording beside the daemon's, and the two had drifted: a VIX/VIX3M ratio of exactly 1.00, VVIX of exactly 110, a funding spread of exactly 75 basis points and a 2% weekly yen move were each described as amber when the classifiers read all four as red. Backtest rows also recorded a display name where the threshold version belongs, so replayed rows could not be grouped by the values that produced them. Both surfaces now read the same single source. Live regime output was already correct and is unchanged.
- **Alert history no longer grows without bound.** Every heartbeat and hold evaluation appended a stored event, so the alert log grew continuously whether or not anything changed. Alert evaluations no longer append to the event log at all; the current alert record, which every surface already read, stays the authority.

### Known and deliberate

- The two dealer-gamma depth fixes and the amber-or-worse cluster count all push the same way: the desk escalates more readily than it did. No threshold moved. Each one stops a red being discarded after it had already been recognized, but the three together mean a tape that read watch under v2.7.1 can read act here.
- The two v2.6.1-sweep findings that v2.7.0 said would ride the per-account ledger release still ride: the FX-exposure rule can still corroborate a clean 0% over settled foreign cash on a multi-account login, and the disclosure floor for delta-less legs still sums unconverted figures. `internal/risk` is untouched in this release. Neither gets worse, and the common desk shape errs loud rather than quiet.
- Regime decision events are still unbounded and will grow the authority by roughly 450 MB a year, most of it consecutive identical readings. The one-time clear-out above does not change that, and no retention setting applies to it yet. ([#29](https://github.com/osauer/canary/issues/29))

## v2.7.1 — 2026-08-04 07:36 CEST

### What's new

- **Every breadth reading now names the trading session it came from.** A breadth number is one session's close, and the daemon keeps serving the last good one rather than publish a partial refresh, so a lane that had quietly stopped producing used to show plausible percentages with no date anywhere on screen. `canary breadth` now prints the session date and marks it once a newer session has closed; the JSON and AI-client surfaces carry the same `stale` flag; the app's Breadth row names its session and turns degraded when a newer one is overdue. The numbers still print either way, because an old close is real evidence, just not today's. The ordinary post-close window is exempt: that daily refresh is a full 503-name fetch taking over an hour, and the row stays clean while it runs.

### Fixed

- **Market breadth no longer stops updating for the rest of the day after a brief gateway drop.** Breadth reads over a second broker connection that was built once at daemon start and never rebuilt, so a mid-session blip left it dead while everything else recovered within half a minute. It is now redialled whenever it is found dead, on the same widening retry delay the main connection uses. (#25)
- **`canary status` no longer calls breadth healthy while its connection is dead.** The breadth row took its state from the main broker connection, which is not the one breadth reads over. It now reports that second connection, and says `degraded` when it is down while the main one is up.
- **A routine "market data farm connection is OK" notice no longer erases a real connectivity break.** Any such notice cleared the record of a lost TWS-to-IBKR link, and because that link is what marks every data feed unavailable, the next notice turned a live outage green in `canary status`. Only the notices that name the link clear it now.
- **The daemon log says what breadth is actually doing.** A whole-universe fetch failure wrote one warning per S&P name and now collapses to one line per distinct cause with a sample of the names. Breadth also announces when it leaves its retry cadence for the next daily tick instead of going quiet.

## v2.7.0 — 2026-08-03 22:31 CEST

### What's new

- **Push alerts recover rule by rule instead of all-or-nothing.** Since the alert inbox cutover, one unresolved input silenced all fourteen rulebook rules and, through the delivery baseline, every other source's pushes. Coverage is now per rule: an honest unknown or a declared input degradation un-covers only the rules resting on it, every other rule alerts and recovers normally, and the gaps are disclosed by name instead of implied. Shape violations and forged or expired evidence still take the whole source down, as they must. (#19)
- **`canary alerts` shows what push delivery rests on.** A new read-only command lists which producers claim coverage, the rulebook's per-rule gaps, and the snapshot state delivery waits on. `canary status` now leads with the same push-readiness headline and collapses healthy subsystems to a count, so only exceptions render.
- **The standing reminders work from a bare policy file.** Reminder cadence is operating schedule, not risk policy: the reconcile warning defaults to 2 rolling days, the monthly pulse defaults to 09:00 on the month's first working day (a working-day count, so it never lands on a weekend), and the nudge clock reads the machine's local timezone. Authored keys remain as overrides and an invalid override still fails the schedule closed.
- **Earnings checks stop treating an honest "no date scheduled" as a provider fault.** A vendor-definitive no-date answer is accepted, a just-elapsed date reads as no-date-published instead of starting a 24-hour per-name lockout, and securities with no issuer earnings by nature — indexes, funds, bonds, bills, cash — are disclosed as exempt in the catalyst rules instead of degrading them to unknown.
- **Risk rules say "unknown" instead of passing a book they could not measure.** When a name's exposure cannot be converted to your base currency, the per-name cap could pass "0.0% of NLV" over an unmeasured book, the pre-earnings freeze and winner-trim rules skipped the same names, and the hedge ratio lost them from its denominator. All four now show such names as a named unknown; a breach measured on other names still stands, and a partially measured sum that used to read as a breach reads unknown too, because a partial sum cannot prove one.
- **TWS and IB Gateway 10.47's renamed currency rows are understood.** 10.47 can prefix each per-currency balance row with `$LEDGER-`, which failed the old field check and silently erased the whole breakdown, taking exchange rates and the FX-exposure rule with it. Both spellings now parse, a mid-upgrade mix parses, and a row arriving in both spellings with different values is refused with a warning rather than resolved by arrival order.
- **Earnings dates resolve for `BRK.B` and `BRK.A`.** Nasdaq answers a dotted class-share request and then echoes the symbol back with a slash, so the announcement named `BRK/B` where `BRK.B` was asked for and the payload was refused as a format change. It is per-issuer rather than a rule about dotted symbols: `BF.B` and `LEN.B` keep the dot and always resolved. The slash is now accepted only where the request used a dot, position for position, so the announcement still has to name the security that was asked for. (#18)
- **The weekend no longer blanks the market state.** From Saturday evening until Monday's first dealer-gamma compute, the Monitor and `canary regime` opened with "Market state undefined — data incomplete": the gamma cache ages past its 24-hour closed-session bound while the closed market makes a newer compute impossible, and that one aged input voided the whole read. Regime inputs now report how current they are through one typed model — fresh, not due, pending, stale, overdue — so a feed idle because its market is shut degrades the read and is named on it, while the other clusters keep reporting. Two independently broken inputs still blank the state, as they always did.

### Changed

- **The app's header shows motion.** The market-session line reads "opens in 1d 0:16:32" and counts seconds live instead of sitting on a still minutes figure; the canary mark, the header row and the eye toggle that masks account values are larger.
- **The exposure-composition bar stopped dressing as an alert.** A composition split is a preference read, not an annunciator; it now renders on the panel's neutral plate ramp instead of green-and-blue lamps, and its neighbouring shares sit far enough apart on that ramp to separate at a glance rather than reading as one block.
- **The Desk stress verdict now consumes the regime governor's severity.** The regime side can confirm a stress stage while holding its severity at watch — thresholds pending backtest, no tape co-sign — and the portfolio-stress engine still escalated to urgent off the raw eligible-red count, so one screen showed an amber "held at watch" regime beside a red URGENT desk. Cluster-driven confirmation now carries act-grade weight only when the governed severity is act or higher; a governed watch reads as watch on the desk, with a row naming the hold. Tape-driven confirmation is exempt, as it is for the governor itself: a live SPY/VIX shock still confirms at full grade.

### Fixed

- **Reads on a freshly started daemon no longer time out behind the startup warm-up.** A cold boot fans out hundreds of contract and history lookups to warm the S&P 500 breadth and dealer-gamma views, and every request on the shared broker client queued strictly first-come-first-served behind them — `canary chain SPY` during the warm-up could starve for minutes and fail with "timeout: context deadline exceeded". Warm-up traffic now books only a few pacing slots at a time, so an interactive read arriving mid-warm-up waits behind at most that handful of requests instead of the whole fan-out, while the warm-up keeps its full pace whenever nothing interactive is waiting. Broker-write pacing is untouched: order traffic never rides the background lane. (#24)
- **Protection and order-integrity alert coverage stopped flapping on a busy desk.** Both sources' 30-second heartbeats read open orders through a reload that demands a quiet journal head; a burst of journal writes or a loaded machine could fail that read for one tick, and every failed tick was a 30-to-60-second covered→unavailable→covered flap, alternating between the two sources. The reload now waits out a mid-write burst, a heartbeat retries a transient read within its own tick, and only a read that still fails is reported unavailable — with the condition that opened each window now named in the daemon log. Coverage semantics are unchanged: nothing cached ever proves a current negative. (#21)
- **The `canary app` host no longer dies mid-refresh while a device is streaming updates.** The snapshot handed to the live event stream partway through a refresh shared its source-freshness map with the refresh still writing to it, so serialising that snapshot while the same cycle recorded its next source aborted the whole process on a concurrent map access; every paired device lost the host at once. A published snapshot now carries its own copy.
- **The Desk stress verdict no longer reports a clean exposure pass over a book it could not fully measure.** A held name the aggregator cannot value in your base currency — no FX rate, an unpriced stock leg — is dropped from the exposure map entirely rather than zeroed, and the exposure and concentration rows compared what was left against their limits as if it were the whole book. A large unmeasured position could therefore read as "No exposure-based de-risking trigger". Both rows now name what is missing and refuse the clean pass; a breach the measured names earned on their own still stands at full grade. This is the same rule the risk engine adopted above, applied to the desk. (#23)
- **The theta-budget rule no longer adds a foreign option leg's extrinsic value to the base-currency budget unconverted.** A leg with no exchange rate is disclosed as uncomputable instead of entering the total wrong by the exchange rate.
- **On a multi-currency account, unrealised and realised P&L no longer swap places with one currency's ledger slice depending on wire arrival order.** Account totals now always come from the account's own rows and the per-currency breakdown from the ledger rows, whichever arrives first.
- **A bond sharing a stock's ticker no longer appears as that stock holding in `canary watch` and the AI-client watchlist.** Only equity rows join the watchlist now; with both actually held, the equity wins every call instead of flipping between reads. The daemon's own displays were fixed in v2.6.1; this closes the two adapters that kept their own copy of the join.
- **Weekend and off-session daily P&L is no longer labeled as the last completed session's result — and the true last-session figure now exists.** The figure IBKR serves off-session is the running change since the last regular close, marked at off-session prices; it now reads as exactly that, with the P/L frame time disclosed in the app. The real last-session number is captured at the official close — early closes included — and served as its own row in the brief's Review; a daemon restart spanning the close or a wedged stream reads "not captured" rather than a silently wrong value. The running number itself was always the broker's own; only its label, and now its companion, change. (#20)
- **Alert pushes flow again on desks where they had silently stopped.** One pre-cutover occurrence carried an evidence time written by a retired producer, and the ledger's replay protection refused every snapshot behind it — no push since 2026-07-22, while delivery health read healthy because nothing was ever attempted. A cutover row that can never be delivered no longer binds that check, every rule binds for rows that can, and a refused snapshot now reports delivery health degraded instead of empty-and-green. The coverage half of #19 lands in this release's per-rule coverage work above; the issue stays open until a first delivered push proves the path end to end.
- **Alert coverage no longer drops on schedule gaps the calendar explains.** A Friday-close gamma read counted as stale all weekend — roughly 40 uncovered hours every week — a Monday pre-open row degraded the whole stress cluster, and the first refresh window read as a source error every trading morning. All three now read as scheduled quiet: the options calendar bounds closed-session freshness, a cluster whose stale rows are all not-yet-due is excused, and the alert composer accepts the bounded morning-grace pending state. Confirmation eligibility is untouched: a prior-session compute still cannot confirm stress.
- **The trading-halts health row no longer flaps stale on a quiet tape.** The row aged by the feed's own content clock, which runs a minute or two behind a just-completed fetch; it now ages by the fetch itself, with the feed stamp kept for display.
- **The alerts panel no longer keeps saying "Alert refresh unavailable; retained state shown" after the feed is back.** Only a successful recovery fetch retired that line, so a delivered live event left it standing over a working feed, sometimes for hours on a closed session. A delivered event now retires it; a malformed one does not.
- **Upgrading across this release no longer refuses to start on retained regime history.** The boot-time integrity check demanded that decision lines written before this release render byte-identically under the new currency model, so the daemon crash-looped on any store carrying that history. A line proven by its key, publication time and fingerprint now stands as history under its own policy version; divergence within one policy version still refuses to boot.
- **Monitor's Regime "Show detail", the regime tiles, and the Desk "Show detail" no longer appear dead on a phone.** The detail deck they open sits below the whole Desk grid, so the opened panel could land entirely below the fold; the tap worked and nothing visible happened. The opened panel now scrolls into view. (#22)
- **The stress tile stopped captioning an exposure-driven verdict with the margin cushion.** The figure under Stress was hard-wired to the cushion — on an exposure-driven urgent, the one healthy number on the book. The tile now names the daemon's own top driver with its served reading (for example "gross delta 171% NLV"), and falls back to the cushion when no driver reading is served.
- **The capital drawdown ladder no longer measures the connected account's equity against a peak adopted from a different account.** Repinning to a smaller sibling fabricated a block tier and repinning to a larger one collapsed a real drawdown to ok. A mismatched session now reads tier `unknown`, the report names the `bound_account` the ladder follows, and an engaged block stays visible across the repin. Re-keying capital state per account is deliberate follow-on work in the guardrail-scoping release.

### Known and deliberate

- Two v2.6.1-sweep findings ride the per-account ledger release rather than this cut: the FX-exposure rule can still corroborate a clean 0% over settled foreign cash on a multi-account login, and the disclosure floor for delta-less legs still sums unconverted figures, which an understating pair just under the floor can mute. Neither gets worse with this release, and the common desk shape errs loud rather than quiet.

## v2.6.1 — 2026-08-02 10:05 CEST
### What's new

- **The rulebook evaluates again on a TWS login that holds several accounts.** v2.6.0 restored positions and balances for such a desk, but `canary rules` still reported `account: unavailable` and returned all eleven account-dependent rules as unknown. Ten of the eleven now evaluate. FX exposure stays unknown on a book holding a non-base leg, because this release withholds a multi-account login's currency rows until each row can be attributed to its own account, and a base-only reading would be a guess rather than an answer.
- **A multi-account desk can place orders again.** IBKR terminates its account list with a trailing comma, and the check comparing your pin against the connected session read that empty final entry as a malformed account. A valid pin came back as `gateway_account_mismatch`, and the desk refused every broker write. A related fault could rebind a multi-account session's identity to a sibling, with the same refusal as the symptom. It denied orders; it never misrouted one.
- **Earnings dates resolve from Nasdaq again.** Nasdaq changed nothing. The parser required a response shape the endpoint does not serve, so no name had resolved a date since v2.5.2 and every rule needing a catalyst date reported unknown, with no error on any surface. Ambiguous payloads are still refused rather than guessed. (#17)
- **A treasury or bond no longer shows the daily move of the stock that shares its ticker.** Non-option holdings were priced by quoting their bare symbol as a stock, so a treasury symbolled `T` wore AT&T's quote and printed a daily move around 252%. Bonds, bills, funds and futures now keep the broker's own mark and carry no quote context and no day change. Equities are unaffected.

### Fixed

- **A bond, bill, fund or future no longer reports a market value roughly a hundred times too large.** IBKR quotes these as a percentage of par against a face-value quantity, and Canary multiplied the two, so a bill marked at 98.5 on 10,000 face published as about 985,000 instead of 9,850. The broker's own market value is now reported. No rule verdict moves, but the portfolio's aggregate dollar delta is computed separately and still enlarges on such a holding: preview a derisk sweep on a book like that and read the per-leg quantities before submitting.
- **The account Canary reports as connected is one account, never a list.** A login holding several accounts served the whole comma-joined string as `connected_account`, so the app and AI clients named every account at once. It now carries the account the session is scoped to, and nothing at all when a multi-account login has no pin.
- **The FX-exposure rule no longer reports a clean 0% on a book it could not measure.** Only equities form a group, and the check for a genuinely single-currency book walked groups, so a foreign bond, bill, fund, future or cash leg was invisible to it. Every held leg is now inspected. One foreign bond was enough to trigger this.
- **Option-premium, extrinsic-budget and exit-discipline rules no longer read a foreign leg's premium as if it were already in base currency.** With no exchange rate available, the raw contract-currency figure stood in, which understated some pairs and suppressed the disclosure of legs that could not be measured. Such legs are now marked at substitution: the premium rule reports unknown, and the other two list the leg unconditionally.
- **Two holdings that share an underlying no longer report a portfolio percentage counting only one of them.** The base-currency total behind concentration came from a single representative row, so a name held across two currencies or two issues looked smaller than it was. An exposure rule could pass a name that should have tripped, and the engine could decline a trim it owed. The group still displays one row rather than all of them.
- **Percent-of-portfolio figures no longer use a sibling account's balance as the denominator.** A second, untyped reader of the unattributed account cache supplied the net-liquidation figure every percentage divides by. On a multi-account login the value is now absent, and the bounded refresh supplies an attributed one.
- **Unrealised and realised P&L report the account total rather than one currency's slice.** Where a tag arrived both as the account's base-currency figure and as per-currency rows, the reader took whichever currency sorted first alphabetically. A desk holding CHF, EUR and USD saw the CHF slice presented as the account figure.
- **Futures are no longer understated by a contract multiplier read as 1.** A rule that coerced a multiplier of exactly 100 applied to every non-option row, not only the equity rows it was written for.
- **`canary status` and the terminal dashboard name the account the session is pinned to.** Both led with the connected identity, which on a multi-account login is the comma-joined list, so the session line claimed the desk was scoped to every account at once. An unpinned multi-account login now reads `auto-detect`.
- **A multi-account login gets a clean `unavailable` from the cached account fallback.** The shared streaming cache keeps no per-account attribution, so nothing at read time can prove its contents belong to the pin. Refusing also stops the fallback masking the summary failure that sent the read there, which is what hid the rulebook fault above.

### Security

- **A release can no longer be narrowed on its way out, and its required market gate can no longer be switched off.** v2.6.0 bound publication to one commit and a complete evidence set, but two settings could still be overridden when the pipeline started. Narrowing the build platforms left assembly treating that subset as the whole release, and the inventory was counted only after the tag had been pushed, so an incomplete release could reach a published tag before anything objected. The other switched off a market-data check the release smoke requires. Both are now refused from the command line and the environment alike, along with every other setting a release path reads that could weaken a gate. The payload inventory is proved by exact name before the tag is pushed as well as before publication.
- **The identity scan refuses to run on a half-merged working tree.** `git ls-files --cached` lists an unmerged path once per stage, so a conflicted file was scanned repeatedly and spent its reviewed allowance several times over, then reported its content as stale. It now names the unmerged paths and refuses, rather than passing over content that is not what will be committed.

## v2.6.0 — 2026-07-31 21:12 CEST

### What's new

- **The app wears its new design: Panel Dark.** The paired app is now a dark cockpit annunciator panel. The Monitor is a fixed grid of instrument windows — every regime cluster the daemon ranks and the desk's rules, protection and stress — each with an engraved legend, a state caption that lights amber or red only when its own condition does, and figures that always stay in plain readout ink. A master annunciator sums the panel and never disagrees with it: when a red exists that the panel cannot show, or a governor holds severity down, the master's subline says so in words.
- **Gauges show their triggers.** Every regime indicator now serves a compact trip anchor beside its worded bands ("trips <40% (50d)"), dealer gamma serves its measured spot/γ-zero pair, and the stress read serves the margin-cushion watch floor (`cushion_trip_pct`). Monitor windows print the trigger engraved beneath the reading — "cushion 76% · trips <35%" — so distance-to-trouble is read at a glance, and a window whose producer serves no trigger stays reading-only: the app never invents a cutoff.
- **All six regime clusters have windows.** Funding and FX join Breadth, Volatility, Credit and Dealer gamma in a fixed three-across grid; the first four keep their seats. The morning brief's Ready movement now also counts staged protection work — "2 protection proposals are ready to act, with 1 more blocked" — as a served fact that joins the brief's content identity; staging is never authority to place anything.
- **The Brief is a real briefing.** The daemon now composes the morning brief as prose — a lead verdict, Review and Ready paragraphs, and a closing line — from the same facts the row view showed. Clean topics fold into summary clauses, the text grows exactly where something is flagged, and unread sources are named rather than skipped: unknown is not clean. The row view remains as the fallback when a narrative is not served.
- **`canary brief` reads the briefing too.** The terminal renders the same composed prose the app does, wrapped to a readable measure, with watch-class clauses in amber and act-class in red and figures left in the terminal's own ink; pipes, `NO_COLOR` and `CANARY_COLOR=never` give the plain sentences. Prose carries no per-row reason, so a short **Degraded inputs** list under the briefing names each unread row and why it went cold — nothing is disclosed less than the table disclosed. An older daemon, or a payload whose movements did not compose, still gets the row table, and `--json` is unchanged.
- **Depth moved into sheets.** Protection proposals with the trim controls, the full 14-rule checklist with its evidence, and the underlyings book with its bulk actions each open as a full-height sheet from their Monitor window; the Monitor itself stays a single calm glance. Option-exercise opportunities appear only when they exist, as an advisory bar on the Protection sheet.
- **The lamp test.** The Monitor's stamp line counts live sources ("10/10 sources ok") and opens a detail dialog showing every wired feed with its state and evidence time, delivery health, and the daily broker-report check. A dead feed turns its Monitor window into a dead instrument — dimmed, keeping its last good figure with its timestamp — instead of pretending calm.
- **Settings is the instrument's back panel.** Engraved banks for notifications (level segments, push state, safe test), workflow switches with printed state words, the process-evidence record (moved here from Alerts), a six-cell status grid, and a stamped type plate.
- **`canary stop` puts the desk's local processes down without a kill command.** It stops the app first and the daemon second — the order that keeps a running app from starting a replacement daemon mid-stop — and `--app` or `--daemon` stops just one. Before stopping a daemon that still has work in flight it says what that work is, in the daemon's own words ("open-orders  3 working"), and asks; the same work its idle shutdown already refuses to exit on. A script answers with `--yes`. `--force` means one thing only: escalate a process that ignored SIGTERM to SIGKILL once `--timeout` has passed. An app supervised by launchd is unloaded rather than signalled, because KeepAlive would otherwise put it straight back and the command would be reporting a stop that did not happen; the reply says how to bring it back. MCP servers are counted and named with their AI client, never signalled: that process belongs to the client that started it and already exits with it.
- **A market-data feed that has gone quiet is now visible in the regime dashboard's own timestamps.** Every per-scalar freshness stamp on a regime row was written when the snapshot was assembled rather than when the value arrived, so each one read about a second old whatever its true vintage — two legs of the same row came back identical to the microsecond. A subscription the broker still labels live but which has stopped delivering ticks therefore looked exactly like one that is ticking: the data-type flag reports the subscription's mode, and the timestamp, the one field that could have revealed a silent feed, was overwritten with read time. Each measurement now carries the instant its own tick arrived. Two limits are stated where they are read: in frozen mode the broker re-sends its last known value on request, so a frozen quote's stamp is essentially read time however old the value is; and the stamp advances on any tick, size and volume included, so a name delivering only size ticks still looks alive while its price is frozen. Nothing fails, degrades, or blocks on the new number — it is measurement, and a stamp that is missing or ahead of the daemon's clock is served as no timestamp at all rather than as a fresh observation, which is the same conservative reading as before.
- **The off-window VIX3M leg is dated from Cboe's own published close, so a broker that keeps answering with a stale value is caught.** Outside Cboe's publication window nothing bounded how old the served VIX3M could be: the row read `not_due`, which exempts it from every age bound, so the volatility source read healthy indefinitely. A dead subscription was never the reachable failure — that returns no tick and correctly reaches `overdue`. The gap was a gateway that keeps answering: a lapsed market-data entitlement, or a stale contract id. Off-window the served leg is now Cboe's official daily close whenever one covers the last completed session, and comparing it against the broker's own reading is what makes a stuck subscription visible. The verdict is served as `vix3m_cross_check`: agreement, official-only, and pending-publication vouch for the leg and keep `not_due`, while disagreement or an unverified leg fails closed to `overdue`. On a disagreement the official close is served and the broker's reading is retained beside it, so the discrepancy is inspectable rather than asserted. Cboe publishes after the session, so for the evening between the close and publication the broker leg stands in, bounded to one session; in session the gateway remains the source and the check does not run, because Cboe publishes closes, not intraday values. An official close never earns confirmable freshness — the row lands on stale, so it can neither bank a persistence session nor confirm stress the way a live same-session tick can.

### Changed

- The Alerts tab is a pure annunciator log: active entries carry their source placard, severity-tinted title and a worded age line (weekday within the week, date beyond it), act entries sort above watch, and a seven-day extinguished register sits beneath; a confirmed-quiet desk shows the engraved ALL DARK poster. Source coverage and delivery health moved to the lamp-test dialog.
- The header carries the canary mark, a minutes-precision session chip that counts down in both directions ("RTH · closes 3:59" / "opens 17:12"), and the account dataplate in mono; the market strip is fixed to SPY, VIX and QQQ with neutral delta ink — readouts never lamp. A closed market now states why in the chip itself — "Weekend · opens 2d 14:30", holiday names included — instead of hiding the reason in a tooltip.
- The account strip always states the trading mode: LIVE in the plate's engraved register, PAPER as a red field with white text in the TWS simulated-trading convention. An absent pill is no longer how live mode reads.
- Briefing prose is capped at a readable measure on wide screens; the phone layout is unchanged.
- Money renders in restrained tints rather than full alarm colors, and full saturation is reserved for lamp bars, the master wash and marks; the open-orders journal renders as engraved order bars with an explicit read-only foot line.
- The MCP tool descriptions caught up with the desk. `canary_status` names the `storage` subsystem and says what a fail-closed database means for reads and writes; `canary_stress` states that a low margin cushion is urgent on its own authority, even when the headline action reads stand_down; `canary_regime` and `canary_stress` document the served trip anchors, and the monitor view's cluster and thresholds; `canary_settings` names the rulebook keys and the earnings overrides behind the rulebook's `override` source.
- `canary --help` lists its 36 commands in three groups — Desk for the account, its positions, orders and risk; Markets for quotes, chains, screens and regime research; System for running Canary itself — one command per line, short enough to fit an 80-column terminal instead of wrapping the flat list into a wall. The full summary of every command stays where it is read closely: `canary <command> --help` and the CLI reference, which now carries the group as a column.

### Fixed

- **The daemon no longer refuses to start after a restart that lands while a regime row is holding a frozen reading.** When an indicator's evidence is not fresh, the live path deliberately freezes its streak record and keeps the last fresh reading, but the startup consistency check re-derived that reading from the current snapshot — claiming a write the live path never made. The two disagreed, there is no repair path at that point by design, and the daemon failed closed and would not boot. The check now preserves the prior value when the served row proves the writer froze. Everything it actually guards is unchanged: a fresh row's reading is still re-derived and still fails closed when it disagrees.
- **A single bond or treasury holding no longer empties the whole positions list.** IB omits the contract multiplier on bond, bill, cash and fund frames, and Canary treated the absence as corruption and discarded the entire staged download — so one held treasury made every position disappear, for any account. Those rows now read as a single unit, which is what the rest of the desk already assumed. Real derivatives keep the strict check: an option, future, future option or warrant that arrives without a multiplier still fails its download rather than being published understated.
- **Two holdings that share a symbol each report their own daily P&L.** IB repeats a base symbol across treasury issues, and a future repeats one across expiries, so a desk holding two issues of the same treasury — or one future in two expiries — had both rows collapse onto a single internal position identity. The later row's contract won, and the earlier row then displayed the later one's daily figure as if it were its own; a wrong number, not a blank. Every row now carries its own contract identity, so the figure beside it belongs to it. Treasury and bill rows only became visible at all with the multiplier fix above, which is why this surfaced now.
- **Positions and account values survive a TWS login that holds several accounts.** Such a login streams every one of its accounts over the single account-updates subscription. Canary read the first sibling row as proof the stream was misrouted, latched a fault that rejected all later rows, and then resubscribed without the account pin — which rebound the stream to whichever account the gateway happened to list first, so the pinned account's own rows looked foreign and the fault latched again. Positions stayed empty, and the account summary showed the sibling's type and its zeroed balances while the P&L stream kept reporting the real ones. Sibling rows are now dropped quietly, a resubscribe keeps the account it was bound to, and the summary guard compares against that account instead of the raw account list — the case the earlier fix in this area could not see.
- **Restarting the daemon no longer reports a failure that did not happen, then leaves the phone's app stopped.** A restart stops the app first so it cannot start a competing daemon, waits for the new daemon, and brings the app back. The wait was a flat 15 seconds, but before the daemon accepts connections it verifies its whole state database, and on a desk with real history that takes closer to a minute. The restart declared the healthy daemon dead, and the app it had quiesced stayed down until someone noticed and started it by hand. The wait is now derived from the size of the file being verified, so a slow but healthy start is a wait rather than a failure, and the same applies to `canary status`, which used to give up after five seconds during a normal boot. A daemon that genuinely dies while starting is now reported in milliseconds instead of after the full wait, and the daemon prints what it is verifying and how long it took, so the pause is legible instead of silent.
- **Daemon startup no longer gets slower every day, and the state database stops growing without bound.** The daemon was writing its entire contract lookup cache into its permanent evidence ledger once a minute — 5.1 GB of it in eleven days, accelerating, none of which anything ever read back. Because every start re-verifies that ledger before opening for business, the desk was paying for those unread copies as startup delay that grew by roughly a minute a day. The cache is a local copy of contract details the broker re-serves on request, so it is now kept as current state only; nothing that a trading decision rests on left the ledger. Startup also stopped verifying the database a second time after applying no changes to it, which was half of the remaining wait. On the first start after updating, an affected installation now removes only those exact unused cache snapshots through the normal crash-safe schema upgrade, compacts the database out of place, keeps a verified compact recovery copy, and retires the oversized old backup only after a durable cleanup receipt proves success.
- **AI clients no longer get tool timeouts while the daemon is starting.** An MCP tool call opened its daemon connection inside its own answer budget, and `canary_status` — the tool an assistant reaches for first — allowed two seconds for both. Since the daemon verifies its state database before it accepts connections, and that wait now scales with the file, a healthy boot on a desk with real history answered every tool the client tried with "timed out after 2s". The connection is now opened under the daemon's own readiness budget and the tool's budget starts once it is open, so a slow start is a wait rather than a failure. A daemon that is genuinely stuck still fails, with the reason and the PID.
- **The daemon log path we print is the one in use.** `canary status`, the gateway-down hint and `canary daemon --help` printed a fixed `~/.local/state/ibkr/ibkr-daemon.log`, so a desk with `CANARY_LOG` set was sent to a file nothing was writing — exactly when it was chasing a daemon that would not start. They now print the resolved path, with the home directory still shown as `~`. The log itself also follows `XDG_STATE_HOME` the way the daemon database always has, so a moved state directory no longer leaves the log behind in `$HOME`; on such a desk the next daemon start writes beside the database, and the old file stays where it is.
- One ragged row no longer discards an entire official data series. The CSV reader locked the field count to the header, which made the loader's own short-record guard unreachable, so a single malformed line dropped every observation. Affects the VVIX and Federal Reserve series as well as the new VIX3M closes.
- Stale freshness stamps no longer wear the alarm red: an aged timestamp reads as a dead feed in the fault tint, distinct from market severity.
- On a held book with no daily movement, the underlyings book stayed reachable behind a hidden control; the movers row now keeps its opener with an honest "no daily movement" reading.

### Security

- **A release can no longer be published from mixed or incomplete evidence.** Canary now binds publication and recovery to one exact commit, the complete required GitHub Actions job set, the canonical origin and annotated tags, the signed twelve-asset inventory, identical stable and versioned MCP bundle bytes, and matching MCP Registry metadata and digest. Recovery runs the current release controls against immutable tag-owned source, so a stale workflow, partial rerun, mismatched asset, or red historical CI run fails closed before anything is published.
- **The app no longer keeps a readable login secret in browser storage.** Pairing over the plain-http LAN host used to hand the browser a long-lived secret that any script on the page could read, because that origin has no WebCrypto and so cannot hold a device key. It was never the credential that did the work — the browser already holds an HttpOnly device cookie it cannot read, and that is what authenticates the phone on every request. The secret is now gone from the client, from the request, and from stored device grants; a device that pairs without WebCrypto registers no readable credential at all. The cost is durability, deliberately: if that cookie is lost, the device re-pairs from a QR code instead of falling back to a secret worth stealing.
## v2.5.4 — 2026-07-30 15:39 CEST

### What's new

- **The app's governance panel shows live evidence again.** Its delivery section had kept reading a ledger that production stopped writing at the source-neutral alert cutover, so fresh installs showed a permanently empty panel and older installs showed frozen counters with live-looking labels. The panel now projects governance rows from the same delivery ledger every other alert uses, alongside the shared delivery health and the safe-notification test result. The per-attempt list and the frozen counter walls are gone.

### Removed

- The retired derived-history storage layer is deleted. daemon.db became the sole live authority within a day of that layer shipping, and both changes reached users in the same release — no released daemon ever created or read the secondary file. The runtime, its rotation crash-recovery, and their isolated compatibility tests (~8.4k lines) removed nothing anyone had; the retired rotation settings keys keep their read-only compatibility shape, and upgrading from any released version is unaffected.
- The app's retired governance delivery ledger is deleted (~1.9k lines). Old state files migrate on first load: legacy governance rows leave the shared unread-attention sequence space with read state preserved, and the legacy keys disappear from `state.json` on the next write.

## v2.5.3 — 2026-07-30 12:42 CEST

### What's new

- **Policy gates now respect the official options calendar.** The option-exercise trading-hours blocker and the live-IV requirement used a clock-only check that treated market holidays as open, missed early closes, and ended the session at 16:00 where listed options trade to 16:15. Both now consult the embedded official calendar, so a holiday morning is correctly blocked and the 16:00–16:15 window is correctly open.
- **The terminal UI asks before exactly the commands that write.** Seven confirm-classified paths ran without a prompt — `trading paper-smoke`, the five `policy` write subcommands, and `recon dismiss` — while ten read-only `proposals` and `opportunities` subcommands prompted needlessly. Confirmation now follows the per-subcommand guard classification.

### Deprecated

- `pkg/ibkr` marks its dead public surface for removal at the next major version: `ConnectorConfig.ServiceName` (no reader since the connection-pool removal), `RateLimitedRequest` (scheduler-internal), and the three system-notice setters whose callback types are unexported and therefore unusable outside the package. Nothing is removed in v2.

### Fixed

- The CLI reference omitted `restart --remote` and `--remote-url` and still advertised `proposals --protect-hedges`, a flag the parser rejects; the command catalog now carries both restart flags, drops the phantom, and a parity test pins every catalog flag to a real flag registration so this drift class fails `make check`.
- The Claude Desktop install page shipped malformed inline CSS — two unclosed rules that browsers silently dropped, leaving its callout unstyled. The stylesheet is closed and a new structural check gates every hand-authored docs page's `<style>` blocks.
- The experimental trading example told users to add live acknowledgement fields that the strict config loader has rejected since their removal, and the generated configuration reference described the paper smoke as governing live enablement. Both now state the real gate: `[trading].mode` plus the gateway pins, with the paper smoke as informational, release-pipeline-only evidence.
- The README claimed market data is never stored, cached, or leaves the machine; the daemon keeps local caches and journals, and optional features (remote relay, Web Push, MCP hosts) transmit data by design. The claim is now scoped and `PRIVACY.md` is named as the authoritative list.

## v2.5.2 — 2026-07-30 10:47 CEST

### What's new

- **A broker-link data loss now recovers completely.** When TWS loses its own connection to IBKR and restores it with subscriptions dropped, every live market-data subscription is re-issued automatically and the account streams rebuild; order transmission is refused while the link is down instead of sending into a dead connection.
- **The paired app's alert badge survives network hiccups.** A failed or hung alert refresh no longer clears the unread badge or announces "no unread alerts"; the last validated state stays visible until real evidence replaces it.
- **Unknown state is reported as unknown, not as zero.** A transiently zero-valued holding, an unprimed empty position stream, and an unreadable order journal each used to read as clean absence; all three now stay visible as unresolved until positive evidence settles them.

### Added

- A margin-cushion alert that does not wait for market confirmation. The stress read already classified a low cushion as urgent, but the alert channel only fired on the market-confirmed top-level verdict, so an account-only emergency in a calm market stayed a silent panel row. A cushion below the stress policy's existing watch, act, or urgent thresholds now opens its own alert episode, recovers only when a healthy cushion is actually observed, and holds open instead of resolving when the cushion cannot be read.

### Changed

- A release interrupted after its tag was pushed can be resumed with `make release-resume RELEASE_VERSION=vX.Y.Z`. Completed publication legs verify themselves and skip, every leg runs pinned to the exact tagged commit, and a partially uploaded GitHub release stops for a human decision instead of being overwritten.
- The release smoke gate exercises the regime dashboard and an option-chain read again, this time against a settled session rather than the deliberately contended sequence that had made those steps flaky enough to remove.

### Fixed

- TWS distinguishes two recovery notices after a broker-link outage: code 1102 keeps server-side subscriptions, code 1101 drops them. The connector treated both as plain recovery, so after a data-loss restore every streaming subscription stayed silently dead while farm status read ok. Each live shared subscription is now replayed exactly once on 1101, the account-updates and daily P&L streams force-rebuild, and code 1100 refuses order transmission until a restore notice arrives.
- A failed or timed-out `/api/alerts` refresh in the paired app marked the whole validated alert feed invalid: the unread badge disappeared, the tab announced "no unread alerts", and a hung request wedged every later refresh. Refreshes are now bounded by a deadline, a transport failure keeps the retained validated state and surfaces itself as a status note, and a genuinely invalidated feed also quarantines the delivery-health and selected-alert panels instead of leaving them looking current.
- A held stock whose account row transiently reported zero marks was sealed as "no market data expected" before any quote probe could disprove it, and stayed excluded from quote enrichment afterwards. The probe now runs for zero-value rows, and only the broker's own non-reporting verdict may seal a row as expecting no data.
- An empty position stream is only trusted as a flat book once the portfolio stream's account-scoped completion receipt has arrived. Previously a missing gross-position-value field, which flattens to numeric zero on the wire contract, could make an unprimed empty stream pass for a completed flat book in proposals, opportunities, and the rulebook.
- A daemon whose order journal became unreadable counted zero open orders and could idle-exit while broker-side protective orders were still working. An unreadable journal now defers idle shutdown and reports itself as a degraded status row.

### Security

- Broker-authored free text no longer crosses the MCP boundary on any order surface. The order preview withholds WhatIf prose, advanced-reject JSON, and the broker's margin warning text; the open-orders, order-history, and order-status tools withhold broker message and why-held text — those wire fields carry broker-error prose (including concatenated reject JSON) and daemon display notes without provenance, so the boundary fails closed and withholds all of it. Agent surfaces receive typed statuses, error codes, numeric margin fields, and fixed Canary guidance; the verbatim text stays on the CLI surfaces and in the local order journal.
- Release packaging refuses ambient `GOFLAGS` carrying build tags and capability-checks the binary inside every packaged archive, so the canonical read-only artifact can never silently ship a trading-capable build.

## v2.5.1 — 2026-07-29 19:29 CEST

### What's new

- **Daemon restarts warm up in seconds instead of minutes, and a connectivity blip no longer wedges tickers.** The option-contract cache persists across restarts again, so the dealer-gamma read starts from thousands of already-resolved contracts instead of re-asking the gateway for every strike. A brief TWS connectivity outage no longer leaves liquid tickers marked inactive for hours after the feed recovers.

### Fixed

- The gateway reports option expiries with a settlement-time suffix (`20260729 15:00:00 US/Central`); the connector stored that raw string, so every cached option row contradicted its own cache key and the contract store refused to persist each snapshot — a warning per minute during the gamma fan-out, and a cold two-minute option-chain prewarm with dropped strikes and thin open-interest coverage on every restart. Expiries are now reduced to their date token the way the official IB decoders do, and the option snapshot persists again.
- TWS flushes queued "no security definition" answers before the farm-break notices that explain them, and most farm breaks heal within seconds of appearing — so during a short connectivity outage the farm map read all-OK and liquid tickers were marked inactive for the 12-hour TTL. Connectivity notices 1100/1101/1102 now feed the farm tracker directly, and a 60-second settle window after recovery absorbs flushed outage-era answers before delisting detection resumes.
- A burst of stress-driven alerts no longer triggers an unbounded cascade of alert refetches in the paired app; refreshes coalesce through a minimum-interval scheduler.

## v2.5.0 — 2026-07-29 08:01 CEST

### What's new

- **The product is now Canary.** The executable, the Go module, the repository, the published site, the MCP tool prefix, the resource scheme, and the product's environment variables all leave the ibkr name behind in one release. The break is clean on purpose: nothing aliases the old name, and the Changed section lists exactly what to update.
- **The documentation has a home.** [osauer.dev/canary/docs/](https://osauer.dev/canary/docs/) is a five-section handbook — Start, Operate, Understand, Reference, and Under the hood — reached from the site navigation, with every page on a sectioned URL. Three pages that existed but had never been published are now on the site.
- **The portfolio canary is now the portfolio stress read**, so the sensor no longer shares the product's name. Open alerts, episodes, and history survive the rename; one policy-file key needs renaming by hand.

### Added

- **A documentation handbook.** Before this the site published fifteen documentation pages with no index and no navigation entry; nine of them had no inbound link from the landing page at all and were reachable only through the sitemap. The handbook runs in five sections, ordered by how far a reader has travelled: **Start** (install, connect an MCP host, first session, updating, troubleshooting), **Operate** (the daily desk routine, working with agents, the paired app, alerts, order previews, protection, reconciliation), **Understand** (concepts, sensors, trading policy, the rulebook, writing a risk policy, market data and entitlements, glossary), **Reference** (CLI, MCP tools, MCP resources, configuration, releases), and **Under the hood** (architecture, storage, the TWS wire protocol, published design notes, packaging). The first four are written for someone trading their own account; the fifth is for someone reading the code. Three pages that existed but had never been published are now on the site: the paired app, order previews and the trading build, and the opportunity research harness. Fourteen pages that do not exist yet are listed with their scope and a "not written yet" marker, without a link and without a URL, so the shape of the whole is visible while only finished pages are reachable or indexed.

### Changed

- **The product and every public identifier make one clean break to Canary.** The executable is `canary`; the Go module is `github.com/osauer/canary/v2` with its entry point at `cmd/canary`; the repository is `github.com/osauer/canary`; and the published site is `https://osauer.dev/canary/`. MCP tools use the `canary_*` prefix, resources use `canary://`, and product-owned environment variables use `CANARY_*`. Release archives, the MCPB, the Claude Code plugin and marketplace, skills, examples, badges, source links, and install commands use the same identity. The retired executable is not a command alias, and the old `/ibkr/` Pages route intentionally returns 404 rather than redirecting.
- **Upgrading is deliberately manual at the public boundary.** Replace `ibkr` commands, `github.com/osauer/ibkr/v2` imports, `ibkr_*` MCP tool calls, `ibkr://` resources, product-owned `IBKR_*` environment variables, old repository/site links, and old plugin or asset names in every host and script; then reinstall or reconfigure the shell binary, MCPB, Claude Code plugin, and other MCP hosts as applicable. New registry releases publish only as `io.github.osauer/canary`. The old `io.github.osauer/ibkr` registry entry is marked deprecated with a pointer to the new name; its published versions remain as immutable history, and no further release appears under the old name.
- **The portfolio canary is now the portfolio stress read.** The sensor had shared the product's name, making phrases such as "the canary says watch" ambiguous. Its public surfaces are now `canary stress`, `canary stress history`, `canary backtest stress`, and `canary_stress`. In `~/.config/ibkr/policies/risk-policy.toml`, rename `[inventory.canary]` to `[inventory.stress]` and increment `policy_version`; an old key or an edited file at the same version fails closed.
- **Persisted sensor state migrates without reallocating open alerts.** The history database renames its transitions table and source at schema 4. The authority database renames the table and relabels `canary_decision` events at schema 2 after taking a verified backup. Stored platform settings, the alert registry, and the app delivery ledger fold the old shape forward on read. Current-result labels move from `canary-` to `stress-`, `canary_portfolio_stress` becomes `portfolio_stress`, and the alert registry preserves the existing episode and occurrence across the presentation rename.
- **Only safety-pinned or broker-nominative old identifiers remain.** All XDG config, state, data, cache, and runtime paths stay under the `ibkr` namespace; the daemon authority remains `ibkr.sock` plus `ibkr.lock`; the macOS supervisor remains `com.osauer.ibkr-app`; paired-app identity remains `ibkr_app_device` and `ibkr_remote_route`; and persisted typed document/config kinds remain `ibkr.*`. The decision journal file keeps its `canary-decisions` name, while the alert `source` stays `canary` and its hashed episode identity stays `portfolio_canary`, so rotation and existing alert identity are not stranded. The old executable name is recognized only to quiesce a process left running across the upgrade, never to launch or advertise it. Broker-wire diagnostic variables such as `IBKR_WIRE_*` and `IBKR_PACKET_LOG_TEMPLATE`, and gateway-test pins such as `IBKR_TEST_PORT`, remain broker-nominative; they are not product aliases.
- **`spec_doc` in a regime response is now a fetchable URL.** The field exists so an agent consults the published methodology instead of inventing threshold band edges, and it previously carried a path inside this repository, which a remote MCP client cannot open. It now carries `https://osauer.dev/canary/docs/internals/regime-dashboard.html`. Consumers that pinned the old string need to update; the field name, type, and purpose are unchanged.
- **Every documentation page moved to a sectioned URL.** `architecture.html` is now `docs/internals/architecture.html`, `policies.html` is `docs/understand/policy.html`, `database.html` is `docs/internals/storage.html`, and the pages under `guides/`, `reference/`, and `specs/` moved into the section that matches their audience. The fifteen retired filenames serve a `noindex` redirect to the canonical URL, so a pre-handbook link keeps working once its `/ibkr/` prefix says `/canary/`. The sitemap, `llms.txt`, `llms-full.txt`, and the MCP discovery metadata all point at the new locations.
- **`docs/` in the repository is the published website and nothing else.** It previously held both the site and the project's own engineering documentation, so design records, agent task contracts, contributor guides, and the diagram build script were all being served publicly. Design records and developer guides now live in `internal-docs/`, the task contracts and session-hygiene notes an agent is instructed to load live in `.agents/docs/`, and the diagram renderer lives in `scripts/`. Each published page's Markdown now sits beside the HTML it produces, so a source path is the URL it publishes to and a link that is correct in the source is correct on the site.

### Removed

- **The checked-in regime and canary backtest corpora are gone.** Twelve JSONL files totalling about 30 MB sat in the unit-test fixture directory while no test, script, or make target read any of them. They recorded verdicts produced by regime code that has been corrected repeatedly since capture, so replaying them measured old defects rather than the current engine. The backtest runbook now captures a fresh tuning and holdout split instead, and built corpora land in a git-ignored directory so a capture cannot quietly become a fixture again. The small samples that tests do read are unchanged.

### Fixed

- **The paired app's Alerts tab could not display anything.** The app pinned the alert ledger version one release behind the daemon, so every live payload failed validation and the inbox was closed against real data.
- The published brief screenshot had been rendering an empty stress row, the command catalog offered a `backtest` subcommand the CLI rejected, and the shipped example prompt called a tool that no longer exists.
- The documented stress-check statuses were wrong on the landing page: it listed watch, warn, and critical, which the sensor does not return. Storage documentation claimed one production migration when there are three, and the app page described push notifications as canary-specific when the delivery gate has been severity-based across nine producers since v2.3.0.

### Security

- Migrations may now carry an explicit, audited approval to run a destructive statement, which the sensor rename needed in order to rebuild append-only triggers around a table rename. The guard itself is unchanged and still refuses every destructive statement by default; an approval must name each statement and state a reason, and is rejected if it names a statement the migration does not run or one that is not destructive. Every shipped migration's checksum is now pinned by a test, so editing a released migration in place fails loudly instead of leaving existing databases unopenable.
- The remote relay's image toolchain moved off a `sharp` release with a known vulnerability.

## v2.3.1 — 2026-07-24 09:00 CEST

### What's new

- **Releases now fail fast on the paper account, exact-session currency conversion, and broker WhatIf path.** A read-only SPY preview runs before the full test suite and proves that its USD notional was converted into the different account base currency using a current typed IBKR FX quote. It never submits an order; the existing one-share paper place, acknowledgement, cancellation, and cancellation-confirmation round-trip remains the final binding release gate.
- **Release automation is shorter and clearer without weakening authority.** The repository harness prefers typed MCP reads and falls back to the CLI only for uncovered read surfaces, while explicit Codex rules make both the read-only preflight and the sole `make release RELEASE_VERSION=vX.Y.Z` path discoverable. Direct tagging, pushing, GitHub release creation, and registry publication remain owned by the release target.

### Fixed

- The early release preflight can no longer claim FX coverage from a same-currency identity conversion or a preview missing exact-session FX provenance. Its regression fixture now proves both rejection and the absence of any order submission.
- Paper-smoke output no longer prints the connected account, broker order reference, raw broker response, or raw daemon-log tail. Failures retain an allowlisted lifecycle summary while private broker identifiers stay local.

## v2.3.0 — 2026-07-24 07:37 CEST

### What's new

- **Alerts became one inbox, and eight more sources can now reach your phone.** Until now only Canary, governance, and order-integrity alerts had a send path, each with its own owner, while Regime, Rulebook, risk policy, Protection, reconciliation, and Data Health were recorded as shadow evidence that could never page (`delivery_active=false`, `delivery_preference=unapproved`) — this supersedes the shadow-commissioning wording in the two entries further down. The fixed nine-producer universe now enters one source-neutral candidate snapshot, inbox, unread cursor, and dispatcher. The daemon decides whether a condition exists, how serious it is, and whether it opened, escalated, or recovered; the app records that decision, decides whether the chosen notification level permits a push, and owns every delivery attempt and receipt. One global notification mode covers the app host and all paired devices — **Off** (inbox and unread history only), **Action required** (act and urgent), **Watch + action** — and eligibility is sampled when an occurrence is first recorded, so turning notifications up later never arms a condition that was suppressed when it was created; `observe` severity is always inbox-only. The cutover deliberately does not page a backlog: the first complete snapshot in each account-and-mode scope sets a delivery baseline, and conditions already active at that moment stay visible in the inbox as existing context but are never pushed. The delivery gate is per source, so an unrelated source being unavailable cannot suppress an independently current candidate — but an empty candidate list means "clear" only when the whole expected source set is complete and current, otherwise the snapshot is unknown. Delivery identity is the private tuple of scope, occurrence, and target, reserved before transport, so replayed snapshots, repeated polls, and restarts cannot produce a duplicate push; retryable transport failures wait 1, 5, and 15 minutes and a fourth is terminal, a definite rejection is never retried, and a dead subscription is retired so it cannot keep degrading healthy targets. Payloads carry fixed app copy plus allowlisted severity, kind, destination, display id, and app URL — never producer prose, symbols, account fields, or source errors. A push-service acceptance is reported as exactly that and never as proof that a device displayed or you read the notification. The cutover grants no trading authority: an alert cannot place, modify, or cancel an order, change a freeze or limit, approve a risk policy, or turn a degraded observation into a decision.
- **Sensors are now explained on their own public page.** [docs/sensors.md](https://osauer.dev/ibkr/sensors.html) covers the five families — gamma (SPX/SPXW dealer structure with SPY as context), regime (eight broad-market rows into six independent clusters and a lifecycle), canary (that market state against the held portfolio), rulebook (14 advisory discipline checks), and market events (held-name borrow, threshold-list, and halt context) — and states the boundary the surfaces depend on: the daemon is the measurement authority, and CLI, MCP, app, and web read the same typed result rather than re-fetching sources or rebuilding a verdict. Two generated diagrams carry what prose handles badly: how observed sources become sensors, dependent decisions, and downstream alerts, and how freshness actually behaves — proactive refresh while the old value stays authoritative, hard expiry into fail-closed, and the difference between a producer-authored `not_due` window and a genuine overdue gap. A sensor result is never evidence that delivery is active or that a notification arrived.
- **Broker-adjacent capabilities now fail closed where the daemon lacks complete authority.** This entry supersedes older current-release wording that exempted close/reduce orders from size caps or implied that a platform toggle enabled purge/restore submission. Every equity/ETF and single-leg option order now carries the ordinary notional/quantity cap, and a sell-side apparent exit also needs short/sell-to-open permission under worst-case exposure because the daemon cannot see future manual TWS activity; a genuine blocked exit says to use TWS and reconcile. Purge/restore preview and submission are typed-disabled until exact per-leg portfolio plus account-global working-order authority exists, and option-exercise review mints no token and exposes no Canary submit action until exact option-to-underlying risk policy plus durable one-shot authority are approved. The purge/restore setting controls only its workflow/read surface. Account-base cap evidence is bound to the exact broker session from an explicit currency tag or one consistent allowlisted aggregate-value suffix; `ExchangeRate=1` and ledger rows are ineligible. Cross-currency drafts now resolve a fresh exact-session CASH/IDEALPRO quote, bind the quote- and base-currency notionals plus FX provenance into a v4 preview token, refresh the conversion at redemption, and carry that base amount to the first-byte guard; unavailable FX fails closed instead of assuming parity or using the stale display cache. Runtime trading-control updates are human-only in every mode and commit their state plus normalized-origin audit event atomically; semantic no-ops advance neither revision nor audit stream.
- **Daemon state and decision history now live in one SQLite database.** `$XDG_STATE_HOME/ibkr/daemon.db` is the sole live store for runtime settings, risk and alert state, order safety, retained observations, and local decision history. The existing `ibkr regime history`, `ibkr rules history`, `ibkr canary history`, `ibkr recon equity`, and order-history commands read through the daemon instead of opening side files. Original Flex XML statements remain separate broker evidence and are projected transactionally into the database. Do not delete `daemon.db`: it is authoritative state, not a rebuildable cache.
- **The SQLite cutover and upgrade path fails closed.** Startup validates the database shape, integrity, write watermark, and private file permissions before serving requests or connecting to the broker. Upgrades operate on a verified candidate and publish it atomically only after validation; backups, the external head watermark, and sealed legacy artifacts remain recovery material rather than live read fallbacks. Future, damaged, rolled-back, or ambiguous state stops startup instead of silently switching to older files.
- **The daily brief is now a trading-process artifact on its own tab.** Re-conceived from five data-domain sections (Market, Calendar, Portfolio, Risk & limits, Process) into two process movements the daemon composes and every surface renders verbatim: **Review** — post-trade of the last completed session (session P&L, daily attribution by underlying, process coherence [the rulebook-adherence delta plus a new proposals-offered-vs-acted count from retained proposal outcomes, and overrides used], capital events, the reconcile clock with its one-tap sign-off, and the working-orders end state) — and **Ready** — pre-trade for today (overnight & market, calendar, risk capacity, and desk readiness). It is a regrouping of facts the daemon already had — row severities and the worst-child rollup are unchanged — with the one new derivation carrying only counts and the covered day to the wire (no proposal keys, symbols, order refs, or tokens). The brief moves off the Monitor tab to its own bottom-tab slot, "Brief" (Monitor · Brief · Alerts · Orders · Settings, Monitor still the default landing and universal fallback), with sunrise (Ready) and history-clock (Review) phase glyphs and sentence-case titles. Process/governance push nudges that used to land on Monitor now land on the Brief tab; the one-tap reconcile sign-off keeps its exact endpoint, evidence, and semantics. VaR and any risk-unit measure stay out of scope (an open operator decision).
- **The account header stops shouting the account number.** The account id is demoted from an 18px near-black headline to a quiet 12px muted subtitle (tabular figures), and it is now masked by the same eye toggle that hides money values (U•••••NN, last two characters visible) — previously the id was the one sensitive string the eye left in the clear. Money values become the visual headline by the id's demotion; the folded "Detail" toggle regains a readable label; and when the freshness stamp goes stale it takes the id's former weight in red, because staleness outranks identity. The trading-environment pill is operator-decided: **live renders no pill at all** (the safe default is silent), **paper renders a loud red PAPER** ("portfolio data is fake"), and an unresolved mode renders a muted "mode?" that fails visible instead of silently resembling live.
- **The Monitor tab now separates "needs eyes" from "data is cold."** The follow-up trader-panel review (discretionary trader and prop-desk risk manager, same bar as the Alerts pass) caught the Monitor tab running both dishonesty modes at once: the capital tile rendered "OK" while its own values showed a breached block tier and an engaged drawdown latch (the "OK" was plumbing health dressed as a risk verdict, and the "Risk & limits" section header green-lit the lot as "section complete"), while a normal closed weekend inflated four "Count 0" event rows and an idle dealer-gamma cache into DEGRADED noise. The daily brief now carries a fourth row status, attention (orange), derived strictly from values: a breached or latched capital tier, an active policy override, or held-name earnings whose governing rulebook rule cannot be evaluated all render attention no matter how healthy the plumbing looks, and section headers roll up their worst child with counts ("risk and limits: 2 of 4 row(s) need attention") instead of reporting completeness as health. Expected closed-session coldness went the other way: on an official non-trading date a cold gamma cache and stale-or-idle event sources render OK, with copy that claims only what the code verified ("no fresh update expected while the market is closed (source health stale; last checked 2026-07-17 23:58)"), each event row now judged by its own sources (an unreachable borrow-fee feed can no longer degrade the halt row), and degraded reserved for abnormal-for-session states at any hour. The adversarial re-review then pushed provenance onto the risk rows themselves: the capital row prints when its adjusted peak was observed ("peak set …", the tell that exposes a poisoned observation), the latch row prints the consumed share recorded at engagement ("Engaged at 30.4%") so a later data glitch cannot rewrite why it fired, and a rulebook transition into act lifts the Rules-delta row to attention instead of hiding under data-quality vocabulary. CLI renders share the same daemon-authored statuses and copy.
- **The Alerts page now talks like a trading desk, not a debug console.** A trader-panel review (discretionary trader, prop-desk risk manager, UX writer) found the page inverted: all-clear rows dressed as alerts, one real warning buried in telemetry ("0 red clusters (none), 5/6 ranked"), a counter in storage vocabulary ("3 current / 1 stored"), and weekend-idle governance plumbing that read as an outage. The page is now severity-first: the header counts conditions ("2 watch · 2 data", "All clear"), a plain-English status sentence leads with first-seen and data-as-of stamps, only rows that need attention render as alerts, each with a text severity chip (ACT / WATCH / DATA / INFO) instead of unexplained bullet colors, and passed checks collapse into one "✓ N checks passed" line. Evidence moved behind per-row Details disclosures and dropped its zero-count noise. History and previous-context alerts fold into one collapsed, dated section whose clear button states its consequence, and "Governance evidence" became a one-line "Process checks" status ("paused — data sources are not ready (normal outside market hours)") with the delivery ledger tucked behind the evidence disclosure, nonzero counters only.
- **A push-delivery failure during market hours now interrupts instead of hiding in evidence.** The accepted follow-up batch from that Alerts trader review lands, led by its top item: when web-push delivery health is degraded or unavailable while the US-equity session is open, the Alerts page leads with a plain-English banner ("Alerts may not be reaching your phone — push delivery is degraded while the market is open. Rely on this page until delivery recovers."), instead of burying the only warning in the governance evidence disclosure. Known-closed sessions keep the quiet disclosure-only presentation, an unknown session state fails visible, and operator-chosen "Off" (suppressed delivery) never banners. A JS fixture pins the degraded-delivery + open-session rendering and every quiet case.
- **Broken market inputs no longer masquerade as an early warning.** Regime now reserves `early_warning` for current, usable market evidence. Any missing, invalid, or overdue required source publishes the explicit state **"Market state undefined — data incomplete"**, with decision readiness blocked and low confidence; provisional measurements remain visible as unconfirmed context but cannot define the market posture. Source cadence is exchange-aware rather than wall-clock-only: VIX and VIX3M have separate official dissemination windows, gamma distinguishes not-due from a missed session or no last-good result, and the latest completed-session or weekly observation remains usable for its declared cadence instead of disappearing at midnight. Canary carries the same typed source health and surfaces unrelated data gaps separately rather than rewriting a valid Regime state.
- **Regime, Protection, and Data Health now participate in the durable shadow alert lifecycle.** The desk-approved Regime producer opens one market-stress episode only from current `early_warning`, follows the existing governed severity through `confirmed_stress` and `panic`, rechecks source age/classification, and refuses to treat `data_quality` as a warning or recovery. Protection covers only structurally complete, current orphaned-order and reconciliation-required evidence; ordinary partial or unprotected holdings stay context until a separate protection-obligation policy exists. Data Health records allowlisted root incidents without farm-name fan-out, distinguishes a live startup handshake from a failed connection, and treats source-authored `not_due` and normal computing as healthy cadence. Daemon-owned 30-second heartbeats keep all three observed when no app or CLI is open. Status remains responsive through an ordered semantic-transition, shutdown-drained worker if shadow persistence fails, and contract identity remains intact in unattended Protection reads so an ambiguous symbol fallback cannot fabricate a clear. Existing throttled reconnect and account-stream renewal remain read-side repairs, not broker writes. SQLite's own shadow incident is explicitly best-effort while its typed health row remains authoritative. All three were commissioned as shadow evidence rather than pages or enforcement; that status is superseded within this same release by the alert cutover above, which routes them through the single dispatcher and its per-source delivery gate.
- **The remaining shadow alert sources now stay observed without an open app or CLI.** Daemon-owned 30-second heartbeats reuse the canonical Nudge boundary for Risk Policy, Reconciliation, and Governance, and the canonical unfiltered read models for Rulebook and Order Integrity. Every read is deadline-bounded and broker-scope-bound; stale, incomplete, future-dated, wrong-account, timed-out, or reconnect-crossing evidence is explicitly uncovered and cannot recover an active episode. Rulebook now applies the same completed portfolio-stream receipt health as Order Integrity, so a cached empty book after stream silence cannot manufacture a clear. The loops drain before SQLite closes, suppress duplicate Protection observations caused by their shared position projections, and introduce no broker write, policy change, or submit-eligibility change. Their shadow-only delivery status is likewise superseded by the alert cutover above; the heartbeats are what make those sources observable enough to deliver.
- **Earnings rules can now distinguish a verified terminal issuer from missing data.** An optional private `[rulebook].terminal_evidence_file` imports reviewed, exact-contract terminal/non-reporting evidence into a typed daemon.db authority at startup. The closed schema requires ConID + symbol + stock type, a classification, strictly non-future review/verification timestamps, a bounded revalidation deadline, and at least two independent allowlisted primary-source documents; an optional CIK must be a nonzero ten-digit identity and SEC evidence must match it. Rule snapshots serve only the committed SQLite revision and expose its revision, fingerprint, catalog review watermark, expiry, and redacted primary-source provenance. Identity reuse, provider/override conflict, expired evidence, unsafe input, and rollback all fail closed. A valid exact-contract match renders rules 6–8 as explicit `not_evaluated` with an Exempt row—never as pass, including stock-only terminal holdings—while mixed ordinary names remain assessed. Revocation persists a per-ConID tombstone, reactivation requires record verification strictly after that watermark, and immutable typed authority-change observations commit atomically with every initialize/import/update/revoke revision. Every rule-transition payload now links accepted terminal evidence back to its exact authority revision and record fingerprint using a sorted typed list; the audit link excludes issuer, symbol, CIK, URLs, and prose, and is explicitly empty when no terminal authority was accepted.
- **Borrow-fee outages now have a narrow, fail-closed diagnosis path.** The global IBKR FTP file remains primary and is still the only source eligible to drive the annualized 50% extreme-fee flag; stale FTP evidence cannot emit or clear it, and `not_due` never triggers a substitute read. When a regular-session FTP refresh actually fails, backs off, or is unusable, the daemon can request historical `FEE_RATE` only for exact positive-ConID stocks currently held short in a complete, fresh, same-account portfolio stream. The RPC reports one typed `borrow_fee_coverage` row per exact contract (or an explicit symbol/route gap), including global versus portfolio-only scope, entitlement, nullable value, data type, scale status, policy eligibility, and redacted failure. Because IBKR documents the OHLC meaning but no controlled numeric-scale fixture is commissioned, every TWS row is `scale_status=unverified`, `policy_eligible=false`, and unable to create or clear the flag. Separate atomic SQLite state keeps opaque account-scope/exact-contract fingerprints, validated completed-session last-good records, and dated attempts without raw account ids or broker prose. Runtime entitlement, failure, and backoff state is discarded on restart; only the exact identical-wire 15-second retry boundary survives, preventing an immediate duplicate request without treating old runtime evidence as current. The portfolio cache now preserves same-symbol stock ConIDs and account identities independently and returns rows plus stream receipt under one projection lock, so collisions, foreign rows, stale receipts, incomplete routes, or reconnect scope drift fail closed before any historical result is published.

### Changed

- Order reads now use the same `daemon.db` authority as order safety. `orders.open`, `orders.history`, preview-token redemption, and the reserved-order-ID floor read the committed order tables while preserving the existing Go predicates, critical sections, accept/reject decisions, and error text. There is no file-scan fallback or settings escape hatch; unavailable or inconsistent database authority fails closed before a broker write.
- The public architecture page was rewritten for readers rather than converters. `docs/architecture.md` is restructured into ten numbered sections in plain English with a new observability section, and two claims were corrected against the code: HyperServe serves only the app process (the daemon speaks newline-delimited JSON over its Unix socket and MCP is stdio-only, with no HTTP transport), and the embedded exchange calendars cover 2026 through 2028 and report an explicit unknown state outside that range rather than falling back to weekday logic. The published twin at osauer.dev/ibkr/architecture.html is now a designed page with numbered chip navigation, process and ownership cards, and scroll-contained tables, and both diagrams are regenerated from the deterministic generator around the single-database storage and recovery model.
- Canary copy is authored in plain English at the source: "A provisional market warning is visible" → "An early market warning is flashing (credit red, not confirmed yet)"; market evidence renders only informative facts ("2 yellow (credit and vol); red but unconfirmed: credit; 5 of 6 clusters reporting") and never zero-count buckets; low-exposure watch guidance reads "your exposure is low; keep watching — no reductions needed"; internal pipeline terms (confirmation-eligible, ranked regime clusters, cached compute, "rebalance this title") were rewritten as observable facts. CLI and MCP surfaces render the same daemon-authored copy.
- A trader-panel re-review then drove a second pass: with the market closed, the status line stamps "market closed — prices are last-session prints" instead of presenting frozen Friday quotes as fresh; data-quality caveats sit in their own quieter "Data caveats" band with a muted DATA chip and never inflate the needs-attention count (which now counts decisions only); the market-stress check explains itself when an early warning is flashing but below the de-risking trigger, so the status line and the passed-checks line can no longer contradict each other; SPY/VIX tape evidence prints its trigger levels next to the observed moves; history timestamps older than two days carry real dates; and the history section is titled "Signal history".
- Dismissing live alerts is now safe by construction: the control is labeled "Hide until signal changes", hides only watch/data rows, never touches act-severity rows or the header counter, and a regression test pins the act-day rendering (act rows sort first, dismiss keeps them visible, counter stays truthful).
- Stored alert records are titled "Canary: watch" with a plain body ("Watch severity — market stress partly confirmed."); the "Open ibkr for portfolio details." call to action now appears only in the web-push payload, never inside the app. Push payloads remain redacted (no symbols, quantities, or account data).
- The alerts severity filter bar (All / Warnings / Info) was removed: with only exceptions rendered, the filter had no job left, and its labels were the page's only (accidental) color legend.
- Canary tape severity is now session-aware, closing the top follow-up from the trader-panel review: on official non-trading dates (weekends and holidays, per the embedded NYSE calendar) a frozen last-session SPY/VIX shock demotes to observe with "confirm at next open" guidance naming the reopening time, instead of holding "Freeze new risk" WATCH wallpaper all weekend, and the same frozen prints can no longer confirm stress, panic, carry unwind, or constructive tape anywhere in the canary. Trading-date pre/post-market moves keep full severity (live extended-hours prints are the row's documented purpose; the journal shows VIX printing all night on weekdays), and dates outside embedded calendar coverage keep legacy behavior, so historical replay is unchanged (all four sourced backtest corpora report identical metrics before and after). Tape evidence now carries the provenance stamp at the source ("market closed (weekend), frozen last-session prints"), which the Alerts page previously could only approximate in presentation. Six years of daily history motivated the demotion: 39 weekend-lit WATCH rows (roughly 434 stale-lit hours per year), 77% fully faded by the next close, and the real shocks re-light from live prints at the next open. Date-only replay observations are now clocked 15:59 ET inside their observation date rather than midnight UTC, which lands on the prior New York evening.
- The regime lifecycle stage machine now applies the same closed-date tape rule, completing the pass the canary change deferred: on official non-trading dates frozen SPY/VIX day-change prints can no longer enter or hold any tape-driven stage (panic, confirmed stress, early warning, opportunity, stabilization), co-sign a heuristic confirmation, or claim the pure-tape panic severity exemption, which is what held early_warning/watch on half-reset Saturday prints across the 2026-07-18/19 weekend journal. Cluster-driven evidence is untouched, so real cluster reds still warn and confirm on any date, and the lifecycle's tape evidence rows keep the frozen print's magnitude while reading forward-warning/observe/unconfirmed. Every regime snapshot and decisions-journal line now discloses the calendar classification (tape_session_state / tape_session), and the trading rulebook's regime-stage latch holds through closed dates so the last trading-date stage governs weekend rule thresholds via the existing carried worse-of path, instead of a weekend stage re-latching fresh in either direction. Weekday pre/post/overnight prints keep full effect, dates outside embedded calendar coverage fail open, and both sourced regime backtest corpora report identical metrics before and after.
- Brief movers now aggregate daily P&L by underlying (stock plus option legs per name, the same basis the Underlyings panel uses) and disclose the truncation residual as "N others" so the row reconciles to the account's daily attribution instead of silently dropping the tail; the Underlyings hero states the shared basis on screen ("Daily P/L by underlying · all held names · last session"). Closed sessions stamp themselves everywhere the number could read as live: the brief account row appends "market closed — daily P&L is from the last completed session" and the account header's "+x% today" becomes "+x% last session".
- Protection tiles stopped rendering unavailable as zero: "Actionable theta/day" shows "--" with the Greeks-coverage reason when option legs lack Greeks (a €0.00 there meant "could not evaluate", not "nothing pending"), and "No-stop exposure" shows the uncovered row count instead of "€0" when those rows cannot be valued (stale or delisted marks). "Premium at risk" keeps its amount but downgrades with "the protective share of this premium is unknown" whenever a hedge-candidate leg cannot be classified. The "Trim Δ-adjusted risk" picker and Preview grey out with the reason on the control while portfolio delta is unavailable, instead of offering a preview that cannot size.
- The rules card cross-links live events to their governing rules: upcoming held-name earnings while the earnings rules report unknown get an amber note naming both ("Earnings ahead (…) while rule 8 (At size before earnings) is unknown — the freeze cannot be confirmed"), and the brief's earnings event row escalates to attention with the same fact. Disclosure only; verdicts, ranking, and gating stay with the daemon.
- Brief copy nits from the same review: the canary row collapses "watch · watch" to one word (app and CLI), capital tokens carry labels ("Tier block · Enforcement shadow"), the sign-off button speaks plainly and scopes its claim ("Sign off this reconcile report — statement clean", exact report id in the tooltip and row value, plus an on-control caveat whenever the rulebook changed since the last stamped brief), weekly artefacts read "not yet completed this week", the exposure-composition legend drops sub-half-percent "0%" chips, and the screen-reader-only theta and FX spans now carry their labels.
- Every remaining passed-check number prints its policy trigger beside the observed value, extending the tape row's disclosure style to the whole checklist: margin cushion carries "(watch below 35%)", daily P&L "(watch at ±5%)", the exposure caps "(watch 150%)" per component, and the single-name concentration caps "(watch 35%)" — all read live from the risk policy, never hand-typed into copy. The reader now sees how far each number sits from the line that would flip the row, on the Alerts page, CLI, and MCP alike.
- The protection-coverage row names the largest unprotected position and its uncovered amount in the row copy itself ("Review largest unprotected stock/ETF exposures before adding risk; largest unprotected MSFT $ 12,000.00."), mirroring the Monitor protection panel's "largest unprotected SYM amount" wording; a largest-unprotected row whose notional cannot be valued still contributes its name.
- The daemon now stamps `portfolio_alert_relevant` on every canary snapshot, and both downstream relevance gates — the app's push/history gate and the Alerts page's preview gate — read the stamped verdict instead of each re-deriving the low-fit/exposure edge cases (the JS copy was one fit-semantics refactor away from silent drift after the recent portfolio-fit changes). The policy's single copy lives in `internal/canary`; an unstamped snapshot from an older daemon fails open to relevant, so version skew can add market-weather noise but never suppress alert delivery, and the compact alert view carries the stamp for scheduled monitors.
- The act-day regression test now pins the negative literally: the alerts header can never render "All clear" while any act or watch condition exists, before or after dismissing rows.
- Previous-context alert history now expires itself instead of waiting for the manual clear button (operator decision: 14 days). On every canary observation the app stamps records that still match the live context (fingerprint for canary-source records, account and mode for all sources); read records expire 14 days after they stop matching. Unread records and still-matching history never expire, an unknown live context expires nothing, and governance occurrences keep their separate 90-day retention.
- Earnings dates now resolve through typed, per-provider evidence instead of a single opaque lookup. Each symbol records its aggregate resolution plus every provider's latest attempt, next retry, last-good value, and typed redacted failure, and applicability is decided from the exact broker contract identity rather than the symbol string — a definitive `COMMON` classification, an unknown one, and an identity mismatch are three different answers, and only the first can carry an ordinary issuer's date. An observed Nasdaq envelope that legitimately carries no date is parsed as such rather than as a provider failure, a persisted resolution is upgraded when better evidence arrives, and a genuinely unsupported instrument is recorded as unsupported rather than retried forever. Coverage gaps are typed and distinguished from negative answers throughout. What the desk sees is the same rule as before, now harder to evade: rules 6, 7, and 8 report `unknown` — never pass — whenever an ordinary issuer's date is unknown or stale, that check runs before any stock-only, option-side, or size normalization, and on those rules `not_evaluated` is a trusted negative only when every input is covered.
- `ibkr rules` and `ibkr rules history` are now discoverable where every other command is listed: the CLI command table and the agent skill's command reference both carry them, with the history read labelled for what it is — persisted evaluator state transitions, not trade causality or broker evidence. The rulebook's own vocabulary was aligned at the same time: `rules.snapshot` emits `rulebook-fp-v3` as a policy-identity fingerprint of the compiled discipline model, so the docs now say "model" where they said "policy" and state plainly that a compiled model is not proof that every threshold carries operator approval.

### Fixed

- Sensors now refresh on a schedule that keeps their authority current instead of letting it lapse and then reacting. A daemon-owned Regime scheduler starts a normal refresh one full timeout ahead of the hard freshness boundary, so the ordinary case replaces the published value before it can expire, and a failed early attempt no longer suppresses recovery for another whole window. Dealer gamma schedules its next run from when the last one *completed* rather than when it started — the old start-based clock could ask the gateway for a fresh fan-out while a successful result was two minutes old — and a persisted result without an in-memory completion stamp is dated conservatively rather than treated as brand new. Dependent sensors recover as soon as their inputs are current again instead of waiting out the next cycle, and S&P 500 breadth publication survives a restart mid-computation rather than losing the in-flight window.
- Daily P&L health is now its own retained observation rather than a per-read guess. A detected regular-session failure is held until a newer valid frame proves recovery, so a failure raised at 16:20 no longer disappears merely because the session closed; the observation carries an explicit timestamp instead of inheriting the read's, after-hours reads are typed `not_due` rather than counted as missing data, and provider errors are normalized so the same underlying fault reads the same way every time. Only an opaque scope fingerprint and the value-free health state are persisted. The account projection behind it also stopped tripping over aggregate rows: correctly scoped aggregate ledger rows are admitted, and aggregate account rows the model does not describe are ignored rather than misread as position or ledger facts.
- Shadow Protection and Order Integrity can no longer clear from a mixed broker/journal moment. Their final decision is now bound to one exact socket session, order-lifecycle generation, structural portfolio generation, and local SQLite order-event head. Protection compares the complete all-client API snapshot in both directions: an API order outside the daemon journal or an open journaled order absent from the broker snapshot becomes explicit `unknown` / reconciliation-required evidence. Lifecycle persistence failure also latches the source unavailable until a complete, same-session, compare-and-append reconciliation succeeds.
- Reconnects can no longer move an already-authorized order instruction onto a replacement socket. Place, broker WhatIf, cancel, exercise, and all-client open-order snapshot requests carry the exact socket epoch at which their authority or request ID was claimed, use zero automatic retries, and write zero bytes if that epoch is no longer current. Rulebook shadow recovery is likewise fail-closed: it requires the exact fourteen governed rule rows and all five typed input-health rows, and accepts `not_evaluated` as a safe negative only for the explicitly defined terminal-issuer, off-session, and no-long-book cases.
- Dealer gamma can recover a strictly validated, quarantined legacy-import observation into a separate context-only last-good copy when SQLite has no current result. The immutable imported observation remains decision-ineligible, recovery is idempotent and provenance-stamped, and any fresh compute replaces the recovered context. A restart now serves the retained rankable result while the new fan-out runs instead of presenting a false cold start.
- Daily-brief Canary observations are timestamped after their account, positions, Regime, Rulebook, and market-event reads. The previous pre-read timestamp made healthy source rows appear to come from the future, so the shadow producer accumulated `source_time_invalid` coverage failures even though the Gateway and inputs were healthy. Genuine partial inputs still fail closed under their real reason.
- The Alerts status line no longer calls live pre-market prints "last-session". Observed live on the Monday pre-open: the header ticker counted down "pre-open · opening in 7:10" over moving indicative quotes while the status line claimed "market closed — prices are last-session prints" — wrong for the prints, right only for the daily-change anchors. The stamp now reads the same official-calendar session bounds as the header ticker and tells the price story per phase: pre-open on a trading date stamps "pre-market — live indicative prints; daily changes anchor to the last close", after the close it stamps "after close", weekends and holidays name themselves, and a session without calendar coverage claims nothing instead of defaulting to "market closed". The delivery-down banner made the deliberate companion call: pre-open on a trading date now counts as attention-on — pre-market alerts are exactly the ones a phone must deliver before the bell — so failing push delivery banners with "ahead of the open" honesty instead of staying quiet until 15:30 CEST, while after-close, weekend, and holiday phases keep the quiet disclosure-only presentation and an unknown session state still fails visible.
- The app browser smoke's attention-read guard guards again. The SPA's service worker claims its clients immediately, and WebKit never surfaces service-worker-controlled page fetches to Playwright's network routes — so the smoke's route-based interception silently let its QA acknowledge POST reach the real app host, exactly the "mark the operator's real unread as read" hazard the guard exists to prevent (benign in the observed runs only because nothing was unread). The guard now diverts the POST inside the page's wrapped fetch, before any network layer can see it, with the route kept as a second net; the governance not-observed fixture also caught up with the redesign and asserts the "waiting" chip instead of the raw enum.
- Weekend and holiday regime tape headers no longer drift: on official non-trading dates the SPY/VIX day-change fields pin to the official daily closes of the last two completed sessions, with new `spy_change_basis` / `vix_change_basis` provenance fields naming the sessions spanned. The gateway's last print and its tick-9 previous-close anchor can each reset independently while the market is closed, and live Sunday evidence caught the result: the header read SPY +0.00% beside VIX +12.19% (then SPY −1.09% half an hour later) while Friday truly closed SPY −0.99% / VIX +12.19% — a pair no market ever printed, rendered into tape evidence and the dashboard header. Bars are matched by exact official session date, so a stale series withholds the change (`fields_missing: spy_day_change` / `vix_day_change`) instead of quietly reporting a wrong-session move, and a failed pin never falls back to the drifted snapshot values. Trading dates, including pre- and post-market, keep the live tick-9 behavior; the closed-date key is the same embedded-calendar authority the canary's session-aware severity and the regime lifecycle's closed-date gating use.
- The canary could tell the operator "your exposure is low; keep watching — no reductions needed" when every exposure-measuring signal was blocked or data-quality (the "low" portfolio fit was a fall-through default, and the greeks-degraded escalation branch was unreachable dead code), converting missing Greeks into reassurance with a prescriptive instruction attached. Portfolio fit is now "unknown" when the measuring signals themselves are blind, the watch summary says "your portfolio exposure could not be measured from this snapshot; verify exposure before relying on this reading", live market pressure keeps its defensive watch frame instead of demoting to a data-quality footnote, and a regression test pins that data-blocked exposure signals can never yield a "low" fit.
- The risk-capital peak ratchet accepted equity observations from the wrong broker session: a paper-pinned daemon sharing the production state directory could silently ratchet the live adjusted peak with the paper account's equity (the proposals engine already scope-checks its snapshots; the capital store did not), overstating drawdown and consumed risk against a phantom peak — the trader-panel review caught exactly this state rendering as "OK". Capital state now binds to one broker identity: observations from a non-live mode, an unresolved scope, or a different account are refused and journaled ("equity_observation_rejected" with both identities), the state file records its owning account, and every accepted peak ratchet is journaled ("adjusted_peak_advanced" with before/after peak, the observed equity, and its timestamp). A new human-only, journaled `ibkr policy correct-peak` verb repairs a poisoned peak — corrections may only lower it, anchored to the retained-statement replay (`--from-statements`) or an explicit value with a mandatory reason — and deliberately never touches the drawdown latch, which records a real engagement and stays `reset-drawdown`'s job.
- `urgent`, the top canary severity, rendered with the informational blue tone in the alerts list; severity tones now map the daemon ladder exactly (observe < watch < act < urgent, order-mismatch `critical` included) and the copy-text sniffing fallback is gone.
- Protection evidence no longer renders a bare "unprotected € —" when the unprotected notional is zero or unavailable.
- Protective-stop mismatch alerts no longer sink into "previous context" the moment the canary fingerprint moves: fingerprint staleness now applies only to canary-source alerts, so order-mismatch alerts stay current until their account or mode context actually changes.
- Opening the Alerts tab before the first canary snapshot no longer floods "Needs attention" with the entire stored history (each stored record counted as a live condition); history now stays history until a staleness verdict is possible, and repeated records of one condition count once.
- A data race in connection teardown (caught intermittently by `make test`): `Disconnect` nulled the transport fields while the reader goroutine could still dereference them. Teardown now closes only the socket to unblock a parked reader and drops the buffered transport state after the goroutine wait succeeds; a reader that outlives the bounded wait keeps valid fields until the next connect attempt replaces them.

## v2.2.1 — 2026-07-19 19:49 CEST

### What's new

- **Ghost orders no longer haunt the orders tab.** Protective GTC stops that were cancelled or filled while the daemon wasn't listening used to stay "open" in the local order journal forever, showing up as stale "needs reconcile" rows. The daemon now asks the broker for its actual open-order list after each reconnect (and every 30 minutes) and closes journal rows the broker no longer reports as `Closed (reconciled)`. Broker statements remain authoritative for the final fill-vs-cancel outcome.
- **A stop that no longer matches its position now defends itself.** Sell part of a protected position outside the platform and the app flags the stop in red, explains that triggering it would open the excess in the opposite direction, sends one push notification, and offers a single guided fix: reduce the stop to the shares still held. Nothing adjusts automatically, and the daemon refuses the fix when position evidence is missing or has moved.
- **Releases no longer wait on a human for the registry step.** The MCP Registry entry is published automatically by a GitHub Actions workflow when the release goes out; the release pipeline now verifies that publish happened instead of prompting for a device code. The interactive login remains only as a fallback when the workflow fails.

### Added

- Broker open-order snapshot reconcile: `reqAllOpenOrders`-based sweep that appends terminal `reconciled-absent` events for journaled orders absent from a complete snapshot. Fail-safe by construction: no complete snapshot means no action, and only rows in the connected account/mode scope, with a broker PermID, and quiet past a grace window are eligible. The sweep never sends a broker write. The snapshot request is its only wire interaction, and the append-only journal is never rewritten.
- Protective-stop mismatch alerts and a guided fix. When a close-only stop no longer matches the position (for example after selling part of it in TWS), the daemon classifies the consequence (full or partial opposite-direction entry on trigger) and the app shows a red critical row with plain-language risk copy plus a single allowed action: reduce the stop to exactly the held quantity through the normal preview-and-confirm flow (flat positions keep Cancel as the offered fix). The daemon enforces the same reduce-only constraint server-side against a fresh positions read at both preview and confirm, failing closed when position evidence is unavailable or changed. A critical push notification fires once per occurrence via the existing alert path, debounced across two polling passes so transient zeroed position reads can never page the trader, and redacted like canary pushes (no symbols or quantities on the wire).

### Changed

- The release pipeline's registry leg is verify-first: after the GitHub release is created, it polls the public MCP Registry for the exact released version (about four minutes, reporting the Actions `registry-publish` run status while it waits) and succeeds without operator interaction once the workflow-published entry appears. Only on timeout does it fall back to the previous interactive device-code login and direct publish. Standalone `make registry-publish` keeps its direct login+publish behavior as the manual heal, and the release preflight reminder now notes a browser is needed only if the automated publish fails.

### Fixed

- A cancel request no longer downgrades an order's journaled transmit state, so a missed cancel confirmation can no longer wedge the row permanently write-ineligible ("open" yet not cancel-eligible); the cancel simply stays retryable until broker truth arrives.
- Position/order matching now accepts the wire's "STOCK" security-type label as equivalent to "STK". Protective orders journaled without a contract id (hand-previewed drafts, especially non-US routings) previously matched no position and were falsely classified as uncovered, which mislabeled healthy stops as critical and blocked their legitimate modifies. Caught by the paper-account rehearsal on the first real modify attempt.
- Broker open-order snapshots cannot mint phantom journal rows: unmatched openOrder/orderStatus callbacks (e.g. manual TWS orders) are observed but not adopted into the daemon's order journal.
- `ibkr status` background-task line for open orders now leads with the current account/mode count (matching the orders tab) and discloses any off-scope remainder as `(+N other scope)` instead of silently reporting a different total.

### Removed

- The Codex delegation lane (agent development process, no product change): the implementation-lane hook, delegation runner, waiver valve, and lane policy are retired, and agent sessions implement inline again. The lane and its reactivation runbook are archived in `docs/archive/codex-delegation-lane.md`.

## v2.2.0 — 2026-07-19 07:22 CEST

### What's new

- **The risk constitution now nudges instead of nagging.** Governance follow-ups that used to rely on the operator remembering them — reconcile coming due, a drawdown tier consuming its budget, policy drift between siblings — surface as advisory nudges in the paired app and the daily brief. Everything stays shadow/advisory: no nudge blocks an order, and the monthly governance pulse is acknowledged with one tap on the paired device. **Action required:** none; nudges activate only under an approved v4 risk policy and stay silent otherwise.
- **The regime dashboard's gamma indicator measures the market again.** A gateway quirk was silently zeroing every call leg's open interest, which forced the dealer-gamma reading permanently negative — a data artifact, not a market signal. Open-interest capture is now right-aware, and per-leg call OI in `ibkr chain` is correct again.
- The HYG/SPY credit row now degrades gracefully to the latest official close when a live tick is missing, instead of erroring out and destabilizing regime stage transitions.

### Added

- Risk-governance nudges (advisory/shadow): the daemon derives typed nudge candidates — reconcile due, drawdown tier consumption, sibling policy drift, monthly governance pulse — strictly from active, fully approved, internally consistent v4 policy authority; any unhealthy or pre-v4 posture suppresses candidates with a disclosed typed reason rather than a clean-empty result. Shadow occurrences are timestamped at the first qualifying preview and survive restarts.
- `nudges.cutover_review`: a fixed-shape, paired-device-only acknowledgement for the governance cutover review. The daemon authenticates the paired session, revalidates the canonical policy report at write time, pins the reviewed coverage and report fingerprint into daemon-owned evidence, and keeps identical retries idempotent while conflicting or stale retries fail closed. It acknowledges review only — it cannot submit broker writes, change freeze or limits, or weaken policy.
- The paired app delivers nudges through alerts and the governance panel, and `POST /api/governance/cutover-review` accepts only an empty body: origin and evidence are fixed server-side, hostile payloads are rejected before the daemon call, and daemon errors return without private text. The daily brief (`ibkr brief`) renders the monthly governance aggregate.

### Security

- `PATCH /api/settings` on the paired-app route now rejects any `trading.*` patch with a 400 before the daemon is called (the CLI remains the only trading-settings surface), and assigns `origin` server-side as `paired_device`, discarding whatever origin the client body claims.

### Fixed

- Per-leg call open interest is no longer zeroed by the gateway's put-side companion tick. The gateway delivers a call-OI and a put-OI tick on the same option-leg subscription — the opposite-right one carrying zero — and last-write-wins left every call leg at OI 0 (observed: all 6,991 journaled SPX call contracts across five weeks, while puts stayed positive). With call legs zeroed, the dealer-GEX profile became put-only, every sweep point went negative, and the regime dashboard's gamma row was pinned to a permanent "wholly short" reading with `no_crossing_in_window` on 100% of computes — a measurement artifact, not a market state. `ibkr chain` per-leg call OI was corrupted the same way. Open-interest capture is now right-aware: a subscription commits only the tick matching its own call/put right, and the zero companion is discarded. Gamma journal rows recorded before this fix (regime gamma decisions and `gamma_sign` diagnostics) are artifact data — calibration windows restart at the fix.
- The regime dashboard's HYG/SPY row no longer drops to `error` when the HYG spot subscribe delivers no tick: the fetcher now falls through to the latest official daily close as banding input at any hour and marks the row `stale` (disclosed via `fields_missing: hyg_spot_tick` and the quality label). An errored row blanked the band, which bypassed red-exit hysteresis and the confirmation latch — a latched red de-confirmed and re-confirmed around every transient gateway blip (8,012 stage transitions in 5 weeks, median dwell 34 seconds, including 2,344 on a closed-market holiday). A stale row keeps its band, so confirmations now hold through fetch failures; a genuinely unavailable close (no spot tick and no usable history) still lands `error`. Off-hours behavior with a live tick is unchanged: official close, status `ok`.
- Market-data subscribe errors in the daemon's snapshot helpers are now logged with the symbol instead of silently discarded, so gateway farm blips and silent subscribe timeouts are distinguishable in the daemon log.

## v2.1.1 — 2026-07-18 20:55 CEST

### What's new

- **Maintenance release for the release pipeline itself** — no functional changes to the CLI, MCP tools, or paired app. The release credential preflight now matches the MCP Registry's short-lived login tokens (about five minutes), so releases no longer gate on a token-validity minimum that could never pass.

### Changed

- The release credential preflight no longer gates on stored MCP Registry JWT validity: registry JWTs live only about five minutes, so the former 30-minute minimum (and its `REGISTRY_TOKEN_MIN_VALID_MINUTES` override) could never pass, and a start-of-pipeline refresh would expire before the registry leg anyway. The preflight now verifies gh auth and the publish tooling, and fails fast only when the registry leg's automatic device-code login is disabled (`MCP_REGISTRY_AUTO_LOGIN=0`); the login itself always happens at the registry-publish leg with the operator at a browser.

## v2.1.0 — 2026-07-18 20:28 CEST

### What's new

- **A personal risk constitution now governs capital discipline** (advisory/shadow — nothing blocks orders). The operator writes every number into `~/.config/ibkr/policies/risk-policy.toml` (no defaults in code): protected equity floor, declared risk capital, a two-tier drawdown ladder measured from a cash-flow-adjusted peak with a latching shadow block, one-shot expiring overrides, and reconciliation tolerances. `ibkr policy show --explain` renders the whole contract in plain language.
- **Broker statements are ingested and reconciled daily.** A `[flex]` config section fetches IBKR Flex statements on a daily schedule (immutable raw retention), a recon engine matches statement flows against the declared ledger with never-false-match semantics, and `ibkr recon` renders the report. At policy v3, broker-confirmed flows become the authoritative capital-flow input and a fully clean, fresh report extends the reconcile clock automatically — recurring sign-off chores are retired; exceptions, and only exceptions, require the human. `ibkr recon backtest` replays the full statement window (complete flow review plus capital-ladder equity replay) for validation before trust.
- **Agent sessions now implement through a hook-enforced Codex-only lane** (`scripts/codex-implement.sh`): planning, review, and integration stay in the orchestrating session, implementation runs headless in an isolated sibling worktree with fail-closed approvals, and inline code edits by agent sessions are deterministically blocked (human-approved break-glass: `scripts/waive-inline.sh`). **Action required:** none for CLI/MCP/app users; repo contributors using agent sessions get the new flow automatically.

### Added

- Risk constitution phase 1: `ibkr policy` (show/--explain, capital-event, override, reset-drawdown, artefact) over an operator-authored `risk-policy.toml`; capital-event journal with replay; drawdown warn/block ladder where the block latches until a journaled human reset; policy fingerprinting and sibling-policy drift display. All five policy write verbs are human-origin-only at the daemon.
- Post-trade truth (phase 3a): `[flex]` daily statement ingestion with single-purpose token-file rules; `internal/flexstmt` typed parser — unknown line types become loud `uncategorized` exceptions, never actions; recon engine + `ibkr recon [--json]`; the reconcile verb is report-gated (bare attestation retired) with a one-shot override as the statement-outage valve.
- Recon backtest: `ibkr recon backtest` reviews every flow in the retained statement window and replays the daily equity series against the recorded peak and drawdown-ladder crossings; the equity comparison is same-day (statement close vs that day's runtime observation) instead of latest-vs-latest.
- Risk-policy v3: clean-report auto-extend of the reconcile clock behind a strict same-day equity-divergence gate (new operator-authored key `recon.max_equity_divergence_pct`); statement-authoritative cumulative flows with declarations demoted to provisional same-day bridge entries; new non-exception `confirmed` category for broker-confirmed undeclared flows; statement value-date peak correction, exactly once per statement line; declared-vs-statement figures displayed side by side during the transition. Pre-genesis statement flows classify as disclosed, report-id-pinned `baseline` rows — never exceptions, never signature-gated.
- Codex delegation runner with a transactional lifecycle (fresh-task/resume/cleanup guards), pinned model/effort/service tier per run, offline-only gates for delegates, and a project execpolicy that prompts on live targets.
- The paired app's monitor tab opens with a daemon-composed daily brief: five sections (market, calendar, portfolio, risk, process) built from existing typed results with per-row disclosed degradation. Viewing stamps the brief once per foreground look with a server-assigned human origin — agent renders never stamp — and a one-tap sign-off submits the reconcile attestation for exactly the report the operator saw. A governance write, not a broker write; the CLI renders the same snapshot.
- `ibkr app devices` lists paired-device grants, and `ibkr app devices prune [--keep-days N]` (default 7) retires stale grants and their push subscriptions while keeping freshly-paired-but-unused devices (activity is the later of created and last-seen). The endpoints answer only local-Mac callers and the relay refuses to forward the device paths, so relayed requests cannot reach them.

### Changed

- `pkg/ibkr` constructors now clone caller-supplied configs — later mutations of the caller's config struct no longer leak into a live client — and stale nil-context doc promises are dropped.
- Rulebook policy fingerprint moved to a JSON projection (`rulebook-fp-v3`); the rules-decisions journal now records the policy fingerprint with every transition, so journaled verdicts name the policy identity that produced them.
- Runtime settings surfaces are single-sourced from the settings registry behind the generated reference — daemon flatten/apply, CLI grammar/help, and generated docs consume one table, parity-gated.
- `ibkr policy show` renders capital state as plain-language sentences (risk brake, money at risk, ledger check) instead of raw field dumps.
- The Canary SPA is split into ES-module feature files behind a drift gate, and the canary engine moved from `internal/cli` into `internal/canary`; no rendered-output change.
- CLI gamma open-interest warnings trust the daemon's session classification instead of reclassifying locally.
- Proposal-outcome deduplication keys are cached; dead outcome fields and unused MCP modes were removed from the proposal surface.
- `make release` now preflights credentials before any gate work: gh CLI auth plus the stored MCP Registry JWT's expiry (30-minute minimum, `REGISTRY_TOKEN_MIN_VALID_MINUTES` overrides), running the interactive device-code refresh up front instead of stranding at the final registry-publish leg.

### Fixed

- Option days-to-expiry calculations were off by one across DST boundaries (both copies of the date math agree again).
- Flex statement lines with a missing amount attribute parse as unavailable and surface as loud `uncategorized` exceptions, instead of fabricating an amount of 0.00; an explicit zero stays present.
- The documented reconcile-clock outage valve — a one-shot override on `capital.max_unreconciled_days` — was recorded, journaled, and displayed but never consumed by evaluation; it now extends the clock, for exactly that one control.
- Paired PWA sessions survive daemon restarts, binary rebuilds, and iOS home-screen isolation; pairing state no longer resets.
- Opportunity refresh backoff is capped at 15 minutes and shared across engines, so a transient failure no longer parks a feed for hours.
- Integration tests against a live gateway no longer race the async handshake (they poll up to 25 s), and closed-market skips key on typed calendar/session authorities, never on error text.
- The paired app's market-session clock renders in the browser's locale instead of hard-coded en-US string surgery.

### Engineering notes

- Remote-relay unit tests and the embedded PWA asset-syntax check are bound into `make check`; delegated Go briefs require `make check` in-worktree.
- v2 policy files cannot drift spuriously under the new binary: the pre-v3 constitution-fingerprint projection and the v2 recon report-id projection are preserved byte-for-byte, regression-tested.
- The browser smoke now covers settings-tab navigation and visibility — previously the only panel without id-contract coverage.

## v2.0.0 — 2026-07-11 22:41 CEST

### What's new

- **v2.0.0 is a Go-library major, not a product rewrite.** The `ibkr` CLI, daemon, MCP tools, and paired app behave the same as v1.15 plus the improvements below; the major bump exists because the published `pkg/ibkr` Go API modernized in one breaking pass (context-first methods, no `Get` prefixes — details under Changed) and Go-module semver therefore requires the module path to move to `github.com/osauer/ibkr/v2`. **Action required** only for Go developers importing the library: update imports to `github.com/osauer/ibkr/v2/pkg/ibkr` and installs to `go install github.com/osauer/ibkr/v2/cmd/ibkr@latest`. Binary, MCPB, and plugin users are unaffected.
- Trading rulebook v2, from the 2026-07-08 dual senior review against a live confirmed-stress tape. The checklist grows from 12 to 14 rules: **rule 13 `exit_discipline`** fences long-option losses at −40% of premium paid (watch) / −60% (act), with classified hedge legs exempt — the hedge is allowed to decay — and an advisory preview warning when a draft would average down into a flagged line (averaging down resets the basis; the fence does not follow it down). **Rule 14 `fx_exposure`** makes non-base-currency NLV explicit (watch-only above 60% — a structural breach must inform, not become a permanently lit act). Rules 3/4/12 thresholds are now **regime-conditional**: the daemon latches the regime lifecycle stage (persisted across restarts, so a bounce mid-stress cannot reset thresholds to calm), buckets it calm / early_warning / confirmed (cash floor −25/0/+10% of NLV; ex-hedge extrinsic budget 10-15/7.5-12/5-10%; hedge band 25-35/30-50/40-70%), and a carried or never-seen stage evaluates BOTH the carried and calm sets and reports the worse verdict — stale regime data can hold or tighten a verdict, never relax it, in either band direction. Partial data may now indict but never acquit: rule 1 reports provable lower-bound breaches ("at least X% of NLV", `observed_is_lower_bound`) from signed interval arithmetic when deltas are missing, instead of hiding a certain breach behind `unknown`.

### Added

- Rule 2 hedge-premium tier: option lines classified as rule-12 hedges measure against 15%/25% of NLV instead of the 5%/10% speculative tier, disclosed per offender — the designated hedge no longer tops the premium list every single day (alarm-fatigue fix), while rule 12 gains an act tier at more than twice the band top ("a directional short wearing a hedge's clothing"). The two changes ship atomically: a hedge past twice the band top always keeps an act somewhere.
- Rule 7 now covers short puts spanning an earnings print: watch by default, act when the line's assignment notional reaches 10% of NLV (or a name's spanning short puts together reach 20%) — a gap through the strike is a forced size-up on earnings day.
- Option legs whose greeks tick carried no underlying spot now borrow the same-name stock leg's account mark (disclosed as `stock_leg_mark`, quality-gated, never classifying hedge legs), so rules 4 and 6 evaluate pre-market for stock-backed names instead of reporting unknown until the option surface opens.
- The rules result's `input_health` gains a `regime_stage` row; row notes disclose which regime threshold set applied and why.

### Fixed

- Rule 6 (`catalyst_coverage`) could assert **pass** with every option leg's OTM-ness unassessable: legs with no underlying spot were silently skipped, so pre-market the rule passed a book holding an OTM call that expires five days before its name's earnings — a live violation of the never-false-pass invariant, observed 2026-07-08. Such legs are now named unknowns, and the property test covers per-leg nil underlying with healthy positions.
- Rule 8 (`earnings_size_freeze`) had the same silent-skip shape: names with material greeks gaps were dropped from the sweep entirely, letting the rule pass while rule 1 reported the same name unknown. Gapped names now stay unknown offenders unless earnings are provably beyond the freeze window.
- The rules-decisions journal now creates its state directory before appending (matches the order/regime journals); previously a missing `~/.local/state/ibkr/` made journaling silently no-op.
- Gateway-down reconnect attempts are now paced by an exponential backoff (1s→2s→4s→8s, capped at 15s), and the per-attempt "connection failed" line dropped from Error to Debug. Reconnection is demand-driven — every read handler that finds the connector down triggers one — and a refused dial returns instantly, so a multi-hour outage retried ~2.6×/s and wrote **66,900 identical `connection refused` lines** to `ibkr-daemon.log` over a single 7h gateway outage (observed 2026-07-08). The streak resets on a completed handshake and stays exempt on the first attempt, so a fresh drop still reconnects immediately; the 15s cap stays below the CLI's 25s `ibkr status` handshake wait, so a Gateway→TWS switch still recovers in one invocation.

### Changed

- **Breaking — `pkg/ibkr` Go API, and the module path is now `github.com/osauer/ibkr/v2`.** The published client library dropped its pre-context idioms in one pass; the `ibkr` CLI, daemon, MCP, and app surfaces are unaffected. Accessors lose the `Get` prefix (`CachedPositions`, `OptionIV`, `OptionGreeks`, `OptionUnderlyingPrice`, `OptionQuoteBidAsk`, `OptionPrevClose`, `MarketDataTypeForSymbol`, `Connection.MarketDataType`), and `GetMarketData` is now `MarketDataSnapshot` — the bare name would collide with the `MarketData` type. The five `X`/`XCtx` method pairs collapsed to one ctx-first method each: `FetchHistoricalDailyBars(ctx, symbol, lookbackDays, timeout)`, `FetchHistoricalDailyBarsWhatToShow(ctx, symbol, lookbackDays, whatToShow, timeout)`, `FetchHistoricalDailyBarsWithContract(ctx, contract, lookbackDays, timeout)` — timeout ≤ 0 keeps the 45 s default, and a ctx deadline always caps the effective budget — plus `Connection.RequestHistoricalData(ctx, …)` and `Connection.CancelHistoricalData(ctx, reqID)`. Nil contexts are no longer tolerated (the 21 per-method `ctx == nil` guards are gone; pass `context.Background()` explicitly). The unused `Order` struct left the public surface (internal `trackedOrder` now); `IBKROrder` stays the wire type and the `OrderSide`/`OrderType`/`TimeInForce`/`OrderStatus` enums are unchanged.
- Rulebook policy `rulebook-v1` → `rulebook-v2` (version 2): every new threshold is part of the policy fingerprint, and the flat rule-3/4/12 threshold fields moved into the three regime sets (the calm set carries the v1 numbers unchanged).
- Design doc corrected where it had drifted from the implementation: the rules-decisions journal lives under `~/.local/state/ibkr/`, rules 9/10 read a dedicated best-effort SPY snapshot quote (not the regime snapshot), and the operator TOML policy override is documented as planned, not shipped.

### Engineering notes

- Repo-wide taste-review pass (2026-07-11), no behavior or rendered-output changes: the ±2% dealer-gamma band and its gap→regime classifier now live once in `internal/rpc/regime_policy.go` (`GammaRegimeFromGap`, `GammaBucketRegime`, `HeuristicThresholds`) instead of six hand-coded copies across daemon and CLI — the same single-copy treatment the 2026-06-12 incident forced on regime headlines; fixed-fractional sizing moved from the CLI adapter into `internal/risk` (`risk.ComputeSize`), so MCP no longer imports a sibling adapter for policy math; `computeGammaZeroFor` decomposed from 604 to 399 lines (contract prewarm and leg fan-out extracted with their abort machinery); dead SPA CSS and an inert `IBKR_HANDSHAKE_PERMISSIVE` test knob deleted.

## v1.15.1 — 2026-07-08 08:42 CEST

### What's new

- Inactive-symbol suppression can no longer permanently poison the daemon. During IBKR's nightly server reset the gateway can answer "No security definition" for every request while nominally connected; on 2026-07-08 that marked healthy held names (AMD, BB, IBM) and the regime engine's VIX feed as delisted, persisted the marks to a state file shared by every daemon instance, hid the held rows from `ibkr positions`, failed quotes with `symbol_inactive`, and blocked the v1.15.0 release smoke — recoverable only by hand-editing `~/.local/state/ibkr/inactive-symbols.json`. Suppression is now a bounded in-memory cache instead of a permanent on-disk verdict: no candidate counting while any market-data / historical / sec-def / connectivity farm is impaired, marks expire after 12 hours (re-marking needs fresh confirmation), an inactive mark never hides a held stock row, and `ibkr restart` clears everything. A genuinely delisted ticker still gets suppressed within two poll cycles of daemon start and now costs only two probe errors per half-day instead of permanent state.

### Changed

- Security bumps for the 2026-07-08 advisory batch: `golang.org/x/crypto` 0.41.0→0.52.0 and `github.com/golang-jwt/jwt/v5` 5.2.1→5.2.2 (both indirect; `govulncheck` reported zero reachable vulnerabilities in shipped binaries, so v1.15.0 was not exposed), and the Cloudflare relay's dev tooling moved to `wrangler` 4.108.0, clearing six `undici` advisories in the lockfile (dev-only; the deployed worker runtime does not consume that `undici`).

### Fixed

- Removed the persistent inactive-symbol store (`inactive-symbols.json`) entirely. It was added 2026-06-19 to save re-confirming dead tickers across restarts — worth roughly two wire messages per daemon rebuild — and in exchange created the poisoning class above: cross-process shared state with no TTL, no self-heal, no ops surface, and a persistence filter keyed on exactly the error message a degraded gateway mass-produces. In-memory marks (which fixed the original delisted-zombie churn loop and are unchanged) carry the suppression; the state file is no longer read or written and can be deleted.
- Release-smoke, wire-smoke, and release-verify daemons now run with an isolated `XDG_STATE_HOME`/`XDG_CACHE_HOME` (as the paper smoke already did), so operator daemon state can neither fail a release nor be written to by smoke runs.
## v1.15.0 — 2026-07-07 19:31 CEST

### What's new

- New advisory trading rulebook: `ibkr rules` (and the `ibkr_rules` MCP tool) evaluates a 12-rule daily discipline checklist against the live book — per-name exposure cap, single option-line premium cap, negative-cash sell-only mode, portfolio extrinsic (theta-rent) budget, expiry runway, earnings catalyst coverage, overwrites spanning earnings, pre-earnings size freeze, red-on-green-tape weakness, winner-trim into strength, a green-day execution nudge, and hedge-band integrity — ranked hardest-first. Earnings dates come from a free per-symbol fetch with manual overrides (`ibkr settings set features.rulebook.earnings_overrides`), cached last-known-good across restarts. Statuses are pass/info/watch/act/unknown/not_evaluated, and missing inputs always degrade to `unknown` — a cold daemon or unknown earnings date can never render a false pass. The Canary app shows a compact Rules card beside the portfolio hero with a full-checklist drill-in, and order previews carry advisory `rule_*` warnings when a draft would worsen a breached rule; nothing in the rulebook affects submit eligibility or any broker-write gate, and `features.rulebook.enabled=false` turns the whole surface off.

- Corrected a long-standing mislabel in account P&L: the `daily_pnl_unrealized` / `daily_pnl_realized` fields are renamed to `pnl_unrealized_total` / `pnl_realized_total`. They carry the account's inception-to-now TOTAL unrealized/realized P&L from IBKR's reqPnL stream — not a breakdown of the daily figure, so they never summed to `daily_pnl`. The `ibkr account` CLI now shows them under a "Total P&L (reqPnL stream)" block instead of the misleading "Daily P&L breakdown / of which unrealized/realized".
- `ibkr status` now reports the quote / scanner / history / chain subsystems as `ready` when the market-data farms are actually connected. They were stuck showing `degraded` ("no market-data farm connection notice observed") for the whole session even while quotes, chains, and gamma worked — a false alarm, now fixed.
- Canary app money metrics no longer flap between currencies and formats across refreshes ("No-stop exposure" flipping €12K↔"3 rows", winner/loser daily P/L flipping $↔€, "Risk over target" flipping $24K↔"--"). The protection panel's theta/day and risk-over-target now render in the account base currency next to no-stop exposure, with an explicit "Mixed"/"Review" disclosure when a one-currency total is genuinely unavailable — never a silent USD label on a sum that isn't USD.
- Canary app mobile usability pass. Open orders now read like orders instead of journal rows: the status line shows "Pre-submitted · At broker" instead of raw `pre_submitted / broker_acknowledged / ibkr-…` internals (full detail moves to the tooltip), the quantity/trail/stop/offset edit boxes carry visible labels, and the order type / TIF line no longer clips. Tapping an alert on the Alerts tab expands its full text in place — it previously activated a detail panel on the hidden Monitor tab, so the tap looked dead and truncated alert text was unreachable.

### Added

- Trading rulebook engine (`docs/design/trading-rulebook.md`): daemon RPC `rules.snapshot` returning `RulesResult` (12 `RuleRow`s with observed/threshold/evidence/offenders, hardest-first `ranked`, `breach_counts`, result-level `input_health`, per-name `earnings[]` provenance, policy fingerprint); pure evaluator in `internal/risk` with a never-false-pass property test; Nasdaq earnings fetcher with last-known-good cache (`~/.cache/ibkr/earnings-dates.json`, async refresh off the snapshot path, per-symbol failure backoff); runtime settings `features.rulebook.enabled` and `features.rulebook.earnings_overrides`; advisory `rule_*` DataWarnings on order previews (reduce/close intents never warn); rules-decisions transition journal; `snapshot.rules` sibling section + `rules` SSE event in the app layer; SPA Rules card with drill-in; `hook-behavior-check` make gate running a 19-case table-driven test of the plugin safety hook, whose read-only allowlist now covers bare `ibkr orders`.

- Trade-proposal snapshots now carry base-currency twins of the money aggregates: per-proposal `theta_per_day_base` / `risk_excess_notional_base` and counts-level `theta_per_day_base`, `risk_reduction_excess_notional_base`, `base_currency`, plus `theta_per_day_currency` labeling the existing raw theta sum (omitted when the contributing proposals span currencies). All additive; nil/omitted means unavailable, never zero.

### Changed

- Renamed account-financials fields `daily_pnl_unrealized`→`pnl_unrealized_total` and `daily_pnl_realized`→`pnl_realized_total` across `ibkr account --json` and the `ibkr_account` MCP tool, and relabeled the corresponding CLI block. These are the reqPnL-stream account totals (inception to now) and stay distinct from the account-updates `unrealized_pnl` / `realized_pnl` — the two total-unrealized measurements come off different gateway feeds and can legitimately differ.

- Decluttered the Canary app's repeated chrome: panel freshness reads "updated now" when fresh (the clock time moved to the tooltip; aged and stale renderings are unchanged), the Market & Portfolio head collapses its two identical regime/canary timestamps into one, the exposure-composition bar shows percentages only in the legend instead of twice, redundant per-row "current signal" chips are gone from the Alerts tab's Current-signal section, the Opportunities hero metric is labeled "Exercises" (the panel is exercise-only, and the count includes not-yet-eligible rows), "Purge all!" lost its exclamation mark, and the brand header is more compact so more of a phone screen shows data.

### Fixed

- Tightened rule 1's hedge exemption in the trading rulebook to match what rule 12 actually sizes. A policy-hedge index name with net-short delta is exempted from the per-name concentration cap only up to the short delta-dollars of its rule-12-classified hedge legs (long puts with delta present); short stock or short calls in a hedge symbol, and any residual short beyond the sized legs, count toward concentration as usual, with the sized portion still disclosed in the row's `exempt` list.
- A portfolio risk-off sweep retried with the same `request_ref` inside the 90-second dedupe window now re-checks the broker-write gate before replaying the cached result, so a trading freeze engaged between the two calls surfaces as a blocker instead of replaying a pre-freeze "ready" preview (the stale preview's token was already unredeemable under freeze — this fixes the misleading status, not an order path). The freeze blocker's action text now spells out its scope: new orders, modifies, and reduce sweeps are all blocked while frozen; only cancels remain allowed.
- Corrected two stale safety-policy claims in `docs/design/trading-paper-smoke.md` that predated the 2026-06-20 agent-origin policy flip: it still described a daemon-side agent-origin live block and an agent restriction on paper-smoke, neither of which exists — origin is audit/policy metadata, and every broker write is gated by pins, mode, preview tokens, WhatIf eligibility, and freeze for all origins. The agent-policy doc drift test now guards this file and both stale phrasings.
- Fixed the Canary app's selected-alert "Clear" button rendering white-on-white: it used the dark-panel button variant on a light panel and stretched to the panel's full height; it now renders as a normal light-context button.
- Fixed a false-degraded market-data-farm status. The gateway sends its farm-status burst (`2104`/`2106`/`2158` "connection is OK") immediately after the API handshake, and the connection read loop consumed that burst before the connector wired its system-notice handler — so the notices were logged but dropped, and because the gateway only re-sends farm status on change, the connector's farm view stayed empty for the rest of the session. `ibkr status` then reported quote / scanner / history / chain as `degraded` even though the farms were connected and data flowed normally. System notices arriving before the handler is wired are now buffered and replayed when it is set (mirroring the existing order-message pending buffer), so a farm that has announced "OK" is reported ready and still flips back to `degraded` on a `2103`/`2105` disconnect.
- Stopped the daemon log from ballooning (observed at 1.5 GB). IBKR re-sends `orderStatus` frames for unchanged working orders many times per second, and each was logged at INFO; a single resting PreSubmitted order could write thousands of identical lines per minute. Only genuine status/filled/remaining transitions log at INFO now — verbatim repeats drop to Debug. Order state tracking is unchanged. The daemon log additionally rotates at boot when it exceeds 64 MiB, keeping one previous generation (`ibkr-daemon.log.1`), so the file no longer grows without bound across restarts.
- Fixed the root cause of the Canary app's flapping money metrics: the daemon re-derived the base-currency FX ledger on every positions/account request, and one transient FX snapshot-quote timeout (budget 1.2s per pair direction) zeroed the rate and stripped every `fx_rate` / `*_base` field — including `protection_coverage.unprotected_notional_base` — from that single response, also flipping the positions fingerprint and staling proposal revisions mid-confirm. The daemon now keeps a last-known-good FX-rate cache (rates only, never account balances): a rate fresher than 15 minutes is served without a gateway quote (the app host polls every 5s and used to pay up to 2×1.2s per suspicious currency per poll), a failed live resolution falls back to the cached rate for up to 72 hours (spanning weekends), and serve-mode transitions log once per episode instead of once per poll. The cache also persists across daemon restarts (rates only, `~/.cache/ibkr/fx-rates.json`, best-effort): a restart during IBKR's nightly server-reset window or over a weekend re-serves last-known-good rates immediately instead of starting cold with stripped base fields until the first live resolution.
- Removed the Canary app's remaining hardcoded-USD fallbacks. Every money formatter (`money`, `compactMoney`, `compactWholeMoney`, `riskMoney`, and the protection-coverage base-currency resolver) now renders an amount whose currency is genuinely unknown as a bare number — with a tooltip disclosure on the no-stop-exposure and opportunities-gain hero metrics — instead of silently labeling it USD. The audit also fixed two real mislabels on non-USD-base accounts: the Settings trading-limits line rendered `[trading].max_notional` (defined in the account currency) with a fixed `$`, and the portfolio risk-off sweep labeled each leg's "cuts ~X of risk" (a base-currency delta-adjusted amount) with the leg's contract currency. A static contract test now forbids any `"USD"` literal in the app source.
- Stopped WARN-logging routine "No security definition" (code 200) gateway notices for derivative/probe requests. Option-chain fan-outs (gamma, proposals/theta scans on held names) deliberately subscribe the secDefOptParams strike superset, where some (expiry, strike, right) triples are unlisted — the gamma engine already counts these as `contract_missing_legs` — and FX resolution quotes both directions of a currency pair when only one is listed, with the FX cache absorbing the miss. Each such designed-to-miss probe still echoed a WARN per request: ~12 per 15-minute gamma cycle all session, and 2,102 in a single hour during an FX-degraded episode on 2026-07-07 when every 5-second app-host poll retried live FX resolution. Definition-miss notices for OPT/CASH-aliased requests now log at Debug; stock and alias-less requests keep the WARN trail (that's the signal feeding dead-symbol inactive marking). System-notice request tags now include the security type (`reqID=42 (USD CASH)` instead of `(USD)`), naming the failing contract class directly.
- Removed a per-request WARN + full goroutine stack dump (`reqContractData anomaly`) from the daemon log. The leftover debugging tripwire fired on every by-fields stock contract-details request — the normal resolution path behind order previews (min-tick lookup) and quote historical fallbacks, which by design sends an empty primary exchange with conID=0 — writing a multi-KB stack trace per occurrence (179 in one log file; three routine order previews produced three dumps). The wire-shape trace survives at Debug without the stack for wire-level forensics; contract resolution itself is unchanged.
- Quieted the off-hours gateway-reconnect log flood. While TWS / IB Gateway is closed the daemon retries the connection on its normal cadence, and each attempt logged its full multi-line connect sequence (`Starting connection process`, `Client N: Connecting to …`, `Failed to connect … connection refused`, `Daemon up but gateway not connected`, plus the connector start/stop narration) at INFO/WARN — roughly 50k lines over a 13.5h overnight window, a larger contributor to log growth than the order-status flood above. The daemon now logs the transition into "gateway unreachable" once at WARN, demotes the identical per-cycle repeats (and the low-level connect narration) to Debug, and logs a one-line "Gateway reachable again" when the handshake recovers. Reconnect timing, backoff, and retry counts are untouched — this is a logging-volume change only.
- Hardened the opportunities subsystem's refresh loop to the proposals engine's standard. Three fixes: (1) failure streaks were double-counted — the scheduled loop recorded every outcome twice — so `ibkr status` reported "refresh blocked 4 consecutive times" after two boot-race attempts and flagged the subsystem `degraded` at half the intended threshold; (2) a transient account/positions fetch failure (every daemon boot, any gateway outage) replaced the served snapshot — including the last-good one just re-adopted from `opportunities-current.json` — with an empty blocker shell; transient failures now preserve the same-scope, same-policy snapshot with the blocker disclosed, and the portfolio-stream `positions_pending` guard from proposals now applies to opportunities too, so an unprimed empty position list can no longer generate a wrong empty snapshot; (3) blocked refreshes never logged — the subsystem now emits the same throttled warn trail and recovery line as proposals, and the degraded status row reports the actually-served snapshot's `as_of` and the streak's true start time instead of internal bookkeeping that rendered as `0001-01-01T00:00:00Z`. Operator-owned states (`opportunities_disabled`, policy drift) no longer count toward the refresh-failure streak.

## v1.14.2 — 2026-06-20 11:37 CEST

### What's new

- Tightened the agent-facing trading contract for CLI, MCP, hooks, and docs so live and paper broker writes use one connected-gateway gate instead of stale origin-only policy text.
- Made local order and opportunity read/preview surfaces safer for agentic workflows by separating local-journal evidence, preview-token minting, and submit eligibility.

### Changed

- Updated trading status to report `gateway_unavailable` and keep `can_preview=false` / `can_write=false` while TWS or IB Gateway is disconnected or still handshaking.
- Aligned CLI and MCP order-preview routing fields, replacement previews, and trailing-stop trigger-method support across help text, schemas, generated docs, and skill guidance.
- Updated the Claude/Codex hook policy to allow read-only help/piped reads while gating broker-adjacent writes through current trading readiness.

### Fixed

- Fixed stale live-agent policy drift so agent-origin live broker writes are governed by the same daemon authorization path as other origins.
- Fixed opportunity exercise preview output so blocked previews do not imply a usable submit token.
- Fixed open-order and order-status outputs to disclose account/mode scope and local-journal limitations instead of looking like a complete broker statement.

## v1.14.1 — 2026-06-20 06:44 CEST

### What's new

- Added a bounded local order-history read surface for recent order-review forensics. It groups the daemon's local order journal by current account/mode, supports date and event limits, and keeps the warning explicit: this is not an IBKR Activity Statement, Flex export, commission ledger, or broker-grade audit.
- Cleaned up the public site around the Claude Desktop path: the guided install moved higher on the homepage, duplicate setup pages now point readers to canonical pages, and the noisy setup-card block was reduced to the handful of pages most likely to help.

### Added

- Added `ibkr orders history` and the read-only MCP `ibkr_orders_history` tool, with grouped-order limits, per-order event sampling, current account/mode filtering, and generated schema/docs updates.

### Changed

- Updated the Claude/Codex skill, hooks, and settings allowlists so order-history reads are permitted while broker-write guardrails stay unchanged.
- Moved the homepage install section above the product-tour sections and narrowed "Popular setup paths" to a short set of canonical pages.

### Fixed

- Removed stale guardrail examples that mentioned the nonexistent `ibkr orders status` command.
- Ignored local `reports/` artifacts so private trading-review pages are not accidentally swept into release work.

## v1.14.0 — 2026-06-18 13:37 CEST

### What's new

- Protection proposals now carry fresher row-backed state into the CLI and Canary app: no-stop exposure is surfaced explicitly, proposal refreshes run on the shorter 30-second cadence, and protection actions preserve more of the live broker read model across preview, submit, and status flows.
- The daemon status surface reports history and farm-readiness health alongside quote, scanner, chain, gamma, breadth, proposals, and opportunities, making stale or unavailable market-data paths easier to diagnose before a higher-level read looks wrong.
- The offline opportunity research harness gained additional local dataset-building, PIT scoring, and plan-comparison commands for calibration work. This remains an experimental research surface; treat its output as diagnostics, not a trading recommendation or finished workflow.

### Added

- Added `ibkr backtest build-opportunity`, `build-opportunity-pit`, `score-opportunity`, `research-opportunity`, `capture-opportunity`, and `export-opportunity-bars` subcommands for local opportunity-harness data capture and scoring.
- Added historical-bar `what_to_show` plumbing and CLI/app test fixtures needed by the opportunity research harness.
- Added the app Protection panel's "No-stop exposure" summary for visible trailing-stop proposals without a matching open protective order.

### Changed

- Protection proposals refresh every 30 seconds by default instead of every 2 minutes, while transient failure retries still back off to avoid noisy gateway outages.
- Canary watch rendering and protection-panel action metrics now use clearer, row-derived posture labels.
- Order preview tooling now exposes the TRAIL/TRAIL LIMIT trigger method, with stock/ETF protective trails defaulting to IBKR LAST.

### Fixed

- Fixed a daemon reconnect client-ID leak that could block later gamma and data requests.
- Fixed stale protection-proposal submit/read-model edge cases by carrying order revisions, status, and broker lifecycle state through the daemon/app plumbing.
- Fixed the app Protection headline coloring so zero actionable theta is neutral and positive risk-over-target exposure is highlighted.
- Fixed quote-liquidity cache keys when a quote carries the symbol outside the contract payload.

## v1.13.0 — 2026-06-13 13:00 CEST

### What's new

- A new daemon-owned Opportunities surface finds mechanical option-exercise candidates in existing positions. The MVP bucket is conservative: long American options only, regular-hours quotes, executable option bids, policy-gated minimum gain, and full blocker disclosure. Users can inspect it from `ibkr opportunities status|list|refresh`, the Canary app's Opportunities panel, and the read-only MCP `ibkr_opportunities` tool.
- Exercise execution is deliberately separate from opportunity discovery. MCP remains read-only and never exposes submit-capable tokens; CLI/app exercise flows require a fresh preview for the exact opportunity revision, then re-check trading mode, session/account pins, freeze state, policy, and quote freshness before broker submission.
- Opportunity policy is its own hot-reloaded TOML surface (`~/.config/ibkr/policies/opportunity-policy.toml`) rather than a hidden extension of protection proposals, so exercise-threshold experiments cannot degrade protective-stop health.

### Added

- Added typed RPC, daemon refresh/status handlers, config, status subsystem reporting, source fingerprints, ignore state, CLI rendering, and app HTTP routes for Opportunities.
- Added an `ibkr_opportunities` MCP read tool and regenerated MCP/config references so LLM hosts can discover opportunity snapshots without gaining write authority.
- Added option exercise wire support and trading-build submission plumbing for the CLI/app preview-then-exercise flow.

### Changed

- CLI help now groups protection proposals and opportunities under their own command families, keeping portfolio reads separate from broker-write-capable local workflows.
- The app Opportunities panel hides the normal policy fingerprint in the common healthy state and keeps the detailed policy identity available through status/read surfaces.
- Protection risk-reduction copy is more compact, with the excess value displayed without redundant prose.

### Fixed

- No-bid option exercise candidates are suppressed instead of showing a theoretical gain that cannot be captured through an executable option sale.
- Exercise opportunities can now disclose exposure-increasing effects when that is the mechanical result of exercising a held option; the daemon classifies the position effect instead of pretending every exercise is reduce-only.

## v1.12.0 — 2026-06-12 17:21 CEST

### What's new

- A red regime indicator now has to earn confirmation before it can escalate the headline: it must be meaningfully past its threshold (e.g. HYG at least 0.25% below its 50-day average, not 7 bps), persistent (2 NY trading sessions for the vol, credit-proxy, and breadth rows, with deep day-one breaks fast-tracked), and current under its own data cadence. Reds that fail a gate stay fully visible — row red, listed under `unconfirmed`, CLI marked `provisional (day 1 of 2, …)` — but they only warn (`early_warning`), never confirm, and never vouch for another cluster. This closes the 2026-06-12 pre-open false positive where a 7 bps HYG wobble and a prior-evening gamma cache mutually confirmed "Broad stress regime / act" against a green tape.
- While regime thresholds remain `pending_backtest`, the engine cannot demand its strongest responses on heuristic evidence alone: severity "act" needs a fresh tape co-sign (SPY down 1.5%+, VIX up 10%+, or a same-session term-structure inversion), and a heuristic-only three-red panic reads "act" instead of "urgent". Every cap is disclosed in `lifecycle.governors[]` and on the CLI's new `Governed:` line — severity "watch" beside two red rows is explained policy, not a mystery. Pure-tape panic (SPY −4%/−7%) is never governed.
- Dealer gamma from a prior trading date now serves `status: stale`: the band stays visible for awareness, but yesterday evening's cache (which still contains the day's expired 0DTE exposure) can no longer pose as contemporaneous confirmation. Off-hours, the HYG credit row bands on the latest official close instead of thin pre/post-market prints.
- The headline is now one wording table for every surface: `composite.verdict`, `posture.label`, CLI, MCP, app, and the backtest all render the same served string. Previously four copies drifted — at exactly two red clusters the posture said "Broad stress regime" while the composite said "Stress signal present". Two eligible reds now read "Confirmed stress regime"; "Broad stress regime" again means three or more.
- Every regime decision is journaled to `$XDG_STATE_HOME/ibkr/regime-decisions.jsonl` (semantic-fingerprint deduped, hourly heartbeat): raw values, depths, streaks, eligibility, lifecycle, and governor records — the forward-collection corpus that finally makes the heuristic thresholds calibratable. Disable with `ibkr settings set regime.journal.enabled=false`.

### Changed

- Regime streaks count NY trading sessions: a weekend or holiday poll keys to the most recent trading day and no longer inflates the "day N" counter. Red bands also get exit hysteresis (e.g. VIX/VIX3M leaves red below 0.98 after entering at 1.00), so boundary wobble cannot flap the band and reset the streak; held sessions count toward persistence and are disclosed in the band reason.
- The canary consumes the served confirmation policy instead of recomputing it from raw bands: act/urgent-grade rows, exposure escalation, and the `regime_stress_confirmed` signal key on `eligible_red_clusters`; two visible-but-provisional reds now produce a "Stress pending confirmation" watch row instead of "Confirmed market stress / act".
- `SourceHealth.max_age_seconds` is populated for regime clusters and the app's regime stale badge derives from the served values instead of a hardcoded 60-minute twin; the app's regime status line discloses pending-confirmation reds and governor caps.
- The lifecycle fingerprint is now `lifecycle-fp-v2` (eligibility-aware evidence + governor tokens): active regime/canary alerts re-key once on upgrade.

### Added

- Wire contract (additive): per-row `eligibility` (`eligible`, `latched`, `reasons[]`) and `freshness` (`class`, `max_age_seconds`); `lifecycle.governors[]`; `composite.cluster_eligible_red_count` / `cluster_provisional_red_count`; canary `market.eligible_red_clusters` + names. `ibkr regime --explain` prints the confirmation-policy rule and the gate table sourced from the same constants the daemon enforces.

### Engineering notes

- Cluster combination, isolated-red rescue (now eligibility-keyed), eligibility gates, and the headline table live once in `internal/rpc/regime_policy.go`; the daemon composite, lifecycle builder, CLI renderer, canary, and backtest builder all consume it. The four former copies (rpc posture, daemon `verdictFor`, CLI `verdict()`, backtest) are gone.
- PIT backtest replay applies day-1 gates (depth + freshness; persistence sessions=1), so streak-gated indicators confirm only via fast paths — 2023-03-13 (SVB Monday) deliberately demotes to `early_warning` day 0 in the curated sample (watch recall stays 1.0); sequence-aware streak replay is follow-up work on the decisions journal. Threshold promotion out of `pending_backtest` is per versioned set label with measured false-alarm/recall rates (docs/specs/regime-backtest-plan.md).
- The 2026-06-12 incident is pinned as regression fixtures on both surfaces: `TestRegimeIncident20260612Regression` (daemon pipeline) and `TestCanaryIncident20260612Regression` (canary rows/signals).

## v1.11.0 — 2026-06-12 12:19 CEST

### What's new

- Protection proposals refresh every 2 minutes instead of every 15 (`[auto_trade].proposal_cadence` default), and a gateway reconnect now triggers an immediate refresh — after an outage the panel recovers in seconds instead of waiting out the next scheduled attempt (observed 2026-06-12: gateway back at 10:53, panel stale until 10:59). Sustained-failure retries are decoupled from the cadence (30s doubling, capped at 15m), so an outage stays as quiet in the logs as before. A refresh costs one account-summary round-trip plus cache reads, well inside IBKR pacing at the new rate.
- The app's protection rows now show the live quote the action would execute against — bid/ask for stock rows, the option's own premium bid/ask for theta-hygiene and option-stop rows — with tick-direction coloring (green up, red down, gray unchanged; frozen or stale quotes render muted and never carry a direction color).
- Risk-reduction proposals are trader-adjustable in the app: a stepper on each row sets how many shares/contracts to trim (clamped to the position; the daemon re-clamps at preview and submit), with the approximate order value and a one-tap reset to the proposed quantity.
- Protection rows lead with the decision number per bucket — stop level · offset · TIF for broker stops, theta burn · DTE for theta hygiene, % of NLV · excess to trim for risk reduction — and drop the boilerplate prose, order-type prefixes, and context-only flag chips that crowded them. Hard blockers and execution-friction flags (halt, LULD, borrow, Reg SHO) stay on the row.
- The protection panel header shows the account's gross exposure as % of NLV next to the per-name concentration figures, so the numbers reconcile on sight under margin (per-name % of NLV legitimately sums past 100% when levered; the per-name math was correct all along).

### Changed

- The app's protection stale badge derives from the served refresh cadence instead of a hardcoded 20-minute twin: one full cycle plus grace (5 minutes at the default 2m cadence; a configured 15m cadence keeps the historical 20m threshold).
- `counts.risk_reduction_excess_notional` is omitted when risk-reduction proposals span different local currencies — the previous raw EUR+USD sum under a `"MIX"` currency sentinel was not a number in any currency, and the app rendered it as USD. Single-currency aggregates are unchanged.
- A reducing BUY on a short option reads "Buy to close" in the app ("Buy to cover" is stock-borrow terminology and stays for short stock).

### Fixed

- A refresh racing the post-reconnect portfolio stream can no longer install an empty "no proposals" snapshot over the last-good one: when the account summary reports open positions but the position cache is still empty, the refresh preserves the last-good snapshot under a `positions_pending` blocker and retries on the quick ladder.
- Proposal journal growth is gated on revision change: revision-identical refreshes (the common case at a 2-minute cadence) no longer append duplicate per-proposal "generated" events and outcome marks to the unbounded JSONL state files; daily outcome marks still land on date rollover.
- The protection cluster label (bucket heading) was unreadably dim — it inherited the muted row-text color; it now renders in the secondary ink tone, deliberately not red so the panel's red stays reserved for blockers and stress.

## v1.10.1 — 2026-06-12 08:36 CEST

### What's new

- `ibkr account` can no longer end up reporting zeroed balances next to correct P&L when another API client shares the TWS session ([#12](https://github.com/osauer/ibkr/issues/12)): the values the gateway returns for the account request itself are now what gets served. Previously the request read a cache shared with the streaming account-update feed, and a zeroed or foreign-account batch landing mid-request overwrote the valid snapshot — deterministic in setups where a second client holds a long-lived `reqAccountUpdates` on the same account, because TWS shares that subscription across clients.

### Fixed

- `Connector.RequestAccountSummary` reads a per-request snapshot of the rows the gateway emitted for its own request ID instead of the connection-wide cache the streaming subscription also writes. A request that produced no rows (end marker only) falls back to the streaming cache as before. `Connection.WaitForAccountSummaryEnd` and `GetAccountSummary` are unchanged for importers driving the wire connection directly, but they can race streaming overwrites.
- Streaming account-value rows (`reqAccountUpdates`) that name a concrete account other than the session's bound one are dropped instead of merged into the shared summary cache — a displaced or foreign-account batch could clobber valid balances ([#12](https://github.com/osauer/ibkr/issues/12)). Rows with an empty account name still pass through, since single-account logins may omit the code.
- The `Account update time:` debug line printed the wire protocol version (always `1`) instead of the gateway's HH:MM timestamp, which misdirected the debugging in [#12](https://github.com/osauer/ibkr/issues/12).

## v1.10.0 — 2026-06-12 06:44 CEST

### What's new

- The order-size safety caps are now intent-aware: `[trading].max_notional` and `[trading].max_option_contracts` cap risk-increasing orders only — opening, adding, or flipping a position. Reduce-only protective orders (closing or trimming what you hold) are exempt, because the position itself bounds them and the flat cap was blocking the daemon's own protection proposals: a full-position protective trail on 150 shares ≈ $72k could never preview against the default $10k cap, and a stop loss is exactly the order a size cap should never refuse. Opening orders above the caps still fail, flips stay capped (their through-zero portion opens new exposure), and a preview without usable position data fails closed before the exemption is considered. `ibkr settings show` labels the two limits "(opening)" with a "Reduce-only: exempt" line.
- Live order entry is faster: the typed `live/<account>` confirmation and the `allow_live` / `live_ack_account` / `live_ack_endpoint` config keys are gone. Live trading now needs only `[trading].mode = "live"` plus the pinned gateway port, account, and client ID — cross-checked against the connected TWS session.
- The web app submits, modifies, and cancels with a single click after preview — no arm/confirm double-click, no typed phrases, no popup dialogs. Purge keeps its one typed confirm because it bulk-cancels protective stops without a preview token.
- The agent skill now covers protection-proposal reads (`ibkr proposals status|list|refresh`) and runtime settings reads (`ibkr settings show`), matching the MCP tool surface, and its trading-policy wording matches reality: paper-account broker writes are open to agents via the gated CLI flow, live agent-origin writes are blocked daemon-side.

### Changed

- `order.preview` omits `max_notional` from the result when the cap did not bind the preview (reduce-only orders), not only when uncapped — the echo no longer claims a gate that was never applied. Purge **restore** legs re-open positions and stay fully capped.
- Public discovery metadata caught up with the two-variant releases: `llms.txt`, `llms-full.txt`, and the MCP discovery JSONs now describe the preview-only MCP surface and the explicit opt-in `ibkr-trading` tarball instead of the blanket "no order-entry interface" claim, and the `.well-known` server card lists all 23 MCP tools (the trading-read, proposals, settings, and market-events tools were missing). The `ibkr_size` and `ibkr_scan_params` MCP tool descriptions now name the overlapping tools an agent should pick instead.

### Removed

- Removed `[trading].allow_live`, `live_ack_account`, and `live_ack_endpoint`. They restated the `[gateway]` pins from the same file and gated nothing the pins did not already gate. A leftover key now fails config load with a targeted "removed — delete this key" error (a plain unknown-key error would kill every CLI command with a less helpful message). Note for downgrades: an older binary with the slimmed config fails closed and asks for `allow_live = true`; re-adding it and upgrading again trips the removed-key error, so delete the key after any downgrade round-trip.
- Removed the typed `live/<account>` confirmation from the CLI, web app, and daemon (`live_confirmation_required` blocker). Live order execution is latency-sensitive; a per-write typing ritual was the wrong layer for deliberateness.

### Fixed

- Fixed the daemon log filling with repeating TWS error loops for held symbols without a market-data entitlement (354 + indicative-pricing disclaimer on every poll, error 300 from cancelling the already-dead subscription, historical 200→366 cancel-race pairs). Root cause: current gateways deliver request errors as system notices (msg 204), which bypassed the legacy error-recovery path entirely — historical fetches burned their full timeout and then cancelled a query the server had already killed, and dead subscriptions were re-requested every app poll. The notice path now drives that recovery (poller fast-abort, immediate historical failure with the error propagated, rate-limiter slot release, force-delayed on 10197), a 30-minute in-memory absence window stops resubscribing entitlement-dead names (never persisted, cleared on reconnect, skipped for option legs and during data-farm outages), and a quote for such a name returns an honest stale shell instantly instead of after a five-second budget.
- Fixed the inactive-symbol mechanism recording marks under a key no code path ever checks: marks now land on the connector's own subscription key (the exact key the subscribe paths consult), so a delisted name is actually suppressed instead of re-requested every poll cycle. Marking now also requires a second definition error within ten minutes — a single code-200 is routinely transient, and one such transient on the currency-ledger FX repair path had suppressed an IDEALPRO route for the daemon's lifetime. FX/CASH routes are never persisted to the inactive-symbol store: the inverted direction of a pair legitimately has no security definition, and a persisted entry could silently break positions FX-rate repair across sessions.
- Fixed dealer gamma sitting unranked for hours on noisy-morning skew fits: a median per-expiry skew-fit R² between the hard block (0.50) and the preferred bar (0.75 SPX / 0.70 SPY) now ranks with a disclosing gate reason instead of degrading to context-only — R² is amplitude-relative and tracks intraday smile noise, not coverage health. Each compute now also records the residual RMS per expiry and appends per-slice skew diagnostics to `$XDG_STATE_HOME/ibkr/gamma-skew-diagnostics.jsonl` as offline calibration input for these heuristic bars.
- Fixed plain `ibkr restart` managing `ibkr app` processes outside its daemon scope: app discovery is by process name and cannot tell which daemon a found app belongs to, so when `IBKR_SOCKET` points at a non-default socket the implicit app step is now skipped (reported as `"app": {"action": "skipped", "reason": "socket_overridden"}` in `--json`, with a one-line notice otherwise; `ibkr restart --app` stays available as the explicit path). Before this, the lifecycle integration tests — which always set `IBKR_SOCKET` — would SIGTERM the developer's real `ibkr app --remote`, replace it with a test-binary copy that inherited `--remote` (Cloudflare relay registration from a test process), leak that copy past teardown on `0.0.0.0:8765`, and hang `make test`. The suite now also fails loudly if a test-binary app survives, and the integration reaper sweeps `app` processes alongside daemons.
- Fixed combined SPY+SPX dealer gamma downgrading a clean, rankable SPX read when the SPY book was degraded: the combined node no longer gates on pooled derived-IV share or top-strike concentration (each slice gates its own values, the SPX verdict propagates through `spx_coverage`, and the pooled numbers stay visible in `quality.coverage` as diagnostics) — the same per-slice posture as the skew-fit gate.
- Fixed daemon boot races that could leave the positions panel empty and background reads stale: aggregate account codes (`All`, comma-separated managed-account lists) are reduced to a concrete code before the account-updates subscription (TWS rejects aggregates with error 321, so the portfolio stream never started), a subscribed-but-silent portfolio stream self-heals by resubscribing behind the positions read path (30-second throttle) when the cache is empty while the account summary reports gross position value, the proposal engine's startup refresh backs off and retries instead of persisting error shells over the last-good snapshot, and a cancelled gamma compute can no longer persist a SPY-only result as the session-final combined read.
- Fixed the protection-proposal min-tick lookup sending the canonical asset-type enum (`STOCK`) as the IBKR wire security type: TWS rejected every held stock row with error 321 on each proposal refresh — forever, because only successful lookups are cached — burning a two-second timeout per row. The lookup now builds the same wire-typed contract previews resolve through, so proposal generation and preview round trail prices on one tick grid.
- Fixed proposal-refresh outages passing silently: transient refresh failures (account/positions fetch, unscoped or mismatched session) preserve the last-good snapshot and return no error, so the served `as_of` could freeze for 40+ minutes with zero log output. The engine now warns once per backoff escalation with the blocker codes, streak duration, and the age of the snapshot still being served (staying quiet for the first two attempts, which legitimately race the gateway connect at boot), and `ibkr status` gains a `proposals` subsystem row — ready / disabled / degraded with codes and streak start — so a frozen protection panel is diagnosable from one command.
- Fixed the app's protection freshness badge brushing "stale" between healthy refreshes: the threshold equalled the daemon's 15-minute proposal cadence, so normal operation routinely crossed it; it now allows one full cycle plus grace (20 minutes).
- Fixed the paired app blocking single-order cancels while `trading.freeze` is on, contradicting the freeze contract (a freeze stops new and modified orders, never the cancel of an open one): the app's cancel route now validates only the confirmation fields and defers write-policy to the daemon, whose cancel path strips exactly the freeze blocker. Purge keeps the full write gate — bulk-cancelling protective stops removes protection and stays blocked while frozen.

### Security

- What still gates a live broker write after this simplification: a submit-eligible single-use preview token per write (WhatIf-backed), the daemon-side hard block of agent-origin requests on live routes (no override), gateway pins cross-checked against the connected session's account, paper/live endpoint heuristics in both directions, the runtime `trading.freeze` switch, and the app's server-validated `confirm_account`/`confirm_mode` fields on every HTTP write. The v1.9.0 paper-smoke release gate is unchanged.
- The app HTTP layer rejects the removed `live_confirmation` field like any unknown field on every broker-write route (the flow never shipped to a paired device, so no stale clients exist); the proposals preview/submit/ignore routes previously used a lenient decoder that silently dropped unknown fields and now strict-decode like the order and purge routes. Run `ibkr restart` after upgrading so the app serves the new embedded assets.
- The account-data pre-commit gate now scans Go files too: the previous `*.go` exclusion was exactly the blind spot that let a real account ID into two test files this cycle (caught before any push; the public history is clean). Only documented placeholder IDs and the deliberately published paper account remain allowlisted, and `release-site-check` now pins every public version stamp (spoke-page JSON-LD and the MCP discovery JSONs), not just the landing page.

### Engineering notes

- New skill-layer drift gates: a Go test asserts every CLI command is documented in the skill, the skill allowlist mirrors the shipped settings allowlist, and no broker/state write is allowlisted; the MCP Registry template's version field is pinned to the plugin version. (This bullet was briefly misfiled under v1.9.0, which had already shipped.)
- The reduce-only proof remains enforced end-to-end at proposal submit: close/reduce intent on both the proposal and the fresh preview position effect, plus quantity within the live position. The preview position impact reads cached positions and does not subtract open working sell quantity, so stacked sell previews can each claim the same shares; `duplicateProtectiveBlockers` and broker rejection backstop this today, and reserved-quantity accounting is a flagged fast-follow.
- The unreleased generation-time `order_notional_exceeds_max` disclosure blocker and the `TradeProposal.max_notional` field it populated are removed within this cycle: they mirrored the flat preview cap that no longer applies to protective close/reduce orders, and would otherwise have kept large protective proposals blocked before preview.

## v1.9.0 — 2026-06-10 21:55 CEST

### What's new

- Releases now ship two variants per platform: the standard downloads (installer, MCPB, plain `ibkr` tarballs) remain read-only builds, while a clearly marked `ibkr-trading` tarball carries broker-write capability behind explicit opt-in warnings.
- Broker writes now carry an origin: live routes refuse agent origins and require a typed `live/<account>` confirmation from a human, while paper accounts stay fully open for agent-driven testing.
- Protective trailing stops can be re-priced in place — modify keeps broker queue position instead of cancel-and-replace — and live protection trails follow a GTC policy so they no longer expire at the end of each session.
- A new freeze switch (`ibkr settings set trading.freeze=true`) instantly blocks all new broker writes while keeping cancels available.
- The remote app no longer goes dark after seven days: routes slide their expiry while connected, and the connector re-registers automatically when a route expires.
- Market-risk tooling is faster and survives off-hours outages: canary warm runs dropped from ~20 s to ~2 s, and SPX dealer zero-gamma falls back to a persisted expiry grid when IBKR's secdef farm is down.

### Added

- Added a trading-capable release variant (`ibkr-trading-*`) with an in-tarball trading warning; both variants are covered by the signed SHA256SUMS.
- Added `ibkr trading paper-smoke`: a daemon-observed paper round-trip (place, broker ack, cancel through the production order path) that records signed evidence; releases run it as a binding gate before tagging.
- Added agent-origin gating for broker writes with journaled origins and typed live confirmations; the paper-aware PreToolUse hook and trimmed settings deny list ship in `hooks/` and `settings/`.
- Added in-place modify for protective TRAIL and TRAIL LIMIT orders across CLI, web UI, and previews, eliminating the unprotected window between cancel-ack and re-place.
- Added policy-driven GTC time-in-force for protective trailing stops; broker error 135 heals expired GTC zombies.
- Added the `trading.freeze` runtime switch blocking new broker writes while cancel paths stay open.
- Added a persisted last-good expiry/strike grid per underlying so dealer zero-gamma keeps computing (flagged stale, capped at five days) through secdef-farm outages.

### Changed

- Local builds default to trading-capable; an explicit `GO_TAGS=""` still produces the read-only binary with its capability banner.
- Trade proposals are scoped to the account and paper/live mode they were generated under; serving, fast-path submit, and persisted-snapshot adoption fail closed on mismatch, and a paper ignore can no longer suppress a live proposal.
- Remote routes slide their expiry on every authenticated connector connect; the connector cycles its websocket at half the route TTL, re-registers on HTTP 410, and expired pairing sessions are reaped every minute.
- Purge execute plans all legs first and prefetches leg quotes in parallel so emergency closes of large books finish inside the deadline; purge and restore refuse stale or session-closed quotes.
- Blocked `purge restore --all` runs now name the exact working invocation for the clean subset of symbols.
- Gamma refresh paths back off with a doubling delay (60 s to 15 min) on repeated failure instead of respawning doomed computes every scheduler tick.
- Market-events probes run in parallel and remember per-source failures so a blocked endpoint stops re-burning its timeout on every snapshot.
- The landing page and MCP server pages now state that standard downloads are read-only builds and describe the trading variant as a separate explicit opt-in.

### Removed

- Removed the risk-plan surfaces.
- Removed the decoy `--bypass-preview` CLI flag; the RPC parameter remains for API compatibility.
- Removed the human-certified runtime live gate tied to paper-smoke evidence; runtime live enablement now rests on the TWS-side API toggle, a trading-capable binary, and the existing config pins and acknowledgements.

### Fixed

- Fixed daemon autospawn race losers re-reading and re-logging the gamma persisted cache and breadth members cache; each loads exactly once, in the winning daemon, on first use.
- Fixed duplicate protective-order suppression and day-order expiry inference so journal zombies neither display as open nor block re-protection.
- Fixed cross-venue tick handling by resolving the broker minimum tick per contract and clamping stocks to the 0.01 floor.
- Fixed a double-submit race with a daemon-wide broker-write mutex, and the daemon no longer idle-exits while orders are working.
- Fixed the gamma expiries timeout (30 s to 45 s) that reported SPX as skipped on healthy-but-slow secdef responses.
- Fixed Reg SHO threshold fetches following Nasdaq redirects into HTML so missing dated files fail properly instead of caching an empty list for 12 hours.
- Fixed the S&P 500 membership refresher re-fetching Wikipedia on every breadth-touching call when the content had not changed.

### Engineering notes

- Integration lifecycle tests register daemon teardown via `t.Cleanup` plus a detached reaper in `TestMain`, so interrupted runs leave no orphaned test daemons.
- Release tooling now validates the changelog entry, requires a pushed site update for non-patch releases, and runs the paper round-trip before tagging; vet, staticcheck, and tests cover the trading build tag.
- Claude artifacts were re-worded agent-agnostic; the hook-regex check was replaced by a hook-version drift gate.
- The relay worker's sliding-TTL change requires a separate, manually gated deploy; the Go connector self-heals against the undeployed worker.

## v1.8.0 — 2026-06-09 06:12 CEST

### What's new

- Canary remote app access is now documented as an experimental beta, with screenshots, remote start and pairing notes, and a concise TLS/local-auth security model.
- The daemon now avoids the app-driven market-data wakeup/logging loop that could make laptops hot and grow `ibkr-daemon.log` aggressively.

### Added

- Added the public Canary remote app beta page at `osauer.dev/ibkr/canary-remote/`.
- Added real Canary PWA screenshots for mobile and wide viewports to the public site.

### Changed

- Updated the public landing page, sitemap, LLM indexes, MCP discovery metadata, and plugin version metadata for the `v1.8.0` feature release.

### Fixed

- Fixed rate-limiter token waits so queued broker requests sleep until their reserved refill time instead of waking every 10 ms under load.
- Reduced routine market-data request, subscription, tick, and data-type logs from info to debug.
- Stopped the app's 5-second snapshot poll from re-requesting baseline market quotes when fresh streamed quote data is already present.

## v1.7.1 — 2026-06-07 11:25 CEST

### What's new

- Public MCP Registry and MCPB metadata now present the broker flavor as `canary ibkr`, link to the polished public site, and carry the raster Canary icon in the bundle.

### Added

- Added the 512px Canary icon to the MCPB manifest so compatible clients can show the branded app icon during install and browsing.

### Changed

- Updated MCP Registry title and website metadata to point users at the public canary site instead of the raw GitHub repository.
- Updated MCPB display name, homepage, and documentation links while keeping the executable, CLI, MCP server name, and broker-facing `ibkr` command surface unchanged.

## v1.7.0 — 2026-06-06 07:46 CEST

### What's new

- The mobile web app now has a fuller trader workflow for market context, portfolio risk, canary state, order status, and purge-book handling.
- Stock and ETF order drafts now support preview-only broker WhatIf review surfaces while preserving the no-transmit execution boundary.
- Release data now carries the latest S&P 500 membership refresh for breadth and market-regime calculations.

### Added

- Added mobile PWA screens for lifecycle smoke coverage, risk dashboard controls, market context, held-stress canary context, purge workflow, and paper-trading review flows.
- Added preview-only order workflow surfaces that expose reviewable broker feedback without placing, modifying, canceling, or transmitting orders.

### Changed

- Improved restart behavior around stale daemon PIDs and tightened terminal canary wording for current mobile and purge workflows.
- Updated public MCP server metadata to advertise the `1.7.0` release candidate.

### Fixed

- Refreshed the S&P 500 constituent list as of 2026-06-06, replacing `EPAM` with `FDXF`.
- Guarded paper preview readiness and stabilized the mobile app server baseline before first release readiness.

## v1.6.1 — 2026-06-03 14:53 CEST

### What's new

- `ibkr regime`, `ibkr gamma`, and `ibkr canary` now present dealer-gamma and broad-market stress as trader-facing market-structure reads instead of exposing internal voting, gate, and cache mechanics.
- Regime funding and credit inputs now use official daily series with caching: Fed commercial paper, U.S. Treasury bill rates, and FRED HY/IG OAS.

### Changed

- Tightened default regime, gamma, and canary wording around gamma rankability, cached snapshots, market context, and data quality while keeping JSON/schema contracts stable.
- Moved source/provenance mechanics toward explain and diagnostics output, and refreshed MCP and generated reference descriptions to match the new semantics.

### Fixed

- Fixed regime funding-spread and HY/IG OAS fetch behavior so official daily indicators can be served from cache when live connectivity is otherwise healthy.
- Fixed gamma cache quality handling so a valid closed-session cached snapshot can remain a rankable market-structure signal instead of being downgraded by regime or canary.

## v1.6.0 — 2026-06-02 14:52 CEST

### What's new

- `ibkr restart` now provides a first-class daemon restart command, replacing manual process cleanup with ordered stop/start/status output.
- Regime and canary data-quality handling is tighter around stale market-data fallbacks, phase classification, gamma rankability, and option open-interest sourcing.
- Gamma output now preserves clearer quality signals when option-chain data is incomplete or not rankable.

### Added

- Added the `ibkr restart` CLI command for restarting the local daemon from the same command surface as `ibkr status`.

### Changed

- Improved regime and canary data-quality phase handling so stale, degraded, and fallback-derived market signals are surfaced more consistently.
- Stabilized gamma option open-interest sourcing and rankability checks to reduce misleading confidence when chain data is incomplete.
- Marked SPX/SPXW dealer gamma as the stable production signal: fresh rankable SPX remains usable when SPY is throttled or unavailable, while SPY is treated as corroborating context or an explicitly labeled proxy.
- Clarified public documentation for regime indicator sources and cleaned up generated publishing artifacts.

### Fixed

- Fixed restart command output ordering so the user-facing status reflects the daemon lifecycle in a predictable sequence.
- Hardened gamma data-quality signaling around fallback and unrankable inputs.
- Fixed single-scope SPX reads so they reuse the freshest canonical SPX result from a degraded combined run instead of serving an older isolated cache as blocked.

## v1.5.0 — 2026-05-31 21:35 CEST

### What's new

- `ibkr regime` and `ibkr canary` now emit stress-lifecycle states for downstream risk monitoring: quiet, early warning, confirmed stress, panic or forced defense, stabilization, opportunity, and data-quality blocking.
- Canary now carries portfolio-aware source health and semantic source fingerprints for account, positions, and consumed regime state, so schedulers can dedupe alerts and preserve provenance without hashing raw JSON.
- The backtest harness now reports before/after metrics, event-level metrics, early-warning lead time, lifecycle precision and recall, canary category slices, and canary lift over regime-only portfolio stress detection.

### Added

- Added lifecycle, evidence, readiness, timing, confidence, and `not_execution` fields to regime and canary outputs.
- Added semantic account, positions, regime, canary, and lifecycle fingerprints that avoid churn from timestamps and tiny raw-value movement inside the same signal bucket.
- Added source-health reporting for regime clusters and canary account/positions/regime inputs, including stale/degraded/partial status, confidence, cadence max-age, and fingerprint-stability semantics.
- Added canary backtest category reporting for market-driven, portfolio-driven, concentration-driven, margin-driven, options-driven, and data-quality cases.

### Changed

- `ibkr regime` now keeps isolated red evidence visible while requiring severity, tape, or independent cluster confirmation before it dominates the broad-market stress trigger.
- `ibkr canary` now separates lifecycle stage from planner readiness, keeping data-quality blocks explicit even when stress evidence is real.
- CLI help, MCP tool descriptions, plugin metadata, skill docs, protocol docs, and public site pages now describe the lifecycle/source-health contract instead of the older binary stress ladder.

### Fixed

- Fixed MCP and skill documentation drift around canary fingerprints, source health, readiness, and the read-only no-execution boundary.

## v1.4.4 — 2026-05-30 17:33 CEST

### What's new

- Claude Desktop and other MCP hosts can now keep `ibkr mcp` open across long idle chat pauses without losing the next tool response.

### Changed

- `ibkr mcp` now leaves stdio process lifetime to the MCP host while daemon cleanup remains handled by short-lived per-request sockets and the daemon's own idle timeout.

### Fixed

- Fixed MCP sessions exiting after an idle window even though the host kept stdin open, which could leave later Claude tool calls waiting on a vanished server.

## v1.4.3 — 2026-05-30 11:01 CEST

### What's new

- `ibkr status` now surfaces decision-critical data-quality issues, including degraded gamma and stale regime clusters, instead of reporting a clean health snapshot while downstream market views are degraded.

### Changed

- `ibkr regime` now aligns the gamma-zero row with the rest of the table and labels expected off-hours stale regime data without hiding it.
- `ibkr regime --explain` now renders compact threshold, data-quality, and read notes with wrapping and emphasis instead of long dim methodology paragraphs.
- `ibkr status` no longer shows the ambiguous `Next concern` line.

## v1.4.2 — 2026-05-29 12:46 CEST

### What's new

- The scheduled portfolio-canary prompt now keeps the overall canary recommendation, confidence, and top action before the row table, matching the useful CLI-level summary.

### Changed

- `examples/ibkr_portfolio_canary_prompt.md` now returns a compact report with `Stage`, `Confidence`, `Action`, action rows, and warning bullets instead of a row-only table.

## v1.4.1 — 2026-05-29 12:28 CEST

### What's new

- The scheduled portfolio-canary prompt now renders the user-facing `Go`, `Watch`, `De-lever`, and `Liquidate` stages directly, so automation output matches the CLI canary UX.

### Changed

- Tightened `examples/ibkr_portfolio_canary_prompt.md` to require exactly one `ibkr_canary` call, preserve tool action text, avoid fallback recomputation with separate tools, and fail visibly when a stale MCP host does not expose `ibkr_canary`.
- Linked the canary prompt from the public MCP, agentic-use, portfolio-analysis, and portfolio-review pages.
- MCP initialize instructions now mention the portfolio stress canary alongside account, market-data, gamma, breadth, and regime tools.

## v1.4.0 — 2026-05-29 08:47 CEST

### What's new

- Added `ibkr canary` and MCP `ibkr_canary`, a compact portfolio stress canary for scheduled checks that recommends `Go`, `Watch`, `De-lever`, or `Liquidate` actions from account margin, current exposures, concentration, options risk, market regime, and data-quality ambiguity.
- The canary is designed for pre-market, after-hours, and regular-session monitoring: it separates degraded or incomplete gamma, breadth, funding, and credit inputs from true stress signals instead of silently treating missing data as safe.
- Direct SPY/VIX tape-shock coverage now catches pre-market or after-hours SPY drawdowns and VIX spikes through the canary's `Index tape shock` row, with high-precision escalation that requires confirmation before `De-lever`.
- Option context is clearer outside U.S. listed-option regular hours: held options now carry `options_closed` warnings, and option-chain guidance distinguishes closed-session reference data from executable quotes.

### Added

- Added the `ibkr canary [--json]` CLI command.
- Added MCP tool `ibkr_canary` for fast scheduled portfolio stress checks.
- Added `examples/ibkr_portfolio_canary_prompt.md` as a ready-to-run scheduled MCP prompt.
- Added canary rows for immediate margin safety, index tape shock, market stress, equity/options exposure, largest concentration, options convexity, and ambiguity/data-quality gating.

### Changed

- Improved canary text output with a simpler hero, visible escalation ladder, highlighted active stage, confidence label, concrete action row titles, and a terminal progress message while IBKR data populates.
- Canary confidence now drops when regime inputs are ambiguous, partial, degraded, or unranked, without escalating solely because data is incomplete.
- MCP descriptions now steer agents more clearly between held-option valuation via `ibkr_positions`, option-chain selection via `ibkr_chain`, stress monitoring via `ibkr_canary`, and the underlying regime evidence via `ibkr_regime`.
- MCP stdio sessions now exit after a five-minute idle window when there are no active resource subscriptions, reducing stale local server processes in desktop clients.

### Fixed

- Closed U.S. option sessions no longer make frozen option bid/ask data look tradable in chain summaries.
- Held option rows now explicitly warn when option quote/model fields are closed-session context rather than executable liquidity.

## v1.3.2 — 2026-05-28 23:15 CEST

### What's new

- MCP stdio sessions now clean up stale daemon processes more reliably, preventing old broker context from lingering behind a fresh client session.
- Changelog release hygiene is stricter, so public entries stay reader-facing and malformed release notes fail earlier.
- The portfolio-analysis prompt is clearer about where option delta and portfolio delta scope come from.

### Changed

- Hardened changelog stub and validation scripts so maintainer-process text and template leakage are caught before release.
- Clarified the portfolio-analysis prompt's portfolio delta wording to keep contract-currency and account-base interpretation explicit.

### Fixed

- Fixed stale MCP process lifecycle handling across autospawn, dial, resource, and server shutdown paths.

## v1.3.1 — 2026-05-28 07:55 CEST

### What's new

- Added the `IBKR Portfolio Analysis — Agentic MCP Workflow` prompt, backed by a base-currency exposure map in `ibkr_positions` so multi-currency account reviews no longer need external aggregation.
- Position JSON now uses explicit `_ccy` and `_base` money fields, making contract-currency versus account-base values unambiguous for agents.
- Option position rows now flag valuation marks that sit outside the captured bid/ask range.

### Added

- Added `examples/ibkr_portfolio_analysis_prompt.md` as a named portfolio-review workflow for producing live, read-only IBKR portfolio reviews with exposure, options, regime, FX, margin, and data-quality checks.
- Added per-row `market_value_base`, `unrealized_pnl_base`, `realized_pnl_base`, and `daily_pnl_base` fields when the account base currency and FX conversion are known.
- Added `portfolio.exposure_base`, `portfolio.dollar_delta_base`, `portfolio.daily_theta_base`, and per-underlying base fields including `group_market_value_base`, `group_market_value_pct_nlv`, `group_dollar_delta_base`, `group_unrealized_pnl_base`, and `group_daily_pnl_base`.
- Added `mark_outside_bid_ask` plus structured `warning_details` on option rows when the account valuation mark is outside the captured bid/ask range.

### Changed

- Position JSON money fields that are in the security currency now use `_ccy` names (`market_value_ccy`, `unrealized_pnl_ccy`, `realized_pnl_ccy`, `daily_pnl_ccy`, `dollar_delta_ccy`, and `daily_theta_ccy`) instead of ambiguous names.
- The portfolio-analysis prompt now directs agents to use `portfolio.exposure_base` and per-underlying base fields before doing any manual aggregation.

## v1.3.0 — 2026-05-27 22:05 CEST

### What's new

- Fresh-idea screening is now a documented low-latency MCP path, with tighter scanner, technical, quote, option-chain, and sizing gates for 3-6 month trade research.
- Scanner rows now expose conservative `instrument_tags` for known ETFs and leveraged ETPs that IBKR can return from stock scans, so agents can avoid ETF false positives without guessing from `sec_type`.
- Position and FX context is safer for portfolio-aware recommendations: flat position updates no longer leak as open holdings, and non-base-currency sizing uses the correct quote/base direction.

### Added

- Added `examples/ibkr_fresh_ideas_screen_prompt.md` as a compact MCP screening prompt for surfacing 1-3 fresh trade ideas with explicit readiness, liquidity, option-chain, sizing, and no-order-placement guardrails.
- Added `instrument_tags` to scanner rows in CLI/JSON/MCP output for known ETFs, broad index ETFs, sector ETPs, leveraged ETPs, and single-stock ETPs that can appear in stock scanner results.
- Added scan filters for minimum price, minimum volume, minimum dollar volume, penny-stock exclusion, and live-quote requirement so noisy scanner rows can be filtered before agent analysis.
- Added 90-180 DTE expiry-selection parameters for option-chain expiry reads so agents can ask for the trade horizon directly instead of fetching every expiry.

### Changed

- MCP tool descriptions now steer agents toward the high-signal fresh-idea path: status and calendar readiness first, one or two bounded scans, batched technical validation, quote-quality gates, and limited chain probing.
- Scanner enrichment, technical screens, watchlist, positions, and chain outputs now expose more freshness and liquidity context for agent routing without requiring extra rescue calls.
- The release MCPB wrapper now tolerates Claude Desktop launch environments that do not preserve the expected executable path layout.
- Fresh-idea sizing guidance now documents the FX direction expected by `ibkr_size` for non-base trades.

### Fixed

- Closed stock and option positions are removed from the cached positions surface when IBKR sends a zero-quantity update, preventing stale holdings from being treated as open exposure.
- Non-base currency exposure now uses gateway exchange rates as base-currency units per one quote-currency unit, fixing EUR/USD ledger math and downstream position sizing context.
- Option-chain live-IV gating now reports unavailable live IV distinctly and avoids treating stale or missing expiry IV as a valid options structure.
- Scanner filtering now falls back to 20-day average dollar volume when live volume is missing, improving off-hours and sparse-tick screening without fabricating volume.
- Market-calendar handling now treats U.S. equity and U.S. options sessions separately, so a prompt can require listed-options RTH before recommending option structures.

## v1.2.1 — 2026-05-26 22:02 CEST

### What's new

- Claude Desktop users can now install `ibkr` as an MCP Bundle (`.mcpb`) that carries the local macOS/Linux binary and runs the read-only MCP server through stdio.
- Releases now publish both versioned and stable MCPB assets, include them in signed `SHA256SUMS`, and generate MCP Registry metadata with the versioned bundle's SHA-256.
- Gamma drill-down, regime disclosure text, and option-chain closed-market spot fallbacks are tighter, so CLI/MCP reads stay aligned during smoke and off-hours use.

### Added

- Added `ibkr-vX.Y.Z.mcpb` and stable `ibkr.mcpb` release assets for Claude Desktop MCPB installs.
- Added MCP Registry `server.json` generation and validation for MCPB publish metadata.
- Added README, release-note, website, discovery, and updating documentation for the MCPB install and update path.

### Changed

- Release checksums now cover release tarballs, the versioned MCPB asset, and the stable `ibkr.mcpb` alias before `SHA256SUMS` is signed.
- Claude Desktop install guidance now prefers the MCPB path, while shell-managed installs remain the path for Cursor, Continue, Zed, terminal use, and generic MCP hosts.

### Fixed

- `ibkr chain` now labels previous-close and historical-close spot fallbacks and can reuse quote and historical data when live spot snapshots are unavailable.
- `ibkr gamma --only=spy` and `--only=spx` now reuse the matching slice from the combined gamma cache when available, keeping drill-down reads aligned with the default gamma and regime surfaces.
- `ibkr regime --explain` now reports gamma fallback leg counts against priced legs when that denominator is available.

## v1.2.0 — 2026-05-26 20:49 CEST

### What's new

- `ibkr technical` and MCP `ibkr_technical` add a multi-symbol technical screen with trend, relative-strength, volatility, volume, and data-quality context.
- Option-chain output now says whether the displayed contracts look executable, including live bid/ask coverage, open-interest coverage, liquidity grade, and structure hints.
- Quote, watchlist, chain, status, and MCP responses now explain stale, indicative, fallback, or still-computing data more explicitly instead of leaving users to infer it from missing fields.

### Added

- Added `ibkr technical SYM[,SYM...]` with `--benchmark`, `--lookback-days`, and `--json` flags for relative-strength and trend screening.
- Added MCP `ibkr_technical` for the same technical-screen data, including per-symbol trend state, relative-strength metrics, ATR percentage, average volume, dollar volume, and data-quality status.
- Added option-chain tradability and liquidity fields in CLI, JSON, and MCP responses so agents can distinguish executable chains from stale or stock-only situations.
- Added quote liquidity context for stock snapshots, including 20-day average dollar volume and spread/quality fields when historical bars and live bid/ask data are available.
- Added subsystem health rows to `ibkr status` so long-running computed surfaces can report ready, computing, unavailable, or error states.

### Changed

- `ibkr chain` now highlights previous-session option closes and IV quality so off-hours option grids are easier to read without treating stale closes as live prints.
- `ibkr quote` includes average dollar volume and quote-quality badges in text output when liquidity enrichment is available.
- MCP tool descriptions now document the new technical screen, chain tradability fields, quote-liquidity context, and timeout behavior in the wording agents read before invoking tools.
- MCP calls that wait on slow market-data paths now honor bounded timeouts more consistently, reducing the chance that one delayed gateway response blocks an agent workflow.

### Fixed

- Option-chain and quote responses now surface data-quality warnings instead of silently presenting incomplete or fallback market data as ordinary live data.
- The changelog scaffold helper no longer executes backticked example text while generating a release entry.

## v1.1.2 — 2026-05-25 22:42 CEST

### What's new

- `ibkr status` now reads like a compact gateway flight deck, with a single verdict and a `Next concern` line for the first thing that needs attention.
- `ibkr version` now acts as a trust receipt, showing local build provenance, binary path, runtime, modified time, and whether the build looks complete.
- Stock positions can now show richer quote context, including currency, price movement, freshness, ranges, volume, and market-session context.

### Changed

- `ibkr status` uses a clearer hierarchy for gateway, market-data, daemon, TWS, S&P 500 member-list, background-work, and concern state.
- `ibkr status` now surfaces CLI/daemon version drift as an `ATTENTION` verdict with restart guidance, instead of requiring the user to notice the daemon version manually.
- `ibkr version` keeps JSON unchanged while making the default text output easier to scan for provenance and stale-binary diagnosis.
- `ibkr positions --quotes` adds quote-detail columns for stock rows; the default positions view stays more compact.
- MCP `ibkr_positions` documents and returns stock quote-context fields when available, so agents can explain held-stock freshness and price source without calling a separate quote tool.

### Fixed

- Stock-position rows no longer hide available market context behind account-position marks when quote enrichment is requested.

## v1.1.1 — 2026-05-25 21:53 CEST

### What's new

- `ibkr watch` now opens the quote monitor by default, while `ibkr watch --list` remains the offline saved-symbol inventory.
- Watchlist rows are more decision-ready after hours: compact columns show price, currency, movement, ranges, volume, data freshness, and an `AS OF` value prefixed with market state such as `closed`, `open`, or `pre-market`.
- Closed-market watchlist prices now use quote and historical market data consistently, including Xetra/EUR held positions, without substituting account-position marks as quote data.

### Changed

- `ibkr watch --json` and MCP `ibkr_watch` now expose the quote monitor as the default read shape; consumers that only need saved symbols can request the list-only mode.
- Watchlist text output keeps market-calendar explanations out of per-row prose and instead places the state directly in the `AS OF` column.
- CLI hero summaries are highlighted more strongly, and the Interactive Brokers MCP landing page now shows a visible highlighted `Summary` label in the hero summary strip.

### Fixed

- Watchlist snapshots no longer stop too early on mark or previous-close ticks when a frozen last trade can still arrive shortly afterward.
- Historical close timestamps now resolve to the exchange close instant, avoiding date-only daily bars appearing as midnight UTC or the prior local evening.
- Xetra watchlist rows now reuse SMART/IBIS/EUR routing for both quote and historical enrichment, so 52-week range and average-volume fields can populate for German held positions.

## v1.1.0 — 2026-05-25 14:09 CEST

### What's new

- Watchlists are now useful as a decision monitor: `ibkr watch --quotes` and MCP `ibkr_watch` with `include_quotes` show price, currency, movement, ranges, volume, freshness text, closed-market context, and held-stock context for saved symbols.
- Official market calendars explain US equity, US options, and Xetra sessions, including holidays, early closes, next open/close, and quote `session_context` when stale or frozen data needs explanation.
- German/Xetra stock routing is now first-class for quotes and watched held positions, so EUR holdings can be monitored without forcing a USD/default route.

### Added

- Added `ibkr watch --quotes [--json]` for a one-shot enriched watchlist monitor, while `ibkr watch --watch` now reuses the same richer rows for repeated terminal refreshes.
- Added MCP `ibkr_watch` parameters `include_quotes`, `include_positions`, and `timeout_ms`, returning enriched saved-symbol rows when quote context is requested.
- Added quote JSON fields for the headline `price`, `price_source`, day and 52-week ranges, average volume, `price_at`, `price_as_of`, and stale reasons.
- Added stock-position quote context for previous close, ranges, volume, average volume, data type, freshness labels, and stale reasons on stock rows.
- Added official embedded calendars through `ibkr calendar`, with support for US cash equities, US listed options regular sessions, and German Xetra cash equities.
- Added German market routing shortcuts for stock quotes, including Xetra/EUR contract normalization where the caller or held position supplies that context.

### Changed

- Quote text output now labels the headline price as `PRICE` and includes a source hint when the daemon used mark, midpoint, bid, ask, or previous close rather than a last trade.
- Watched held stocks reuse their position exchange and currency when available, so the watchlist and positions views stay aligned for non-USD holdings.
- Status output keeps S&P 500 member metadata compact while preserving source/date/count detail for the health check.
- Position and calendar text tables have tighter alignment for narrow terminals and localized date rendering.

### Fixed

- `ibkr watch --quotes` now opens a daemon connection instead of being treated as an offline watchlist-file command.
- Frozen data during an officially open market is now marked stale and labeled as frozen instead of being described as an at-close price.
- Previous-close fallbacks now use the official prior regular-session close for their timestamp labels, including long weekends and holidays.

## v1.0.9 — 2026-05-25 08:50 CEST

### What's new

- Release/install integrity is stricter: v1+ bootstrap installs now require the signed `SHA256SUMS` file, verify the pinned release-signing key, and reject unexpected archive entries.
- The read-only boundary is tighter for agents: bundled hooks now reject shell metacharacters in allowed `ibkr` Bash calls, while `ibkr chain` and `ibkr size` fail invalid input before touching the gateway.
- Public package copy is cleaner for MCP directories and landing pages, with stale design/research notes removed from the public docs tree.

### Changed

- Polished README, landing-page, MCP package, skill, and guide copy to use concrete read-only language and avoid vague AI-assistant marketing phrasing.
- `ibkr_chain` now treats `width: 0` as an explicit ATM-only request in MCP instead of silently falling back to the default width.
- `ibkr size` validates the local trade plan before requesting account state, so malformed input returns immediately without a daemon/account RPC.
- Removed stale design, research, and superseded spec notes that no longer reflected the current gamma, regime, and release architecture.

### Fixed

- Option-chain DTE now uses the New York calendar date, avoiding off-by-one reads caused by fractional UTC time remaining until midnight.
- Chain `--side` and negative `--width` errors are now rejected locally in the CLI and classified as `bad_request` at the daemon boundary.
- Account and portfolio wire updates now log at debug level instead of info level, reducing account-sensitive default log noise.

### Security

- `install.sh` now fails closed for v1+ releases when `SHA256SUMS.asc` or `gpg` verification is unavailable, imports the tagged release-signing key, checks its fingerprint, and validates tarball paths before extraction.
- Daemon logs and opt-in wire-interceptor logs now force private directory/file modes (`0700` directories, `0600` files), including pre-existing paths.
- The Claude hook and user-copyable settings hook now share the same guard: they block trading verbs, fail closed when `jq` is missing, and reject command chaining/metacharacters in allowed `ibkr` Bash commands.
- Wire and release smoke scripts now validate `IBKR_TEST_HOST` and `IBKR_TEST_PORT` before using them.

## v1.0.8 — 2026-05-24 20:38 CEST

### What's new

- `osauer.dev/ibkr` is now a full project landing page for IBKR MCP, TWS API, and AI-assistant workflows, with fresh sanitized product screenshots.
- Search and agent discovery now have machine-readable `llms.txt`, sitemap, and MCP server metadata files.
- The project site now carries structured metadata and social-preview images for clearer sharing and indexing.

### Added

- Added a static landing page with SEO metadata, OpenGraph/Twitter cards, JSON-LD, install CTAs, and sanitized regime, option-chain, and positions screenshots.
- Added project-level `llms.txt`, `sitemap.xml`, `mcp-server.json`, and `.well-known/mcp/server.json` files for crawler, agent, and MCP directory discovery.
- Added `.nojekyll` so GitHub Pages serves static discovery paths such as `.well-known`.

### Changed

- Bumped the Claude Code plugin manifest version to `1.0.8` so the plugin release tag stays aligned with the binary release tag.

## v1.0.7 — 2026-05-24 17:25 CEST

### What's new

- `ibkr gamma` now explains why a cached gamma result cannot be served, instead of returning a bare cold state when a persisted snapshot is rejected.
- Gamma forced-run errors and JSON now include leg-quality counts split by underlying and trading class, making SPX/SPXW data gaps visible to CLI, MCP, and agent consumers.
- `ibkr regime` keeps the SPY/VIX tape between the verdict and indicator table, and missing row values no longer render as fake zeroes.

### Added

- Added `cold_reason_code`, `cold_reason`, and `cold_action` to cold gamma responses when the daemon knows why no cached value is usable.
- Added `result.leg_diagnostics` with priced, positive-open-interest, positive-gamma, and positive-absolute-GEX counts by underlying and trading class.

### Fixed

- Completed forced gamma failures during closed markets now surface as errors, rather than being hidden behind the closed-session cold-cache gate.
- Rejected persisted gamma caches now report the validation reason to the caller, including invalid per-index slices in combined SPY+SPX results.
- The regime dashboard now places the SPY/VIX tape above the indicator rows and preserves honest unavailable placeholders for missing VIX, HYG, and USD/JPY inputs.

## v1.0.6 — 2026-05-24 14:08 CEST

### What's new

- `ibkr regime` now shows an `AS OF` column and per-row freshness metadata, so live ticks, stale/frozen quotes, daily official files, cached gamma/breadth, and unavailable rows are clearly different.
- Regime JSON and MCP responses now expose compact per-indicator `band`, `band_reason`, `thresholds`, and `as_of` metadata for agent-friendly reads without expanding methodology notes.
- MOVE/rates-volatility is removed from the release dashboard until a verified IBKR contract or licensed official data connector exists; it is not proxied with ETFs or futures.

### Added

- Added a regime backtest plan covering point-in-time historical inputs, target stress definitions, walk-forward calibration, look-ahead controls, unavailable rows, source revisions, and cluster-weight evaluation.

### Changed

- The regime dashboard is now an eight-row, six-cluster evidence balance after removing unsourced MOVE/rates-volatility from the live surface.
- Regime summary confidence and warning prose now account for stale, unavailable, computing, and unranked critical rows instead of treating all non-green rows as equivalent.
- MCP and skill documentation now describe the eight-row regime contract, compact default fields, and no-probability policy pending backtest calibration.

### Fixed

- Quote JSON now surfaces IBKR mark price and assigns a non-empty data type for mark/close-only frozen snapshots, so off-hours release smoke no longer sees a successful-but-empty quote.
- Live wire smoke now accepts documented SPY mark/close fallback ticks in loose off-hours mode while still requiring bid/ask/last ticks in live mode.

## v1.0.5 — 2026-05-24 11:56 CEST

### What's new

- `ibkr regime` now opens with a color-coded hero verdict, evidence balance, and punch line before the row table, so the regime read is visible in one glance.
- The regime dashboard now adds vol-of-vol, rates-volatility, credit-spread, and funding-stress evidence alongside VIX term structure, HYG/SPY, USD/JPY, gamma, and breadth.
- Default regime JSON and MCP responses now include a compact `summary` and omit bulky methodology notes/history unless `--explain` is used with JSON.

### Changed

- Composite regime scoring now de-duplicates correlated rows into evidence clusters before producing the headline verdict, reducing double-counting from related volatility and credit indicators.
- Regime MCP/tooling docs now describe the expanded indicator set and compact-vs-explain JSON behavior.
- Official daily series for VVIX, MOVE, high-yield OAS, and funding stress are fetched through the daemon and surfaced with provenance/freshness metadata.

### Fixed

- Regime streak and composite helpers now classify the expanded indicator set consistently instead of only handling the original five-row dashboard.

## v1.0.4 — 2026-05-24 09:41 CEST

### What's new

- `ibkr gamma` now leads with a compact `summary` explaining which per-index γ-zero was identified, whether it is long/transition/short gamma, confidence, and the non-advisory caveat.
- Combined SPY+SPX gamma no longer exposes a fake top-level zero-gamma price; agents read `summary.per_index` or `per_index` for SPY and SPX levels, while `gamma_total_abs` and `top_strikes` stay as scale-safe magnitude surfaces.
- Default CLI JSON and MCP gamma/regime responses strip large profile arrays unless `--profiles` / `include_profiles` is requested, making the tooling surface much easier to consume.

### Changed

- A γ-zero crossing is classified by spot's distance from the identified level: above +2% is long-gamma, within ±2% is transition, and below -2% is short-gamma. The old `agree:flipping` combined classifier is replaced by `agree:transition-gamma`.
- The combined regime row and streak classifier now weight mixed SPY/SPX gamma bands by gross gamma exposure, with an SPX structural fallback when magnitudes are absent, so a dominant short-gamma SPX book is not flattened into a neutral mixed headline.
- Gamma warnings now serialize as scoped `warning_details` with message, impact, and action fields; raw warning tokens remain daemon-internal.
- Derived-IV disclosures now say the fallback inverts option quote mids or prior-session closes, instead of implying every fallback leg used only a prior-session close.

### Fixed

- Gamma computes now reject and invalidate all-zero GEX profiles caused by priced option legs with no non-zero OI-weighted gamma, rather than reporting them as a usable long-gamma regime.
- The regime breadth envelope no longer leaks a zero `spot_at` timestamp in JSON when the field was not observed.

## v1.0.3 — 2026-05-24 07:21 CEST

### What's new

- Release cuts are faster without relaxing the gates: the release target now overlaps the existing check, package-test, and daemon-test prerequisites, then runs JSON-contract and wire smoke in one live TWS daemon session.
- Release artifacts build in parallel across the supported OS/arch matrix while keeping the same checksum, PGP signature, plugin tag, and GitHub release publication checks.
- CI and local checks now use the same pinned staticcheck and govulncheck tool versions from `go.mod`, removing surprise `@latest` drift.

### Changed

- `make release` now runs the existing `test` gate with `RELEASE_TEST_JOBS` parallelism and replaces the separate `release-verify` plus `smoke-only` sequence with `release-smoke`, preserving the live-TWS requirement and version-stamped binary check.
- `make release-binaries` now honors `RELEASE_BUILD_JOBS` to build the four release tarballs concurrently before generating and signing `SHA256SUMS`.
- `make check` and GitHub Actions now invoke pinned lint and vulnerability tools via `go tool staticcheck ./...` and `go tool govulncheck ./...`.
- Release-flow documentation now names the strict `release-smoke` gate and the pinned local/CI toolchain behavior.

### Fixed

- Wire smoke assertions using `--since-offset` now keep the first complete frame when the offset lands exactly on a JSONL line boundary, so per-command assertions prove the command that just ran instead of accidentally skipping its first frame.

## v1.0.2 — 2026-05-24 06:12 CEST

### What's new

- Quote and scanner volume fields now stay human-scale when TWS sends IBKR Decimal sizes; strict release verification rejects empty quote snapshots and impossible billion-share volumes before publish.
- MCP quote resources now answer with an initial snapshot and late subscribers receive the current frame, so off-hours subscriptions do not appear idle after the ACK.
- CLI and daemon hardening covers spaced value flags (`--only spy`, `--target 780`, `--log path`), parallel option-chain calls, and invalid all-zero gamma cache entries.

### Fixed

- Normalized Decimal-encoded volume tick-size payloads on modern IBKR server versions while preserving ordinary tick sizes and legacy server behavior.
- Release verification now requires non-empty quote data type plus at least one price field, and fails suspiciously large SPY volume.
- CLI flag hoisting now treats `--only`, `--target`, and `--log` as value flags in all documented syntaxes.
- MCP resource reads use a longer snapshot timeout; resource subscription sends an initial update and shared subscribers are seeded from the connector cache.
- Gamma cache writes and persisted cache loads now reject ready results with option legs but zero magnitude, empty top strikes, and an all-zero profile.
- Option-chain spot discovery now holds the shared market-data subscription across the snapshot, avoiding parallel subscribe/unsubscribe races that previously surfaced as no-spot failures.
- Strict wire smoke no longer prints broken-pipe noise when `pipefail` is enabled.

## v1.0.1 — 2026-05-23 23:05 CEST

### What's new

- **Read-only hardening.** The default Go library build now refuses order-writing methods with `pkg/ibkr.ErrTradingDisabled` before any socket write. Only downstream forks built explicitly with `-tags trading` can reach the raw order encoder; the shipped daemon/CLI/MCP/plugin remain read-only.
- Option quote snapshots now request real IBKR option contracts. `ibkr quote SPY 260619 C 600` sends an `OPT` subscription with `expiry=20260619`, `right=C`, and `strike=600` instead of treating the option as a synthetic stock symbol. Option streaming is rejected with a clear message until that path has a proper shared-subscription implementation.
- Release/update polish: `go install` binaries now pass the embedded release version through update checks, daemon status, and MCP metadata; installer replacement stages inside the target directory with the prior binary still live until the final rename; release notes and MCP gamma docs now describe the v3 horizon split correctly.

### Changed

- `make release-binaries` stamps release artifacts with the tag commit timestamp instead of wall-clock build time, making rebuilt binaries deterministic on the same Go/toolchain pair.
- `make release` now builds and signs release artifacts before pushing the public binary tag. A build/signing failure can leave only a local tag, which the target removes automatically before exiting.
- GitHub release notes now append the changelog entry without duplicating the `### What's new` section already promoted into the release header.
- README and SECURITY wording now describe the v1 stable support/read-only policy instead of the old pre-1.0 policy.

### Fixed

- `ibkr quote SYM YYMMDD C|P STRIKE` now routes through the daemon's option quote path, resolves the option contract, subscribes to the option market-data line, and returns bid/ask/last/prev-close/IV fields when IBKR delivers them within the snapshot timeout.
- `ibkr quote ... --watch` for option-shaped arguments now fails before dialing the daemon with `option streaming is not supported yet`, rather than streaming a made-up stock symbol.
- `cmd/ibkr` now uses Go module BuildInfo as the effective runtime version for `ibkr update`, daemon startup, MCP server metadata, and daemon version-skew warnings. This fixes `go install github.com/osauer/ibkr/cmd/ibkr@vX.Y.Z` binaries reporting the right version in `ibkr version` but still behaving like `dev` elsewhere.
- The self-updater no longer moves the live binary out of the way before it knows the replacement can be renamed into the install directory. It copies the verified binary into the destination directory first, hard-links the prior binary to `.bak`, then performs one same-filesystem atomic rename.
- MCP `ibkr_gamma` / `ibkr_regime` tool descriptions and the regime gamma notes now name `bs-gamma-profile-v3-stickymoneyness-0dte-split` and the `zero_gamma_0dte` / `zero_gamma_1_7` / `zero_gamma_term` fields instead of stale v2 near/term wording.
- Claude Code release notes now use the same plugin install command as the README: `/plugin install ibkr@ibkr`.

### Security

- Default `pkg/ibkr` builds now hard-fail all order-writing methods with `ErrTradingDisabled`. The daemon already refused order RPCs; this patch closes the separate public Go-library path so the published module matches the read-only v1 promise.

## v1.0.0 — 2026-05-23 22:19 CEST

### What's new

- **Signed release artifacts.** Every v1.0+ release ships `SHA256SUMS.asc` — a PGP detached signature over `SHA256SUMS`, produced by the maintainer's Ed25519 key (fingerprint `D984 26D4 8FED 85EF A339  0469 4D92 2A4F 922B 7D7D`). `ibkr update` refuses any release that does not publish the signature, and any release whose signature does not verify against the public key embedded in every shipped binary. Trust chain no longer depends solely on GitHub TLS + account security — an attacker with write access to the release page cannot produce a signature without the maintainer's private key. Manual-verification steps live in [SECURITY.md → Release integrity](SECURITY.md#release-integrity-v100); the bootstrap installer (`install.sh`) verifies best-effort when `gpg` is on PATH.
- Dealer-gamma methodology refresh (v3). The horizon split now isolates **0DTE / 1-7 / >7 DTE** instead of lumping 0DTE in with the rest of the weeklies — 0DTE is ~59% of SPX volume per Cboe 2025 data, and dealer hedging behaves materially differently there. The `|Γ|·OI` magnitude reading is now a real number (the prior aggregator silently returned $0 over thousands of legs when the gateway's Greeks tick raced behind IV) and is promoted to a co-primary signal alongside the signed γ-zero in both `ibkr gamma` and the `ibkr regime` gamma row. `--explain` carries a citations block (Perfiliev, Derman/Daglish-Hull-Suo, SqueezeMetrics, Cboe) and a one-paragraph note on the SPY+SPX scaling convention. **Action required:** the method token bumped to `bs-gamma-profile-v3-stickymoneyness-0dte-split`; all pre-v1 cached gamma snapshots invalidate on first daemon boot. Next regime call during market hours triggers a fresh compute.
- CLI hero and `--explain` are unified across `ibkr gamma` and `ibkr regime`. Both commands open with title · timestamp / anchor quote / status line and stop dumping methodology metadata at the user by default. `ibkr gamma --explain` matches the regime command and surfaces the per-bucket horizon breakdown, citations, scaling note, and sign-convention disclosure. Regime's gamma row renames to `γ-zero (SPY+SPX)` when scope is combined, drops the misleading SPY-spot prefix on combined rows, and no longer prints `|Γ|·OI 0.0bn` when no magnitude is available. `ibkr chain SPY --expiry <date>` gains an OI column per leg (calls + puts).
- MCP/JSON wire is at full parity with `--explain`. The `ibkr_gamma` tool gains a `scope: "spy" | "spx" | "spy+spx"` param matching the CLI's `--only`. `ibkr_regime` now returns a top-level `composite: {verdict, green_count, yellow_count, red_count, ranked_count, unranked_count}`, per-indicator `streak` (band / sessions / since), and per-scalar `*_quality` (freshness class / confidence / source). The combined gamma envelope carries `spot_anchor: "SPY"` to signal which top-level fields are SPY-anchored shallow copies vs truly combined. Off-hours: the daemon never recomputes when markets are closed; it serves the persisted snapshot with a `cache_stale_off_hours` warning when more than 24h old.

### Changed

- **Breaking (Go library):** `rpc.GammaZeroComputed.Method` is now `bs-gamma-profile-v3-stickymoneyness-0dte-split` (was `perfiliev-bs-sweep-v2-stickymoneyness`). The cache method-token gate invalidates v2 snapshots on load; first call after install pays one compute. Wire consumers that pin on the method string for assertions must update.
- `ibkr gamma`: default hero cut by roughly one-third. Skew model, method token, source, compute duration, derived-IV count, leg count, scope, and per-bucket horizon detail moved under `--explain`. Default view shows hero / regime line / per-index compact row / magnitude / warnings only.
- `ibkr gamma`: signed γ-zero disclosure rewritten. The 2017 SqueezeMetrics "dealers long calls, short puts" convention is now flagged as materially deprecated by the literature since 2022 (SqueezeMetrics DDOI, SpotGamma TRACE, Glassnode taker-flow GEX) — treat the signed level as a regime hint and the magnitude as the more robust read.
- `ibkr regime`: gamma row's value cell drops the redundant `spot X.XX · ` prefix on combined scope (the SPY anchor quote on the header line already shows the spot). The note column shortens from 91 chars to `dealer long-γ · stabilizing`; the long-form explanation lives under `--explain`.
- `ibkr regime`: `--explain` block streak markers and per-scalar quality tags now match exactly what `--json` and MCP return — no CLI-only surface for these fields.
- `gamma_combine`: warnings on a combined `SPY+SPX` envelope are now the de-duped union of the SPY and SPX warnings, not SPY's alone. The combined `Profile` field is set to `nil` (with a `combined_profile_grid_mismatch` warning) when SPY and SPX sweep grids differ — which they always do in production due to the ~10× price ratio. Consumers wanting the per-underlying profile read from `per_index["SPY"].profile` / `per_index["SPX"].profile`.

### Added

- `rpc.GammaZeroComputed.ZeroGamma0DTE` / `ZeroGamma1to7` / `ZeroGammaTerm` (and `Profile0DTE` / `Profile1to7` / `ProfileTerm`, `GammaSign0DTE` / `_1to7` / `_Term`, `LegCount0DTE` / `_1to7` / `_Term`) — three-bucket horizon split replacing the v2 `≤7` / `>7` split. All fields `omitempty`. The v2 names (`ZeroGammaNear`, `ProfileNear`, `GammaSignNear`, `NearLegCount`) remain as aliases for the merged 0DTE∪1-7 bucket and are marked deprecated for removal post-1.0.
- `rpc.GammaZeroComputed.GammaTotalAbsConvention` (`"sign-agnostic"`) — labels the convention of the magnitude reading so downstream renderers can show it correctly without re-deriving.
- `rpc.GammaZeroComputed.MethodologyCitations []string` — four-entry array (Perfiliev 2022, Derman / Daglish-Hull-Suo, SqueezeMetrics 2017, Cboe 2025); rendered by `ibkr gamma --explain` and available verbatim to MCP / Go consumers.
- `rpc.GammaZeroComputed.SpotAnchor string` — set to `"SPY"` on combined scope; `""` on single-underlying scopes. Signals to wire consumers that the envelope's top-level `spot_underlying`, `zero_gamma`, `gamma_sign`, and per-bucket triples are SPY-anchored shallow copies; use `per_index["SPX"]` for SPX-scale numbers. The struct doc-comment block enumerates exactly which top-level fields are combined-and-correct vs SPY-anchored.
- `rpc.RegimeSnapshotResult.Composite` (`RegimeComposite{Verdict, GreenCount, YellowCount, RedCount, RankedCount, UnrankedCount}`) — single source of truth for the regime verdict and traffic-light tally, shared by CLI text and the wire so MCP consumers no longer need to re-derive from row-by-row state.
- MCP `ibkr_gamma` tool: optional `scope: "spy" | "spx" | "spy+spx"` request parameter (default `"spy+spx"`), matching the CLI's `--only` flag. Unknown values rejected at validation.
- MCP `ibkr_regime` tool: response now includes per-indicator `streak: {band, sessions, since}` and per-scalar `*_quality: {freshness_class, confidence, as_of, source}` fields previously CLI-only. `composite` field exposes the verdict and counts.
- `ibkr gamma --explain` flag (was regime-only). Surfaces methodology metadata, per-bucket horizon split, citations, scaling caveat, and the sign-convention disclosure.
- `ibkr chain <symbol> --expiry <date>` gains an `OI` column per side (calls + puts). Sourced from IBKR ticks 27/28 on the existing option subscription; zero extra round-trips per leg. Off-hours options books are closed; OI renders as em-dash when unavailable. JSON consumers see `call_oi` / `put_oi` on each `ChainStrike` (the fields existed in the wire schema since v0.x but were never populated).
- New shared CLI hero renderer (`internal/cli/hero.go`): single `renderCommandHero(title, timestamp, anchor, summary)` used by both `ibkr gamma` and `ibkr regime` so the look-and-feel converges across commands.

### Fixed

- `gamma_total_abs` aggregator (the `|Γ|·OI sum` magnitude) returned `$0` when the gateway's Greeks model-computation tick raced behind the IV tick — the aggregator read a leg's `gammaAtSnapshot` from the optional Greeks payload, which was zero whenever the poll loop exited on IV-first. Off-hours where the gateway's model engine is bursty, this cancelled most legs and the wire surfaced $0 over 3200+ active SPY+SPX legs. The aggregator now BS-recomputes gamma from each leg's captured IV at snapshot spot (same recipe the sweep already uses).
- Gamma cache off-hours: a daemon booted on a closed-market day (overnight / weekend) used to kick a fresh multi-minute compute against a closed gateway because the same-NY-session-key gate dropped the prior session's cache on load. The daemon now serves any persisted result on `SessionClosed` (regardless of session key) and never kicks a compute outside trading hours; results older than 24h carry a `cache_stale_off_hours` warning so renderers can flag the staleness explicitly.
- Gamma cache method-token gate: the existing gate compared the persisted envelope's `Method` against the persisted result's `Method` (always equal, since both are written together — never fired in practice) but did NOT compare against the daemon's current runtime token. A prior-era cache would survive a daemon upgrade and be served as if fresh under the new label. The gate now rejects on either mismatch.
- Gamma handler nil-job panic: when the off-hours `kickOrJoin` correctly returned `(nil, false)` (per the "never compute on closed" contract) and the caller passed a non-zero `WaitMs`, the handler panicked on `<-job.done`. The wait block now guards on a non-nil job and falls through to a Cold snapshot when there's no work to wait on.
- `ibkr regime` no longer prints `|Γ|·OI 0.0bn` on the gamma row when no crossing was found inside the sweep window — the magnitude segment is omitted entirely when `gamma_total_abs == 0`.
- `ibkr regime` gamma row label now reflects the actual scope of the underlying envelope (`SPY γ-zero` / `SPX γ-zero` / `γ-zero (SPY+SPX)`) instead of always reading `SPY γ-zero` even when the data is combined SPY+SPX. The cold / computing / error fallback (no envelope yet) now defaults to the combined label too, so the row name no longer silently flips between calls depending on whether a compute has landed.
- `ibkr gamma` in cold-cache state (no compute has run this NY session and none is in flight — the common state off-hours after a method-token bump invalidates prior caches) now prints a clear explainer with the `--force` hint and exits 0, instead of erroring out with `daemon returned status "cold" without a result payload` (exit 1).
- `ibkr gamma --force` followed by a non-force poll on a closed market: the in-flight forced compute is now visible to subsequent callers (they join the same job and see progress / ETA) instead of being told `cold` while the compute is actually running. The "never auto-kick on closed" invariant is preserved — non-force calls still do not start a new compute on a closed session.
- `ibkr chain <symbol> --expiry <date>` with a malformed expiry like `not-a-date` now fails in under a second with `chain: --expiry must be YYYY-MM-DD (got "...")`, instead of burning the full 60-second RPC deadline against a doomed strike fan-out.

### Deprecated

- `rpc.GammaZeroComputed.ZeroGammaNear` / `ProfileNear` / `GammaSignNear` / `NearLegCount` — kept as v2-compatible aliases for the merged 0DTE∪1-7 bucket. New consumers should use the v3 per-bucket fields. Removal targeted post-1.0.

### Security

- Release SHA256SUMS files are now PGP-signed by the maintainer's Ed25519 key (`D984 26D4 8FED 85EF A339  0469 4D92 2A4F 922B 7D7D`), with the public key embedded in every ibkr binary at `internal/update/release-signing-key.asc` and a fingerprint constant cross-checked at startup. `ibkr update` fails closed on missing or invalid signatures — no `--insecure` flag. See [SECURITY.md → Release integrity (v1.0.0+)](SECURITY.md#release-integrity-v100) for the trust model, manual verification commands, and rotation policy. New dependency: `github.com/ProtonMail/go-crypto`.

### Engineering notes

The 1.0 line locks down four surfaces — Go API, CLI human text, CLI `--json`, MCP — at field-level parity so downstream agents and Go consumers no longer need surface-specific shims. The combined `SPY+SPX` envelope retains its shallow-copy-of-SPY shape on the wire because a clean `CombinedGammaZeroComputed` type would have been too much surface change late in the cycle; the `spot_anchor` field and the explicit struct doc-comment list of "combined-and-correct vs SPY-anchored" fields document the convention. The signed-vs-magnitude question is treated empirically: the 2017 SqueezeMetrics convention assumed dealers long calls / short puts, and the literature has materially walked off that assumption since 2022 (DDOI, TRACE, taker-flow GEX). The release surfaces the magnitude as a co-primary read and frames the signed level as a regime hint, matching how reputable vendors talk about the same data today. Off-hours behavior is now uniform: the daemon never recomputes on a closed market and the renderer flags staleness explicitly when serving a cache more than 24h old — overnight and weekend calls no longer race a doomed compute.

## v0.32.0 — 2026-05-22 11:11 CEST

### What's new

- `ibkr gamma` calls feel responsive again. The default blocking wait dropped from 50 s to 3 s, so an in-flight compute returns a `computing N%` progress envelope within seconds instead of stalling for nearly a minute. Cached runs still return immediately. `--no-wait` is unchanged for callers that want zero blocking.
- Dealer term-gamma now reflects the horizons that actually matter. The expiry picker reaches past the next ~2 weeks of weeklies to anchor the term basket on the next monthly OPEX and next quarterly expiration, so `DTE > 7` gamma is no longer near-empty for SPY-anchored views. The `Top strikes` table picks up institutional hedges that the prior weeklies-only basket missed entirely.
- Dealer gamma now survives daemon restarts and tunes its refresh cadence to the trading-session phase. A `pkill && relaunch` cycle warm-starts from the on-disk snapshot instead of paying a 5-min cold recompute; overnight and on weekends the daemon stops kicking doomed refreshes against a closed market.

### Changed

- `ibkr gamma`: default `--wait_ms` is now 3 s (down from 50 s). Cached runs return immediately. In-flight runs come back with a `computing N%` envelope the renderer turns into a progress row, so polling sees fresh state on every call rather than burning a full wait window per iteration. `--no-wait` (`wait_ms=0`) is unchanged.
- `ibkr gamma`: per-compute expiry basket follows a fixed slot policy — front-week, front-week+1, end-of-week, next monthly OPEX, next quarterly expiration, plus a fill. Output ordering and the `YYYY-MM-DD` wire shape are unchanged; the `Leg count`, top-strikes table, and `DTE > 7` (`term`) sub-row now carry hundreds of legs in regimes where they previously carried near-zero. Single-class equity path (`selectExpirations`) only; the SPX multi-class path is unchanged.
- `ibkr gamma`: cache soft refresh is now session-aware. During RTH (09:30–16:00 ET weekdays) a cached compute refreshes ~60 min after it landed; during pre-market and post-market (04:00–09:30 ET, 16:00–20:00 ET weekdays) it refreshes ~30 min; outside those windows (overnight + weekends) it does not refresh at all and continues to serve the last successful snapshot until the NY-midnight session-key boundary rolls. Crossing a session boundary (e.g. pre-market → RTH at 09:30 ET) ages out the cached value on the next call so callers right after the open see a fresh RTH read rather than the pre-market profile carried into the new window.

### Added

- Gamma cache persists across daemon restarts. The most recent successful compute for each scope (`spy+spx`, `spy`, `spx`) is written to `~/.cache/ibkr/gamma-zero/gamma-zero-<scope>.json` (atomic temp + rename, pretty JSON) on success and reloaded on daemon startup. Cold-cache gates check schema version, NY session key, scope name, and methodology token independently — a mismatch on any gate falls back to a fresh compute rather than serving stale state across schema or session boundaries. The three scope files are written and gated independently; no cross-scope poisoning.
- `rpc.ClassifySession(now time.Time) rpc.SessionClass` — four-way classifier returning `SessionClosed` / `SessionPre` / `SessionRTH` / `SessionPost`, source of truth for the new session-aware cache cadence and reusable by other components that need to branch on the U.S. equity-options session phase. Fail-open to `SessionRTH` under missing tzdata, mirroring `IsOptionRTH`.

### Engineering notes

The pre-this-release single-slot cache keyed only by NY session date would, once persistence landed, have surfaced a `--only=spy` result to a combined caller — fixed by carrying one slot per scope from day one of persistence; `gamma-zero-spy+spx.json` / `-spy.json` / `-spx.json` are written and gated independently. The session-aware soft TTL replaces a constant 5-min window that was both noisy intraday (refreshing more often than dealer positioning actually shifts) and wasteful overnight (kicking 5-min recomputes against a market that won't produce fresh quotes). The expiry-picker change is scoped to the equity single-class path (`selectExpirations`); the SPX multi-class path (`selectSPXExpirationsClassed`) is handled separately, and strike-window / skew-weighting / multi-cross detection / cache-key refactor remain explicitly out of scope here, gated on live measurement of this release's basket.

## v0.31.0 — 2026-05-21 22:12 CEST

### What's new

- `ibkr gamma` now covers SPY **and** SPX by default. The headline is a `Regime` line classifying whether the two indices agree (both long-γ / both short-γ / both flipping) or `DISAGREEMENT` — the actionable case where one book is stabilising while the other amplifies (institutional/retail divergence). The per-index breakdown (SPY γ-zero · SPX γ-zero, each with near/term sub-rows) is the primary decision surface. The top-strikes table gains an `INDEX` column in combined scope.
- **Entitlement-graceful fallback:** accounts without CBOE OPRA see the same combined command degrade cleanly to SPY-only with a one-line `⚠ SPX skipped — entitlement missing (IBKR error 354). Showing SPY only.` banner above the headline (exit 0). Partial cases — one SPX trading class lands, the other 354s — surface in the JSON envelope's `partial_classes` map. No reconfigure needed.
- New `--only=spy` (bit-for-bit pre-coverage-arc SPY-only output, fast path) and `--only=spx` (SPX-only; errors out if SPX is unreachable rather than degrading). MCP `ibkr_gamma` tool gains the same `scope` argument. `ibkr gamma` with no flag defaults to combined.

### Changed

- `ibkr gamma`: default scope is now combined SPY+SPX; the renderer header reads `Dealer Zero-Gamma (SPY + SPX)`, the headline is a `Regime` row, and per-index detail prints under `Per-index:`. SPY-only consumers wanting the pre-coverage-arc layout pass `--only=spy`.
- `ibkr gamma`: `Source` row now reads `computed from IBKR SPY+SPX option chains` in combined scope; single-underlying scopes interpolate the actual symbol.
- `ibkr regime`: indicator 4 (dealer zero-gamma) is now sourced from the combined compute; the regime row's headline figures still reflect the SPY-anchored view for back-compat, but the per-index detail is reachable via `ibkr gamma --json`.
- MCP `ibkr_gamma`: tool description rewritten to cover combined scope, per-index breakdown, scope flag, entitlement-graceful fallback, partial-class state, and the regime-agreement classifier. Argument list gains `scope` (one of `spy` / `spx` / `spy+spx`).
- AM-settled SPX-class monthlies now respect their 09:30 ET settlement instant in DTE filtering; previously the unified 16:00 ET cutoff over-stated their time-to-expiry by ~6.5 hours on the third Friday morning, inflating their gamma contribution.

### Added

- `rpc.GammaZeroSPXParams` gains a `scope` string field (`"spy"` / `"spx"` / `"spy+spx"` / empty → combined default).
- `rpc.GammaZeroComputed` gains `scope`, `per_index` (map keyed by underlying), `partial_classes` (per-class entitlement gaps), and `regime_agreement` fields. All `omitempty`. The single-underlying `per_index` entries are fully-formed `GammaZeroComputed` payloads so consumers can recurse using the same schema.
- `rpc.StrikeConcentration` gains `underlying` and `trading_class` fields so combined-scope `top_strikes` rows are self-describing.
- New `Connector.FetchOptionExpiryStrikesClassed(symbol, timeout)` Go method returning `map[string][]ExpiryClassedStrikes` — the per-(date, trading-class) strike grid, used by the SPX-aware enumeration to keep SPX-class AM monthlies and SPXW-class PM weeklies separated on third-Friday dates.
- **Breaking (Go library):** `optionContractKey` (the on-disk and in-memory option-cache key) now includes the trading class as a second field: `symbol|class|expiry|strike|right`. `IsOptionContractCached` and `SubscribeOption` gain a `tradingClass` argument; empty normalises to `symbol` so SPY-shaped callers pass through unchanged.
- On-disk option-contract cache schema bumped to v3. v2 files (no trading class in keys) are read transparently: keys are migrated to the v3 empty-class shape (`SYMBOL||EXPIRY|STRIKE|RIGHT`) on load; the next prewarm overwrites them with class-qualified keys.
- `make smoke` honours `SPX_EXPECTED_REACHABLE` (default `1` in this repo): when set, an SPX-skipped banner during the new `--only=spx` smoke step fails the run rather than passing silently — guards against unnoticed SPX regression on accounts that legitimately have CBOE OPRA entitlement.

### Fixed

- SPX vs SPXW collision in the option-contract cache: a third-Friday SPX-class AM contract and the SPXW-class PM contract at the same strike share `(symbol, expiry, strike, right)`. The pre-v3 key shape silently overwrote one with the other in the in-memory cache and persisted file; v3 keys include trading class so both contracts round-trip without collision. Affects SPX gamma compute correctness on third-Friday dates.
- `dteYears` (option time-to-expiry helper) used 16:00 ET as the unified expiration instant. SPX-class monthlies cash-settle at 09:30 ET; the helper now branches on trading class and uses the correct settlement instant per class, eliminating a ~6.5-hour TTE over-statement on third-Friday morning runs.

### Engineering notes

The combined sweep aggregation prototyped during the coverage arc was dropped before release. The spot² scaling (SPX/SPY per-contract dollar gamma ≈ 100×) makes SPX 75-80% of the combined dollar magnitude in normal regimes, so a fused "combined γ-zero spot X%" was indistinguishable from SPX-only with epsilon SPY noise. The release exposes the `regime_agreement` classifier instead — derived from per-index sweep signs, surfacing the decoupling case directly. The 20-day SPY/SPX price-correlation gate prototyped alongside was also cut: prices stay > 0.99 correlated essentially always while gamma regimes can decouple, so the gate would never fire on the case it was meant to catch.

## v0.30.3 — 2026-05-21 18:24 CEST

### What's new

- `ibkr gamma` text output is easier to read. Dollar gamma values now render as `$9.65B` / `$547.37M` / `$640k` instead of scientific notation (`9.65e+09`). The top-strikes table gains a `NOTIONAL` column (`OI × strike × 100`) between `|GEX|` and `OI`. A `Top strike` line names what share of total |Γ|·OI is parked at the single largest strike, and a `Scope` line spells out the underlying / strike width / expiration count so the absolute magnitudes can't be misread against an SPX-inclusive vendor number. When the swept profile produces no γ-zero crossing the absolute window (e.g. `$627.74–$849.30`) is printed instead of the vaguer "well above/below spot." On the third Friday of the month a one-line `Calendar` row notes that monthly OPEX is today.
- `ibkr gamma --json` gains three additive fields: `top_concentration_pct`, `sweep_low_abs`, `sweep_high_abs`. Existing JSON consumers see no breakage — all three are `omitempty`, the wire schema and methodology token (`perfiliev-bs-sweep-v2-stickymoneyness`) are unchanged.

### Changed

- `ibkr gamma`: dealer GEX magnitudes (`|Γ|·OI sum` and the per-strike `|GEX|` column) render in `$X.XXB` / `$X.XXM` / `$XXXk` form with an explicit `per 1% move` unit, replacing scientific notation. Per-strike notionals (`OI × strike × 100`) appear in a new `NOTIONAL` column.
- `ibkr gamma`: γ-zero distance from spot is now signed from the perspective of γ-zero (`γ-zero $720.50 (−2.9% from spot)`) rather than from the perspective of spot (`spot +2.9%`). Same magnitude, sign flipped to match how the row reads aloud.
- `ibkr gamma`: the no-crossing line names the absolute sweep window (`γ-zero outside swept range $627.74–$849.30`) instead of the qualitative "γ-zero well above/below spot." The `±N% sweep` figure is now derived from the actual `Params.SweepRangePct` rather than hardcoded.
- `ibkr gamma`: new one-line rows — `Top strike  N% of total |GEX| (724P 2026-05-22)` and `Scope       SPY only · ±10% strikes · 6 expirations`. On the third Friday of the month a `Calendar  monthly OPEX today — front-week reading is distorted by expiring contracts` row prints above the warnings block.

### Added

- `rpc.GammaZeroComputed` gains three additive JSON fields (all `omitempty`): `top_concentration_pct` (top strike's share of total |Γ|·OI), `sweep_low_abs`, `sweep_high_abs` (absolute spot bounds of the sweep window in dollars). Surfaced so renderers and downstream consumers don't have to re-derive `spot × (1 ± SweepRangePct)` or `TopStrikes[0].AbsGEX / GammaTotalAbs`.

## v0.30.2 — 2026-05-21 15:03 CEST

### What's new

- Internals-only refactor release. No CLI, MCP, or wire-format changes; `ibkr regime`, `ibkr chain`, `ibkr gamma`, and every other command render identical output to v0.30.1. Skippable for CLI/MCP users; relevant only for anyone importing `internal/daemon` or reading the source.

### Changed

- `internal/daemon` source layout reorganized — no API, no behaviour change. The 2,644-LOC `handlers.go` is now split into `handlers.go` (account / positions / quote / scan / status / breadth), `chain.go` (chain expiries + fetch), `gamma_handler.go` (gamma-zero RPC wrapper), and `snapshot.go` (shared brief-snapshot helpers); `regime.go`'s `populateStreaks` is replaced by a registry loop over per-indicator structs in the new `regime_indicators.go`. Affects readers of the source tree only — the daemon is `internal/`, so no Go importer outside this module is impacted.

### Engineering notes

- `internal/daemon/handlers.go` split from 2,644 LOC into focused files: `chain.go` (~568 LOC — `handleChainExpiries`, `handleChainFetch`, and the expiry/strike/IV helpers only they use), `gamma_handler.go` (~113 LOC — the `handleGammaZeroSPX` RPC wrapper; the compute layer in `gamma_zero_compute.go` et al. is untouched), and `snapshot.go` (~241 LOC — shared `briefSnapshot*` helpers used by chain, gamma compute, regime, and positions). `handlers.go` is now ~1,757 LOC carrying account, positions, quote streaming, scan, status/history, and breadth. `classifyBreadthState`, `normalizeExpiry`, and `daysUntil` stay in `handlers.go` (they have callers outside the moved clusters). Pure code motion.
- `populateStreaks` in `internal/daemon/regime.go` (909 → 854 LOC) replaced with a `streakIndicator`-registry loop over 5 zero-state structs (one per indicator) implementing `key()` / `bandAndValue()` / `attachStreak()`, registered in the new `regime_indicators.go` (~130 LOC). Gate conditions preserved byte-for-byte — `vix_term`, `hyg_spy`, `usdjpy` accept `OK || Stale`; `gamma_zero` requires `Status == OK && Envelope.Result != nil` (Stale not accepted); `breadth` requires `(OK || Stale) && Envelope.State == Ready`. Classifiers (`classifyVIXTermBand` and friends in `regime_streaks.go`), the streak-key constants, the fetchers, `runRegimeFanout`, `handleRegimeSnapshot`, and the CLI renderer are all untouched.

## v0.30.1 — 2026-05-21 12:30 CEST

### What's new

- `ibkr status` now surfaces the daemon's startup pre-warms on the FIRST call after a restart. Previously a status call landing in the brief window between gateway handshake and the prewarm goroutines being scheduled returned `Connected: true` with no `Background:` row, even though gamma-zero, regime-prewarm, and (when needed) breadth-spx work was about to start a few milliseconds later. The second status call seconds later showed them. The race window is closed; one call is enough.
- Breadth (SPX 50-DMA / 200-DMA / new highs–lows) now catches up on morning startup when the cached snapshot was taken before yesterday's 16:00 ET close. Previously a daemon restart cluster across yesterday's 16:35 ET tick would leave a partial pre-close snapshot in cache; the scheduler then sat on it until today's 16:35 ET because it compared only the snapshot's NY session-key (which matched yesterday) without checking whether the snapshot was actually from before yesterday's close. Worst case was ~10 hours of stale partial-day data on a normal weekday morning startup. Weekends roll back correctly: a Friday-close snapshot examined Monday morning still does not trigger a spurious refresh.

### Changed

- `ibkr status` reports `Connected: true` once the daemon's post-connect initialization completes, not at the instant of TWS handshake. The shift is normally ~50–100 ms — invisible during a healthy startup — but the new semantic guarantees that any `Connected: true` response also carries the full set of in-flight background tasks. Previously, a status call landing in the gap between the connection read-loop flipping `c.ready=true` and `postConnectSetup` finishing its synchronous sentinel-setting reported `Connected: true` with an empty `Background:` row.

### Fixed

- `ibkr status` BackgroundTasks list is now coherent with the daemon's connect-complete edge: `regime-prewarm`, `gamma-zero`, and `breadth-spx` (when a bootstrap refresh will fire) all appear before the first status call returns `Connected: true`. The sentinels are now set on the launching goroutine (not inside the spawned worker) and a `postConnectSetupDone` barrier gates the `Connected` field so a status poll arriving within the connection-establish window waits for full initialization rather than reading partial state.
- Breadth scheduler's startup catch-up now triggers when `snap.AsOf` predates the most recent past weekday 16:35 ET tick, regardless of whether the snapshot's NY session-key matches "yesterday." Closes the partial-snapshot stale window described above.
- Breadth scheduler distinguishes transport errors from below-threshold coverage in its retry policy. A `Refresh` that errors (gateway down, bulk-connector not yet ready, ctx-cancel upstream) now backs off 30 s and retries, instead of incrementing the below-threshold counter and waiting 12 min between attempts. Worst-case prior behavior was 15 × 12 min = 3 hours of silent retry storms after a startup-time hiccup before falling through to the daily cadence.

### Added

- `Engine.MarkPendingBootstrap()` in `internal/breadth/spx`: pre-sets the breadth engine's in-flight flag iff `shouldRefreshOnStartup` would fire against the current snapshot + clock. Called from `postConnectSetup` immediately before `go e.Run(ctx)` so `ibkr status` reflects an imminent bootstrap refresh without waiting for the goroutine to be scheduled. No-op when no bootstrap will fire, so the flag never sticks.

### Engineering notes

All three bugs trace back to the same shape: a sentinel or observable that the launching goroutine sets only after the spawned worker has executed its first lines. The daemon's `postConnectSetup` flips the connector's `IsReady` true at the start of the function, but `regimePrewarming.Store(true)` was inside `prewarmRegimeSymbols`, `c.current` was assigned inside the prewarmZeroGamma goroutine's `kickOrJoin` call, and `engine.refreshing` was set inside `Refresh`. The fix in each case is to set the observable state synchronously on the launching goroutine — for gamma, the existing `spawnJob`/`startLocked` split in `gamma_zero_cache.go` already separates "create the placeholder under cache mutex" from "run the compute on a fresh goroutine," so a straight synchronous `kickOrJoin` call works without changing the compute's lifetime. Breadth needs the new `MarkPendingBootstrap` helper because the bootstrap decision lives entirely inside the scheduler's `Run` loop and we have to mirror the predicate from the launcher. The third bug (scheduler retry conflation) was found by the reviewer during the design pass; it has the same conceptual shape as Bug 1 ("startup-time transient state is misclassified") but a different consequence (12-min back-off storm instead of UI gap).

## v0.30.0 — 2026-05-21 11:29 CEST

### What's new

- `ibkr gamma` now lands a real result off-hours. The pre-market dealer zero-gamma compute previously aborted with `low_coverage` (≈1% legs landed); after this release the typical pre-market run lands 85–90% of legs and produces a usable γ-zero signal. Methodology and result envelope are unchanged. RTH behavior is unchanged.
- `ibkr chain SYM` and `ibkr chain SYM --expiry YYYY-MM-DD` now print a one-line yellow disclosure when the U.S. equity-option session is closed: "Options markets closed · IV is model-computed by IBKR from prior-session prices; bid/ask resume 09:30 ET". Suppressed during RTH; the existing dim "IV is delivered as a model-computation tick" caption stays put either way.

### Changed

- Dealer γ-zero compute now runs the worker fan-out under the daemon's default `MarketDataType` (frozen-aware). The v0.28-era switch to `MarketDataType=1` (live) was suppressing the OPTION_COMPUTATION model ticks pre-market and is reverted.
- Dealer γ-zero leg fetcher no longer gates leg acceptance on open-interest delivery. Per-strike OI is genuinely sparse off-hours — even IBKR's own TWS UI shows OI only on actively-traded strikes — and the prior hard gate dropped legs that had real model-tick IV but no OI tick. OI is now read opportunistically and a missing tick yields `oi=0` on that leg (contribution to dealer GEX is zero either way; the strike still enriches the IV surface for skew fitting).

### Added

- `rpc.IsOptionRTH(now time.Time) bool` — clock-based helper (weekdays 09:30–16:00 ET, fail-open if `America/New_York` is unavailable). Used by `ibkr chain` renderers to gate the off-hours disclosure; preferred over `rpc.IsLiveDataType` for option-context surfaces because the SPY-style ETF can stay `data_type=live` via extended-hours ARCA quoting while CBOE options are closed.

### Fixed

- `Connector.UnsubscribeMarketData` now releases the rate-limiter's market-data slot for every subscribed reqID regardless of whether a price/size tick was ever observed. The prior `&& sub.Observed` guard skipped `CancelMarketData` (and therefore `releaseMarketDataSlot`) for OPT subscriptions that received only OPTION_COMPUTATION (msg 21) model ticks — `Observed` is set by `handleTickPrice` / `handleTickSize` but not by `handleOptionComputation`. Off-hours, every option-chain fan-out leg leaked one slot in `rateLimiter.marketDataSubs`; the 100-slot semaphore filled in ~2 min, the rate limiter recorded 5 consecutive errors, the circuit breaker opened, and the dealer γ-zero compute aborted with `low_coverage`. With the guard removed the cancel fires unconditionally on a connected wire, slots are recycled, and the fan-out can complete.

### Engineering notes

This release closes the off-hours dealer-γ regression that had survived several rounds of fixes through v0.28 and v0.29. The previous attempts (lower coverage threshold, longer per-leg budget, bulk prewarm, hold-underlying lifetime, BS-IV fallback solver) all addressed real adjacent issues but didn't reach the slot-leak root cause — the rate-limiter side never showed up in `gamma.abort` logs because the cascade surfaced as `throttled` or `low_coverage` downstream. Diagnostic instrumentation in this cycle's debugging branch printed the failing rate-limit path (`mdsubs_cap_100`) and the slot count at trip time (`100/100`), which immediately pointed at the `sub.Observed` guard. The clock-based off-hours banner is a side-effect of the same investigation: `rpc.IsLiveDataType` was not a sufficient signal for option-market-closed because SPY's underlying stays `live` on ARCA extended hours.

## v0.29.0 — 2026-05-20 23:00 CEST

### What's new

- `ibkr regime` gamma no longer aborts at "23 of 1632 legs" during US market hours. The daemon now bulk-resolves the option chain via a partial-contract `reqContractDetails` per expiration (6 round-trips instead of ~1600), persists option ConIDs across restarts, and filters out non-listed strikes before fan-out.
- `ibkr regime` default layout drops `day N` streaks, `est NNNs` clocks, and parenthetical reason restatements for a cleaner scan. A column header row keys the five columns (state · indicator · value · band · note). Pass `--explain` for the full provenance + methodology view.
- Daemon idle timeout extended from 5 min to 15 min so a pause between calls no longer discards the in-memory gamma + option-contract caches. Override via `[daemon] idle_timeout = "30m"` in `~/.config/ibkr/config.toml`.

### Added

- `Connector.PrewarmOptionChain` bulk-resolves an option chain by issuing one partial-Contract `reqContractDetails` per expiration (no Strike/Right). The gateway streams every listed (Strike, Right) combination back in one burst; the resolved ConIDs populate the in-memory option contract cache. Used internally by the gamma compute before the worker fan-out; callers fanning out many option subscribes can invoke directly to skip the per-leg resolution tax.
- INFO logging across the gamma compute path: `gamma.kickoff`, `gamma.jobs`, `gamma.prewarm` (per-expiry + summary), `gamma.filter`, `gamma.fanout.done`, `gamma.done`, and `gamma.abort` with reason attribution. Makes failure diagnosis self-contained from `daemon.log`.
- Option contract persistence in `~/.cache/ibkr/contracts.json` (file schema bumped to v2 with an `options` map alongside the existing `contracts`). Entries are GC'd at save time once their `Expiry` is in the past, so the file stabilises at a few thousand live-contract rows.
- `RetryOfErrorAt` / `RetryOfErrorSummary` on the gamma RPC envelope. When the in-flight compute is a retry of a recently-failed run (within `gammaErrorRetryTTL`), the renderer surfaces `computing · retry of <summary> at HH:MM:SS` instead of silently dropping the prior error context across the 60-second cooldown boundary.
- `Connector.SnapshotOptionContracts`, `Connector.SeedOptionContracts`, `Connector.IsOptionContractCached` for daemons and callers that need to drive the option-contract cache directly.
- `ContractDetailsLite` now carries `SecType`, `Expiry`, `Strike`, `Right` (omit-empty for non-OPT entries). Required to key bulk-resolved option entries by their OPRA-style tuple.

### Changed

- Daemon default `idle_timeout`: `5m` → `15m`. Combines with the new disk-persisted option contract cache to make brief pauses essentially free.
- Gamma `MinLegCoverageFraction`: `0.5` → `0.2`. The IBKR gateway's OPT model-tick delivery during RTH is bursty; 20-40% leg coverage is typical, not a degraded run. The previous 50% threshold discarded usable results and forced the 60-second retry cooldown to fire repeatedly, leaving the dashboard "computing" for 5-10 minutes per session.
- `ibkr regime` default rows trimmed: header row added; per-row `day N` streak markers, `est NNNs` clock suffixes, and parenthetical reason restatements removed. All four are still surfaced under `--explain`.
- Help text for `ibkr regime` tightened: the `--log` description collapsed from a 300-character paragraph to a one-liner; methodology prose moved into `--explain`.

### Engineering notes

The 23/1632 abort pattern had three compounding causes: (a) per-leg `reqContractDetails` ran into IBKR's per-account rate limit under burst, (b) the 5-min idle timeout discarded the in-memory option contract cache between user sessions, and (c) the compute path had zero observability so even the diagnosis was hard. v0.29.0 addresses all three: bulk resolution sidesteps the rate limit, disk persistence survives restarts, and INFO logs at `gamma.*` make diagnosis trivial. The `MinLegCoverageFraction` drop to 0.2 is the only behavior change that affects ranking — runs that previously failed are now persisted, giving the dashboard a real γ-zero number instead of repeated "computing" placeholders.

## v0.28.2 — 2026-05-20 18:45 CEST

### What's new

- `Ctrl+C` and the OS "Quit" action now actually terminate the `ibkr daemon` and `ibkr mcp` processes. Previously both ignored SIGTERM/SIGINT and required Force Quit (SIGKILL); now they shut down within a few seconds.

### Fixed

- `ibkr daemon` process now exits on SIGTERM/SIGINT instead of hanging until SIGKILL. `pkill ibkr`, Activity Monitor → Quit, and shell-driven shutdown all work without escalating to Force Quit. Graceful shutdown completes within ~4 s on a connected daemon.
- `ibkr mcp` process now exits on SIGTERM/SIGINT instead of hanging until SIGKILL. Killing the MCP host (e.g. Claude Desktop quitting and orphaning the MCP child) no longer leaves a zombie process holding the daemon connection open.

## v0.28.1 — 2026-05-20 18:11 CEST

### What's new

- Pre-market and weekend `ibkr gamma` finishes roughly 3× faster — wall-clock drops from ~20 min to ~6 min on a typical SPY chain. RTH timing is unchanged. The γ-zero level, methodology, and result envelope are unchanged.

### Changed

- Per-leg poll budget in the dealer γ-zero compute shrunk from 5 s to 1.5 s. The prior 5 s was waste on the pre-market path where the gateway's option-model engine never pushes a tick and every leg burned the full budget before falling through to the BS-IV fallback solve; 1.5 s remains 3× the typical-arrival headroom for live RTH model ticks.

### Fixed

- Option subscriptions that hit a terminal gateway error (200 "no security definition", 320/321/322 update-encoding failures, 354 "not subscribed", 10197 "competing live session") now abort their pollers immediately instead of running out the per-leg deadline. The gamma compute previously wasted up to 5 s per "ghost strike" — chain-dedupe entries that don't exist as listed contracts on every expiry — before the fan-out could move on. Combined with the budget shrink above, pre-market wall-clock on a chain with many ghost strikes drops by an additional margin.

## v0.28.0 — 2026-05-20 15:46 CEST

### What's new

- The dealer γ-zero compute now reprices each leg's implied vol at the
  scenario-spot's moneyness via a per-expiry skew curve, instead of
  holding the snapshot IV fixed across the sweep. Expect the headline
  γ-zero level to shift ~30-80 SPX points and track SpotGamma's free
  Friday-recap posts materially better. The methodology token bumps
  from `perfiliev-bs-sweep-v1` to `perfiliev-bs-sweep-v2-stickymoneyness`.
- `ibkr breadth` now reports the 200-day reading alongside the 50-day
  reading and counts how many S&P 500 names are at fresh 52-week
  highs vs lows today. The narrow-rally pattern — SPX at highs with
  almost nothing making new highs underneath it — is now visible at
  a glance.
- `ibkr regime` now shows how many consecutive sessions each indicator
  has been in its current band — "(yellow · day 3)" reads inline with
  the row, so a single snapshot tells you whether today's flip is
  day 1 of a stress event or day 5.
- `ibkr gamma` now reports separate γ-zero readings for the near
  bucket (DTE ≤ 7 days) and the term bucket (DTE > 7), alongside the
  combined headline. When the two readings disagree the regime row
  flags it inline.
- Use `ibkr regime --log <path>` to append today's snapshot as a single
  JSONL line — one object per invocation, top-level keys
  `{timestamp, regime}`. Plain append-only file; `jq` and pandas both
  read it. Useful for the 4-week SpotGamma cross-check the spec
  describes (run from cron each weekday after close, analyse later).

### Added

- Sticky-moneyness skew model on the gamma envelope: fits a quadratic
  in `m = ln(K/S)` per expiry, clamps evaluations to the observed
  moneyness range. `SkewModel = "sticky-moneyness-v1"` names the
  fitted model on the wire; `SkewFitQuality` carries per-expiry
  `{points, r_squared, range}` diagnostics. Expiries that fail to fit
  fall back to sticky-IV individually and surface as
  `skew_fallback:YYYYMMDD` warnings.
- Near vs term split on the gamma envelope: `ZeroGammaNear`,
  `ProfileNear`, `GammaSignNear`, `NearLegCount` (DTE ≤ 7); symmetric
  term fields. The regime gamma row carries a `HorizonAgreement`
  string (`both_above` / `both_below` / `diverge` / `near_only` /
  `term_only`) so a consumer can detect the high-information case
  where near and term γ-zero straddle spot.
- `StreakInfo` field on every regime row (VIX/VIX3M, HYG/SPY, USD/JPY,
  gamma, breadth): `{band, sessions, since}` counting consecutive
  trading sessions in the current band. Persisted across daemon
  restarts at `$XDG_CACHE_HOME/ibkr/regime-streaks.json`.
  Computing/unavailable/error states freeze the counter rather than
  reset it.
- Add `BreadthSPXResult.PctAbove200DMA` (% above 200-day SMA), plus
  `NewHighsToday`, `NewLowsToday`, and `NetNewHighsPct` for the
  rolling 252-bar new-highs/lows count. `BreadthDailyValue` carries
  all four numbers per history point so the trailing series renders
  cleanly. `RegimeBreadth` echoes the same fields onto the regime
  row.
- Add `ibkr regime --log <path>` for the calibration-ritual JSONL
  append. Each invocation appends one JSON object on its own line.
  No `--replay` subcommand: ship `--log` first, decide the right
  extraction shape after the log accumulates real data.

### Changed

- The `Method` token on `GammaZeroComputed` is now
  `perfiliev-bs-sweep-v2-stickymoneyness`. Pure cutover — no
  dual-emit; SpotGamma's Friday posts are the comparator.
- The `Method` token on `BreadthSPXResult` is now
  `constituent-fanout-50/200dma+nh-v2`. The breadth refresh now pulls
  ~262 daily bars per constituent at cold-start (was ~60) so all
  three readings — 50-DMA, 200-DMA, and the rolling 252-bar
  max/min — seed from the same fetch. `Store.LoadSnapshot` now
  treats any snapshot whose `Method` differs from the current
  constant as no-cache, forcing a cold rebuild on methodology bumps.
  Without this gate, a stale v1 snapshot.json silently decoded into
  a v2 struct with the new fields zeroed and the engine published
  the phantom "0% above 50-DMA" reading as if it were real.

### Removed

- Drop `BreadthSPXResult.Value` and `BreadthDailyValue.Value`. The
  field's renamed equivalent `PctAbove50DMA` carries the same number
  with a more honest name now that the two-window reading needs
  disambiguation. Consumers reading `Value` must migrate.

### Engineering notes

Skew curve: quadratic in `m = ln(K/S)`, fit per expiry via Cramer's
rule; calls and puts pool into one fit (put-call parity doubles
sample size). Near/term boundary hardcoded at 7 DTE. Cutover revert
criterion: if 4-week sign-agreement vs SpotGamma's Friday recap drops
below v1, roll back. Streak store is its own JSON file with version
header and atomic temp+rename, same shape as 2fbd614's contract
store but separate invalidation. Breadth's `WindowSet` and
`HistorySet` bump to v2; v1 caches cold-rebuild. Cold-start cost is
unchanged — IBKR's pacing limit is per-request, not per-bar.
50-DMA bands stay at 55/40 (recalibration is a separate decision);
200-DMA bands at 60/40 — StockCharts' 70/30 default would have
flagged red routinely in 2024-25 from Mag-7 concentration.

## v0.27.12 — 2026-05-20 10:33 CEST

### What's new

- `ibkr breadth` now populates on the first refresh after a fresh
  install — previously its on-disk cache could fail to converge,
  leaving every call cold for the daemon's lifetime. Berkshire B,
  Brown-Forman B, and Eversource Energy in particular were silently
  dropped from the S&P 500 breadth compute; they're now included.
- Daemon restarts no longer pay the full IBKR contract-lookup
  rate-limit cost: known stocks are loaded from a local cache and
  re-resolved only when the S&P 500 list itself has changed.
- Nothing to reinstall or reconfigure. CLI and MCP surfaces are
  unchanged.

### Added

- Persistent contract cache at `~/.cache/ibkr/contracts.json` — the
  daemon saves resolved IBKR contract identities on every successful
  lookup and reloads them at startup. The S&P 500 membership is
  hashed into the file so a reconstitution between runs prunes stale
  members at load while keeping the rest of the cache useful.
- Dedicated bulk-historical IBKR client (configurable via
  `gateway.breadth_client_id`, defaults to a second client ID) so
  the breadth refresh's ~500-name fan-out runs against its own
  rate-limit budget and no longer competes with interactive commands
  and the gamma compute for the primary connection's slots.

### Changed

- The breadth refresh now persists per-symbol daily-bar windows on
  every pass, including passes that didn't reach the 80% coverage
  threshold. Earlier behaviour discarded partial progress; now each
  refresh builds on the last, and a below-threshold pass schedules
  a retry within ~12 min instead of waiting until the next 16:35 ET
  tick. Combined with the cache above, cold-start convergence drops
  from "never" (under IBKR's per-account contract-lookup cap) to
  roughly one bootstrap pass + one retry.
- IBKR symbols with the S&P dual-class dot convention (e.g. `BRK.B`,
  `BF.B`) are translated to IBKR's wire form (`BRK B`, `BF B`) for
  every contract request, so the breadth compute includes them
  instead of failing them as "no security definition". The
  translation runs on a regex pattern so future dual-class additions
  to the S&P 500 work without a code change.

### Fixed

- Historical-data requests no longer fail with `request timeout
  after 30s` when many are in flight at once: the rate limiter's
  outer timeout is now type-aware so historical requests get a
  budget consistent with IBKR's documented 60-per-10-minute pacing.
- Slow historical token waits no longer head-of-line-block unrelated
  requests (contract-detail lookups, market-data subscribes) queued
  behind them. Each rate-limited request is now dispatched to its
  own goroutine; concurrency is bounded by the rate-limit primitives
  themselves.
- Ticker `ES` (Eversource Energy) is no longer misclassified as the
  E-mini S&P futures contract — that case was dead code that broke
  the Eversource stock for breadth without ever benefiting any
  futures caller.

### Engineering notes

Closes a long-standing convergence failure in the constituent-fanout
breadth compute: prior to this release `~/.cache/ibkr/breadth-spx/`
could remain empty indefinitely because every refresh started cold,
exhausted IBKR's per-account contract-detail bucket on the first
~50 names, and never persisted partial progress. Verified live
against TWS on 2026-05-20: first refresh after the fix landed
converged at 455/503 coverage (90.5%) and produced a stable
`ibkr breadth` reading.

## v0.27.11 — 2026-05-20 05:48 CEST

### What's new

- `ibkr regime` and `ibkr breadth` are now reliable right after the daemon
  starts up — they no longer occasionally return errors under early load.
- Nothing to reinstall or reconfigure. CLI and MCP surfaces are unchanged.
- **Breaking (Go library only):** market-data subscription methods on
  `Connection` and `Connector` now take a leading `context.Context` — see
  Changed.

### Changed

- **Breaking (Go library):** `Connection.RequestMarketData`,
  `RequestMarketDataWithContract`, `RequestMarketDataWithPrimary`, and the
  `Connector.SubscribeMarketData` / `EnsureMarketDataSubscription` helpers
  now take a leading `ctx context.Context` argument. Pass the caller's
  per-request ctx; `nil` is treated as `context.Background()` so callers
  without a deadline see no behaviour change.

### Fixed

- Per-request `ctx` deadlines on market-data subscribes now fire as
  intended. Previously the slot-acquire wait blocked on the connection's
  lifetime ctx, so caller-set timeouts were silently absorbed until the
  connection itself closed.

### Engineering notes

Lands the structural fix promised in v0.27.9, which had added
`boundedSnapshot` as an orchestrator-level defense and noted the
slot-layer fix as a follow-up. The slot semaphore's wait was blocking
on the connection's lifetime ctx, so caller-set per-request budgets
were silently absorbed and only released when the connection itself
closed.

`boundedSnapshot` is kept as defense-in-depth — its budget+1s timer
catches future regressions in any inner code that blocks past its
declared budget.

## v0.27.9 — 2026-05-19 17:45 CEST

### What's new

- `ibkr regime` no longer returns spot rows with a "fan-out exceeded
  handler deadline" error message when called while breadth is mid-cold-
  start. The per-fetcher 5–8 s budgets are now enforced at the regime
  layer (defense-in-depth; the structural fix lands in v0.27.11).
- `ibkr status` now reports `regime-prewarm` during daemon startup pre-
  warming, alongside the existing `breadth-spx` and `gamma-zero`.
- **Wire addition (library / MCP consumers):** gamma's snapshot exposes
  a new `cold` state on the wire (previously folded into `computing`).
  Treat `Status="cold"` as "no compute has run this session yet" —
  `fetchRegimeGamma` maps it to `unavailable` in the regime row.

### Added

- Gamma snapshot exposes a `cold` state on the wire
  (`GammaZeroStatusCold = "cold"`) for "no compute has run this
  session yet". Previously folded into `computing`. `fetchRegimeGamma`
  maps `cold` → `unavailable` in the regime row, mirroring breadth's
  Cold handling. The schema is ahead of need since the gamma compute
  currently auto-kicks on every call.

- Gamma compute now surfaces an error (not a warning-flagged result)
  when leg coverage drops below `MinLegCoverageFraction = 0.5`. The
  cache layer then re-attempts within the same NY trading session via
  `gammaErrorRetryTTL`, closing the v0.27.0-class poison-cache failure
  mode for gamma. Threshold is 0.5 (vs breadth's 0.8) because the
  OI-weighted gamma compute concentrates near ATM, so missing far-OTM
  legs has limited impact above 50% coverage.

- `ibkr status`'s `background_tasks` list now includes `regime-prewarm`
  during daemon startup pre-warming. Closes the gap where an autospawned
  daemon could idle-out mid-prewarm because the task was invisible to
  the idle watcher.

### Changed

- `HealthResult.BackgroundTasks` (the wire field `background_tasks`) and
  the internal `isBusy()` predicate now ride a single registered set.
  Previously two parallel switch statements that could silently drift —
  a real risk after v0.27.6 made the wire field operationally
  load-bearing for release gating.

- Regime fan-out timeout error message now names the contending task.
  Example: `"regime fan-out exceeded handler deadline (contended with
  daemon-internal task(s): breadth-spx)"` instead of v0.27.6's generic
  hedge. The named tasks reflect daemon state at the moment the
  deadline fired.

- `ibkr gamma`'s leg-coverage gate is now unit-testable via a
  `checkLegCoverage` helper. The compute's error message includes
  throttle attribution, so users see e.g. "gateway throttled X of Y
  legs" directly instead of having to combine two signals.

- `GammaZeroComputed.Warnings` doc no longer references the stale
  `"low_leg_coverage"` warning (low coverage is now surfaced as an
  error).

### Fixed

- Regime spot fetchers (`ibkr regime` fan-out) now respect their per-
  leg budgets (5–8 s) at the regime layer via a budget-bounded snapshot
  wrapper. Previously a saturated market-data slot pool absorbed the
  budgets until the orchestrator's 45 s handler ctx fired, producing
  the user-visible 45 s wait. Structural fix at the slot layer lands
  in v0.27.11.

- `release-verify.sh` step 7 (regime call-sequence drop check) also
  gates output shape under contention. v0.27.6 added the breadth-mid-
  fan-out wait; this release adds an assertion that any regime row
  whose `error_message` contains `"fan-out exceeded handler deadline"`
  blocks the release — that error message is the exact regression
  signature this release closes.

### Engineering notes

Two-part release. (1) Regime spot fetchers' per-leg budgets were being
absorbed by `acquireMarketDataSlot` blocking on the connection's
lifetime ctx rather than the caller's; the minimal-blast-radius defense
here adds a budget-bounded snapshot wrapper at the regime layer, with
the structural fix landing in v0.27.11. (2) Brings gamma's wire shape
(Cold state) and persistence guard (coverage threshold) up to par with
the breadth engine, closing the same poison-cache-from-partial-fan-out
class that v0.27.0 → v0.27.3 closed for breadth.

## v0.27.7 — 2026-05-19 16:28 CEST

### What's new

- `ibkr regime` opens with a color-coded headline — SPY spot + day's
  dollar and percent change, then VIX spot + percent change — before the
  indicator table. SPY change colors long-default (green up / red down);
  VIX is inverted (red up = vol expanding = risk-off).
- Nothing to reinstall. CLI output gains one header line.
- **Wire addition (library / MCP consumers):** `RegimeVIXTerm` now
  carries `VIXPrevClose` and `VIXChangePct`; `RegimeHYGSPYDivergence`
  now carries `SPYPrevClose`, `SPYChange`, and `SPYChangePct`. Consumers
  that ignore unknown fields are unaffected.

### Added

- SPY + VIX headline above the `ibkr regime` indicator rows. Format
  `SPY 530.42  +1.20  (+0.23%)    VIX 14.50  (−2.10%)`. SPY change
  colors long-default (green up / red down); VIX is inverted (red up
  = vol expanding = risk-off). A missing previous-close anchor falls
  back to a dim `(—)` placeholder rather than fabricating zero.

- Wire fields on `RegimeVIXTerm` (`VIXPrevClose`, `VIXChangePct`) and
  `RegimeHYGSPYDivergence` (`SPYPrevClose`, `SPYChange`, `SPYChangePct`).
  Populated from the gateway's previous-close tick that already flows
  alongside existing subscribes — no extra round trips. The VIX anchor
  survives a VIX3M failure so the header is useful even when the
  term-structure leg drops.

## v0.27.6 — 2026-05-19 16:04 CEST

### What's new

- `ibkr regime` no longer hangs and times out with `regime: context
  deadline exceeded` when a second call arrives while breadth or gamma
  are running. The handler now returns within its budget; contending
  rows are surfaced as `Status="error"` with a clear contention message.
- Nothing to reinstall or reconfigure.

### Fixed

- Regime fan-out (`ibkr regime`) now returns within its 45 s ctx
  deadline even when individual fetchers hang. Rows still completing
  at the deadline are surfaced as `Status="error"` with
  `ErrorMessage="regime fan-out exceeded handler deadline (gateway
  likely under contention from concurrent breadth/gamma work)"`.
  Previously a single stuck fetcher could block the whole handler
  indefinitely.

- `pkg/ibkr.FetchHistoricalDailyBars` gains a ctx-aware variant
  `FetchHistoricalDailyBarsCtx(ctx, sym, days)` that propagates the
  caller's deadline into the gateway timeout. An upstream cancellation
  now stops the HMDS fetch promptly rather than running to the legacy
  20 s internal timer. Regime fetchers switch to the new variant;
  breadth and gamma keep the legacy `(sym, days, timeout)` call.

### Added

- `release-verify` regime call-sequence check (`scripts/release-verify.sh`
  step 7) now waits for breadth to enter cold-start fan-out before
  firing — polls `ibkr status --json` for `breadth-spx` in
  `background_tasks` (up to 20 s), then sleeps 8 s for the fan-out to
  reach steady-state HMDS pressure. Reproduces the production
  contention the v0.27.5 smoke missed against a quiescent daemon.

### Engineering notes

The v0.27.5 tests exercised the per-fetcher drop layer and missed the
orchestrator's deadline handling — a second `ibkr regime` arriving
mid-breadth-fan-out hung the handler. This release gates the
orchestrator and adds a release-verify check that reproduces the
contention against a daemon known to be mid-fan-out before asserting
output shape.

## v0.27.5 — 2026-05-19 15:03 CEST

### What's new

- No user-visible behaviour change. `ibkr regime` continues to report
  dropped indicators as `error` or `unavailable` rather than serving a
  stale cache — this release just makes that contract testable and
  enforced by the release gate.
- Nothing to reinstall.

### Added

- `release-verify` step 7 (regime call-sequence drop check): two `ibkr
  regime --json` calls 30 s apart against the smoke gateway; if any
  row's `status` downgrades from `ok`/`stale` to `error`/`unavailable`
  between them, the release aborts before the tag is created.
  One-directional (`computing → ok` and recovery are fine), so
  off-hours flake patterns that error on both calls don't block the
  release.

- Regression test `TestRegime_CallSequence_HonestUnavailable` pins the
  honest-unavailable contract for the four live-gateway risk surfaces
  (VIX3M timeout, USD.JPY FX miss, SPY tick 165 miss, SPY 252d
  fallback collapse).

- Regression test `TestClassifyBreadthState` pins the breadth handler's
  `(snapshot, refreshing)` → `State` enum mapping (a v0.27.3 fix that
  was previously folklore).

## v0.27.4 — 2026-05-19 09:31 CEST

Applies the pattern from v0.27.3's wire-state fix codebase-wide. The
v0.27.3 review surfaced that gamma compute had the same shape as the
breadth idle-timeout issue (a daemon-internal task running while no
client is connected) — fixed defensively here. Also adds an external
visibility surface for daemon-internal work, so a user running `ibkr
status` against an autospawned daemon can see what it's actually
doing.

### Added

- **`HealthResult.BackgroundTasks`** — typed list of daemon-internal
  long-running computes that are running RIGHT NOW. Presence in the
  list is the state ("this task is running"); idle/ready/cold tasks
  are omitted entirely. Always emitted as a (possibly empty) slice
  so consumers can rely on `len(background_tasks) == 0` for "idle"
  without inferring from absence. Current values:
  - `breadth-spx` — the SPX 50-DMA breadth engine is running a
    refresh (cold-start bootstrap or daily post-close refresh).
  - `gamma-zero` — the SPX zero-gamma compute is fanning out across
    option legs.

- **`ibkr status` shows a `Background:` line** when any task is
  running, comma-separated by name. Compact (single line, no ETA
  noise) so an idle daemon's status display is unchanged. Pinned by
  `TestRenderStatus_BackgroundLine`.

- **`gammaZeroCache.IsComputing()`** — public accessor mirroring
  `breadth.IsRefreshing()`. Used by both `isBusy()` and the status
  handler so the two surfaces stay coherent.

### Changed

- **`s.isBusy()` now defers idle shutdown for gamma compute too.**
  v0.27.2 added the predicate but only checked breadth. Gamma
  compute is faster than the 5-min idle window in practice (~1–2
  min), so the gap never bit in observable usage, but the
  architectural hole is the same shape as breadth's: a long-running
  daemon-internal task can outlive the CLI invocation that triggered
  it. Pinned by `TestIsBusyIncludesGammaCompute`. Future long-
  running tasks add their own clauses here and a matching entry in
  `handleStatusHealth` — comment in `isBusy()` documents the
  contract.

- **`scripts/release-verify.sh` step 2** now asserts
  `status.background_tasks` is always a list with well-formed
  entries (string `name` per item). This is the v0.27.x pattern from
  the verification-review skill applied to the new surface: the
  contract is "always emitted" so consumers can rely on `len() == 0`
  for idle; absent or non-list shape would break MCP/CLI consumers
  that read the field without nil-checking.

## v0.27.3 — 2026-05-19 09:05 CEST

After v0.27.0 → v0.27.1 → v0.27.2 each shipped a different lifecycle
bug in the breadth engine, an external review surfaced that the root
cause was missing observability: every consumer had to side-channel
via `engine.IsRefreshing()` to disambiguate cold-start from
ready-to-render, which mis-classified the poisoned v0.27.0 cache as
"ok". This release makes engine state a first-class wire field so the
bug pattern is structurally impossible.

### Added

- **`BreadthSPXResult.State`** with values `cold | computing | ready
  | degraded`. The single source of truth for consumers — replaces
  the side-channel pattern in `fetchRegimeBreadth` that triggered all
  three v0.27.x bugs. `cold`: engine hasn't computed a snapshot.
  `computing`: refresh in flight. `ready`: snapshot present and
  reliable. `degraded`: reserved for a future schema where
  below-threshold snapshots persist with a warning marker; v0.27.3
  engine refuses to persist below threshold so this state isn't
  currently produced.

- **`MinCoverageFraction = 0.80` in `internal/breadth/spx`.** The
  v0.27.1 `Coverage == 0` persist-guard generalised: a refresh whose
  coverage falls below 80% of `MemberCount` is "did not converge"
  and is not persisted. Tolerates ordinary per-name fetch errors
  (delisted tickers, transient pacing) while rejecting catastrophic
  fan-outs. Pinned by `TestEngineRefreshBelowCoverageThresholdIsNotPersisted`.

- **`TestStartDoesNotLaunchBreadthBeforePostConnect`** in
  `internal/daemon/server_test.go`. Asserts that with a blocking
  fake attempter (modelling "gateway accepted TCP but never
  handshook"), the breadth fetcher receives zero invocations
  throughout the test. Directly pins the v0.27.0 bootstrap-race
  invariant rather than relying on retrospective regression tests
  written after each shipped bug.

- **`release-verify.sh` step 6: breadth state coherence.** Asserts
  `state ∈ {cold, computing, ready, degraded}`, `state == "ready"
  implies value > 0` (the unambiguous v0.27.0 poison-cache
  fingerprint), and `state == "cold" implies value == 0` (a finalise
  bug would let value leak without a snapshot). The check completes
  in seconds against any state of the engine; it doesn't wait for a
  cold-start bootstrap to finish.

### Changed

- **`fetchRegimeBreadth` reads `result.State` directly** instead of
  calling `s.breadth.IsRefreshing()` alongside `handleBreadthSPX`.
  Removes the consumer-side check that mis-classified the v0.27.0
  poison.

- **`unaryDeadline(MethodBreadthSPX)`: 20s → 2s.** The handler is a
  pure projection of in-memory engine state (`Get()` +
  `History()`) since v0.27.0; the 20s budget was inherited from the
  pre-v0.27.0 live-INDEX-feed implementation. A handler taking
  more than 2 s here would signal mutex contention or a stuck
  scheduler, not legitimate work.

## v0.27.2 — 2026-05-19 08:28 CEST

The third bug in the v0.27 release cycle, plus a correction to my own
cold-start latency claims. v0.27.0 introduced the breadth engine,
v0.27.1 fixed the cold-start race and the poison-cache; this release
keeps the daemon alive long enough for the bootstrap to actually
complete.

### Fixed

- **Idle watcher now defers shutdown while the breadth engine is
  refreshing.** The daemon's default 5-minute idle timeout was
  killing the cold-start bootstrap (which takes ~60 min — see the
  correction below) any time a user autospawned the daemon and
  walked away. A new `s.isBusy()` predicate consults
  `breadth.IsRefreshing()`; the idle watcher resets its timer
  instead of shutting down whenever a background refresh is in
  flight. Pinned by `TestRunIdleWatcherDefersShutdownWhileBreadthRefreshing`.
  The predicate is extensible to gamma later if we observe the same
  pattern there (in practice gamma compute finishes inside the 5 min
  idle window, so it isn't currently affected).

### Changed

- **Cold-start latency claims corrected from "~10–15 min" to "~60
  min".** v0.27.0's documentation across README, CHANGELOG entry,
  the `internal/breadth/spx/engine.go` docstring, and the regime
  CLI's `computing` row reason all named ~10–15 min for the first
  bootstrap. The real number is dominated by IBKR's historical-data
  pacing limit (60 requests per 10-minute sliding window, hard cap
  per gateway connection), so 503 constituent fetches sustain
  ~6 names/min after the initial burst — observed cold-start in
  this release: 8.4 fetches/min, extrapolated full bootstrap ~60 min.
  Adding workers above the default 6 doesn't help because the
  gateway throttles us. The regime row's `computing` reason now
  mentions `ibkr daemon --foreground` so users know how to keep
  the daemon alive through the bootstrap; README adds the same
  workaround.

## v0.27.1 — 2026-05-19 06:34 CEST

Two startup bugs in v0.27.0 that prevented the breadth engine from
producing a real number on a fresh daemon.

### Fixed

- **Bootstrap race against gateway handshake.** v0.27.0 launched the
  breadth scheduler from `Server.Start` in parallel with the gateway
  connect goroutine. The cold-start refresh fired before the connector
  was ready, every one of the 500 `FetchDaily` calls returned "no
  gateway connector" instantly, and the fan-out finished in
  milliseconds with zero data. `breadth.Run` now launches from
  `postConnectSetup` behind a `sync.Once` — the bootstrap waits for
  the first successful gateway handshake, and the Once guard means a
  reconnect-driven second `postConnectSetup` is a no-op rather than
  spawning a duplicate scheduler loop.

- **`finalise()` no longer persists a degenerate snapshot.** The
  zero-fetch refresh above wrote `windows.json` with an empty map and
  `snapshot.json` with all 500 names in `Excluded[reason=no_window]`
  and `Coverage=0`. On the next daemon start the scheduler saw "we
  have today's snapshot" and skipped the next bootstrap, so the
  indicator stayed dark for 24 h. `finalise()` now refuses to persist
  any snapshot with `Coverage == 0` — a true S5FI of zero is
  unobserved in market history, so the case is always "no data
  landed," and the engine logs the warning and retries on the next
  tick. Regression pinned by
  `TestEngineRefreshAllFailDoesNotPersist`.

If you ran v0.27.0 against a live daemon (autospawn or
`ibkr daemon`), clear the poisoned cache before upgrading:
`rm -rf $XDG_CACHE_HOME/ibkr/breadth-spx/` (defaults to
`~/.cache/ibkr/breadth-spx/`). v0.27.1 cold-starts cleanly from a
removed cache or from an unaffected v0.26 install.

## v0.27.0 — 2026-05-19 06:19 CEST

`ibkr breadth` now actually returns a number on retail IBKR accounts. The
daemon computes S5FI locally from constituent daily closes instead of
asking the gateway for an index feed it isn't entitled to.

### Added

- **Local S5FI compute engine.** A new `internal/breadth/spx` package
  owns the constituent-fanout-50dma compute: for each of the ~500 S&P
  500 names it keeps a 50-bar sliding window of daily closes, counts
  names whose latest close is at or above their window mean, and
  divides by coverage. Output matches S&P DJI's published `S5FI`
  bit-identically when the membership list and constituent data are
  both current. State persists as three small JSON files (snapshot,
  windows ~250 KB, rolling history ~60 days) under
  `$XDG_CACHE_HOME/ibkr/breadth-spx/`; temp-rename atomic writes keep
  the cache coherent across daemon crashes. Method token on every
  snapshot is `constituent-fanout-50dma`.

- **Daily scheduler with cold-start bootstrap.** The engine runs once
  per US trading day at 16:35 ET — 35 min after the close, enough for
  late prints to settle. On startup it checks whether today's window
  has been missed (daemon down at 16:35, or fresh install) and runs a
  catch-up refresh immediately; otherwise it sleeps until the next
  tick. Refresh is serialised via `refreshMu` so concurrent triggers
  wait behind the first run instead of contending for fetcher slots.
  Per-symbol fetch failures surface as `Excluded` entries on the
  snapshot rather than failing the whole compute.

- **`status: "computing"` for the cold-start breadth row.** Before the
  first refresh lands (~10–15 min on a fresh daemon), `ibkr regime`'s
  breadth row maps to `computing` instead of `unavailable`, with the
  reason "first cold-start refresh in flight (~10–15 min)". Once a
  snapshot is cached the row flips to `ok`; only the rare
  engine-construction-failed path (unresolvable cache dir) keeps the
  old `unavailable` rendering.

- **`make refresh-spx-members`.** New developer target that pulls the
  current S&P-500 list from Wikipedia and rewrites
  `internal/breadth/spx/members_data.go`. The release flow runs this
  automatically on every cut, so each tagged binary carries a current
  list — and a same-tag refresh that would change the file fails the
  release with "commit and re-run" rather than letting the git tag
  and the baked-in list drift apart. Sanity bounds (450–520 names)
  refuse to write if Wikipedia's table structure breaks. Member-list
  parser has its own unit tests against a checked-in fixture.

### Changed

- **`ibkr breadth` / `breadth.spx` RPC source and method tokens.** The
  envelope's `source` is now `"Computed from S&P-500 constituent daily
  bars (IBKR HMDS)"` and `method` is `"constituent-fanout-50dma"`
  (was `"s5fi-direct"`). Wire shape is otherwise unchanged — `value`,
  `as_of`, and `history[]` keep the same semantics. JSON consumers
  that ignore the disclosure strings see no diff.

- **`handleBreadthSPX` is now a thin engine projection.** The handler
  used to subscribe live to the `S5FI` index and fan out historical
  bar fetches inline; it now reads `s.breadth.Get()` /
  `s.breadth.History(n)` and returns. The long-running compute lives
  on the engine's scheduler goroutine, off the request path. Per-call
  budget drops from minutes to microseconds.

- **Engine fetcher reads the live connector through a thunk.** The
  daemon-side adapter (`internal/daemon/breadth_fetcher.go`) doesn't
  capture the connector pointer at construction; it dereferences
  `s.gatewayConnector` on each `FetchDaily`. The engine survives
  gateway disconnects and reconnects without re-instantiation.

- **Breadth-row "unavailable" reason copy.** When the engine has no
  snapshot AND isn't refreshing, the row's reason now reads `"breadth
  engine offline (no cached snapshot)"` — accurate for the only
  remaining trigger (engine construction failed). The old `"S5FI feed
  not entitled on retail IBKR"` copy was made false by the local
  compute.

Cold-start path is the only user-visible delay: a fresh daemon that
has never run the engine sees ~10–15 min of `status: "computing"` on
the breadth row before the first snapshot lands. After that, the row
is instant on every call until the next post-close refresh.

## v0.26.0 — 2026-05-18 18:50 CEST

Pre-market gamma now produces a result instead of timing out; the regime
gamma row ranks the no-crossing case instead of marking it unavailable;
"γ-zero" replaces "flip" in user-facing strings.

### Added

- **BS-IV Newton-Raphson fallback for pre-market gamma.** When the IBKR
  gateway's model-computation engine is idle (typical pre-market — it
  fires only against active option order flow), the Phase 2 compute now
  back-solves implied volatility from each option's prior-session close
  (tick 9, always pushed on subscribe). New `bsImpliedVolatility` /
  `bsCallPrice` / `bsVega` helpers in
  [blackscholes.go](internal/daemon/gammastore/blackscholes.go); put prices convert
  to equivalent calls via parity, the solver refuses (returns 0) on
  intrinsic violation, sub-1h DTE, or σ outside `[0.01, 5.0]`. Stage 2b
  is factored as `bsIVFallback` so the composition is unit-testable
  without a live gateway — `TestBSIVFallback_AssemblesLegFromSyntheticPrice`
  is the regression pin.

- **`DerivedIVLegs` on the gamma envelope** counts how many legs used
  the fallback. Pre-market this is typically `== LegCount` (engine
  idle); during regular hours it stays at 0. The regime row's
  `Quality.Source` carries `"perfiliev-bs-sweep-v1 · BS-IV from
  prior-session last price"` when every leg used the fallback, and
  `--explain` adds a `"compute used N/N legs with BS-IV from
  prior-session last price"` disclosure line.

- **Regime gamma row ranks the no-crossing case.** When the swept
  profile never crosses zero, the renderer bands on `GammaSign`:
  positive → green (dealer long-γ, stabilizing), negative → red (dealer
  short-γ, amplifying), no_data → unranked. Value cell shows
  `spot 736.91 · short-γ |Γ|·OI 4.1bn`; three regression tests pin the
  three no-crossing branches.

- **`--explain` paragraph for the gamma row.** Plain-English description
  of what γ-zero means and how to read the bands, so a non-quant reader
  doesn't have to leave the terminal for the methodology spec.

- **`gamma-premarket-derived` wire-smoke check.** In loose mode
  (off-hours / frozen), asserts `derived_iv_legs > 0` in the gamma
  envelope. Reads the daemon's JSON response rather than a wire frame
  because the counter is a daemon-internal aggregation. `wire-assert`
  grew `--gamma-envelope-path` and a `checkInputs` struct; cataloged
  alongside the existing six in `--list`. Strict mode skips it
  automatically.

### Changed

- **"Flip" → "γ-zero" in user-facing strings.** Renderer row labels,
  reasons, the `ibkr gamma` command output, and `rpc.GammaZeroComputed`
  field docs. "Flip" survives only in code identifiers and `--explain`
  prose where the term is contextually defined.

- **`qualityTag` suppresses age on modelled rows.** A model output 37s
  old is no more stale than one 1s old — the inputs were captured at the
  same compute. The row shows `· modelled` until the cached model
  crosses 5 minutes, then `· modelled 6m old`. Live-tick rows keep the
  existing seconds-old age suffix.

### Fixed

- **Pre-market "no option ticks landed" abort.** The 30s early-abort
  error message now blames both failed paths (model ticks and BS-IV
  fallback) and points at gateway entitlement / farm-connection notices
  in the daemon log, since the BS-IV fallback recovers the routine
  pre-market case.



The gamma compute now works end-to-end during US regular trading hours
and the regime dashboard tells you how trustworthy each value is. Plus
a wire-level smoke gate that would have caught the gamma bug the first
time it was tested.

### Fixed

- **`ibkr gamma` actually returns a result during regular hours.** The
  Phase 2 zero-gamma compute had two latent bugs that combined to make
  every leg time out:
  1. `productionLegFetcher` polled `MarketData.IV` (only fed by IBKR
     generic tick 106, which the gateway does NOT deliver for OPT
     subscriptions) instead of `GetOptionIV(key)` (fed by the
     OPTION_COMPUTATION model tick, msg 21 — the canonical per-strike
     IV source). Verified at the wire level: model ticks arrive with
     non-NaN IV; the consumer was reading the wrong field.
  2. The IBKR gateway delivers OI ticks (27 / 28) under
     `MarketDataType=1` (live) but model ticks (msg 21) under
     `MarketDataType=2` (frozen-aware) — never both in the same mode.
     The gamma fan-out now temporarily switches to type=1 and restores
     to type=2 on return, so each leg sees both ticks. Verified
     end-to-end: cold compute completes in ~1 min during regular
     hours with real leg coverage.

  Pre-market is still degraded — IBKR's model engine doesn't fire when
  options aren't trading. The compute now surfaces a clear pre-market
  error within 30 s instead of hanging behind a misleading "computing"
  status. A BS-IV-from-last-trade fallback for pre-market is a
  documented follow-up.

### Added

- **Per-scalar provenance on every regime indicator.** A new
  `rpc.Quality` envelope (`AsOf`, `FreshnessClass`, `Confidence`,
  `Source`) hangs off each scalar field on each row. Daemon fetchers
  populate it at the assignment site so the renderer can show:

  ```
  ●  VIX/VIX3M     0.870  (18.40 / 21.14)  green   (<0.92 contango)
  ●  HYG vs SPY    HYG 79.67 / 50dma 79.87 yellow  (HYG < 50dma …)   · est 9s
  ●  USD/JPY       158.7300  +1.15%/wk     green   (<1% weekly)      · est 9s
  ```

  Firm-live rows stay unannotated (no clutter); derived rows declare
  themselves as estimates; modelled rows (gamma) declare themselves
  as modelled. `--explain` extends with per-scalar provenance blocks
  so any single number can be audited:

  ```
  HYG vs SPY
    HYG             firm live · age 5s · HYG tick (ARCA)
    HYG_50DMA       estimate derived · age 5s · HYG 50-bar SMA
    SPY             firm live · age 5s · SPY tick
    SPY_52w_high    firm live · age 5s · SPY tick 165 (Misc Stats)
  ```

  The wire shape is additive — every new `*Quality` is `omitempty`,
  existing `Status` / `DataType` / `FieldsMissing` keep their meaning.
  JSON consumers that ignore unknown fields are unaffected.

- **Wire-level smoke gate (`make smoke`).** A new lifecycle script
  (`scripts/wire-smoke.sh`) spawns an isolated daemon with
  `IBKR_WIRE_INTERCEPTOR=1`, runs a fixed read-only command sequence
  against a live gateway, and asserts per-command protocol-level
  invariants via `bin/wire-assert`. Hooked into `make release` after
  `release-verify` and SKIPs cleanly when no gateway is reachable so
  `make release` still works on a laptop without paper-account IBKR.
  Six v1 invariants: `status-handshake`, `quote-spy`, `account-summary`,
  `chain-iv-source`, `regime-subs`, `gamma-noflag`. The
  `chain-iv-source` check is exactly the assertion that would have
  caught the v0.24.x IV-source bug on the first test run.

- **Early-abort watchdog in the gamma compute.** When zero legs land
  in the first 30 s of the fan-out the compute aborts with a
  pre-market-aware error message instead of grinding for minutes.
  Distinguishes "the gateway isn't pushing the ticks we need" from
  "the gateway is throttling contract resolution".

- **Regression test pinning the IV-data-model invariant.**
  `TestModelTickPopulatesOptionIVNotSubscriptionIV` documents that
  model ticks land in `optIV[OPRA_key]` (readable via `GetOptionIV`)
  and NOT in `subscriptions[…].IV`, so future refactors can't
  silently re-introduce the v0.24.x IV-source bug.

### Changed

- **Misleading "re-run later for the cached result" copy removed**
  from `ibkr regime` and `ibkr gamma`. Replaced with honest framing:
  the compute runs once per NY session (typically 2-4 min on a warm
  contract cache), subsequent calls within the day return cached, and
  error states tell you the cache will retry after 60 s.

- **Corrected misleading comment in `SubscribeOption` about generic
  tick 106.** The previous comment claimed requesting tick 106 closed
  a gap when model-computation ticks weren't dispatched off-hours.
  Field experience and wire traces show tick 106 is not reliably
  delivered for OPT contracts; the canonical per-strike IV source is
  the OPTION_COMPUTATION model tick (msg 21) routed via
  `GetOptionIV`. Comment now names the source-of-truth correctly.

## v0.24.0 — 2026-05-18 12:33 CEST

The regime dashboard's robustness pass. Three indicators that had been
intermittently failing off-hours (VIX/VIX3M, HYG/SPY, USD/JPY) now
rank reliably from the first `ibkr regime` call after a cold daemon
start. Indicator 4 (gamma) moved from SPX to SPY so it can land
during extended hours when SPX option IV ticks aren't flowing. The
wire shape of the gamma envelope changed (`spot_spx` →
`spot_underlying`) — that's the visible reason for the minor-version
bump.

### Changed

- **Indicator 4 (gamma) now computes against SPY instead of SPX.**
  SPY trades extended hours on SMART/ARCA with continuous market-maker
  quotes and a single option trading class; SPX has no spot trading
  outside RTH and IBKR's model-computation engine doesn't push IV
  ticks for SPX options pre-market. The previous SPX compute
  consistently failed to land a single leg off-hours. The regime
  signal is unchanged — SPY dealer gamma tracks SPX dealer gamma
  closely (same dealer-positioning regime); only the absolute level
  is SPY-scale (~SPX/10). Renderer label is now `SPY γ-zero`. Spec
  doc and MCP tool description updated to match.

- **`GammaZeroComputed.SpotSPX` renamed to `SpotUnderlying`** with
  JSON tag `spot_underlying` (was `spot_spx`). Consumers parsing the
  gamma envelope must re-map.

- **Gamma compute iterates strikes ATM-outward, not low-to-high.**
  `secDefOptParams` returns a deduped strike SUPERSET across
  exchanges, so the chain contains candidates that aren't listed on
  every expiry — especially far-OTM strikes that exist only for
  select events. Processing nearest-ATM first means the compute hits
  liquid, listed strikes quickly and accumulates legs while the
  worker pool drains the long tail of dead candidates. Also avoids a
  worst case where the first 50 attempts are all far-OTM failures
  and the 5 % throttle threshold aborts before reaching ATM.

### Added

- **`Connector.SeedContractDetails(symbol, detail)`** — public API
  to pre-seed the in-memory contract cache. Refuses to overwrite an
  entry that already has a non-zero ConID, so a live gateway
  response always wins. The daemon's regime prewarm uses this with a
  static map of stable spot conIDs (VIX, VIX3M, HYG, SPY, USD.JPY,
  SPX) so the regime row's historical fetches keep working even when
  the gateway's `reqContractDetails` is silent — observed for hours
  on end against an account where only `secdefeu` connects.

- **Tick 37 (mark price) captured on every market data subscription**
  via the new `Subscription.MarkPrice` / `MarketData.MarkPrice`
  fields. Index symbols (VIX, VIX3M, SPX) don't emit bid/ask/last —
  only mark — and previously the brief-snapshot helpers returned 0
  for them, which made VIX/VIX3M unrankable off-hours.

### Fixed

- **`ibkr regime`'s VIX/VIX3M row ranks reliably off-hours.**
  `briefSnapshotPrice` now falls back through last → mid → bid → ask
  → mark → close. Mark (tick 37) is the index path; close (tick 9)
  is the last-resort anchor for thin CBOE indices that emit only
  yesterday's regular-session close pre-open. The row's `data_type`
  honestly reports "frozen" when the value came from the close, so
  the renderer dims the row instead of pretending it's live.

- **Gamma compute's "no security definition" no longer triggers
  spurious throttle abort.** The signal was conflated with real
  gateway throttling; with the abort firing in the first 50 attempts
  before any near-ATM strike was reached, the compute consistently
  errored before producing a result. The fetcher now distinguishes
  "contract details unavailable" (skip this leg) from
  `ErrContractDetailsTimeout` (genuine throttle).

- **Gamma per-leg budget lifted from 5 s to 15 s.** OI ticks (27/28)
  arrive quickly but IV (tick 21, model-computation) can be much
  slower for OTM legs pre-market when the gateway's
  model-computation queue isn't running hot. The previous 5 s
  routinely dropped legs that had OI without IV; 15 s captures the
  full pair without unbounded waits.

- **`contractDetailsLateGrace` raised from 3 s to 30 s** so late
  ContractData frames from slow gateways (observed at 15-45 s
  post-request against cold-after-TWS-restart accounts) still
  populate the cache. Subsequent `prepareContract` /
  `ensureContractDetails` calls then hit a warm entry instead of
  re-running the slow round-trip.

### Honest limitations

This release does NOT solve the case where IBKR's gateway isn't
streaming option market data at all (observed pre-market against
some account states: SPY option subscriptions resolve cleanly but
OI/IV ticks never arrive). The gamma compute is still bounded by
whatever the gateway is willing to push; on a healthy market-hours
gateway with extended-hours liquidity, it lands. On a wedged
gateway, it doesn't. Restart TWS or wait for US market open.

## v0.23.3 — 2026-05-18 07:30 CEST

A small follow-up to v0.23.2 covering the regime dashboard's VIX term
structure row. The VIX3M leg was intermittently dropping to null on
cold off-hours calls — reproduced twice in succession against IB
Gateway 10.37 in frozen mode — and the surfaced error message pointed
readers at a classifier bug that doesn't exist. Both behaviours fixed
in `fetchRegimeVIXTerm`.

Scope honesty: this release does NOT touch the gamma_zero row's
`fetch SPX expiries: timeout waiting for contract details` failure
surfaced by the same investigation. That one is gateway-side — only
`secdefeu` connects on the affected account, and SPX index contract
definitions live in `secdefus`. A daemon-side fix isn't possible until
the sec-def farm gap is resolved.

### Fixed

- **VIX3M snapshot budget lifted from 5 s to 8 s.** VIX3M is a much
  thinner CBOE index than the VIX itself; outside RTH the gateway
  pushes its snapshot tick later than the VIX leg, and 5 s reliably
  lost the tick on cold off-hours calls even with a warm contract
  cache (ConID 47511905 resolved on every call; the tick just didn't
  arrive in budget). 8 s matches the SPY 52w-high budget which sees
  the same pattern. Doesn't make the gateway any faster — bounds the
  intermittent miss rate.

- **VIX3M error message no longer claims a classifier bug that
  doesn't exist.** The pre-fix string `(classifySymbol entry may be
  missing)` was historical guidance from when the entry truly was
  missing; the VIX3M routing to `IND/CBOE/USD/CBOE` has shipped since
  the original regime indicator landed, and the daemon log confirms
  ConID resolution on every call. Replaced with a description of the
  actual failure mode (`no spot tick within budget (thin CBOE index,
  common off-hours)`) so readers aren't pointed at a non-existent
  bug.

## v0.23.2 — 2026-05-17 21:28 CEST

Two off-hours bugs in the regime dashboard's HYG/SPY divergence row
fixed in one release. Before v0.23.2 the row was silently dropping to
a 2-state signal every time the market was closed: `spy_52w_high` came
back null because the underlying tick stream doesn't exist in frozen
mode, and `hyg_50dma` came back null because HYG's contract was never
resolving. Both fields now land on the first regime call after a cold
daemon restart, with NYSE closed.

### Fixed

- **SPY 52-week high now lands on off-hours regime calls.** The
  HYG/SPY divergence row needs SPY's 52w high to evaluate the
  yellow-band trigger ("HYG breaks 50DMA while SPY within 3% of 52w
  high"). It was sourced from generic tick 165 (Misc Stats) in
  `briefSnapshotPriceWith52WHigh`, which is part of IBKR's streaming
  tick set. In `MarketDataType=2` (frozen — every non-RTH call) the
  gateway sends one static snapshot of bid/ask/last and then goes
  silent; tick 165 never arrives, no matter the budget. The row came
  back with `spy_52w_high: null` on every weekend / overnight /
  holiday regime call, dropping the indicator's signal from 3-state
  to 2-state for most of when the dashboard actually gets read.
  `fetchRegimeHYGSPY` now falls back to `max(High)` over the most
  recent ~252 daily bars (one trading year) from the same HMDS path
  the indicator already uses for HYG's 50DMA. The live tick is still
  primary — the fallback fires only when the gateway returned zero,
  so RTH calls get the gateway's real-time intraday-accurate value
  and never the slightly-stale derivation.

- **HYG 50-day SMA now lands on cold-start regime calls.** HYG was
  the only regime indicator symbol missing from the ETF case block in
  `classifySymbol`, so it went out to the IBKR gateway with
  `primary=""`. Without a fast-lookup hint the gateway did a wider
  security-master search that routinely overruns the regime fetcher's
  2 s `prepareContract` budget (observed empirically at ~21 s; the
  prewarm budget is 30 s precisely for this reason). HYG's history
  fetch aborted with "contract details unresolved", and `hyg_50dma`
  surfaced as null on every cold-start call. `classifySymbol` now
  routes HYG through ARCA alongside SPY, QQQ, IWM, DIA, GLD, TLT —
  HYG is on ArcaEdge like the others. The "reqContractData anomaly
  symbol=HYG primary=''" warning at `connection.go:3268` (which is a
  diagnostic gate, not a separate bug) no longer fires for HYG
  either. Investigation confirmed HYG was the only affected regime
  symbol; no broader audit needed.

## v0.23.1 — 2026-05-17 20:56 CEST

A one-fix follow-up to v0.23.0. The prewarm shipped in v0.23.0 wasn't
actually warming the cache it was meant to warm; this release closes
that gap so cold-start regime calls really do benefit from it.

### Fixed

- **Cold-start regime calls now actually benefit from v0.23.0's
  prewarm.** `prewarmRegimeSymbols` fires `FetchContractDetails` for
  each indicator right after the daemon connects, expecting to prime
  `contractCache`. But `FetchContractDetails` only wrote to the cache
  on its timeout path — on the success path it returned the contract
  and discarded it. The prewarm goroutine also discards its return
  value, so the cache stayed cold for any symbol whose response
  arrived within budget. The next regime call then re-issued the same
  request with a 2 s `prepareContract` budget that times out for HYG
  (no primary exchange in `classifySymbol`), aborting HYG's history
  fetch with "contract details unresolved" and sending SPY's
  market-data subscription out with ConID 0 on every first call after
  a daemon restart. `FetchContractDetails` now populates the cache
  from the success branch too, guarded the same non-clobbering way
  `deferContractDetailsCleanup` already does. Verified: first-call
  `hyg_50dma` and the SPY 52w high land without "(pending)"
  daemon-log anomalies after a cold restart.

## v0.23.0 — 2026-05-17 20:14 CEST

v0.22.0 shipped the regime dashboard's redesigned UX; v0.23.0 makes
the data underneath honest. A senior-dev review of `ibkr regime`
found that on cold-cache calls only one of five indicators came back
fully populated, the daemon silently swallowed history-fetch errors,
the gamma compute's first failure of the day stuck for the rest of
the NY session, SPY's 52-week high never actually arrived, and the
composite verdict happily printed bold-green "Normal regime" with
1 of 5 indicators ranked. None of those are catastrophic — they're
the difference between "looks like it works" and "real, reliable,
robust." This release is the gap.

### Fixed

- **History-fetch errors are no longer silently swallowed.** The
  daemon now logs at warn level when `fetchRegimeHYGSPY` or
  `fetchRegimeUSDJPY` lose their `FetchHistoricalDailyBars` call, and
  when the returned bar slice is too thin for the SMA / lookback the
  fetcher wanted. A null `hyg_50dma` or `weekly_change_pct` in the
  envelope used to tell the consumer *that* a field was missing
  without telling them *why* — the daemon log now answers, with the
  specific error or the bar-count shortfall named.

- **Gamma cache no longer poisons the rest of the NY session on a
  single transient error.** A one-shot gateway-side timeout (e.g. the
  cold-start "fetch SPX expiries: timeout waiting for contract
  details" race) used to stick in `c.current` until midnight NY
  rolled the session key. The cache now treats a cached error older
  than 60 s as stale-on-error and falls through to a fresh kick.
  In-flight jobs and successful results stay sticky regardless of
  age — the retry path only fires on the (errored, isDone, > 60 s old)
  shape so a flapping gateway doesn't get retry-stormed.

- **SPY 52-week high actually lands now.** The HYG/SPY indicator
  needed SPY's 52-week high to evaluate the spec's yellow-band
  trigger ("HYG breaks 50dma while SPY near highs"), but the original
  `briefSnapshotPrice` returned on the first price tick and
  unsubscribed before the gateway could deliver tick 165 (Misc
  Stats / week-range highs and lows). A new
  `briefSnapshotPriceWith52WHigh` keeps the subscription open until
  both the price triple and `Week52High` have landed, or 8 s
  expires — partial results stay honest if a field doesn't arrive.

- **Cold-start contract-resolution race partially eliminated via
  pre-warm.** A new `prewarmRegimeSymbols` goroutine fires off
  `FetchContractDetails` for all five regime indicators right after
  daemon connect, on a 30 s per-symbol budget. Empirically this
  resolves the VIX, VIX3M, and USD.JPY first-call gap — `USD.JPY`'s
  `weekly_change_pct` now lands on the very first regime call after
  daemon restart. HYG and SPY may still race on cold start because
  their contract-details responses arrive marked "pending" for
  STK-with-no-PrimaryExch; deeper fix is queued as separate work.

- **Lookback buffers widened so a single US holiday doesn't drop a
  row.** HYG 50DMA pulls 90 calendar days now (was 70) — 50 trading
  days is closer to 71 calendar days with zero holidays in the
  window, and one Memorial Day / Labor Day / Thanksgiving in the
  trailing window short-counts the SMA's bars. USD/JPY 7-trading-day
  lookback pulls 14 calendar days (was 12) so a Monday/Friday bank
  holiday doesn't drop a bar.

### Changed

- **Composite verdict surfaces "Insufficient signal" when fewer than
  3 indicators ranked.** Previously the verdict block printed bold
  "Normal regime" whenever fewer than 3 reds and 3 yellows had been
  seen — including the v0.22.0 weekend behaviour where 4 of 5 rows
  returned unranked (computing / unavailable / spec-field missing)
  and the verdict was effectively one VIX/VIX3M tick. The dim count
  summary below was honest about coverage; the bold line above it
  wasn't. Three was chosen because the spec's yellow- and red-band
  rules both reference "majority of indicators" — a verdict needs at
  least majority coverage before it stops being a guess.

- **`ibkr regime --watch` default `--rate` is 5 minutes (was 60 s).**
  The spec calls for daily refresh; the indicators move on minute-to-
  hour scales. 60 s re-polled the daemon ~60× more than the data
  warranted, padding daemon log noise and gateway slot pressure for
  no payoff. Users who want tighter cadence can override with
  `--rate=30s`.

### Added

- **TTY spinner during the regime fetch.** A single-call
  `bin/ibkr regime` sat silent for 10-20 s while the daemon's
  five-way fan-out completed — the slowest fetcher bounds the wall
  clock and stdout stayed blank the whole time. When stdout is a TTY
  and the call isn't `--json`, a one-line braille spinner names the
  indicators in flight and clears before the dashboard's first line
  lands. Non-TTY callers (pipes, file redirects) and `--json` keep
  their atomic-stdout shape unchanged; the existing buffer-based
  tests and renderer contract are not affected.

## v0.22.0 — 2026-05-17 12:38 CEST

`ibkr regime` had shipped with a deliberate-placeholder renderer — five
indicator rows dumped one after another, each followed by a paragraph
of dim spec prose, the composite verdict that the spec demands at the
top nowhere to be seen. This release replaces it with the dashboard the
spec was actually asking for: one bold verdict line, a count summary
that's honest about which indicators were excluded from the count, and
one compressed row per indicator with a colored band glyph and the
threshold band in the dim parenthetical. The full spec prose moves
behind `--explain` so it's still one keystroke away when you want it.

The wire shape and JSON output are unchanged. Threshold derivation now
lives in the renderer with the spec defaults; the daemon still emits
raw measurements only.

### Changed

- **`ibkr regime` text output is the dashboard the spec describes.**
  The old screen took ~30 lines per call and dedicated ~3 KB of dim
  prose to per-row methodology notes. The new screen takes ~12 lines:
  a bold `Normal regime` / `Watch closely` / `Regime shift likely` /
  `Full risk-off conditions` headline taken verbatim from the spec's
  interpretation table, a dim `2 green · 1 yellow · 0 red  ·  3 of 5
  ranked · 2 unranked` summary, then one row per indicator with a
  colored badge glyph (filled circle for ranked rows, distinct glyphs
  for `computing` and `unavailable`), the value cell, the colored band
  word (green / yellow / red), and the threshold band as a dim
  parenthetical. JSON output is unchanged.

- **Composite count excludes `computing` and `unavailable` rows.** The
  count summary names ranked and unranked separately so a reader sees
  that some indicators were excluded from the verdict rather than
  assuming it was computed over all five. Empirically this matters: on
  retail IBKR accounts indicator 5 (breadth) is structurally
  unavailable, and on the first regime call of the NY trading day
  indicator 4 (gamma) is `computing`. The previous renderer offered no
  visible signal that those rows weren't contributing.

- **`--watch` flag, sibling parity with `account` / `positions` /
  `quote`.** Re-polls on a fixed interval with in-place TTY redraw;
  default rate is 60 s because regime data updates slowly and a tighter
  rate just burns gateway round-trips. Mutually exclusive with `--json`.

- **`--explain` flag for the spec prose.** Default output shows the
  threshold band as a compact parenthetical (e.g. `(<0.92 contango)`).
  Pass `--explain` to print the full spec language under each row, the
  same prose that previously bloated every default render. The JSON
  surface still carries the prose verbatim on the `notes` field for
  programmatic consumers.

- **Threshold derivation moved into the renderer.** Spec defaults are
  baked as renderer constants (`vixRatioGreen = 0.92` etc.). Daemon
  still emits raw measurements only — the spec calls the bands
  user-tunable, which means defaults in the renderer rather than
  policy in the daemon. Configurability is deferred until asked for.

- **HYG vs SPY row stays unranked when `spy_52w_high` is missing**
  rather than guessing. The spec's yellow band requires SPY within 3 %
  of its 52-week high; without that data the renderer can't band
  honestly, so the row counts as unranked and the reason names the
  missing field. This was a HIGH-finding correctness consideration
  during the taste review: don't guess what we can't compute.

### Removed

- **The `Spec doc:` line on the default render.** The path served no
  human navigation purpose. The JSON envelope still carries `spec_doc`
  for programmatic consumers — that surface is unchanged.

- **The `(missing: ...)` advisory line under each row.** The same
  information is now communicated by the band classification itself
  (an unranked row whose reason names the missing field). One source
  of truth instead of two.

### Added

- **`PreviewRenderRegime` + a `regime` fixture in `cmd/_preview`.** The
  flagship regime command had shipped without entering the screenshot
  preview pipeline. `go run cmd/_preview/main.go regime` now renders a
  realistic mid-session shape: VIX OK + live, HYG stale + yellow, USD/JPY
  OK + weekly change, gamma computing + ETA, breadth structurally
  unavailable. Every render branch lit up in one screen.

- **Renderer test coverage for `regime`.** Eight tests pin the new shape
  (composite verdict, one-line-per-row layout, band words, gamma ETA
  inline, breadth reason inline, no spec-doc line, `--explain` mode,
  default-omits-prose). Eleven more pin the threshold-derivation logic
  (full composite verdict table, VIX bands, USD/JPY yen-strengthening
  asymmetry, HYG/SPY honesty-floor when 52w-high is missing).

## v0.21.0 — 2026-05-17 12:54 EEST

Wraps the risk-regime dashboard work into a single user-facing
command. Where v0.20.0 added two indicator endpoints (gamma + breadth)
in isolation, v0.21.0 makes them readable from a Claude Desktop
conversation in plain English, alongside the three indicators that
already worked, by adding one aggregator + the FX routing required
for indicator 3.

### Added

- **`ibkr regime` / `ibkr_regime` / `regime.snapshot`** — risk-regime
  snapshot in a single call. Returns all five dashboard indicators
  (VIX/VIX3M ratio, HYG vs SPY divergence, USD/JPY, SPX zero-gamma,
  SPX breadth) in one JSON envelope. Each row carries raw
  measurements plus a `notes` field embedding the spec's threshold
  bands verbatim, so an LLM consumer can interpret the response
  without reading the methodology doc. The envelope also carries a
  `spec_doc` pointer for deep-linking. The pitch is "state of all
  five in one tool call" rather than "all five populated": gamma's
  first call of an NY trading day returns `status: "computing"` while
  the background compute runs, and breadth surfaces as `unavailable`
  on retail IBKR because the S5FI feed isn't entitled. The notes
  field on each row explains its disposition so an LLM consumer can
  reason without consulting the methodology doc.

- **`fields_missing` advisory slice** on the HYG/SPY and USD/JPY
  regime rows. Optional sub-fields (`hyg_50dma`, `spy_52w_high`,
  `close_7d_ago`, `weekly_change_pct`) can fail to land independently
  of the row's primary spot. Rather than degrade the whole row to
  `error` on a thin history fetch, the row stays `ok` and the slice
  names what's missing — consumers (LLM or otherwise) can hedge the
  read instead of guessing whether the daemon asked.

  Indicator 4 (gamma) is auto-kicked on the first regime call of an
  NY trading day; subsequent calls return the cached result. The
  daemon never derives green/yellow/red status colours from raw
  values — the spec explicitly calls those bands user-tunable, so
  threshold derivation stays in the renderer.

- **Native CASH/IDEALPRO FX-pair routing**. `pkg/ibkr/classifySymbol`
  now accepts G10 FX pairs in both dotted (`USD.JPY` — canonical) and
  slash (`USD/JPY`) forms; the connector lifts the base currency onto
  `Contract.Symbol` and routes through IDEALPRO with the quote
  currency on `Contract.Currency`. Works through the existing `ibkr
  quote` + `ibkr history` paths — no new RPC method, no new CLI
  command, no new MCP tool. Lets regime's USD/JPY row read live FX
  data instead of a stock-proxy substitute.

  G10 majors only: USD/EUR/JPY/GBP/CHF/AUD/NZD/CAD. The allowlist
  protects stock tickers with dots (BRK.B, RDS.A) from being
  misclassified.

- **VIX3M** in `classifySymbol` (IND/CBOE) so the regime aggregator's
  VIX-term ratio computes without a "no security definition" fallback.

### Changed

- **`pkg/ibkr.FxPair(symbol)` is exported.** Daemon-side callers (the
  echoed `Contract` rewrite in `handleQuoteSnapshot`) use the same
  parser as the classifier so the dotted/slash rule stays in one
  place.

- **`defaultHistoricalWhat("CASH") == "MIDPOINT"`** and
  `historicalWhatSequence` skips the TRADES fallback for CASH
  instruments. FX has no consolidated trade tape; the TRADES retry
  would burn the deadline and return error 162.

- **`gamma.zero_spx` `eta_seconds` is progress-derived** once the
  compute has made meaningful progress (>5% complete). Projects from
  elapsed × remaining-progress so the countdown stays honest when a
  run overruns the static 360s estimate. Floored at 5s; capped at 4×
  the initial estimate so a stalled leg can't return absurd
  projections.

### Fixed

- **Regime aggregator code hygiene** — removed a duplicate
  `isLiveDataTypeWire` helper that shadowed `rpc.IsLiveDataType`, and
  a double `AsOf = time.Now()` write that pre-stamped the envelope
  before the fan-out. No behaviour change; the code is shorter and
  the wall-clock anchor is unambiguous.



Two new read-only endpoints feed the risk-regime dashboard spec
(`docs/specs/risk-regime-dashboard.md`) directly from IBKR data,
replacing what were previously manual-entry indicators. Both default
to "what the spec asks for" and degrade honestly when the gateway's
feed state isn't live.

### Added

- **`ibkr breadth` / `ibkr_breadth` / `breadth.spx`** — current S&P 500
  stocks-above-50-DMA reading plus ~30 trailing daily values for
  sparkline rendering. Sourced from S&P DJI's `S5FI` index via IBKR's
  `INDEX` exchange — no constituent fan-out, no daemon-side SMA
  recomputation. Threshold derivation lives in the renderer (the spec
  itself calls those bands user-tunable). End-to-end honest about the
  gateway's `data_type`; falls back to PrevClose when no Last is
  delivered within budget.

- **`ibkr gamma` / `ibkr_gamma` / `gamma.zero_spx`** — dealer
  zero-gamma estimate for SPX. The compute is heavy: fan-out across
  hundreds of SPX + SPXW option legs at the documented 4-concurrent
  gateway throttle, multi-minute wall clock. The endpoint is
  background-and-poll: the first caller of an NY trading session kicks
  the job and gets `status: "computing"` with an ETA hint; subsequent
  callers within the same session receive `status: "ready"` with the
  cached payload. Singleflight prevents duplicate fan-outs against the
  same gateway slot pool.

  Returns **two complementary signals** so the dashboard can be honest
  about regime hints versus precise levels:
  - Signed `zero_gamma` + 60-point `profile` under the Perfiliev
    convention (calls long, puts short). Documented as a regime hint
    that can invert near covered-call ETF flow or autocall barriers.
  - Sign-agnostic `gamma_total_abs` + `top_strikes` magnitude view.
    Robust to the dealer-positioning assumption; what to read when
    the signed sign is suspicious.

  Methodology token `perfiliev-bs-sweep-v1`. Full disclosure
  (limitations, calibration ritual, deferred backlog) in
  `docs/specs/risk-regime-dashboard.md`.

- **Risk Regime Dashboard build spec** committed at
  `docs/specs/risk-regime-dashboard.md`, including a "Daemon
  methodology" section that names every assumption the two new
  endpoints make. Authors of dashboard renderers should read it
  before trusting the numbers.

### Changed

- **`pkg/ibkr.MarketData.OpenInt` is now populated.** The field has
  existed since the type was introduced but no parser wrote to it:
  the gateway was delivering option open-interest ticks (27 / 28) on
  every leg subscription and the connector silently dropped them.
  `handleTickSize` now writes both call-OI and put-OI into the field
  (one leg subscription receives at most one of the two — they don't
  race). Wire-fixture tests pin both paths through to `GetMarketData`.

- **`pkg/ibkr.classifySymbol` knows `S5FI`** (`IND` / `INDEX` /
  `USD`), with a matching entry in `contractDisplayHints` for stable
  routing. Sibling breadth indices (S5TW/S5OH/S5TH for 20/100/200-day
  MAs) are intentionally not pre-registered — the spec only asks for
  50-day.



### Fixed

- **`TestStreamingMCPResourceSubscribe` no longer flakes against a live
  gateway.** The test fed `srv.Serve` a `bytes.Buffer` that EOFed the
  instant the four request lines drained. `Serve`'s deferred
  `shutdownSubscriptions()` then cancelled the just-spawned subscription
  goroutine before the daemon's 150 ms tick loop had fanned out the
  first frame, so no `notifications/resources/updated` ever reached the
  output buffer. Wrapped the input with a `stayOpenReader` that blocks
  on EOF until the test's context is cancelled — mirrors how a real MCP
  client (Claude Desktop, Cursor, …) keeps stdin open for its lifetime.
  Test now passes in ~4.2s, deterministic across repeated runs. No
  production behaviour change; the bug was in the test harness, not the
  MCP server.

- **`Makefile`: gofmt step filters staged-for-deletion paths.** `git
  ls-files --cached` includes files removed from the working tree but
  still in the index, so `gofmt -l` emitted `lstat …: no such file or
  directory` warnings during the brief window between `git rm` and
  `git commit`. Filtered the input list through a per-file existence
  check; `make check` is now clean even mid-deletion.

## v0.19.0 — 2026-05-15 08:50 CEST

Taste-review pass: three HIGH findings from a senior-review of the
whole repository, applied. The release subtracts ~700 LOC of speculative
multi-client scaffolding, removes a leaky encode/decode boundary
between the library and the daemon, and replaces a silent-warn pattern
in the rate limiter with a fail-loud guard. No CLI/MCP behaviour
change; `pkg/ibkr` library surface narrows.

### Changed

- **`pkg/ibkr.Connector` owns a single `*Connection`.** Multi-client
  pool scaffolding (`ConnectionPool`, `ConnectionLease`, leases,
  heartbeats, `findAvailableConnection`, `monitorLeases`,
  `maintainLease`) is retired. Production was always running with
  `ClientIDs=[1]` since v0.10.2, and the lease/heartbeat machinery was
  never exercised — the daemon couldn't even route a
  `RequestHistoricalData` to a different connection from a
  `SubscribeMarketData`. Collapse to a one-connection-per-Connector
  design removes ~500 LOC from `pool.go` plus ~50 LOC from
  `connector.go`. Reconnection on loss stays the daemon's job (via
  `s.triggerReconnect`); the connector reports honest connectivity
  rather than masking it with retry state.

- **`Connector.GetCachedPositions()` returns `[]*RawPosition`** instead
  of the synthetic `[]*Position`. The daemon's `handlePositionsList`
  reads typed `Contract.{Symbol, SecType, Expiry, Right, Strike}`
  fields directly — no more `fmt.Sprintf("%s_%s_%s%.0f", …)` encode
  followed by `strings.Split` + `fmt.Sscanf` decode in adjacent layers.
  One source of truth, no round-trip cost.

- **`Semaphore.Release` is fail-loud.** The previous "swallow with
  Warnf" branch hid mismatched Acquire/Release pairs in the market-data
  slot tracking. The Release path now panics on empty-semaphore release
  (a real bug at the caller), and the Connection layer routes every
  Acquire/Release through reqID-aware helpers
  (`acquireMarketDataSlot(ctx, reqID)` /
  `releaseMarketDataSlot(reqID)`) so the error handlers for codes
  200/354 and `CancelMarketData` are idempotent against a single
  subscription's lifecycle. Subtracts the v0.10.2-era
  "(shouldn't happen in normal use)" Warnf branch in favour of CLAUDE.md
  "Fix root causes, not symptoms."

- **`ConnectorConfig`** now exposes `BaseConfig *ConnectionConfig`
  directly (was nested as `PoolConfig.BaseConfig`). Library consumers
  building a `*Connector` by hand need to flatten:
  `ConnectorConfig{BaseConfig: cfg, PreferredClientID: 15}`.

### Removed

- **`pkg/ibkr` types: `Position`, `Asset`, `AssetType`,
  `AssetTypeStock`/`AssetTypeOption`/`AssetTypeFuture`/`AssetTypeIndex`,
  `Order.Asset`** field, `ConnectionPool`, `ConnectionLease`,
  `PoolConfig`, `DefaultPoolConfig`, `NewConnectionPool`,
  `Connector.GetPoolStatus`, `Connector.maintainLease`,
  `Connector.reconnect` (lease-driven). Downstream library callers
  that imported the dropped types should switch to `RawPosition.Contract.*`
  for the position shape and to `ConnectorConfig.BaseConfig` for the
  pool-config flattening.

- **`pkg/ibkr/connector_positions_test.go`**: the no-synthesis property
  it asserted is now structural (the handler reads `pos.UnrealizedPNL`
  directly with no synthesis layer in between).

- **`pkg/ibkr/pool.go` + `pool_test.go`**: ~700 LOC gone with the pool
  collapse.

### Fixed

- **`Connection.sendMessage` / `sendMessageWithType`** now return an
  error rather than panic when called with a nil writer. The state is
  inconsistent (claims connected but transport not yet attached) and
  surfacing it as an error lets the rate limiter unwind cleanly instead
  of taking the process down.

### Internal

- The taste review's MED items (MarketData zero-write fields, the order
  tracking around `SubmitOrder`, `handleTickPrice` triple-switch, the
  19-mutex `Connection` struct, `RequestMarketData` /
  `RequestMarketDataWithPrimary` duplication, `briefSnapshot*`
  template-coding, the README server-version doc-drift,
  `TestConnection_EventDrivenVsSleep`) are deferred to follow-up
  passes — listed here so future-me doesn't relitigate the same
  ground.

## v0.18.2 — 2026-05-14 22:43 CEST

### Fixed

- **README hero image not rendering inline on github.com.** The PNGs
  added in v0.18.1 carried a Display P3 colour profile (sips default
  on retina macOS captures); GitHub's blob viewer happily decoded
  them when clicked, but inline rendering on the rendered README
  page left a blank space. Re-encoded `docs/social/positions.png`
  and `docs/social/social-preview.png` with the sRGB IEC61966-2.1
  profile so they display inline. No content change to either image.

## v0.18.1 — 2026-05-14 22:29 CEST

Polish pass on v0.18.0: matches the two `--watch` defaults, mentions
`--watch` in the skill + CLI help where v0.18.0 forgot to, and adds a
hero screenshot to the README.

### Added

- **README hero image.** `docs/social/positions.png` shows
  `ibkr positions --by underlying` with per-leg Greeks and the
  portfolio rollup, replacing the inline ASCII code block.
  `docs/social/social-preview.png` is the 1280×640 variant for the
  repo's GitHub social preview (Settings → General → Social preview).

### Changed

- **`ibkr positions --watch` default rate is now `1s`** (was `2s`),
  matching `ibkr account --watch`. The 2s default was justified in
  the v0.18.0 changelog with "positions.list does more work than
  account.summary" — true in absolute terms, but both are
  microsecond-scale cache reads on the daemon side. Unified default
  makes the two surfaces feel consistent. Override with `--rate`.

### Fixed

- **`--watch` mentions on `ibkr account` / `ibkr positions`** in the
  skill table, the per-command flag listings, and the
  `isStreamingInvocation` comment in `cmd/ibkr/main.go`. The
  v0.18.0 docs only mentioned `quote --watch`.

## v0.18.0 — 2026-05-14 21:38 CEST

`ibkr account` and `ibkr positions` now answer "how am I doing today?"
on the first call (no more "wait for the second invocation"), refresh
in place via `--watch`, and read on a standard 100-col terminal without
horizontal squinting.

### Added

- **`--watch` on `ibkr account` and `ibkr positions`.** Re-polls the
  daemon on a fixed interval (`--rate 1s` for account, `2s` for
  positions; both override). On a TTY the screen clears and the
  snapshot redraws in place; in a pipe, snapshots are appended
  separated by a dim rule so log captures stay parseable. Polling is
  pull-based — no new RPCs were added; this just calls the existing
  `account.summary` / `positions.list` on a ticker. The default cli
  budget is bypassed for streaming invocations so a long watch isn't
  killed at 60 s.

- **`Daily P&L` row on `ibkr account`** is now always visible. When
  the gateway hasn't yet delivered a `reqPnL` frame, the row renders
  with a dim em-dash + `(subscribing — value lands on next call)`
  hint. The lazy reqPnL kickoff from v0.17.0 is unchanged; the row
  is just discoverable from call one instead of being silent until
  the daemon's cache warms.

- **`DAY P&L` column on `ibkr positions`** (replaces v0.17's
  `DAILY P&L`) is also always visible. Stocks and options share the
  same column source — IBKR's per-conId `reqPnLSingle` (TWS msg 95)
  — so the table answers "today's P&L" with one column instead of
  two near-duplicates. Nil rows render as em-dash; the column is
  never suppressed.

### Changed

- **`Daily P&L` is the second line of `ibkr account`,** sitting
  directly under `Net liquidation`. The decomposition (`of which
  unrealized / realized`) moved to a `Daily P&L breakdown` sub-block
  at the bottom of the snapshot. Rationale: NLV and today's delta
  are the two numbers a trader scans for first; everything else is
  supporting detail.

- **`ibkr account` is more compact.** Five blank-line section
  separators removed — the dim section headers (`Balances`,
  `Session P&L`, `Margin`, …) provide enough visual break on their
  own, saving roughly half a screen.

- **`ibkr positions` table is narrower.** The wide `DAY $` column
  (24 cells with the `+$ X.YZ (+P.QQ%)` composite) is gone in favour
  of the `DAY P&L` column above; total width drops from ~120 cells
  to ~85 (96 with the optional `REAL P&L`), fitting a standard
  100-col terminal without horizontal scrolling. The
  `day_change_money` / `day_change_pct` JSON fields are unchanged
  (consumers may still want them) and the `--by underlying` view's
  `CHANGE / GREEKS` cell still surfaces them inline.

### Removed

- **`DAY $` column on the flat `ibkr positions` view.** Replaced by
  the unified `DAY P&L` column described above. The wire-level
  `day_change_money` / `day_change_pct` fields are still emitted
  in JSON; only the rendered table changes.

## v0.17.0 — 2026-05-14 21:16 CEST

Adds Daily P&L (account-level and per-position), expands the account
snapshot with the fields a trader actually scans for, and switches the
positions table from per-share day moves to position-level dollar moves.

### Added

- **Daily P&L on the account row.** A `Daily P&L` block on `ibkr account`
  carries IBKR's start-of-trading-day delta from the `reqPnL` stream
  (TWS msg 94), with optional `of which unrealized / realized` subrows
  when the gateway supplies them. Distinct from the session-running
  unrealized/realized totals already surfaced. The block renders only
  when the gateway has delivered a frame; otherwise silent.

- **Daily P&L per position.** A new `DAILY P&L` column on
  `ibkr positions` carries IBKR's per-conId start-of-trading-day delta
  from `reqPnLSingle` (msg 95). Shown only when at least one row has
  a value; nil rows render as em-dash. The daemon caps active per-
  position subscriptions at 50; overflow rows render em-dash, never a
  fabricated zero.

- **Account screen now surfaces** `account_type`, `gross_position_value`,
  `unrealized_pnl` (session-running), `realized_pnl` (today's closed),
  `cushion` (with severity bands — red < 0.10, yellow < 0.30, green
  ≥ 0.30), and the `look_ahead_*` quad (init / maint / available funds
  / excess liquidity — post-overnight-cycle projection). All from the
  existing `reqAccountSummary` stream, no new gateway round trips. The
  look-ahead block suppresses itself when every value is zero (cash
  accounts, pre-handshake).

- **MCP-keeps-daemon-alive note** in `README.md` §Architecture,
  documenting that an MCP client's persistent stdio connection pins
  the daemon's `activeConns ≥ 1` for the lifetime of the client.
  Idle-shutdown fires when the MCP host quits.

- **`reqPnL` / `cancelPnL` / `reqPnLSingle` / `cancelPnLSingle` wire
  encoders and inbound handlers** in `pkg/ibkr/pnl.go`. IBKR's
  `DBL_MAX` "not yet computed" sentinel is normalised to nil at parse
  time. Older gateways emitting only the bare `dailyPnL` field
  (without unrealized / realized) are accepted via a short-form
  payload branch.

- **`Connector.SubscribeAccountPnL` / `SubscribePositionDailyPnL`** —
  idempotent subscription kickoffs. Cache lives on the `*Connector`
  so a Connection rebuild resets state cleanly. Counterpart
  `AccountDailyPnL()` and `PositionDailyPnL(conID)` readers are
  non-blocking cache lookups.

- **Unit, daemon, renderer, and integration tests** at every layer
  of the new PnL pipeline.

### Changed

- **Account renderer regrouped** into `Balances` / `Session P&L` /
  `Margin` / `Look-ahead margin` / `Daily P&L` blocks. The hero
  `Net liquidation` stays at the top. Section names line up with the
  IBKR Account Window so the labelling translates 1:1.

- **`DAY CHG` column on `ibkr positions` is now `DAY $`.** It renders
  the position-level money move (qty × per-share for stocks; qty ×
  multiplier × Δ for options when `OptionPrevClose` is populated),
  with the underlying's percent in parens. Money leads because that's
  the figure a trader scans for. Sign-coloured. JSON consumers that
  grep rendered output for `DAY CHG` need to switch to `DAY $`; the
  underlying `day_change` / `day_change_pct` JSON fields are
  unchanged, and a new `day_change_money` field is additive.

- **`pkg/ibkr.Position` now carries `ConID`.** Required for the daemon
  to key `reqPnLSingle` by contract ID. Additive on the JSON wire.

- **`AccountResult` / `PositionView` gain pointer P&L fields:**
  `daily_pnl`, `daily_pnl_unrealized`, `daily_pnl_realized` on
  `AccountResult`, `daily_pnl` on `PositionView`. All `*float64` —
  `nil` distinguishes "no frame yet" / "no entitlement" / "DBL_MAX
  sentinel" from a real zero.

### Fixed

- **Account-level Daily P&L now lands on auto-detect accounts.** The
  post-connect subscription only fired when `[gateway].account` was
  pinned in config; in the common auto-detect path the daemon didn't
  know the account code until after handshake's `managedAccounts`
  message, and the subscribe was silently skipped. Now
  `account.summary` lazy-subscribes via the runtime-resolved account.
  The first call kicks the stream; the next call (within a few
  seconds) shows values.

### Security

- **`SECURITY.md` no longer carries the maintainer's personal email.**
  Reports now flow through GitHub Private Vulnerability Reporting
  (already the preferred path). A no-GitHub-account escape hatch is
  documented.

## v0.16.0 — 2026-05-14 18:10 CEST

Taste-driven sweep prompted by a three-orchestrator senior review. Every
HIGH finding is fixed: a wire-contract violation around option Greeks, a
data race in the message-dispatch path, a half-wired MCP option-resource
template that shipped broken since v0.10.2, and a pocket of orphan exports
in `pkg/ibkr` that the v0.15.0 sweep left behind. The pkg/ibkr API surface
shrinks: this is the v0.16.0 minor bump's only externally-visible change.

### Added

- **`TestFillOptionGreeksPreservesGenuineZero`** in `internal/daemon`.
  Pins the wire contract from `internal/rpc/rpc.go`
  ("Delta/Gamma/Theta/Vega ... never zero-substituted"): a deep-ITM
  call's gamma → 0 / theta → 0 now surfaces as a non-nil pointer instead
  of being silently filtered out. Previously the per-field `g.Delta != 0`
  filter at `handlers.go::fillOptionGreeks` discarded real zeros, making
  consumers branching on `nil-as-unavailable` lie about model output.

- **`TestRegisterUnregisterRace`** in `pkg/ibkr`. Drives concurrent
  `snapshotHandlers` and `UnregisterHandler` against the same msgID
  under `-race` — the previous implementation released the read lock
  before iterating its captured slice while `UnregisterHandler` shifted
  entries in place via `append(entries[:i], entries[i+1:]...)` on the
  same backing array. `deferContractDetailsCleanup` (connector.go) was
  the canonical production trigger.

- **`make hook-regex-check`** Makefile target, invoked from
  `make plugin-check`. Diffs the PreToolUse jq regex between
  `hooks/hooks.json` (the bundled plugin) and `settings/ibkr.settings.json`
  (the user-copyable settings template). Both must run the same regex
  against `.tool_input.command` or the trading-verb defense drifts between
  distribution paths.

- **`TestStreamingParity` is now in `make parity-check`.** The strict
  pre-commit gate previously ran only `TestParity|TestNoTradingTools|
  TestSchemasAreValidJSON`. `TestStreamingParity` lives in the same
  package and is the binding gate for streaming-resource templates, but
  a contributor renaming or adding an `ibkr://...` template would not
  fail `make check`.

### Changed

- **`fillOptionGreeks` and chain `fillOptionLeg` no longer per-field
  filter Greeks against `!= 0`.** The cache's `e.ok` (and
  `Connector.GetOptionGreeks`'s ok flag) already gate "captured tick vs
  miss"; the per-field filter discarded genuine model zeros. The wire
  contract on `PositionView.{Delta,Gamma,Theta,Vega}` and
  `ChainStrike.{Call,Put}Delta` is "nil = unavailable, never zero-
  substituted" — now honored.

- **`snapshotHandlers` iterates under the RLock.** The previous release
  built the snapshot inside the lock, released, then iterated outside —
  fine if reader and writer never overlapped, but
  `deferContractDetailsCleanup` calls `UnregisterHandler` from a goroutine
  while `readMessages` dispatches through the snapshot. Lifting the loop
  under the lock costs zero extra allocations (the per-call slice copy
  already happened) and closes the race.

- **`RateLimiter.SubmitWithPriority(reqType, fn, priority, maxRetries)`
  is now `SubmitWithRetries(reqType, fn, maxRetries)`.** The priority
  parameter was a lie: `processRequests` drained `requestQueue` in
  strict FIFO order with no priority discrimination; the heartbeat path's
  `priority = 1000` bought exactly nothing. The collapsed signature is
  honest about what the queue does. **Library callers of pkg/ibkr's
  rate limiter must rename their call sites** — the only in-tree caller
  was the heartbeat path, which now passes `maxRetries: 0`.

- **`handleStatusHealth` no longer hardcodes `res.DataType = "live"`.**
  v0.15.0 retired hardcoded-live from AccountResult / PositionsResult /
  HistoryDailyResult; HealthResult survived the cleanup. `HealthResult.
  DataType` remains on the wire shape (omitempty) for renderer-fallback
  compatibility but the daemon never writes it — `status` has no
  per-reqID feed type to honestly report.

- **MCP server resource templates now expose only stock quotes.** The
  v0.10.2-era `ibkr://option/{symbol}/{expiry}/{right}/{strike}` template
  was advertised in the manifest, parsed end-to-end, and listed in
  `TestStreamingParity` — but `handleResourcesRead` and
  `runResourceSubscription` unconditionally sent `SecType: "STK"` to the
  daemon, so option subscriptions never actually delivered frames. The
  template, scheme, parse branch, `parsedURI.IsOption` field, and
  `TestParseQuoteURIOption` are all removed. Re-introduction needs a
  proper OPT `ContractParams` build at the seam plus an end-to-end
  integration test.

- **`internal/daemon/handlers.go` and `pkg/ibkr/{connection,
  connector_expiries}.go` switched from `sort.SliceStable` /
  `sort.Strings` / `sort.Float64s` to `slices.SortStableFunc` /
  `slices.Sort`.** Same repo, same Go floor — converging on one idiom.
  The `modernize` analyser doesn't catch this category because the
  imports are distinct packages, not pattern-replaceable.

- **`internal/mcp/tools.go::sortedKeys`** uses `slices.Sort` instead of
  a 13-line hand-rolled insertion sort. The "not worth importing sort"
  argument from before Go 1.21 doesn't survive a second look.

- **`internal/dial/dial.go`** uses `errors.As(err, &ne)` for `net.Error`
  classification instead of the bare `err.(net.Error)` type assertion —
  matches the CLAUDE.md user-rules convention and tolerates a future
  wrapped `net.OpError`.

### Removed

- **Orphan exported APIs in `pkg/ibkr`**, all with zero non-self callers
  and no keep-on-purpose history:
  - `Connection.RequestOpenOrders` — a scaffold no-op (`return nil`).
  - `Connector.GetPool` — exported test shim with no caller (the
    package-private `c.pool` field is reachable from in-package tests).
  - `Connector.Name` — returned the hardcoded string `"IBKRConnector"`
    with no observed caller.
  - `RateLimitedRequest.Priority` field and `SubmitWithPriority` —
    queue is strictly FIFO; field was set but never read. See §Changed
    for the renamed entry point.
  - `RequestType.RequestTypeAccount` — unused enum value (the switches
    in `executeRequest` and `checkCircuit` never matched it).

- **Duplicate `tickType == 106` branch in
  `pkg/ibkr/connector.go::handleTickPrice`.** The same Option Implied
  Volatility tick is handled by `handleTickGeneric` (msgID 45), which
  is the registered handler for the IBKR wire frame that actually
  carries tick 106. The mirror branch in handleTickPrice (msgID 1)
  only wrote to `c.optIV` and missed `sub.IV`, so even if the gateway
  ever delivered 106 on msgID 1 (it doesn't, per current TWS API),
  scan-row enrichment would have seen stale data.

- **Unreachable `map[any]any` fallback in
  `pkg/ibkr/connector.go::Connector.Start`.** `pool.GetPoolStatus`
  unconditionally builds `connections` as `map[int]map[string]any`;
  the defensive type assertion against `map[any]any` could never fire.
  Trimmed ~14 LOC of double-pathway log handling.

- **Per-frame allocation in `processMessage`.** The 14-entry
  `suppressedMessages` map literal that gated the per-frame debug-log
  line was being rebuilt on every inbound IBKR frame (hundreds per
  second during RTH). Hoisted to a package-level
  `suppressedMessageLogIDs` var; the lookup is the same shape, the
  allocation churn isn't.

- **Package-level `func min(a, b float64) float64`** in
  `pkg/ibkr/ratelimiter.go`. Shadowed Go 1.21's predeclared `min` —
  the `modernize` gate doesn't catch shadows. Removing the local form
  let the analyser flag four additional `if x > N { x = N }` patterns
  that now use the builtin.

- **`OptionQuoteURITemplate` / `optionQuoteScheme` / `parsedURI.IsOption`
  / `TestParseQuoteURIOption`** in `internal/mcp/resources.go`. See
  §Changed for the rationale; consumers of the option template (none
  known) should rebuild on top of `ibkr_quote` until a proper OPT
  resource path is reintroduced.

- **Tautological `if alt != base` in `pkg/ibkr/connection.go::tlsAttempts`.**
  Immediately after `alt := !base`, the inner condition was always true.

- **Redundant `if st.Mark > 0` in
  `internal/daemon/handlers.go::buildPortfolioAggregates`.** The loop
  body already `continue`d on `st.Mark <= 0` three lines earlier.

- **Integration-test scaffolding wrappers in `test/integration/
  integration_test.go`:**
  - `errsf` / `osErr` — one-line wrappers documenting themselves as
    "tiny wrapper to keep TestMain free of fmt imports" while `fmt` is
    imported and used in their bodies. Replaced with `fmt.Errorf`.
  - `atomicAdd` — single-caller rename of `atomic.AddInt32` that
    obscured the standard call.

### Fixed

- **`Connector.Start` no longer threads the never-fires `map[any]any`
  branch.** See §Removed; behaviour change is "one log line instead of
  two equivalent log paths."

- **`buildPortfolioAggregates` always counts dollar-delta for the
  surviving stock rows.** Mark is positive by the time the body runs;
  the inner `if` was dead code that suggested otherwise.

## v0.15.1 — 2026-05-14 15:56 CEST

Diagnostics + release-process hardening prompted by a post-v0.15.0
investigation: a `chain SPY` timeout during smoke-testing went
unexplained until an audit caught two issues — `handleChainExpiries`
was unobservable when it failed, and the binary I'd "verified" was a
stale pre-commit build, not the release artefact. Both are addressed
here. No runtime behaviour change to existing surfaces.

### Added

- **Per-stage budget logging in `handleChainExpiries` and
  `handleChainFetch`.** Each handler emits one INFO line at every
  exit (success and error) with the wall-clock breakdown — e.g.
  `chain.expiries SPY done in 8013ms (expiries+strikes=8002ms, spot=0ms,
  iv-fanout=0ms)`. The next investigator can read the line and know
  immediately whether a 25 s budget went to the SECDEF round-trip, the
  spot snapshot, or the IV fan-out. Previously a chain timeout left
  55 seconds of dead log silence and required reading the source to
  guess where the budget was spent.

- **`make release-verify` target** (and `scripts/release-verify.sh`).
  Wired into `make release` between the rebuild and the cross-compile,
  so a binary that cannot talk to the gateway cannot reach GitHub
  Releases. The smoke matrix runs against an isolated daemon under
  `/tmp` (no contact with the user's running one) and asserts:
    1. The binary stamps the expected version.
    2. `status` reports `connected=true` and the daemon version matches.
    3. `account.summary` returns a non-empty `account_id` and emits
       no `data_type` field (v0.15 omitempty contract).
    4. `positions.list` returns valid `stocks` / `options` arrays and
       emits no `data_type` field.
    5. `quote SPY` returns `symbol=SPY` with a `data_type` that is
       either empty (no tick in budget — degraded but acceptable) or
       one of the canonical strings (`live`, `delayed`, `frozen`,
       `delayed-frozen`).

  Each check runs under a 15 s per-command deadline (override via
  `IBKR_RELEASE_VERIFY_TIMEOUT`). Option-chain commands are deliberately
  excluded — IBKR's secdef-farm is genuinely degraded pre-RTH and a
  chain request can legitimately take ≥25 s on a cold cache, which is
  not what a release gate should branch on.

### Changed

- **`make release` now calls `make release-verify` between `make build`
  and `git push origin TAG`.** A verify failure aborts the release
  before any tag, plugin tag, or binary reaches origin; recovery is
  `git tag -d $RELEASE_VERSION` and try again. Closes the gap that
  caused v0.15.0 to ship a binary I'd never actually smoke-tested
  against the gateway (my "verified" run was against the pre-commit
  v0.14.0-dirty build).

## v0.15.0 — 2026-05-14 14:39 CEST

Taste-driven audit pass: every HIGH finding from the senior-review sweep is
fixed. The bulk is correctness — sentinel-based reconnect classification, lock
ordering on the subscription path, reqID-scoped option-IV cancellation, and an
honest `data_type` story across the wire surfaces — plus a round of orphan
subtraction in `pkg/ibkr` and four tests rewritten to actually pin the
behaviour they advertised.

### Added

- **`Connector.CancelOptionIV(reqID int)`** in `pkg/ibkr`. Cancels an
  option-IV subscription previously returned by `SubscribeOptionIV` using its
  reqID — the chain-IV fan-out (`internal/daemon/handlers.go::collectExpiryATMIV`)
  now pairs every subscribe with this reqID-scoped cancel instead of the
  previous symbol-scoped `UnsubscribeMarketData(symbol)`, which under
  concurrent fan-out could no-op or rip down an unrelated streaming-quote
  subscription on the same underlier.

- **`errClientIDInUse` sentinel** in `pkg/ibkr/connection.go`. The reconnect
  path's "code 326 / client id already in use" classification is now done via
  `errors.Is`. Producers wrap with `%w`; consumers stopped substring-matching
  their own format strings, which had coupled the retry decision to the exact
  human-readable wording at two call sites separated by 400 lines.

- **`requestCtx(parent, method)` helper** in `internal/daemon/server.go`,
  factoring the per-method unary deadline out of `dispatch`. Lets a real test
  observe the child context's deadline rather than asserting (uselessly) that
  `context.Background()` has none.

### Changed

- **`Quote.DataType` is now plumbed from the live subscription** rather than
  hardcoded `"live"`. The daemon reads the per-reqID feed state via
  `Connector.GetMarketDataTypeForSymbol` while the subscription is still open,
  so consumers branching on `data_type` see the real value (live / delayed /
  frozen / delayed-frozen) instead of a constant.

- **`AccountResult.DataType`, `PositionsResult.DataType`, and
  `HistoryDailyResult.DataType` are `omitempty` and emitted empty.** These
  surfaces do not have a meaningful live/delayed dimension (account-summary
  is gateway-direct; historical bars are stored data; positions arrive from
  the portfolio stream, not per-symbol market data). The fields were
  previously hardcoded `"live"` — a lie that hid genuine feed-state issues
  from any renderer that branched on the value.

- **`dropSubscription` and `SubscribeMarketData` no longer hold `subMu`
  across `CancelMarketData`.** Both sites lift the cancel target under the
  lock, release `subMu`, then call into the rate-limited socket write — so
  the 30 s rate-limiter ceiling and the connection's `writeMu` no longer
  block every other subscription reader (tick handlers, `GetMarketData`,
  scan-row enrichment) for the duration of the cancel.

- **`InactiveSymbolStore` interface and `Connector.UseInactiveSymbolStore`
  unexported** to `inactiveSymbolStore` and `useInactiveSymbolStore`. The
  interface method signatures take the unexported `inactiveSymbolState`, so
  the contract was satisfiable only from inside the package — the public
  shape was a misadvertised extension point. Tests stay in-package and keep
  using the renamed entry.

- **`rpc.go` MarketDataType doc** now lists only the struct fields that
  actually carry it (`Quote`, `Frame`, `ChainResult`, `HealthResult`).
  Previously it named two fields (`PositionView.DataType`, `ScanRow.DataType`)
  that have never existed on the struct.

- **`internal/cli/cli.go::formatMoney`** doc no longer calls itself a "legacy
  entry point." It is a USD-only convenience used by renderers that work with
  intrinsically USD-only data (chain strikes, history rows, scan results) —
  not a deprecated form.

### Removed

- **Speculative / orphan exports in `pkg/ibkr`:**
  - `Connector.GetOptionQuoteMid`, `Connector.GetOptionParams`,
    `Connector.SetDerivedOptionIV`, `Connector.DrainOrderUpdates` —
    exported with zero non-test callers anywhere in the tree. Their
    write-only supporting state (`optQuoteMid` map + tick-handler writes,
    `optParams` map + writes, `orderUpdates` slice + `onOrderStatus` write
    site) went with them. The cascaded reduction trims ~70 lines from
    `connector.go` and removes two derive-mid blocks whose only consumer
    was the orphan getter.
  - `Connector.PrewarmContracts` + `PrewarmConfig` (and their dedicated
    file `prewarm.go` + `prewarm_test.go`). Only the test exercised them;
    the daemon prewarms differently via `handlers.go::prewarmPrevCloses`
    and `prewarmOptionGreeks`, which are unaffected.
  - `PoolConfig.EagerConnect` field and the whole eager-connect code path
    in `ConnectionPool.Start`. The field was never set to true anywhere —
    the daemon always uses lazy connect. The branch was unreachable in
    production.

- **Dead struct fields:** `Position.{VaR, MaxLoss, MarginRequired}` and
  `Order.{StrategyID, ParentOrderID, InstanceID}`. Declared on exported
  types in `pkg/ibkr/types.go`; never assigned or read by any caller.

- **Hand-rolled `maxInt(a, b int) int`** in `internal/daemon/handlers.go`,
  replaced by Go 1.21's builtin `max`. The `modernize` gate does not flag
  custom-named helpers — this was a human-review find.

- **`debug_handshake_test.go` and `gateway_test.go`** in `pkg/ibkr`. Both
  required a live Gateway on a specific port and `t.Skipf`'d on every CI
  run without one, contributing zero signal while shipping the appearance
  of coverage. The shared helper `buildHandshakeFrame` stays in
  `handshake_test.go` where the real handshake unit tests live.

- **Orphan promise in `scanner_params_test.go`** — the comment advertising
  a `TestParseScannerParametersXML_LiveFixture` that was never written.

### Fixed

- **`collectExpiryATMIV` no longer cancels with the wrong handle.** The
  previous `defer UnsubscribeMarketData(symbol)` either no-op'd (the common
  case, because `SubscribeOptionIV` does not install a
  `subscriptions[symbol]` entry) or — when an unrelated `quote --watch` was
  active on the same underlier — tore that quote subscription down out from
  under its owner. The fan-out at `chainExpiryWorkers` parallelism now uses
  the reqID-scoped `CancelOptionIV` so concurrent expiries on one symbol
  cannot interfere with each other or with anyone else.

- **`io.EOF` comparisons in the reconnect classifier** now use
  `errors.Is(err, io.EOF)` instead of `err == io.EOF`, matching the two
  other sites in the same file. Wrapped EOF from a future transport shim
  would otherwise have been silently misclassified.

### Tests

- **`TestRequestCtxAppliesUnaryDeadline` (new)** replaces the tautological
  `TestDispatchAttachesPerRequestDeadline`, which asserted only that
  `context.Background()` had no deadline — true by construction. The new
  test exercises `requestCtx` directly and verifies the child carries a
  deadline within ±1 s of `unaryDeadline(method)` while the parent stays
  untouched. A companion test pins the streaming branch returning the
  parent context unchanged.

- **`TestOpenSocketRemovesStaleSocketFile` rewritten.** The previous form
  could pass without exercising the stale-socket branch at all: closing the
  staging listener cleaned up the inode, so the fallback wrote a regular
  file (not a socket) and the assertion accepted EADDRINUSE as success.
  Now uses `(*net.UnixListener).SetUnlinkOnClose(false)` to deterministically
  stage a stale socket inode and dial-probes the freshly bound listener.

- **`TestOrderHandlersAlwaysRefuse` and
  `TestDispatchOrderVerbsClassifyAsTradingDisabled` (new)** in
  `internal/daemon/trading_disabled_test.go`. The build-tagged simulator that
  used to override these handlers was removed in v0.14, but no unit test
  pinned the always-refused behaviour — `TestTradingVerbsRefused` in
  `test/integration` only ran with a live gateway. These tests now backstop
  both the handler-level refusal (`errors.Is(err, ErrTradingDisabled)`) and
  the dispatcher-level wire classification (`rpc.CodeTradingDisabled`).

- **`isScannerTimeout` narrowed** to scanner-subscription-specific error
  shapes only. Generic `"context deadline exceeded"` and `"i/o timeout"`
  were dropped — those fire on any handler deadlock or socket drop, which
  the integration tests should fail on, not skip. `TestScanParamsReturnsCatalog`
  also lost its `t.Skipf` entirely: catalog requests are gateway-stored data,
  not subject to off-hours scanner-subscription warmup, so a timeout there
  is a real regression in the wire/parser path and must surface.

## v0.14.0 — 2026-05-14 11:05 CEST

Audit-driven cleanup: two portfolio-aggregate correctness fixes, plus ~5,000 LOC of subtraction across lifecycle scaffolding, dormant subsystems, and dead test suites. No behaviour change for the daemon or CLI; library consumers see the removed items disappear.

### Fixed

- **Portfolio aggregates honour the option contract multiplier from the wire.**
  `optionMultiplier` previously took a `PositionView` and discarded it, returning
  a hard-coded `100`. The wire already populates `PositionView.Multiplier` from
  `pos.Asset.Multiplier`, so for index options on
  multipliers other than 100 — NDX/SPX 100, mini-options 10, some indexes
  1000 — `effective_delta`, `dollar_delta`, and `daily_theta` were silently
  off by an integer factor. Helper now reads `p.Multiplier`, falling back to
  100 only when the wire didn't carry a value. New regression test
  `TestBuildPortfolioAggregatesHonorsMultiplierFromWire` pins the index-option
  case at `Multiplier=1000`.

- **`dollar_delta` is computed against the spot the Greeks were modelled at.**
  The aggregator's comment claimed it would "use the option's mark-side
  underlying if available, else fall back to PrevClose," but there was no
  mark-side branch — it always used PrevClose. After any overnight gap the
  number lied by the size of the gap (a 3% gap → a 3% lie). The greeks cache
  already captured the model-computation underlying alongside the per-leg
  Greeks in `greeksEntry.underlying` and just dropped it on the floor. New
  `PositionView.Underlying` field surfaces the captured spot to the aggregator
  via `fillOptionGreeks`; the aggregator prefers it and falls back to PrevClose
  only when the leg's Greeks tick didn't carry a spot. New regression tests
  cover the precedence and fallback paths.

### Changed

- Toolchain floor raised to Go 1.26. Internal modernization to Go 1.21–1.26
  idioms (`any`, `range N`, `maps.Copy`, `strings.SplitSeq` / `FieldsSeq`,
  `b.Loop`, `wg.Go`, `new(expr)`, `strings.Cut`, `fmt.Appendf`,
  `strings.Builder`, `max`). No behavior change. Build now needs Go 1.26+.
- Added `make modernize-check` gate (runs `go fix -diff` + `go tool modernize`).
  Wired into `make check` so idiom drift fails CI. Modernize version is pinned
  via the `tool` directive in `go.mod` — no `@latest` install in CI.
- **`internal/daemon/trading_disabled.go` no longer hides behind `//go:build !trading`.**
  The build-tag gate promised a `trading_enabled.go` counterpart for v2 that
  doesn't exist and isn't planned. Same dispatcher rejection
  (`MethodOrderPlace` / `MethodOrderCancel` → `ErrTradingDisabled`), now
  unconditional. README's safety section no longer claims a build tag exists.

### Removed

First wave — lifecycle scaffolding never wired through:

- **`Connector.PlaceOrder(*Order)` simulator stub.** Comment said `// For now,
  simulate order placement`; status got stamped `Submitted` without touching
  the wire. Library consumers should call `Connector.SubmitOrder` (the real
  wire path, unchanged). README's protocol-coverage table and `pkg/ibkr/doc.go`
  now name `SubmitOrder` instead of `PlaceOrder`. The dependent
  `Connector.validateOrder` (only called by the deleted stub) is gone too.
- **`OrderManager` + `OrderFill` + 12 methods + `isOrderOpen`.** Parallel
  in-memory order tracker; zero non-test callers. The Connector's own
  `openOrders` map handles tracking.
- **Two `AccountSummary` shapes collapsed to one.** `Connector.GetAccountSummary`
  (returning `*AccountSummary`) and its parser `buildAccountSummary` were
  shadowed by `Connector.RequestAccountSummary` (returning `*RawAccountSummary`)
  the daemon actually uses. The two parsers also disagreed subtly (one invented
  `BuyingPower` from margin if absent). Live path unchanged.
- **`IBKRStatus` enum + maintenance-window detector** (`pkg/ibkr/connector_status.go`).
  4-state coarse status that wrapped the existing 5-state `ConnectionStatus`;
  zero non-test callers.
- **`DBInactiveSymbolStore` Postgres-backed inactive-symbol store.** Zero
  callers; `go.mod` carried no SQL driver. The `InactiveSymbolStore` interface
  stays — library consumers can still implement it.
- **`Connector.GetStatus` / `GetSubscriptionStats` / `GetErrorStats` +
  `recordError` + the `errMu`/`errTotals`/`errEvents` plumbing.** A "system
  status endpoint" that doesn't exist in this binary; everything fed it is
  now removed.
- **`MarketPhase` type + 6 constants + `FreshThresholdForPhase`.** Zero
  callers, including tests.
- **`GatewayBootstrapper` interface, `GatewayBootstrapFunc` adapter, and the
  Connector retry branch.** The hook field was wired through `ConnectorConfig`
  → `Connector.gatewayBootstrapper` → a retry-on-lease-failure call path —
  but no production code ever assigned it. The daemon autospawns via
  `internal/dial/autospawn.go` instead.
- **`ConnectionConfig.ClientIDIncrement`.** Documented as `1=linear, 2=exponential`
  but `Connect` always did `currentClientID++`. Setting it to 2 had no effect.
- **Daemon `cache` package** (`internal/cache/`). The package held two
  storage primitives: `JSONCache` for contract details (`Put`-only — daemon
  never read; the Connector has its own contract cache) and `InactiveStore`
  (opened, threaded through, `Flush`ed on shutdown — never `Mark`ed and
  never read). Both removed; the package is empty so the directory is too.
  Files at `~/.local/state/ibkr/contracts.json` and `inactive.json` from
  prior daemons can be deleted by hand — they're no longer touched.

Second wave — dormant subsystems flagged during cleanup:

- **Wire interceptor's override path.** `ApplyOutboundOverrides`,
  `OverrideOperation`, `messageOverride`, `applyOperations`, the `autoApply`
  bit, the `overrides` map, the `IBKR_WIRE_MAX_AUTOFIX_ATTEMPTS` env var,
  and `HandleParserError` (with its `ParseError` type and the
  `reportParserError` Connection method that fed it). Production used
  passive recording only; the override machinery sat behind an `autoApply`
  bit no production caller ever flipped, with a doc-comment admitting
  "preserved so future tooling can attach." Per CLAUDE.md "no speculation."
  Passive recording (`RecordInbound` / `RecordOutbound` / ring buffer +
  optional JSON-lines persistence via `IBKR_WIRE_LOG_PATH`) is unchanged.
  The orphan `encodeFromFields` helper in `Connection` (only consumed by
  the deleted re-encode path) goes too.
- **Execution-report family.** `RegisterExecutionListener` /
  `RegisterCommissionListener` / `Connector.RequestExecutions` /
  `Connection.RequestExecutions`, the `ExecutionReport` /
  `CommissionReport` / `ExecutionFilter` types, the parsers
  (`parseExecutionReport`, `parseCommissionAndFees`,
  `decodeExecutionDetailsProto`, `decodeExecutionDetailsEndProto`,
  `parseExecutionDetailsPayload`, `parseExecutionFields`,
  `parseContractFields`, the surrounding protobuf-decode helpers in
  `protobuf_decode.go`), the dispatcher cases for `msgExecutionData` /
  `msgExecDetailsEnd` / `msgExecutionRequestAck`, the `Connector`'s
  `execListeners` / `commListeners` / `installExecutionHandler` /
  `installCommissionHandler` / `dispatchExecutionReport` /
  `dispatchCommissionReport` / `snapshotExecutionListeners` /
  `snapshotCommissionListeners` / `logError`, plus the dormant
  `tryDecodeProtoMessage` codepath and seven now-orphan IBKR server-version
  / message-id constants. Plumbed end-to-end but zero non-test consumers;
  `pkg/ibkr/doc.go`'s "Protocol coverage" never advertised it.
- **`google.golang.org/protobuf` dependency.** The execution family was
  the only consumer; `go mod tidy` removed it. `pkg/ibkr` now has zero
  third-party Go dependencies on its hot path.
- **`pkg/ibkr/testdata/reqmktdata_{index,option,stock}_sv176.bin`** plus
  the two Python generator scripts (`generate_reqmktdata_fixtures.py`,
  `generate_reqcontractdata_fixture.py`). Committed years ago, never
  consumed by any Go test, no Make target. Undiscoverable dev tools.

Third wave — test suites for surfaces the binary refuses or doesn't exercise:

- **Order-test suites that test code the `ibkr` binary refuses.** The whole
  of `pkg/ibkr/orders_test.go` (~559 LOC: `TestOrderPlacement`,
  `TestOrderValidation`, `TestLiveOrderFlow`, `BenchmarkOrderValidation`,
  `setupTestConnection`) and `pkg/ibkr/connector_orders_test.go` (~411 LOC:
  `TestConnectorOrderFlow`, `TestOrderMessageEncoding`,
  `TestOrderValidationExtended`, `BenchmarkOrderPlacement`). Big suites
  gated on `testing.Short` + `IBKR_RUN_ORDER_FLOW=1` + `skipIfLiveTrading`,
  with mostly `t.Logf`/`t.Skip` assertions even when they DO run, against
  a feature `internal/daemon/trading_disabled.go` refuses unconditionally.
  The integration test `TestTradingVerbsRefused` pins the actual binary
  contract; that's the one that matters. `connection_orders_test.go`
  shrinks to a single regression — `TestPlaceOrderDoesNotSendDoubleMaxSentinels`,
  the v0.7-era wire-shape pin worth keeping for downstream forks /
  clean-room ports. `skipIfLiveTrading` + `isLiveTradingEnv` helpers in
  `testenv_test.go` go with the suites (no other callers).

- **`TestRequestAccountSummary_HappyPathParsesSummary`** in
  `pkg/ibkr/account_summary_test.go`. 50 lines of careful scaffolding
  followed by an unconditional `t.Skip` admitting "orchestration test
  deferred to integration." Parser logic is already covered by the four
  `TestParseAccountSummary_*` siblings. Misled future readers into
  thinking happy-path orchestration was covered. (Side fix:
  `TestRequestAccountSummary_TimeoutDoesNotLeakGoroutines` snapshots the
  goroutine baseline AFTER constructor setup — the leak detector now
  measures only per-call leaks, not pre-existing rate-limiter
  goroutines that the deleted test had been polluting the baseline with.)

- **`TestHandlerRegistration_NoRaceCondition` and three sister tests**
  (`pkg/ibkr/connector_handler_race_test.go`, ~267 LOC,
  `TestConnector_HandlersRegisteredBeforeReady`,
  `TestConnector_EarlyMessageHandling`,
  `TestConnector_ConcurrentHandlerRegistrationAndMessages`). Tests
  manually pulled handler closures from `mockConn.msgHandlers` and called
  them directly, bypassing the production read-loop / dispatch path
  where any real registration race would actually live. Test names
  promised concurrency coverage they didn't deliver — a future race
  in `Connection.Run` / `processMessage` would have passed every one
  of them. If a real race-test is wanted later, drive `Connection.Run`
  against a `net.Pipe`.

- **`TestSkillDocumentsEveryCommand`** in `internal/cli/cli_test.go` plus
  the `skillExcluded` map. Greped SKILL.md for the literal `` `ibkr <name> ``
  substring per CLI command — a brittle prose-pattern check that fails on
  honest doc rewords and passes on subtly-wrong rewordings. The structured
  parity gate in `internal/mcp/tools_test.go::TestParity` is the one that
  matters (wire-surface drift, not prose).

- **`pkg/ibkr/protocoltest/` package** plus `cmd/matrix/main.go`
  (~850 LOC). Advertised as a "wire-format encoder/decoder spec used by
  unit tests," but `TestEncodeMessageVariants` only checked byte-length
  sanity and the null delimiter — no decode round-trip, no comparison to
  the production `Connection.encodeMsg`. The captured-fixture pattern
  in `pkg/ibkr/wire_fixtures_test.go` + `scanner_test.go::TestParseScannerData_LiveFixture`
  is what actually catches wire regressions, and it never imported
  `protocoltest`. A future wire-spec contract test (one that diffs
  `EncodeMessage` against `Connection.encodeMsg`) is welcome — but this
  package wasn't that test.

### Documentation

- **README** picked up four drift fixes: `Connector.GetPositions` (deleted in
  v0.12.5), `Connector.PlaceOrder` (now `SubmitOrder`), `go install` Go
  floor (1.25 → 1.26 to match `go.mod`), and the safety-layer description
  (no more `//go:build !trading`).
- **`pkg/ibkr/doc.go`** protocol coverage header updated; order-placement bullet
  and read-only-safety section now point at `SubmitOrder` and describe the
  daemon dispatch refusal accurately.
- **README troubleshooting** picks up an entry for the wire-capture
  diagnostic env vars (`IBKR_WIRE_INTERCEPTOR`, `IBKR_WIRE_LOG_PATH`,
  `IBKR_WIRE_RING_SIZE`, `IBKR_PACKET_LOG_TEMPLATE`) — all four are off
  by default, were silently consulted at runtime, and previously had no
  user-facing documentation.
- **SECURITY.md** gains a "Diagnostic data sensitivity" section
  spelling out what the wire-capture files contain (account IDs, contract
  identifiers, P&L) and how to handle them when sharing for debugging.
- **`internal/rpc.PositionsListParams`** doc-comment corrected: it
  previously said "v1 ignores fields" even though the daemon honours both
  `Symbol` and `Type` filters.

## v0.13.0 — 2026-05-13 21:37 CEST

Drift-cleanup minor. Bundles the patch-class fixes that surfaced during
the v0.12.3 design-system rollout and the v0.12.4 AVG COST audit with
two wire-shape additions: per-row `currency` on scan results and
`daily_theta_currency` on the portfolio aggregate. Both wire changes
are additive (`omitempty`) — old MCP / JSON consumers keep working
without changes.

### Fixed

- **`ibkr positions` AVG COST on options actually normalises to per-share now.** The v0.12.4 fix shipped a SecType check against `"OPT"`, but the daemon stamps `PositionView.SecType` with `string(pkg/ibkr.AssetTypeOption)` — the full word `"OPTION"`. The check never matched in production, so every option row continued to render the per-contract premium next to a per-share Mark. The hand-written unit tests used `"OPT"` to match the buggy renderer, so the suite stayed green while the live CLI was wrong. The renderer now compares against `rpc.SecTypeOption` (the canonical wire value, hoisted into the rpc package so future drift surfaces at the constant); the tests use `STOCK` / `OPTION` to mirror the actual wire shape; a new "OPT short form returns raw" case pins the legacy literal as a no-op so a future revert can't quietly re-introduce the bug.

- **`ibkr size` no longer stamps the base-currency symbol on quote-currency values when `--fx ≠ 1`.** The v0.12.3 design-system rollout switched `size` from `formatMoney` (hardcoded `$`) to `env.formatMoneyNegCcyRight(v, ccyBase, …)` for visual consistency. The labelling was correct for the common `--fx 1.0` case (base == quote) but became actively misleading when `--fx 1.085` (EUR account sizing a USD trade): `Risk in quote ccy`, `Per-share risk`, `Notional`, `Max loss at stop`, and `Max gain at target` all rendered with the EUR symbol on values that were actually in USD. Fix: quote-currency lines render bare via `formatMoneyBare` when `fx ≠ 1`; base-currency lines keep the symbol; a new "Max gain in base ccy" line surfaces `reward_base` (already in the JSON wire shape, never rendered before) so the user can compare reward to risk in matching currencies.

- **`ibkr positions --by underlying` no longer reserves dead width on the CHANGE/GREEKS column.** Previously hardcoded to 27 cells (sized for the full Greek tuple). When the daemon's Greeks pipeline goes silent — model-computation tick OOH, illiquid leg, busy subscribe slots — every option row falls to a 15-cell placeholder, leaving 12 cells of trailing whitespace before MKT VALUE on every option row. The column now sizes itself to the widest cell actually rendered in this call: header width (15) as floor, full Greek tuple (27) as ceiling. Captured-Greeks layout unchanged; unavailable-Greeks layout much tighter.

### Changed

- **JSON schema docs catch up to several releases' worth of wire-shape additions.** `skills/ibkr/schemas.md` had drifted since v0.10.x: account schema showed a phantom `"profile": "live"` field the daemon doesn't emit and was missing `currency_exposure[]` entirely; positions schema was missing `multiplier` (which v0.12.4 added and is the divisor a JSON consumer needs to reproduce the per-share AVG COST normalisation), per-leg Greeks (`delta`/`gamma`/`theta`/`vega`), the per-leg option market data (`option_bid`/`option_ask`/`option_prev_close`/`iv`), the stock-side prev-close/day-change/FX columns, and the entire `portfolio` aggregate block. `SKILL.md`'s positions example also showed `avg_cost: 6.82` (per-share) for an option in conflict with the schema's correctly-shaped per-contract value (`682.0`). Both files now document the existing fields accurately, with explicit per-share / per-contract guidance on `avg_cost` and a note pointing JSON consumers at `multiplier` as the divisor. New text in both files documents the SecType wire-value convention (`STOCK`, `OPTION`, ... — full word, not three-letter short form) so v0.12.4-class drift is harder to repeat.

- **`rpc.SecType*` constants** for `STOCK` / `OPTION` / `FUTURE` / `INDEX`. The daemon fills `PositionView.SecType` from the `pkg/ibkr.AssetType` enum, whose stringified values are these full words. Comparing against the constants instead of literal strings prevents the v0.12.4-class "two callers, two literals" failure mode. Call sites updated: `internal/cli/positions.go` (`avgCostPerShare`), `internal/cli/positions_test.go` (every case), `internal/daemon/handlers.go` (`optionGreeksKey`), and the `cmd/_preview` fixture. `ContractParams.SecType` (the request-side shape, which uses the IBKR API's three-letter short form `STK`/`OPT`/`FUT`/`IND` — a different path) gains a doc-comment that spells out the asymmetry explicitly.

- **`rpc.Quote.IV` / `rpc.ScanRow.IV` / chain IV fields explicitly documented as decimal fractions.** Unit conventions were consistent across every renderer but absent from the Go doc-comments — only the test suite pinned them. `IV` is a decimal fraction (`0.247` = 24.7%); `ChangePct` is in percent units (`0.70` = 0.70%). Both convention notes now live on the `Quote` and `ScanRow` type comments where any new MCP / JSON consumer would look first.

- **`make check` gofmt gate scopes to git-tracked files** (via `git ls-files`) instead of walking the whole tree. Gitignored paths — Claude Code agent worktrees at the repo root (`optimistic-newton-*-*`), `bin/`, `dist/`, etc. — no longer trip the gate when they happen to contain unformatted Go files. Same scope on `make fmt` so the two stay idempotent.

### Added

- **`rpc.ScanRow.Currency`** (ISO-4217). IBKR's scanner subscription already returns each row's contract currency in `pkg/ibkr.ScannerRow.Currency`; the daemon now threads it through to the rpc-level `ScanRow`. Renderer uses it to pick the right symbol (`$` / `€` / `£` / `¥` / ISO code for the rest). Empty currency falls back to `$` so consumers reading older daemon output keep working. Fixes the hardcoded-`$` rendering for non-US ad-hoc scans (`--exchange STK.EU.IBIS`, `STK.HK`, `STK.LSE`, etc.).

- **`rpc.PositionsPortfolio.DailyThetaCurrency`** (ISO-4217 or `"MIX"`). Mirrors the existing `DollarDeltaCurrency`: a single ISO code when every theta-bearing option leg agrees on currency, `"MIX"` when the book mixes currencies (in which case the renderer prints "(mixed currencies)" and skips the symbol — the sum is undefined). For a USD-only book the value is correctly `"USD"` so the renderer no longer hardcodes `$`. Tracked independently from `DollarDeltaCurrency` because the contributing leg sets can differ (a leg can have theta but not delta, or vice versa, depending on which model-computation ticks the gateway delivered within budget).

## v0.12.5 — 2026-05-13 09:20 CEST

Cleanup release. The v0.12.4 audit surfaced that `Connector.GetPositions` had no callers anywhere in the repo — every position read goes through `GetCachedPositions` → `convertIBKRPositions`. The two functions weren't equivalent: `GetPositions` sent a fresh `reqPositions` to the gateway, which would actively clear the cache populated by the streaming `RequestAccountUpdates` subscription and lose mark/value/P&L. Anyone who wired through it would have got snapshot positions with no live prices, on a connection whose streaming state was now broken. Deleted. No flag changes, no behaviour change for the daemon, no API change anyone is using.

### Removed

- **`Connector.GetPositions` (~115 LOC).** Old snapshot-based positions API, superseded by `GetCachedPositions` during the v0.10.x refactor that introduced `RequestAccountUpdates` streaming. The function did three problematic things: (1) called `conn.RequestPositions()` which clears the cache the streaming subscription populates — calling it would have left the daemon's portfolio state corrupt until the next gateway push; (2) waited up to 15 s synchronously for `positionEnd` — fine for a one-shot CLI but wrong for a long-lived daemon; (3) contained the off-by-100× synthetic-P&L fallback that v0.12.4 already removed in case anyone wired through it. Doc-comment references in `RequestAccountUpdates`, `convertIBKRPositions`, and `pkg/ibkr/doc.go` were updated to point at `GetCachedPositions` as the canonical positions read.

## v0.12.4 — 2026-05-13 08:57 CEST

Two `AvgCost` plumbing fixes from an audit pass: the visible `AVG COST` column on option rows now normalises to per-share, and a latent off-by-100× synthetic-P&L fallback in an unused code path is gone. JSON output stays IBKR-faithful; only the rendered column normalises.

### Fixed

- **`AVG COST` on options now reads in per-share units.** IBKR's `averageCost` field in `msgPortfolioValue` is per-share for stocks but per-contract (multiplier-inclusive) for options — so a $3.00 premium call comes off the wire as `300.00`, which renders as `$300.00` in the AVG COST column right next to a `$3.00` Mark. Looks broken; isn't broken. The renderer now divides by the contract multiplier on OPT rows before formatting (`avgCostPerShare` in `internal/cli/positions.go`), so the columns now share a unit. Stocks unchanged. `PositionView.Multiplier` was added to the JSON schema so consumers reading JSON directly can do the same normalisation; the field is set to 1 for stocks, 100 for standard equity options, and whatever the gateway reports for index/futures options. The raw `avg_cost` field stays IBKR-faithful (per-contract on OPT) — no silent unit change in the wire shape. Seven table-test cases in `internal/cli/positions_test.go` cover STK, OPT-100, OPT-1000, missing multiplier (returns raw, no div-by-zero), missing SecType (defensive — no OPT assumption), and a negative cost. Preview fixtures in `cmd/_preview/main.go` were updated to mirror real wire data (per-contract AvgCost + Multiplier set) so the visual preview matches what the daemon serves.

- **Latent off-by-100× in `Connector.GetPositions` removed.** That function carried a fallback that synthesised `UnrealizedPnL` when IBKR reported zero: `(currentPrice - AverageCost) × position × multiplier`. Fine for stocks (both values per-share, mult 1). Catastrophically wrong for options — `currentPrice` is per-share but `AverageCost` is per-contract on OPT, so the formula effectively subtracted a per-share number from a per-contract number, then multiplied by 100. On a long AAPL $210C bought at $5.10/share showing zero P&L, the synthesised value was on the order of −$30,400. IBKR sends `UnrealizedPNL` directly on every portfolio update, so the fallback also wasn't necessary — the wire-reported value is authoritative, including a genuine zero. `Connector.GetPositions` has no remaining callers (the daemon uses `GetCachedPositions` → `convertIBKRPositions`, which never had this fallback), so the bug was never reachable in production — but leaving it in the code was a footgun for any future caller that wired through. New regression test `TestConvertIBKRPositionsPassesUnrealizedPNLThrough` in `pkg/ibkr/connector_positions_test.go` pins the live path's behaviour: a wire-reported zero stays zero, no synthesis allowed.

## v0.12.3 — 2026-05-13 08:45 CEST

Patch release. Every CLI renderer now follows the same visual language: dim column headers with a dim rule beneath, right-aligned money columns so decimal points line up, bold reserved for the single hero number per screen, sign-coloured P&L, em-dash placeholders for missing data (never a fabricated zero). Two daemon-side fixes ride along: the FX-sensitivity line stops printing the literal `BASE` pseudo-currency, and the per-leg Greeks cache now expires negative entries fast enough to recover from a cold-start miss.

### Fixed

- **`ibkr positions` no longer prints literal `BASE per +1% FX`.** The portfolio FX-sensitivity line now names the actual base currency (e.g. `EUR per +1% FX`). The daemon resolved the base from a bare `Currency` tag in the streaming account-summary map, but IBKR populates that tag with the literal string `"BASE"` (the gateway's pseudo-currency name, not the account's real base), so `FXBaseCurrency` came back as `"BASE"` and the renderer dutifully printed it. The resolver now scans the `$LEDGER:ALL` rows for an `ExchangeRate_<ccy>=1.0` entry — the currency whose rate is exactly 1.0 is the base by definition — and only uses the `Currency` tag when its value isn't the literal `"BASE"`. Five regression tests in `internal/daemon/fx_decorator_test.go` cover the pseudo-currency case, a real-currency `Currency` tag, the `ExchangeRate`-only fallback, the no-signal case (returns empty, never invents a default), and the empty/pre-handshake map.

- **Greeks cache recovers from a cold-start miss.** A cold daemon's first prewarm call commonly fails to receive option model-computation ticks (msg 21 tickType 13) within the 2.5 s budget — the option-tick pipeline takes a few seconds to settle on a fresh connector. Under the previous single 60 s TTL, that one transient miss negative-cached every leg and locked retries out for a full minute. Negative entries now expire after 10 s (`greeksNegativeTTL`); positive entries keep the existing 60 s. A retry after a cold-start miss can now re-subscribe within 10 s and capture the live values once the connector has settled. Positive cache behaviour is unchanged — back-to-back invocations during a decision pause still cost zero gateway round trips. New test `TestGreeksCacheNegativeTTLShorterThanPositive` pins the asymmetry: at the same stale age a negative entry must miss while a positive entry must hit.

### Changed

- **Every CLI renderer now speaks one visual language.** The conventions established in v0.12 for `ibkr account`, `ibkr positions --by underlying`, and the `ibkr chain` expiry list have been propagated across the surface: `ibkr positions` (flat stocks/options tables) splits into `renderStocksTable` + `renderOptionsTable` with dim column-header + rule and right-aligned money columns; the `ibkr chain --expiry` strike grid bolds the ATM strike (the single hero per grid) and dims the group/column headers; `ibkr quote` snapshot and `--watch` headers gain the dim header + rule; `ibkr history`, `ibkr scan <preset>`, `ibkr scan list`, and `ibkr scan params` all adopt the same column-header treatment; `ibkr size` right-aligns money to a single column edge and bolds Shares (the sizing tool's whole answer); `ibkr status` extracts a `renderStatusText` so the preview tool can reach it, colours the state suffix by severity (degraded → yellow ⚠, starting → dim, ok → plain), bolds the `Connected:` value, and dims the daemon-log hint. The `formatRange52w` helper had a dead branch (both arms returned the same dim-wrapped string) that's been collapsed. No flag changes, no wire-shape changes, same data, no fabrication of zeros where data is missing — em-dashes everywhere a value couldn't be captured. The `cmd/_preview` tool gains screens for every newly-styled view so a single `go run cmd/_preview/main.go all` capture demonstrates the full visual language; the chain strike-grid caption was also corrected (was about "Greeks" but the view only shows IV).

- **Smaller binaries.** `make build` and `make release-binaries` now pass `-s -w` to the linker, which strips the external symbol table and DWARF debug info. The `bin/ibkr` artefact drops from 9.6 MB to 6.5 MB on darwin/arm64 (~32%); release tarballs shrink proportionally. What's traded away: external debuggers (`delve`), `go tool nm`/`objdump`, and third-party profilers can no longer symbolicate the binary. Go panic stack traces remain fully readable — the runtime carries its own function metadata, separate from the symbol table. Startup time is unchanged; this is purely a size optimisation. Same convention used in Docker, Kubernetes, and most production Go binaries.

## v0.12.2 — 2026-05-12 22:05 CEST

Fix release. Five defects from a code-review pass on v0.12.1, all small, all with regression tests in the same change. No flags removed, no wire shapes broken, no behaviour change for existing successful calls — the changes either close a silent leak, harden the daemon against hostile/buggy clients, or move CI to match the README's gating promise.

### Fixed

- **`cancel` RPC actually cancels now.** `rpc.MethodCancel = "cancel"` was declared and `handleQuoteSubscribe` carefully registered each stream into `s.streams[req.ID]` so a peer could cancel it — but the daemon's dispatcher had no case for the method, so every `cancel` request came back `unknown_method` and the `subEntry` refcount stayed held until the client's TCP socket EOFed. For long-lived MCP clients that subscribe many resources, that's the difference between releasing IBKR market-data slots on-demand and burning them until the session ends. Added the dispatcher case plus `handleCancel` (rejects empty/unknown ids with classified `bad_request` — silent success would mask client-side bugs). Two regression tests cover the happy path and the unknown-id path. Live smoke against the running daemon now returns `{"ok":false,"error":{"code":"bad_request","message":"no active stream with id …"}}` for unknown ids instead of `unknown_method`.

- **`UnsubscribeMarketData` is case-insensitive.** `SubscribeMarketData` upper-cases the symbol before storing it in `c.subscriptions`; `UnsubscribeMarketData` did not, so `Unsubscribe("aapl")` after `Subscribe("aapl")` was a silent no-op — the IBKR-side `reqMktData` line stayed open and ate one of the ~100 subscription slots until the connection bounced. Hits anyone forwarding user-typed symbols straight through without pre-normalising. One-line fix in the library plus a regression test (`TestUnsubscribeMarketData_CaseInsensitive`) that pins the contract.

- **Bundled settings now allow `ibkr size`.** `settings/ibkr.settings.json` listed every read-only verb in `permissions.allow` except `Bash(ibkr size*)` — the position-sizing helper that shipped in v0.11. Users who copied the file into `~/.claude/settings.json` (a path the README explicitly recommends) got a permission prompt every time they ran `ibkr size`. The SKILL.md frontmatter had it; settings did not. One-line addition.

### Security

- **Daemon survives handler panics and oversize frames** — closes two latent denial-of-service surfaces on the Unix-socket RPC server. `serveConn` used `bufio.ReadBytes('\n')` with no upper bound, so a peer sending a newline-free megabyte would grow the read buffer until OOM. The dispatcher had no panic recovery, so a `json.Marshal(NaN)` or any other handler panic would unwind through the per-connection goroutine and disconnect every other client sharing the listener. Added a 1 MiB per-frame cap (`readBoundedLine` + `errFrameTooLarge`) — well above any real CLI/MCP payload — and a `defer recoverHandler(...)` in `dispatch` that converts a panic into a classified `internal` error on the request's own id, with the full stack trace landing in the daemon log for postmortem. Five regression tests: two unit tests on the bounded reader (rejects oversize, accepts at exactly the cap), two on the recover helper (writes error response, tolerates nil request), one end-to-end on `serveConn` that pushes a 2 MiB blob through a `net.Pipe` and asserts a classified `bad_request` response without OOM or hang.

### Changed

- **CI now invokes `make check && make test`, not an inlined re-implementation.** The README labels `make check` and `make test` as the binding gates — but CI re-implemented gofmt/vet/staticcheck/govulncheck inline and skipped `plugin-check` and `parity-check` entirely. The MCP↔CLI drift test (`parity-check`) ran only by side effect of `go test ./internal/...`; the plugin-manifest validation never ran in CI at all. The new CI workflow shells out to `make check CHECK_DEPS=parity-check`, `make test-pkg`, and `make test-daemon`, with `CHECK_DEPS` introduced in the Makefile as the documented escape hatch for environments without the `claude` CLI on PATH (the parity gate stays strict). `make check` and `make test` are now single-source-of-truth gates: a contributor's local run is the same gate CI applies. Test timeouts in `test-pkg` and `test-daemon` bumped to match the previous CI values (180 s / 240 s / 420 s) so the consolidation doesn't tighten anything CI was depending on.

## v0.12.1 — 2026-05-12 21:36 CEST

Bug-fix release. The headline feature from v0.10.0 — per-leg option Greeks on `ibkr positions` — has been quietly broken since the IBKR gateway rolled forward to server version 165 or later. The handler that parses the model-computation tick was reading the wrong field as `reqID`, so every Greek the gateway sent landed on a key nobody was looking up, and `greeks_coverage` came back 0/N on every call. That's fixed here, alongside two related issues that compounded the symptom and one zombie-position bug. Three new optional fields show up on each option row in JSON: `option_bid`, `option_ask`, `option_prev_close`, plus `iv`. No flags or wire shapes were removed; existing consumers see the same output plus those four optional fields.

### Greeks now arrive and get routed to the right contract

`pkg/ibkr.handleOptionComputation` decoded tick 21 (model-computation Greeks) using offsets that only matched the pre-server-version-165 wire layout — `fields[2]` was treated as `reqID`, `fields[3]` as `tickType`. Modern gateways send `[msgID, reqID, tickType, tickAttrib, impliedVol, delta, optPrice, pvDividend, gamma, vega, theta, underlyingPrice]`, so the handler was reading `tickType` (10/11/12/13) as the reqID. That ID isn't in the connector's option-request map, so the handler exited early and the Greek values fell on the floor. Result: `greeks_coverage: 0` on every option-bearing positions call, including the agent-feedback example. Fixed by reading `reqID` at `fields[1]` and `tickType` at `fields[2]`. New regression test in `connector_greeks_test.go` (`TestHandleOptionComputationWireOffsetIsAtFieldOne`) pins the wire offset so a future revert can't silently re-introduce the bug. Existing handler tests were updated to use the modern layout — under the old layout the test rows happened to align by coincidence, which is part of why the bug shipped.

### Held options skip the slow contract round-trip

`SubscribeOption` resolves each option's ConID via `reqContractData` before requesting market data. That round-trip can take a few hundred ms when the gateway is warm — but under load it sometimes silently times out, and the code then tries a second exchange, eating the full 10 s before giving up. For a 13-leg book that wipes the 30 s positions deadline before Greeks can be requested at all. The fix is honest: `msgPortfolioValue` already carries the full contract spec (ConID, exchange, trading class) for every held position, so the daemon now seeds the option-contract cache from portfolio data as it arrives. `SubscribeOption` hits cache for held positions and skips the round-trip entirely. New test `TestHandlePortfolioValueSeedsOptionContractCache` covers it.

### Per-leg option market data exposed in JSON

Each option row in the `positions` response now carries four new optional fields populated from the per-leg market-data subscription the daemon already opens for Greeks:

- `option_bid` / `option_ask` — the option contract's own bid and ask, not derived from the underlying. The mark sits between them. When the spread is wide on illiquid contracts (RDDT $185C, GME $30C), the mark may not be tradable — these two fields are how callers can tell.
- `option_prev_close` — the option contract's own previous regular-session close (tick 9 from the option's own market-data feed). The existing `prev_close` field on option rows continues to carry the underlying's prev close for backward compatibility, which the agent feedback correctly flagged as confusing. The new field is the one to use for option-level day-over-day P&L.
- `iv` — the implied volatility from the model-computation tick, as a fraction (0.30 = 30%).

All four fields are nil-omitted when the subscription didn't capture them in the budget — no fabricated zeros.

### Delisted positions no longer inflate `effective_delta`

A held delisted ticker (ZVZZT plays the zombie in the test book) arrives via `msgPortfolioValue` with mark=0 — the gateway streams the position but rejects market-data subscriptions for it. On the first `positions` call after daemon start, the connector hasn't yet flagged the symbol inactive, so the zombie contributed its full share count (20 000 in the test book) to `effective_delta`. The second call would correctly exclude it once the inactive flag landed, so the same daemon reported wildly different effective deltas back-to-back. `buildPortfolioAggregates` now skips stocks with mark ≤ 0 from the aggregate; the position row still renders with mark=0, which is the honest answer. New test `TestBuildPortfolioAggregatesExcludesZombieStocks` covers it.

### Other notes

- `optionGreeksBudget` was 1.5 s; bumped to 2.5 s to give the gateway a comfortable margin once Greeks actually flow. Per-leg observed latency on the test book was 750–1100 ms in cache-warm conditions; 2.5 s leaves room without blowing the 30 s positions deadline (4-way parallel × 13 legs × 2.5 s worst case = 8.1 s).
- The wire-decode fix means `handleOptionComputation` now reads `fields[3]` as `tickAttrib` (option-computation flags). The field is parsed but not yet consumed; we'll wire it through to the renderer if it turns out to carry information worth surfacing.

## v0.12.0 — 2026-05-12 07:45 CEST

Four scanner-track changes: an ad-hoc scan path that doesn't require editing config, per-row enrichment (last / change / volume / IV / 52w instead of bare symbols), a fresh seven-preset default set validated against the live gateway catalog, and two hardening fixes (wire-frame cap, status/scan readiness). Plus a test-harness orphan-prevention fix for `make test`. Wire shapes back-compatible (the existing `last`/`change`/`volume` fields on `rpc.ScanRow` became pointers — `omitempty` drops nil same as zero). The default `[scans]` map changed — see the migration note below.

### Scanner subscription timeout bumped 20 s → 35 s; clearer error on cold-start

The wire-level scanner-subscription timeout was 20 s — fine during RTH, too tight off-hours when IBKR's scanner farm needs 25-45 s to warm up for the time-of-day-dependent scanCodes (HIGH_OPEN_GAP, TOP_PERC_GAIN, HIGH_OPT_IMP_VOLAT_OVER_HIST, HOT_BY_OPT_VOLUME). Bumped to 35 s. The timeout error text now says *"scanner subsystem did not respond within Ns (often a cold-start off-hours; retry in a few seconds, especially for HIGH_OPEN_GAP / TOP_PERC_GAIN / option-IV scans)"* instead of the previous "scanner timed out after Ns" so users know retry is the right response. Daemon `MethodScanRun` ceiling raised 30 → 75 s and the CLI per-invocation budget for `scan` raised 60 → 90 s so the daemon's classified error reaches the user instead of a socket timeout. The matching `Scan.Timeout` field in `config.toml` still overrides the default — useful for users who want to fail fast or wait longer per preset.

### `ibkr scan` rows now carry market data, not just symbols

IBKR's `reqScannerSubscription` protocol returns only `rank` + `symbol` per row (plus three free-text fields that are empty for the common scan types — verified at the wire level for `MOST_ACTIVE` and `HOT_BY_VOLUME` against server v203). v0.11 surfaced that bare leaderboard verbatim, which made the output essentially useless: a list of tickers with no way to tell whether they were up or down, liquid or illiquid, near 52-week highs or lows. v0.12 enriches each row by issuing parallel `Hold`-based market-data subscriptions in a bounded worker pool (20 concurrent × 6 s per-row window), then merging the resulting ticks back into the row before serialisation. Fields added to `rpc.ScanRow`: `last`, `prev_close`, `change`, `change_pct`, `volume` (compact K/M/B in the text renderer), `iv` (averaged option IV from generic tick 106 — fraction, 0.234 = 23.4%), `week_52_high`, `week_52_low`. The text renderer adds matching columns with green/red colour on `change_pct` and dim 52w range, identical width/colour conventions to `ibkr quote` so the eye doesn't have to re-train. Nil fields stay nil — no fabricated proxies, em-dash in the text renderer — which is the load-bearing read: off-hours, most ticks don't arrive, and the honest column is empty rather than misleading. Enrichment happens daemon-side so MCP / JSON consumers see the same enriched payload as the text renderer.

Plumbing: `pkg/ibkr/connector.go` `Subscription` struct gains `Week13/26/52Low/High` and `IV`; `handleTickPrice` switch extended for tick types 15-20; `handleTickGeneric` for tick 106 now also writes to the subscription (it previously routed only to the chain-IV cache); `MarketData` / `GetMarketData()` surface the new fields; the daemon's `subManager.Hold` now requests generic ticks `100,101,104,106,165` so the gateway actually delivers the new ticks (previously asked for `100,101,104` — IV and 52w were unreachable from the snapshot path). `MethodScanRun` unary deadline bumped from 30 s to 50 s to accommodate enrichment waves.

### `ibkr scan` — three new shapes

Until v0.11 the only way to run a scan was a preset by name, which forced anyone wanting to try a different `scanCode` / `locationCode` to first edit `~/.config/ibkr/config.toml` and restart the daemon. That hard-coded gate has been replaced with two new modes:

- **Ad-hoc:** `ibkr scan --type TOP_PERC_GAIN --exchange STK.NASDAQ --limit 25 [--json]`. No preset required. Rows are capped at 50. MCP tool `ibkr_scan` accepts the same `type` and `exchange` fields. Designed for agent workflows that need to compose a scan on the fly.
- **Catalog dump:** `ibkr scan params [--instrument STK] [--raw] [--json]`. Pulls IBKR's full `reqScannerParameters` XML, parses it, and returns the three lists agents need to compose a valid scan: `instruments` (e.g. STK / OPT / ETF), `locations` (every `locationCode`), and `scan_types` (every `scanCode` with display name + applicable instrument types). The catalog varies by gateway version and market-data permissions — never assume a `scanCode` exists without checking. `--instrument STK` narrows to stock scans; `--raw` attaches the full XML (~200 KB–2 MB) for the rare case where a field outside the parsed result is needed. MCP exposes this as `ibkr_scan_params`.

Preset mode is unchanged. The MCP `ibkr_scan` tool's empty-args branch (no `preset` / `type` / `exchange`) returns the preset list, same as before.

### New default preset set (replaces the four v0.10.x defaults)

Validated against live IB Gateway server-version 203 via the new `scan params` dump before being committed. The selection covers the screens an active US stock + options trader actually runs:

| preset             | scanCode                        | exchange      | rationale                                  |
|--------------------|---------------------------------|---------------|--------------------------------------------|
| `top-movers`       | TOP_PERC_GAIN                   | STK.US.MAJOR  | unchanged                                  |
| `top-losers`       | TOP_PERC_LOSE                   | STK.US.MAJOR  | symmetric counterpart (was missing)        |
| `most-active`      | MOST_ACTIVE                     | STK.US.MAJOR  | unchanged                                  |
| `unusual-vol`      | HOT_BY_VOLUME                   | STK.US.MAJOR  | unchanged                                  |
| `gappers`          | HIGH_OPEN_GAP                   | STK.US.MAJOR  | opening earnings/news reactions            |
| `high-iv-rank`     | HIGH_OPT_IMP_VOLAT_OVER_HIST    | STK.US        | replaces `high-iv`; IV vs own history is the option-seller signal — absolute IV always surfaces the same biotech/SPAC names |
| `unusual-opt-vol`  | HOT_BY_OPT_VOLUME               | STK.US.MAJOR  | the canonical "smart money flow" scan      |

**Migration note.** `high-iv` is gone, replaced by `high-iv-rank` with a different `scanCode` (`HIGH_OPT_IMP_VOLAT_OVER_HIST` vs. `HIGH_OPT_IMP_VOLAT`). Users who pinned `[scans.*]` blocks in their own `config.toml` are unaffected (the table is replace-not-merge — your file always wins). Users who relied on the built-in defaults will see the new set after upgrading; run `ibkr scan list` to view it.

### Wire-frame cap raised to 16 MB, stream-desync recovery hardened

`pkg/ibkr.readMessage` had a 1 MB cap on a single TWS message frame. The IBKR scanner-parameters XML on a US Pro gateway with options data is 1–2 MB. Hitting the cap was silent until v0.12: the previous read loop logged the error and `continue`d, which left the reader positioned mid-frame and turned subsequent body bytes into bogus length prefixes — one local repro saw 500 k+ "message too large" log lines in a few seconds before disconnect. Two surgical changes: (a) cap raised to 16 MB, well above any realistic IBKR frame; (b) any non-timeout / non-EOF read error now signals disconnection and exits the read goroutine, so reconnect logic can rebuild a clean stream rather than blindly continuing. Unit test in `pkg/ibkr/scanner_params_test.go` plus integration test `TestScanParamsReturnsCatalog` pin the cap behavior.

### `status.connected` now reflects `IsReady`, not `IsConnected`

The daemon was using TCP-level `IsConnected()` for `status.health.connected` but every data verb (quote, chain, scan, positions) gated on `IsReady()` — the post-handshake "handlers armed" state. When the connector landed in `{ready=false, conn=up}` (overnight TWS hiccup, market-data farm reconnect), `ibkr status` cheerfully reported `connected: true, data_type: "live"` while every other call returned `gateway_unavailable`. Worse, `triggerReconnect` only fired when TCP dropped — so the stuck state was unrecoverable without a daemon restart. Three lines changed: status.connected, `gatewayConnector`, and the early-exit guard in `triggerReconnect` all now consult `IsReady()`. Stuck-state recovery is now self-healing. Pinned by `TestConnector_IsReadyAndIsConnectedCanDiverge` in `pkg/ibkr/connector_ready_test.go`.

### Integration test harness no longer orphans daemons

`test/integration` spawned `ibkr daemon --foreground` without `Setpgid`. macOS doesn't propagate parent death; if `go test` was SIGKILL'd, timed out, or panicked before `TestMain` reached `stop()`, the spawned daemon stayed alive indefinitely. The harness now: (a) places the daemon in its own process group via `SysProcAttr.Setpgid`, (b) signals the whole group via `kill(-pgid, …)` in `stop()` so any future grandchildren die too, (c) installs a `signal.Notify` handler for SIGINT/SIGTERM that routes through `stop()` before `os.Exit`. SIGKILL is still unrecoverable — nothing we can do there — but every other interrupt path now cleans up. File now has `//go:build !windows` (Setpgid is Unix-only; the package was already Unix-only in practice).

## v0.11.0 — 2026-05-12 05:48 CEST

Two trader-math additions that fit the existing snapshot surface — both pure derivations from data the daemon already pulls. No new RPCs, no new gateway round trips, no journaling. The wire response shapes for `chain.expiries` and `size` carry new optional fields; consumers that ignore them work unchanged. Plugin tag and binary tag both move in lockstep.

### `ibkr size --target` adds R-multiple and breakeven win rate

`ibkr size` already returned the fixed-fractional share count from entry + stop + risk %. Pass an additional `--target` (long: `target > entry`; short: `target < entry`) and the response now carries:

- `r` — reward-to-risk multiple, `|target − entry| / |entry − stop|`. The standard discretionary filter; ≥ 2R is the common "this trade is worth the risk" threshold from Van Tharp / Minervini / O'Neil.
- `reward_quote` / `reward_base` — max gain at target, in trade-quote and account-base currency respectively (same FX treatment as `risk_*`).
- `breakeven_win_rate` — `1 / (1 + R)`, the strategy's break-even hit rate at this R. Reads "at R = 2 you need to be right 33.3% of the time to break even."

The text renderer adds a three-line "reward" block right after "Max loss at stop" when `--target` is supplied, and suppresses it otherwise so the no-target output stays identical to v0.10.x. Long/short asymmetry is enforced in `ComputeSize` (covered in `size_test.go::TestComputeSizeRMultiple`) so a fat-fingered target on the wrong side of entry gets a structured validation error, not a negative R. `ibkr_size` (MCP tool) carries the new optional `target` arg with matching schema.

### `ibkr chain SYM` adds DTE and 1-σ implied move per expiry

The expiry-listing path now decorates each row with two new fields:

- `dte` — calendar days from today (local) to the expiry. Same-day expiries get `dte = 0`.
- `implied_move` / `implied_move_pct` — the canonical 1-σ expected dollar move by expiration, computed `spot × IV × √(DTE/365)`. Same formula CBOE's option calculator uses; the desk-standard "what move is the market pricing in" number for earnings sizing and strike selection. Populated only when both spot and IV are known; nil otherwise — never a substituted proxy.

The result body also carries top-level `spot` (the mid the daemon used to pick the ATM strike — previously implicit). The text table grows two columns (`DTE`, `EXPECTED MOVE`) when IV is requested, or one (`DTE`) when `--no-iv` is passed. No new round trips: spot was already fetched once per call to pick the ATM strike; the math is pure post-processing on the existing IV data.

`schemas.md` and `SKILL.md` updated so Claude knows when to surface the new fields ("what move is priced into Friday?", "is this 2R trade worth taking?"). Tests in `internal/daemon/implied_move_test.go` cover the day-count helper and the formula against hand-computed references including the √(4×DTE) = 2× scaling property.

## v0.10.3 — 2026-05-11 22:17 CEST

Hardening pass after an end-to-end review: panic recovery on the wire reader, a non-atomic close() in the connection pool, a context leak in the rate limiter retry path, MCP subscription contexts now scoped to the server's lifecycle, and a new GitHub Actions CI workflow. Two minor cleanups round it out. No CLI flag changes; safe drop-in upgrade from v0.10.2.

### Panic recovery on the TWS reader goroutine

`Connection.readMessages` is the sole consumer of the gateway socket. Pre-fix, a panic inside any message handler (bad protobuf shape, unexpected wire field, downstream nil deref) silently killed the reader while the connection's status field still read `Connected` — every subsequent write queued forever waiting for a reply that no one was reading. The reader is now wrapped in a `defer recover()` that logs the panic with a full stack trace and converts it into a structured disconnect, so the existing reconnect-with-backoff loop takes over instead of leaving the process wedged.

### `ConnectionPool.Stop()` race fix

The pool's `Stop()` used a `select { case <-stopChan: default: close(stopChan) }` pattern that is not atomic with respect to a concurrent caller. Two goroutines hitting `Stop()` simultaneously could both observe the default branch and race into `close()`, panicking on the double close. Now guarded by `sync.Once` — `Stop()` is idempotent and concurrent-safe.

### Rate-limiter retry no longer leaks on shutdown

`RateLimiter`'s exponential-backoff retry goroutine slept on a bare `time.Sleep(backoff)` with no awareness of the limiter's context. A shutdown during the sleep left the goroutine running out the full delay before noticing — wasting work and delaying clean exit. The sleep now selects on `ctx.Done()` and the retry-enqueue also bails on cancellation. Tracked via the limiter's existing `sync.WaitGroup` so `Stop()` waits for in-flight retries.

### MCP resource subscriptions scoped to server lifecycle

`handleResourcesSubscribe` was creating its streaming context from `context.Background()`, which severed each subscription from the MCP client's lifecycle. If the client crashed without an explicit `resources/unsubscribe`, the subscription persisted until `shutdownSubscriptions()` happened to run — which it did on a clean EOF, but not on the process being SIGKILLed mid-stream. Subscriptions are now children of the `Serve()`-scoped context, so an outer context cancel (or the existing client-EOF path) reaches every active subscription deterministically.

### Tautological assertion removed

`Connection.sendMessage` re-decoded the four-byte big-endian length prefix it had just encoded and panicked if the round-trip disagreed — a check that cannot fire short of `encoding/binary` malfunctioning. Removed; the value was zero and it sat on the hot send path.

### CI: GitHub Actions workflow

Added `.github/workflows/ci.yml`. Three jobs run on every push to `main` and every PR: `check` (gofmt + go vet + staticcheck + govulncheck), `test` (matrix on `ubuntu-latest` and `macos-latest` — `pkg/ibkr` unit tests + `internal/...` and `test/integration/...` under `-race`; live-gateway integration tests skip cleanly with no gateway present), and `cross-compile` (full release matrix on `linux-amd64`, `linux-arm64`, `darwin-amd64`, `darwin-arm64`). The README now carries a CI badge.

### Modernized to Go 1.21+ sort idiom

`internal/cli/positions.go` switched from `sort.SliceStable` to `slices.SortStableFunc` with `cmp.Compare`. Same behaviour, type-safe comparator, and lines up with the rest of the codebase's `slices`-based usage.

### Reproducible-builds note in the README

The release pipeline already built with `-trimpath -buildvcs=false` and stamped version/commit/date via `-ldflags`. Surfaced this in the "Other install paths" section so a security-conscious user knows they can rebuild any tag and compare against the published `SHA256SUMS`.

## v0.10.2 — 2026-05-11 21:46 CEST

Pre-publish hygiene + a README that earns its first scroll. No behavioural changes; safe drop-in upgrade from v0.10.1.

### README rewrite

The landing page now leads with what the binary does rather than how it's structured: a faithful sample of the account snapshot (including the v0.10.0 currency-exposure block and v0.10.1 currency-aware money symbols), a `--json | jq` recipe, and a streaming `--watch` example. The features list surfaces the v0.9.x and v0.10.x additions that were buried before — option Greeks per leg, portfolio aggregates with FX sensitivity, daemon-side chain ATM-IV cache with phase-aware TTL, MCP resource subscriptions for streaming, sign-coloring with `NO_COLOR` / `IBKR_COLOR` opt-out. All flag names, JSON field paths, and rendered widths in the examples are checked against the actual code; no fabricated output.

### Disclaimer & trademarks block

Added an explicit "not affiliated with Interactive Brokers" notice naming the trademarks used nominatively, calling out that `pkg/ibkr` is a clean-room re-implementation that bundles no IBKR-distributed code, and reaffirming the no-market-data-redistribution / IBKR-Pro-required / AS-IS posture. Mitigates the standard third-party-client legal exposure before the project gets broader attention.

### Personal-path hygiene

Removed hard-coded `/Users/<user>/...` paths that had crept into three places: the `pkg/ibkr/connection.go` package doc (now points at IBKR's public GitHub mirror), the two `pkg/ibkr/testdata/generate_*.py` fixture generators (now read `IBPY_ROOT` from the environment with an actionable error when unset), and the macOS-shaped TWS process line in `internal/discover/process_test.go` (anonymised to `/Users/local/...`). No behavioural impact — the tests still verify the same substring match — just clean for outside contributors reading the repo.

## v0.10.1 — 2026-05-11 21:16 CEST

Bug-fix pass after user testing v0.10.0 against a live multi-currency account. Five issues — one critical (the `--watch` regression), three rendering, one Greeks pipeline gap.

### `ibkr quote SYM --watch` no longer exits after ~1s (CRITICAL)

The pre-flight version-skew check (v0.9.1+) sets a 1-second context deadline on the shared socket connection via `Conn.applyDeadline` and never resets it. When the next operation on the same `*Conn` was `Stream` (the watch path), the stale deadline fired ~1 second into reading frames; `net.ReadBytes` returned a timeout, the loop interpreted `ctx.Err()` (the watch's own ctx, still valid) as nil, and the CLI exited cleanly with no error message. Users saw a few rows then a silent shell prompt.

Fix: `Conn.Call` now clears the socket deadline (`SetDeadline(time.Time{})`) on return, success or failure, so the next operation starts with no inherited deadline. Regression test in `internal/dial/dial_test.go::TestCallDeadlineDoesNotLeakIntoStream` reproduces the original failure mode against a stub daemon and proves the fix.

### Maintenance margin restored

v0.10.0 added `$LEDGER:ALL` to the account-summary request, which shifted IBKR's `MaintenanceMarginReq` field from the bare base-currency form to the per-currency form. The parser was still asking for the long-form tag name; the result was a silent em-dash where the maintenance margin should have been. The canonical IBKR tag is `MaintMarginReq` (shorter); the parser now accepts both forms so neither the old nor the new wire shape loses the value.

### Currency exposure no longer duplicates the base currency

For a EUR base account the `currency_exposure` block also included an "EUR" row with FX=1.0 — duplicating the top-level totals and confusing the renderer. The base-currency row is now dropped explicitly when `base_currency` is known, with an `ExchangeRate==1.0` fallback for the pre-handshake state.

### Currency-aware money rendering

Account and currency-exposure rendering used a hardcoded `$` prefix everywhere, which read wrong for a EUR account. Money values now use `€`/`$`/`£`/`¥` symbols for the common cases and fall back to the ISO code prefix (e.g. `CHF 825.06`) otherwise. The portfolio `Dollar delta` and `FX sensitivity` lines drop the symbol entirely — the currency code is named on the same line, so prefix and suffix would be redundant.

### Option Greeks pipeline now actually subscribes

The v0.10.0 Greeks pipeline silently skipped every option position because `optionGreeksKey` rejected `SecType="OPTION"` — the long-form enum value that `convertIBKRPositions` stamps onto position views — accepting only the wire-level `SecType="OPT"`. Result: every account reported `greeks_coverage 0/N` for option-bearing books regardless of what IBKR delivered. The key builder now accepts both forms.

Positions request deadline bumped from 10 s to 30 s so cold-cache option contract resolution (4-way parallel × up to 5 s per leg) fits within budget. After the option contract cache is warm, subsequent positions calls return under 5 s.

### Known follow-up: Greeks pipeline serialization (v0.10.2)

Even with the fixes above, only the first option in a multi-leg book currently completes its model-computation tick capture within the call — the other legs appear to serialize behind an internal rate limiter or contention point in `pkg/ibkr`. Aggregate effective delta and dollar delta still benefit from the cached values that DO land between invocations, but `greeks_coverage` lags reality. Tracked for v0.10.2; needs deeper instrumentation of the option-subscribe path.

## v0.10.0 — 2026-05-11 19:58 CEST

Two items from an MCP-surface audit: option Greeks per leg + portfolio aggregates, and FX exposure attribution for non-base currency holdings. No order placement, no new IBKR entitlement required.

### Option Greeks per leg + portfolio aggregates

`ibkr positions` now returns delta, gamma, theta, and vega per option leg, plus a `portfolio` block summed across legs:

- `effective_delta` (share-equivalents — long calls contribute +qty×delta×100, etc.)
- `dollar_delta` (effective delta × underlying spot, in `dollar_delta_currency`)
- `daily_theta` (IBKR reports theta as daily decay, so the sum is the daily P&L bleed assuming everything else holds)
- `gamma`, `vega`
- `greeks_coverage` / `greeks_total` so partial-coverage state is explicit when the gateway didn't model some legs (typical for far-OTM / illiquid OOH)

The Greeks come from IBKR's model-computation tick (msg 21, tickType 13) that already arrives on every option subscription — pre-fix the daemon parsed the row and discarded everything except IV (`_ = vega` was literally in the source). A new daemon-side cache (60 s TTL) means back-to-back `ibkr positions` calls within a decision pause pay zero extra gateway round trips; the cold first call adds ~3-5 s for a typical option book at 4-way parallelism. Same bounded fan-out pattern as the chain ATM-IV fetch.

`ibkr chain SYM --expiry YYYY-MM-DD --json` now also populates `call_delta` / `put_delta` per strike — the wire fields existed but were unused.

Nil discipline preserved: a leg whose model tick didn't arrive within budget shows `null` for each Greek, never a zero substitute. The renderer flags partial coverage on the summary line.

### Currency exposure for multi-currency accounts

`ibkr account` now returns `currency_exposure`: one row per non-base currency holding, with `net_liquidation_ccy`, `cash_ccy`, `stock_market_value_ccy`, `option_market_value_ccy`, `unrealized_pnl_ccy`, `realized_pnl_ccy`, `exchange_rate` (base-per-CCY), and `net_liquidation_base` (reconciled within 0.5%). For a EUR account holding $90k of USD positions, the row makes clear how much of NLV is FX-exposed.

`ibkr positions` decorates each non-base position with `fx_rate` and `market_value_ccy`. The `portfolio` block adds `fx_sensitivity_per_pct` — the base-currency P&L change per 1% FX move (Σ non-base NetLiq × FX × 0.01). That answers "how much of my book is currency-exposed" in the actionable form; it is **not** historical FX-vs-underlying P&L attribution (which would require per-lot execution-time FX tracking — a v2 feature).

Implementation: the daemon now asks for `$LEDGER:ALL` alongside the existing tags, which makes IBKR emit one block per currency. The data was always available — we just weren't requesting it. No extra round trip on `ibkr positions`: the per-currency snapshot is read from the connector's continuously-fresh `reqAccountUpdates` state.

## v0.9.3 — 2026-05-11 16:14 CEST

### Discovery now fails over to alternate ports

When both IB Gateway and TWS are running on localhost, the daemon used to pick whichever responded to the TCP probe first (4001 → 4002 → 7496 → 7497) and stop there. If that app's API socket accepted TCP but never completed the IBKR handshake — the textbook signature of "Gateway is up but not logged in" or "checkbox unchecked" — the daemon stayed degraded indefinitely, even though the other app was sitting in `Endpoint.Alternates` ready to talk.

The connect path now walks the primary endpoint *then each alternate* in preference order. Each candidate gets a hard 25s budget — long enough for a healthy slow handshake (~sub-second to ~20s) but short enough that the loop reliably advances even when the SDK's TLS retry would otherwise hang against a black-hole peer. The first candidate to complete the handshake wins; the alternates that responded to TCP but never handshook are torn down cleanly between attempts. On exhaustion, `ibkr status` shows a verdict that names every endpoint that was tried — not just the original probe winner — so the user knows where the real problem is.

```
ibkr daemon v0.9.3  ·  uptime 24s  ·  degraded — gateway not connected

  Reason: none of 2 discovered endpoint(s) completed TWS handshake
          (tried 127.0.0.1:4001, 127.0.0.1:7496); confirm the IBKR app
          you intend to use has 'Enable ActiveX and Socket Clients' on
          and is logged in
```

User-visible effect: a stale Gateway window left over from earlier in the day no longer blocks `ibkr` from picking up the active TWS session.

## v0.9.2 — 2026-05-11 15:39 CEST

### Daemon no longer deadlocks on shutdown

`Connector.Stop` was holding the connector's mutex across `pool.ReleaseLease()`, which fires the registered `onDisconnect` callback synchronously. That callback calls back into `onConnectionLost`, which tries to lock the same mutex — deadlock. Effect: every daemon idle-shutdown (and every SIGTERM) hung the daemon process indefinitely; you had to `kill -9` it. Now `c.running` is flipped to false and the lock is released *before* the lease releases, so the disconnect callback can acquire the mutex cleanly. The user-visible win is that idle daemons actually exit when they say they do.

### Autospawn handles shutdown-race gracefully

The v0.9.1 pre-check refused to spawn a duplicate daemon when the lock file pointed at a live PID. That was correct for the genuinely-stuck case but misfired on the legitimate shutdown window: the daemon's `Stop` sequence removes the socket *before* releasing the lock, so a CLI invocation arriving mid-shutdown saw "PID alive + lock present + socket gone" and emitted a misleading "PID is stuck, run `kill X`" error. Fixed: the pre-check now polls PID liveness alongside socket appearance. When the daemon finishes exiting during the wait, the CLI falls through to spawn a fresh daemon automatically. Only a daemon whose PID stays alive through the full budget surfaces the stuck-daemon error.

Combined with the deadlock fix above, the user experience is: after idle-shutdown (or any SIGTERM), the next CLI invocation transparently spawns a fresh daemon — no manual intervention, no confusing errors. The whole round trip is under 5 seconds.

## v0.9.1 — 2026-05-11 14:03 CEST

### Better chain timeout error

`ibkr chain SYM` now surfaces a useful, action-oriented message when the IBKR security-definition data farm is degraded (typical pre-market / post-maintenance state):

```
ibkr: chain: timeout: option chain unavailable for AMD: gateway did not deliver
  security definitions in time. This is usually transient — try again in a
  moment, or run `ibkr status` to verify the gateway connection.
```

Replaces the previous generic `ibkr: chain: internal: timeout waiting for contract details`, which left users guessing whether it was a daemon bug, an invalid symbol, or something they could retry. Other surfaces classify the underlying timeout (`ibkrlib.ErrContractDetailsTimeout`) as `rpc.CodeTimeout` instead of falling through to `CodeInternal`, so JSON consumers get a meaningful error code too.

### Single-daemon enforcement, harder

Autospawn now refuses to spawn a duplicate daemon when the lock file points at a live PID — it either connects to the existing daemon's socket when it appears, or surfaces a clear "daemon PID X is running but never opened the socket" error with a `kill X` hint. Pre-fix, racing CLI invocations would each spawn a daemon process; most exited cleanly via the existing flock contention, but a deleted lock file (manual `rm`, aggressive cleanup script) could let two daemons co-exist with two gateway connections fighting over the same client ID. The flock layer remains the final defense — this just stops us from making the race in the first place.

### CLI ↔ daemon version drift warning

Every CLI invocation (other than `status`) now runs a fast `status.health` round-trip after connect and prints a stderr warning when the daemon was built from a different revision than the CLI binary:

```
ibkr: warning: CLI version v0.9.1 does not match daemon version v0.9.0 —
  restart the daemon to pick up the new binary (kill the running ibkr daemon;
  the next CLI call will respawn it).
```

The warning is silenced when either side stamps the literal `dev` placeholder so working-tree builds don't nag against themselves. The check uses a 1-second timeout and silently skips on any RPC failure — it must never interfere with the user's actual command.

## v0.9.0 — 2026-05-11 12:58 CEST

### Quote & positions show "change vs prev close"

`ibkr quote` now renders three new columns: **PREV CLOSE**, **CHG**, **CHG%** — the daily anchor every retail platform shows by default. The fields land in JSON as `prev_close`, `change`, `change_pct`. Pre-market, where regular-session ticks may not be flowing yet, prev-close arrives reliably so the user sees "yesterday closed at 455.19, no live print yet" instead of a row of em-dashes.

`ibkr positions` gains a **DAY CHG** column showing `±$X.XX (±Y.YY%)` between the position's mark and the underlying's prev close — separates today's move from cumulative P&L. The daemon pre-warms a per-symbol prev-close cache (12 h TTL) on the first call, so subsequent invocations are instant. JSON gets `prev_close`, `day_change`, `day_change_pct` on each `PositionView`. Options' `PrevClose` reflects the underlying's prev close (anchor only — contract-level option prev close is not tracked).

All new columns paint green/red by sign with em-dash placeholders when source data is missing — no fabrication, never substitute a proxy.

### Chain expiry list now shows ATM IV by default

`ibkr chain SYM` (no `--expiry`) now fetches and renders ATM implied volatility per expiry **by default**, so the answer to "which expiry has the richest premium?" appears without an extra flag. Three behaviours are new:

- **Default cap of 12 nearest expiries.** A typical equity lists 25–40 expiries; the back half (LEAPS) is rarely on the decision path. The renderer's footer flags when the cap was applied and points at `--all-expiries` to expand.
- **Daemon-side cache.** Per-(symbol, expiry) IV memoized with phase-aware TTL: 60 s during RTH (9:30–16:00 ET, weekdays), 4 h otherwise. First call pays the round trip; subsequent ones within the TTL are instant — and survive across CLI invocations because the daemon is persistent.
- **Parallel ATM IV fetch.** 4 concurrent workers (matches the chain strikes loop) reduce the typical fan-out from ~30 s sequential to ~5 s parallel.

Flag changes:
- `--with-iv` is gone — IV is now the default.
- `--no-iv` added for the fast skeleton (date list only).
- `--all-expiries` added to lift the default cap.

MCP `ibkr_chain` tool: `with_iv` is gone, replaced by `no_iv` + `all_expiries` JSON args (both default false, both opt-in).

### Chain strikes table now shows IV pre-market and after hours

The strikes-table view (`ibkr chain SYM --expiry YYYY-MM-DD`) used to leave the **IV** column blank for most legs when bid/ask/last weren't flowing — typical pre-market and after-hours. Two fixes:

- **`SubscribeOption` now explicitly requests generic tick 106** (Option Implied Volatility), mirroring what `SubscribeOptionIV` already does. Without 106 the strikes table relied on opportunistic model-computation ticks, which only arrive when the book is recomputing.
- **The IV poll runs regardless of whether prices arrived.** Pre-market, a dead option book has no quotes but IBKR can still deliver IV via the model-computation path — the previous code's "only poll IV if pricesArrived" guard threw those away.

## v0.8.2 — 2026-05-11 09:17 CEST

### Color-coded output

Tables now paint sign-meaningful values when stdout is a terminal: P&L green for gains, red for losses, dim for zero. `ibkr quote --watch` colors each Last tick green/red/dim by direction vs. the previous tick. `ibkr account` paints negative balances (cash debit) red and zero placeholders dim — positive balances stay uncolored to keep balance views from looking celebratory. Non-live data badges (`data=delayed ⚠`, `data=frozen ⚠`) and the `ibkr size` `⚠ status:` warning render in yellow.

Color is opt-out: pipes, file redirects, and `--json` are always plain. `NO_COLOR=1` disables; `IBKR_COLOR=always|never` overrides. Top-level help advertises both env vars.

### Column alignment fixes

Quote, positions, options, history, and chain tables now line up labels precisely over their data — across both populated and empty cells. The em-dash placeholder used for missing values now matches the configured column width visually (the bug: `—` is one terminal column but three UTF-8 bytes, so `%Ns` byte-count padding shifted downstream columns left whenever a value was nil). Table headers are now generated from the same field widths as the data row, so any future width tweak only edits one verb instead of a hand-spaced label string.

### Better help on a typo

A mistyped subcommand (`ibkr quotee`) now prints the full top-level usage to stderr instead of just the bare error line — matches the git/kubectl/gh pattern. The top-level help itself has a new footer pointing at `ibkr <subcommand> --help` for per-command flags.

## v0.8.1 — 2026-05-11 08:07 CEST

### Faster, friendlier "where's my gateway?" failure

When the daemon can't reach an IBKR endpoint, the error now names the real cause instead of timing out generically. Two cases, two hints:

- **TWS / IB Gateway / IBKR Desktop is running but the API socket isn't open** — the daemon detects the process and tells you so, with the PID. Most likely 'Enable ActiveX and Socket Clients' is unchecked under Global Configuration → API → Settings, login hasn't completed (2FA / day-end dialog), or you set a non-default Socket port and need to pin it in `~/.config/ibkr/config.toml` under `[gateway]`. The API checkbox is known to silently un-tick itself when more than one of TWS / Gateway / Desktop is launched against the same login.
- **No IBKR app is running at all** — the daemon says so directly. Start one and the daemon reconnects automatically; no daemon restart needed.

`ibkr status`'s degraded-state block is now a single line pointing at the daemon log; the verdict itself goes in `Reason:`. The reconnect loop's `WARN` line is now emitted once per distinct verdict instead of every ~500 ms while `ibkr status` polls.

### Strict TOML config

`~/.config/ibkr/config.toml` is now parsed strictly: unknown top-level keys or section names cause the daemon to fail at startup with a message that names the offending keys. Previously the TOML library silently dropped unknown sections, so a stale-schema config (e.g. one using `[profiles.live]` from an older proposal) parsed cleanly but every `[gateway]` field stayed `nil` — the daemon then fell back to AUTO discovery with `client_id = 15`, masking the misconfiguration. Supported schema is unchanged: `[gateway]`, `[daemon]`, `[scans.<name>]`.

## v0.8.0 — 2026-05-11 07:56 CEST

### MCP streaming subscriptions

Live streaming quotes are now an MCP resource. Two URI templates:

- `ibkr://quote/{symbol}` — stocks / ETFs
- `ibkr://option/{symbol}/{expiry}/{right}/{strike}` — option contracts (`expiry` is `YYMMDD`, `right` is `C` or `P`)

`resources/templates/list` advertises both. `resources/read` returns the current snapshot in a single text content block; `resources/subscribe` delivers coalesced ticks via `notifications/resources/updated`, with the JSON frame embedded in `params.contents`. Unsubscribe explicitly via `resources/unsubscribe`, or close the MCP server's stdio — the subscription drops either way.

No transparent reconnect: a gateway disconnect, daemon shutdown, or IBKR rejection emits a structured terminal frame (one of `gateway_lost`, `entitlement_lost`, `subscription_rejected`, `daemon_shutdown`) and closes the subscription. The MCP client decides whether to re-subscribe.

### Daemon-internal subscription fan-out

The daemon now refcounts market-data subscriptions above the `pkg/ibkr` layer. Two `quote --watch AAPL` watchers, an MCP subscriber, and a snapshot poll on the same symbol now share **one** IBKR market-data line — pre-`v0.8.0`, the second concurrent subscriber would error with "already subscribed" or silently truncate the first. The line is released the moment the last subscriber goes away.

Wire-protocol-additive: `rpc.Frame` gains an optional `error` field (`omitempty`). Tick frames look the same as before; a frame with `error` populated is the last frame on the subscription. Older parsers that ignore unknown fields keep working.

### Other

- After upgrading the binary, restart any long-running daemon (`pkill -x ibkr`, then re-invoke any subcommand) — the daemon's subscription-state shape changed and the daemon-restart-on-upgrade rule from the README applies.
- `internal/mcp.ExcludedCLI` no longer carries a `quote` entry: streaming `quote --watch` is now a real MCP surface gated by `TestStreamingParity`.

## v0.7.0 — 2026-05-10 22:21 CEST

### Surface

- CLI subcommands: `account`, `positions`, `quote`, `chain`, `history`, `scan`, `size`, `status`, `setup`, `version`, plus the system subcommands `mcp` (stdio MCP server) and `daemon` (long-running gateway connection). Every user-facing command supports `--json`.
- Stateful daemon (same binary, `ibkr daemon`) auto-spawned on first call, idle-shuts after 5 minutes.
- Auto-discovery across the four standard IB Gateway / TWS ports (4001/4002/7496/7497), with strict pinning when configured.
- Two-command install (`install.sh` + `ibkr setup claude-desktop`) for the common case. `go install`, manual tarball, or local build for everything else.

### Safety

Read-only by design. Four independent layers refuse `order`, `trade`, `cancel`:

1. The daemon's order-handler dispatch is stubbed via `//go:build !trading`. `MethodOrderPlace` and `MethodOrderCancel` always return `ErrTradingDisabled`.
2. The bundled `settings/ibkr.settings.json` denies the verbs in `permissions.deny`.
3. The plugin's `PreToolUse` hook hard-blocks the verb patterns and fails closed if `jq` is missing from PATH.
4. A unit test in `internal/mcp` refuses to ship the MCP server with any tool whose name contains `order`, `trade`, `cancel`, `submit`, or `place`.

`pkg/ibkr` exposes order types for forward compatibility, but no CLI subcommand reaches them. A future major release may add trading behind an explicit build tag.

Per [semver](https://semver.org/#spec-item-4), 0.x releases may break compatibility between minor versions. 1.0 is reserved for the first stable read-only line.
