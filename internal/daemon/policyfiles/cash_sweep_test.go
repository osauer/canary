// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package policyfiles

import (
	"math"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/osauer/canary/v5/internal/rpc"
)

const cashSweepPolicyHead = `
kind = "canary.protection_policy"
schema_version = 1
policy_id = "protection-mvp"
policy_version = 7
[authority]
close_reduce_only = true
auto_submit = false
`

// The sweep carries no default that acts: the embedded default has no
// cash_sweep table, `canary policy default protection` shows it only as a
// commented placeholder, a nil table leaves the fingerprint alone, and a
// written table without enabled is present, disabled and in shadow.
func TestCashSweepAbsentFromDefaultAndDisabledByDefault(t *testing.T) {
	if DefaultProtection().Cash.Sweep != nil {
		t.Fatal("embedded default carries a cash_sweep table")
	}
	raw, err := DefaultTOML("protection", "")
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		if strings.Contains(line, "cash_sweep") && !strings.HasPrefix(strings.TrimSpace(line), "#") {
			t.Fatalf("canary policy default protection writes the sweep live: %q", line)
		}
	}
	for _, want := range []string{"# [cash.sweep]", "# [cash.sweep.currency.EUR]", "# max_order_notional = 0.0", "# max_maturity_days = 182", "# min_maturity_days = 28"} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("the template does not show %q:\n%s", want, raw)
		}
	}
	parsed, _, err := ParseProtection(raw)
	if err != nil || parsed.Cash.Sweep != nil {
		t.Fatalf("template parses to sweep %+v, err %v", parsed.Cash.Sweep, err)
	}
	before := ProtectionFingerprint(DefaultProtection())
	withNil := DefaultProtection()
	withNil.Cash.Sweep = nil
	if ProtectionFingerprint(withNil).Key != before.Key {
		t.Fatal("nil cash_sweep changed the protection policy fingerprint")
	}

	p, _, err := ParseProtection([]byte(cashSweepPolicyHead + "[cash.sweep]\nmax_order_notional = 20000\n"))
	if err != nil {
		t.Fatalf("table without enabled must load: %v", err)
	}
	bucket := p.Cash.Sweep
	if bucket == nil || bucket.On() || bucket.EffectiveMode() != rpc.CashSweepModeShadow || bucket.MissingNumbers() != nil {
		t.Fatalf("written table = %+v; want present, disabled, shadow", bucket)
	}
	if ProtectionFingerprint(p).Key == before.Key {
		t.Fatal("a written cash_sweep table must enter the fingerprint")
	}
	var nilBucket *CashSweep
	if nilBucket.On() || nilBucket.EffectiveMode() != rpc.CashSweepModeShadow || nilBucket.MissingNumbers() != nil {
		t.Fatal("a nil sweep must read disabled and shadow")
	}
}

// The compiled declarations follow S1, S3, O2 and O3.
func TestCashSweepCompiledDefaultsPerCurrency(t *testing.T) {
	for ccy, want := range map[string]struct {
		instruments []string
		fallback    string
		maxDays     int
	}{
		"USD": {[]string{"us_tbill"}, "", 91},
		"EUR": {[]string{"de_bubill", "fr_btf"}, "etf", 182},
		"GBP": {[]string{"uk_tbill"}, "", 91},
		"CAD": {[]string{"ca_tbill"}, "", 91},
		"CHF": {[]string{"none"}, "", 91},
		"JPY": {[]string{"none"}, "", 91},
		"SEK": {[]string{"none"}, "", 91},
	} {
		c := DefaultSweepCurrency(ccy)
		if !slices.Equal(c.Instruments, want.instruments) || c.Fallback != want.fallback || c.MaxMaturityDays != want.maxDays ||
			c.KeepCash != nil || c.MinTranche != nil || c.MinMaturityDays != 28 || c.LadderRungs != 4 {
			t.Fatalf("%s default = %+v", ccy, c)
		}
		if err := validateCashSweepCurrency("cash_sweep.currency."+ccy, ccy, c); err != nil {
			t.Fatalf("%s default does not validate: %v", ccy, err)
		}
	}
	// EUR names its fallback ETF's symbol and exchange as the owner's numbers
	// (O3); every other default needs nothing.
	if got := DefaultSweepCurrency("EUR").MissingNumbers(); !slices.Equal(got, []string{"etf_symbol", "etf_exchange"}) {
		t.Fatalf("EUR missing = %v", got)
	}
	if got := DefaultSweepCurrency("USD").MissingNumbers(); got != nil {
		t.Fatalf("USD missing = %v", got)
	}
	// An enabled sweep needs every sizing number from the file; compiled
	// values are never read.
	enabled := &CashSweep{Enabled: true}
	if got := enabled.MissingNumbers(); !slices.Equal(got, []string{"max_order_notional", "max_order_pct_nlv", "min_order_notional", "reserve_floor_base", "reserve_pct_nlv", "order_step_base", "no_buy_while_borrowed"}) {
		t.Fatalf("enabled sweep missing = %v", got)
	}
}

