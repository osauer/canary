// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package leveling plans how a borrowed currency is repaid from the cash of
// others (internal-docs/design/currency-leveling.md).
//
// From the broker ledger's trade-date cash, a currency below minus
// trigger_base (at the ledger rate) is a loan worth repaying. Loans are taken
// in order of what each unit costs, the loan rate measured from the broker's
// statements (RatesFrom), highest first. Each is repaid back into the band
// from zero to cushion_base, never more, by the currencies whose cash earns
// least, and only by one whose cash earns less than the loan costs. Every
// conversion must earn back its worst-case cost (the commission bound plus the
// slippage bound) in interest saved within payback_days; of the combinations of
// payers that do, the one that repays the loan in full and saves the most
// within that window wins, fewer conversions on a tie. A payer keeps the
// cushion and never spends cash that working and armed buys already hold; what
// one loan takes is deducted before the next, and each conversion carries its
// allotment, so conversions approved in any order cannot overdraw a payer. One
// loan's conversions form a Bundle, held together to the order cap in force of
// [order_limits]; the next cycle repays the rest. A currency the owner marks
// deliberate_carry is never repaid and never pays. Unknown inputs plan nothing
// and say which.
//
// The cash is trade-date, not the sweep's lower of trade-date and settled:
// a conversion moves trade-date cash the moment it fills while settled cash
// follows two days later, so planning on settled cash would convert the same
// debit again until it settles.
//
// A Plan converts nothing. The daemon makes proposals of it, and every check of
// the order stands there.
package leveling
