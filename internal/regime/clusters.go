// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regime

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v4/internal/rpc"
)

// regimeClusterWithinMaxAge bounds a scheduled class by the served staleness
// policy: every row of the cluster must be within it (regimeRowWithinMaxAge).
func regimeClusterWithinMaxAge(r rpc.RegimeSnapshotResult, name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	found := false
	for _, row := range regimeRows(&r) {
		if rpc.RegimeIndicatorCluster(row.indicator) != name {
			continue
		}
		found = true
		if !regimeRowWithinMaxAge(r, row) {
			return false
		}
	}
	return found
}

// regimeRowWithinMaxAge bounds one row's scheduled class by its cluster's
// served staleness policy.
func regimeRowWithinMaxAge(r rpc.RegimeSnapshotResult, row regimeRow) bool {
	maxAge := rpc.RegimeSourceMaxAgeSeconds(rpc.RegimeIndicatorCluster(row.indicator))
	if maxAge <= 0 {
		return true
	}
	now := r.AsOf
	// Only the VVIX daily-close producer supplies this calendar proof.
	// Other rows retain their original wall-clock bound.
	if row.indicator == rpc.RegimeIndicatorVolOfVol && row.freshness != nil &&
		row.freshness.Class == rpc.RegimeFreshnessNotDue && row.freshness.NextDueAt != nil {
		return !now.IsZero() && now.Before(*row.freshness.NextDueAt)
	}
	return now.IsZero() || row.asOf.IsZero() || now.Sub(row.asOf) < time.Duration(maxAge)*time.Second
}

// regimeRowDark reports a row nobody can read: failed, unavailable or
// overdue by its own currency, missing a field it needs to band, or older
// than its cluster's age bound (for VVIX on its dated not-due schedule, past
// its next due close). A valid typed not-due or pending schedule inside the
// bound is not dark, and neither is a reading typed stale: the only one the
// daemon serves is a VIX3M tick carried inside its tolerance (15 minutes,
// VIX within 1%), which degrades readiness and is still a reading. Counted
// as dark, one missed poll beside a yellow co-sign flipped quiet to
// early_warning for one refresh. A carry past the tolerance is refused and
// the row is in error, so it is dark as before. The row is judged by itself,
// never by its cluster-mate. These are the row-level parts of the
// input verdict (regimeLifecycleInputVerdict); the verdict also reads the
// served data-quality items and source health, which are stamped after the
// summary reads the warning openers, so a defect only they carry is not a
// dark witness.
func regimeRowDark(r rpc.RegimeSnapshotResult, row regimeRow) bool {
	if rpc.RegimeCurrencyGrade(rpc.RegimeRowCurrency(row.status, row.freshness)) == rpc.RegimeCurrencyGradeFatal {
		return true
	}
	return regimeSourceMissingRequiredFields(row.status, row.band, row.fieldsMissing) || !regimeRowWithinMaxAge(r, row)
}

// gammaBlockedOnSessionCadenceOnly reports whether the only thing keeping a
// gamma result from ranking is that it was computed for a different session.
// Decided from the typed gate list, not from reason prose: a result blocked on
// coverage, OI, model source, entitlement, or pacing is a real defect however
// its cadence reads.
func gammaBlockedOnSessionCadenceOnly(c *rpc.GammaZeroComputed) bool {
	if c == nil {
		return false
	}
	return gammaQualityBlockedOnSessionCadence(c.Quality)
}

func gammaQualityBlockedOnSessionCadence(q *rpc.GammaSignalQuality) bool {
	if q == nil {
		return false
	}
	blocked := false
	for _, gate := range q.Gates {
		if gate.Status != rpc.GammaQualityGateBlock {
			continue
		}
		switch gate.Name {
		case rpc.GammaQualityGateFreshness:
			if !strings.EqualFold(strings.TrimSpace(q.Freshness), rpc.GammaFreshnessSessionMismatch) {
				return false
			}
		case rpc.GammaQualityGateSPXCoverage:
			// The combined node carries the SPX slice's verdict; descend once.
			spx, ok := q.ByUnderlying["SPX"]
			if !ok || !gammaQualityBlockedOnSessionCadence(&spx) {
				return false
			}
		default:
			return false
		}
		blocked = true
	}
	return blocked
}

