// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
)

// queueArmInputMaxBytes bounds the arm object read from standard input.
const queueArmInputMaxBytes = 16 << 10

// runProposalsQueue carries one owner-signed reduction to the next regular
// session. prepare and arm are private backend handoffs like prepare and
// prepared-status: prepare prints its private reference only as JSON, and
// arm reads everything it needs, the reference included, as one JSON object
// on standard input. cancel, list and status never touch a reference.
func runProposalsQueue(ctx context.Context, env *Env, args []string) int {
	if len(args) == 1 && helpArg(args[0]) {
		return printCommandUsage(env, "proposals queue")
	}
	verbIdx := -1
	for i, arg := range args {
		switch arg {
		case "prepare", "arm", "cancel", "list", "status":
			verbIdx = i
		}
		if verbIdx >= 0 {
			break
		}
	}
	if verbIdx < 0 {
		return fail(env, "proposals queue: usage is `canary proposals queue prepare|arm|cancel|list|status`")
	}
	verb := args[verbIdx]
	rest := append(append([]string{}, args[:verbIdx]...), args[verbIdx+1:]...)
	switch verb {
	case "prepare":
		return runProposalsQueuePrepare(ctx, env, rest)
	case "arm":
		return runProposalsQueueArm(ctx, env, rest)
	case "cancel":
		return runProposalsQueueCancel(ctx, env, rest)
	case "list":
		return runProposalsQueueList(ctx, env, rest)
	default:
		return runProposalsQueueStatus(ctx, env, rest)
	}
}

func runProposalsQueuePrepare(ctx context.Context, env *Env, args []string) int {
	fs := flagSet(env, "proposals queue prepare")
	jsonOut := fs.Bool("json", false, "emit private backend handoff JSON")
	qty := fs.Int("quantity", 0, "lower the signed maximum below the proposal quantity")
	fromStdin := fs.Bool("stdin", false, "read exact owner-order terms from standard input")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	if !*jsonOut || !*fromStdin && fs.NArg() != 2 || *fromStdin && (fs.NArg() != 0 || *qty != 0) {
		return fail(env, "proposals queue prepare requires KEY REVISION --json or --stdin --json; retain its private reference only in the backend")
	}
	var res rpc.TradeProposalQueuePrepareResult
	p := rpc.TradeProposalQueuePrepareParams{Key: fs.Arg(0), Revision: fs.Arg(1), Quantity: *qty}
	if *fromStdin {
		if env.Stdin == nil {
			return fail(env, "queue prepare requires standard input")
		}
		raw, err := io.ReadAll(io.LimitReader(env.Stdin, queueArmInputMaxBytes+1))
		if err != nil || len(raw) > queueArmInputMaxBytes {
			return fail(env, "cannot read bounded owner-order terms")
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&p); err != nil {
			return fail(env, "invalid owner-order terms: %v", err)
		}
		var extra any
		if dec.Decode(&extra) != io.EOF || !p.OwnerOrder {
			return fail(env, "queue prepare requires one owner-order object (an exact order, a proposal, or an exit_plan)")
		}
	}
	if err := rpc.Call(ctx, env.Conn, api.TradeProposalsQueuePrepare, p, &res); err != nil {
		return fail(env, "proposals queue prepare: %v", err)
	}
	return printJSON(env, res)
}

// queueArmInput is the one JSON object `proposals queue arm --stdin` reads;
// none of it travels in argv.
type queueArmInput struct {
	QueuedRef   string `json:"queued_ref,omitempty"`
	TermsDigest string `json:"terms_digest,omitempty"`
	// QueuedRefs and PlanDigest arm an exit plan: every record at once.
	QueuedRefs   []string `json:"queued_refs,omitempty"`
	PlanDigest   string   `json:"plan_digest,omitempty"`
	DeskActionID string   `json:"desk_action_id,omitempty"`
	Credential   string   `json:"credential,omitempty"`
	Envelope     string   `json:"envelope,omitempty"`
}

