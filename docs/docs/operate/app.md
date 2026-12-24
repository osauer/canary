# The paired app

Updated: 2026-12-24 13:00 CET

After this page Canary runs on your phone, you have proved that a
notification reaches it, and you know how to reach it away from home.

`canary app` runs on the Mac and serves a web app with five views: Monitor,
Positions, Edge, Alerts and Orders. Settings opens from the gear icon.

## Pair a phone

```sh
canary app
```

In another shell:

```sh
canary app pair
```

Scan the QR code or open the printed URL. The URL is short-lived and holds no
lasting secret; after pairing, the browser keeps a device credential.

- On iOS, pair in Safari first and then use Add to Home Screen, so the
  installed app carries the pairing over from Safari.
- The app listens on `0.0.0.0:8765`, so the phone reaches it at the Mac's LAN
  address and a browser on the Mac at `http://127.0.0.1:8765`. Do not start it
  with `--addr 127.0.0.1:8765` if a phone must pair.
- To pair a browser on the Mac itself:
  `canary app pair --public-url http://127.0.0.1:8765`.
- `canary app pair`, `devices`, `status` and `push-test` work only on the Mac.
  A script that calls their routes itself must use `localhost` or the Mac's IP
  address, not its name, and send its body as `application/json`.

A paired device stays paired when `canary app` restarts. The app asks for a
fresh QR code only when the Mac has rejected the device.

## Prove the phone receives pushes

The push service accepting a notification does not prove that the phone
showed it. Send a test from the Mac:

```sh
canary app push-test
```

Tap the "Canary notification test" notification on the phone, then run:

```sh
canary status
```

The `Phone push` row says that pushes work and which device last showed one,
or names the one thing in the way: notifications off, no phone subscribed, or
the sender unavailable. If the app has not reported for more than fifteen
minutes, the row says the state is not known. `canary app status` prints the
delivery history and the health of alert delivery.

The test never counts as an alert. A phone that was paired again needs
Enable tapped once more under Settings → Notifications.

## Remote access

```sh
canary app --remote
canary app pair
```

Remote mode keeps the app on the Mac and opens an outbound connection to the
relay at `https://remote.osauer.dev`; the pairing URL then uses that address.
It works while the Mac, TWS or IB Gateway and `canary app --remote` stay up.
Paired phones survive restarts and Mac downtime. They must pair again only
when the relay rejects the Mac's saved credentials, which the app logs.

## Keep it running and restart it

```sh
canary setup app            # add --remote for remote mode
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.osauer.ibkr-app.plist
```

This installs the app as a LaunchAgent that starts at login. Its options live
in that file: to change them, run `canary setup app` again, unload the job
and bootstrap it again. A restart cannot override them.

```sh
canary restart          # the app if it runs, then the daemon
canary restart --app    # the app only; starts it if it is not running
```

If a stage fails, fix what it reports and run the command again.
[Updating](../start/updating.md) covers the flags. Sign-in problems are
logged as `canary app auth:` lines in `~/Library/Logs/ibkr/app.err.log`.
