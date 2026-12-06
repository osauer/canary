# Bounded connection diagnostics

How the daemon keeps an outage to one warning, a reminder and a recovery line
instead of a warning per symptom. Read before changing a log severity for a
connection, storage or P&L failure. State: built; last changed 2026-10-08.

These rules change log severity only. Retries, trading gates, data health and
typed status are unaffected.

## Incidents

- The daemon owns one in-memory connection incident. The first observation
  warns, later details log at debug, a reminder warns every fifteen minutes,
  and a completed connection closes it with a warning.
- A dependent symptom (a history, proposal, opportunity, gamma or breadth
  refresh failing only because the gateway is unavailable) may join an open
  incident and can never open one. Independent defects keep their warnings.
- A session the daemon drops on purpose opens no incident.
- P&L silence has its own incident. Only a frame for the current account
  subscription closes it; a reconnect or rebuild attempt cannot claim
  recovery.
- P&L recovery carries its originating connection and epoch, so a recovery
  from a retired session cannot rebuild a successor's subscriptions. That
  defect was reproduced and fixed; it is not a proven explanation for the
  2026-09-21 feed incident.
- The authority store's fail-closed latch (`corestore: health is blocked`) is
  announced once at WARN through `corestore.Options.HealthObserver`, with
  whether it can recover or needs a restart. Dependent write failures join at
  debug until the recovery line.
- Each incident is fixed timestamps, a counter and a mutex. The log path makes
  no database, network or calendar call and keeps no per-symbol state.

## Crash output

At startup the daemon moves file descriptor 2 to `<log name>.crash.log` beside
the log (`dial.CrashLogPath`), so a goroutine dump or panic cannot bury the
log stream. The log monitor reports new content there as one ERROR signal.

## Configured gateway duty windows

Startup TOML `[daemon]` owns diagnostic scheduling. It is not a runtime
setting.

- `log_calendar_mode = "conservative"` (default) keeps every warning.
  `"scheduled"` declares that the configured markets and padding cover the
  operator's duties, manual orders included: a whole known off-duty incident
  may log at INFO. Unknown scope always warns.
- `log_markets` defaults to `us_equity`, `us_options`, `de_xetra`, `uk_lse`,
  `jp_tse`, `hk_hkex`; `["always"]` disables quieting.
- `log_before_open_minutes` defaults to 360 and `log_after_close_minutes` to
  240; both accept 0 to 720.
- The declaration decides on its own. Held stock venues and API orders can
  only widen it, never veto it. A missing calendar view reads as on duty.

## Wire notice severities

- Code 300 "Can't find EId" and 162 "query cancelled" are debug. 162 "no data"
  is INFO; other 162 texts warn.
- Code 200 for a symbol-only stock lookup is INFO. A 200 for a request that
  carried a conID warns: a known identity stopped resolving.
- A parser misalignment echo (codes 320 to 323, or a venue name missing its
  first byte) logs at ERROR (`pkg/ibkr/notice_misalignment.go`).
- Data-farm breaks and recoveries log at INFO. A break warns once after five
  minutes, and its recovery warns once with the duration.
