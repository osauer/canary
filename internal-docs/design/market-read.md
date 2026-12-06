# Market read

`market.read` (`canary market read --json`, `canary_market_read`) answers one
question during the US cash session: what is today doing against yesterday? It
reads the S&P 500 against the prior session's range, SPY volume against the same
time of day, VIX against its line, the largest companies against their opening
gaps, and the account's held underlyings against their prior range. Read this
before changing `internal/daemon/market_read*.go`.

State, checked against the code 2026-12-06 10:07 CET: built. It is descriptive
and feeds no decision, order or policy.

## Contract

- Every level comes from data. Every threshold is a named constant, returned in
  `thresholds` with `heuristic: true`. Tag codes and conditions are in
  `market_read_tags.go`.
- A value that could not be measured is absent, with a `*_unavailable` reason.
  Nothing is zero-filled or carried from another session.
- The read keeps no state and opens no standing market-data line.
- `held` names the underlyings of current positions, at most twelve, never a
  quantity, value or account id. A result answers only in the account scope it
  was read in.
- Under OpenD the read is not served: OpenD supplies neither index.

## Budget

- A read answers within five seconds with what it has.
- History comes from the chart cache only. A missing series is unavailable for
  this read and fetched in the background, at most once per ten minutes. Never
  fetch it inline: before 2026-11-24 that timed the read out and made charts and
  the tape wait behind it.
- Quotes are brief looks released after the read. Held names use a line the
  daemon already holds where there is one.
- One result answers every caller for 30 seconds; a read in flight is joined.

## Bars and tags

- The session and the prior session come from the official calendar, never "the
  last bar".
- A forming bar is never measured. During the session, bars older than 15
  minutes are still served for the chart with `bars_stale: true` and draw no
  tags.
- The index carries no volume; SPY is the named proxy. A volume bucket needs at
  least three prior recorded sessions, and `relative` is absent unless every
  completed bucket has a baseline.
- A level holds after two consecutive completed closes beyond it, so one print
  never flips a tag. VIX crosses back only beyond a band.
- Tags are drawn while the session is open and kept as they stood after the
  close. `tag_events` traces when each began and ended.
- Leader and Nasdaq-relative tags read current quotes, not bars, and have no
  hold.

## Before the open

`indicated` and `indications` say what the open is indicated to do, from the ES
and NQ front futures and the leaders' pre-market prices. They are kept apart
from the tags: pre-market trade is thin and nothing there has held.

- There are no tags, no `index.position`, no leader states and no held day range
  before the open, because the quote's open, high and low still name the prior
  session.
- A price equal to the previous close, or a trade timed before the session's New
  York day, is the prior session's and is no indication.

## Leaders and held names

- Leaders are the market tape's fixed basket, one share line per company.
- A gap up holds while the price is at least half the gap above the prior close.
  Under the prior session's low is `below_prior_low`, ahead of every other
  state.
- After the close, states come from the session's daily bar, never a later
  print.

## Replay

`TestMarketReadReplay` (env `MARKET_READ_REPLAY_DATA`; no data is committed)
steps a recorded session bar by bar. Run it before changing a tag: `gap_holds`,
`stress_easing`, `breakdown_on_volume`, `leaders_breaking_down`,
`testing_prior_low` and the VIX band each came from a replayed session the
earlier tags misread.