// RegimeVIXTapeCurrency is the currency of the VIX day-change leg on its own.
// The tape arms read that leg; the VIX3M leg they do not read is the thin index
// that times out, and losing it must not demote a live VIX print. A live tick
// is the only current state for a leg that publishes continuously on weekdays.
// bands per cluster, Confirmed after a red with no red witness in its cluster
// reads yellow while no witness stands, and Eligible flagging clusters whose
// red evidence passed the confirmation gates. Eligible[i] is only meaningful
// where Raw[i] == "red".
type ClusterBands struct {
	Raw       []string
	Confirmed []string
	Eligible  []bool
	// witness is each cluster's band as a stress witness, "" where the
	// cluster has none (see BuildClusterBands).
	witness []string
	// cashWidening reports a current cash credit row whose HY OAS has widened
	// by RegimeCreditWideningYellowPP or more over 20 observations.
	cashWidening bool
	// rows is what each red row is worth, by indicator (RowRed).
	rows map[string]string
	// witnessEligible marks the clusters whose witness row is an eligible red.
	witnessEligible []bool
	// darkWitnesses and weakCoSigns list, in row order, the witness rows
	// nobody can read (regimeWitnessRowDark) and the co-sign rows served at
	// yellow or red. Together they open the dark-witness warning.
	darkWitnesses, weakCoSigns []string
	// darkWarns is the dark-witness warning: a dark witness beside a current
	// weak co-sign, in fewer witness clusters than the blanking floor.
	darkWarns bool
	// witnessRedLit marks the clusters with a witness row that is red and
	// not dark; witnessStandsFresh, those with a witness row that is an
	// eligible red on a current reading. A witness is judged by its own row,
	// whatever its cluster-mate serves.
	witnessRedLit, witnessStandsFresh []bool
}

// RowRed says what the red of one row is worth (RegimeRedCounts,
// RegimeRedWaiting, RegimeRedContext), or "" when the row is not red.
func (b ClusterBands) RowRed(indicator string) string {
	return b.rows[indicator]
}

// RegimeRowStanding is one row's role and, when the row is red, what that
// red is worth in the cluster combination. Note carries the context sentence
// RowStandings derives the standings of the eight rows from the one
// place that decides them, BuildClusterBands.
func RowStandings(r *rpc.RegimeSnapshotResult) []rpc.RegimeRowStanding {
	if r == nil {
		return nil
	}
	cb := BuildClusterBands(r)
	rows := regimeRows(r)
	out := make([]rpc.RegimeRowStanding, 0, len(rows))
	for _, row := range rows {
		standing := rpc.RegimeRowStanding{
			Indicator: row.indicator, Name: rpc.RegimeRowName(row.indicator),
			Role: rpc.RegimeIndicatorRole(row.indicator), Red: cb.RowRed(row.indicator),
		}
		switch standing.Red {
		case rpc.RegimeRedContext:
			standing.Note = rpc.RegimeContextNote
		case rpc.RegimeRedWeak:
			standing.Note = rpc.RegimeWeakNote
		}
		out = append(out, standing)
	}
	return out
}

// regimeRow is one served row as the combination reads it.
type regimeRow struct {
	indicator string
	cluster   int
	band      string
	eligible  bool
	status    string
	freshness *rpc.RegimeFreshness
	asOf      time.Time
	// fieldsMissing is the row's own list of required fields it could not
	// fill (RegimeVIXTerm.FieldsMissing and its siblings).
	fieldsMissing []string
	// latchedBlocked marks a red whose streak had earned eligibility and may
	// not confirm now: its input is dark or not current.
	latchedBlocked bool
}

