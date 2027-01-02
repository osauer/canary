// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html/template"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
)

const (
	publicBaseURL = "https://osauer.dev/canary/"
	// hubOutput is the handbook index. The static site root is site/, so the
	// public /canary/docs/ prefix lands at site/docs/ in the virtual output tree.
	hubOutput = "site/docs/index.html"
	hubHref   = "docs/"
)

// pageStatus separates pages that render from pages that are only announced on
// the handbook index. A planned page has no HTML output and never reaches the
// sitemap, so nothing thin is ever indexed.
type pageStatus string

const (
	statusPublished pageStatus = "published"
	statusPlanned   pageStatus = "planned"
)

type sectionSpec struct {
	Slug  string
	Title string
	Blurb string
}

// sections run from "get it running" to "how it is built". Order is the
// reading order on the handbook index.
var sections = []sectionSpec{
	{
		Slug:  "start",
		Title: "Start",
		Blurb: "Install Canary, point it at a gateway and an MCP host, and confirm the desk is live.",
	},
	{
		Slug:  "operate",
		Title: "Operate",
		Blurb: "The daily loop: briefs, agent sessions, the paired app, order previews, protection, and reconciliation.",
	},
	{
		Slug:  "understand",
		Title: "Understand",
		Blurb: "What the numbers measure, when they can be trusted, and who sets the limits they are measured against.",
	},
	{
		Slug:  "reference",
		Title: "Reference",
		Blurb: "Command, tool, and configuration lookups. Most of this is generated from the code it documents.",
	},
	{
		Slug:  "internals",
		Title: "Under the hood",
		Blurb: "For readers who want the design: processes, typed contracts, storage, the wire protocol, and packaging.",
	},
}

type pageSpec struct {
	// Source is the Markdown authority. Empty for planned pages.
	Source string
	// Draft points at the repository stub that holds the scope of a planned
	// page. It is never rendered and never served. Page is where that draft
	// will publish once written; published pages derive it from Source.
	Draft string
	Page  string
	// Section keys into sections; NavTitle and Summary drive the handbook index
	// and the navigation tree. NavTitle normally equals the page's H1. The
	// Reference section is the deliberate exception: its nav labels drop the
	// word "reference" because the section heading right above them already
	// says it, while each H1 keeps it because a page title has to stand alone
	// in a browser tab and a search result.
	Section  string
	NavTitle string
	Summary  string
	// Description is the meta description of the rendered page.
	Description string
	Layout      string
	Status      pageStatus
	// Legacy lists paths that used to serve this page. Each one is rendered as
	// a redirect stub so old links and search results keep working.
	Legacy []string
}

func (p pageSpec) planned() bool { return p.Status == statusPlanned }

// output is the published HTML path in the virtual site/ tree. Markdown in
// docs/<section>/<page>.md publishes to site/docs/<section>/<page>.html.
// Planned pages declare Page directly because they have no source yet.
func (p pageSpec) output() string {
	if p.planned() {
		return p.Page
	}
	return "site/" + strings.TrimSuffix(p.Source, ".md") + ".html"
}

