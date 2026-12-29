# Troubleshooting

Updated: 2026-12-15 13:05 CET

Find your symptom below; each section names the cause and the fix. Start with `canary status`: it prints `READY`, `STARTING`, `ATTENTION` or `OFFLINE`, and when Canary is offline its `Last attempt` row quotes one of the messages on this page. For a missing or stale input, run `canary data health`.

## The `Gateway setup` row says a setting differs

After each connect Canary reads the API settings of TWS or IB Gateway once and prints one sentence per setting it needs changed, naming the setting as the application labels it. Canary never changes a setting: fix it in the application, then run `canary status --details` to read them again. The settings, under Global Configuration → API → Settings (in IB Gateway: Configure → Settings → API → Settings) unless noted:

- `Read-Only API`: off while `[trading].mode` is `paper` or `live`, and off in TWS before Canary can [stage an order](../operate/orders.md#staged-orders). While it is on, TWS accepts no order from the API, staged or not.
- `Master API client ID`: Canary's client ID, or orders and fills from TWS and other apps stay unseen.
- `Download open orders on connection`: on.
- `Reject messages above maximum allowed message rate`: off.
- `Allow connections from localhost only`: on, or add `127.0.0.1` to Trusted IPs. Otherwise every reconnect waits for a click.
- `Include market data in API log file`: off.
- Under Lock and Exit: choose `Auto restart`, not `Auto log off`. After a daily log-off the Gateway stays signed out.

`not read yet` is followed by the reason. A setting the broker did not report is not counted as a difference.

## The gateway connects, but reconciliation or Edge is empty

The gateway connection and broker statements are separate. Complete [Set up broker reporting](reporting.md), then run `canary reporting status` and follow its `action` line. That page explains each state. Never place a trade or move cash only to make a report section appear.

## Every command prints a hint pointing at `canary status`

The daemon is running and the broker connection behind it is not. Run `canary status`. `STARTING` means the connection is still being made: wait a few seconds and run it again. `OFFLINE` means the attempt failed, and `Last attempt` gives one of the next three messages.

## `no IBKR listener found on 127.0.0.1 ports [4001 4002 7496 7497]`

Nothing answered on the four standard ports.

- If no IBKR app is running, start one. Canary reconnects by itself.
- If TWS is running, check that `Enable ActiveX and Socket Clients` is on under Global Configuration → API → Settings, that login has finished (two-factor prompt, day-end dialog), and that the socket port is a standard one.
- If IB Gateway is running, it is still logging in or it listens on another port.
- For a non-standard port, or a gateway on another machine, set `port` or `host` under `[gateway]` in `~/.config/ibkr/config.toml`. Canary only looks on the host in your config, which defaults to `127.0.0.1`.

## `accepts connections on 127.0.0.1:4001 and resets them before the API handshake`

The port is open, but the application ends every connection at once. The message names the application. Check that:

- login has finished: no two-factor prompt, daily restart or "existing session" dialog is pending;
- no incoming-connection prompt is waiting in the application's window;
- Trusted IPs under the API settings includes `127.0.0.1` and is not set to reject;
- for TWS, `Enable ActiveX and Socket Clients` is on;
- the operating system's application firewall allows incoming connections to the application (macOS: System Settings → Network → Firewall).

## `not responding to TWS handshake within 12s`

The connection opened and the API did not answer. Almost always the API socket is disabled: turn on `Enable ActiveX and Socket Clients`, make sure Trusted IPs includes `127.0.0.1` or is empty, and finish the login.

`none of N discovered endpoint(s) completed TWS handshake` means several IBKR apps are open and none answered, usually a stale Gateway window beside a fresh TWS. Quit the one you do not want.

## `daemon socket did not appear within …` or `daemon pid N exited during startup`

The CLI started the daemon and it did not become ready. The wait grows with the size of Canary's database, because the daemon checks all of it before accepting connections.

1. Read the daemon log at `~/.local/state/ibkr/ibkr-daemon.log`. The error also quotes its last line.
2. If the error says a daemon `holds` the lock `but never opened the socket`, it is stuck. The error prints the `kill` command to use.
3. If the quoted log line starts with `start:` and names `daemon authority`, `daemon.db` or the preview key, a startup integrity check failed and the daemon stays stopped on purpose. Follow [Recover from a failed startup check](../internals/storage.md#recover-from-a-failed-startup-check).

## The daemon stops at start with a config error

The message contains `The [gateway] pins and [trading].mode decide which broker account Canary acts on`. Canary could not read a `[gateway]` pin (`host`, `port`, `account`, `client_id`, `tls`) or `[trading].mode`, or one of those sections holds a key it does not know. The message names the key and the line. Fix `~/.config/ibkr/config.toml` and run `canary restart`.

A mistake elsewhere in the file does not stop the daemon. That part runs on Canary's defaults, and `canary status` shows `config:degraded` in its `Services` row. While `[trading]`, `[auto_trade]` or `[rulebook]` runs on defaults, pre-authorised protection orders pause; reads and the orders you place yourself continue. Fix the file and run `canary restart`.

## A second daemon will not start

That is intended: one daemon runs per socket, and a second exits with `Another daemon is already running`. To replace a running daemon, use `canary restart`.

## `daemon authoritative storage reported lost_write; broker writes are blocked`

Canary found that its database no longer matched what it had just saved (`lost_write`), or that another program had opened it (`outside_opener`). It stops sending orders until a restart. Reading still works, and `canary status` reads `ATTENTION`.

1. Orders already at the broker stay there. Change or cancel them in TWS or another IBKR app meanwhile.
2. Close any other program that has `daemon.db` open, such as a database browser or a script.
3. Canary copies its database files to a folder under `damaged/` in `~/.local/state/ibkr/`. Wait until the daemon log names that folder; a restart before then loses the copy.
4. Run `canary restart`, then `canary status`.

The copy contains your account data. Delete it when you are done with it.

## `database is locked` when another program opens `daemon.db`

This is expected: the daemon holds `daemon.db` exclusively while it runs. To read Canary's data, use `canary` commands with `--json`, or stop the daemon first with `canary stop --daemon`. Run `canary restart` afterwards: other commands do not start a daemon you stopped.

## `CLI version X does not match daemon version Y`, or `bad_request` with `unknown field`

You installed a new binary and an older daemon or MCP plugin is still running. Run `canary restart`, and update the plugin to the same version. If the `unknown field` error comes from a script of your own, the message names the field to correct.

## Quotes say `delayed`, `frozen` or `delayed-frozen`

This is usually correct. Data is real-time where your IBKR market-data subscriptions cover the symbol.

| Value | Meaning |
| --- | --- |
| `live` | Real-time; your subscription covers the symbol. |
| `delayed` | Delayed quotes, because the account has no subscription for the symbol. |
| `frozen` | The market is closed; this is the last recorded quote. |
| `delayed-frozen` | The market is closed and there is no subscription; this is the previous close. |

If you expected `live` and see `delayed`, add the market-data subscription in IBKR Client Portal.

## A held name stopped updating after an overnight gateway reset

During IBKR's nightly reset the gateway can answer "no security definition" for every symbol, and Canary then stops asking for the names it tried in that window. Run `canary restart` to clear it.

## Breadth or gamma reads `cold` or `computing`

Both are states, not failures. `canary status --json` and the brief show the state and, for a failure, the reason.

- S&P 500 breadth takes over an hour to build on a new install, because IBKR limits how fast the members' history can be requested. A reading is one session's close; the brief marks it stale when a newer session has completed.
- Gamma refreshes only during regular US option hours, so outside them it can stay cold. If your account has no real-time subscription for SPX or SPY, the result is labelled `15m delayed`.

## Claude Desktop does not list the tools

1. Quit Claude Desktop completely and reopen it. Closing the window is not enough.
2. Run `canary setup claude-desktop`. It backs up the existing config, then writes Canary's entry into `~/Library/Application Support/Claude/claude_desktop_config.json`. It refuses a file that is not valid JSON and prints the path.
3. Read Claude Desktop's own log at `~/Library/Logs/Claude/mcp-server-canary.log`.

A `canary.mcpb` install carries its own binary, which `canary update` does not touch; see [Updating](updating.md). [Connect an MCP host](hosts.md) covers the other hosts.

## Canary keeps the disk or the processor busy while nothing happens

`canary status --details` ends with a `Saved to disk` list: how often Canary saved in the last 24 hours and the last 7 days, beside the orders sent, the fills and the statements read in the same time. The `US closed` column is the part saved while the US market was closed. A stored type that was saved thousands of times with no order sent and the market closed is doing work nothing called for. The list sets no limit and raises no warning.

On macOS, `canary status` shows an amber `Disk writes` row when the system reported Canary for writing more to disk in 24 hours than it allows a program. macOS files such a report without telling anyone; the row says when, how fast the allowance was used up, and which stored type Canary saved most. The allowance is the system's. The row goes once no report is younger than 24 hours.

Once a day, and at each start, the daemon log carries one line about the last 24 hours, whatever the log level. Its message is `saved to disk, daily summary`, and each figure is a separate `key=value` field that a program can read:

```text
time=2026-01-15T08:00:00.000+01:00 level=INFO msg="saved to disk, daily summary" event=worklist.daily window_hours=24 saves=5604 saves_us_closed=4271 est_bytes=534773760 orders_sent=1 fills=2 cpu_pct=4.6 database_bytes=629145600 top=type_a:3312,type_b:1776,type_c:432
```

Select the line by `event=worklist.daily`. `top` holds up to three stored types saved most, as `name:count`. A figure Canary does not know, such as `cpu_pct`, has no field. `system_disk_write_report=yes` appears only when macOS filed a report like the one above. `canary status --details` shows every stored type; add `--json` for a program.

For the processor and memory, `canary profile cpu` samples the running daemon for 30 seconds and `canary profile heap` records what holds its memory. Each writes one file and prints the `go tool pprof` command that reads it; that needs a Go toolchain. A profile holds function names and sizes and no account data. Include the list and the top of a profile when you report the problem.

## Report a bug with `canary feedback`

```sh
canary feedback --surface cli --error "the message you saw"
```

`--surface` is `cli`, `mcp`, `app` or `install`. The command prints a short diagnostic report and a link that opens GitHub's bug form with the report filled in. Nothing is sent until you submit the form. The report carries Canary's version, your OS, gateway and data-health state, and your error text with account ids, balances, holdings, order references, host names, user names and home paths replaced. An error that ends with ``run `canary feedback` `` is a Canary defect, not a configuration problem. Send private or broker-sensitive context [by email](https://osauer.dev/canary/feedback/#private) instead.

## Where the logs and local files are

| Path | What it holds |
| --- | --- |
| `~/.local/state/ibkr/ibkr-daemon.log` | The daemon log: connection attempts, reconnects, errors |
| `~/Library/Logs/Claude/mcp-server-canary.log` | Claude Desktop's view of the MCP server it started |
| `~/.config/ibkr/config.toml` | Optional settings, including the `[gateway]` pins |
| `~/.local/state/ibkr/work-readings.jsonl` | Hourly counts of what Canary saved, kept for eight days for the `Saved to disk` list |
| `~/.local/state/ibkr/profiles/` | The eight newest files written by `canary profile` |

Logs can carry account data. Read [SECURITY.md](https://github.com/osauer/canary/blob/main/SECURITY.md) before sharing one.
