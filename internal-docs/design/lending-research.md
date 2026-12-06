# Lending research reads

Three read-only reads show what borrowers pay for US stocks. This page is for
anyone changing them or consuming them from Desk. State at 2026-12-06 10:05
CET: built, in CLI and MCP. Earned lending income is a different read
(`canary_lending_fees`, [securities-lending.md](securities-lending.md)).

| Read | CLI | MCP | Scope |
|---|---|---|---|
| Named rates | `canary lending rates --symbols ...` | `canary_lending_rates` | 1–100 explicit symbols |
| Screen | `canary lending screen --min-rate 50 --limit 25` | `canary_lending_screen` | IBKR's US short-stock bulk feed |
| Market context | `canary lending market --symbols ...` | `canary_lending_market` | 1–100 explicit USD names from the feed |

- The rates are indicative borrower fees. They are not the owner's lending
  yield, a guaranteed allocation, earned income or a buy recommendation.
- A missing, stale or unverified-scale rate is never zero and never ranks as
  current. `status: unavailable` is distinct from a screen with no matches.
- The screen filters and sorts in the daemon before limiting. Incomplete
  market coverage is reported as covered, pending and unavailable counts, so a
  partly filled screen is not a negative.
- No read fans out broker requests. The screen uses the existing bulk feed and
  cache; market context is filled by one background worker shared with the
  other research screens.
- A name IBKR does not recognise reads unavailable and is not asked again
  until the broker session changes, and for at least 30 minutes.
- Names come from the provider and do not establish broker identity, listing,
  liquidity or lending eligibility. The feed covers the US only.
- Filters and defaults are research preferences, not risk policy. No read
  enrolls, changes a watchlist or policy, or places an order. Desk's
  thresholds and labels are Desk's presentation, not Canary policy.
