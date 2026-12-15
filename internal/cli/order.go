// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cli

import (
	"context"
	"flag"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/osauer/canary/v3/internal/risk"
	"github.com/osauer/canary/v3/internal/rpc"
	"github.com/osauer/canary/v3/internal/rpc/api"
)

// runOrder exposes lifecycle inspection, cancellation, and — restored by
// operator decision 2026-08-14 — the gated free-form draft path: preview
// mints a signed token and runs the broker WhatIf but never transmits, and
// place/modify only redeem a submit-eligible token through the daemon's
// ordinary admission gates (mode, pins, caps, freeze, origin, journal).
func runOrder(ctx context.Context, env *Env, args []string) int {
	if len(args) == 0 {
		return fail(env, "order: subcommand required (try `canary order preview ...` or `canary order status ID`)")
	}
	subIdx := orderSubcommandIndex(args)
	if subIdx < 0 {
		if len(args) == 1 && helpArg(args[0]) {
			return printCommandUsage(env, "order")
		}
		return fail(env, "order: unknown subcommand (preview, status, place, modify, cancel, tws-cancel, tws-modify)")
	}
	sub := args[subIdx]
	args = append(append([]string{}, args[:subIdx]...), args[subIdx+1:]...)
	switch sub {
	case "preview":
		return runOrderPreview(ctx, env, args)
	case "status":
		return runOrderStatus(ctx, env, args)
	case "place":
		return runOrderPlace(ctx, env, args)
	case "modify":
		return runOrderModify(ctx, env, args)
	case "tws-cancel":
		return runOrderTWSControl(ctx, env, args, api.OrderTWSCancel)
	case "tws-modify":
		return runOrderTWSControl(ctx, env, args, api.OrderTWSModify)
	default:
		return runOrderCancel(ctx, env, args)
	}
}

func orderSubcommandIndex(args []string) int {
	for i, arg := range args {
		switch arg {
		case "preview", "status", "place", "modify", "cancel", "tws-cancel", "tws-modify":
			return i
		}
	}
	return -1
}