// regimeRows lists the eight rows in indicator order with their served
// bands. Dealer gamma votes only with a rankable profile.
func regimeRows(r *rpc.RegimeSnapshotResult) []regimeRow {
	row := func(indicator string, cluster int, meta rpc.RegimeIndicatorMeta, status string, fieldsMissing []string) regimeRow {
		return regimeRow{
			indicator: indicator, cluster: cluster, band: meta.Band, eligible: redEligible(meta), status: status,
			freshness: meta.Freshness, asOf: metaAsOf(meta).Time, fieldsMissing: fieldsMissing,
			latchedBlocked: meta.Band == "red" && meta.Eligibility != nil && meta.Eligibility.Latched && !meta.Eligibility.Eligible,
		}
	}
	gamma := row(rpc.RegimeIndicatorGammaZero, rpc.RegimeClusterGamma, r.GammaZero.RegimeIndicatorMeta, r.GammaZero.Status, r.GammaZero.FieldsMissing)
	gamma.band, gamma.eligible = rankableLifecycleGammaBand(r.GammaZero), gammaRedEligible(r.GammaZero)
	return []regimeRow{
		row(rpc.RegimeIndicatorVIXTerm, rpc.RegimeClusterEquityVol, r.VIXTermStructure.RegimeIndicatorMeta, r.VIXTermStructure.Status, r.VIXTermStructure.FieldsMissing),
		row(rpc.RegimeIndicatorVolOfVol, rpc.RegimeClusterEquityVol, r.VolOfVol.RegimeIndicatorMeta, r.VolOfVol.Status, nil),
		row(rpc.RegimeIndicatorHYGSPY, rpc.RegimeClusterCredit, r.HYGSPYDivergence.RegimeIndicatorMeta, r.HYGSPYDivergence.Status, r.HYGSPYDivergence.FieldsMissing),
		row(rpc.RegimeIndicatorCredit, rpc.RegimeClusterCredit, r.CreditSpreads.RegimeIndicatorMeta, r.CreditSpreads.Status, r.CreditSpreads.FieldsMissing),
		row(rpc.RegimeIndicatorFunding, rpc.RegimeClusterFunding, r.FundingStress.RegimeIndicatorMeta, r.FundingStress.Status, r.FundingStress.FieldsMissing),
		row(rpc.RegimeIndicatorUSDJPY, rpc.RegimeClusterFX, r.USDJPY.RegimeIndicatorMeta, r.USDJPY.Status, r.USDJPY.FieldsMissing),
		gamma,
		row(rpc.RegimeIndicatorBreadth, rpc.RegimeClusterBreadth, r.Breadth.RegimeIndicatorMeta, r.Breadth.Status, r.Breadth.FieldsMissing),
	}
}

// EligibleRedCount returns the count of clusters with eligible red evidence —
// the only reds that may confirm stress.
func (b ClusterBands) EligibleRedCount() int {
	n := 0
	for i, band := range b.Confirmed {
		if band == "red" && i < len(b.Eligible) && b.Eligible[i] {
			n++
		}
	}
	return n
}

// witnessStands reports a cluster whose own stress witness is an eligible
// red, as distinct from a cluster that confirms on a co-sign row.
func (b ClusterBands) witnessStands(i int) bool {
	return b.confirms(i) && i < len(b.witness) && b.witness[i] == "red" && i < len(b.witnessEligible) && b.witnessEligible[i]
}

// confirms reports a cluster that is red and may confirm stress.
func (b ClusterBands) confirms(i int) bool {
	return i < len(b.Confirmed) && b.Confirmed[i] == "red" && i < len(b.Eligible) && b.Eligible[i]
}

// witnessRed reports a stress witness in cluster i whose red does not
// confirm: it is provisional or does not stand. A cluster that is red only
// through a co-sign row is not one, whatever else its witness shows.
func (b ClusterBands) witnessRed(i int) bool {
	return i < len(b.witness) && b.witness[i] == "red" && !b.confirms(i)
}

// widening reports cash credit widening in cluster i while the cluster does
// not confirm: a witness that warns without a red.
func (b ClusterBands) widening(i int) bool {
	return i == rpc.RegimeClusterCredit && b.cashWidening && !b.confirms(i)
}

