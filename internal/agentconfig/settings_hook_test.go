// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package agentconfig

import (
	"slices"
	"testing"

	"github.com/osauer/canary/v5/internal/agentguard"
	"github.com/osauer/canary/v5/internal/rpc"
)

// The compiled hook reads collection-class keys directly from rpc.SettingsKeys
// (internal-docs/design/strategy-register.md, "Settings: classes the daemon
// enforces"). Verify the exported set stays exact and allows plain assignments
// while blocking non-collection settings.
func TestHookCollectionKeysMatchRegistry(t *testing.T) {
	hook := agentguard.CollectionSettingKeys()
	var registry []string
	for _, spec := range rpc.SettingsKeys() {
		if spec.Class == rpc.SettingsClassCollection {
			registry = append(registry, spec.Key)
		}
	}
	slices.Sort(registry)
	if !slices.Equal(hook, registry) {
		t.Fatalf("hook collection keys %v, registry collection class %v", hook, registry)
	}
	for _, k := range registry {
		dec := agentguard.InspectCommand("canary settings set "+k+"=SPX,QQQ", nil)
		if !dec.Allow {
			t.Fatalf("collection setting %q was blocked: %s", k, dec.Reason)
		}
	}
}