var pages = []pageSpec{
	// ---- Start -------------------------------------------------------------
	{
		Source:      "docs/start/install.md",
		Section:     "start",
		NavTitle:    "Install and first run",
		Summary:     "Prerequisites, the install paths, and the first commands that prove the gateway is reachable.",
		Description: "What has to be running before Canary connects, which install path to choose on macOS or Linux, how to read the status health check, and where the binary, config, state, and logs are written.",
		Status:      statusPublished,
	},
	{
		Source:      "docs/start/hosts.md",
		Section:     "start",
		NavTitle:    "Connect an MCP host",
		Summary:     "Wiring Claude Desktop, Claude Code, Cursor, and Zed to the local server, and checking the connection.",
		Description: "Connect Interactive Brokers (IBKR) via IB Gateway or TWS to Claude Desktop, Claude Code, Gemini CLI, Cursor, Zed, or any stdio MCP host with Canary or npx @osauer/ibkr-mcp (@osauer/canary-mcp).",
		Status:      statusPublished,
		Legacy: []string{
			"site/interactive-brokers-mcp-server/index.html",
			"site/claude-desktop-interactive-brokers/index.html",
			"site/connect-claude-to-ibkr/index.html",
			"site/ibkr-mcp/index.html",
			"site/read-only-mcp-server/index.html",
			"site/best-ibkr-mcp-server-claude-code/index.html",
		},
	},
	{
		Source:      "docs/start/comparison.md",
		Section:     "start",
		NavTitle:    "Canary vs IBKR's official MCP connector",
		Summary:     "Row-by-row comparison of Canary, IBKR's hosted MCP connector (including Autonomous Trading), and community wrappers.",
		Description: "Side-by-side comparison of Canary, Interactive Brokers' official hosted MCP connector (Review & Approve and Autonomous Trading), and open-source TWS wrappers.",
		Status:      statusPublished,
		Legacy:      []string{"site/canary-vs-ibkr-mcp-connector/index.html"},
	},
	{
		Source:      "docs/start/your-llm.md",
		Section:     "start",
		NavTitle:    "Connect the LLM you already use",
		Summary:     "Connect an Interactive Brokers account to Claude, Cursor or another MCP host, and where the data goes.",
		Description: "How to connect an Interactive Brokers account to the LLM you already use: Claude Desktop, Claude Code, Cursor, Zed or another MCP host, where your account data goes, and what to ask.",
		Status:      statusPublished,
	},
	{
		Source:      "docs/start/agentic-trading.md",
		Section:     "start",
		NavTitle:    "Agentic trading",
		Summary:     "What an AI agent can do on an Interactive Brokers account, and what it takes to send an order.",
		Description: "How to connect an AI agent to an Interactive Brokers account with Canary, what the agent can read and watch, and why every order stays your decision.",
		Status:      statusPublished,
	},
	{
		Source:      "docs/start/first-session.md",
		Section:     "start",
		NavTitle:    "Your first session",
		Summary:     "A guided half hour: read the account, run the brief, inspect the rulebook, and interpret what comes back.",
		Description: "A seven-step walkthrough of a first Canary session: gateway health, account, positions, the daily brief, rulebook and policy reads, named-symbol technicals, and the same reads through an agent.",
		Status:      statusPublished,
		Legacy:      []string{"site/portfolio-review-with-claude-ibkr/index.html"},
	},
	{
		Source:      "docs/start/ibkr-hong-kong-singapore.md",
		Section:     "start",
		NavTitle:    "Hong Kong and Singapore accounts",
		Summary:     "The same gateway steps, base currency in HKD, SGD or yen, the Asian exchange calendars, and when to run the brief.",
		Description: "What is different when an Interactive Brokers account sits in Hong Kong, Singapore, Japan or Australia: identical IB Gateway steps, how HKD, SGD and yen figures render, the SEHK, SGX, Tokyo, ASX and Stock Connect calendars, and the brief's session at an Asian morning.",
		Status:      statusPublished,
	},
	{
		Source:      "docs/start/moomoo-opend.md",
		Section:     "start",
		NavTitle:    "Moomoo and Futu (experimental)",
		Summary:     "Read a moomoo or Futu account through OpenD: set-up, what you get, what you don't, and how far it has been tested.",
		Description: "Experimental read-only support for moomoo and Futu accounts through OpenD: how to set it up, what Canary shows and leaves out, and how far each part has been tested.",
		Status:      statusPublished,
	},
	{
		Source:      "docs/start/updating.md",
		Section:     "start",
		NavTitle:    "Updating",
		Summary:     "Update the binary, the Desktop extension, S&P 500 membership, calendars, and local process state.",
		Description: "How to update the Canary binary, Desktop extension, S&P 500 membership, calendars, and local process state.",
		Status:      statusPublished,
		Legacy:      []string{"site/guides/updating.html"},
	},
	{
		Source:      "docs/start/troubleshooting.md",
		Section:     "start",
		NavTitle:    "Troubleshooting",
		Summary:     "Gateway not reachable, stale quotes, a daemon that will not start, and the logs that answer each one.",
		Description: "Symptom-first fixes for Canary: gateway discovery and handshake errors, a daemon that will not start, delayed or frozen quotes, breadth and gamma states, MCP host wiring, and where the logs live.",
		Status:      statusPublished,
	},

	// ---- Operate -----------------------------------------------------------
	{
		Source:      "docs/operate/daily-desk.md",
		Section:     "operate",
		NavTitle:    "The daily desk",
		Summary:     "A working routine from the morning brief through discipline and protection to the after-close read.",
		Description: "The recurring Canary trading-day loop in time order: which command to run before the open, how to read the brief's row statuses, what to leave watching during the session, and which checks the daemon already absorbs.",
		Status:      statusPublished,
	},
	{
		Source:      "docs/operate/agents.md",
		Section:     "operate",
		NavTitle:    "Working with agents",
		Summary:     "Workflows, limits, and worked examples for driving Canary from an MCP host.",
		Description: "Practical workflows, limits, and examples for using Canary through an MCP host.",
		Status:      statusPublished,
		Legacy:      []string{"site/guides/agentic-use.html"},
	},
	{
		Source:      "docs/operate/app.md",
		Section:     "operate",
		NavTitle:    "The paired app",
		Summary:     "Running canary app, pairing a phone, the event stream, and opt-in push notifications.",
		Description: "How the canary app process serves the paired PWA, owns pairing, streams events, and sends opt-in push notifications.",
		Status:      statusPublished,
	},
	{
		Source:      "docs/operate/alerts.md",
		Section:     "operate",
		NavTitle:    "Alerts and notifications",
		Summary:     "What raises an alert, where it is delivered, how delivery is proven, and how to tune the noise down.",
		Description: "The nine daemon producers that can raise a Canary alert, the single paired-app inbox they share, the three notification modes and the per-source delivery gate, and what a push-service acceptance does and does not prove.",
		Status:      statusPublished,
	},
	{
		Source:      "docs/operate/orders.md",
		Section:     "operate",
		NavTitle:    "Constrained orders and the trading build",
		Summary:     "What the standard build can stage but not send, how orders are gated, and the separate opt-in trading build.",
		Description: "Canary sends only orders you authorise: what the standard build can stage but not send, and how the separate experimental trading build is configured.",
		Status:      statusPublished,
	},
	{
		Source:      "docs/operate/protection.md",
		Section:     "operate",
		NavTitle:    "Protection and risk reduction",
		Summary:     "Trailing-stop and risk-reduction proposals, per-row blockers, and how a proposal becomes an order.",
		Description: "How Canary generates protection proposals, why a row blocks, and how to fix a protective stop that no longer matches its position.",
		Status:      statusPublished,
	},
	{
		Source:      "docs/operate/cash.md",
		Section:     "operate",
		NavTitle:    "Cash management",
		Summary:     "The cash sweep and currency leveling: their own policy section, their own authority, and how each order is bounded.",
		Description: "How Canary's cash sweep buys same-currency bills with idle cash and how currency leveling repays a borrowed currency, under the policy's own [cash] section and authority.",
		Status:      statusPublished,
	},
	{
		Source:      "docs/operate/cash-ledger.md",
		Section:     "operate",
		NavTitle:    "Settlement evidence for the cash sweep",
		Summary:     "Why a currency in the cash sweep reads settlement_unknown, which sources prove its settled cash, and how to clear it.",
		Description: "How Canary proves settled cash per currency for the cash sweep: the TWS settlement schedule, the optional IBKR Web API ledger, the Flex baseline estimate, and the other holds on a bill order.",
		Status:      statusPublished,
	},
	{
		Source:      "docs/operate/reconciliation.md",
		Section:     "operate",
		NavTitle:    "Reconciliation",
		Summary:     "Matching broker statement flows against the declared capital ledger, and handling the lines that will not match.",
		Description: "How canary recon matches IBKR Flex statement flows against declared capital events, how to read each exception category, and which parts of the loop run without a person.",
		Status:      statusPublished,
	},

	// ---- Understand --------------------------------------------------------
	{
		Source:      "docs/understand/concepts.md",
		Section:     "understand",
		NavTitle:    "Concepts",
		Summary:     "Calendars, regime, stress, market events, protective stops, gamma, and breadth in one mental model.",
		Description: "What the load-bearing market, portfolio, and data-quality context surfaces measure, and how to read them without mis-acting on the output.",
		Layout:      "architecture",
		Status:      statusPublished,
		Legacy:      []string{"site/concepts.html"},
	},
	{
		Source:      "docs/understand/edge.md",
		Section:     "understand",
		NavTitle:    "Canary Edge",
		Summary:     "Broker-truth account P/L, fixed-horizon decision price impact, option actuals, and the coverage that bounds every result.",
		Description: "How Canary Edge reconstructs IBKR portfolio history, calculates account P/L and stock or ETF decision price impact, reports option actuals, and fails closed when evidence is incomplete.",
		Layout:      "architecture",
		Status:      statusPublished,
	},
	{
		Source:      "docs/understand/sensors.md",
		Section:     "understand",
		NavTitle:    "Sensors",
		Summary:     "How each measurement establishes authority and freshness, and how a gap fails closed instead of guessing.",
		Description: "How Canary Gamma, Regime, Stress, Rulebook, and market-event sensors establish authority, freshness, last-good context, and fail-closed data quality.",
		Layout:      "architecture",
		Status:      statusPublished,
		Legacy:      []string{"site/sensors.html"},
	},
	{
		Source:      "docs/understand/policy.md",
		Section:     "understand",
		NavTitle:    "Trading policy",
		Summary:     "Who decides the risk boundaries, what the daemon evaluates, and what never becomes submit authority.",
		Description: "Who decides trading policy in Canary, what the daemon does today, how controls change, and what remains an explicit human decision.",
		Layout:      "architecture",
		Status:      statusPublished,
		Legacy:      []string{"site/policies.html"},
	},
	{
		Source:      "docs/understand/rulebook.md",
		Section:     "understand",
		NavTitle:    "The rulebook",
		Summary:     "The advisory rules, what each one is protecting against, and how a breach is reported.",
		Description: "What each advisory rulebook check protects against, why a rule that cannot get clean data never passes, and why a clean run is not permission to trade.",
		Layout:      "architecture",
		Status:      statusPublished,
	},
	{
		Source:      "docs/understand/risk-policy.md",
		Section:     "understand",
		NavTitle:    "Writing a risk policy",
		Summary:     "Turning a personal risk mandate into the policy file: limits, drawdown ladder, overrides, and review.",
		Description: "How to write the Canary personal risk policy file: where it lives, what each section governs, what the schema refuses, and how a revision becomes effective.",
		Status:      statusPublished,
	},
	{
		Source:      "docs/understand/market-data.md",
		Section:     "understand",
		NavTitle:    "Market data and entitlements",
		Summary:     "Which subscriptions produce real-time data, what delayed and frozen mean, and how freshness is reported.",
		Description: "How market data reaches Canary through your own TWS or IB Gateway session, what each data type supports, which surfaces need which entitlement, and what works with none.",
		Layout:      "architecture",
		Status:      statusPublished,
	},
	{
		Source:      "docs/understand/glossary.md",
		Section:     "understand",
		NavTitle:    "Glossary",
		Summary:     "One place for the terms the other pages assume: NLV, R-multiple, zero gamma, last-good, fingerprint.",
		Description: "Alphabetical definitions of the broker, risk, options, market-state, and system terms the Canary handbook uses, each linked to the page that owns it.",
		Status:      statusPublished,
	},

	// ---- Reference ---------------------------------------------------------
	{
		Source:      "docs/reference/cli.md",
		Section:     "reference",
		NavTitle:    "CLI",
		Summary:     "Every Canary subcommand with its flags and usage, generated from the command registry in the binary.",
		Description: "Generated reference for every Canary subcommand, with its usage line, flags, subcommands, guard class, and MCP counterpart.",
		Status:      statusPublished,
	},
	{
		Source:      "docs/reference/mcp-tools.md",
		Section:     "reference",
		NavTitle:    "MCP tools",
		Summary:     "Every tool exposed by canary mcp, with parameters and invocation guidance. Generated from the registry.",
		Description: "Generated reference for every tool exposed by canary mcp, including parameters and invocation guidance.",
		Status:      statusPublished,
		Legacy:      []string{"site/reference/mcp-tools.html"},
	},
	{
		Source:      "docs/reference/config.md",
		Section:     "reference",
		NavTitle:    "Configuration",
		Summary:     "TOML configuration, policy files, runtime platform settings, and environment variables.",
		Description: "Generated reference for Canary TOML configuration, policy files, runtime platform settings, and environment variables.",
		Status:      statusPublished,
		Legacy:      []string{"site/reference/config.html"},
	},
	{
		Source:      "docs/reference/edge-flex.md",
		Section:     "reference",
		NavTitle:    "Reporting Flex query",
		Summary:     "The exact shared Flex sections and fields Canary validates, generated from the parser manifest.",
		Description: "Generated reference for the canonical IBKR Activity Flex Query shared by reconciliation, statement-derived equity, and Canary Edge.",
		Status:      statusPublished,
	},
	{
		Source:      "docs/reference/releases.md",
		Section:     "reference",
		NavTitle:    "Releases and support",
		Summary:     "Version scheme, what a release contains, how signatures are verified, and which versions are supported.",
		Description: "What each Canary release publishes, how the read-only and trading builds differ, how to verify a download against the maintainer's signing key, and how to report a security issue.",
		Status:      statusPublished,
	},

	// ---- Under the hood ----------------------------------------------------
	{
		Source:      "docs/internals/architecture.md",
		Section:     "internals",
		NavTitle:    "Architecture",
		Summary:     "Runtime processes, typed contracts, external data flows, state ownership, and deployment boundaries.",
		Description: "System architecture, protocols, external data flows, process boundaries, and local persistence for Canary.",
		Layout:      "architecture",
		Status:      statusPublished,
		Legacy:      []string{"site/architecture.html"},
	},
	{
		Source:      "docs/internals/storage.md",
		Section:     "internals",
		NavTitle:    "Storage",
		Summary:     "Why the daemon uses SQLite, how the data model follows from its job, and how state survives a restart.",
		Description: "How the Canary daemon preserves state and evidence with SQLite, why the model exists, how data moves, and where the design must evolve.",
		Layout:      "architecture",
		Status:      statusPublished,
		Legacy:      []string{"site/database.html"},
	},
	{
		Source:      "docs/internals/protocol.md",
		Section:     "internals",
		NavTitle:    "TWS wire protocol",
		Summary:     "Coverage and semantic fingerprints for the clean-room Go implementation of the TWS protocol.",
		Description: "Coverage and semantic fingerprints for the clean-room Go implementation of the Interactive Brokers TWS wire protocol.",
		Status:      statusPublished,
		Legacy:      []string{"site/reference/protocol.html"},
	},
	{
		Source:      "docs/internals/regime-dashboard.md",
		Section:     "internals",
		NavTitle:    "Regime dashboard contract",
		Summary:     "Source quality, cluster logic, lifecycle decisions, and the evidence required before policy changes ship.",
		Description: "Contract for the broad-market risk dashboard, source quality, cluster logic, lifecycle decisions, and policy evidence.",
		Status:      statusPublished,
		Legacy:      []string{"site/specs/risk-regime-dashboard.html"},
	},
	{
		Source:      "docs/internals/gamma-cache.md",
		Section:     "internals",
		NavTitle:    "Gamma cache persistence",
		Summary:     "Design and invalidation semantics for the daemon's persistent dealer zero-gamma cache.",
		Description: "Design and invalidation semantics for the daemon's persistent dealer zero-gamma cache.",
		Status:      statusPublished,
		Legacy:      []string{"site/design/gamma-zero-cache-persistence.html"},
	},
	{
		Source:      "docs/internals/display-stream.md",
		Section:     "internals",
		NavTitle:    "Continuous display stream",
		Summary:     "The frame contract of canary market --watch --json, the connector's lock order, and how the stream shuts down.",
		Description: "Contract of Canary's read-only display stream: frame and freshness rules, client and instrument limits, the connector's lock order, and subscription ownership and shutdown.",
		Status:      statusPublished,
	},
	{
		Source:      "docs/internals/go-client.md",
		Section:     "internals",
		NavTitle:    "Go TWS API & daemon client",
		Summary:     "Using pkg/ibkr, pkg/ibkr/twssim, pkg/canary, pkg/canaryrpc, and pkg/canarytest from Go programs.",
		Description: "Clean-room Go client for Interactive Brokers TWS/IB Gateway (pkg/ibkr), loopback simulator (pkg/ibkr/twssim), and local Canary daemon Unix-socket client (pkg/canary).",
		Status:      statusPublished,
		Legacy:      []string{"site/go-interactive-brokers-tws-api/index.html"},
	},
	{
		Source:      "docs/internals/packaging.md",
		Section:     "internals",
		NavTitle:    "Packaging and distribution",
		Summary:     "What each published artifact contains, how it is signed, and the boundary every channel ships with.",
		Description: "How Canary is packaged and distributed: the plugin, the Claude Desktop bundle, directory metadata, signing, and what each channel can and cannot do with orders.",
		Status:      statusPublished,
		Legacy:      []string{"site/guides/marketplace-readiness.html"},
	},
}

