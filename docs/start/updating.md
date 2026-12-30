# Updating

Updated: 2026-12-30 08:56 CET

After this page you can move Canary to a new release and make the running
processes use it. A replaced binary does not change a process that is already
running: the update is active only after a restart.

## Updating the binary: `canary update`

```sh
canary update --check    # show what would be installed; changes nothing
canary update            # install, then ask whether to restart
```

`canary update` installs the newest stable release with the same major version
as the installed one and never crosses to the next major version by itself;
see [Moving to a new major version](#moving-to-a-new-major-version). It
verifies the release's signature and checksum against a key built into your
current binary and refuses a release that fails; there is no flag to skip the
check. The old binary is not kept.

Updating to v5.1.0 or later from an earlier version upgrades the database at
the first start and cannot be undone;
[Moving to a new major version](#moving-to-a-new-major-version) says what it
needs.

| Situation | What to do |
| --- | --- |
| Script, cron or any shell without a terminal | Pass `--restart` or `--no-restart`. Without one the command exits non-zero and installs nothing. |
| Installed in a custom directory | Keep `CANARY_INSTALL_DIR` set to it when updating. |
| Corrupt binary, or a development build | `canary update --force` reinstalls the latest release. Development builds are never replaced without it. |
| Trading build | `canary update` refuses to install, because it serves only standard binaries. Download and verify the matching `canary-trading-vX.Y.Z-<os>-<arch>.tar.gz` from the release, replace the binary, then run `canary restart`. |
| Built from source | `make install GO_TAGS=""` builds the standard binary; plain `make install` builds the trading build. Then `canary restart`. |
| Binary still named `ibkr` | Run the installer once instead of the old updater; see below. |

`--restart` restarts only the app and daemon that were already running. Run
`canary restart` afterwards to start a daemon that was stopped.

Afterwards `canary version` shows the installed build and `canary status` the
build the daemon runs. A version mismatch warning means the daemon has not
been restarted yet.

The paired app runs the same check and offers the same update in its footer.

An installation from before the rename to Canary cannot update itself. Run
the current installer, which verifies the release before installing:

```sh
curl -fsSL https://raw.githubusercontent.com/osauer/canary/main/install.sh | sh
canary restart
```

If the old binary lives in a custom directory, pass that directory as
`CANARY_INSTALL_DIR`; the installer refuses to leave an `ibkr` binary
elsewhere on `PATH` and names the directory to use. Configuration and state
are kept. State from before version 2's database must first be opened once by
the latest 2.x release; version 3 refuses it.

## Moving to a new major version

`canary update` and the paired app install releases of the major version you
already have. When a newer major version is out, both say so.

Before you move, read the new version's
[release notes](https://github.com/osauer/canary/releases) for anything the
move needs. A release that changes the format of the stored state cannot be
undone, because an older version does not open the newer format; the daemon
refuses it rather than misread it. The release notes say when a release does
that.

Version 5.1.0 does. Its first start upgrades the database, and neither v5.0.0
nor v4.6.4 opens it afterwards. The upgrade works on a copy and replaces the
database only after the copy has passed every check. Before you update, check
that the disk has free space of twice the size of
`~/.local/state/ibkr/daemon.db` plus 1 GB, or a little more for a database
above 20 GB. The upgrade also sorts the broker's stored answers about waiting
orders in temporary files. How large those get depends on how many answers are
stored; when they make up most of the database, the files can take more than
ten times its size for a short while. They go to the directory in
`SQLITE_TMPDIR` or `TMPDIR`, or to `/var/tmp`, which may be on another disk.
From version 5.1.1 the daemon works out this space too before it starts the
upgrade; version 5.1.0 does not check it. With less than it needs, the daemon
does not start, the database stays as it was, and the daemon log says how much
is needed, where, and how much is free. Free the space and run
`canary restart`.

To move, install Canary again the same way you first installed it. With the
shell installer, which always installs the newest release:

```sh
curl -fsSL https://raw.githubusercontent.com/osauer/canary/main/install.sh | sh
canary restart
```

The installer replaces the binary and leaves configuration and state where
they are. With Homebrew, run `brew upgrade canary` instead. For the other ways
to install, see [Install and first run](install.md#pick-an-install-path).
Afterwards `canary version` shows the installed build.

The npm launcher (`npx @osauer/canary-mcp`) runs the Canary of its own version
and moves to a new major version by itself, unless your AI host's
configuration names one, for example `@osauer/canary-mcp@4`. Scripts and AI
assistants that read Canary's JSON should read
[Moving from v4 to v5](../reference/releases.md#moving-from-v4-to-v5), which
also covers Go programs. From v3, read
[Moving a Go program from v3 to v4](../reference/releases.md#moving-a-go-program-from-v3-to-v4)
first.

## Restarting local processes: `canary restart`

Run it after a manual binary replacement, after editing configuration the
daemon reads, or to clear a stuck gateway connection.

```sh
canary restart                  # running app first, then the daemon
canary restart --app            # the app only
canary restart --timeout 30s    # wait longer for a clean stop
canary restart --force          # kill a process that ignores the stop request
canary restart --json           # result for scripts, with gateway health
```

- A running app is restarted and checked before the daemon is touched. An app
  that was not running stays stopped. The daemon is started even if it was
  not running.
- The two steps are not atomic. If the daemon step fails, the app keeps its
  new process; fix the reported step and run `canary restart` again.
- With `CANARY_SOCKET` set to a non-default daemon, only that daemon is
  restarted. Restart its app separately with `canary restart --app`.
- The MCP process inside your AI host is not restarted. Quit and reopen the
  host to make it use the new binary.
- Run it from the same user and environment the app was started in. Canary
  refuses to stop an app whose profile it cannot confirm.

## Updating Claude Desktop MCPB installs

If you connected Claude Desktop with `canary setup claude-desktop`, it runs the
Canary you installed: after `canary update`, quit Claude Desktop completely and
reopen it. The rest of this section is for the extension, `canary.mcpb`.

The extension carries its own binary, which `canary update` does not touch.
Download the latest `canary.mcpb` and install it again:

<https://github.com/osauer/canary/releases/latest/download/canary.mcpb>

Quit Claude Desktop completely and reopen it. Then ask for `canary_status`
and compare `mcp_client.version` with `daemon_version`. When the extension is
older than the daemon, the answer also carries `mcp_client.update_notice`,
which says so and links the download. It cannot tell when the extension started
the daemon itself, because both are then the same version. If
`mcp_client.activation_required` is true, run the `mcp_client.restart_command`
it gives in your terminal and check again. The host never restarts the daemon
for you. If the daemon is a trading build, no command is offered: update and
restart it from the trading installation.

## Updating the S&P 500 list: automatic

The breadth indicator needs the current index members. The daemon fetches
them from
[Wikipedia's list of S&P 500 companies](https://en.wikipedia.org/wiki/List_of_S%26P_500_companies)
once a day in the early morning, New York time, and catches up at startup. If
a fetch fails or returns an implausible list, the last good list stays in use,
and before any successful fetch the list built into the binary.

`canary status` shows which list is in use:

```text
  S&P 500 list   cache:2026-05-22, 503 names
  S&P 500 list   embedded:2026-05-22, 503 names, refresh network_failed
```

`cache` is a fetched list, `embedded` the built-in one. A trailing `refresh`
note appears only when the last fetch needs attention.

To pin the built-in list, for reproducible results or a machine without
network access:

```toml
[spx]
members_auto_refresh = false
```

`CANARY_SPX_MEMBERS_AUTO_REFRESH=0` or `=1` overrides the file for one daemon
start. Status then reads `refresh disabled (config)` or
`refresh disabled (env)`.

## Updating market calendars: binary release

Exchange sessions and holidays are built into the binary and change only with
a Canary update. A date beyond the built-in coverage reads as `unknown`, never
as a guess from the weekday. After an exchange announces an unscheduled
closure, update Canary once a release carries it.
[Market calendars](../understand/concepts.md#market-calendars) lists the
markets and where each one's coverage ends.

## Where state lives

| Path | Holds |
| --- | --- |
| `~/.local/bin/canary` | The installed binary. |
| `~/.config/ibkr/config.toml` | Optional settings; see the [configuration reference](../reference/config.md). |
| `~/.local/state/ibkr/daemon.db` | The daemon's database. |
| `~/.cache/ibkr/update/` | Download scratch space for updates. |

`XDG_CONFIG_HOME`, `XDG_STATE_HOME` and `XDG_CACHE_HOME` move the last three
when set.
