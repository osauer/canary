// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package twssim is a simulated TWS: a broker and market on a loopback TCP
// port that speaks the TWS API at server version 203, so the real daemon, its
// real IBKR connector and its wire codec run against it without TWS, an
// account or the network.
//
// The state is a [Book]: one account with cash per currency, positions,
// a contract catalogue with deterministic quotes and daily bars, orders and
// executions. A [Server] answers the handshake, startAPI, account updates and
// summary, positions, PnL, contract details, market data, history, open
// orders, executions, WhatIf previews, placed and cancelled orders. It checks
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
//	WhatIf answer: openOrder only, status PreSubmitted,     assumed
//	  margin 25% of gross, commission min(max(1, 0.005/sh),
//	  1% notional) as commission, min and max
//	child order (parentId) waits PreSubmitted, then works   assumed
//	transmit=false order held, unanswered, until a child    assumed
//	  with transmit=true transmits the pair
//	transmit=false order in no open-order read; listed as   observed (paper,
//	  Submitted under the client ID once a person transmits   2026-12-15); the
//	  it in TWS (TransmitHeld)                                unasked push assumed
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
//	an order whose price is off the contract's grid (the     observed (paper,
//	  limit, the stop, a trail's starting stop; minTick in     2026-12-16) for an
//	  the order's currency, the HKEX table for an SEHK line)  option limit on
//	  refused with 110 on WhatIf and on place                 WhatIf; the other
//	                                                          prices assumed
//	an order type or time in force IBKR's API does not name  names from
//	  (OrderType.java, Types.TimeInForce) refused: 387         OrderType.java and
//	  "Unsupported order type ...", 201 "Invalid time in       Types.java; codes
//	  force"; one it names that the simulator does not work    assumed; the
//	  is refused under the simulator's name                    refusal of an
//	                                                          unmodelled one is
//	                                                          the simulator's
//	an empty time in force is DAY                            assumed (the API's
//	                                                          default)
//	a placeOrder on an ended order's id: 104 "Can't modify a assumed (IBKR's
//	  filled order.", 103 "Duplicate order id" for one         published message
//	  cancelled or rejected; on a working order's id it        list, not the API
//	  modifies the order and keeps its perm id                 sources)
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
//	BUY orders, parentId with transmit false, BAG orders    never sent live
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