func readQueueArmInput(env *Env) (queueArmInput, error) {
	var in queueArmInput
	if env.Stdin == nil {
		return in, fmt.Errorf("queue arm requires standard input")
	}
	raw, err := io.ReadAll(io.LimitReader(env.Stdin, queueArmInputMaxBytes+1))
	if err != nil || len(raw) > queueArmInputMaxBytes {
		return in, fmt.Errorf("cannot read a bounded queue arm object")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return in, fmt.Errorf("queue arm reads one JSON object {queued_ref, terms_digest, desk_action_id, credential, envelope}, or {queued_refs, plan_digest, ...} for an exit plan")
	}
	single := strings.TrimSpace(in.QueuedRef) != "" || strings.TrimSpace(in.TermsDigest) != ""
	plan := len(in.QueuedRefs) > 0 || strings.TrimSpace(in.PlanDigest) != ""
	switch {
	case single && plan:
		return in, fmt.Errorf("queue arm takes queued_ref and terms_digest, or queued_refs and plan_digest, not both")
	case plan && (len(in.QueuedRefs) == 0 || strings.TrimSpace(in.PlanDigest) == ""):
		return in, fmt.Errorf("an exit plan arm requires queued_refs and plan_digest")
	case !plan && (strings.TrimSpace(in.QueuedRef) == "" || strings.TrimSpace(in.TermsDigest) == ""):
		return in, fmt.Errorf("queue arm requires queued_ref and terms_digest")
	}
	return in, nil
}

func runProposalsQueueArm(ctx context.Context, env *Env, args []string) int {
	fs := flagSet(env, "proposals queue arm")
	jsonOut := fs.Bool("json", false, "emit the arm result as JSON")
	fromStdin := fs.Bool("stdin", false, "read the arm object from standard input")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 0 || !*fromStdin {
		return fail(env, "proposals queue arm requires --stdin; the queued reference never travels in argv")
	}
	in, err := readQueueArmInput(env)
	if err != nil {
		return fail(env, "%v", err)
	}
	var res rpc.TradeProposalQueueResult
	p := rpc.TradeProposalQueueArmParams{QueuedRef: in.QueuedRef, TermsDigest: in.TermsDigest, QueuedRefs: in.QueuedRefs, PlanDigest: in.PlanDigest, DeskActionID: in.DeskActionID,
		Credential: in.Credential, Envelope: in.Envelope, Origin: env.Origin}
	if err := rpc.Call(ctx, env.Conn, api.TradeProposalsQueueArm, p, &res); err != nil {
		return fail(env, "proposals queue arm: %v", err)
	}
	if *jsonOut {
		return printJSON(env, res)
	}
	return renderQueueResult(env, "arm", &res)
}

func runProposalsQueueCancel(ctx context.Context, env *Env, args []string) int {
	fs := flagSet(env, "proposals queue cancel")
	jsonOut := fs.Bool("json", false, "emit the cancel result as JSON")
	all := fs.Bool("all", false, "cancel every queued authorisation not yet sent")
	reason := fs.String("reason", "", "cancel reason")
	preparedOnly := fs.Bool("prepared-only", false, "cancel only while the record is still prepared (an unconfirmed review)")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	if *all == (fs.NArg() == 1) || fs.NArg() > 1 {
		return fail(env, "proposals queue cancel: usage is `canary proposals queue cancel QUEUE_ID` or `canary proposals queue cancel --all`")
	}
	var res rpc.TradeProposalQueueResult
	p := rpc.TradeProposalQueueCancelParams{QueueID: fs.Arg(0), All: *all, Reason: strings.TrimSpace(*reason), Origin: env.Origin, PreparedOnly: *preparedOnly}
	if err := rpc.Call(ctx, env.Conn, api.TradeProposalsQueueCancel, p, &res); err != nil {
		return fail(env, "proposals queue cancel: %v", err)
	}
	if *jsonOut {
		return printJSON(env, res)
	}
	return renderQueueResult(env, "cancel", &res)
}

