# Alerts and notifications

Updated: 2026-12-06 09:53 CET

After this page you know what can alert you, how to choose what reaches your phone, and what silence does and does not mean.

Canary decides whether a condition exists and how serious it is: `observe`, `watch`, `act` or `urgent`. Alerts come from portfolio stress, the market regime, the rulebook, the risk policy, protection, order integrity, reconciliation, governance and data health. Canary checks them in the background, so an alert can open with no window open anywhere.

## Where alerts appear

Current alerts are listed under **Alerts** in [the paired app](app.md). An alert that has recovered leaves the list. The CLI has no alerts command; `canary brief` and `canary rules` carry the same facts as rows.

## Choose what reaches the phone

Set the level under Settings → Notifications → **Phone alerts**. It applies to every paired device. Each browser or installed app must also allow notifications itself (Enable).

| Setting | New alerts that notify |
| --- | --- |
| Off | None. The Alerts list still works. |
| Action required | `act` and `urgent` |
| Watch + action | `watch`, `act` and `urgent` |

- `observe` never notifies, in any setting.
- The setting is applied when an alert first opens. Raising it later does not send alerts that were already open.
- Conditions already active when Canary first sees an account are listed but not sent, so a new setup does not page you with a backlog.
- A notification shows fixed text with no account, position, symbol or order data. Tapping it opens Monitor or Alerts and marks nothing as read.

## What silence means

No alert means all clear only when every source is current. When a source is missing or stale, the state is unknown, not clear.

A sent notification means the push service accepted it, nothing more. It does not prove that the phone displayed it or that you read it. Prove delivery on the phone itself: [Prove the phone receives pushes](app.md#prove-the-phone-receives-pushes). Failed sends are retried three times, after 1, 5 and 15 minutes, and a delivery problem shows as a banner at the top of the Alerts view.

## What an alert cannot do

An alert never authorises an order. Nothing in the alert path can place, modify or cancel an order, change a freeze or a limit, or approve a risk policy. Turning notifications off changes no order, freeze, limit or guard.