// provisionalWitnessCount counts the stress witnesses that warn without
// confirming: a witness red or cash credit widening, once per cluster.
// Co-sign reds are context and are not counted.
//
// A witness nobody can read beside a weak co-sign warns without confirming
// too (darkWitnessWarns), once per cluster it is in.
func (b ClusterBands) provisionalWitnessCount() int {
	n := 0
	for i := range b.witness {
		if b.witnessRed(i) || b.widening(i) || (b.darkWitnessWarns() && b.darkIn(i)) {
			n++
		}
	}
	return n
}

// darkWitnessWarns reports a stress witness nobody can read beside a co-sign
// at yellow or red: Regime then reads early warning. It keeps the rule that
// unknown cash evidence never softens a live warning: what cannot be read is
// assumed to be the worst.
// One exception, in the same direction: when the dark rows hid a
// confirmation, the stage blanks to data_quality and the rulebook keeps the
// stricter latch (regimeLifecycleOutageHidesConfirmation).
func (b ClusterBands) darkWitnessWarns() bool {
	return b.darkWarns
}

// darkIn reports a dark witness row in cluster i.
func (b ClusterBands) darkIn(i int) bool {
	return slices.ContainsFunc(b.darkWitnesses, func(indicator string) bool {
		return i < len(rpc.RegimeClusterNames) && rpc.RegimeIndicatorCluster(indicator) == rpc.RegimeClusterNames[i]
	})
}

// DarkWitnessCause names what a dark-witness warning rests on, by the
// reader's names in row order: the witness rows nobody can read and the
// co-sign rows at yellow or red. Both are empty when the warning is not open.
func DarkWitnessCause(r *rpc.RegimeSnapshotResult) (unavailable, weak []string) {
	cb := BuildClusterBands(r)
	if !cb.darkWitnessWarns() {
		return nil, nil
	}
	for _, indicator := range cb.darkWitnesses {
		unavailable = append(unavailable, rpc.RegimeRowName(indicator))
	}
	for _, indicator := range cb.weakCoSigns {
		weak = append(weak, rpc.RegimeRowName(indicator))
	}
	return unavailable, weak
}

// witnessYellows counts the clusters whose stress witness reads yellow.
func (b ClusterBands) witnessYellows() int {
	n := 0
	for _, band := range b.witness {
		if band == "yellow" {
			n++
		}
	}
	return n
}

