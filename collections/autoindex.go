package collections

import (
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/PelicanPlatform/classad/collections/vm"
	"github.com/PelicanPlatform/classad/collections/wire"
)

// Auto-index detection, step 1 (advisory). Two signals drive index suggestions:
//
//   - Query demand: how often queries filter on each attribute, split by operator
//     class (equality/membership vs range). Recorded cheaply on every Query from
//     the planner's probes, so it accrues even before any index exists.
//   - Data profile: a sample of live ads, giving each attribute's presence, its
//     dominant literal kind (string vs numeric vs non-literal), and a bounded
//     distinct-value count.
//
// SuggestIndexes combines them into recommended CategoricalAttrs / ValueAttrs.
// Applying suggestions is left to the caller (via New); dynamic add/drop is a
// later step.

// demandCounts tallies how often queries probe one attribute.
type demandCounts struct {
	eq  atomic.Int64 // == / != / in
	rng atomic.Int64 // < <= > >=
	// reads counts how often the workload pulls this attribute's value OUT OF A STORED
	// RECORD, which drives the hot set and the columnar hot tier -- an attribute the
	// workload actually touches is worth front-loading, unlike one that is merely
	// present in every ad (which would make all attributes look equally "hot"). See
	// recordReads for exactly what counts.
	reads atomic.Int64
}

// demandTracker records per-attribute query demand, keyed by folded (case-
// insensitive) attribute name so it needs no interning and is safe for concurrent
// queries.
type demandTracker struct {
	m sync.Map // foldedName(string) -> *demandCounts

	// total and observedNanos answer a question the per-attribute counters cannot: whether
	// a zero means "queried by nobody" or "we have not been watching long enough to say".
	// Acting on the second as if it were the first drops the whole auto-index set and
	// rebuilds it as traffic returns -- on a large table, an expensive way to arrive back
	// where it started.
	total atomic.Int64
	// startedUnix marks the current session; observedNanos accumulates the sessions before
	// it, so observation survives a restart (see demand_persist.go) while the downtime
	// between sessions is not counted as time spent watching.
	startedUnix   atomic.Int64
	observedNanos atomic.Int64
	// lastDecayUnix is when the counters were last scaled down, so decay is charged for
	// elapsed time rather than per call.
	lastDecayUnix atomic.Int64

	// tuples counts the attribute TUPLES whose equalities arrive in ONE conjunction, which
	// is the demand a composite index answers and the thing the per-attribute counters
	// above cannot distinguish from two unrelated queries. tupleN bounds the map, which
	// unlike the per-attribute one is not bounded by the schema. See compositedemand.go.
	tuples sync.Map // tuple key (folded names, sorted, NUL-joined) -> *tupleCounts
	tupleN atomic.Int64
}

// hasDropEvidence reports whether the tracker has watched long enough, and seen enough
// queries, for an attribute's zero to mean anything.
func (d *demandTracker) hasDropEvidence(minQueries int64, minWindow time.Duration) bool {
	if d.total.Load() < minQueries {
		return false // an idle daemon has learned nothing about which indexes matter
	}
	return d.observedFor() >= minWindow
}

func newDemandTracker() *demandTracker {
	d := &demandTracker{}
	now := time.Now().UnixNano()
	d.startedUnix.Store(now)
	d.lastDecayUnix.Store(now)
	return d
}

func (d *demandTracker) record(probes []vm.Probe) {
	if len(probes) > 0 {
		d.total.Add(int64(len(probes)))
	}
	for _, p := range probes {
		if p.Attr == "" {
			continue // a full-text probe names no single attribute (see vm.TextProbe)
		}
		v, _ := d.m.LoadOrStore(strings.ToLower(p.Attr), &demandCounts{})
		c := v.(*demandCounts) //nolint:errcheck // the demand map is keyed by folded name and only ever holds *demandCounts
		switch p.Op {
		case "<", "<=", ">", ">=", "!<", "!<=", "!>", "!>=":
			c.rng.Add(1) // the negated orderings are range-shaped demand too
		default: // ==, !=, in
			c.eq.Add(1)
		}
	}
	// The same probes, read as a conjunction rather than one at a time: which attributes
	// this query pinned TOGETHER. Every caller hands record one conjunction's probes.
	d.recordTuple(probes)
}