// navItems is the one definition of the generated site navigation. The
// generated pages render it directly.
var navItems = []struct{ Label, Href string }{
	{"Documentation", hubHref},
	{"MCP tools", "docs/reference/mcp-tools.html"},
	{"Remote access", "canary-remote/"},
	{"Feedback", "feedback/"},
	{"GitHub", "https://github.com/osauer/canary"},
}

type headingInfo struct {
	Level int
	ID    string
	Text  string
}

type templateData struct {
	Title           string
	FullTitle       string
	Description     string
	Canonical       string
	RootPrefix      string
	Layout          string
	GeneratorNotice template.HTML
	Nav             template.HTML
	SideNav         template.HTML
	Body            template.HTML
	JSONLD          template.JS
	SocialHead      template.HTML
	HubHref         string
	HomeHref        string
}

var documentTemplate = template.Must(template.New("document").Parse(`<!doctype html>
{{.GeneratorNotice}}
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>{{.FullTitle}}</title>
  <meta name="description" content="{{.Description}}">
  <link rel="canonical" href="{{.Canonical}}">
  <link rel="icon" type="image/png" href="{{.RootPrefix}}social/canary-icon.png">
{{.SocialHead}}
  <script type="application/ld+json">{{.JSONLD}}</script>
  <meta name="color-scheme" content="light dark">
  <script src="/assets/theme.js?v=20261206"></script>
  <link rel="stylesheet" href="{{.RootPrefix}}shared.css">
</head>
<body class="docpage layout-{{.Layout}}">
  <div class="topline"></div>
  <header class="wrap nav" aria-label="Primary">
    <a class="brand" href="{{.RootPrefix}}{{.HomeHref}}" aria-label="Canary home"><img src="{{.RootPrefix}}social/canary-icon.png" width="192" height="192" alt="">Canary</a>
{{.Nav}}  </header>
  <div class="wrap shell">
{{.SideNav}}    <main class="doc">
{{.Body}}    </main>
  </div>
  <footer>
    <div class="wrap"><a href="{{.RootPrefix}}{{.HomeHref}}">Canary</a><a href="{{.RootPrefix}}{{.HubHref}}">Documentation</a><a href="https://github.com/osauer/canary">GitHub</a><a href="https://github.com/osauer/canary/blob/main/PRIVACY.md">Privacy</a><a href="https://github.com/osauer/canary/blob/main/SECURITY.md">Security</a></div>
    <div class="wrap fineprint">Not financial advice. Canary is analysis software; nothing here is a recommendation to buy or sell any security.</div>
  </footer>
</body>
</html>
`))

