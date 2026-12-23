// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"reflect"
	"testing"
)

// serverTestSeamsMaxFields is a shrink-only ratchet on the number of test-only
// hook fields compiled into production Server. Lower this ceiling whenever a
// seam is replaced by constructor-injected collaborator interfaces; never raise it.
const serverTestSeamsMaxFields = 81

func TestServerTestSeamsRatchet(t *testing.T) {
	t.Parallel()
	got := reflect.TypeFor[serverTestSeams]().NumField()
	if got > serverTestSeamsMaxFields {
		t.Fatalf("serverTestSeams has %d fields (ceiling %d): inject a narrow collaborator interface instead of adding a production hook field", got, serverTestSeamsMaxFields)
	}
}