func runOrderPreview(ctx context.Context, env *Env, args []string) int {
	fs := flagSet(env, "order preview")
	jsonOut := fs.Bool("json", false, "emit machine-readable JSON")
	limit := fs.Float64("limit", 0, "explicit LMT limit price")
	strategy := fs.String("strategy", "", "pricing strategy: patient-limit (default) or explicit-limit")
	adaptive := fs.String("adaptive-priority", "", "IBKR Adaptive priority for a limit: Normal, Patient, or Urgent")
	orderTypeFlag := fs.String("order-type", "", "order type: LMT, TRAIL, or TRAIL-LIMIT")
	trailPercent := fs.Float64("trail-percent", 0, "broker trail offset percent; 2 means 2%, not 0.02")
	trailAmount := fs.Float64("trail-amount", 0, "broker trail offset amount")
	initialStop := fs.Float64("initial-stop", 0, "optional initial broker trail stop price; omitted means use live bid/ask")
	limitOffset := fs.Float64("limit-offset", 0, "TRAIL LIMIT offset from the dynamic stop")
	triggerMethod := fs.Int("trigger-method", 0, "IBKR stop trigger method for TRAIL/TRAIL-LIMIT: 1,2,3,4,7,8")
	tif := fs.String("tif", "", "time in force: DAY (default), or GTC for TRAIL/TRAIL-LIMIT")
	outsideRTH := fs.Bool("outside-rth", false, "allow outside regular trading hours when supported")
	replaceID := fs.String("replace-order", "", "preview a replacement for an existing open order ref/order-id/perm-id")
	timeout := fs.Duration("timeout", 5*time.Second, "quote snapshot timeout")
	market := fs.String("market", "", "stock market routing shortcut: us (default) or de")
	exchange := fs.String("exchange", "", "IBKR stock exchange/venue override (e.g. SMART, IBIS)")
	primary := fs.String("primary", "", "IBKR stock primary-exchange hint when routing through SMART")
	currency := fs.String("currency", "", "stock quote/order currency override (e.g. USD, EUR); required for a bond")
	secType := fs.String("type", "", "BOND or BILL: name a bond by ISIN or CUSIP and give its face amount instead of a quantity")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	rest := fs.Args()
	if len(rest) > 0 && rest[0] == "preview" {
		rest = rest[1:]
	}
	if t := strings.ToUpper(strings.TrimSpace(*secType)); t != "" {
		var stockFlags []string
		fs.Visit(func(f *flag.Flag) {
			switch f.Name {
			case "type", "currency", "json", "timeout", "strategy":
			default:
				stockFlags = append(stockFlags, "--"+f.Name)
			}
		})
		return runBondOrderPreview(ctx, env, t, rest, *currency, *strategy, *timeout, *jsonOut, stockFlags)
	}
	if len(rest) != 3 && len(rest) != 6 {
		return fail(env, "order preview: usage is `canary order preview buy|sell SYMBOL QTY` or `canary order preview buy|sell SYMBOL YYYYMMDD C|P STRIKE QTY`")
	}
	qtyArg := rest[2]
	if len(rest) == 6 {
		qtyArg = rest[5]
	}
	qty, err := strconv.Atoi(qtyArg)
	if err != nil || qty <= 0 {
		return fail(env, "order preview: quantity must be a positive integer")
	}
	var limitPtr *float64
	var trailPercentPtr, trailAmountPtr, initialStopPtr, limitOffsetPtr *float64
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "limit":
			limitPtr = new(*limit)
		case "trail-percent":
			trailPercentPtr = new(*trailPercent)
		case "trail-amount":
			trailAmountPtr = new(*trailAmount)
		case "initial-stop":
			initialStopPtr = new(*initialStop)
		case "limit-offset":
			limitOffsetPtr = new(*limitOffset)
		}
	})
	orderType, err := previewCLIOrderType(*orderTypeFlag, trailPercentPtr != nil || trailAmountPtr != nil || initialStopPtr != nil, limitOffsetPtr != nil)
	if err != nil {
		return fail(env, "order preview: %v", err)
	}
	if err := validatePreviewTriggerMethod(*triggerMethod); err != nil {
		return fail(env, "order preview: %v", err)
	}
	var trail *rpc.OrderTrailSpec
	if orderType == rpc.OrderTypeTRAIL || orderType == rpc.OrderTypeTRAILLIMIT {
		trail = &rpc.OrderTrailSpec{
			Basis:           rpc.OrderTrailBasisInstrumentPrice,
			TrailingPercent: trailPercentPtr,
			TrailingAmount:  trailAmountPtr,
		}
		if trail.TrailingPercent != nil {
			trail.OffsetType = rpc.OrderTrailOffsetPercent
		}
		if trail.TrailingAmount != nil {
			trail.OffsetType = rpc.OrderTrailOffsetAmount
		}
		if initialStopPtr != nil {
			trail.InitialStopPrice = *initialStopPtr
		}
		trail.LimitOffset = limitOffsetPtr
	}
	contract := rpc.ContractParams{
		Symbol:      strings.ToUpper(strings.TrimSpace(rest[1])),
		SecType:     "STK",
		Market:      strings.TrimSpace(*market),
		Exchange:    strings.ToUpper(strings.TrimSpace(*exchange)),
		PrimaryExch: strings.ToUpper(strings.TrimSpace(*primary)),
		Currency:    strings.ToUpper(strings.TrimSpace(*currency)),
	}
	if len(rest) == 6 {
		strike, err := strconv.ParseFloat(rest[4], 64)
		if err != nil || strike <= 0 {
			return fail(env, "order preview: option strike must be positive")
		}
		right := strings.ToUpper(strings.TrimSpace(rest[3]))
		switch right {
		case "CALL":
			right = "C"
		case "PUT":
			right = "P"
		case "C", "P":
		default:
			return fail(env, "order preview: option right must be C or P")
		}
		contract.SecType = "OPT"
		contract.Expiry = strings.TrimSpace(rest[2])
		contract.Right = right
		contract.Strike = strike
		contract.Multiplier = 100
		if contract.Exchange == "" {
			contract.Exchange = "SMART"
		}
	}
	params := rpc.OrderPreviewParams{
		AdaptivePriority: *adaptive,
		Action:           strings.ToUpper(strings.TrimSpace(rest[0])),
		Contract:         contract,
		Quantity:         qty,
		OrderType:        orderType,
		LimitPrice:       limitPtr,
		Trail:            trail,
		TriggerMethod:    *triggerMethod,
		Strategy:         strings.TrimSpace(*strategy),
		TIF:              strings.ToUpper(strings.TrimSpace(*tif)),
		OutsideRTH:       *outsideRTH,
		ReplaceID:        strings.TrimSpace(*replaceID),
		TimeoutMs:        int(timeout.Milliseconds()),
	}
	if params.Contract.Currency == "" && params.Contract.Market == "" && params.Contract.Exchange == "" && params.Contract.PrimaryExch == "" {
		params.Contract.Currency = "USD"
	}
	var res rpc.OrderPreviewResult
	if err := rpc.Call(ctx, env.Conn, api.OrderPreview, params, &res); err != nil {
		return fail(env, "order preview: %v", err)
	}
	if *jsonOut {
		return printJSON(env, res)
	}
	renderOrderPreviewText(env, &res)
	return 0
}