// A written currency table keeps what the owner wrote and takes Canary's
// instrument and ladder defaults for the keys it leaves out; keep_cash comes
// from the file only (the currency's own, else the bucket's); tax_reviewed_at
// reads a TOML date or a quoted one to the same value.
func TestCashSweepWrittenCurrencyTableFillsDefaults(t *testing.T) {
	p, _, err := ParseProtection([]byte(cashSweepPolicyHead + `
[cash.sweep]
enabled = true
mode = "Active"
max_order_notional = 25000
tax_reviewed_at = 2026-09-30

[cash.sweep.currency.EUR]
keep_cash = 8000
etf_symbol = "BBB"
etf_exchange = "IBIS"

[cash.sweep.currency.USD]
fallback = "none"
ladder_rungs = 2
`))
	if err != nil {
		t.Fatal(err)
	}
	bucket := p.Cash.Sweep
	if bucket.EffectiveMode() != rpc.CashSweepModeActive || bucket.TaxReviewedAt != "2026-09-30" || bucket.MaxOrderNotional != 25000 {
		t.Fatalf("bucket = %+v", bucket)
	}
	eur := bucket.ForCurrency("EUR")
	if eur.KeepCash == nil || *eur.KeepCash != 8000 || !slices.Equal(eur.Instruments, []string{"de_bubill", "fr_btf"}) || eur.Fallback != "etf" || eur.MaxMaturityDays != 182 ||
		eur.MinMaturityDays != 28 || eur.MinTranche != nil || eur.LadderRungs != 4 || eur.MissingNumbers() != nil {
		t.Fatalf("EUR = %+v", eur)
	}
	usd := bucket.ForCurrency("USD")
	if usd.Fallback != "none" || usd.LadderRungs != 2 || usd.KeepCash != nil || !slices.Equal(usd.Instruments, []string{"us_tbill"}) {
		t.Fatalf("USD = %+v", usd)
	}
	if keep, ok := bucket.KeepCashFor("USD"); ok || keep != 0 {
		t.Fatalf("USD keep_cash without a written value = %v, %v; want none", keep, ok)
	}
	if keep, ok := bucket.KeepCashFor("EUR"); !ok || keep != 8000 {
		t.Fatalf("EUR keep_cash = %v, %v", keep, ok)
	}
	if chf := bucket.ForCurrency("CHF"); !slices.Equal(chf.Instruments, []string{"none"}) {
		t.Fatalf("CHF without a table = %+v", chf)
	}

	quoted, _, err := ParseProtection([]byte(cashSweepPolicyHead + "[cash.sweep]\ntax_reviewed_at = \"2026-09-30\"\n"))
	if err != nil || quoted.Cash.Sweep.TaxReviewedAt != "2026-09-30" {
		t.Fatalf("quoted date = %+v, err %v", quoted.Cash.Sweep, err)
	}
	if ProtectionFingerprint(quoted).Key == "" {
		t.Fatal("no fingerprint")
	}
	for _, bad := range []string{"tax_reviewed_at = 2026-09-30T10:00:00Z", "tax_reviewed_at = \"30.09.2026\"", "tax_reviewed_at = 20260930"} {
		if _, _, err := ParseProtection([]byte(cashSweepPolicyHead + "[cash.sweep]\n" + bad + "\n")); err == nil {
			t.Fatalf("%s accepted", bad)
		}
	}
	// A misspelt key is refused like any other protection key.
	if _, _, err := ParseProtection([]byte(cashSweepPolicyHead + "[cash.sweep.currency.USD]\nkeep_cahs = 1\n")); err == nil || !strings.Contains(err.Error(), "keep_cahs") {
		t.Fatalf("misspelt key: %v", err)
	}
}

