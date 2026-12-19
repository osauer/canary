# Canary SPA authority matrix template

Fill this in before changing Canary SPA screens, labels, fixtures, live
snapshots, SSE data, app routes or browser-visible trading or risk posture.

Read first: root `AGENTS.md`, `internal/app/web/AGENTS.md`,
`internal-docs/guides/canary-spa-dev.md` (the refresh workflow and gates), and
`internal-docs/design/platform-settings.md` when settings, config or state
surfaces are involved.

## Matrix

| UI concept | Human label | Authoritative source | RPC/app snapshot path | Fixture/test path | Stale/error behavior | Rendered QA gate |
|---|---|---|---|---|---|---|
|  |  |  |  |  |  |  |

## Semantic checks

- `Daily P/L` is start-of-trading-day P/L.
- `Open P/L` or `Unrealized P/L` is current open-position cost-basis P/L.
- `Realized P/L` is separate. A daily attribution can include realized moves,
  so an unrealized-only total can mislead.
- Quote move and percent move describe the market price, not position P/L.
- Avoid `total P/L` unless the total is defined and reconciles to that
  definition.
- When account Daily P/L is compared with grouped winners and losers, the
  grouped view uses the same daily concept, with tolerance for tick timing.
- Degraded readiness, unavailable rows, stale data and warning details show
  the posture from the backend or app snapshot, never a CSS-only override.

## Workflow

Edits under `internal/app/web` are invisible in the browser until the embedded binary
and app host are refreshed:

```sh
make app-check
make app-refresh
canary app pair --public-url http://127.0.0.1:8765 --json
make app-refresh-smoke APP_SMOKE_BROWSER=webkit
```

Open the returned `.url`. Port 8765 is the owner's phone-paired host: this
refresh-and-pair workflow needs pairing authorisation. Without it, run
`make app-smoke-read-only` and view the app on the isolated preview at
`127.0.0.1:8766` (root `AGENTS.md`, Previews). Before completion run the root
gate from `AGENTS.md`.

## Completion artifact

- Pairing URL command output:
- Browser/DOM evidence:
- Console errors:
- Mobile/responsive viewport checked:
- Screenshot surface (in-app browser, or the Playwright/WebKit fallback):
- Root gate result:
