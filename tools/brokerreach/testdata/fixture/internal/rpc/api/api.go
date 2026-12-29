// Package api is a synthetic stand-in for Canary's method declarations.
package api

// Method names one daemon method.
type Method[P, R any] struct{ Name string }

// Define declares a method.
func Define[P, R any](name string) Method[P, R] { return Method[P, R]{name} }

// The fixture's methods.
var (
	Clean    = Define[struct{}, int]("clean")
	Direct   = Define[struct{}, int]("direct")
	Callback = Define[struct{}, int]("callback")
	Seamed   = Define[struct{}, int]("seamed")
	Order    = Define[struct{}, int]("order")
	Lookup   = Define[struct{}, int]("lookup")
	Send     = Define[struct{}, int]("send")

	RunRead    = Define[struct{}, int]("run.read")
	RunClean   = Define[struct{}, int]("run.clean")
	RelayRead  = Define[struct{}, int]("relay.read")
	RelayClean = Define[struct{}, int]("relay.clean")
	Hook       = Define[struct{}, int]("hook")
	Later      = Define[struct{}, int]("later")
	Flush      = Define[struct{}, int]("flush")
	Nested     = Define[struct{}, int]("nested")
)