// runBondOrderPreview previews a bill or bond named by ISIN or CUSIP with a
// face amount in its currency (internal-docs/design/bond-orders.md). The
// daemon resolves the line, admits a buy on issuer evidence and prices a
// patient limit; the CLI only names the bond.
func runBondOrderPreview(ctx context.Context, env *Env, secType string, rest []string, currency, strategy string, timeout time.Duration, jsonOut bool, stockFlags []string) int {
	const usage = "order preview: usage is `canary order preview buy|sell ISIN|CUSIP FACE --type BOND|BILL --currency CCY`"
	switch {
	case secType != "BOND" && secType != "BILL":
		return fail(env, "order preview: --type is BOND or BILL")
	case len(rest) != 3:
		return fail(env, usage)
	case len(stockFlags) > 0:
		return fail(env, "order preview: %s do not apply to a bond; a bond order is a patient limit in the bond's own session", strings.Join(stockFlags, ", "))
	case strings.TrimSpace(currency) == "":
		return fail(env, "order preview: a bond order needs the bond's currency (--currency USD, EUR, GBP or CAD)")
	}
	face, err := strconv.ParseFloat(strings.ReplaceAll(rest[2], ",", ""), 64)
	if err != nil || face <= 0 || math.IsInf(face, 0) {
		return fail(env, "order preview: the face amount must be a positive number in the bond's currency")
	}
	params := rpc.OrderPreviewParams{
		Action:    strings.ToUpper(strings.TrimSpace(rest[0])),
		Contract:  rpc.ContractParams{SecType: secType, Currency: strings.ToUpper(strings.TrimSpace(currency))},
		BondOrder: &rpc.OrderBondRequest{Identifier: strings.ToUpper(strings.TrimSpace(rest[1])), Face: face},
		Strategy:  strings.TrimSpace(strategy),
		TimeoutMs: int(timeout.Milliseconds()),
	}
	var res rpc.OrderPreviewResult
	if err := rpc.Call(ctx, env.Conn, api.OrderPreview, params, &res); err != nil {
		return fail(env, "order preview: %v", err)
	}
	if jsonOut {
		return printJSON(env, res)
	}
	renderOrderPreviewText(env, &res)
	return 0
}

func validatePreviewTriggerMethod(value int) error {
	switch value {
	case 0, 1, 2, 3, 4, 7, 8:
		return nil
	default:
		return fmt.Errorf("trigger method must be one of 1, 2, 3, 4, 7, or 8")
	}
}