func runProposalsQueueList(ctx context.Context, env *Env, args []string) int {
	fs := flagSet(env, "proposals queue list")
	jsonOut := fs.Bool("json", false, "emit machine-readable JSON")
	live := fs.Bool("live", false, "list only records that are not final")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 0 {
		return fail(env, "proposals queue list: usage is `canary proposals queue list [--live]`")
	}
	var res rpc.TradeProposalQueueListResult
	if err := rpc.Call(ctx, env.Conn, api.TradeProposalsQueueList, rpc.TradeProposalQueueListParams{LiveOnly: *live}, &res); err != nil {
		return fail(env, "proposals queue list: %v", err)
	}
	if *jsonOut {
		return printJSON(env, res)
	}
	if len(res.Queues) == 0 {
		fmt.Fprintln(env.Stdout, "No queued authorisations.")
		return 0
	}
	for _, q := range res.Queues {
		renderQueuedAuth(env.Stdout, q)
	}
	return 0
}

func runProposalsQueueStatus(ctx context.Context, env *Env, args []string) int {
	fs := flagSet(env, "proposals queue status")
	jsonOut := fs.Bool("json", false, "emit machine-readable JSON")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 1 {
		return fail(env, "proposals queue status: usage is `canary proposals queue status QUEUE_ID`")
	}
	var res rpc.TradeProposalQueueResult
	if err := rpc.Call(ctx, env.Conn, api.TradeProposalsQueueStatus, rpc.TradeProposalQueueStatusParams{QueueID: fs.Arg(0)}, &res); err != nil {
		return fail(env, "proposals queue status: %v", err)
	}
	if *jsonOut {
		return printJSON(env, res)
	}
	return renderQueueResult(env, "status", &res)
}

// renderQueueResult prints an arm, cancel or status result; a refusal exits
// non-zero with its first blocker.
func renderQueueResult(env *Env, verb string, res *rpc.TradeProposalQueueResult) int {
	if !res.Accepted {
		if len(res.Blockers) > 0 {
			return fail(env, "proposals queue %s: %s", verb, nonEmpty(res.Blockers[0].Message, res.Blockers[0].Code))
		}
		return fail(env, "proposals queue %s: %s", verb, nonEmpty(res.Message, "not accepted"))
	}
	if res.Message != "" {
		fmt.Fprintln(env.Stdout, res.Message)
	}
	if res.Queue != nil {
		renderQueuedAuth(env.Stdout, *res.Queue)
	}
	for _, q := range res.Queues {
		renderQueuedAuth(env.Stdout, q)
	}
	return 0
}

