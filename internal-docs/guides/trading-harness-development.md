# Trading harness development

How a risk rule goes from an owner decision to an enforced control. Read
before adding or changing a risk definition, gate or post-trade report. State:
in force; last revised 2026-10-08.

Keep four things apart in every design: policy (the owner's approved
definition, limits and exceptions), measurement (typed evidence with its
freshness), enforcement (advisory, shadow, pre-trade gate or post-trade
exception) and reporting. A model may propose and challenge policy. Only the
owner approves it. Code implements a versioned decision and never creates one.

## Sequence

1. Define the policy decision with the
   [risk-policy contract](../../.agents/docs/risk-policy-contract.md). Mark
   every undecided choice `unapproved`.
2. Map evidence and authority with the
   [trading contract](../../.agents/docs/daemon-cli-trading-contract.md).
   Nil, stale, partial, delayed and unreconciled stay distinct from zero,
   current, complete, live and final.
3. Implement pure semantics first: evaluation and thresholds in
   `internal/risk`, shared types in `internal/rpc`, observed state and runtime
   policy in the daemon. Adapters render the typed result and invent no
   second verdict.
4. Run in shadow or advisory mode first. Show what the rule would have warned
   or blocked, and journal the policy fingerprint and evidence quality.
5. Promote to a pre-trade gate only with an owner-approved policy version,
   explicit fail-open or fail-closed behaviour for each unavailable input,
   tested reduction exemptions, and an exception path with owner, reason and
   expiry.
6. Reconcile post-trade truth. The local order journal records intent and
   lifecycle; it is not a broker statement. Unmatched and provisional states
   stay visible until resolved.

## Rules

- A broker write needs a message in the current turn that names the
  transaction and asks for submission. Analysis, monitoring, policy work,
  previews and protection goals carry no submit authority.
- Live investigation is read-only: read the
  [Rulebook design](../design/trading-rulebook.md), use the `canary-harness`
  skill, and return "insufficient data" before guessing.
- A finished change reports the policy authority used and any decision still
  unapproved, the tests for pass, breach, unknown, stale and reduction cases,
  a redacted live artifact with its fingerprint, and the next owner decision.
- Stock additions follow the
  [position-add contract](../design/position-add.md). Its optional policy
  table has no assigned percentages; never fill an owner decision with an
  implementation default. MCP exposes planning only.
