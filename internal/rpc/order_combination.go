// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rpc

import "github.com/osauer/canary/v4/pkg/canaryrpc"

// OrderCombination is [canaryrpc.OrderCombination].
type OrderCombination = canaryrpc.OrderCombination

// Order combination sources.
const (
	OrderCombinationCanary = "canary"
	OrderCombinationBroker = "broker"
)

// OrderCombinationLeg is [canaryrpc.OrderCombinationLeg].
type OrderCombinationLeg = canaryrpc.OrderCombinationLeg
