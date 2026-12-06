# Option-chain recorder

Once a session the daemon records a slice of the option chain of every name
the desk holds or a registered strategy declares, so the desk owns an options
panel for its own names. Read before changing `internal/chainrec`,
`internal/daemon/chain_recorder.go` or `canary chains recorded`. State: built;
first version 2026-10-14, coverage by declaration since 2026-10-18.

The recorder is a reader. It never prepares, previews or sends an order, and
no setting, schedule or row can reach an order path.

## Switch

Owner decision 2026-10-18 09:01 CEST: the recorder needs no switch to run. It
records what holdings and registered strategies declare
([strategy-register.md](strategy-register.md), section 4). With nothing
declared and no option held, a due session creates no file and sends nothing.

- `chains.recorder.enabled`: unset runs; `false` is the owner's off switch
  (class `owner`).
- `chains.recorder.symbols`: research names, default none; a collection key
  any origin may change ([platform-settings.md](platform-settings.md)).

Everything else is the fixed plan in `internal/chainrec/chainrec.go`.

## Contract

The data dictionary is the export's column list, `chainCSVHeader` in
`internal/cli/chains.go`, and the schema in `internal/chainrec`. An empty
cell was not observed; it is never zero-filled.

- Underlyings: held USD option underlyings, then declared chains, then the
  research list, at most 12. The rest are recorded as `skipped_symbol_cap`.
- Expiries: the two nearest standard monthlies and the nearest weekly, never
  an expiry on the run's own session date.
- Strikes: within spot ± 20 %, at most 40 per expiry, each as call and put.
- Every selected contract gets exactly one row, whatever happened to it. A
  missing value is unobserved, never zero: an empty cell is not a bid of 0.
- The run starts 30 minutes before the regular US equity close; the close is
  the deadline. A session is recorded at most once and never retried: an
  early stop reads `partial` or `interrupted`.
- `option-chains.db` sits beside `daemon.db` as a separate file, so the panel
  never enlarges, backs up with or slows an upgrade of the authority store.
  Every table is append-only by trigger. Retention is unlimited.
- Reads (`chains.recorded`, `chains.recorded_rows`, the CLI's `--json` and
  `--csv`) never create the store. There is no MCP tool: the panel is research
  data for the owner, not a model input.

## Guardrails

The recorder shares the daemon's one gateway connection with the live display,
protection and order entry, and is built to lose to them.

- At most 4 option lines at once, each held at most 3 s. No line is opened
  while 20 or fewer of the pool's 100 lines are free.
- Requests ride the background pacing lane; orders and heartbeats never queue
  behind them.
- A pacing signal pauses the run 5 s, doubling to 80 s; five in a row stop it.
  A lost connection stops it. No contract is requested twice.
- Work is ordered by distance from the money, so far strikes go unrecorded
  first.
- Each contract uses a short streaming line: IBKR refuses the open-interest
  tick on snapshot requests (error 321).

## Open

- The Mini-SPX index option is not recorded: the gateway layer routes that
  symbol as a stock. Classifying it as an index in `pkg/ibkr` would change
  quotes elsewhere and needs its own decision.
- Proof pending, first live sessions: SPX AM monthlies resolving under the
  bulk resolution, model ticks and open interest arriving within 3 s, run
  duration and line use beside the live display, and pacing of a full
  12-underlying run.
