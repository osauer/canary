# Canary SPA development

How to change the app served by `canary app` and verify what the browser
really shows. Read with [internal/app/web/AGENTS.md](../../internal/app/web/AGENTS.md) and the
[authority matrix](../../.agents/docs/spa-authority-matrix.md), which owns the
P/L wording rules.

## The app is embedded

The SPA is compiled into the `canary` binary and served by the long-running
`canary app` process. After an edit under `internal/app/web`, install a new binary and
restart the app host before trusting the browser:

```sh
make app-refresh
canary app pair --public-url http://127.0.0.1:8765 --json
```

The first installs, restarts and prints a local pairing URL. The second makes
one for a fresh browser context; open the returned `.url`. Keep the shared
host on the LAN-capable default bind so one process serves the local browser
and the paired phone. Codex previews use the `canary-preview` skill on port
8766 and leave 8765 alone.

## Gates

```sh
make app-check                                      # fast contracts, every edit
make app-refresh-smoke APP_SMOKE_BROWSER=webkit     # rendered behaviour; pairs
make app-smoke-read-only APP_SMOKE_BROWSER=webkit   # no pairing, no mutation
make app-render-check APP_SMOKE_BROWSER=webkit      # hermetic, synthetic
```

- `app-smoke-read-only` installs and restarts nothing. It allows only GET and
  HEAD against the running loopback host, compares every served asset with
  this checkout, and ties the listener to the installed binary and commit. Use
  it when pairing and settings changes are forbidden.
  `APP_SMOKE_REQUIRE_READY=true` makes alert-pipeline readiness binding.
- `app-render-check` is the binding browser gate for pairing, reload,
  device-cookie recovery and rendering. It blocks every external request, so
  it cannot reach the desk daemon or account data. Never combine it with a
  fixture that discovers the default daemon.
- Before completion run the repository gate from `AGENTS.md`.

## Rules

- Browser QA is read-only.
- When a regime label looks benign but readiness is degraded or data is
  missing, fix the posture in the backend snapshot, not in CSS.
- A live smoke failure is evidence. Report the first failure, with its
  assertion and log path, even when a rerun passes.
- If in-app browser screenshots time out, Playwright with WebKit is a valid
  fallback. Say which surface produced the image.
