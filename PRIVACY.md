# Privacy

Last reviewed: 2026-12-15

`canary` is a local client for an Interactive Brokers account or, as an experimental option, a moomoo or Futu account. The default binary and
the MCP surface cannot submit broker orders; they can stage one in TWS as an untransmitted line that only you can transmit there. A separately published
trading-capable binary, local trading builds, and the paired PWA can expose
gated place/modify/cancel or protection-action paths when the operator enables
trading explicitly. The project does not collect telemetry. If you turn
on the optional remote relay and keep its default address, account data
passes through a server the maintainer runs; [Network access](#network-access)
says what that server keeps.

## What data the tool can access

When you run `canary`, it talks to the IB Gateway or TWS instance that you run locally. If you set `kind = "opend"` under `[broker]` in `~/.config/ibkr/config.toml`, it talks to moomoo's or Futu's OpenD gateway and reads that account instead. Depending on the command, the local daemon can read:

- account identifiers, balances, cash, margin, buying power, and P&L
- positions, market values, option Greeks, option chains, open interest, and quotes
- historical daily bars, quotes, option data, and market-event inputs used by
  daemon-owned sensors
- local configuration paths and daemon health information

Trading is disabled by default. In a trading-capable build, broker writes remain
behind the mode and route pins, preview/WhatIf eligibility, runtime freeze,
journal, and daemon authorization described in
[SECURITY.md](./SECURITY.md#agent-origin-write-gating-trading-builds). The MCP
surface reads, apart from the statement setup launcher and order staging; agent writes use the gated CLI.

## Where data goes

By default, data stays on your machine:

- CLI output is written to your terminal.
- MCP tool results are sent over stdio to the local MCP client that launched `canary mcp`.
- The daemon listens on a local Unix-domain socket, not a public TCP port.
- `canary setup reporting` (including when launched from Claude Desktop via `canary_reporting_setup`) starts an ephemeral local HTTP page bound strictly to `127.0.0.1` with a one-time random session link so you can enter your IBKR Flex Query ID and token in your browser without touching Terminal or pasting secrets into AI chat. The page closes automatically once connected (or after 30 minutes idle); the Flex token never enters MCP or chat transcripts.
- The daemon talks to IB Gateway or TWS over the configured gateway host, normally loopback.
- With the OpenD broker, the daemon talks to OpenD at the configured `[opend]`
  host, this machine (127.0.0.1) unless you change it. Canary does not
  encrypt this connection, so account data sent to an OpenD on another
  machine crosses the network in clear text. Keep OpenD on the same machine.
  OpenD itself connects to moomoo or Futu; Canary has no part in that
  connection.
- The paired PWA can be used over the LAN. If the user explicitly enables the
  remote relay or Web Push, the relevant app traffic or redacted alert payloads
  pass through those services.

If you paste output into a chat, connect the MCP server through a remote tunnel, or use a third-party MCP host, that host may receive the account and market data returned by the local tool. Review that host's privacy and retention policy before enabling access.

## Local files

`canary` may write local operational files:

The on-disk namespace deliberately remains `ibkr`. Reusing the existing config,
state, socket, and supervisor identities prevents an upgrade from starting a
second daemon authority or silently abandoning safety state. It is an internal
continuity contract, not the product or command name.

- daemon logs under `~/.local/state/ibkr/` by default
- updater and transport scratch, and the downloaded list of past earnings
  reports, under `~/.cache/ibkr/`; daemon business state,
  market observations, membership, regime, breadth, and gamma authority live in
  `daemon.db` or refreshable memory rather than cache files
- optional user configuration under `~/.config/ibkr/config.toml` and policy
  files under `~/.config/ibkr/policies/`
- on macOS, a launchd agent file,
  `~/Library/LaunchAgents/com.osauer.canary-daemon.plist`, which keeps the
  daemon running
- daemon state, orders, proposals, opportunities, decisions, observations, and
  statement projections in `~/.local/state/ibkr/daemon.db` by default
- paired-app device, alert, delivery, and relay state under the configured app
  state directory
- optional diagnostic wire logs only when explicitly enabled with the diagnostic environment variables documented in [SECURITY.md](./SECURITY.md#diagnostic-data-sensitivity)

These files can contain account-sensitive information. Protect your local user account and avoid sharing logs without redaction.

## Network access

Normal operation requires access to your configured IB Gateway or TWS API
socket, or to OpenD. The project makes these additional outbound connections:

- `install.sh` and `canary update` contact GitHub Releases when the user asks
  to install or update. The paired app also checks GitHub Releases after app
  bootstrap, cached for six hours, so it can show a newer stable version. These
  requests disclose release/platform metadata, not broker account data.
- The npm launcher (`npx @osauer/canary-mcp`) downloads Canary's release from
  GitHub on its first run at each version. npm itself contacts its registry.
- The rulebook's automatic earnings refresh queries Nasdaq once per held or
  requested underlying that needs current evidence. Each request discloses the
  normalized ticker symbol, so a third party can infer that the name is being
  evaluated and it may be a current holding. The request does not include
  account identifiers, quantities, balances, cost basis, or P&L. The
  subscription-gated Wall Street Horizon corroboration path remains inside the
  configured IBKR connection.
- While a held US name has no current earnings date from those sources, the
  daemon downloads one file a day from the project website
  (`osauer.dev/canary/`, hosted on GitHub Pages): past earnings reports of
  every NYSE and Nasdaq company, built from SEC filings. Everyone downloads
  the same file and names are matched locally, so the request shows the host
  that an address runs Canary, never which names it follows. Canary does not
  contact the SEC.
- Market-event refreshes download Nasdaq Reg SHO and trading-halt feeds and
  IBKR's public short-stock inventory. Those are whole-market files or feeds;
  held symbols are matched locally and are not sent as query parameters.
- Regime refreshes download public series from FRED, CBOE, the Federal Reserve,
  and the US Treasury. The requests contain no portfolio or account fields.
- When the owner enables the cash sweep, it reads TreasuryDirect's public list
  of Treasury bills over HTTPS to name US bills, and the request sends no
  account data.
- For each bond you hold, and for each bond you ask to buy, Canary looks up
  the bond's issuer, coupon and maturity by its identifier. A US Treasury's
  CUSIP goes to TreasuryDirect in the URL. Any other bond is matched on this
  machine against the ECB's public list of eligible assets, which is
  downloaded whole. A UK or Canadian government bond that is not on that
  list has its ISIN sent to OpenFIGI (`api.openfigi.com`). TreasuryDirect or
  OpenFIGI can infer from a lookup that the bond is held or being
  considered. No account identifier, quantity, balance or API key is sent.
- The short-interest screen downloads FINRA's public equity short-interest
  file from `finra.org`. It is a whole-market file; symbols are matched
  locally.
- German bill maturity checks read exact public ISIN factsheets from
  `www.deutsche-finanzagentur.de` over verified HTTPS. The public ISIN is in
  the request path; no holdings, balances, account identifiers or credentials
  are sent. Redirects are refused and failed reads supply no stale evidence.
- Macro refreshes download public economic calendars and official feeds from
  BLS, the New York Fed, BEA, the Federal Reserve, and the ECB. The requests
  contain no portfolio or account fields. Requests to BLS name Canary and its
  product site, because BLS blocks automated clients without owner contact
  information; they carry no user name or contact address.
- The S&P 500 constituent refresher downloads Wikipedia's public constituent
  list, symbols and GICS sectors, on its schedule unless disabled in config.
  Holdings are matched locally. Index fund sector weights used for allocation
  look-through are embedded in the binary; no fund issuer is contacted.
- Configured IBKR Flex reconciliation contacts IBKR's Flex Statement service
  using the user's query credential and receives the requested broker report.
  That report is exchanged with IBKR, not with this project's maintainer.
- When the owner configures `[cash_ledger]`, Canary reads the selected account's
  currency ledger from an existing authenticated IBKR Web API session. The
  account identifier and any private bearer credential go only to the specified
  local Client Portal Gateway or verified `api.ibkr.com`; responses stay local.
  It never starts a brokerage session or sends orders, and does not log tokens,
  account identifiers, HTTP bodies or credential-file paths on failure.
- When the user enables `canary app --remote`, authenticated app HTTP and SSE
  traffic passes through the configured Cloudflare relay. Unless you set
  `CANARY_APP_REMOTE_URL` to a relay of your own, that is
  `https://remote.osauer.dev`, a Cloudflare Worker the maintainer runs. The
  traffic can include portfolio/account fields returned to the paired phone.
  The relay passes it on; its code stores only a connection token and that
  token's expiry time. It never holds the local device grant, daemon
  credentials, or broker credentials.
- When Web Push is enabled, the browser's push service receives a redacted
  alert payload plus normal delivery metadata. Web Push does not use the remote
  relay.

`canary feedback` and the `canary_feedback` MCP tool make no network
connection. They write a report with account-specific details removed and a
link to a new GitHub issue; the report becomes public only if you open that
link and submit the issue.

Like any HTTPS/FTP client, these connections also disclose ordinary network
metadata such as source IP, timing, user agent, and the requested endpoint to
the destination and intervening infrastructure.

## Deleting data

To remove local runtime state, quit MCP clients, stop the daemon, and delete the relevant local directories:

```sh
canary stop
canary daemon --remove-agent   # macOS only: removes the launchd agent file
rm -rf ~/.cache/ibkr
rm -rf ~/.cache/canary-npm       # only if you used the npm launcher
rm -rf ~/.local/state/ibkr
```

Delete `~/.config/ibkr/` if you also want to remove local configuration and policy files.

## Contact

Report security issues privately through GitHub Private Vulnerability Reporting as described in [SECURITY.md](./SECURITY.md). For privacy or data-handling questions, open a GitHub issue without account-specific details.