// recordReads tallies one access to each named attribute, for hot-set and hot-tier
// ranking.
//
// WHAT COUNTS AS AN ACCESS. A scan pulls an attribute's value out of a stored record
// for one of two reasons, and BOTH count:
//
//   - FILTER: the constraint expression references it, so the matcher reads it out of
//     every record the scan visits. That is q.ReadAttrs(), recorded in newQueryPlan
//     for every query-bearing path at once; for a match, the slot references.
//   - PROJECTION: it is among the attributes the scan selects, so the renderer reads
//     it out of every record that matched. Necessarily per path -- not every path has
//     a projection.
//
// Both count because the two consumers of this counter make the same access cheaper
// whichever reason drove it: a hot-header attribute is found without walking the
// record whether the matcher or the renderer wants it, and an escape-free hot column
// is read without a cold-tail trip either way. A counter that saw only one reason
// would rank an attribute every query filters on below one a few queries project.
//
// An attribute in BOTH roles of one query is counted once per role, i.e. twice. That
// is deliberate -- it really is two accesses per record, so it should outrank an
// attribute touched once -- and deduplicating would cost a set allocation per scan to
// suppress a signal we want.
//
// AN EMPTY PROJECTION IS NOT EVERY ATTRIBUTE. "condor_status -l" asks for the whole
// ad; expanding that into a read of every attribute would make all of them equally
// hot and destroy the signal. A whole-ad scan records only its constraint's
// attributes. See TestWholeAdQueriesRecordNoProjectionDemand.
//
// PER QUERY, NEVER PER RECORD. Every call site fires once per query execution,
// outside the record loop. The tally stands in for "records scanned x accesses per
// record"; it does not count accesses. A call from inside a scan's per-record loop
// would be a map lookup per attribute per record -- a hot-path regression, and a
// count the ranking does not expect.
func (d *demandTracker) recordReads(names []string) {
	for _, n := range names {
		fold := strings.ToLower(n)
		// Load before LoadOrStore: after the first query naming an attribute every
		// later one hits, and LoadOrStore would heap-allocate a demandCounts on each
		// of them only to discard it. This runs on every scan, so the throwaway is
		// worth not making.
		v, ok := d.m.Load(fold)
		if !ok {
			v, _ = d.m.LoadOrStore(fold, &demandCounts{})
		}
		v.(*demandCounts).reads.Add(1) //nolint:errcheck // the demand map is keyed by folded name and only ever holds *demandCounts
	}
}

// defaultSampleMax is how many live ads a profiling pass draws when the caller names no
// bound. It is a COUNT of ads, which is what the decisions downstream of it need: presence
// fractions and literal-kind dominance get noisy on a few dozen records however fat those
// records happen to be.
const defaultSampleMax = 4096

// maxDistinctSample bounds the per-attribute distinct-value set kept while profiling, so a
// caller that asks for a very large sample cannot turn one high-cardinality attribute into
// an unbounded map. It is deliberately NOT defaultSampleMax: a sample of n ads can yield at
// most n distinct values of any one attribute, so a ceiling equal to the sample bound can
// only be reached by an attribute that is distinct in EVERY sampled ad -- at which point
// the sample has run out at the same moment the set has, and the overflow that raises the
// flag never arrives. Setting the two to one number is what made the flag unraisable at the
// size actually used. Keeping the ceiling above the default sample bound leaves it doing
// the one job it is for -- bounding memory on an oversized sample -- and leaves saying
// whether the COUNT is short to sampleBound below, which is the thing that actually binds.
const maxDistinctSample = 16384

// attrProfile is one attribute's shape across the sampled ads.
type attrProfile struct {
	name     string // first-seen original-case spelling (for display)
	present  int
	strCount int
	numCount int // int/real/bool literals (index-normalized to float64)
	other    int // undefined/error literals, or non-literal (expression/list/record)
	distinct map[string]struct{}
	capped   bool

	// presentHalf and distinctHalf are this attribute's two counters as they stood after the
	// first half of the sampled ads. They are what sampleBound reads; see it for why a
	// snapshot taken halfway answers a question the final counts cannot.
	presentHalf  int
	distinctHalf int
}

func (p *attrProfile) addDistinct(k string) {
	if p.capped {
		return
	}
	if len(p.distinct) >= maxDistinctSample {
		p.capped = true
		return
	}
	p.distinct[k] = struct{}{}
}

// sampleBoundGrowthDivisor sets how fast the second half of the sample must still be
// turning up NEW values for the count to be called sample-bound: a new value in at least
// one ad in sampleBoundGrowthDivisor. The two regimes are far apart on real data -- a
// near-unique attribute adds a new value in nearly every ad of the second half, a settled
// one adds none or a handful out of thousands -- so the threshold sits in a wide gap
// rather than on a cliff, and its exact value is not load-bearing.
const sampleBoundGrowthDivisor = 8

