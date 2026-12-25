# The shape of the daemon

`internal/daemon` is the one package that holds the broker connection, the
runtime state and the order path. These rules keep everything else out of it,
so that a part can be read, changed and tested without the rest.
`make daemon-shape-check` measures them in both builds (`tools/daemonshape`).
What the code still owes stands in
`internal/daemon/testdata/shape-debt.txt`, and that list only shrinks.

The root is `internal/daemon` itself. A part is a package below it.

| Rule | In the list |
|---|---|
| **One job per package.** A part says its job in its package comment and stands in the [architecture page](../../docs/docs/internals/architecture.md)'s table. | `doc` |
| **Dependencies point one way.** A part never imports the root. It imports another part, or a broker client, only where the list's `[edge]` section says so. That section is the design and changes by hand. | `edge` |
| **A part exports only what someone uses.** A function, constant or variable no other package names, tests included, is not exported, and an exported signature names no hidden type. | `surface` |
| **The root connects things.** Code that needs nothing of the running daemon lives in a part. A file of the root may keep up to 150 lines of small helpers beside their caller. | `misplaced` |
| **Shared state has one owner.** What a type with a lock guards is touched by its methods, its constructors and its own file. Everyone else calls a method. | not checked: a reviewer asks |
| **No package variable changes** after it is declared. | `global` |
| **Locks are taken in one order.** Which lock is taken while another is held stands in the list. A new pair is read before it is accepted, and a circle always fails. | `lock` |
| **Background work has an owner** that can stop it and that waits for it at shutdown. Start it with the owner's `sync.WaitGroup.Go`, never with a bare `go` statement. | `goroutine` |
| **Only the root sends orders.** A part calls no method that places, cancels, stages or previews one. | `write` |
| **No pass-through code.** A move leaves no alias, constant or function behind that only repeats what a part exports. | `forward` |

A move is a commit of its own, its tests move with it and keep their
assertions, and a defect found on the way is fixed in a separate commit. A move
on the order path also passes `make test-sim`.

Two totals keep the count honest: the lines in the root that need nothing of
`Server`, in files of any size, and the functions that hold or take `Server`.
Neither may grow.

A breach that is right as it is moves to the list's `[accepted]` section with
its reason: a validator beside the broker write it guards, a test seam, a path
set once at start, a bounded fan-out its own function waits for. The check is a first reader, not a judge. A rule may fail a build
only when at least four of five of its findings are right, judged by readers
who do not know what it says; a rule that misses that bar is taken out and
left to review, as the one about shared state was. An empty list is worth nothing if the code got worse on the way. So do not add a `Server`
parameter, split a file or hide a lock to satisfy the check.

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
declaration by declaration, names apart (`go -C tools run ./movecheck`). A change of ownership (who holds a
lock, who runs a loop) is a commit of its own and needs more:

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
4. Fix what names files by path: `scripts/regression-spine/`,
   `scripts/test-sim-scope.sh`, `scripts/deadcode-allow.txt`,
   `internal/daemon/testdata/direct-ibkr-reads.txt`, the architecture page.
5. Add the part's imports to `[edge]`, then shrink the list:
   `go -C tools run ./daemonshape -write`.