// Validation refuses anything outside the closed vocabulary or its currency,
// and a malformed written value even while the sweep is disabled.
func TestCashSweepValidation(t *testing.T) {
	base := func() Protection {
		p := DefaultProtection()
		p.Cash.Sweep = &CashSweep{Enabled: true, MaxOrderNotional: 25000, Currency: map[string]SweepCurrency{
			"USD": DefaultSweepCurrency("USD"), "EUR": DefaultSweepCurrency("EUR"),
		}}
		return p
	}
	if err := ValidateProtection(base()); err != nil {
		t.Fatalf("well-formed sweep rejected: %v", err)
	}
	for name, tc := range map[string]struct {
		change func(*CashSweep)
		want   string
	}{
		"mode":                {func(b *CashSweep) { b.Mode = "hard" }, "mode"},
		"notional negative":   {func(b *CashSweep) { b.MaxOrderNotional = -1 }, "max_order_notional"},
		"notional NaN":        {func(b *CashSweep) { b.MaxOrderNotional = math.NaN() }, "max_order_notional"},
		"tax date":            {func(b *CashSweep) { b.TaxReviewedAt = "soon" }, "tax_reviewed_at"},
		"lower-case currency": {func(b *CashSweep) { b.Currency["usd"] = DefaultSweepCurrency("USD") }, "ISO currency code"},
		"bill of another ccy": {func(b *CashSweep) {
			setSweepCcy(b, "EUR", func(c *SweepCurrency) { c.Instruments = []string{"us_tbill"} })
		}, "not an instrument for EUR"},
		"unknown instrument": {func(b *CashSweep) {
			setSweepCcy(b, "USD", func(c *SweepCurrency) { c.Instruments = []string{"money_market"} })
		}, "not an instrument for USD"},
		"conversion": {func(b *CashSweep) {
			setSweepCcy(b, "CHF", func(c *SweepCurrency) { c.Instruments = []string{"us_tbill"} })
		}, "not an instrument for CHF"},
		"duplicate": {func(b *CashSweep) {
			setSweepCcy(b, "EUR", func(c *SweepCurrency) { c.Instruments = []string{"fr_btf", "fr_btf"} })
		}, "twice"},
		"none with others": {func(b *CashSweep) {
			setSweepCcy(b, "USD", func(c *SweepCurrency) { c.Instruments = []string{"us_tbill", "none"} })
		}, "none stands alone"},
		"no instruments": {func(b *CashSweep) {
			setSweepCcy(b, "USD", func(c *SweepCurrency) { c.Instruments = nil })
		}, "at least one"},
		"bad fallback": {func(b *CashSweep) {
			setSweepCcy(b, "EUR", func(c *SweepCurrency) { c.Fallback = "fr_btf" })
		}, "fallback"},
		"fallback repeats etf": {func(b *CashSweep) {
			setSweepCcy(b, "EUR", func(c *SweepCurrency) { c.Instruments = []string{"etf"} })
		}, "repeats"},
		"fallback from none": {func(b *CashSweep) {
			setSweepCcy(b, "EUR", func(c *SweepCurrency) { c.Instruments = []string{"none"} })
		}, "fall back from"},
		"symbol without etf": {func(b *CashSweep) {
			setSweepCcy(b, "USD", func(c *SweepCurrency) { c.ETFSymbol = "AAA" })
		}, "neither an instrument nor the fallback"},
		"symbol free text": {func(b *CashSweep) {
			setSweepCcy(b, "EUR", func(c *SweepCurrency) { c.ETFSymbol = "buy all now" })
		}, "etf_symbol"},
		"keep_cash negative": {func(b *CashSweep) {
			setSweepCcy(b, "USD", func(c *SweepCurrency) { c.KeepCash = new(-1.0) })
		}, "keep_cash"},
		"tranche zero": {func(b *CashSweep) {
			setSweepCcy(b, "USD", func(c *SweepCurrency) { c.MinTranche = new(0.0) })
		}, "min_tranche"},
		"min maturity zero": {func(b *CashSweep) {
			setSweepCcy(b, "USD", func(c *SweepCurrency) { c.MinMaturityDays = 0 })
		}, "maturities"},
		"max above ceiling": {func(b *CashSweep) {
			setSweepCcy(b, "USD", func(c *SweepCurrency) { c.MaxMaturityDays = 398 })
		}, "397"},
		"min above max": {func(b *CashSweep) {
			setSweepCcy(b, "USD", func(c *SweepCurrency) { c.MinMaturityDays = 92 })
		}, "maturities"},
		"no rungs": {func(b *CashSweep) {
			setSweepCcy(b, "USD", func(c *SweepCurrency) { c.LadderRungs = 0 })
		}, "ladder_rungs"},
	} {
		t.Run(name, func(t *testing.T) {
			p := base()
			tc.change(p.Cash.Sweep)
			err := ValidateProtection(p)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want mention of %q", err, tc.want)
			}
		})
	}
	// Disabled: a malformed written value is still refused.
	disabled := base()
	disabled.Cash.Sweep.Enabled = false
	setSweepCcy(disabled.Cash.Sweep, "USD", func(c *SweepCurrency) { c.MaxMaturityDays = 500 })
	if err := ValidateProtection(disabled); err == nil {
		t.Fatal("malformed maturity accepted while disabled")
	}
	// The ETF may be a primary instrument of any currency.
	etf := base()
	setSweepCcy(etf.Cash.Sweep, "CHF", func(c *SweepCurrency) {
		c.Instruments, c.ETFSymbol, c.ETFExchange = []string{"etf"}, "AAA", "EBS"
	})
	if err := ValidateProtection(etf); err != nil {
		t.Fatalf("a CHF ETF declaration rejected: %v", err)
	}
	// close_reduce_only stays mandatory: the sweep is an exception, not a
	// relaxation of the authority block.
	open := base()
	open.Authority.CloseReduceOnly = false
	if err := ValidateProtection(open); err == nil {
		t.Fatal("close_reduce_only = false accepted beside the sweep")
	}
}

