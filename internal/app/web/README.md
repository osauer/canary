# Canary mobile app

The small PWA served by `canary app`: is the local IBKR setup alive, what does
the account look like, and does the stress read want attention. Rules for
changing it are in [AGENTS.md](AGENTS.md); the refresh workflow and gates are
in the [SPA development guide](../../internal-docs/guides/canary-spa-dev.md).

## Run and pair

Start the app host on the Mac that runs TWS or IB Gateway, then pair a phone
from another terminal and scan the QR code:

```sh
canary app
canary app pair
```

The QR opens a short-lived pairing URL, not a permanent secret. After pairing
the browser keeps its own device key, so restarting the app does not require
pairing again. Restart only the app host with `canary app restart --timeout
15s` or `canary restart --app --timeout 15s`.

## What the app may do

- It renders what the daemon serves. It never infers sizing, a
  recommendation, eligibility or a cutoff of its own.
- A real zero stays a number. A value the broker did not send shows `--`. The
  app never supplies USD when the base currency is unknown.
- Stale or unknown sources stay visible with their source and as-of.
- Quote move, broker Daily P/L and Open P/L stay visibly distinct.
- Edge is a read-only review with no trading control. Opening a finding never
  starts Flex or historical-data work.
- Broker actions use the typed daemon routes and the same preview,
  confirmation, account, mode, freeze and journal gates as the terminal.
- `PAPER` is shown as a deliberate identity (red field, white text), not as a
  severity.

The app host keeps one push setting, `alert_settings.mode` (`none`, `act_only`
or `watch_and_act`), changed on the Settings tab and stored with the
paired-device state under `CANARY_APP_STATE_DIR`.

## Icons

App icons are generated PNGs; `icon-512.png` is the canonical asset. The
second form recrops it from the original source sheet:

```sh
internal/app/web/generate-icons.sh
CANARY_ICON_SOURCE_SHEET=/path/to/source.png CANARY_ICON_CROP=y,x,height,width internal/app/web/generate-icons.sh
```
