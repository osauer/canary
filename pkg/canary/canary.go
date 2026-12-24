// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package canary

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/dial"
	"github.com/osauer/canary/v5/internal/mcp"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/pkg/canaryrpc"
)

// Options configures a Client. The zero value selects the canonical socket
// and never starts a daemon.
type Options struct {
	// SocketPath is the daemon's Unix socket. Empty selects the canonical
	// path, which honours CANARY_SOCKET.
	SocketPath string
	// Executable is the canary binary whose daemon is started when the
	// socket is absent. Empty disables that start; Call, Subscribe and
	// Version then report ErrDaemonUnavailable until a daemon serves the
	// socket.
	Executable string
}

// Client executes catalogue tools and display subscriptions against one
// daemon socket. It is safe for concurrent use and needs no Close.
type Client struct {
	socket     string
	executable string
	spawn      chan struct{}
}

// New returns a Client for o. It performs no I/O.
func New(o Options) *Client {
	socket := strings.TrimSpace(o.SocketPath)
	if socket == "" {
		socket = dial.DefaultSocketPath()
	}
	return &Client{socket: socket, executable: strings.TrimSpace(o.Executable), spawn: make(chan struct{}, 1)}
}

// SocketPath reports the daemon socket the Client dials.
func (c *Client) SocketPath() string { return c.socket }

// Call executes the catalogue tool name with JSON args and returns the tool's
// JSON result. A read tool passes on what the daemon sent, so the result may
// carry fields newer than this build: decode the fields you use and ignore
// the rest. Open orders reach a program with those fields too, where canary
// mcp keeps to this build's types; broker free text is withheld from both.
// Empty args mean an empty object. The call ends at ctx's deadline or at the
// tool's catalogue budget, whichever comes first, and such an end reports
// context.DeadlineExceeded. A failure the daemon reported is an *Error.
func (c *Client) Call(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
	tool, ok := mcp.Lookup(name)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrUnknownTool, name)
	}
	if len(bytes.TrimSpace(args)) == 0 {
		args = json.RawMessage(`{}`)
	}
	if budget := mcp.ToolCallTimeout(name, args); budget > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, budget)
		defer cancel()
	}
	conn, err := c.connect(ctx)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	defer conn.Close()
	handler := tool.Handler
	if tool.Program != nil {
		handler = tool.Program
	}
	out, err := handler(ctx, conn, args)
	if err != nil {
		return nil, failure(ctx, name, err)
	}
	return out, nil
}

// Subscribe streams display snapshots until ctx ends, the daemon closes the
// stream, or onFrame returns an error. Each frame holds one snapshot's JSON,
// byte for byte what canary market --watch prints per line. Subscribe
// returns nil when the daemon ends the stream, ctx.Err() when ctx ends,
// onFrame's error unchanged, and an *Error when the daemon refuses the
// subscription. The daemon serves at most four display readers.
func (c *Client) Subscribe(ctx context.Context, onFrame func(json.RawMessage) error) error {
	if onFrame == nil {
		return errors.New("canary: Subscribe needs an onFrame callback")
	}
	conn, err := c.connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	return daemonError(conn.Stream(ctx, rpc.MethodDisplaySubscribe, nil, onFrame))
}

// Version returns the running daemon's stamped version.
func (c *Client) Version(ctx context.Context) (string, error) {
	conn, err := c.connect(ctx)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	version, err := conn.DaemonVersion(ctx)
	return version, daemonError(err)
}

// connect opens one daemon connection, starting the daemon from the
// configured executable when the socket is absent. Starts are serialised so
// that later callers wait for the first attempt and then find the socket
// instead of racing to spawn a second daemon.
func (c *Client) connect(ctx context.Context) (*dial.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	conn, err := dial.Connect(c.socket)
	if err == nil {
		return conn, nil
	}
	if !errors.Is(err, dial.ErrSocketMissing) {
		return nil, err
	}
	if c.executable == "" {
		return nil, fmt.Errorf("%w: no daemon serves %s", ErrDaemonUnavailable, dial.DisplayPath(c.socket))
	}
	select {
	case c.spawn <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-c.spawn }()
	if conn, err := dial.Connect(c.socket); err == nil {
		return conn, nil
	}
	conn, err = dial.AutospawnAndConnectContextFromExecutable(ctx, c.socket, c.executable)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrDaemonUnavailable, err)
	}
	return conn, nil
}

// Error is a failure the daemon reported. Code is one of the Code constants.
type Error struct {
	// Code classifies the failure.
	Code string
	// Message is the daemon's explanation.
	Message string
	// Reason says why within Code: for a refused order the code of its first
	// blocker, or a reason of its own such as preview_token_expired. Empty
	// when Code says it all, or when the daemon is older than v5.
	Reason string
	// Blockers are the gates that refused, first the one Message reports.
	Blockers []canaryrpc.TradingBlocker
}