// sampleBound reports whether the SAMPLE, rather than the data, decided this attribute's
// distinct count -- i.e. whether len(distinct) is a materially short lower bound.
//
// The final count cannot answer that on its own. An attribute with 20,000 distinct values
// profiled over 4,096 ads yields ~4,077 of them, and 4,077 is neither the ceiling (so
// nothing overflowed) nor equal to the ads seen (a few ads did collide), so every terminal
// signal says "nothing was truncated" while the number is short by 79%. Two tests together
// cover it, and either one alone leaves a gap the other fills:
//
//   - NO COLLISIONS AT ALL. Every ad carrying the attribute held a different value, so the
//     sample found no repetition to suggest it had seen the whole range. This is the only
//     test that works on a handful of observations, where halves are too noisy to compare.
//   - STILL CLIMBING AT THE END. The sampler draws records at random from the recent
//     window, so the two halves of a pass are exchangeable: an attribute whose distinct set
//     has converged sees the second half contribute almost nothing new, while one still
//     bounded by the sample keeps adding values right to the last ad. This is what catches
//     a near-unique attribute that did collide a few times, which the first test misses.
//     It costs one extra int per attribute and no extra pass.
//
// Both are deliberately one-sided. A sample can only ever UNDERSTATE a distinct count --
// every value counted was really there -- so this says "the truth is at least len(distinct),
// and may be well above it", never that the count is too high. It is also allowed to say so
// of a count that happens to be exact; a bound that is tight is still a bound, while a short
// count presented as the truth is not recoverable by its reader.
func (p *attrProfile) sampleBound() bool {
	if p.present > 0 && len(p.distinct) == p.present {
		return true // a distinct value per ad: the sample never repeated itself
	}
	secondHalfPresent := p.present - p.presentHalf
	if secondHalfPresent <= 0 {
		return false // no second half to compare against: no evidence either way
	}
	newInSecondHalf := len(p.distinct) - p.distinctHalf
	return newInSecondHalf*sampleBoundGrowthDivisor >= secondHalfPresent
}

// lowerBound reports whether DistinctValues is a lower bound rather than the count: either
// the distinct set overflowed its ceiling, or the sample ran out while the set was still
// growing. Both are one-sided in the same direction, so a caller that sees it set knows the
// truth is at least the reported number and may be far above it.
func (p *attrProfile) lowerBound() bool { return p.capped || p.sampleBound() }

// profileAttrs samples up to sampleMax live ads and profiles every attribute seen,
// keyed by folded (case-insensitive) name so it joins directly with the name-keyed
// demand map. ForEachNamed reads both encodings -- interned ids (in-memory store) and
// inline names (persistent store) -- so profiling works on a recovered collection,
// which carries no intern ids (the id-based ForEach would have yielded nothing).
func (c *Collection) profileAttrs(sampleMax int) map[string]*attrProfile {
	profiles := map[string]*attrProfile{}
	samples := c.CollectSamplesRecentN(sampleMax)
	// Where the half-sample snapshot is taken. The sampler draws at random, so the first
	// half is a sample of the same window the whole pass is -- which is what lets
	// sampleBound read the two halves as comparable.
	half := len(samples) / 2
	for i, w := range samples {
		if i == half {
			for _, p := range profiles {
				p.presentHalf, p.distinctHalf = p.present, len(p.distinct)
			}
		}
		wire.Ad(w).ForEachNamed(c.intern, func(name string, node []byte) bool {
			fold := strings.ToLower(name)
			p := profiles[fold]
			if p == nil {
				p = &attrProfile{name: name, distinct: map[string]struct{}{}}
				profiles[fold] = p
			}
			p.present++
			lit, ok := scalarValue(node) // an old-form negative number is a number
			if !ok {
				p.other++ // expression / list / record
				return true
			}
			switch lit.Kind {
			case wire.LitString:
				p.strCount++
				p.addDistinct(strings.ToLower(lit.Str))
			case wire.LitInt, wire.LitReal, wire.LitBool:
				p.numCount++
				p.addDistinct(numKey(lit))
			default: // undefined / error literal
				p.other++
			}
			return true
		})
	}
	return profiles
}

