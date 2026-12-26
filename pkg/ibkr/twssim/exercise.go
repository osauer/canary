// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package twssim

import (
	"fmt"
	"maps"
	"math"
	"strconv"
	"strings"
)

// Option exercise. exerciseOptions (message 21) is a text message at server
// version 203, in the layout IBKR's EClient writes: it carries twenty fields,
// the last two from server versions 183 and 184. The TWS setting "Option
// exercise requests are: final and cannot be cancelled" is modelled: the
// option line and the shares and cash behind it move at once and an account
// and portfolio push follows, as TWS's own text for that setting says. The
// other setting, editable until the clearing house's cutoff, is not modelled.
// Neither is an execution report for the exercise: IBKR's Execution message
// has a field for it (optExerciseOrLapseType), but no source says when one
// is sent.

func init() { requestNames[exerciseOptions] = "exerciseOptions" }

// Exercise actions of exerciseOptions.
const (
	exerciseActionExercise = 1
	exerciseActionLapse    = 2
)

// exerciseFields is how many fields EClient sends after the message id at
// server version 203.
const exerciseFields = 20

// Broker answers to an exercise request. The texts that name the option's
// moneyness and the server rejection are IB Gateway 10.50's own; which code
// carries them on the API is assumed.
const (
	codeReadError        = 320
	exerciseNotInMoney   = "Exercise ignored because option is not in-the-money."
	lapseInMoney         = "Lapse ignored because option is in-the-money."
	exerciseServerReject = "Exercise/Lapse failed due to server rejection"
)

// ExerciseOptions is an exerciseOptions request as the broker reads it, by
// the layout of IBKR's EClient, never by pkg/ibkr's encoder.
type ExerciseOptions struct {
	TickerID             int
	ConID                int
	Symbol               string
	SecType              string
	Expiry               string
	Strike               float64
	Right                string
	Multiplier           string
	Exchange             string
	Currency             string
	LocalSymbol          string
	TradingClass         string
	Action               int // 1 exercises, 2 lapses
	Quantity             int
	Account              string
	Override             int
	ManualOrderTime      string
	CustomerAccount      string
	ProfessionalCustomer bool
}

// DecodeExerciseOptions reads an exerciseOptions request's fields (a
// [Frame]'s Fields) as the broker does at server version 203. A request
// without every field IBKR's client sends is an error, and what was read of
// it is returned beside the error.
func DecodeExerciseOptions(fs []string) (ExerciseOptions, error) {
	r := ExerciseOptions{
		TickerID: atoi(field(fs, 1)), ConID: atoi(field(fs, 2)), Symbol: field(fs, 3), SecType: field(fs, 4), Expiry: field(fs, 5),
		Right: field(fs, 7), Multiplier: field(fs, 8), Exchange: field(fs, 9), Currency: field(fs, 10), LocalSymbol: field(fs, 11), TradingClass: field(fs, 12),
		Action: atoi(field(fs, 13)), Quantity: atoi(field(fs, 14)), Account: field(fs, 15), Override: atoi(field(fs, 16)),
		ManualOrderTime: field(fs, 17), CustomerAccount: field(fs, 18), ProfessionalCustomer: field(fs, 19) == "1",
	}
	if len(fs) != exerciseFields {
		return r, fmt.Errorf("exerciseOptions has %d fields, server version %d reads %d (manualOrderTime, customerAccount and professionalCustomer end it)", len(fs), ServerVersion, exerciseFields)
	}
	if v := field(fs, 0); v != "2" {
		return r, fmt.Errorf("exerciseOptions version %q is not 2", v)
	}
	for _, i := range []int{1, 2, 13, 14, 16, 19} {
		if _, err := strconv.Atoi(fs[i]); err != nil {
			return r, fmt.Errorf("exerciseOptions field %d is not an integer: %q", i, fs[i])
		}
	}
	strike, err := strconv.ParseFloat(fs[6], 64)
	if err != nil {
		return r, fmt.Errorf("exerciseOptions strike %q is not a number", fs[6])
	}
	r.Strike = strike
	return r, nil
}