func previewCLIOrderType(raw string, hasTrail, hasLimitOffset bool) (string, error) {
	normalized := strings.ToUpper(strings.TrimSpace(raw))
	normalized = strings.ReplaceAll(normalized, "_", " ")
	normalized = strings.ReplaceAll(normalized, "-", " ")
	normalized = strings.Join(strings.Fields(normalized), " ")
	if normalized == "" {
		if hasLimitOffset {
			return rpc.OrderTypeTRAILLIMIT, nil
		}
		if hasTrail {
			return rpc.OrderTypeTRAIL, nil
		}
		return rpc.OrderTypeLMT, nil
	}
	switch normalized {
	case rpc.OrderTypeLMT:
		if hasTrail || hasLimitOffset {
			return "", fmt.Errorf("LMT order type cannot include trail fields")
		}
		return normalized, nil
	case rpc.OrderTypeTRAIL, rpc.OrderTypeTRAILLIMIT:
		return normalized, nil
	default:
		return "", fmt.Errorf("order type must be LMT, TRAIL, or TRAIL-LIMIT")
	}
}

func runOrderPlace(ctx context.Context, env *Env, args []string) int {
	fs := flagSet(env, "order place")
	acceptWarnings := fs.Bool("accept-add-warnings", false, "acknowledge the warnings in this exact Add preview; acceptance is logged")
	jsonOut := fs.Bool("json", false, "emit machine-readable JSON")
	token := fs.String("preview-token", "", "submit-capable preview token")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() > 0 {
		return failUnexpectedArgs(env, fs)
	}
	if strings.TrimSpace(*token) == "" {
		return fail(env, "order place: --preview-token is required")
	}
	var res rpc.OrderPlaceResult
	if err := rpc.Call(ctx, env.Conn, api.OrderPlace, rpc.OrderPlaceParams{PreviewToken: strings.TrimSpace(*token), Origin: env.Origin, AcceptAddWarnings: *acceptWarnings}, &res); err != nil {
		return fail(env, "order place: %v", err)
	}
	if *jsonOut {
		return printJSON(env, res)
	}
	renderOrderPlaceText(env, &res)
	return 0
}

func runOrderModify(ctx context.Context, env *Env, args []string) int {
	fs := flagSet(env, "order modify")
	jsonOut := fs.Bool("json", false, "emit machine-readable JSON")
	token := fs.String("preview-token", "", "submit-capable preview token for the replacement draft")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 1 {
		return fail(env, "order modify: usage is `canary order modify <order-ref|order-id|perm-id> --preview-token TOKEN`")
	}
	if strings.TrimSpace(*token) == "" {
		return fail(env, "order modify: --preview-token is required")
	}
	var res rpc.OrderModifyResult
	if err := rpc.Call(ctx, env.Conn, api.OrderModify, rpc.OrderModifyParams{ID: strings.TrimSpace(fs.Arg(0)), PreviewToken: strings.TrimSpace(*token), Origin: env.Origin}, &res); err != nil {
		return fail(env, "order modify: %v", err)
	}
	if *jsonOut {
		return printJSON(env, res)
	}
	renderOrderModifyText(env, &res)
	return 0
}

func runOrderCancel(ctx context.Context, env *Env, args []string) int {
	fs := flagSet(env, "order cancel")
	jsonOut := fs.Bool("json", false, "emit machine-readable JSON")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 1 {
		return fail(env, "order cancel: usage is `canary order cancel <order-ref|order-id|perm-id>`")
	}
	var res rpc.OrderCancelResult
	params := rpc.OrderCancelParams{ID: strings.TrimSpace(fs.Arg(0)), Origin: env.Origin}
	if err := rpc.Call(ctx, env.Conn, api.OrderCancel, params, &res); err != nil {
		return fail(env, "order cancel: %v", err)
	}
	if *jsonOut {
		return printJSON(env, res)
	}
	fmt.Fprintln(env.Stdout)
	fmt.Fprintf(env.Stdout, "Canary Order Cancel  %s\n", env.statusBadge(statusConcern{Text: "SENT", Level: statusConcernNotice}))
	statusRow(env, env.Stdout, "Order", formatOrderViewTitle(res.Order))
	statusRow(env, env.Stdout, "State", nonEmpty(res.LifecycleStatus, res.SendState))
	if res.Message != "" {
		statusRow(env, env.Stdout, "Message", res.Message)
	}
	fmt.Fprintln(env.Stdout)
	return 0
}

