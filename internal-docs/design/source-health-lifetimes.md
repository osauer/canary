# Source health and acquisition lifetimes

What the fields of `data.health` mean and how long an acquired fact may be
reused. Read before changing a source-health producer or a reuse window.
State: built; `data.health` stays schema version 1.

## Health dimensions

The added dimensions are optional. Absence means an older producer contract,
not a healthy source. `state` stays the conservative verdict for old clients.

| Field | Meaning |
| --- | --- |
| `availability` | Acquisition as its producer saw it. A failed latest fetch can coexist with retained data. |
| `data_type` | Delivery mode. Delayed or frozen data alone is not an outage. |
| `cadence_state` | `not_due`, `pending` or `overdue`. Not-due does not clear a failed acquisition. |
| `applicability` | `not_relevant` only when the owner verified the current scope needs no evidence. |
| `cause` | `upstream_publication_pending`: the publisher has not released the required observation. An expected delay, set only for `regime:vix_term` and `regime:vvix`. |
| `usability` | The analytical owner's verdict; populated for gamma. |

A required row that is `limited` only for an expected cause counts as an
expected delay, never a source concern. A `not_due` row counts as current.

## Rules

- `last_success` advances only on a real producer receipt. Passive reads,
  not-due scheduling and a not-relevant verdict never advance it.
- History keeps seven days and at most 128 transitions per source; pruning
  sets `history_truncated`. A restart adds an explicit gap and restores no
  availability, entitlement or session. There is no uptime claim across gaps.
- A report page is at most 30 KiB. A source that cannot fit returns an error;
  nothing is dropped silently.
- Front-future resolutions keep contract identities, never prices: six hours
  of reuse capped at the next UTC date. A reconnect or failed refresh never
  returns an old identity as usable.
- Shortable inventory keeps tick receipts two minutes within one broker
  session. A real zero stays an observed zero.
- Only a read of exactly the held-name scope the daemon derived records
  `events:*` health, so an explicit-symbol read cannot overwrite it.
- Borrow fee and shortable inventory are `not_relevant` when a current,
  same-account portfolio holds no short stock. While the stream is not
  current the last such verdict answers for up to 15 minutes; a new name,
  another account or a held short ends it at once.
- In the borrow-fee file `>N` availability is a lower bound and an `NA` rate
  is unpublished, never zero.
- The New York Fed calendar is a dated partial backup. It cannot repair a
  failed BLS source. No alternate credentials, user-agent bypass, hard-coded
  release dates or invented events.
- Gamma: an unclassified warning blocks, and a snapshot polluted earlier stays
  blocked until a valid computation replaces it. Replacement is
  newest-evidence, not best-quality: the first successful compute of the next
  regular options session replaces the snapshot even when its own gates block
  it.
