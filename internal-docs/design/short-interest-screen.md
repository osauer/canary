# Short-interest research

`canary short-interest screen --json` and MCP `canary_short_interest_screen`
rank US equities by FINRA's reported short interest. This page is for anyone
changing the read. State at 2026-12-06 10:05 CET: built, read-only
(`short_interest.screen`, `internal/daemon/short_interest.go`).

- The universe is FINRA's twice-monthly equity short-interest publication,
  listed funds and OTC included. It is independent of the borrowing-fee screen
  and of the owner's holdings.
- The daemon downloads only from FINRA's fixed origins, on demand at most
  every six hours. An RPC read never downloads. A failed refresh keeps the
  last good publication and marks its rows stale.
- Receipt time is not settlement or publication time, and no publication date
  is invented.
- Source filters cover the whole publication. Price and turnover filters cover
  only rows with market context; the covered, pending and unavailable counts
  say how many. Repeated reads do not bypass broker pacing.
- Short interest is not daily short-sale volume, a borrower fee, a lender
  yield or a trading signal.
- Percentage of float is absent: no verified dated free-float feed exists, and
  shares outstanding are never substituted.
- FINRA's average daily volume covers its reporting interval, not the 20
  sessions of the market context, and FINRA floors days to cover at 1.00.
- The read changes no policy, broker setting or order, and uses no paid feed.