func renderOrderPreviewText(env *Env, res *rpc.OrderPreviewResult) {
	out := env.Stdout
	fmt.Fprintln(out)
	eligibility := statusConcern{Text: "NOT ELIGIBLE TO SUBMIT", Level: statusConcernWarn}
	if res.SubmitEligible {
		eligibility = statusConcern{Text: "ELIGIBLE TO SUBMIT", Level: statusConcernNotice}
	}
	fmt.Fprintf(out, "%s  %s\n", env.bold("Canary Order Preview"), env.statusBadge(eligibility))
	fmt.Fprintln(out, "No order submitted.")
	if res.SubmitEligible {
		fmt.Fprintln(out, "Submission still requires approval and trading checks.")
	}
	fmt.Fprintln(out)
	statusRow(env, out, "Mode", res.Mode)
	statusRow(env, out, "Account", res.Account)
	statusRow(env, out, "Endpoint", fmt.Sprintf("%s client %d", res.Endpoint, res.ClientID))
	statusRow(env, out, "Draft", formatOrderDraftSummary(res.Draft))
	statusRow(env, out, "Strategy", res.Draft.Strategy)
	if b := res.Draft.Bond; b != nil {
		statusRow(env, out, "Bond", formatOrderBondIdentity(b))
		statusRow(env, out, "Value", formatOrderBondValue(res.Draft))
		if b.YieldPct != nil && b.ModifiedDuration != nil && b.RateShockLoss != nil {
			statusRow(env, out, "Rate risk", fmt.Sprintf("yield %.2f%%, duration %.1f years; a one-point rise in yields would cost about %s",
				*b.YieldPct, *b.ModifiedDuration, risk.FormatOrderMoney(math.Round(*b.RateShockLoss), res.Draft.Contract.Currency)))
		}
	}
	// One figure, one format: the house money format, as in the Value row.
	notional := risk.FormatOrderMoney(res.Notional, res.NotionalCurrency)
	if b := res.Draft.Bond; b != nil && b.AccruedBound > 0 {
		notional += " (price plus the most accrued interest; what the order cap checks)"
	}
	statusRow(env, out, "Notional", notional)
	if res.BaseCurrency != "" {
		statusRow(env, out, "Notional (base)", risk.FormatOrderMoney(res.NotionalBase, res.BaseCurrency))
	}
	statusRow(env, out, "Position", formatPositionChange(res.Position.Before, res.Position.After, res.Position.Effect))
	statusRow(env, out, "Quote", formatOrderPreviewQuote(res.Quote))
	preflight := string(res.WhatIf.Status)
	if res.WhatIf.RequiredForSubmit {
		preflight += " · required before submission"
	} else if res.WhatIf.Status == rpc.OrderWhatIfStatusAccepted {
		preflight += " · requirement satisfied"
	}
	statusRow(env, out, "Broker preflight", preflight)
	statusRow(env, out, "Token minted", fmt.Sprint(res.TokenMinted))
	statusRow(env, out, "Submit eligible", fmt.Sprint(res.SubmitEligible))
	statusRow(env, out, "Token scope", res.PreviewTokenScope)
	statusRow(env, out, "Token ID", res.PreviewTokenID)
	if !res.PreviewTokenExpiresAt.IsZero() {
		statusRow(env, out, "Expires", res.PreviewTokenExpiresAt.Format(time.RFC3339))
	}
	if res.PreviewToken != "" {
		literalStatusRow(env, out, "Token", res.PreviewToken)
	}
	if len(res.Warnings) > 0 {
		fmt.Fprintln(out)
		fmt.Fprintln(out, "Warnings:")
		for _, w := range res.Warnings {
			fmt.Fprintf(out, "  - %s: %s\n", w.Code, w.Message)
			if w.Action != "" {
				fmt.Fprintf(out, "    action: %s\n", w.Action)
			}
		}
	}
	fmt.Fprintln(out)
}

