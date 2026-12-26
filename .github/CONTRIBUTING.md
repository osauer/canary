# Contributing

Canary is a private project maintained by one person. Issues, bug reports and
pull requests are welcome; responses are best-effort.

## Before you write code

- Open an issue first for anything beyond a change to documentation, help text
  or error wording. The project has firm positions on risk semantics, and a
  change that looks like an improvement can cut against a deliberate decision.
- The issue tracker is the maintainer's own log of defects and planned work.
  Nothing on it is reserved, and items are often fixed soon after they are
  filed. Say on the issue that you are working on it before you start; a pull
  request that arrives after the fix is on main may be closed as superseded.
- `canary feedback` composes a redacted diagnostic report and prints the link
  that opens the bug report form prefilled with it. It files nothing.
- Security problems go through [SECURITY.md](../SECURITY.md), never a public
  issue.

## Never include account data

Wire captures, daemon logs, `--json` output and screenshots carry account IDs,
balances, positions and order references. Redact ids, balances, positions,
order references, hostnames and home paths before you paste anything into an
issue, a pull request or a test fixture. See
[SECURITY.md](../SECURITY.md#diagnostic-data-sensitivity). Assume every file you
attach is permanent.

## The Contributor License Agreement

Nothing is reviewed before you sign [CLA.md](CLA.md). A bot comments on your
first pull request with instructions; you reply once, and later pull requests
are recognised automatically.

**Read section 2 before you sign.** The project is MIT and stays MIT, but the
CLA grants the right to sublicense, so your contribution may end up in a paid
closed-source product built around this code. That is why the agreement
exists. If you are not comfortable with it, say so on the issue; some changes
can be described instead of contributed.

A signature is recorded on the `cla-signatures` branch as your GitHub username
and numeric user ID, the pull request number, the signing comment identifier
and text, and a timestamp. No email address, real name or IP address is
collected.

## Checks

```bash
make check                                       # the binding gate, before every commit
make test                                        # adds integration, stored-state and browser legs
IBKR_TEST_PORT=4002 make test-integration-live   # live Gateway evidence
make help                                        # every target
```

`make check` fails on any formatter, `go fix -diff` or modernize output, and on
standard-library vulnerabilities, so an outdated Go toolchain fails the build.
`make test-integration-live` fails when the Gateway is absent or cannot
complete its handshake; it never turns missing live evidence into a green
skip. [AGENTS.md](../AGENTS.md) names the contracts to read before changing
behaviour and the rules for dependencies, releases and Markdown-only edits.
They bind every contributor, human or agent.

## What the project will not accept

- **Weakened trading guardrails.** Freeze, limits, the MCP boundary (no tool sends, changes or cancels an order),
  the gated write path and the rulebook's never-a-false-pass rule are policy.
  A change there needs a discussion about the policy first.
- **Default risk numbers in code.** The risk policy has no embedded defaults.
  A missing capital decision stays `unapproved`, and a missing
  `[order_limits]` key refuses every order preview.
- **Stale data presented as fresh.** Sensors degrade to `unknown` and fail
  closed. A change that makes a degraded reading look clean is rejected.
- **Windows support.** The daemon uses `setsid`, `flock` and AF_UNIX sockets.
  WSL works; native Windows is out of scope.

## Pull requests

- One concern per pull request, with the tests that prove it, rebased onto a
  linear commit history without local scratch-branch merge commits or duplicate
  cherry-picks.
- Match the surrounding code.
- A commit subject (`<= 72` characters) names the concrete area (`daemon`,
  `daemon/<part>`, `rpc`, `risk`, `cli`, `mcp`, `app`, `ibkr`, `twssim`,
  `futu`, `tools/<name>`, `docs`, `release`, `changelog`), then states what is
  now true using the concrete subpackage, command or type affected — never
  oblique prose that hides what changed in `git log --oneline` (good:
  `daemon/setuprecord: isolate evaluation coverage store locks`; avoid:
  `daemon: what the setup evaluations leave behind is one part`). The body,
  wrapped at 72, gives the symptom, the cause, and what changed and what did
  not.
- A user-visible change needs a `CHANGELOG.md` entry under `## Unreleased` and
  the right Keep a Changelog heading, written in plain operator language
  without internal Go struct, lock or `internal/...` package names. An internal
  refactor does not get a changelog entry.
- Say what you verified and what you could not run. "No gateway available,
  integration skipped" is a useful sentence.
- Agent-written issues and pull requests are welcome when a person stands
  behind them. That person signs the CLA and is the author of record, and
  questions on the pull request are addressed to them. An agent quotes the
  last line of `make check` in the description, with the commit it ran on.
