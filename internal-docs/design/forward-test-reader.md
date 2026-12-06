# Forward-test reader

The reader counts how far each of Canary's seven registered forward tests has
filled. It is the authority for the counting in `internal/edge/forward_reader.go`
and the screen `canary edge tests`.

State, checked against the code 2026-12-06 10:07 CET: counting is built. No test
can be answered: the statistics are not built, so a complete count reads full,
never answered. Nothing here changes a verdict, a grade or an order.

## Contract

- Only trades executed after a test was registered count (`InForwardSample`).
- The daemon counts at request time from Edge's 365-day review. Nothing is
  stored.
- The rules are frozen as registered (`TestForwardTestRulesAreFrozen`). Each
  test's unit, finality rule and number needed are in
  `internal/edge/forward_tests.go`.
- A sale that Canary's protection sent counts like any other and is marked as
  information.
- A spread is left out of tests 2 to 7 (`part_of_spread`): an option change
  whose order also traded another option on the same underlying. Orders are
  matched by an opaque key, never the broker's id.

## Limits of the count

- Tests 3 and 7 cannot fill (`group_not_worked_out`): test 3 needs premium at
  risk at the last statement, test 7 the underlying's five-session move in
  expected moves.
- Only the 365-day window is read. A test that needs more cannot fill
  (`beyond_window`), and a spread opened before the window is not recognised.
- A spread built from separate orders is not recognised; its long leg counts
  alone.
- Test 2 does not net the underlying's move against SPY.

## Not built

- The statistics that turn a full count into an answer.
- A durable store of counted units.
- Counting a spread as one trade, and grouping a combination order's legs into
  one option episode.
- Telling a hand-placed stop from a sale the holder chose: the statements carry
  no order type.

## For the next build: the answered display

Approved; no code behind it. The data shape of an answer is designed with the
statistics.

- The answer comes first under the question: the finding in one sentence, then
  the plot, then the counts in one line.
- The finding states both groups' figures and counts and says that "both halves"
  means the earlier and later half of the units by date. Test 4 has no pass mark
  and shows a direction only.
- The plot has one row per group with the estimate and bounds printed as
  numbers, so it needs no ticks.
- Zero is drawn `│` where no interval crosses it and `┼` only where one does. A
  bound that is not zero never lands on the zero cell.
- A bound far beyond the estimates is cut at the column's edge and drawn open,
  with its number printed.
- Tests 1 and 2 are answered against a percentile of random draws, not zero.
- No meaning rests on colour alone.