func renderOrderPlaceText(env *Env, res *rpc.OrderPlaceResult) {
	out := env.Stdout
	fmt.Fprintln(out)
	fmt.Fprintf(out, "Canary Order Place  %s\n", env.statusBadge(statusConcern{Text: "SENT", Level: statusConcernNotice}))
	statusRow(env, out, "Mode", res.Mode)
	statusRow(env, out, "Account", res.Account)
	statusRow(env, out, "Order", fmt.Sprintf("%s broker_id=%d", res.OrderRef, res.ReservedOrderID))
	statusRow(env, out, "Draft", formatOrderDraftSummary(res.Draft))
	statusRow(env, out, "State", nonEmpty(res.LifecycleStatus, res.SendState))
	if res.Message != "" {
		statusRow(env, out, "Message", res.Message)
	}
	fmt.Fprintln(out)
}

func renderOrderModifyText(env *Env, res *rpc.OrderModifyResult) {
	out := env.Stdout
	fmt.Fprintln(out)
	fmt.Fprintf(out, "Canary Order Modify  %s\n", env.statusBadge(statusConcern{Text: "SENT", Level: statusConcernNotice}))
	statusRow(env, out, "Order", fmt.Sprintf("%s broker_id=%d", res.OrderRef, res.ReservedOrderID))
	statusRow(env, out, "Draft", formatOrderDraftSummary(res.Draft))
	statusRow(env, out, "State", nonEmpty(res.LifecycleStatus, res.SendState))
	if res.Message != "" {
		statusRow(env, out, "Message", res.Message)
	}
	fmt.Fprintln(out)
}

// orderBondEvidenceWords says in words which source admitted a bond buy.
var orderBondEvidenceWords = map[string]string{
	"treasurydirect":      "confirmed by TreasuryDirect",
	"ecb_eligible_assets": "on the ECB eligible list",
	"openfigi":            "confirmed by OpenFIGI and IBKR",
}

// formatOrderBondIdentity names a bond order's line and, for a buy, the
// issuer evidence that admitted it: "Synthetic Republic · government, on
// the ECB eligible list (6 Oct 2026) · matures 2036-02-15 · coupon 2.5%".
func formatOrderBondIdentity(b *rpc.OrderBondTerms) string {
	var parts []string
	if id := nonEmpty(b.ISIN, b.CUSIP); id != "" {
		parts = append(parts, id)
	}
	if b.Issuer != "" {
		parts = append(parts, b.Issuer)
	}
	if b.IssuerClass != "" {
		class := strings.ReplaceAll(b.IssuerClass, "_", " ")
		if source := orderBondEvidenceWords[b.EvidenceSource]; source != "" {
			class += ", " + source
		} else if b.EvidenceSource != "" {
			class += ", per " + b.EvidenceSource
		}
		if !b.EvidenceAsOf.IsZero() {
			class += " (" + b.EvidenceAsOf.UTC().Format("2 Jan 2006") + ")"
		}
		parts = append(parts, class)
	}
	if b.Maturity != "" {
		parts = append(parts, "matures "+b.Maturity)
	}
	if b.Coupon != nil {
		parts = append(parts, "coupon "+strconv.FormatFloat(*b.Coupon, 'f', -1, 64)+"%")
	}
	return strings.Join(parts, " · ")
}

