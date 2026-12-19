// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package futu_test

import (
	"context"
	"fmt"
	"time"

	"github.com/osauer/canary/v4/pkg/futu"
	"github.com/osauer/canary/v4/pkg/futu/futusim"
)

// A connector reads the synthetic OpenD over the real wire, as it reads a
// real one: handshake, global state, then the pinned account.
func Example() {
	srv, err := futusim.Listen(futusim.Options{})
	if err != nil {
		fmt.Println(err)
		return
	}
	defer srv.Close()

	c := futu.NewConnector(futu.Config{Addr: srv.Addr(), Account: 1000001, ClientVersion: 333})
	c.Start(context.Background())
	defer c.Stop()
	for deadline := time.Now().Add(10 * time.Second); !c.IsReady() && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	fmt.Println("ready:", c.IsReady())
	// Output: ready: true
}
