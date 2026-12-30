// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package twssim is a simulated TWS: a broker and market on a loopback TCP
// port that speaks the TWS API at server version 203, so the real daemon, its
// real IBKR connector and its wire codec run against it without TWS, an
// account or the network.
//
// The state is a [Book]: one account with cash per currency, positions,
// a contract catalogue with deterministic quotes and bars, orders and
// executions. A [Server] answers the handshake, startAPI, account updates and
// summary, positions, PnL, contract details, market data, history, open
// orders, executions, WhatIf previews, placed and cancelled orders, option
// exercise, currency conversions, and bills and bonds ([BondsBook]). It checks
// each order as a broker does (its order type, time in force, prices on the
// contract's grid, and an order id that has ended), fills marketable limit
// and market orders at the touch, elects stops when the price reaches them,
// acts on one-cancels-all groups, and can break the link between TWS and
// IBKR. Every request a client sends is kept,
// decoded, by the [Recorder]; a request the simulator does not model is
// answered with an error at once, never left hanging.
//
// What it proves and what it does not. The simulator decodes the client's
// placeOrder and cancelOrder by the broker's own protocol-buffer field table
// (schema.go, from IB Gateway 10.50), so a field the broker would drop shows
// as IgnoredByBroker. Every other frame is written to the layouts pkg/ibkr's
// decoder and its existing test fakes read, so on those the simulator agrees
// with Canary by construction: it proves sequencing, gates, recovery and
// evidence handling, not that real TWS sends a frame in that shape.
//
// Behaviour taken from assumption rather than from a captured frame, an
// existing fake or IBKR's documentation:
//
//	behaviour                                              status
//	marketable BUY LMT fills whole at the ask at once       assumed
//	fill sequence: execDetails, openOrder, orderStatus,     assumed
//	  commissionReport, then account and portfolio push
//	a fill of another client's or a person's order: its     that it is sent is
//	  execution and commission alone, to the client named     IBKR's setting page;
//	  as MasterClientID                                       the frames assumed
//	WhatIf answer: openOrder only, status PreSubmitted,     assumed
//	  margin 25% of a line's value (30% for short stock),
//	  initial and maintenance alike, commission min(max(1,
//	  0.005/sh), 1% notional) as commission, min and max
//	an order that raises the initial margin above the       assumed
//	  equity refused with 201, on WhatIf and on place; a
//	  currency conversion and an attached child are not
//	  checked
//	child order (parentId) waits PreSubmitted until its     IBKR's order pages:
//	  parent has filled whole, then works                     active once the
//	                                                          parent is
//	                                                          completely filled
//	a cancelled parent leaves its child waiting, or takes   assumed (option);
//	  it along (ChildOnParentCancel)                          IBKR's pages do
//	                                                          not say
//	a future: a fill moves only its commission; the open    contract terms from
//	  gain counts as FuturesPNL and EndDay settles it in      CME's pages; the
//	  cash; margin 10% of face value; whole contracts;        rest assumed
//	  its own session, open until SetSession closes it;
//	  ExpireFuture settles and delists it
//	a contract's own initial and maintenance margin         a test's choice
//	  (Book.SetMargin) in place of the flat rates
//	a short larger than the shares to borrow (Book.         404 and "locate" from
//	  SetBorrow) held: 404, status Inactive with whyHeld      IBKR's message codes
//	  "locate", listed open, worked once LocateShares         and API pages; the
//	  finds them                                              rest assumed
//	a stock that cannot be borrowed (Borrow.NotShortable):  assumed
//	  201 on WhatIf and on place
//	generic tick 236: 46 (difficulty) and 89 (shares);      tick ids and bands
//	  FEE_RATE history one flat bar a session, percent a      from IBKR's tick
//	  year; none of it for a stock without a borrow set       page; the unit
//	                                                          assumed
//	a fill that shorts uses up the shares to borrow, one    assumed
//	  that covers gives them back; a WhatIf beyond them is
//	  accepted with a warning
//	no borrow fee, interest or dividend is charged          not modelled
//	transmit=false order held, unanswered, until a child    assumed
//	  with transmit=true transmits the pair
//	transmit=false order in no open-order read; listed as   observed (paper);
//	  Submitted under the client ID once a person transmits   the unasked push
//	  it in TWS (TransmitHeld)                                assumed
//	DAY order sent while the session is closed rests        assumed
//	  PreSubmitted; Submitted and fillable at the open
//	child rejected: parent left untransmitted at the broker assumed
//	parent rejected: child cancelled with it (error 202)    assumed
//	DAY parent ending partly filled: child cancelled, or    assumed (option)
//	  resized to the filled quantity (ChildOnPartialExpiry)
//	option prices and greeks: Black-Scholes, 30% vol, 4%    assumed
//	  rate; open interest 500
//	BAG: quoted from its legs; fills whole at the net ask,  assumed
//	  one execution per leg under the BAG's order id
//	10123 for a combination leg with openClose 1 or 2       assumed (option)
//	a line taken flat stays a zero row on updatePortfolio   assumed
//	  and position callbacks for the session
//	every scripted Fault (reject 201/442, reject after ack, assumed
//	  PreSubmitted, partial, silent, drop, error 110/103/200/354/10089,
//	  and the cancel faults below)
//	a working order rejected later, whole or partly filled  assumed
//	  (RejectWorking): 201, then status Inactive
//	an order whose price is off the contract's grid (the     observed (paper)
//	  limit, the stop, a trail's starting stop; minTick in     for an option
//	  the order's currency, the HKEX table for an SEHK line)  limit on WhatIf;
//	  refused with 110 on WhatIf and on place                 the other prices
//	                                                          assumed
//	an order type or time in force IBKR's API does not name  names from
//	  (OrderType.java, Types.TimeInForce) refused: 387         OrderType.java and
//	  "Unsupported order type ...", 201 "Invalid time in       Types.java; codes
//	  force"; one it names that the simulator does not work    assumed; the
//	  is refused under the simulator's name                    refusal of an
//	                                                          unmodelled one is
//	                                                          the simulator's
//	an empty time in force is DAY                            assumed (the API's
//	                                                          default)
//	a placeOrder on an ended order's id: 104 "Can't modify a assumed
//	  filled order.", 103 "Duplicate order id" for one
//	  cancelled or rejected; on a working order's id it
//	  modifies the order and keeps its perm id
//	cancel of an unknown id 10147, of an ended one 10148     assumed
//	  "... cannot be cancelled, state: S."; else Cancelled
//	  and 202
//	cancel held in PendingCancel (FaultCancelPending): the   assumed; IBKR's
//	  status is pushed, the order still works and can fill,   EWrapper notes say
//	  a second cancel repeats it, ConfirmCancel ends it       TWS does not send
//	                                                          PendingCancel,
//	                                                          OrderStatus.isActive
//	                                                          counts it working,
//	                                                          and the notes say an
//	                                                          execution can still
//	                                                          arrive
//	the fill that races a cancel (FaultCancelFill): the      assumed
//	  remainder fills at the touch, then 10148, state Filled
//	a cancel carried out and never reported                  assumed
//	  (FaultCancelSilent)
//	1100 on a link break, 1101 or 1102 on its restore (the   texts as Canary's
//	  texts Canary's tests read); nothing is acted on while    wire tests have
//	  it is down, everything at the restore, in order          them; behaviour
//	                                                          assumed
//	a stop elects by its trigger method (last for 0, 2, 3,   assumed
//	  7; bid for a sell and ask for a buy for 1, 4; midpoint
//	  for 8) and only while its market is open unless it may
//	  work outside regular hours; STP and TRAIL then fill at
//	  the touch, STP LMT and TRAIL LIMIT (stop less, for a
//	  buy plus, its lmtPriceOffset) work as a limit
//	a trail placed without a stop starts at the price less   assumed
//	  (for a buy plus) its amount or percent
//	one-cancels-all on a fill: type 1 cancels the others,    type names from
//	  2 and 3 reduce them by the shares filled (cancelled at   IBKR's Order
//	  nothing); 1 and 2 block, so a member elected in the      comments
//	  same pass never fills, 3 does not; Cancelled is          (CANCEL_WITH_BLOCK,
//	  reported without 202, a reduction by openOrder and       REDUCE_WITH_BLOCK,
//	  orderStatus; a group of type 0 is left alone             REDUCE_NON_BLOCK);
//	                                                          behaviour assumed
//	a market order fills whole at the touch                  assumed
//	market data type 1 (live) at every hour                 assumed
//	daily bars on weekdays only, no exchange holidays       assumed
//	the last daily bar is the last weekday whose New York   assumed
//	  open (09:30) has passed: the session's forming bar
//	5 and 30 minute bars dated in seconds since 1970 for     names from
//	  formatDate 2; every other size answered with daily       Types.BarSize, dates
//	  bars; formatDate 1 inside a session refused as not       from EClient; the
//	  simulated                                                refusal is the
//	                                                          simulator's
//	an intraday bar dated by its start on the size's grid,   assumed
//	  the one under way included, closing on the last price;
//	  "N D" as N sessions, today's among them; the end
//	  message naming the first and last bar
//	hours outside the regular session under useRTH 0         not modelled
//	execution time "yyyyMMdd-HH:mm:ss" in UTC               assumed
//	error 10354 for attachedOrders (Options, off by default) read from the
//	                                                        10.50 bytecode
//	WSH requests answered with error 10276                  assumed
//	an SEHK listing's board lot carried as minSize,         assumed
//	  sizeIncrement and suggestedSizeIncrement (100), valid
//	  exchanges without SMART, the HKEX spread table as its
//	  market rule
//	a stock order off its board lot rejected, on WhatIf     assumed
//	  and on place, error 201 with a reason naming the lot
//	reqMatchingSymbols: stocks whose symbol or company name assumed
//	  starts with the pattern, by contract id, at most 16,
//	  no derivative sec types
//	a cash debit (a buy in a currency not held) reported    assumed
//	  as a negative CashBalance and SettledCash row
//	each currency's rate to the base listed as its IDEALPRO assumed
//	  pair (EUR.USD, USD.HKD) at that rate, spread 1 pip
//	  or 0.01%, contract id 905000 + the pair's place
//	a held startup (HoldStartup): 2110 at once, the burst   assumed
//	  after the hold; the client id taken meanwhile
//	a contract lookup never answered (SilenceDefinition)    assumed
//	bondContractData (18) field order at server version 203  EDecoder.java
//	a CUSIP as the symbol finds a bond                       IBKR's ContractSamples
//	yield ticks 50, 51, 52                                   TickType.java; percent,
//	                                                         and sent as price
//	                                                         ticks, assumed
//	BILL answered with message 18 as BOND is; an ISIN as     assumed
//	  the symbol; the ISIN in the cusip field without a CUSIP
//	no symbol in bond details; maturity and coupon left out  Canary's notes of
//	  without bond data; a bond symbol search without a        live answers
//	  line ends empty, the secIdType form answered 200;
//	  value = units x face per unit x price / 100, 1,000 of
//	  face a unit; bill margin 2.5% of value
//	notice 2130 for a factor-priced line; 478 for an order   Canary's notes of
//	  whose symbol is not IBKR's own                           live answers; the
//	                                                         notice's place and
//	                                                         the full text assumed
//	bond margin 10%; commission 0.002% of face, at least 5;  assumed
//	  portfolio rows with IBKR's own symbol, no multiplier
//	  and the average cost per unit; a held bill or bond
//	  counted in StockMarketValue and GrossPositionValue; an
//	  order off the size grid or beyond the holding 201,
//	  under the wrong type or currency 200
//	bonds trade in their own session, by default around the  a test's choice
//	  clock, listed as hours in US/Eastern
//	accrued interest, settlement after the trade day,        not modelled
//	  redemption at maturity, TWS's bond dialogs
//	exerciseOptions (21): twenty text fields at 203          EClient.java
//	an exercise is final: the option line, the shares at     effect from IB Gateway
//	  the strike and the cash move at once, then an account    10.50's own texts;
//	  and portfolio push                                       the push assumed
//	exercise "editable until cutoff", and any execution      not modelled
//	  report for an exercise
//	out-of-the-money exercise or in-the-money lapse without  rule from IBKR's client
//	  override refused                                         pages, text from
//	                                                         Gateway 10.50; code
//	                                                         201 assumed
//	short exercise frame 320; more than held 201; wrong      assumed
//	  account or action 321; margin 201; no commission;
//	  shares bought cost the strike plus the option's cost
//	reqAccountUpdatesMulti (76, cancel 77): rows 73, end 74  layout from EClient and
//	                                                         EDecoder
//	its ledgerAndNLV rows are the currency ledger and net    assumed
//	  liquidation; another account 321; unknown model gets
//	  the end only; values sent once, no later stream
//	SettledCashByDate (PushSettledCash): the caller's dates  format as pkg/ibkr
//	  and amounts                                              documents it
//	CASH on IDEALPRO: both cash rows move, no position, no   no position: Gateway's
//	  margin; commission 0.2 bp, at least 2 USD, in the        "include virtual FX
//	  base currency; its own session (MarketFX), open until    positions" setting;
//	  SetSession closes it                                     the rest assumed
//	BUY orders, parentId with transmit false, BAG orders,   never sent live
//	  futures, short sales and their BUY STP and BUY TRAIL,
//	  option exercise as modelled here
//
// Live-proven by past fills on the real account, so modelled from fact: STK
// SELL TRAIL GTC with openClose C and trigger method 2, and OPT SELL LMT DAY
// with the Adaptive algorithm.
//
// The simulator never reads the machine it runs on and refuses to listen
// anywhere but loopback or on IBKR's API ports ([LiveAPIPorts]). Every id,
// ticker and figure in [Default] is invented, except the public contract ids
// of the regime's inputs (SPY, HYG, VIX, VIX3M, SPX, USD.JPY), which the
// daemon seeds its contract cache with.
package twssim