// formatOrderBondValue states a bond order in face and price per 100, with a
// buy's bound on accrued interest: "25,000 USD face at 98.42 per 100 =
// 24,605 USD, plus accrued interest up to 1,250 USD".
func formatOrderBondValue(d rpc.OrderDraft) string {
	b, ccy := d.Bond, d.Contract.Currency
	face := nonZero(b.FaceValue, float64(d.Quantity)*b.FacePerUnit)
	clean := face * d.LimitPrice / 100
	out := fmt.Sprintf("%s face at %s per 100 = %s", risk.FormatOrderMoney(face, ccy), strconv.FormatFloat(d.LimitPrice, 'f', -1, 64), risk.FormatOrderMoney(clean, ccy))
	if b.AccruedBound > 0 {
		out += ", plus accrued interest up to " + risk.FormatOrderMoney(b.AccruedBound, ccy)
	}
	return out
}

// formatPositionChange renders a before -> after position with every digit:
// a bond's face quantity of 10,000 must not read "1e+04".
func formatPositionChange(before, after float64, effect string) string {
	return fmt.Sprintf("%s -> %s (%s)", strconv.FormatFloat(before, 'f', -1, 64), strconv.FormatFloat(after, 'f', -1, 64), effect)
}

func nonZero(v, fallback float64) float64 {
	if v != 0 {
		return v
	}
	return fallback
}

func formatOrderDraftSummary(draft rpc.OrderDraft) string {
	price := fmt.Sprintf("%.4f", draft.LimitPrice)
	if draft.Trail != nil {
		price = formatOrderTrail(draft.Trail)
	}
	summary := fmt.Sprintf("%s %d %s %s %s %s outside_rth=%v",
		draft.Action, draft.Quantity, draft.Contract.Symbol, draft.OrderType, price, draft.TIF, draft.OutsideRTH)
	if draft.TriggerMethod != 0 {
		summary += " trigger=" + formatOrderTriggerMethod(draft.TriggerMethod)
	}
	return summary
}

func formatOrderTrail(trail *rpc.OrderTrailSpec) string {
	if trail == nil {
		return "--"
	}
	parts := make([]string, 0, 4)
	if trail.TrailingPercent != nil {
		parts = append(parts, fmt.Sprintf("trail %.4g%%", *trail.TrailingPercent))
	}
	if trail.TrailingAmount != nil {
		parts = append(parts, fmt.Sprintf("trail %.4f", *trail.TrailingAmount))
	}
	if trail.InitialStopPrice > 0 {
		label := "stop"
		if trail.StopPrice > 0 {
			label = "initial stop"
		}
		parts = append(parts, fmt.Sprintf("%s %.4f", label, trail.InitialStopPrice))
	}
	if trail.StopPrice > 0 {
		// Where the broker's trailing stop triggers now, as it last said.
		parts = append(parts, fmt.Sprintf("now %.4f (broker, %s)", trail.StopPrice, trail.StopPriceAt.Local().Format("15:04")))
	}
	if trail.LimitOffset != nil {
		parts = append(parts, fmt.Sprintf("limit_offset %.4f", *trail.LimitOffset))
	}
	if len(parts) == 0 {
		return "trail --"
	}
	return strings.Join(parts, " ")
}

func formatOrderPreviewQuote(q rpc.OrderQuoteSnapshot) string {
	parts := []string{q.Symbol}
	if q.Bid != nil {
		parts = append(parts, fmt.Sprintf("bid %.4f", *q.Bid))
	}
	if q.Ask != nil {
		parts = append(parts, fmt.Sprintf("ask %.4f", *q.Ask))
	}
	if q.Midpoint != nil {
		parts = append(parts, fmt.Sprintf("mid %.4f", *q.Midpoint))
	}
	if q.DataType != "" {
		parts = append(parts, "data "+q.DataType)
	}
	if q.QuoteQuality != "" {
		parts = append(parts, "quality "+q.QuoteQuality)
	}
	if q.Stale {
		parts = append(parts, "stale")
	}
	if q.PriceAsOf != "" {
		parts = append(parts, q.PriceAsOf)
	}
	return strings.Join(parts, " | ")
}
