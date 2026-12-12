# Canary Scheduled Risk Brief — MCP Workflow

Updated: 2026-12-12

## Claude MCP Config

```json
{
  "mcpServers": {
    "canary-monitor": {
      "command": "/ABSOLUTE/PATH/TO/canary",
      "args": ["mcp", "--profile", "monitor"]
    }
  }
}
```

## Scheduled Prompt

Call the read-only `canary_brief` tool exactly once. Do not call
`canary_status` unless the brief reports a degraded or unavailable row that
needs a connectivity diagnosis. Do not call an order, execution, preview,
modification, cancellation, exercise, or submission surface.

Return a compact report:

```text
Canary brief · <as_of> · <ready.session.market> <ready.session.state>

Regime      <ready.regime.stage> · <ready.regime.verdict>
Stress      <ready.stress.action> · <ready.stress.severity>
Review      <review.status> · <review.detail>
Ready       <ready.status> · <ready.detail>

Needs attention
- <each entry of attention_order, in that order, with the row's detail>

Not ok
- <row>: <status> · <detail>
```

The brief has two sections: `review` covers what happened since the last
regular close, `ready` covers today. Each section, and each named entry
inside it (a row, such as `ready.regime`), carries a `status` (`ok`,
`attention`, `degraded` or `unavailable`) and a `detail` sentence; quote both
as they are.

`attention_order` is a list of row names in Canary's own severity order.
List it as given and do not re-sort it; when it is empty, write "Nothing
needs attention". Under "Not ok", list every row whose status is `degraded`
or `unavailable`, whatever `attention_order` holds, because an empty
attention list does not mean the inputs are clean.

Do not report a degraded or unavailable row, a closed-market result or a
missing entitlement as a clean result. If the brief cannot be read, return
the same shape with `Regime = inputs unavailable`, call `canary_status` once
and report what it says; do not rebuild the brief from other tools.