// renderQueuedAuth prints one record: what it may send, when, and where it
// stands, in local time.
func renderQueuedAuth(out io.Writer, q rpc.QueuedAuth) {
	t := q.Terms
	bound := "not below " + formatQueuedPrice(t.WorstPrice, t.Currency)
	if strings.EqualFold(t.Action, rpc.OrderActionBuy) {
		bound = "not above " + formatQueuedPrice(t.WorstPrice, t.Currency)
	}
	var st *rpc.QueuedStockTrail
	if t.OwnerOrder != nil {
		st = t.OwnerOrder.StockTrail
	}
	if t.WorstPrice == 0 && t.OwnerOrder != nil && t.OwnerOrder.Plan != nil {
		bound = "no minimum price"
	}
	if st != nil {
		// An exit plan's trail: what is held, no minimum, once the stock is
		// at or below its line.
		bound = fmt.Sprintf("no minimum, once %s is at or below its line (from %s, trailing %g%%)", st.Underlying.Symbol, formatQueuedPrice(st.InitialStopPrice, st.Underlying.Currency), st.TrailPercent)
		if cut := st.Cut; cut != nil {
			bound = fmt.Sprintf("no minimum, once %s has closed %d %d-minute periods in a row under %s, or at once at or below %s", st.Underlying.Symbol, cut.Closes, cut.PeriodMinutes,
				formatQueuedPrice(cut.Level, st.Underlying.Currency), formatQueuedPrice(st.InitialStopPrice, st.Underlying.Currency))
		}
	}
	end := t.NotAfter.Local().Format("15:04 MST")
	if from, to := t.NotBefore.Local(), t.NotAfter.Local(); from.YearDay() != to.YearDay() || from.Year() != to.Year() {
		end = to.Format("Mon 2 Jan 15:04 MST")
	}
	fmt.Fprintf(out, "%s  %s  %s at most %d %s, %s, %s–%s\n", t.QueueID, strings.ReplaceAll(q.State, "_", " "),
		strings.ToLower(t.Action), t.MaxQuantity, queuedContractLabel(t.Contract), bound,
		t.NotBefore.Local().Format("Mon 2 Jan 15:04"), end)
	if plan := queuedPlanLink(t); plan != nil && plan.ValidUntil != "" && st != nil {
		kind := strings.TrimSuffix(plan.Validity, "d") + " sessions"
		if plan.Validity == "gtc" {
			kind = "until cancelled, at most to the option's last trading day"
		}
		fmt.Fprintf(out, "      Valid until: the close of %s, %s (%s); each later session watches from %d minutes after the open\n",
			plan.ValidUntil, t.NotAfter.Local().Format("Mon 2 Jan 15:04 MST"), kind, plan.ResumeWaitMinutes)
	}
	if w := q.Watch; w != nil {
		line := fmt.Sprintf("      Exit line: %s %s, high %s", strings.ReplaceAll(w.State, "_", " "), formatQueuedPrice(w.StopPrice, t.Currency), formatQueuedPrice(w.HighWater, t.Currency))
		// A cut plan has two levels that stay put and no high.
		if w.CutLevel > 0 {
			line = fmt.Sprintf("      Cut and stop: %s, cut level %s (%d closed under), stop level %s", strings.ReplaceAll(w.State, "_", " "),
				formatQueuedPrice(w.CutLevel, t.Currency), w.CutCloses, formatQueuedPrice(w.StopPrice, t.Currency))
		}
		if w.StockPrice > 0 {
			line += ", stock " + formatQueuedPrice(w.StockPrice, t.Currency)
		}
		switch {
		case w.TriggerPrice > 0 && w.TriggerKind == "cut":
			line += ", cut level broke with a close at " + formatQueuedPrice(w.TriggerPrice, t.Currency)
		case w.TriggerPrice > 0 && w.TriggerKind == "stop":
			line += ", stop level reached at " + formatQueuedPrice(w.TriggerPrice, t.Currency)
		case w.TriggerPrice > 0:
			line += ", crossed at " + formatQueuedPrice(w.TriggerPrice, t.Currency)
		}
		if !w.NextWatchAt.IsZero() {
			verb := "watches"
			if w.State == rpc.QueuedWatchTriggered {
				verb = "sells"
			}
			line += ", " + verb + " from " + w.NextWatchAt.Local().Format("Mon 2 Jan 15:04 MST")
		}
		fmt.Fprintln(out, line)
	}
	if q.HoldReason != "" {
		fmt.Fprintf(out, "      Held: %s (%s)\n", q.HoldReason, q.HoldCode)
	}
	if q.OrderRef != "" {
		fmt.Fprintf(out, "      Order: %s  %d at %s  filled %g\n", q.OrderRef, q.QuantitySent, formatQueuedPrice(q.LimitPrice, t.Currency), q.FilledQuantity)
	}
	if q.Reason != "" && q.ReasonCode != "" {
		fmt.Fprintf(out, "      %s: %s\n", strings.ReplaceAll(q.ReasonCode, "_", " "), q.Reason)
	}
}

// queuedPlanLink is an exit plan record's plan link, or nil.
func queuedPlanLink(t rpc.QueuedAuthTerms) *rpc.QueuedPlan {
	if t.OwnerOrder == nil {
		return nil
	}
	return t.OwnerOrder.Plan
}

func queuedContractLabel(c rpc.ContractParams) string {
	if c.LocalSymbol != "" {
		return c.LocalSymbol
	}
	if strings.EqualFold(c.SecType, "OPT") {
		return strings.TrimSpace(fmt.Sprintf("%s %s %g %s", c.Symbol, c.Expiry, c.Strike, strings.ToUpper(c.Right)))
	}
	return c.Symbol
}

// formatQueuedPrice prints a price with its currency.
func formatQueuedPrice(price float64, currency string) string {
	return strings.TrimSpace(fmt.Sprintf("%g %s", price, currency))
}
