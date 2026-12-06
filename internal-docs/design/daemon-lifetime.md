# Daemon lifetime

On macOS the default daemon runs as a per-user launchd agent, so it survives
the app that started it. Read before changing how a daemon is started, stopped
or restarted. State: built for macOS on 2026-11-22 (owner instruction 09:13
CET: build it, starting at login is fine); code in
`internal/dial/agent_darwin.go`. The end-to-end proof is pending.

## Why

On 2026-11-22 the daemon died without a log line one second after the desktop
app whose terminal had started it quit to update. macOS ends every process in
a quitting app's coalition. `setsid`, a double fork and the private disclaim
attribute all leave the daemon in the starter's coalition (measured); only
launchd starts a process outside it. With an order working and no client
asking, a dead daemon leaves fills and cancels unwatched.

## Contract

- `canary restart` installs and loads the agent
  (`~/Library/LaunchAgents/com.osauer.canary-daemon.plist`) for the binary it
  restarts. `canary update` and `make restart-daemon` run `canary restart`.
  Nothing else installs it.
- Any other start uses the agent only when it is installed for this binary and
  this scope: the four `XDG_*` roots, `CANARY_CONFIG`, `CANARY_LOG` and
  `CANARY_SPX_MEMBERS_AUTO_REFRESH`. Otherwise the start is direct.
- A development build, a test with its own HOME or socket, and a login without
  a GUI session never touch launchd. The agent is bound to the socket a caller
  actually starts: a unit test once unloaded the live agent.
- One agent per user. A restart in another scope leaves it alone, starts
  directly and says so.
- Under the agent the daemon ends every exit it chooses with status 0 and
  checks the operator's stop intent before it starts, because launchd restarts
  the job after a signal or a non-zero status and starts it at login.
- A restart unloads the agent on its socket and waits until launchd lets go
  (`QuiesceDaemonAgent`) before its start budget begins.
- `canary daemon --remove-agent` unloads the agent and deletes the file. It
  refuses while the daemon runs; stopping is `canary stop`, which guards a
  working order.
- The job runs as `ProcessType Interactive`. As `Background` the daemon took
  2m15s to start serving instead of half a minute.

Rejected, so nobody retries them: `launchctl submit` (unloaded with the app in
the incident), a watchdog (dies in the same coalition), and passing the
startup reservation on a token file (two races).

## Not built, not proven

- Proof pending: the daemon alive after the next self-update of the app that
  started the restart. On that update check the system log line "Setting
  ignorable launch jobs"; why macOS kept one agent and unloaded two is
  inferred from one incident.
- No test covers status 0 on a refused start or the early return on a stop
  intent. The clean stop was observed live.
- A client that embeds an older Canary starts the daemon directly, inside its
  own coalition.
- A deterministic panic at start is restarted by launchd for as long as it
  lasts. One such site is known (`internal/daemon/cash_policy_settings.go`).
- A warning that the previous daemon ended without a shutdown is not built. A
  kill still leaves no trace.
- The restart hint "run: kill" for a stuck daemon is unchanged; under the
  agent launchd restarts a killed daemon.
- Linux is unchanged: `setsid` only. A starter inside a systemd unit that
  kills its control group takes the daemon with it. Starting with
  `systemd-run --user` is reasoned, not built or tested.
