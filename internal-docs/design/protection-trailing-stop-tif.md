# Time in force for protective trailing stops

Which orders may be good-till-cancelled and who decides. State 2026-12-06
09:56 CET: built, checked at Canary 5ca14221; design of 2026-08-12.

- The protection policy owns the choice: `[buckets.trailing_stop] tif` is
  `"DAY"` (the default) or `"GTC"`. A DAY stop dies at each session close and
  misses the overnight gap; GTC is the owner's explicit decision.
- Any other value fails policy validation, even with the bucket disabled, and
  blocks proposals. Nothing maps an unknown value to DAY.
- Preview and the wire validator accept GTC only for `TRAIL`, `TRAIL LIMIT`
  and the stop child of a protected Add ([position-add.md](position-add.md)).
  A modify keeps the open order's value. Broker WhatIf has the final word.
- The option profit trail is DAY only (`[buckets.trailing_stop.options] tif`),
  so decay cannot leave a premium trail working across sessions.
- A preview whose value differs from the proposal's is refused (`tif_drift`).
- A GTC row is never closed by the calendar, only by the broker's error 135 on
  a write or by the open-order reconcile finding it absent from a complete
  snapshot (`closed_reconciled`: cancelled or filled stays unknown locally).
- Accepted: IBKR cancels GTC orders on corporate actions (the reconcile
  catches it within one sweep), and a DAY option trail can still trigger from
  same-session decay.
- Accepted: a standing stop blocks a second protective proposal for the same
  contract and side whatever its quantity (`existing_protective_order`).
- Downgrade: an older binary rejects the key and blocks proposals, so remove
  it first. A GTC order already placed keeps working at the broker.