// exercise answers exerciseOptions: a refusal under the request's ticker id,
// or the exercise carried out and the account and portfolio pushed to every
// subscriber. An accepted request gets no answer of its own.
func (ss *session) exercise(fs []string) {
	s := ss.srv
	if s.deferWhileDown(func() { ss.exercise(fs) }) {
		return
	}
	r, err := DecodeExerciseOptions(fs)
	if err != nil {
		ss.fail(r.TickerID, codeReadError, "Error reading request: "+err.Error())
		return
	}
	if refused, ok := s.book.exercise(r); !ok {
		ss.fail(r.TickerID, refused.code, refused.message)
		return
	}
	s.pushAccount()
}

// exercise carries out a request on the book or says why the broker refuses
// it.
func (b *Book) exercise(r ExerciseOptions) (refusal, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	in := b.instr[r.ConID]
	switch {
	case r.Account != "" && r.Account != b.account:
		return refusal{321, "Error validating request.-'bN' : cause - The account code is invalid"}, false
	case in == nil || in.Defunct || in.SecType != "OPT" || !r.names(*in):
		return refusal{200, noSecurityDefinition}, false
	case r.Action != exerciseActionExercise && r.Action != exerciseActionLapse:
		return refusal{321, "Error validating request.-'bN' : cause - Invalid exercise action"}, false
	}
	under, held := b.instr[in.UnderConID], b.pos[in.ConID]
	n := float64(r.Quantity)
	if under == nil || held == nil || n <= 0 || n > held.Quantity {
		return refusal{codeRejected, exerciseServerReject}, false
	}
	inMoney := under.Price > in.Strike
	if in.Right == "P" {
		inMoney = under.Price < in.Strike
	}
	switch {
	case r.Override == 0 && r.Action == exerciseActionExercise && !inMoney:
		return refusal{codeRejected, exerciseNotInMoney}, false
	case r.Override == 0 && r.Action == exerciseActionLapse && inMoney:
		return refusal{codeRejected, lapseInMoney}, false
	case r.Action == exerciseActionLapse:
		held.Quantity -= n
		return refusal{}, true
	}

	// The strike changes hands for the shares: a call buys them, a put sells
	// them. Shares bought cost the strike and the option's own cost.
	mult := multiplier(*in)
	shares, cost := n*mult, in.Strike+held.AvgCost/mult
	if in.Right == "P" {
		shares, cost = -shares, in.Strike-held.AvgCost/mult
	}
	before, cash, stock := b.figuresLocked(), maps.Clone(b.cash), Position{ConID: under.ConID}
	line := b.pos[under.ConID]
	if line != nil {
		stock = *line
	}
	was := stock
	stock.AvgCost = moveAverage(was.Quantity, was.AvgCost, shares, cost)
	stock.Quantity += shares
	held.Quantity -= n
	b.pos[under.ConID] = &stock
	b.cash[in.Currency] -= shares * in.Strike
	after := b.figuresLocked()
	if after.initMargin > before.initMargin && after.initMargin > after.nlv {
		held.Quantity += n
		b.cash = cash
		if line == nil {
			delete(b.pos, under.ConID)
		} else {
			b.pos[under.ConID] = line
		}
		return refusal{codeRejected, insufficientMargin}, false
	}
	b.drawBorrowLocked(*under, was.Quantity, shares)
	return refusal{}, true
}

// names reports whether the contract the request describes is the listed one
// its contract id names.
func (r ExerciseOptions) names(in Instrument) bool {
	return r.SecType == "OPT" && strings.EqualFold(r.Symbol, in.Symbol) && r.Expiry == in.Expiry && math.Abs(r.Strike-in.Strike) < 1e-9 &&
		strings.EqualFold(r.Right, in.Right) && strings.EqualFold(r.Currency, in.Currency)
}