// Error renders the code and message.
func (e *Error) Error() string { return e.Code + ": " + e.Message }

// ErrUnknownTool reports a tool name outside the catalogue.
var ErrUnknownTool = errors.New("canary: unknown tool")

// ErrDaemonUnavailable reports that no daemon serves the socket and none
// could be started.
var ErrDaemonUnavailable = errors.New("canary: daemon unavailable")

// Daemon failure codes carried by Error.Code.
const (
	// CodeUnknownMethod means the daemon does not serve the requested method.
	CodeUnknownMethod = "unknown_method"
	// CodeBadRequest means the daemon rejected the arguments.
	CodeBadRequest = "bad_request"
	// CodeGatewayUnavailable means the broker gateway is not connected.
	CodeGatewayUnavailable = "gateway_unavailable"
	// CodeSymbolInactive means the requested instrument is not active or the
	// broker has no definition for it.
	CodeSymbolInactive = "symbol_inactive"
	// CodeTimeout means the daemon gave up waiting on the broker.
	CodeTimeout = "timeout"
	// CodeTradingDisabled means a broker write was refused; Error.Reason and
	// Error.Blockers say by what. A daemon built without trading refuses them
	// all, with the reason trading_disabled.
	CodeTradingDisabled = "trading_disabled"
	// CodeInternal means the daemon failed for a reason it does not classify.
	CodeInternal = "internal"
	// CodeRegimeUnavailable means no validated regime snapshot exists.
	CodeRegimeUnavailable = "regime_unavailable"
)

// daemonError converts a daemon-reported failure into *Error and leaves
// every other error, including nil, unchanged.
func daemonError(err error) error {
	if reported, ok := errors.AsType[*rpc.Error](err); ok {
		return reportedError(reported)
	}
	return err
}

func reportedError(e *rpc.Error) *Error {
	return &Error{Code: e.Code, Message: e.Message, Reason: e.Reason, Blockers: e.Blockers}
}

// failure names the tool on a Call error. A socket deadline mirrors ctx, so
// when ctx has ended the bound is reported rather than the transport error.
// The socket timer and ctx's timer are separate: the read can time out a
// moment before ctx reports it, so a socket timeout at or past ctx's deadline
// is that deadline.
func failure(ctx context.Context, name string, err error) error {
	if reported, ok := errors.AsType[*rpc.Error](err); ok {
		return fmt.Errorf("%s: %w", name, reportedError(reported))
	}
	ctxErr := ctx.Err()
	if deadline, ok := ctx.Deadline(); ctxErr == nil && ok && !time.Now().Before(deadline) && errors.Is(err, os.ErrDeadlineExceeded) {
		ctxErr = context.DeadlineExceeded
	}
	if ctxErr != nil && !errors.Is(err, ctxErr) {
		return fmt.Errorf("%s: %w: %v", name, ctxErr, err)
	}
	return fmt.Errorf("%s: %w", name, err)
}

// Tool describes one catalogue entry as canary mcp advertises it.
type Tool struct {
	// Name is the tool name Call accepts.
	Name string
	// Title is the short human title.
	Title string
	// Description is the model-facing description.
	Description string
	// InputSchema is the JSON Schema for Call's args.
	InputSchema json.RawMessage
	// ReadOnly reports the catalogue's read-only hint. Every data-reading
	// catalogue tool is read-only. Three are not, so MCP hosts ask for
	// confirmation: canary_reporting_setup opens the local browser setup
	// window, canary_staging_order stages one order untransmitted in TWS for
	// the user to transmit there, and canary_staging switches staging on or
	// off. A program that must only read checks this field.
	ReadOnly bool
	// Methods lists the daemon methods the tool may invoke.
	Methods []string
}

// Tools returns the full catalogue in catalogue order. The result is a copy.
func Tools() []Tool {
	tools := make([]Tool, 0, len(mcp.Tools))
	for _, t := range mcp.Tools {
		tools = append(tools, describe(t))
	}
	return tools
}

// Lookup returns the catalogue entry for name.
func Lookup(name string) (Tool, bool) {
	t, ok := mcp.Lookup(name)
	if !ok {
		return Tool{}, false
	}
	return describe(t), true
}

func describe(t mcp.Tool) Tool {
	return Tool{
		Name:        t.Name,
		Title:       t.Title,
		Description: t.Description,
		InputSchema: slices.Clone(t.JSONSchema),
		ReadOnly:    t.ReadOnlyHint == nil || *t.ReadOnlyHint,
		Methods:     slices.Clone(t.RPCMethods),
	}
}
