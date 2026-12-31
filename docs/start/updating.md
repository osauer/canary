# Updating

Updated: 2026-12-30 08:56 CET

Replacing the `canary` binary on disk does not swap processes already in
memory; an update takes effect only after restarting the daemon, app and any
Model Context Protocol (MCP) host.

## Updating the binary: `canary update`

Check or apply the latest release within your installed major version:

```sh
canary update --check    # print target release without modifying disk
canary update            # verify, replace binary and prompt to restart
```

`canary update` never crosses major versions automatically
([Moving to a new major version](#moving-to-a-new-major-version)). It verifies
the Ed25519-signed `SHA256SUMS` against the pinned public key (with no bypass
flag) and overwrites the installed binary, staging downloads in
`~/.cache/ibkr/update/`. The paired app footer runs the same check.

| Situation | Action |
| --- | --- |
| Non-interactive shell, script or cron | Pass `--restart` or `--no-restart` explicitly (exits non-zero otherwise). |
| Custom install directory | Keep `CANARY_INSTALL_DIR` set to that directory. |
| Corrupt binary or local dev build | Run `canary update --force` (dev builds are never overwritten without `--force`). |
| `canary-trading` installation | Refused by `canary update`. Download and [verify](../reference/releases.md#verifying-a-download) `canary-trading-vX.Y.Z-<os>-<arch>.tar.gz`, replace the binary, and run `canary restart`. |
| Source build | `go install github.com/osauer/canary/v5/cmd/canary@latest` (module build), or from a repository clone `make install GO_TAGS=""` (standard; clears the Makefile's default `-tags trading` flag) or `make install` (trading), then `canary restart`. |
| Pre-rename `ibkr` binary | Run `install.sh` ([Install and first run](install.md#pick-an-install-path), setting `CANARY_INSTALL_DIR` if non-default), then `canary restart`. Config and v2+ databases carry over (pre-v2 state must open once in latest v2.x first). |

`--restart` restarts only an already-running app and daemon; run
`canary restart` to start a stopped daemon. Compare `canary version` (binary on
disk) against `canary status` (running daemon).

## Moving to a new major version

`canary update` and the paired app announce new major lines without installing
them. Review the [release notes](https://github.com/osauer/canary/releases) and
[Moving from v4 to v5](../reference/releases.md#moving-from-v4-to-v5) (or
[v3 to v4 for Go](../reference/releases.md#moving-a-go-program-from-v3-to-v4))
before upgrading. Schema upgrades are one-way: older releases refuse upgraded
databases rather than misread them.

Upgrading to v5.1.0 or later migrates `daemon.db` on a verified copy at first
start (neither v5.0.0 nor v4.6.4 opens it afterwards). Ensure free disk space
of at least twice `~/.local/state/ibkr/daemon.db` plus 1 GB on the state
volume, plus temporary sort space in `SQLITE_TMPDIR`, `TMPDIR` or `/var/tmp`
(which can spike above 10x `daemon.db` when open-order responses dominate the
file). From v5.1.1+, the daemon pre-checks both volumes before starting the
upgrade and logs exact space requirements without touching `daemon.db` if
short.

To cross to the latest major release, re-run your original install method
([Install and first run](install.md#pick-an-install-path)): `brew upgrade canary`
for Homebrew, or inspect and run `install.sh`, followed by `canary restart`.
Unpinned `npx -y @osauer/canary-mcp` tracks the newest major version
automatically unless pinned (e.g. `@osauer/canary-mcp@4`).

## Restarting local processes: `canary restart`

Restart running processes after replacing a binary, editing `config.toml` or
clearing a wedged gateway session:

```sh
canary restart                  # running app first, then daemon (starts daemon if stopped)
canary restart --app            # app only
canary restart --timeout 30s    # extend clean-stop deadline
canary restart --force          # kill an unresponsive process
canary restart --json           # machine-readable status and gateway health
```

- App and daemon restarts are sequential, not atomic: if the daemon step fails,
  fix the error and re-run `canary restart`. Stopped apps remain stopped unless
  `--app` is passed.
- When `CANARY_SOCKET` points to a non-default daemon, `canary restart`
  restarts only that daemon (restart its app separately with `--app`), and
  Canary refuses to stop an app running under an unverified user/profile.
- MCP hosts hold their own `canary mcp` child processes across chats; quit and
  relaunch the host after updating.

## Updating Claude Desktop MCPB installs

If Claude Desktop was wired via `canary setup claude-desktop`, `canary update`
followed by quitting (Command-Q) and reopening Claude updates it.

If you installed the standalone [`canary.mcpb`](https://github.com/osauer/canary/releases/latest/download/canary.mcpb)
extension, `canary update` does not reach its embedded binary: download and
open the latest `canary.mcpb`, quit and reopen Claude Desktop, and run
`canary_status` to compare `mcp_client.version` with `daemon_version`. When the
bundle trails a newer running daemon, `mcp_client.update_notice` flags it; when
`mcp_client.activation_required` is `true`, run the printed
`mcp_client.restart_command` in a terminal (omitted for trading daemons, which
you update and restart manually).

## S&P 500 membership and exchange calendars

- S&P 500 list: auto-refreshes daily (early morning New York time and on
  startup) from [Wikipedia's S&P 500 list](https://en.wikipedia.org/wiki/List_of_S%26P_500_companies),
  falling back to the last good cache (`cache:YYYY-MM-DD`) or embedded snapshot
  (`embedded:YYYY-MM-DD`) in `canary status`. Pin the embedded list offline via
  `[spx] members_auto_refresh = false` or `CANARY_SPX_MEMBERS_AUTO_REFRESH=0`.
- Exchange calendars: compiled into the binary and updated via Canary releases;
  dates past built-in coverage return `unknown`
  ([Market calendars](../understand/concepts.md#market-calendars)).
