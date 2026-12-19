# Scheduled log monitor

`go run ./internal/cmd/log-monitor` reads the daemon and app logs incrementally and
reports incidents, not lines: one bounded, redacted JSON object (report
`version` 4). It never calls the daemon, starts a service or opens
`daemon.db`. `-h` lists every flag and default.

For an investigation always pass `-commit=false` with separate
`-daemon-offset`, `-app-offset`, `-daemon-crash-offset` and `-open-items`
paths. A dry run creates and updates no cursor or open-items state.

On macOS the default app input is `~/Library/Logs/ibkr/app.err.log`, the
launchd stderr log `canary setup app` creates; use `-app-log` otherwise.

## What needs the owner

`needs_attention` is true exactly when the `attention` array is non-empty. A
scheduled reader leads with `attention` and reports nothing else as needing
the owner.

| Reason | When |
| --- | --- |
| `error` | any ERROR or FATAL line, panic, crash-log content, or an ERROR connectivity line |
| `new_family` | a family absent from the 28-day history and not declared |
| `long_incident` | an incident at least `-incident-attention` long (default 15m) |
| `open_incident` | an incident still open at the end of the window |
| `grew` | a carried item whose count at least doubled and rose by 3 or more |
| `coverage` | a coverage gap (missing, stale, rotated or unmirrored log) seen for the first time |

Everything else is informational. Connectivity events chain into one incident
that owns the WARN and ERROR lines around it and stays open across runs until
every subject it broke has recovered. Other lines are grouped by family, a
short key that never contains a name. A family seen on at least 7 prior days
at no more than double its usual count is `standing` and never raises
attention.

## Owner-declared states

`-states` (default `~/.config/ibkr/log-monitor-states.json`) lists conditions
the owner already knows. The monitor only reads it. Declared items are counted
under `declared` and never raise attention. Panics and crash output cannot be
declared.

```json
{
  "version": 1,
  "declarations": [
    {"match": "usbond", "reason": "US bond market holiday", "dates": ["2026-11-11"],
     "declared_at": "2026-11-10T20:00:00+01:00", "declared_by": "owner"},
    {"match": "app:log_coverage_stale", "reason": "app stopped while travelling",
     "until": "2026-11-30", "declared_at": "2026-11-01T09:00:00+01:00", "declared_by": "owner"}
  ]
}
```

- A one-word `match` is compared with an item's keys only: family or kind,
  incident subject (`backend_link`, `gateway`, `farm`, a farm name), failure
  run subsystem, each optionally prefixed `app:` or `daemon:`. A phrase with a
  space matches the redacted sample text.
- A declaration needs `until` (optionally with `from`) or `dates`. Nothing is
  declared forever.
- A connectivity incident is declared only when every subject in it is.

## Coverage and privacy

- A missing log, 24 hours of inactivity and lost rotation history are coverage
  gaps. They need the owner the first time and are carried afterwards. A clean
  scan is not proof that every service is healthy.
- For a daemon on another machine, point `-daemon-log` at a local mirror and
  `-daemon-mirror-status` at its sync record (`version: 1`, `last_success`). A
  record older than `-mirror-stale-after` (20 minutes) is a coverage gap. The
  mirror must append in place and rotate by rename.
- The daemon's `<log name>.crash.log` is reported as one ERROR `crash_output`
  signal naming the first line and the line count, never the trace.
- Cursor and open-items files are private and hold counts and digests, never
  log text.
- Reports never name a current holding. The monitor reads the account-data
  gate's private list (`~/.cache/ibkr/holdings-denylist`) and writes
  `[holding]`. Without the file, contract names are withheld as `[contract]`.
- Messages carry no account ids. Order references read `[ref]`.
- The monitor never infers recovery from a broker code alone.
