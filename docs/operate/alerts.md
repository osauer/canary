# Alerts and notifications

Updated: 2026-12-06 09:53 CET

Canary evaluates nine background alert sources (portfolio stress, market
regime, rulebook, risk policy, protection, order integrity, reconciliation,
governance and data health) and classifies severity as `observe`, `watch`,
`act` or `urgent`. Active episodes appear under `Alerts` in
[the paired app](app.md) until cleared (there is no CLI alerts subcommand;
`canary brief` and `canary rules` surface the underlying rows).

## Phone notification levels

Configure push filtering across all paired devices in the app under `Settings ->
Notifications -> Phone alerts` (and grant browser or progressive web app, PWA,
notification permission on each device):

| Setting | Severities pushed on open |
| --- | --- |
| `Off` | None (`Alerts` inbox still updates). |
| `Action required` | `act` and `urgent` |
| `Watch + action` | `watch`, `act` and `urgent` |

- `observe` never pushes; raising the filter does not retroactively push
  already-open alerts; and conditions already active on first account sight are
  listed without paging.
- Push payloads carry fixed redacted text with no account ID, symbol, quantity
  or balance; tapping opens `Monitor` or `Alerts` without marking items read.

## Silence, delivery proof and authority

Silence implies all-clear only when `canary data health` is current; missing or
stale inputs remain unknown. Push-service acceptance does not prove handset
display (failed dispatches retry at 1, 5 and 15 minutes and surface an `Alerts`
banner); verify end-to-end delivery via
[Prove the phone receives pushes](app.md#prove-the-phone-receives-pushes).
Alerts never authorise, place, modify or cancel orders or alter freezes or
policy limits.
