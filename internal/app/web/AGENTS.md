# Canary SPA

The app served by `canary app` is compiled into the `canary` binary. The root
[AGENTS.md](../../../AGENTS.md) applies; these rules add to it.

## Change and verify

- Assets are embedded: the browser shows the installed binary, not loose
  files. After an edit, `make app-refresh` installs, restarts the app host
  and prints a pairing URL; `canary app pair --public-url
  http://127.0.0.1:8765 --json` makes one for a fresh browser. Port 8765 is
  the owner's phone-paired host: refresh and pair there only with pairing
  authorisation. Previews use the `canary-preview` skill on 8766.
- Gates: `make app-check` on every edit (update `assets.go` and static imports
  together); `make app-render-check` is the binding browser gate for pairing,
  reload, device-cookie recovery and rendering, hermetic and synthetic, and
  must never be combined with a fixture that finds the default daemon;
  `make app-smoke-read-only` (GET and HEAD only, no pairing, compares served
  assets with this checkout) when pairing and settings must not change;
  `make app-refresh-smoke` renders behaviour and pairs.
- Browser QA is read-only, settings and pairing included. Desktop QA does not
  prove behaviour on the paired phone. On macOS, launch Playwright outside
  the sandbox through its API or CLI wrapper; if in-app screenshots time out,
  Playwright with WebKit is a valid fallback, and the report names which
  surface produced the image.
- A live smoke failure is evidence: report the first failure with its
  assertion and log path, even when a rerun passes.

## What the app may show

- It renders what the daemon serves. A posture problem (a benign-looking
  label while readiness is degraded or data is missing) is fixed in the
  backend snapshot, never in CSS.
- `Daily P/L` is start-of-trading-day P/L; `Open P/L` or `Unrealized P/L` is
  current cost-basis P/L; `Realized P/L` is separate; a quote move describes
  the price, not the position. Avoid `total P/L` unless it is defined and
  reconciles. Underlying winners and losers use daily P/L, never quote moves
  or unrealized substitutes. Preserve the daemon's severity vocabulary.
- `status.market_data_access` records recent route refusals, not
  entitlements. Keep cached panels visible; name the symbol and IBKR code
  without duplicate generic faults.
- Borrow source-health chips apply only to short-stock books; active
  held-name borrow flags still render. Halt, LULD and Reg SHO health stay
  unconditional.
- Protection stays reduce-only. Opportunities are daemon-calculated option
  exercises; submit eligibility comes from the daemon snapshot and preview.
  Label reducing short buys `Buy to cover`.