// numKey canonicalizes a numeric literal to the float64 the value index would key
// on (matching int/real/bool normalization), for distinct counting.
func numKey(lit wire.Literal) string {
	var f float64
	switch lit.Kind {
	case wire.LitInt:
		f = float64(lit.Int)
	case wire.LitReal:
		f = lit.Real
	case wire.LitBool:
		if lit.Bool {
			f = 1
		}
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

// IndexSuggestion recommends indexing one attribute, with the rationale (the two
// signals) so the decision is explainable.
type IndexSuggestion struct {
	Attr string // canonical (first-seen) attribute name
	Kind string // "categorical" (string equality/membership) or "value" (numeric + range)

	QueriesEq    int64 // equality/membership probes observed
	QueriesRange int64 // range probes observed

	SampledPresent int     // sampled ads with this attribute present
	StringFrac     float64 // fraction of present values that are string literals
	NumericFrac    float64 // fraction that are numeric literals

	// DistinctValues is how many distinct values the attribute took across the
	// SampledPresent ads, and Capped says whether that is the count or a floor under it.
	//
	// Capped is one-sided: a sample can only understate a distinct count, so when it is
	// set the truth is at least DistinctValues and may be far above -- on a 20,000-slot
	// pool a per-slot attribute reports a few thousand against a true count of ~20,000.
	// It is set when the sample ran out while the attribute's distinct set was still
	// growing, and when the distinct set overflowed its own ceiling; the first is what
	// binds at the sample sizes callers actually pass.
	//
	// Absence is not a small count: an attribute no sampled ad carried is not suggested
	// at all, so DistinctValues == 0 here cannot mean "never seen". SampledPresent is the
	// population the count describes.
	//
	// Neither field decides anything. The Kind below is chosen from literal-kind
	// dominance and observed demand; these two are the rationale a reader needs to judge
	// what an index on this attribute would cost, which is why their honesty matters even
	// though no branch reads them.
	DistinctValues int
	Capped         bool
}

// suggestion policy thresholds.
const (
	// a value must be this dominant a literal kind for the attribute to be indexable
	// as that kind; below it the attribute is too mixed / too many exceptions.
	kindDominanceFrac = 0.8

	// defaultBudgetSlackBytes is the absolute leeway over the index memory high
	// watermark before AutoTune trims -- so a small overage does not cause churn. Used
	// when AutoTuneOptions.BudgetSlackBytes is 0.
	defaultBudgetSlackBytes = 10 << 20 // 10 MiB
	// defaultDropWindow and defaultDropMinQueries are the evidence an unused-drop needs.
	// The window outlasts a restart plus the first maintenance ticks, so a daemon that has
	// just come up never concludes its indexes are unwanted; the query floor stops an idle
	// daemon concluding anything at all.
	defaultDropWindow     = time.Hour
	defaultDropMinQueries = 100
)

// RecordDemand notes the attributes a constraint filters on (for SuggestIndexes)
// without running a scan. Query records demand automatically; this is for callers that
// filter outside the normal scan path -- e.g. cross-table MATCH applying a resource-side
// (WHERE TARGET) constraint to already-matched candidates -- so those attributes still
// surface as index suggestions.
func (c *Collection) RecordDemand(probes []vm.Probe) { c.demand.record(probes) }

// hasUnindexedDemand reports whether any attribute has been queried with an operator an index
// could answer and is not already indexed -- the precondition for SuggestIndexes returning
// anything at all. It reads the demand map and the index spec only; no record is decoded.
func (c *Collection) hasUnindexedDemand() bool {
	found := false
	c.demand.m.Range(func(k, v any) bool {
		d := v.(*demandCounts) //nolint:errcheck // the demand map is keyed by folded name and only ever holds *demandCounts
		if d.eq.Load() == 0 && d.rng.Load() == 0 {
			return true // read-only demand drives the hot set, never an index suggestion
		}
		if c.alreadyIndexedName(k.(string)) { //nolint:errcheck // demand keys are already folded
			return true
		}
		found = true
		return false
	})
	return found
}

// SuggestIndexes recommends value/categorical indexes from observed query demand
// and a sample of up to sampleMax live ads. It is advisory: apply the returned
// CategoricalAttrs/ValueAttrs via New (or a future dynamic Reindex). Attributes
// already indexed are not re-suggested. Results are ordered by demand, most first.
func (c *Collection) SuggestIndexes(sampleMax int) []IndexSuggestion {
	// Nothing below can suggest an attribute that is not both demanded and unindexed, so when
	// there is no such attribute the answer is empty whatever the sample says -- and the sample
	// is the expensive half, decoding up to sampleMax records to profile their attributes. That
	// was paid unconditionally, including by a daemon that had just come up with an empty demand
	// map and could only ever have returned nil.
	if !c.hasUnindexedDemand() {
		return nil
	}
	profiles := c.profileAttrs(sampleMax)
	var out []IndexSuggestion
	c.demand.m.Range(func(k, v any) bool {
		d := v.(*demandCounts) //nolint:errcheck // the demand map is keyed by folded name and only ever holds *demandCounts
		eq, rng := d.eq.Load(), d.rng.Load()
		if eq == 0 && rng == 0 {
			return true
		}
		fold := k.(string) //nolint:errcheck // demand keys are already folded
		p := profiles[fold]
		if p == nil || p.present == 0 {
			return true // queried a name no sampled ad had -> nothing to index
		}
		if c.alreadyIndexedName(fold) {
			return true
		}
		strFrac := float64(p.strCount) / float64(p.present)
		numFrac := float64(p.numCount) / float64(p.present)
		base := IndexSuggestion{
			Attr: p.name, QueriesEq: eq, QueriesRange: rng,
			SampledPresent: p.present, StringFrac: strFrac, NumericFrac: numFrac,
			DistinctValues: len(p.distinct), Capped: p.lowerBound(),
		}
		switch {
		case strFrac >= kindDominanceFrac && eq > 0:
			base.Kind = "categorical"
			out = append(out, base)
		case numFrac >= kindDominanceFrac && (eq > 0 || rng > 0):
			base.Kind = "value"
			out = append(out, base)
		}
		return true
	})
	sort.Slice(out, func(i, j int) bool {
		di := out[i].QueriesEq + out[i].QueriesRange
		dj := out[j].QueriesEq + out[j].QueriesRange
		if di != dj {
			return di > dj
		}
		return out[i].Attr < out[j].Attr
	})
	return out
}

// DropSuggestion recommends removing one configured index, with the rationale.
type DropSuggestion struct {
	Attr   string // canonical attribute name
	Kind   string // "categorical" or "value" (how it is currently indexed)
	Reason string // "unused" (never queried) or "low-cardinality" (no pruning power)

	QueriesEq      int64
	QueriesRange   int64
	SampledPresent int
	// DistinctValues and Capped read exactly as IndexSuggestion's do: a count over
	// SampledPresent ads, and whether that count is only a floor.
	DistinctValues int
	Capped         bool
}

// SuggestDrops recommends configured indexes to remove, from observed query demand
// and a sample of up to sampleMax live ads. It flags two cases: an index no query
// has ever filtered on ("unused"), and one whose sampled values are effectively
// constant ("low-cardinality", ≤1 distinct value — the index cannot prune). It is
// advisory: apply via DropIndex. Demand is cumulative since the collection was
// created, so give a workload time to run before trusting "unused".
func (c *Collection) SuggestDrops(sampleMax int) []DropSuggestion {
	spec := c.spec.Load()
	if !spec.any() {
		return nil
	}
	profiles := c.profileAttrs(sampleMax)
	var out []DropSuggestion
	// A configured index's attribute name in either mode: inline specs key by folded
	// name (reverse nameToID), interned specs by id (resolve via intern).
	foldName := func(id uint32) (string, bool) {
		if spec.inline {
			for n, sid := range spec.nameToID {
				if sid == id {
					return n, true // n is folded
				}
			}
			return "", false
		}
		if nm, ok := c.intern.Name(id); ok {
			return strings.ToLower(nm), true
		}
		return "", false
	}
	consider := func(id uint32, kind string) {
		fold, ok := foldName(id)
		if !ok {
			return
		}
		p := profiles[fold]
		display := fold
		if p != nil && p.name != "" {
			display = p.name
		}
		var eq, rng int64
		if v, ok := c.demand.m.Load(fold); ok {
			d := v.(*demandCounts) //nolint:errcheck // the demand map is keyed by folded name and only ever holds *demandCounts
			eq, rng = d.eq.Load(), d.rng.Load()
		}
		ds := DropSuggestion{Attr: display, Kind: kind, QueriesEq: eq, QueriesRange: rng}
		if p != nil {
			ds.SampledPresent, ds.DistinctValues, ds.Capped = p.present, len(p.distinct), p.lowerBound()
		}
		switch {
		case eq == 0 && rng == 0:
			ds.Reason = "unused"
		// No !Capped term. Carrying one would change what this rule reports, and dropping it
		// does not, which is the opposite of how it reads.
		//
		// Against the old meaning of the flag -- the distinct SET hit its ceiling -- the term
		// could never discriminate anything: a set at its ceiling holds thousands of values and
		// the test beside it demands at most one, so no profile could satisfy both. Removing it
		// therefore leaves every suggestion this rule has ever made exactly as it was.
		//
		// Against the new meaning -- the count is a FLOOR, for either reason -- the term would
		// start suppressing cases, and precisely the wrong ones. An attribute carried by only a
		// handful of ads that all agree on one value is both single-valued and short, so it is
		// flagged, and requiring the flag clear would silently drop it from the report.
		//
		// What the rule needs is not that the count be complete but that the one value seen be
		// the whole story, and SampledPresent is what carries that: thousands of ads agreeing is
		// strong evidence, four ads agreeing is not. Weighing it is the reader's, since this is
		// advisory and AutoTune never acts on low-cardinality.
		case ds.SampledPresent > 0 && ds.DistinctValues <= 1:
			ds.Reason = "low-cardinality"
		default:
			return
		}
		out = append(out, ds)
	}
	for _, id := range spec.catIDs {
		consider(id, "categorical")
	}
	for _, id := range spec.valIDs {
		consider(id, "value")
	}
	// Unused before low-cardinality, then by name — stable and easy to read.
	sort.Slice(out, func(i, j int) bool {
		if out[i].Reason != out[j].Reason {
			return out[i].Reason == "unused"
		}
		return out[i].Attr < out[j].Attr
	})
	return out
}

// AutoTuneOptions configures AutoTune.
type AutoTuneOptions struct {
	// SampleMax caps the ads profiled. Default defaultSampleMax.
	SampleMax int
	// MinDemand is the minimum equality+range probe count for an attribute to be
	// added as an index. Default 1 (any observed demand).
	MinDemand int64
	// DropUnused, if set, drops AUTO-created indexes that no query has filtered on
	// ("unused"). Off by default so AutoTune never removes an index a workload has
	// simply not exercised yet. Human-created indexes and low-cardinality indexes are
	// never auto-dropped (SuggestDrops reports them for manual review).
	//
	// Two guards keep this from thrashing, because rebuilding a dropped index is far more
	// expensive than carrying an idle one:
	//
	//   - It requires EVIDENCE. Demand counters are process-local and never decay, so
	//     right after a restart every attribute reads zero; dropping on that would discard
	//     the whole auto set on every restart and rebuild it as traffic returns. Nothing is
	//     dropped until the tracker has watched for DropUnusedMinWindow and seen at least
	//     DropUnusedMinQueries probes.
	//   - When a memory budget is configured it defers to it entirely. An unused index
	//     that fits costs little, and budgetTrim already evicts least-demanded first when
	//     space is actually short -- with hysteresis, which dropping on "unused" alone has
	//     none of. Reclaim when you need the room, not merely because you could.
	DropUnused bool
	// DropUnusedMinWindow and DropUnusedMinQueries are how much observation makes a zero
	// meaningful. Defaults: defaultDropWindow and defaultDropMinQueries. Negative values
	// waive the requirement (as with BudgetSlackBytes), which is for tests and for a caller
	// who has its own evidence that an index is unwanted.
	DropUnusedMinWindow  time.Duration
	DropUnusedMinQueries int64
	// BudgetHighFrac / BudgetLowFrac, when BudgetHighFrac > 0, bound index memory as a
	// fraction of the live data bytes: AutoTune stops adding demand-driven indexes once
	// index bytes reach the high mark, and trims the least-used AUTO indexes (never
	// human-created ones) until index bytes fall below BudgetLowFrac. This is a high/low-
	// watermark with hysteresis: grow until over the high mark, trim back to the low
	// mark. 0 disables the budget (unbounded). BudgetLowFrac defaults to 0.7*BudgetHighFrac.
	BudgetHighFrac float64
	BudgetLowFrac  float64
	// BudgetSlackBytes is absolute leeway on top of the high watermark: index bytes may
	// exceed BudgetHighFrac by up to this many bytes before any trim triggers, so a small
	// overage (or a small database, where the percentage is tiny in absolute terms) does
	// not cause churn. 0 uses defaultBudgetSlackBytes (10 MiB); set a negative value for
	// no slack (trim exactly at the fraction).
	BudgetSlackBytes int64
	// Reindex, if set, calls Reindex after applying changes so the new/removed
	// indexes take effect immediately instead of at the caller's next Reindex.
	Reindex bool
}

// AutoTuneChange records one add/drop AutoTune applied.
type AutoTuneChange struct {
	Attr, Kind, Action, Reason string // Action: "add" | "drop"
}

// AutoTuneResult reports what AutoTune changed.
type AutoTuneResult struct {
	Changes []AutoTuneChange
	Changed bool
}

// AutoTune applies the advisory signals: it adds the demand-driven indexes from
// SuggestIndexes (those at or above MinDemand) and, if DropUnused is set, drops the
// unused ones from SuggestDrops. It is the "make it so" companion to the SuggestX
// methods — call it on whatever schedule you like (e.g. alongside Reindex). All
// suggestions are computed from one consistent snapshot before any change is
// applied.
func (c *Collection) AutoTune(opts AutoTuneOptions) AutoTuneResult {
	if opts.SampleMax <= 0 {
		opts.SampleMax = defaultSampleMax
	}
	minDemand := opts.MinDemand
	if minDemand < 1 {
		minDemand = 1
	}
	adds := c.SuggestIndexes(opts.SampleMax)
	compAdds := c.SuggestComposites()
	// Unused-drops are the churn-prone path: they run on demand counters alone, with no
	// hysteresis. Gate them on evidence, and stand down entirely when a memory budget is
	// configured -- the budget trim below reclaims the same indexes when space is actually
	// short, and only then.
	var drops []DropSuggestion
	var compDrops []CompositeDropSuggestion
	if opts.DropUnused && opts.BudgetHighFrac <= 0 {
		window := opts.DropUnusedMinWindow
		if window == 0 {
			window = defaultDropWindow
		} else if window < 0 {
			window = 0
		}
		minQ := opts.DropUnusedMinQueries
		if minQ == 0 {
			minQ = defaultDropMinQueries
		} else if minQ < 0 {
			minQ = 0
		}
		if c.demand.hasDropEvidence(minQ, window) {
			drops = c.SuggestDrops(opts.SampleMax)
			compDrops = c.SuggestCompositeDrops()
		}
	}

	slack := opts.BudgetSlackBytes
	if slack == 0 {
		slack = defaultBudgetSlackBytes
	} else if slack < 0 {
		slack = 0
	}

	var res AutoTuneResult
	// Growth is gated by the memory budget: skip adds when index bytes already reach the
	// high watermark (plus the absolute slack); the trim phase below brings us back to low.
	underBudget := true
	if opts.BudgetHighFrac > 0 {
		sz := c.IndexSizes()
		highBytes := int64(opts.BudgetHighFrac*float64(sz.DataBytes)) + slack
		underBudget = sz.DataBytes <= 0 || sz.TotalBytes < highBytes
	}
	var cat, val []string
	if underBudget {
		for _, s := range adds {
			if s.QueriesEq+s.QueriesRange < minDemand {
				continue
			}
			if s.Kind == "categorical" {
				cat = append(cat, s.Attr)
			} else {
				val = append(val, s.Attr)
			}
			res.Changes = append(res.Changes, AutoTuneChange{s.Attr, s.Kind, "add", "demand"})
		}
		if len(cat) > 0 || len(val) > 0 {
			res.Changed = c.addIndexAuto(cat, val) || res.Changed
		}
		// Composites are suggested only over components that were ALREADY indexed before
		// this pass (SuggestComposites), so a tuple whose components were just added above
		// lands on the next pass, not this one. The suggestions were computed from the
		// pre-change snapshot, so that is automatic rather than something to arrange.
		var tuples [][]string
		for _, s := range compAdds {
			if s.Queries < minDemand {
				continue
			}
			tuples = append(tuples, s.Attrs)
		}
		for _, t := range c.addCompositesAuto(tuples) {
			res.Changes = append(res.Changes, AutoTuneChange{strings.Join(t, "+"), "composite", "add", "demand"})
			res.Changed = true
		}
	}

	var dropNames []string
	for _, d := range drops {
		if d.Reason != "unused" {
			continue // never auto-drop on low-cardinality alone
		}
		if !c.spec.Load().isAutoName(c, d.Attr) {
			continue // never auto-drop a human-created index
		}
		dropNames = append(dropNames, d.Attr)
		res.Changes = append(res.Changes, AutoTuneChange{d.Attr, d.Kind, "drop", d.Reason})
	}
	if len(dropNames) > 0 {
		res.Changed = c.DropIndex(dropNames...) || res.Changed
	}

	var dropLabels []string
	for _, d := range compDrops {
		if d.Reason != "unused" || !d.Auto {
			continue // never auto-drop a human-configured composite
		}
		dropLabels = append(dropLabels, d.Label)
		res.Changes = append(res.Changes, AutoTuneChange{d.Label, "composite", "drop", d.Reason})
	}
	if len(dropLabels) > 0 {
		res.Changed = c.dropComposites(dropLabels...) || res.Changed
	}

	// Budget trim: if over the high watermark (plus slack), drop the least-valuable AUTO
	// indexes (fewest queries, then largest bytes) until under the low watermark.
	if opts.BudgetHighFrac > 0 {
		lowFrac := opts.BudgetLowFrac
		if lowFrac <= 0 {
			lowFrac = 0.7 * opts.BudgetHighFrac
		}
		for _, d := range c.budgetTrim(opts.BudgetHighFrac, lowFrac, slack) {
			res.Changes = append(res.Changes, AutoTuneChange{d.Attr, d.Kind, "drop", "over-budget"})
			if d.Kind == "composite" {
				// A composite is named by its tuple, not an attribute, so DropIndex would
				// find nothing and silently leave the bytes the trim has already counted as
				// freed. It may also be gone already, dropped along with a component index
				// earlier in this loop (pruneComposites), which dropComposites reports as
				// no change.
				res.Changed = c.dropComposites(d.Attr) || res.Changed
				continue
			}
			res.Changed = c.DropIndex(d.Attr) || res.Changed
		}
	}

	if opts.Reindex && res.Changed {
		c.Reindex()
	}
	return res
}

// budgetTrim selects AUTO indexes to drop so total index bytes fall from above highFrac
// to below lowFrac of the live data bytes. It never selects a human-created index, and
// picks the least-valuable first: fewest observed queries, then largest bytes (free the
// most memory soonest). It only selects; the caller applies the drops.
func (c *Collection) budgetTrim(highFrac, lowFrac float64, slackBytes int64) []IndexSize {
	sz := c.IndexSizes()
	if sz.DataBytes <= 0 {
		return nil
	}
	highBytes := int64(highFrac*float64(sz.DataBytes)) + slackBytes
	if sz.TotalBytes <= highBytes {
		return nil // within the high watermark plus slack: nothing to trim
	}
	target := int64(lowFrac * float64(sz.DataBytes))
	// Auto indexes only, ranked least-valuable first.
	var cand []IndexSize
	for _, s := range sz.PerIndex {
		if s.Auto {
			cand = append(cand, s)
		}
	}
	demandOf := func(s IndexSize) int64 {
		if s.Kind == "composite" {
			// A composite is keyed on a tuple, so its demand is the tuple counters' and not
			// any attribute's -- looking it up by name would find nothing and rank every
			// composite as the least-valuable index in the collection.
			return c.compositeDemandByLabel(s.Attr)
		}
		if v, ok := c.demand.m.Load(strings.ToLower(s.Attr)); ok {
			d := v.(*demandCounts) //nolint:errcheck // the demand map is keyed by folded name and only ever holds *demandCounts
			return d.eq.Load() + d.rng.Load()
		}
		return 0
	}
	sort.Slice(cand, func(i, j int) bool {
		di, dj := demandOf(cand[i]), demandOf(cand[j])
		if di != dj {
			return di < dj // fewest queries first
		}
		return cand[i].Bytes > cand[j].Bytes // then free the most bytes
	})
	remaining := sz.TotalBytes
	var drop []IndexSize
	for _, s := range cand {
		if remaining <= target {
			break
		}
		drop = append(drop, s)
		remaining -= s.Bytes
	}
	return drop
}

// alreadyIndexedName reports whether the folded attribute name is already indexed, in
// either index mode: an inline spec (persistent store) keys indexes by folded name via
// nameToID, an interned spec by id via the intern table.
func (c *Collection) alreadyIndexedName(fold string) bool {
	spec := c.spec.Load()
	if spec == nil {
		return false
	}
	var id uint32
	var ok bool
	if spec.inline {
		id, ok = spec.nameToID[fold]
	} else {
		id, ok = c.intern.LookupID(fold)
	}
	if !ok {
		return false
	}
	if _, inCat := spec.cat[id]; inCat {
		return true
	}
	_, ok = spec.val[id]
	return ok
}