// The notice is passed as data rather than written inline: html/template
// strips comments that appear in the template text itself.
var redirectTemplate = template.Must(template.New("redirect").Parse(`<!doctype html>
{{.Notice}}
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <meta name="robots" content="noindex">
  <meta http-equiv="refresh" content="0; url={{.Target}}">
  <link rel="canonical" href="{{.Canonical}}">
  <title>{{.Title}} | Canary</title>
</head>
<body>
  <p>This page has moved to <a href="{{.Target}}">{{.Title}}</a>.</p>
</body>
</html>
`))

type siteRenderer struct {
	root      string
	generated map[string]string
	tracked   map[string]bool
	markdown  goldmark.Markdown
	// unresolved collects relative links that point at nothing tracked, so the
	// run can fail with the whole list rather than one at a time.
	unresolved []string
}

func newSiteRenderer(root string, tracked map[string]bool) (*siteRenderer, error) {
	generated := make(map[string]string, len(pages))
	for _, page := range pages {
		if page.planned() {
			continue
		}
		generated[filepath.ToSlash(page.Source)] = filepath.ToSlash(page.output())
	}
	return &siteRenderer{
		root:      root,
		generated: generated,
		tracked:   tracked,
		markdown:  newMarkdown(),
	}, nil
}

// newMarkdown is the one Markdown configuration of the site: pages render
// with it, and -anchors lists the heading ids it assigns.
func newMarkdown() goldmark.Markdown {
	return goldmark.New(
		goldmark.WithExtensions(extension.GFM),
		goldmark.WithParserOptions(parser.WithAutoHeadingID(), parser.WithAttribute()),
	)
}