// BuildClusterBands combines served row bands into the six cluster
// bands and gives each red the weight of its role (regimeRowRoles).
//
// A stress witness measures stress directly: the two equity-vol rows,
// funding, and the cash credit row. A witness stands when its red is
// eligible.
//
// The HYG proxy, the yen, dealer gamma and breadth are co-signs: they
// strengthen what a witness has started. A co-sign red stays red, and may
// confirm, only while a witness stands; otherwise its cluster reads yellow.
// Co-signs never corroborate each other and never rescue a witness. In the
// history replay the proxy was red on 30% of sessions and the
// market did no worse after it than after any other session
// (internal-docs/design/regime-calibration.md, "Stress witnesses and
// co-signs").
func BuildClusterBands(r *rpc.RegimeSnapshotResult) ClusterBands {
	if r == nil {
		return ClusterBands{}
	}
	rows := regimeRows(r)
	raw := make([]string, regimeClusterCount)
	witness := make([]string, regimeClusterCount)
	eligible := make([]bool, regimeClusterCount)
	witnessEligible := make([]bool, regimeClusterCount)
	witnessRedLit := make([]bool, regimeClusterCount)
	witnessStandsFresh := make([]bool, regimeClusterCount)
	var darkWitnesses, weakCoSigns []string
	stands := false
	for _, row := range rows {
		raw[row.cluster] = strongestLifecycleBand(raw[row.cluster], row.band)
		if rpc.RegimeIndicatorRole(row.indicator) == rpc.RegimeRoleWitness {
			witness[row.cluster] = strongestLifecycleBand(witness[row.cluster], row.band)
			witnessEligible[row.cluster] = witnessEligible[row.cluster] || row.eligible
			stands = stands || row.eligible
			dark := regimeRowDark(*r, row)
			if dark {
				darkWitnesses = append(darkWitnesses, row.indicator)
			}
			witnessRedLit[row.cluster] = witnessRedLit[row.cluster] || (row.band == "red" && !dark)
			// Scheduled evidence is current evidence: an eligible red on a
			// valid typed not-due schedule (the latched term inversion after
			// the close) stands as a fresh one does.
			witnessStandsFresh[row.cluster] = witnessStandsFresh[row.cluster] || (row.eligible && !dark)
		} else if (row.band == "yellow" || row.band == "red") && !regimeRowDark(*r, row) {
			// A weak co-sign is a current reading at yellow or red; a band
			// held on an overdue row is not a reading.
			weakCoSigns = append(weakCoSigns, row.indicator)
		}
	}
	darkClusters := map[string]bool{}
	for _, indicator := range darkWitnesses {
		darkClusters[rpc.RegimeIndicatorCluster(indicator)] = true
	}
	// Two or more witness clusters nobody can read are data incomplete by the
	// required-input floor (RegimeCurrencyBlankFloor), not a warning.
	darkWarns := len(darkWitnesses) > 0 && len(weakCoSigns) > 0 && len(darkClusters) < RegimeCurrencyBlankFloor
	confirmed := append([]string(nil), raw...)
	state := map[string]string{}
	for _, row := range rows {
		isWitness := rpc.RegimeIndicatorRole(row.indicator) == rpc.RegimeRoleWitness
		if row.band == "red" {
			switch {
			case !isWitness && !stands && darkWarns:
				// Beside a witness nobody can read the co-sign is what the
				// warning names: weak, not context.
				state[row.indicator] = rpc.RegimeRedWeak
			case !isWitness && !stands:
				state[row.indicator] = rpc.RegimeRedContext
			case row.eligible:
				state[row.indicator] = rpc.RegimeRedCounts
			default:
				state[row.indicator] = rpc.RegimeRedWaiting
			}
		}
		// An eligible red makes its cluster eligible, except the proxy's
		// inside the credit cluster with no witness standing: it cannot make
		// a cash red that may not confirm into one that does.
		if row.eligible && (isWitness || stands || row.cluster != rpc.RegimeClusterCredit) {
			eligible[row.cluster] = true
		}
	}
	for i := range confirmed {
		if confirmed[i] == "red" && witness[i] != "red" && !stands {
			confirmed[i] = "yellow"
		}
	}
	// A widening of cash spreads warns from the cash row's own yellow step,
	// before the row is red: in the history replay it preceded
	// a 5% fall on 44% of 36 sessions, in five episodes. Only a current row
	// counts; an old series is a data gap, not a warning.
	widening := rpc.RegimeCurrencyMayConfirm(rpc.RegimeRowCurrency(r.CreditSpreads.Status, r.CreditSpreads.Freshness)) &&
		pctAtLeast(r.CreditSpreads.HY20DChange, rpc.RegimeCreditWideningYellowPP)
	return ClusterBands{
		Raw: raw, Confirmed: confirmed, Eligible: eligible, witness: witness, cashWidening: widening, rows: state,
		witnessEligible: witnessEligible, darkWitnesses: darkWitnesses, weakCoSigns: weakCoSigns, darkWarns: darkWarns,
		witnessRedLit: witnessRedLit, witnessStandsFresh: witnessStandsFresh,
	}
}

func redEligible(meta rpc.RegimeIndicatorMeta) bool {
	return meta.Band == "red" && meta.Eligibility != nil && meta.Eligibility.Eligible
}

// gammaRedEligible additionally requires the rankability gate the gamma vote
// has always had — context_only/blocked/unavailable gamma is awareness
// evidence, not confirmation, regardless of its band.
func gammaRedEligible(g rpc.RegimeGammaZero) bool {
	return rankableLifecycleGammaBand(g) == "red" && g.Eligibility != nil && g.Eligibility.Eligible
}

