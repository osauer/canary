# Build capacity on a live Desk host

What the Make gates do when disk space runs low, and what to do when they
warn. State: in force since 2026-10-07 09:58 CEST.

- Make build, check and test entrypoints inspect the repository, Go build
  cache and temporary filesystems first (`scripts/check-build-space.sh`).
  Below 8 GiB available they trim the Go build cache themselves and proceed.
  They never refuse for space (owner instruction 2026-10-07 09:49 CEST).
- Direct `go` commands skip this preflight.
- The trim deletes cache entries least recently used first (older than 24, 12,
  6, then 2 hours) and stops above 8 GiB. Entries used in the last two hours
  stay, so a build in another worktree loses nothing it needs. Only Go's own
  cache entries are touched; the module cache stays.
- Every Make recipe exports `GOFLAGS=-trimpath`, so worktrees at different
  paths share cache entries. Without it thirteen worktrees grew the cache to
  104 GB in a day.
- Keep 15 to 20 GiB available before parallel full gates, and do not run
  duplicate full gates in several worktrees.
- An unreadable filesystem or a cache path that is not absolute still stops
  the gate: that is a fault, not a shortage.

When trimming cannot reach the floor, the gate proceeds with a warning naming
the filesystem. A build that then fills the volume can make the daemon's state
writes fail. Find what else fills the volume with `df -h` and `du`, free it
deliberately, and rerun the gate. Leave Desk, Canary, TWS, audit files, policy
and account state alone. A trim message is not a report of corrupt state.