func setSweepCcy(b *CashSweep, ccy string, change func(*SweepCurrency)) {
	c := b.ForCurrency(ccy)
	change(&c)
	if b.Currency == nil {
		b.Currency = map[string]SweepCurrency{}
	}
	b.Currency[ccy] = c
}

// isins are validated: a check digit, an instrument the currency declares,
// once each, and never for USD.
func TestCashSweepISINValidation(t *testing.T) {
	p, _, err := ParseProtection([]byte(cashSweepPolicyHead + `
[cash.sweep]
enabled = true

[cash.sweep.currency.EUR]
isins = ["` + synthDEBill + `", "` + synthFRBill + `"]
`))
	if err != nil || !slices.Equal(p.Cash.Sweep.ForCurrency("EUR").ISINs, []string{synthDEBill, synthFRBill}) {
		t.Fatalf("isins = %+v err %v", p.Cash.Sweep, err)
	}
	for name, tc := range map[string]struct{ table, want string }{
		"bad check digit":   {"[cash.sweep.currency.EUR]\nisins = [\"DE000BU0ZZ18\"]\n", "not an ISIN"},
		"another currency":  {"[cash.sweep.currency.EUR]\nisins = [\"" + synthGBBill + "\"]\n", "not a bill of an instrument declared for EUR"},
		"undeclared issuer": {"[cash.sweep.currency.EUR]\ninstruments = [\"de_bubill\"]\nfallback = \"none\"\nisins = [\"" + synthFRBill + "\"]\n", "declared for EUR"},
		"duplicate":         {"[cash.sweep.currency.EUR]\nisins = [\"" + synthDEBill + "\", \"" + synthDEBill + "\"]\n", "twice"},
		"usd":               {"[cash.sweep.currency.USD]\nisins = [\"US912797ZZ37\"]\n", "TreasuryDirect"},
	} {
		if _, _, err := ParseProtection([]byte(cashSweepPolicyHead + "[cash.sweep]\nenabled = true\n" + tc.table)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: err = %v", name, err)
		}
	}
	// An absent list keeps an existing file's fingerprint.
	without, _, _ := ParseProtection([]byte(cashSweepPolicyHead + "[cash.sweep.currency.EUR]\nkeep_cash = 8000\n"))
	empty, _, _ := ParseProtection([]byte(cashSweepPolicyHead + "[cash.sweep.currency.EUR]\nkeep_cash = 8000\nisins = []\n"))
	if ProtectionFingerprint(without).Key != ProtectionFingerprint(empty).Key {
		t.Fatal("an empty isins list changed the fingerprint")
	}
}

const ownerLikeSweepProtection = `kind = "canary.protection_policy"
schema_version = 1
policy_id = "protection-mvp"
policy_version = 12
profile = "theta-priority-mvp"

[authority]
close_reduce_only = true
auto_submit = false

[cash.sweep]
enabled = true
mode = "active"
max_order_notional = 10000

[cash.sweep.currency.EUR]
fallback = "none"
keep_cash = 6000
`