// ApplyClusterTallies fills the cluster-level counts on a composite
// from the shared combination — the daemon and tests
// all populate composites through this one function. Row-level counts
// (GreenCount etc.) remain the caller's concern; Verdict is set afterwards
// via Headline once the lifecycle stage is known.
func ApplyClusterTallies(c *rpc.RegimeComposite, cb ClusterBands) {
	if c == nil {
		return
	}
	c.ClusterGreenCount, c.ClusterYellowCount, c.ClusterRedCount = 0, 0, 0
	c.ClusterRankedCount, c.ClusterUnrankedCount = 0, 0
	for _, band := range cb.Confirmed {
		switch band {
		case "green":
			c.ClusterGreenCount++
			c.ClusterRankedCount++
		case "yellow":
			c.ClusterYellowCount++
			c.ClusterRankedCount++
		case "red":
			c.ClusterRedCount++
			c.ClusterRankedCount++
		default:
			c.ClusterUnrankedCount++
		}
	}
	c.ClusterEligibleRedCount = cb.EligibleRedCount()
	c.ClusterProvisionalRedCount = cb.provisionalWitnessCount()
}

// Headline is the single wording table for the regime headline. Both
// composite.verdict and posture.label render this string; the CLI, MCP, and
// SPA all show the served value. First match wins.
func Headline(c rpc.RegimeComposite, stage string) string {
	switch {
	case strings.EqualFold(strings.TrimSpace(stage), rpc.LifecycleDataQuality):
		return "Market state undefined — data incomplete"
	case c.ClusterRankedCount == 0:
		return "No usable signal yet"
	case c.ClusterRankedCount < rpc.RegimeVerdictFloor:
		return "Insufficient signal — too few inputs ready"
	case c.ClusterUnrankedCount == 0 && c.ClusterEligibleRedCount == c.ClusterRankedCount:
		return "Full risk-off conditions"
	case c.ClusterEligibleRedCount >= 3:
		return "Broad stress regime"
	case stageConfirmsStress(stage):
		return "Confirmed stress regime"
	// A calm stage keeps the calm headline: whatever is red or yellow there
	// is a co-sign with no stress witness beside it, shown as context.
	case stageCalm(stage):
		return "Normal regime"
	case c.ClusterRedCount >= 1 || c.ClusterEligibleRedCount >= 1:
		return "Stress signal present"
	// A provisional witness warns without confirming: a witness red the
	// cluster logic held back for depth, persistence or corroboration, or
	// cash credit widening. The headline must not read louder than the
	// composite's own verdict.
	case c.ClusterProvisionalRedCount == 1:
		return "Watch: one unconfirmed stress signal"
	case c.ClusterProvisionalRedCount > 1:
		return "Watch: unconfirmed stress signals"
	case c.ClusterYellowCount >= 3:
		return "Elevated stress watch"
	default:
		return "Normal regime"
	}
}

func stageCalm(stage string) bool {
	switch strings.ToLower(strings.TrimSpace(stage)) {
	case rpc.LifecycleQuiet, rpc.LifecycleOpportunity, rpc.LifecycleStabilization:
		return true
	default:
		return false
	}
}

func stageConfirmsStress(stage string) bool {
	switch strings.ToLower(strings.TrimSpace(stage)) {
	case rpc.LifecycleConfirmedStress, rpc.LifecyclePanic:
		return true
	default:
		return false
	}
}

const regimeClusterCount = 6

func regimeCurrencyClass(class string) string {
	return strings.ToLower(strings.TrimSpace(class))
}

func cleanSorted(values []string) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			out = append(out, s)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func semanticFingerprint(version string, projection any) rpc.Fingerprint {
	b, _ := json.Marshal(projection)
	sum := sha256.Sum256(b)
	return rpc.Fingerprint{
		Version: version,
		Key:     "sha256:" + hex.EncodeToString(sum[:]),
	}
}
