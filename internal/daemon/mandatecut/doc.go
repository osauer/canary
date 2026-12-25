// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package mandatecut sizes the cut that brings the mandate's loss measure back
// inside its room.
//
// Size takes the measured book and the lines that may be sold, and sells the
// least that fits: each trial is the whole book measured again without what the
// batch sells so far. It keeps a batch that still fits, so a proposal does not
// change with every price. Whether and when a cut is offered, and every check of
// its orders, is decided in the daemon itself.
package mandatecut