// pageHeadingIDs returns the id of every heading of a Markdown page, in order,
// as the site renders them.
func pageHeadingIDs(source []byte) ([]string, error) {
	doc := newMarkdown().Parser().Parse(text.NewReader(source))
	var ids []string
	err := ast.Walk(doc, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		heading, ok := node.(*ast.Heading)
		if !entering || !ok {
			return ast.WalkContinue, nil
		}
		if id, ok := heading.AttributeString("id"); ok {
			if id, ok := id.([]byte); ok {
				ids = append(ids, string(id))
			}
		}
		return ast.WalkContinue, nil
	})
	return ids, err
}

func (r *siteRenderer) read(repoPath string) ([]byte, error) {
	return os.ReadFile(filepath.Join(r.root, filepath.FromSlash(repoPath)))
}

// htmlTitle adds the product and broker name to a page title when the title
// does not already name Interactive Brokers, IBKR, moomoo or Futu, so search
// crawlers do not index "Canary" as an unrelated word.
func htmlTitle(title string) string {
	lower := strings.ToLower(title)
	for _, broker := range []string{"interactive brokers", "ibkr", "moomoo", "futu"} {
		if strings.Contains(lower, broker) {
			return title + " | Canary"
		}
	}
	return title + " | Canary for IBKR"
}

// socialHeadHTML is a handbook page's link preview: what a chat app or social
// site shows when the page is shared.
func socialHeadHTML(_ pageSpec, title, description, canonical string) string {
	const image = "social/social-preview.png"
	esc := template.HTMLEscapeString
	fullTitle, description, imageURL := esc(htmlTitle(title)), esc(description), esc(publicBaseURL+image)
	var out strings.Builder
	fmt.Fprintf(&out, "  <meta property=\"og:type\" content=\"article\">\n")
	fmt.Fprintf(&out, "  <meta property=\"og:site_name\" content=\"Canary\">\n")
	fmt.Fprintf(&out, "  <meta property=\"og:locale\" content=\"en_GB\">\n")
	fmt.Fprintf(&out, "  <meta property=\"og:url\" content=\"%s\">\n", esc(canonical))
	fmt.Fprintf(&out, "  <meta property=\"og:title\" content=\"%s\">\n", fullTitle)
	fmt.Fprintf(&out, "  <meta property=\"og:description\" content=\"%s\">\n", description)
	fmt.Fprintf(&out, "  <meta property=\"og:image\" content=\"%s\">\n", imageURL)
	fmt.Fprintf(&out, "  <meta name=\"twitter:card\" content=\"summary_large_image\">\n")
	fmt.Fprintf(&out, "  <meta name=\"twitter:title\" content=\"%s\">\n", fullTitle)
	fmt.Fprintf(&out, "  <meta name=\"twitter:description\" content=\"%s\">\n", description)
	fmt.Fprintf(&out, "  <meta name=\"twitter:image\" content=\"%s\">", imageURL)
	return out.String()
}

// siteURL is the public URL of a repository output path. Directory indexes
// publish as the directory.
func siteURL(output string) string {
	rel := strings.TrimPrefix(filepath.ToSlash(output), "site/")
	return publicBaseURL + strings.TrimSuffix(rel, "index.html")
}

// navHTML renders the shared navigation for a page.
func navHTML(rootPrefix string) string {
	var out strings.Builder
	out.WriteString("    <nav class=\"nav-links\" aria-label=\"Site\">\n")
	for _, item := range navItems {
		href := item.Href
		if !strings.Contains(href, "://") {
			href = rootPrefix + href
		}
		fmt.Fprintf(&out, "      <a href=\"%s\">%s</a>\n", template.HTMLEscapeString(href), template.HTMLEscapeString(item.Label))
	}
	out.WriteString("    </nav>\n")
	return out.String()
}

func sectionSpecBySlug(slug string) sectionSpec {
	for _, s := range sections {
		if s.Slug == slug {
			return s
		}
	}
	return sectionSpec{Slug: slug, Title: slug}
}

// sideNavHTML renders the between-page navigation tree that every generated
// page carries.
func (r *siteRenderer) sideNavHTML(rootPrefix, current string) (string, error) {
	currentDir := filepath.Dir(current)

	here, hereTitle := "", ""
	for _, page := range pages {
		if page.planned() {
			continue
		}
		if filepath.ToSlash(page.output()) == current {
			here = page.Section
		}
	}
	if here != "" {
		hereTitle = sectionSpecBySlug(here).Title
	}

	var out strings.Builder
	out.WriteString("    <details class=\"sidenav\">\n")
	out.WriteString("      <summary class=\"sidenav-summary\">Documentation")
	if hereTitle != "" {
		fmt.Fprintf(&out, "<span class=\"sidenav-here\">%s</span>", template.HTMLEscapeString(hereTitle))
	}
	out.WriteString("</summary>\n")
	out.WriteString("      <nav class=\"sidenav-tree\" aria-label=\"Documentation\">\n")

	overview, overviewMark := "sidenav-overview", ""
	if current == hubOutput {
		overview += " is-current"
		overviewMark = " aria-current=\"page\""
	}
	fmt.Fprintf(&out, "        <a class=\"%s\" href=\"%s\"%s>Overview</a>\n",
		overview, template.HTMLEscapeString(rootPrefix+hubHref), overviewMark)

	out.WriteString("        <ul class=\"sidenav-sections\">\n")
	for _, section := range sections {
		class, open := "sidenav-section", ""
		if section.Slug == here {
			class, open = "sidenav-section is-here", " open"
		}
		fmt.Fprintf(&out, "          <li class=\"%s\">\n", class)
		fmt.Fprintf(&out, "            <details class=\"sidenav-group\"%s>\n", open)
		fmt.Fprintf(&out, "              <summary class=\"sidenav-heading\">%s</summary>\n", template.HTMLEscapeString(section.Title))
		out.WriteString("              <ul>\n")
		for _, page := range pages {
			if page.Section != section.Slug {
				continue
			}
			title := template.HTMLEscapeString(page.NavTitle)
			if page.planned() {
				fmt.Fprintf(&out, "                <li><span class=\"sidenav-planned\">%s</span></li>\n", title)
				continue
			}
			output := filepath.ToSlash(page.output())
			href, err := filepath.Rel(currentDir, output)
			if err != nil {
				return "", err
			}
			mark := ""
			if output == current {
				mark = " class=\"is-current\" aria-current=\"page\""
			}
			fmt.Fprintf(&out, "                <li><a href=\"%s\"%s>%s</a></li>\n",
				template.HTMLEscapeString(filepath.ToSlash(href)), mark, title)
		}
		out.WriteString("              </ul>\n")
		out.WriteString("            </details>\n")
		out.WriteString("          </li>\n")
	}
	out.WriteString("        </ul>\n")
	for _, page := range pages {
		if page.Section == here && page.planned() {
			out.WriteString("        <p class=\"sidenav-note\">Dimmed entries are not written yet.</p>\n")
			break
		}
	}
	out.WriteString("      </nav>\n")
	out.WriteString("    </details>\n")
	return out.String(), nil
}

