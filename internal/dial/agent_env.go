// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package dial

import "slices"

// agentScopeKeys are the variables that decide which config, state, log and
// socket a daemon uses. They are the agent's scope: the agent runs one
// daemon, for the scope that installed it, and a starter in another scope
// gets the direct start and leaves the agent alone.
var agentScopeKeys = []string{"XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR", "CANARY_CONFIG", "CANARY_LOG", "CANARY_SPX_MEMBERS_AUTO_REFRESH"}

// agentPassKeys are carried into the agent from the shell that installs it
// and are not part of the scope. launchd gives a job a bare environment, so
// without them a daemon behind a proxy would lose its feeds.
var agentPassKeys = []string{"HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY", "NO_PROXY", "https_proxy", "http_proxy", "all_proxy", "no_proxy", "TZ", "IBKR_PACKET_LOG_TEMPLATE"}

// DaemonStartEnvKeys are the variables a process must carry for a daemon it
// starts or restarts to land in the same scope and keep its feeds. A caller
// that builds a reduced environment for a helper that may restart the daemon
// passes these on: without a scope key the launchd agent counts as another
// configuration's and the daemon starts as a child of the calling app, and
// without a pass key the agent is rewritten without the proxy.
func DaemonStartEnvKeys() []string {
	return slices.Concat(agentScopeKeys, agentPassKeys)
}
