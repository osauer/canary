# Review guide

Canary drives one live brokerage account, so a review weighs a change by what
it can do to that account and to the person reading its output. The rules
themselves live in [AGENTS.md](AGENTS.md); this page says what to look for.

## Important

- A path that can send, change, cancel or stage an order without passing the
  daemon's authorisation, the preview, the freeze or the trading status.
- Account data (figures, holdings, account ids, order references) in a
  committed file, a log line, an error or public output.
- Information removed from CLI, MCP or app output without a changelog line and
  an updated golden.
- A change to stored state that the running build cannot start on, or that
  cannot start on the running store (`make store-compat-check`).
- An owner-policy number (limit, cap, minimum, expiry) written into code
  instead of read from policy.
- A new order shape, or a change to what Canary sends the broker, without a
  scenario in `make test-sim`.

## How to report

- Every claim about behaviour cites the file and line that shows it. A claim
  about an IBKR wire field cites IBKR's own definition, not Canary's encoder.
- When a defect is a pattern, list the other places it occurs.
- At most five style nits, after the findings that matter.

## Skip

`CHANGELOG.md`, generated docs, golden files updated together with their
renderer, `dist/`, and anything `make check` already enforces (formatting,
vet, staticcheck, modernize, vulncheck).
