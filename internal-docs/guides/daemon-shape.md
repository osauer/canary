# The shape of the daemon and repository checks

`internal/daemon` is the one package that holds the broker connection, the
runtime state and the order path. These rules keep everything else out of it,
so that a part can be read, changed and tested without the rest.

Two fast deterministic tools enforce the rules in `make check-fast` and `make check`:

- **`tools/canaryvet`** runs inside `go vet -vettool` (`make vet-check`), so Go
  caches per-package results in `GOCACHE` and re-checks only edited packages in
  under a second across the entire repository.
- **`tools/daemonshape`** (`make daemon-shape-check`) measures the whole-daemon
  graph across both builds in parallel. What the code still owes stands in
  `internal/daemon/testdata/shape-debt.txt`, and that list only shrinks.

The root is `internal/daemon` itself. A part is a package below it.

## Daemon shape rules (`tools/daemonshape`)

| Rule | In the list |
|---|---|
| **One job per package.** A part says its job in its package comment and stands in the [architecture page](../../docs/internals/architecture.md)'s table. | `doc` |
| **Dependencies point one way.** A part never imports the root, even from its tests, and the parts import one another without a circle. A new import of a sibling part needs no permission. | not listed: a breach always fails |
| **The broker boundary is named.** A part imports a broker client (`pkg/ibkr`, `pkg/futu` or a package below them), and a package outside the daemon imports a part, only where [`broker-boundary.txt`](../../internal/daemon/testdata/broker-boundary.txt) says so. That file changes by hand only: a new line gives a package a way to the broker, or a way past the RPC contract. | `broker-boundary.txt` |
| **A part exports only what someone uses.** A function, constant, variable or type that no other package names—tests and transitive exported signatures included—is not exported, and an exported signature names no hidden type. | `surface` |
| **The root connects things.** Code that needs nothing of the running daemon lives in a part. A file of the root may keep up to 150 lines of small helpers beside their caller. A file that names what an order's preview, send or staging is asked with or answers (`rpc.OrderPreviewParams`, `rpc.OrderPlaceResult` and the order types they are made of) is an order's file and is not measured: its checks stay beside the send. Whether it holds something else as well is for review. | `misplaced` |
| **Parts take a clock, never the wall clock.** Direct `time.Now`, `time.Since` and `time.Until` reads are forbidden in clean parts (`canaryvet`) and ratcheted down by file in `[clock]`. | `clock` + `canaryvet` (`wallclock`) |
| **Locks are taken in one order.** No lock is taken while another is held if anywhere the two are taken the other way round, directly or through further locks. A new pair of locks needs no permission; [what the rule cannot see](#what-the-lock-rule-cannot-see) is left to the race run and to review. | not listed: a circle always fails |
| **Background work has an owner** that can stop it and that waits for it at shutdown. Start it with the owner's `sync.WaitGroup.Go`, not with a bare `go` statement. | not a failure: printed for a reader, and what was read stands under `goroutine` in `[accepted]` |
| **Only the root sends orders.** A part calls no method that places, cancels, stages or previews one. | `write` |
| **A stored document is written by `Store.SaveStateDocument`,** or by `Store.SaveStateDocuments` when several must land in one commit. Whether a save reaches the disk is declared once for each stored kind in `internal/daemon/corestore/save_rules.go`, never decided by the caller. The owner of a kind names its Go type with `corestore.StoredAs`, and a test fails for a time in that type which the rule names neither as a time of reading nor as one that counts. The raw calls (`CompareAndSwapStateDocument` and its variants, `AppendEventsAtStateRevision`, `SaveChartCache`, `SaveSetupCoverage`) write every time; `canaryvet` refuses them in a file that is not listed, anywhere in the repository, and `[save]` counts those that are left. | `save` + `canaryvet` (`archlayer`) |
| **No pass-through code.** A move leaves no alias, constant or function behind that only repeats what a part exports. | `forward` |

## Repository-wide anti-entropy rules (`tools/canaryvet`)

`make vet-check` runs the shared passes of `github.com/osauer/vetrules` bound to
Canary's module and debt lists, plus Canary's typed RPC dispatch check, over
every tracked package in both the default and `-tags trading` builds:

| Pass | Enforces |
|---|---|
| `archlayer` (`vetrules.Layers`) | The ownership table in [architecture.md](../../docs/internals/architecture.md): every `internal/...` package must belong to a declared layer (failing closed on unclassified packages); pure cores (`internal/risk`, `internal/rpc`, `internal/regime`, `internal/stress`, `internal/mandate`, `internal/core`, …) import no OS, network, database, broker or daemon package; input packages never decide policy; adapters (`internal/cli`, `internal/mcp`, `internal/app`, `pkg/canary`, …) never evaluate verdicts locally or open SQL databases; `internal/broker` and `pkg/futu` stay read-only. |
| `typedrpc` | Adapters and external callers dispatch RPCs through `rpc.Call` with typed `api.<Method>` declarations instead of raw method strings or `rpc.Method*` constants. |
| `checklocks` (`vetrules.CheckLocks`) | Control-flow-graph mutex and `RWMutex` ownership: sibling fields inside an embedded-mutex inner struct (`mu struct { sync.Mutex; ... }`) require holding that lock everywhere; in daemon parts, single-mutex structs infer guarded fields from their post-construction write set and infer caller lock preconditions across `*Locked` and unexported helpers without comments; multi-mutex structs infer unambiguous single-lock write sets and fail closed requiring `// +checklocks:<mu>` (or `// +checklocks:ignore`) when ambiguous. |
| `wallclock` (`vetrules.NoAmbientClock`) | Pure cores and clean daemon parts never read `time.Now`, `time.Since` or `time.Until` directly; pass an observed timestamp or an injected `func() time.Time`. |
| `junkdrawer` (`vetrules.NoJunkDrawer`) | No catch-all packages or filenames (`util`, `utils`, `helper`, `helpers`, `common`, `misc`, including platform-suffixed files). |
| `contexttodo` (`vetrules.NoContextTODO`) | Production code never uses `context.TODO`. |

Transactions that nothing rolls back can be listed for a reader. The list is
not part of a gate, because too few real cases exist to say how often it is
right: `go -C tools build -o /tmp/canaryvet ./canaryvet`, then
`go vet -vettool=/tmp/canaryvet -domainsafety.transactions ./...`. Whether a
fresh `context.Background()` is meant and whether two computed floats may be
compared are left to review.

A move is a commit of its own, its tests move with it and keep their
assertions, and a defect found on the way is fixed in a separate commit. A move
on the order path also passes `make test-sim`.

Background work without an owner is printed for a reader and never fails the
check. That nothing is seen to wait for the work is nearly always true, but
only about three in ten such cases are faults: the rest ends with its context,
its connection or a deadline of its own. Read a new one before it lands, and
add it to `[accepted]` with what you found, a defect included.

Whether a package variable may change after it is declared, and how many
sibling parts a part may import, are left to review: no rule told the faults
from the sound cases.

Two totals show the direction: the lines in the root that need nothing of
`Server`, in files of any size, and the functions that hold or take `Server`
(including types that carry `Server` transitively inside nested structs,
containers or callbacks). The check prints them and says when one grew; it does
not fail on them.

A breach that is right as it is moves to the list's `[accepted]` section with
its reason, such as a validator beside the broker write it guards. The check is
a first reader, not a judge. A rule may fail a build only when more than nine
of ten of its findings are right, judged by readers who do not know what it
says; a rule that misses that bar is narrowed, only reports to a reader, or is
taken out and left to review. A list that only ever grows is not a check: when
every finding is answered by adding a line, the exact rule underneath it takes
the list's place. An empty list is worth nothing if the code got worse on the
way. So do not add a `Server` parameter, split a file or hide a lock to satisfy
the check.

A new file that must land an event or observation together with its document is
such a case for `[save]`: list it in `[accepted]` with that reason, and in
`legacyRawSaveFiles` in `tools/canaryvet/main.go`.

## What the lock rule cannot see

The tool walks each function's control-flow graph, follows direct calls inside
`internal/daemon` and its parts, and names a lock by the type and field that
hold it. `go -C tools run ./daemonshape -locks` prints each pair it found with
its place. A circle passes unseen when it runs through one of these:

- two instances of one type, or one lock taken twice: a pair of a lock with
  itself is left out;
- a call through an interface or a function value, and any call that leaves the
  daemon's packages, with the callbacks that come back from it;
- a closure: its body is read on its own, as if nothing were held, and what it
  takes is not counted for the function that runs it;
- anything in a `defer` statement but the release of a lock, such as a deferred
  function that takes one;
- a function that returns with a lock held: its caller is read as not holding
  it;
- `TryLock`, a lock reached through a parameter or a local variable, and one in
  an unnamed struct inside a struct;
- waiting for something that is no lock: a channel, a `WaitGroup`, a
  `sync.Once`, a file lock or a database transaction.

It errs the other way too: it holds a lock on every path that may hold it, and
one that a called function releases counts as held. A circle it reports may
therefore be impossible; untangle it all the same.

## What stays in the root

- The connection to the broker, its reconnect and the daemon's start and stop.
- Every step that sends, changes, cancels, stages or previews an order: the
  preview and submit path, the executors, the grants and the signature, and
  the checks that run beside the write.
- The request handlers, and the code that hands each part what it needs.

The order side gives up its vocabulary and its arithmetic: what was ordered and
what became of it, how a proposal is sized, what cash a sweep may use. It keeps
its authority.

## What a change must prove

A move of code changes no behaviour, and the two trees compare equal
declaration by declaration, names apart (`go -C tools run ./movecheck`). A
change of ownership (who holds a lock, who runs a loop) is a commit of its own
and needs more:

- the race detector over the touched package and the root tests that use it, in
  both builds;
- the same locks taken in the same order, with the read, the check and the
  write still under one lock;
- on the order path, `scripts/test-sim-orders.sh`: the simulator scenarios
  send the same orders and cancels before and after;
- for background work, a test that shutdown completes while the work is
  blocked, and that nothing starts after it.

The rules set no size for a package or a function. A long function on the
order path is rewritten when it is hard to follow, not to meet a number.

## Moving code into a part

1. Give the part one job you can say in one sentence. If the sentence needs an
   "and", it is two parts.
2. Pass in what it needs: values, a clock, a small interface declared in the
   part. Never pass `Server`, and pass a store or a connector only when reading
   it is the part's job.
3. Move the declarations with their tests. Export only what a caller uses.
4. Fix what names files by path: `scripts/deadcode-allow.txt`,
   `internal/daemon/testdata/direct-ibkr-reads.txt`, the architecture page.
   `scripts/regression-spine/` needs no hand: its check follows moved code, and
   `make regression-spine-rebase` writes the new places down.
5. If the part imports a broker client, name it in
   `internal/daemon/testdata/broker-boundary.txt`. Then shrink the list:
   `go -C tools run ./daemonshape -write`. `-edges` prints who imports whom.
