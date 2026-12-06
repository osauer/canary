# Agent session hygiene

Four rules for handoffs, background waits and long gates in this repository.
State: reduced 2026-12-06 11:05 CET. The earlier session-cost rules were
retired with that cut; they are in this file's Git history.

- A handoff or compaction restates guardrail state: the gateway pins (port,
  account, client id), the freeze status, and what is committed versus in
  flight. Dropping trading state is worse than a large context.
- A background waiter has a bounded timeout and never restarts the daemon
  itself.
- Run a long gate once, in the background or teed to a stable log, and keep
  the process handle. A foreground pipe can be killed by the client timeout
  and lose the output. `make test` already runs `check`; never prefix it.
- The gateway lock prints a keepalive while a gate waits. Prolonged silence
  means the gate is running, not queued.
