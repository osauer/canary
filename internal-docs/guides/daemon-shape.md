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
| **The root connects things.** Code that needs nothing of the running daemon lives in a part. A file of the root may keep up to 150 lines of small helpers beside their caller. | `misplaced` |
| **Shared state has one owner.** What a type with a lock guards is touched by its methods, its constructors and its own file. Everyone else calls a method. | `state` |
| **No package variable changes** after it is declared. | `global` |
| **Background work has an owner** that can stop it and that waits for it at shutdown. Start it with the owner's `sync.WaitGroup.Go`, never with a bare `go` statement. | `goroutine` |
| **Only the root sends orders.** A part calls no method that places, cancels, stages or previews one. | `write` |
| **No pass-through code.** A move leaves no alias, constant or function behind that only repeats what a part exports. | `forward` |

A move changes no behaviour. It is a commit of its own, its tests move with it
and keep their assertions, and a defect found on the way is fixed in a separate
commit. A move on the order path also passes `make test-sim`.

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