// Rule 5: policy ensure writes the missing sizing numbers into an existing
// sweep table, keeps the owner's values, raises policy_version, shows the
// keys on a dry run and backs the file up when applied.
func TestPolicyEnsureWritesMissingSweepNumbers(t *testing.T) {
	set := policyTestSet(t)
	writePolicyTestFile(t, set.Protection, ownerLikeSweepProtection)
	var preview FileAction
	for _, a := range EnsureFiles(set, EnsureOptions{Release: "test", DryRun: true}) {
		if a.Policy == FileProtection {
			preview = a
		}
	}
	want := []string{"added cash.sweep.max_order_pct_nlv = 10.0", "added cash.sweep.min_order_notional = 20000.0",
		"added cash.sweep.reserve_floor_base = 10000.0", "added cash.sweep.reserve_pct_nlv = 10.0", "added cash.sweep.order_step_base = 1000.0", "added cash.sweep.keep_cash = 5000.0",
		"added cash.sweep.bills_exempt_from_trading_max_notional = true", "added cash.sweep.no_buy_while_borrowed = true", "added [cash.leveling] with enabled = false",
		`added [cash] with confirmation_window = "10m"`, "raised policy_version 12 to 13: the keys above take effect"}
	if preview.Action != ActionWouldMigrate || !slices.Equal(preview.Changes, want) || !strings.Contains(preview.Diff, "reserve_pct_nlv = 10.0") {
		t.Fatalf("dry run = %+v", preview)
	}
	if string(readPolicyTestFile(t, set.Protection)) != ownerLikeSweepProtection {
		t.Fatal("dry run wrote the file")
	}
	got := applyReviewedTestConversions(t, set, EnsureOptions{Release: "test"})
	if len(got) != 1 || got[0].Action != ActionMigrated || got[0].Backup == "" {
		t.Fatalf("apply = %+v", got)
	}
	if backup, err := os.ReadFile(got[0].Backup); err != nil || string(backup) != ownerLikeSweepProtection {
		t.Fatalf("backup = %q, %v", backup, err)
	}
	p, _, err := ParseProtection(readPolicyTestFile(t, set.Protection))
	if err != nil {
		t.Fatal(err)
	}
	b := p.Cash.Sweep
	eurKeep, _ := b.KeepCashFor("EUR")
	usdKeep, usdOK := b.KeepCashFor("USD")
	if p.PolicyVersion != 13 || b.MaxOrderNotional != 10000 || eurKeep != 6000 || !usdOK || usdKeep != 5000 || len(b.MissingNumbers()) != 0 || !b.BillsExempt() || !b.HoldsBuysWhileBorrowed() ||
		*b.MinOrderNotional != 20000 || *b.ReservePctNLV != 10 || *b.MaxOrderPctNLV != 10 || *b.ReserveFloorBase != 10000 || *b.OrderStepBase != 1000 {
		t.Fatalf("materialised = version %d %+v", p.PolicyVersion, b)
	}
	// A second pass has nothing to add.
	for _, a := range EnsureFiles(set, EnsureOptions{Release: "test", DryRun: true}) {
		if a.Policy == FileProtection && a.Action != ActionUnchanged {
			t.Fatalf("second pass = %+v", a)
		}
	}
	// No sweep table: nothing of the sweep is added, and it stays off; only
	// the currency leveling table is written, off.
	writePolicyTestFile(t, set.Protection, strings.Split(ownerLikeSweepProtection, "[cash.sweep]")[0])
	for _, a := range EnsureFiles(set, EnsureOptions{Release: "test", DryRun: true}) {
		if a.Policy == FileProtection && (slices.ContainsFunc(a.Changes, func(c string) bool { return strings.Contains(c, "cash_sweep") }) ||
			!slices.Contains(a.Changes, "added [cash.leveling] with enabled = false")) {
			t.Fatalf("absent sweep table = %+v", a)
		}
	}
}

// The materialisation guard refuses a conversion that would change an
// owner value.
func TestProtectionMaterialisationPreservesOwnerValues(t *testing.T) {
	before, _, err := ParseProtection([]byte(ownerLikeSweepProtection))
	if err != nil {
		t.Fatal(err)
	}
	after := before
	sweep := *before.Cash.Sweep
	sweep.MinOrderNotional, sweep.KeepCash = new(20000.0), new(5000.0)
	after.Cash.Sweep = &sweep
	if !protectionMaterialisationPreserves(before, after) {
		t.Fatal("writing missing numbers refused")
	}
	changed := sweep
	changed.MaxOrderNotional = 50000
	after.Cash.Sweep = &changed
	if protectionMaterialisationPreserves(before, after) {
		t.Fatal("an owner value changed")
	}
	other := sweep
	other.Mode = "shadow"
	after.Cash.Sweep = &other
	if protectionMaterialisationPreserves(before, after) {
		t.Fatal("a non-sizing value changed")
	}
}
