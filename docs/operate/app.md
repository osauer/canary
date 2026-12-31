# The paired app

Updated: 2026-12-24 13:00 CET

`canary app` serves a progressive web app (PWA) with `Monitor`, `Positions`,
`Edge`, `Alerts`, `Orders` and `Settings` views to paired browsers and phones.
In standard builds the app reads and previews only; in `canary-trading` a
paired device can confirm individual orders, proposals, reductions and vetoes,
whereas standing pre-authorisation arming and queued-order signing require
Canary Desk (private; [Gated orders](orders.md)).

## Pair a phone

Start the app server and generate a short-lived pairing QR code / URL in a
second terminal:

```sh
canary app
canary app pair
```

- On iOS, complete pairing in Safari before choosing `Add to Home Screen` so
  the installed PWA inherits Safari's device credential.
- `canary app` binds `0.0.0.0:8765` by default so LAN phones can reach it while
  local browsers use `http://127.0.0.1:8765` (avoid `--addr 127.0.0.1:8765` if
  pairing a phone; to pair a local browser, run
  `canary app pair --public-url http://127.0.0.1:8765`).
- Control commands (`pair`, `devices`, `status`, `push-test`) run locally only;
  direct HTTP scripts must target `localhost` or an IP literal with
  `Content-Type: application/json`. Paired credentials persist across app
  restarts unless revoked.

## Prove the phone receives pushes

Verify end-to-end handset display rather than relying on push-service
acceptance:

```sh
canary app push-test
```

Tap the `"Canary notification test"` banner on your phone, then inspect the
`Phone push` row in `canary status` (and `canary app status` for delivery
history; reports older than 15 minutes read unknown). Re-paired devices must
re-enable notifications under `Settings -> Notifications`.

## Remote access and LaunchAgent management

To reach your home machine away from the LAN while `canary app --remote` and
Interactive Brokers (IBKR) IB Gateway or Trader Workstation (TWS) stay running,
connect outbound through `https://remote.osauer.dev`:

```sh
canary app --remote
canary app pair
```

To run `canary app` at macOS login via `launchd` (re-run `canary setup app` and
reload `launchctl` whenever changing flags; auth errors log `canary app auth:`
to `~/Library/Logs/ibkr/app.err.log`):

```sh
canary setup app            # add --remote for relay mode
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.osauer.ibkr-app.plist
canary restart --app        # or `canary restart` for app then daemon
```
