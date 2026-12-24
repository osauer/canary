// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
)

const paperOrderMode = "paper"

// PaperOrderGate names the paper account and the connection that a paper
// method may write to. Mode must be "paper", Account must name a concrete DU
// account, ClientID must be positive, and Endpoint or Host and Port must
// identify the configured connection.
//
// The gate alone proves nothing about the login, so every paper method also
// checks the account list the broker sent on the connected session, once on
// entry and again immediately before the first byte. It refuses, with
// [SendDispositionDefinitelyUnsent], unless that list has arrived in this
// session, names at least one account, names only DU accounts and includes
// Account. A login that lists any other code is refused, an advisor's DF
// account among them. An order is sent for Account: a single order may leave
// its own account empty, and an order that names another account is refused. A
// cancel carries no account, so the list is its only proof.
//
// The proof rests on the form of the account codes: this client reads no other
// paper or live marker from TWS. It does not show that the account may trade,
// and a passed gate is neither authorization to submit or cancel nor a broker
// acknowledgement. Callers remain responsible for preview, policy, freeze,
// journaling, and reconciliation controls.
type PaperOrderGate struct {
	Mode    string // Mode must equal "paper", ignoring case and surrounding space.
	Account string // Account must be a non-aggregate account whose name starts with DU.

	// Endpoint may contain host:port. When it parses successfully, it takes
	// precedence over Host and Port during validation.
	Endpoint string
	Host     string // Host is required when Endpoint does not supply one.
	Port     int    // Port is required when Endpoint does not supply one; zero means absent.
	ClientID int    // ClientID must be positive and match a nonzero configured client ID.
}

// validateSession checks the gate against the connection and the account list
// of its session epoch.
func (g PaperOrderGate) validateSession(c *Connection, epoch uint64) error {
	if err := g.validateConnection(c); err != nil {
		return err
	}
	return c.checkPaperLogin(g.Account, epoch)
}

// wireGuard repeats the account-list check under the transport lock, ahead of
// next, so a login that changed while the send waited is refused.
func (g PaperOrderGate) wireGuard(c *Connection, epoch uint64, next func() error) func() error {
	return func() error {
		if err := c.checkPaperLogin(g.Account, epoch); err != nil {
			return err
		}
		if next != nil {
			return next()
		}
		return nil
	}
}

// bindAccount makes order an order of the gate's account.
func (g PaperOrderGate) bindAccount(order *IBKROrder) error {
	account := strings.TrimSpace(g.Account)
	if named := strings.TrimSpace(order.Account); named != "" && !strings.EqualFold(named, account) {
		return fmt.Errorf("paper order gate: the order names another account")
	}
	order.Account = account
	return nil
}

// checkPaperLogin reports whether the broker's account list for the session
// epoch proves a paper login that holds account.
func (c *Connection) checkPaperLogin(account string, epoch uint64) error {
	c.accountMu.RLock()
	defer c.accountMu.RUnlock()
	if c.accountsEpoch.Load() != epoch || c.brokerSessionEpoch.Load() != epoch {
		return fmt.Errorf("paper order gate: the broker has not listed this session's accounts")
	}
	if len(c.managedAccounts) == 0 {
		return fmt.Errorf("paper order gate: the broker listed no account for this session")
	}
	if c.managedAccountsOpaque || slices.ContainsFunc(c.managedAccounts, func(managed string) bool { return !paperAccount(managed) }) {
		return fmt.Errorf("paper order gate: the login holds an account that is not a DU paper account")
	}
	if !slices.ContainsFunc(c.managedAccounts, func(managed string) bool { return strings.EqualFold(managed, strings.TrimSpace(account)) }) {
		return fmt.Errorf("paper order gate: the login does not hold the gate's account")
	}
	return nil
}

// validateConnection checks the gate against the configured coordinates only;
// a write needs validateSession.
func (g PaperOrderGate) validateConnection(c *Connection) error {
	if err := g.validate(); err != nil {
		return err
	}
	if c == nil {
		return fmt.Errorf("paper order gate: connection is nil")
	}
	if strings.TrimSpace(c.config.Account) != "" &&
		!strings.EqualFold(strings.TrimSpace(c.config.Account), strings.TrimSpace(g.Account)) {
		return fmt.Errorf("paper order gate account %q does not match connection account %q", g.Account, c.config.Account)
	}
	// Endpoint takes precedence over Host and Port, as validate() reads it;
	// an endpoint-only gate must be checked against the connection too.
	host, port := g.endpointParts()
	host = strings.TrimSpace(host)
	if host == "" {
		host = strings.TrimSpace(c.config.Host)
	}
	if port == 0 {
		port = c.config.Port
	}
	if strings.TrimSpace(c.config.Host) != "" && !strings.EqualFold(strings.TrimSpace(c.config.Host), host) {
		return fmt.Errorf("paper order gate host %q does not match connection host %q", host, c.config.Host)
	}
	if c.config.Port != 0 && port != c.config.Port {
		return fmt.Errorf("paper order gate port %d does not match connection port %d", port, c.config.Port)
	}
	if c.config.ClientID != 0 && g.ClientID != c.config.ClientID {
		return fmt.Errorf("paper order gate client ID %d does not match connection client ID %d", g.ClientID, c.config.ClientID)
	}
	return nil
}

func (g PaperOrderGate) validate() error {
	if !strings.EqualFold(strings.TrimSpace(g.Mode), paperOrderMode) {
		return fmt.Errorf("paper order gate requires mode=paper")
	}
	account := strings.TrimSpace(g.Account)
	if account == "" {
		return fmt.Errorf("paper order gate requires account")
	}
	if strings.EqualFold(account, "All") {
		return fmt.Errorf("paper order gate rejects aggregate account All")
	}
	host, port := g.endpointParts()
	if host == "" {
		return fmt.Errorf("paper order gate requires endpoint host")
	}
	if port == 0 {
		return fmt.Errorf("paper order gate requires endpoint port")
	}
	if g.ClientID <= 0 {
		return fmt.Errorf("paper order gate requires positive client ID")
	}
	if !paperAccount(account) {
		return fmt.Errorf("paper order gate requires a concrete DU paper account")
	}
	return nil
}

func (g PaperOrderGate) endpointParts() (string, int) {
	host := strings.TrimSpace(g.Host)
	port := g.Port
	endpoint := strings.TrimSpace(g.Endpoint)
	if endpoint == "" {
		return host, port
	}
	if h, p, err := net.SplitHostPort(endpoint); err == nil {
		host = h
		if parsed, parseErr := strconv.Atoi(p); parseErr == nil {
			port = parsed
		}
		return host, port
	}
	if host == "" {
		host = endpoint
	}
	return host, port
}

func paperAccount(account string) bool {
	return strings.HasPrefix(strings.ToUpper(strings.TrimSpace(account)), "DU")
}