// render builds one handbook page from its Markdown source.
func (r *siteRenderer) render(page pageSpec) ([]byte, error) {
	sourcePath := filepath.ToSlash(page.Source)
	source, err := r.read(sourcePath)
	if err != nil {
		return nil, err
	}
	output := filepath.ToSlash(page.output())

	doc := r.markdown.Parser().Parse(text.NewReader(source))
	headings, err := r.transform(doc, source, page, output)
	if err != nil {
		return nil, err
	}
	if len(headings) == 0 || headings[0].Level != 1 || headings[0].Text == "" {
		return nil, fmt.Errorf("%s must start with one H1 title", sourcePath)
	}
	for _, heading := range headings[1:] {
		if heading.Level == 1 {
			return nil, fmt.Errorf("%s has more than one H1", sourcePath)
		}
	}

	var body bytes.Buffer
	if err := r.markdown.Renderer().Render(&body, source, doc); err != nil {
		return nil, err
	}
	bodyHTML := wrapTables(body.String())
	if page.Layout == "architecture" {
		bodyHTML = decorateArchitecture(bodyHTML, headings, "On this page")
	}

	canonical := siteURL(output)
	rootPrefix := relativeRootPrefix(output)

	ld := map[string]any{
		"@context":    "https://schema.org",
		"@type":       "TechArticle",
		"headline":    headings[0].Text,
		"description": page.Description,
		"url":         canonical,
		"inLanguage":  "en",
		"author": map[string]string{
			"@type": "Person",
			"name":  "Oliver Sauer",
			"url":   "https://github.com/osauer",
		},
		"isPartOf": map[string]string{
			"@type": "SoftwareApplication",
			"name":  "Canary",
			"url":   publicBaseURL,
		},
	}
	jsonLD, err := json.Marshal(ld)
	if err != nil {
		return nil, err
	}

	layout := page.Layout
	if layout == "" {
		layout = "standard"
	}
	sideNav, err := r.sideNavHTML(rootPrefix, output)
	if err != nil {
		return nil, err
	}
	data := templateData{
		Title:           headings[0].Text,
		FullTitle:       htmlTitle(headings[0].Text),
		Description:     page.Description,
		Canonical:       canonical,
		RootPrefix:      rootPrefix,
		Layout:          layout,
		GeneratorNotice: generatorNotice,
		Nav:             template.HTML(navHTML(rootPrefix)),
		SideNav:         template.HTML(sideNav),
		Body:            template.HTML(bodyHTML), // Goldmark escapes source HTML by default.
		JSONLD:          template.JS(jsonLD),     // json.Marshal produces valid script data.
		HubHref:         hubHref,
		HomeHref:        "index.html",
	}
	data.SocialHead = template.HTML(socialHeadHTML(page, data.Title, data.Description, canonical))

	var out bytes.Buffer
	if err := documentTemplate.Execute(&out, data); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

const generatorNotice = template.HTML("<!-- Generated from Markdown by tools/docs-html. DO NOT EDIT. -->")

const hubDescription = "Canary documentation for Interactive Brokers (IBKR): install, MCP server setup for Claude and Cursor, JSON CLI and MCP tool references, and rules."

const hubLead = "Install and run Canary with your Interactive Brokers (IBKR) account: local MCP server for Claude and Cursor, JSON CLI, Go TWS client (pkg/ibkr), and risk rules. Start at the top if Canary is new to you; later sections move closer to the code."

// renderHub builds the handbook index from the manifest.
func (r *siteRenderer) renderHub() ([]byte, error) {
	output := hubOutput
	rootPrefix := relativeRootPrefix(output)
	hubDir := filepath.Dir(filepath.ToSlash(output))

	var body strings.Builder
	body.WriteString("<h1>Documentation</h1>\n")
	fmt.Fprintf(&body, "<p class=\"hub-lead\">%s</p>\n", template.HTMLEscapeString(hubLead))

	for _, section := range sections {
		fmt.Fprintf(&body, "<section class=\"hub-section\" id=\"%s\">\n", section.Slug)
		fmt.Fprintf(&body, "<h2>%s</h2>\n", template.HTMLEscapeString(section.Title))
		fmt.Fprintf(&body, "<p class=\"hub-blurb\">%s</p>\n", template.HTMLEscapeString(section.Blurb))
		body.WriteString("<ul class=\"hub-list\">\n")
		for _, page := range pages {
			if page.Section != section.Slug {
				continue
			}
			title := template.HTMLEscapeString(page.NavTitle)
			summary := template.HTMLEscapeString(page.Summary)
			if page.planned() {
				fmt.Fprintf(&body, "<li class=\"hub-item is-planned\"><span class=\"hub-title\">%s</span><span class=\"hub-summary\">%s</span><span class=\"hub-flag\">Not written yet</span></li>\n", title, summary)
				continue
			}
			target := filepath.ToSlash(page.output())
			href, err := filepath.Rel(hubDir, target)
			if err != nil {
				return nil, err
			}
			fmt.Fprintf(&body, "<li class=\"hub-item\"><a href=\"%s\"><span class=\"hub-title\">%s</span><span class=\"hub-summary\">%s</span></a></li>\n",
				template.HTMLEscapeString(filepath.ToSlash(href)), title, summary)
		}
		body.WriteString("</ul>\n</section>\n")
	}

	canonical := siteURL(output)
	jsonLD, err := json.Marshal(map[string]any{
		"@context":    "https://schema.org",
		"@type":       "CollectionPage",
		"name":        "Canary documentation",
		"description": hubDescription,
		"url":         canonical,
		"inLanguage":  "en",
		"isPartOf": map[string]string{
			"@type": "SoftwareApplication",
			"name":  "Canary",
			"url":   publicBaseURL,
		},
	})
	if err != nil {
		return nil, err
	}

	sideNav, err := r.sideNavHTML(rootPrefix, output)
	if err != nil {
		return nil, err
	}

	var out bytes.Buffer
	err = documentTemplate.Execute(&out, templateData{
		Title:           "Documentation",
		FullTitle:       htmlTitle("Documentation"),
		Description:     hubDescription,
		Canonical:       canonical,
		RootPrefix:      rootPrefix,
		Layout:          "hub",
		GeneratorNotice: generatorNotice,
		Nav:             template.HTML(navHTML(rootPrefix)),
		SideNav:         template.HTML(sideNav),
		Body:            template.HTML(body.String()),
		JSONLD:          template.JS(jsonLD),
		HubHref:         hubHref,
		HomeHref:        "index.html",
	})
	if err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// renderRedirect builds the stub that keeps a retired URL working.
func renderRedirect(from string, page pageSpec) ([]byte, error) {
	target, err := filepath.Rel(filepath.Dir(filepath.ToSlash(from)), filepath.ToSlash(page.output()))
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	err = redirectTemplate.Execute(&out, struct {
		Target, Canonical, Title string
		Notice                   template.HTML
	}{
		Target:    filepath.ToSlash(target),
		Canonical: publicBaseURL + strings.TrimPrefix(filepath.ToSlash(page.output()), "site/"),
		Title:     page.NavTitle,
		Notice:    generatorNotice,
	})
	if err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// transform collects the headings and rewrites links.
func (r *siteRenderer) transform(doc ast.Node, source []byte, page pageSpec, output string) ([]headingInfo, error) {
	var headings []headingInfo
	err := ast.Walk(doc, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n := node.(type) {
		case *ast.Heading:
			idValue, ok := n.AttributeString("id")
			if !ok {
				return ast.WalkStop, fmt.Errorf("heading in %s has no generated id", page.Source)
			}
			id, ok := idValue.([]byte)
			if !ok {
				return ast.WalkStop, fmt.Errorf("heading id in %s has unexpected type %T", page.Source, idValue)
			}
			headings = append(headings, headingInfo{Level: n.Level, ID: string(id), Text: headingText(n, source)})
		case *ast.Link:
			n.Destination = r.rewriteDestination(page, output, n.Destination)
		case *ast.Image:
			n.Destination = r.rewriteDestination(page, output, n.Destination)
		}
		return ast.WalkContinue, nil
	})
	return headings, err
}

func headingText(heading *ast.Heading, source []byte) string {
	var out strings.Builder
	for i := range heading.Lines().Len() {
		if out.Len() > 0 {
			out.WriteByte(' ')
		}
		segment := heading.Lines().At(i)
		out.Write(segment.Value(source))
	}
	return strings.TrimSpace(out.String())
}

// rewriteDestination maps a relative Markdown link onto the published site.
func (r *siteRenderer) rewriteDestination(page pageSpec, output string, destination []byte) []byte {
	raw := string(destination)
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "" || parsed.Host != "" || parsed.Path == "" || strings.HasPrefix(raw, "#") {
		return destination
	}

	sourceDir := filepath.Dir(filepath.ToSlash(page.Source))
	outputDir := filepath.Dir(filepath.ToSlash(output))
	resolved := filepath.ToSlash(filepath.Clean(filepath.Join(sourceDir, filepath.FromSlash(parsed.Path))))

	if target, ok := r.generated[resolved]; ok {
		if rel, err := filepath.Rel(outputDir, target); err == nil {
			parsed.Path = filepath.ToSlash(rel)
			return []byte(parsed.String())
		}
	}
	if strings.HasPrefix(resolved, "site/") && !strings.HasSuffix(resolved, ".md") && r.tracked[resolved] {
		if outputDir == sourceDir {
			return destination
		}
		if rel, err := filepath.Rel(outputDir, resolved); err == nil {
			parsed.Path = filepath.ToSlash(rel)
			return []byte(parsed.String())
		}
	}
	if r.tracked[resolved] {
		github := &url.URL{
			Scheme:   "https",
			Host:     "github.com",
			Path:     "/osauer/canary/blob/main/" + resolved,
			RawQuery: parsed.RawQuery,
			Fragment: parsed.Fragment,
		}
		return []byte(github.String())
	}
	r.unresolved = append(r.unresolved, fmt.Sprintf("%s -> %s", page.Source, raw))
	return destination
}

func wrapTables(body string) string {
	body = strings.ReplaceAll(body, "<table>\n", "<div class=\"tblwrap\">\n<table>\n")
	body = strings.ReplaceAll(body, "</table>\n", "</table>\n</div>\n")
	return body
}

func decorateArchitecture(body string, headings []headingInfo, onThisPage string) string {
	var toc strings.Builder
	label := template.HTMLEscapeString(onThisPage)
	fmt.Fprintf(&toc, "<nav class=\"toc\" aria-label=\"%s\">\n<span class=\"toc-label\">%s</span>\n<ul>\n", label, label)
	section := 0
	for _, heading := range headings {
		if heading.Level != 2 {
			continue
		}
		section++
		fmt.Fprintf(&toc, "<li><a href=\"#%s\"><span class=\"n\">%02d</span>%s</a></li>\n",
			template.HTMLEscapeString(heading.ID), section, template.HTMLEscapeString(heading.Text))
	}
	toc.WriteString("</ul>\n</nav>\n")

	firstH2 := strings.Index(body, "<h2 ")
	if firstH2 >= 0 {
		body = body[:firstH2] + toc.String() + body[firstH2:]
	}
	section = 0
	for _, heading := range headings {
		if heading.Level != 2 {
			continue
		}
		section++
		open := fmt.Sprintf("<h2 id=\"%s\">", heading.ID)
		replacement := fmt.Sprintf("<h2 id=\"%s\"><span class=\"secno\" aria-hidden=\"true\">%02d</span>", heading.ID, section)
		body = strings.Replace(body, open, replacement, 1)
	}
	return body
}

func relativeRootPrefix(output string) string {
	rel, err := filepath.Rel(filepath.Dir(output), "site")
	if err != nil || rel == "." {
		return ""
	}
	return filepath.ToSlash(rel) + "/"
}

func trackedFiles(root string) (map[string]bool, error) {
	cmd := exec.Command("git", "-C", root, "ls-files", "-z")
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git ls-files: %w", err)
	}
	tracked := map[string]bool{}
	for item := range bytes.SplitSeq(out, []byte{0}) {
		if len(item) > 0 {
			tracked[filepath.ToSlash(string(item))] = true
		}
	}
	return tracked, nil
}

// validateManifest checks that every source is tracked and every generated
// output is not. Publication consumes the build artifact, so a checked-in HTML
// twin is duplicate authority rather than evidence that a page will ship.
func validateManifest(tracked map[string]bool) error {
	known := map[string]bool{}
	for _, section := range sections {
		known[section.Slug] = true
	}

	declaredSource := map[string]bool{}
	declaredOutput := map[string]bool{hubOutput: true}
	for _, page := range pages {
		if !known[page.Section] {
			return fmt.Errorf("page %s has unknown section %q", page.output(), page.Section)
		}
		if page.NavTitle == "" || page.Summary == "" {
			return fmt.Errorf("page %s needs a NavTitle and a Summary for the handbook index", page.output())
		}
		output := filepath.ToSlash(page.output())
		if declaredOutput[output] {
			return fmt.Errorf("duplicate manifest output %s", output)
		}
		declaredOutput[output] = true

		if page.planned() {
			if page.Source != "" {
				return fmt.Errorf("planned page %s must not declare a Source", output)
			}
			if !tracked[filepath.ToSlash(page.Draft)] {
				return fmt.Errorf("planned page %s has no tracked draft at %s", output, page.Draft)
			}
			if tracked[output] {
				return fmt.Errorf("planned page %s must not have a published file at %s", output, output)
			}
			continue
		}

		source := filepath.ToSlash(page.Source)
		if declaredSource[source] {
			return fmt.Errorf("duplicate manifest source %s", source)
		}
		declaredSource[source] = true
		if !tracked[source] {
			return fmt.Errorf("manifest source is not tracked: %s", source)
		}
		if tracked[output] {
			return fmt.Errorf("generated output must not be tracked: %s", output)
		}
		if page.Description == "" {
			return fmt.Errorf("published page %s needs a Description", output)
		}
		for _, legacy := range page.Legacy {
			legacy = filepath.ToSlash(legacy)
			if declaredOutput[legacy] {
				return fmt.Errorf("duplicate legacy path %s", legacy)
			}
			declaredOutput[legacy] = true
			if !strings.HasPrefix(legacy, "site/") {
				return fmt.Errorf("legacy redirect %s is outside the published site tree", legacy)
			}
			if tracked[legacy] {
				return fmt.Errorf("generated legacy redirect must not be tracked: %s", legacy)
			}
		}
	}

	var undeclared []string
	for path := range tracked {
		if !strings.HasPrefix(path, "docs/") || !strings.HasSuffix(path, ".md") {
			continue
		}
		if tracked["site/"+strings.TrimSuffix(path, ".md")+".html"] && !declaredSource[path] {
			undeclared = append(undeclared, path)
		}
	}
	sort.Strings(undeclared)
	if len(undeclared) > 0 {
		return fmt.Errorf("tracked Markdown/HTML twins missing from manifest: %s", strings.Join(undeclared, ", "))
	}
	return nil
}

func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

// artifact pairs a repository-relative output path with its rendered bytes.
type artifact struct {
	path string
	data []byte
}

func (r *siteRenderer) artifacts() ([]artifact, error) {
	out := make([]artifact, 0, len(pages)+8)
	for _, page := range pages {
		if page.planned() {
			continue
		}
		data, err := r.render(page)
		if err != nil {
			return nil, fmt.Errorf("render %s: %w", page.Source, err)
		}
		out = append(out, artifact{filepath.ToSlash(page.output()), data})
		for _, legacy := range page.Legacy {
			stub, err := renderRedirect(legacy, page)
			if err != nil {
				return nil, fmt.Errorf("redirect %s: %w", legacy, err)
			}
			out = append(out, artifact{filepath.ToSlash(legacy), stub})
		}
	}
	hub, err := r.renderHub()
	if err != nil {
		return nil, fmt.Errorf("render hub: %w", err)
	}
	out = append(out, artifact{hubOutput, hub})
	if len(r.unresolved) > 0 {
		sort.Strings(r.unresolved)
		return nil, fmt.Errorf("relative links resolve to nothing tracked:\n  %s", strings.Join(r.unresolved, "\n  "))
	}
	return out, nil
}

func run(root, outputRoot string) (int, error) {
	tracked, err := trackedFiles(root)
	if err != nil {
		return 0, err
	}
	if err := validateManifest(tracked); err != nil {
		return 0, err
	}
	renderer, err := newSiteRenderer(root, tracked)
	if err != nil {
		return 0, err
	}
	items, err := renderer.artifacts()
	if err != nil {
		return 0, err
	}
	for _, item := range items {
		relative, ok := strings.CutPrefix(filepath.ToSlash(item.path), "site/")
		if !ok || relative == "" {
			return 0, fmt.Errorf("generated path is outside the site root: %s", item.path)
		}
		target := filepath.Join(outputRoot, filepath.FromSlash(relative))
		if err := writeAtomic(target, item.data); err != nil {
			return 0, fmt.Errorf("write %s: %w", item.path, err)
		}
	}
	return len(items), nil
}

func main() {
	root := flag.String("root", ".", "repository root")
	outputRoot := flag.String("output-root", "", "site build directory (required unless -anchors)")
	anchors := flag.String("anchors", "", "print the heading ids the site gives a Markdown file, one per line, then exit")
	checkLinks := flag.Bool("check-links", false, "verify all osauer.dev/canary links under -output-root after writing")
	flag.Parse()
	if *anchors != "" {
		source, err := os.ReadFile(*anchors)
		if err != nil {
			fatal(err)
		}
		ids, err := pageHeadingIDs(source)
		if err != nil {
			fatal(err)
		}
		for _, id := range ids {
			fmt.Println(id)
		}
		return
	}
	absRoot, err := filepath.Abs(*root)
	if err != nil {
		fatal(err)
	}
	if *outputRoot == "" {
		fatal(errors.New("-output-root is required"))
	}
	absOutputRoot, err := filepath.Abs(*outputRoot)
	if err != nil {
		fatal(err)
	}
	count, err := run(absRoot, absOutputRoot)
	if err != nil {
		fatal(err)
	}
	if *checkLinks {
		if err := checkPagesLinks(absOutputRoot); err != nil {
			fatal(err)
		}
		fmt.Printf("docs-html-build: generated %d file(s), all osauer.dev/canary links verified\n", count)
		return
	}
	fmt.Printf("docs-html-build: generated %d file(s)\n", count)
}

func fatal(err error) {
	if err == nil {
		err = errors.New("unknown error")
	}
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}
