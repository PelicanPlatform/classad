package db

import (
	"container/heap"
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections"
	"github.com/PelicanPlatform/classad/collections/vm"
)

// THE ZONE-ORDERED TOP-K AGAINST THE ALGORITHM IT REPLACES.
//
// ArchiveTable.TopK now walks the sealed segments in zone order of the order attribute and stops at
// the first segment that cannot beat the k-th value -- in the columnar cutoff where that serves, and
// in the projection itself where it does not. Before, the cutoff scanned every segment and, where it
// declined, every matching record was projected. Both old paths are kept below as the oracle, so
// every answer here is compared with what the old code computes on the same archive.
//
// Ties: the old heap kept whichever tied rows its shape happened to leave, which differed between
// its own two paths, so it is compared on what is not a choice -- the order values, and every row
// above the k-th value. topKResult now keeps the tied rows a serial scan yields first, and the
// oracle with THAT tie rule must match the new code row for row.

// oldTopKResult is topKResult as it stood before ties were decided by scan order: a heap on the
// order value alone.
func oldTopKResult(seq func(func([]classad.Value) bool), orderIdx int, desc bool, k int, trim bool) [][]classad.Value {
	if k <= 0 {
		return nil
	}
	h := &oldValHeap{desc: desc}
	for row := range seq {
		v, err := row[orderIdx].NumberValue()
		if err != nil {
			continue
		}
		if h.Len() >= k && !h.better(v, h.rows[0].v) {
			continue
		}
		kept := oldKRow{v, append([]classad.Value(nil), row...)}
		if h.Len() < k {
			heap.Push(h, kept)
		} else {
			h.rows[0] = kept
			heap.Fix(h, 0)
		}
	}
	out := make([][]classad.Value, h.Len())
	for i := len(out) - 1; i >= 0; i-- {
		row := heap.Pop(h).(oldKRow).row
		if trim {
			row = row[:len(row)-1]
		}
		out[i] = row
	}
	return out
}

type oldKRow struct {
	v   float64
	row []classad.Value
}

type oldValHeap struct {
	rows []oldKRow
	desc bool
}

func (h *oldValHeap) Len() int { return len(h.rows) }
func (h *oldValHeap) Less(i, j int) bool {
	if h.desc {
		return h.rows[i].v < h.rows[j].v
	}
	return h.rows[i].v > h.rows[j].v
}
func (h *oldValHeap) Swap(i, j int) { h.rows[i], h.rows[j] = h.rows[j], h.rows[i] }
func (h *oldValHeap) Push(x any)    { h.rows = append(h.rows, x.(oldKRow)) }
func (h *oldValHeap) Pop() any {
	n := len(h.rows)
	x := h.rows[n-1]
	h.rows = h.rows[:n-1]
	return x
}
func (h *oldValHeap) better(v, worst float64) bool {
	if h.desc {
		return v > worst
	}
	return v < worst
}

// oldArchiveTopK is ArchiveTable.topKRunAs as it stood: the full columnar cutoff, then the augmented
// projection, or the whole projection where the cutoff declines. stable picks the tie rule.
func oldArchiveTopK(t *ArchiveTable, constraint string, attrs []string, orderAttr string, desc bool, k int, redact, stable bool) ([][]classad.Value, error) {
	proj, orderIdx, added := withOrderAttr(attrs, orderAttr)
	threshold := t.a.TopKOrderThreshold
	project := t.a.QueryProjectStats
	if redact {
		threshold = t.a.TopKOrderThresholdRedacted
		project = t.a.QueryProjectStatsRedacted
	}
	c2, _, err := topKAugment(constraint, orderAttr, desc, k, nil,
		func(q *vm.Query) (float64, int, bool) { return threshold(q, orderAttr, desc, k, nil) })
	if err != nil {
		return nil, err
	}
	if stable {
		return topKResult(project(c2, proj, nil), orderIdx, desc, k, added), nil
	}
	return oldTopKResult(project(c2, proj, nil), orderIdx, desc, k, added), nil
}

// zoRec is one appended record of the fixture.
type zoRec struct {
	id     int
	user   string
	schedd string
	cid    int64
	t      int64
	tKind  int // zoNum, zoMissing, zoString, zoExpr
}

const (
	zoNum = iota
	zoMissing
	zoString
	zoExpr
)

const zoBase = int64(1_700_000_000)

// zoRecords generates the fixture's records in append order. The phases give the sealed segments
// the zone ranges the walk has to get right:
//
//	rising    -- EnteredHistoryTime increases with the append order, in runs of equal values, so
//	             consecutive segments' ranges are disjoint (or touch at a tied value);
//	scattered -- random times over the whole span, so those segments overlap each other and the
//	             rising ones, and some records hold an expression for the time (no zone there);
//	late-old  -- a block of OLD times appended late: segments whose whole range lies below segments
//	             appended long before them;
//	tied      -- a few values just above everything else, each held by hundreds of records, so a
//	             descending top-K's k-th place is tied many ways;
//	tail      -- a short mixed run left in the unsealed segment.
//
// Every phase drops the time (missing) or stores a string for it on a few records. "rare" holds a
// handful of records spread over every phase, so filtering on it walks deep.
func zoRecords(seed int64) []zoRec {
	rng := rand.New(rand.NewSource(seed))
	var recs []zoRec
	add := func(t int64, exprOK bool) {
		r := zoRec{id: len(recs), t: t, tKind: zoNum}
		u := rng.Intn(100)
		switch {
		case u < 1:
			r.user = "rare"
		case u < 40:
			r.user = "u0"
		default:
			r.user = fmt.Sprintf("u%d", 1+rng.Intn(6))
		}
		r.schedd = fmt.Sprintf("s%d", rng.Intn(5))
		r.cid = int64(rng.Intn(1000))
		switch x := rng.Intn(100); {
		case x < 5:
			r.tKind = zoMissing
		case x < 8:
			r.tKind = zoString
		case exprOK && x < 12:
			r.tKind = zoExpr
		}
		recs = append(recs, r)
	}
	for i := 0; i < 1500; i++ { // rising
		add(zoBase+int64(i/3)*2, false)
	}
	for i := 0; i < 900; i++ { // scattered
		add(zoBase+int64(rng.Intn(1000)), true)
	}
	for i := 0; i < 500; i++ { // late-old
		add(zoBase-500+int64(rng.Intn(100)), false)
	}
	for i := 0; i < 600; i++ { // tied
		add(zoBase+1100+int64(rng.Intn(3)), false)
	}
	for i := 0; i < 60; i++ { // tail
		add(zoBase+int64(rng.Intn(1200)), true)
	}
	return recs
}

func (r zoRec) text() string {
	var t string
	switch r.tKind {
	case zoNum:
		t = fmt.Sprintf("EnteredHistoryTime = %d\n", r.t)
	case zoString:
		t = fmt.Sprintf("EnteredHistoryTime = \"%d\"\n", r.t)
	case zoExpr:
		t = "EnteredHistoryTime = CompletionDate + 0\n"
	}
	return fmt.Sprintf("Id = %d\nUser = %q\nOwner = %q\nScheddName = %q\nClusterId = %d\nProcId = %d\nCompletionDate = %d\n%s",
		r.id, r.user, r.user, r.schedd, r.cid, r.id%7, r.t, t)
}

// buildZoArchive appends recs to a history-shaped archive: zone maps on EnteredHistoryTime,
// CompletionDate and ClusterId, a value index on EnteredHistoryTime and categorical indexes on User,
// Owner and ScheddName, as a hub's history table has. columnar enables the accelerator, which the
// columnar cutoff needs.
func buildZoArchive(tb testing.TB, recs []zoRec, segSize int, columnar bool) *ArchiveTable {
	tb.Helper()
	cat, err := OpenCatalog(tb.TempDir())
	if err != nil {
		tb.Fatal(err)
	}
	hist, err := cat.CreateArchiveTable("history", ArchiveConfig{
		SegmentSize:      segSize,
		CategoricalAttrs: []string{"User", "Owner", "ScheddName"},
		ValueAttrs:       []string{"EnteredHistoryTime"},
		ZoneAttrs:        []string{"EnteredHistoryTime", "CompletionDate", "ClusterId"},
	})
	if err != nil {
		tb.Fatal(err)
	}
	for _, r := range recs {
		if err := hist.AppendOld(r.text()); err != nil {
			tb.Fatal(err)
		}
	}
	if columnar {
		hist.BuildAndEnableSchemaScan(4096, 8)
		if !hist.SchemaScanInfo().Enabled {
			tb.Fatal("schema-scan accelerator did not enable")
		}
	}
	return hist
}

// zoBounds lists each segment's EnteredHistoryTime zone [min,max] by scan rank, as the zone-ordered
// walk reports them, and how many segments the walk saw in all (bounded or not).
func zoBounds(t *testing.T, hist *ArchiveTable) (spans map[int64][2]float64, segments int) {
	t.Helper()
	q, err := vm.Parse("true")
	if err != nil {
		t.Fatal(err)
	}
	spans = map[int64][2]float64{}
	for _, desc := range []bool{false, true} {
		var st collections.ScanStats
		ok := hist.a.QueryProjectZoneOrdered(q, []string{"Id"}, "EnteredHistoryTime", desc, false, &st,
			func(b collections.ZoneBound) bool {
				s := spans[b.First.Seg]
				if desc {
					s[1] = b.Bound
				} else {
					s[0] = b.Bound
				}
				spans[b.First.Seg] = s
				return true
			},
			func(collections.ScanPos, []classad.Value) bool { return true })
		if !ok {
			t.Fatal("the zone-ordered walk declined an archive zoned on EnteredHistoryTime")
		}
		segments = st.SegmentsTotal
	}
	return spans, segments
}

func rowKey(row []classad.Value) string {
	parts := make([]string, len(row))
	for i, v := range row {
		parts[i] = v.String()
	}
	return strings.Join(parts, "|")
}

func rowsKey(rows [][]classad.Value) string {
	keys := make([]string, len(rows))
	for i, r := range rows {
		keys[i] = rowKey(r)
	}
	return strings.Join(keys, "\n")
}

// tieTolerant compares got with the old heap's answer on what the old heap decided by value: the
// order values position for position, and the rows of every value above the last. The rows at the
// last value need only be distinct rows that hold it and match (all, the full match set at it).
func tieTolerant(got, old [][]classad.Value, all map[float64]map[string]bool, orderIdx int) string {
	if len(got) != len(old) {
		return fmt.Sprintf("%d rows, old %d", len(got), len(old))
	}
	if len(got) == 0 {
		return ""
	}
	val := func(r []classad.Value) float64 { v, _ := r[orderIdx].NumberValue(); return v }
	last := val(old[len(old)-1])
	byVal := func(rows [][]classad.Value) map[float64][]string {
		m := map[float64][]string{}
		for _, r := range rows {
			m[val(r)] = append(m[val(r)], rowKey(r))
		}
		for _, ks := range m {
			sort.Strings(ks)
		}
		return m
	}
	for i := range got {
		if val(got[i]) != val(old[i]) {
			return fmt.Sprintf("value %d: %v, old %v", i, val(got[i]), val(old[i]))
		}
	}
	g, o := byVal(got), byVal(old)
	for v, ks := range o {
		if v == last {
			continue
		}
		if strings.Join(g[v], ",") != strings.Join(ks, ",") {
			return fmt.Sprintf("rows at %v differ: %v, old %v", v, g[v], ks)
		}
	}
	seen := map[string]bool{}
	for _, k := range g[last] {
		if seen[k] || !all[last][k] {
			return fmt.Sprintf("row %q at the last value %v is a duplicate or not a match", k, last)
		}
		seen[k] = true
	}
	return ""
}

// zoMatchSet projects every match in scan order: the rows with a numeric order value by value (for
// tieTolerant), how many there are, and the stable reference answer -- those rows stable-sorted by
// value, first k.
func zoMatchSet(t *testing.T, hist *ArchiveTable, constraint string, proj []string, orderIdx int, redact bool) (byVal map[float64]map[string]bool, rows [][]classad.Value) {
	t.Helper()
	q, err := vm.Parse(constraint)
	if err != nil {
		t.Fatal(err)
	}
	project := hist.a.QueryProjectStats
	if redact {
		project = hist.a.QueryProjectStatsRedacted
	}
	byVal = map[float64]map[string]bool{}
	for row := range project(q, proj, nil) {
		v, err := row[orderIdx].NumberValue()
		if err != nil || v != v {
			continue
		}
		r := append([]classad.Value(nil), row...)
		rows = append(rows, r)
		if byVal[v] == nil {
			byVal[v] = map[string]bool{}
		}
		byVal[v][rowKey(r)] = true
	}
	return byVal, rows
}

// zoReference is the answer by definition: the matches with a numeric order value, in scan order,
// stable-sorted by value, the first k, the appended order column trimmed.
func zoReference(rows [][]classad.Value, orderIdx int, desc bool, k int, trim bool) [][]classad.Value {
	s := append([][]classad.Value(nil), rows...)
	sort.SliceStable(s, func(i, j int) bool {
		a, _ := s[i][orderIdx].NumberValue()
		b, _ := s[j][orderIdx].NumberValue()
		if desc {
			return a > b
		}
		return a < b
	})
	if len(s) > k {
		s = s[:k]
	}
	if trim {
		for i, r := range s {
			s[i] = r[:len(r)-1]
		}
	}
	return s
}

// zoCoverage counts what the differential runs exercised, so the test can fail when the fixture
// stops varying something it claims to.
type zoCoverage struct {
	queries, cutoffServed, walked, stoppedEarly, deepWalks, plain int
	tiesAtCutoff, kAboveMatches, kEqualsMatches, kOne             int
	emptyMatches, desc, asc                                       int
}

// zoDiff runs one TopK both ways and reports the first difference, "" for none.
func zoDiff(t *testing.T, hist *ArchiveTable, constraint, orderAttr string, desc bool, k int, redact bool, cov *zoCoverage) string {
	t.Helper()
	attrs := []string{"Id", "User", "ScheddName"}
	proj, orderIdx, added := withOrderAttr(attrs, orderAttr)
	var got [][]classad.Value
	var st collections.ScanStats
	var err error
	if redact {
		got, st, err = hist.TopKStatsRedacted(constraint, attrs, orderAttr, desc, k)
	} else {
		got, st, err = hist.TopKStats(constraint, attrs, orderAttr, desc, k)
	}
	if err != nil {
		return "new: " + err.Error()
	}
	stable, err := oldArchiveTopK(hist, constraint, attrs, orderAttr, desc, k, redact, true)
	if err != nil {
		return "old(stable): " + err.Error()
	}
	old, err := oldArchiveTopK(hist, constraint, attrs, orderAttr, desc, k, redact, false)
	if err != nil {
		return "old: " + err.Error()
	}
	byVal, matches := zoMatchSet(t, hist, constraint, proj, orderIdx, redact)
	ref := zoReference(matches, orderIdx, desc, k, added)

	if g, w := rowsKey(got), rowsKey(stable); g != w {
		return fmt.Sprintf("differs from the old algorithm (scan-order ties):\n got  %q\n want %q", g, w)
	}
	if g, w := rowsKey(got), rowsKey(ref); g != w {
		return fmt.Sprintf("differs from the stable-sorted match set:\n got  %q\n want %q", g, w)
	}
	// The old heap's rows, with the order column, for the tie-tolerant comparison.
	oldFull, _ := oldArchiveTopK(hist, constraint, proj, orderAttr, desc, k, redact, false)
	gotFull, _ := hist.topKRunAs(constraint, proj, orderAttr, desc, k, nil, redact)
	if msg := tieTolerant(gotFull, oldFull, byVal, orderIdx); msg != "" {
		return "differs from the old heap beyond tie choice: " + msg
	}
	if len(old) != len(got) {
		return fmt.Sprintf("old heap returned %d rows, new %d", len(old), len(got))
	}

	// Coverage.
	cov.queries++
	if desc {
		cov.desc++
	} else {
		cov.asc++
	}
	q, _ := vm.Parse(constraint)
	if IsMatchAll(constraint) {
		q = nil
	}
	cutoff := hist.a.TopKOrderCutoff
	if redact {
		cutoff = hist.a.TopKOrderCutoffRedacted
	}
	switch _, _, ok := cutoff(q, orderAttr, desc, k, nil); {
	case ok:
		cov.cutoffServed++
	case orderAttr == "Id": // not zoned: the walk declines, and the plain projection serves
		cov.plain++
	default:
		cov.walked++
		if st.SegmentsOrderSkipped > 0 {
			cov.stoppedEarly++
		} else {
			cov.deepWalks++
		}
	}
	n := len(matches)
	switch {
	case n == 0:
		cov.emptyMatches++
	case k > n:
		cov.kAboveMatches++
	case k == n:
		cov.kEqualsMatches++
	}
	if k == 1 {
		cov.kOne++
	}
	if n > k && len(gotFull) == k {
		val := func(r []classad.Value) float64 { v, _ := r[orderIdx].NumberValue(); return v }
		kth, atKth := val(gotFull[k-1]), 0
		for _, r := range gotFull {
			if val(r) == kth {
				atKth++
			}
		}
		if len(byVal[kth]) > atKth {
			cov.tiesAtCutoff++ // more matches hold the k-th value than the answer has room for
		}
	}
	return ""
}

var zoConstraints = []string{
	"true",
	"EnteredHistoryTime >= 1700000600",
	"ClusterId < 300",
	"ClusterId == 17",
	`User == "u1"`,
	`User == "rare"`,
	`User == "nobody"`,
	`User == "u2" && (ScheddName == "s1" || ScheddName == "s3")`,
	`(User == "u0" && (ScheddName == "s0" || ScheddName == "s2" || ScheddName == "s4")) && EnteredHistoryTime >= 1700000300`,
	`EnteredHistoryTime isnt undefined && strcmp(ScheddName, "s2") < 0`,
	`ScheddName == "s1" && ClusterId > 100`,
}

// runZoDiff runs the differential matrix over hist and returns the coverage and every difference.
func runZoDiff(t *testing.T, hist *ArchiveTable, redacts []bool) (zoCoverage, []string) {
	t.Helper()
	var cov zoCoverage
	var diffs []string
	for _, constraint := range zoConstraints {
		for _, orderAttr := range []string{"EnteredHistoryTime", "ClusterId", "Id"} {
			proj, orderIdx, _ := withOrderAttr([]string{"Id", "User", "ScheddName"}, orderAttr)
			_, matches := zoMatchSet(t, hist, constraint, proj, orderIdx, false)
			n := len(matches)
			for _, k := range []int{1, 5, 51, n, n + 3} {
				if k <= 0 {
					continue
				}
				for _, desc := range []bool{true, false} {
					for _, redact := range redacts {
						if msg := zoDiff(t, hist, constraint, orderAttr, desc, k, redact, &cov); msg != "" {
							diffs = append(diffs, fmt.Sprintf("%s ORDER BY %s desc=%v k=%d redact=%v: %s", constraint, orderAttr, desc, k, redact, msg))
						}
					}
				}
			}
		}
	}
	return cov, diffs
}

// TestArchiveTopKZoneOrderMatchesOld is the differential test: randomized archives, every constraint,
// order attribute, k and direction above, columnar on and off, entitled and redacted, each answer
// compared with the old algorithm.
func TestArchiveTopKZoneOrderMatchesOld(t *testing.T) {
	var total zoCoverage
	for _, seed := range []int64{1, 2} {
		recs := zoRecords(seed)
		for _, columnar := range []bool{false, true} {
			hist := buildZoArchive(t, recs, 1<<14, columnar)

			// The fixture varies what it claims to: bounded segments that overlap and that are
			// disjoint, one whose range lies wholly below one appended before it, and segments with
			// no bound (the unsealed tail, and those holding an expression for the time).
			spans, segments := zoBounds(t, hist)
			overlap, disjoint, outOfOrder := 0, 0, 0
			ranks := make([]int64, 0, len(spans))
			for r := range spans {
				ranks = append(ranks, r)
			}
			sort.Slice(ranks, func(i, j int) bool { return ranks[i] < ranks[j] })
			for i, a := range ranks {
				for _, b := range ranks[i+1:] {
					sa, sb := spans[a], spans[b]
					if sa[1] < sb[0] || sb[1] < sa[0] {
						disjoint++
					} else {
						overlap++
					}
					if sb[1] < sa[0] {
						outOfOrder++
					}
				}
			}
			unbounded := segments - len(spans)
			t.Logf("seed %d columnar=%v: %d segments, %d bounded (%d overlapping pairs, %d disjoint, %d out of order), %d unbounded",
				seed, columnar, segments, len(spans), overlap, disjoint, outOfOrder, unbounded)
			if len(spans) < 20 || overlap == 0 || disjoint == 0 || outOfOrder == 0 || unbounded < 2 {
				t.Fatalf("fixture does not vary the segment ranges it claims to")
			}

			redacts := []bool{false}
			if columnar {
				redacts = []bool{false, true}
			}
			cov, diffs := runZoDiff(t, hist, redacts)
			for i, d := range diffs {
				if i == 10 {
					t.Errorf("... and %d more", len(diffs)-10)
					break
				}
				t.Error(d)
			}
			total.queries += cov.queries
			total.cutoffServed += cov.cutoffServed
			total.walked += cov.walked
			total.stoppedEarly += cov.stoppedEarly
			total.deepWalks += cov.deepWalks
			total.plain += cov.plain
			total.tiesAtCutoff += cov.tiesAtCutoff
			total.kAboveMatches += cov.kAboveMatches
			total.kEqualsMatches += cov.kEqualsMatches
			total.kOne += cov.kOne
			total.emptyMatches += cov.emptyMatches
			total.desc += cov.desc
			total.asc += cov.asc
		}
	}
	t.Logf("coverage: %+v", total)
	// Each of these must have happened somewhere, or the comparison above proved less than it says.
	if total.cutoffServed == 0 || total.walked == 0 || total.stoppedEarly == 0 || total.deepWalks == 0 || total.plain == 0 ||
		total.tiesAtCutoff == 0 || total.kAboveMatches == 0 || total.kEqualsMatches == 0 || total.kOne == 0 ||
		total.emptyMatches == 0 || total.desc == 0 || total.asc == 0 {
		t.Errorf("the differential runs did not cover every case: %+v", total)
	}
}

// TestArchiveTopKZoneOrderPrunes: 50 sealed segments in increasing time order and k far below one
// segment's worth of rows. Newest-first reads O(1) segments, on the columnar cutoff and on the
// zone-ordered projection alike; the old cutoff and the plain projection read all 50.
func TestArchiveTopKZoneOrderPrunes(t *testing.T) {
	var recs []zoRec
	for i := 0; i < 6000; i++ {
		recs = append(recs, zoRec{id: i, user: fmt.Sprintf("u%d", i%4), schedd: fmt.Sprintf("s%d", i%3), cid: int64(i % 997), t: zoBase + int64(i)})
	}
	hist := buildZoArchive(t, recs, 1<<14, true)
	spans, segments := zoBounds(t, hist)
	if len(spans) < 50 {
		t.Fatalf("%d sealed segments, want at least 50", len(spans))
	}
	const k = 5
	cases := []struct {
		name, constraint string
	}{
		{"columnar cutoff", "ClusterId >= 0"},
		{"zone-ordered projection", `User == "u1" || User == "u2"`},
	}
	for _, tc := range cases {
		for _, desc := range []bool{true, false} {
			_, st, err := hist.TopKStats(tc.constraint, []string{"Id"}, "EnteredHistoryTime", desc, k)
			if err != nil {
				t.Fatal(err)
			}
			var before collections.ScanStats
			q, _ := vm.Parse(tc.constraint)
			if _, _, ok := hist.a.TopKOrderThreshold(q, "EnteredHistoryTime", desc, k, &before); !ok {
				for range hist.a.QueryProjectStats(q, []string{"Id", "EnteredHistoryTime"}, &before) {
				}
			}
			t.Logf("%s desc=%v: %d segments; before: %d scanned; after: %d scanned, %d order-skipped, %d pruned",
				tc.name, desc, segments, before.SegmentsScanned, st.SegmentsScanned, st.SegmentsOrderSkipped, st.SegmentsPruned)
			if st.SegmentsScanned > 3 {
				t.Errorf("%s desc=%v: scanned %d of %d segments, want O(1)", tc.name, desc, st.SegmentsScanned, segments)
			}
			if before.SegmentsScanned < 50 {
				t.Errorf("%s desc=%v: the old path scanned only %d segments; the comparison shows nothing", tc.name, desc, before.SegmentsScanned)
			}
			if st.SegmentsTotal != st.SegmentsPruned+st.SegmentsScanned+st.SegmentsOrderSkipped {
				t.Errorf("%s desc=%v: segment counts do not add up: %+v", tc.name, desc, st)
			}
		}
	}
}

// BenchmarkArchiveTopKZoneOrder: the newest 51 of a 100+-segment archive, old algorithm against new,
// for a broad and a selective string constraint (the shape a history page asks, which the columnar
// cutoff never serves) and a numeric one it does.
func BenchmarkArchiveTopKZoneOrder(b *testing.B) {
	var recs []zoRec
	rng := rand.New(rand.NewSource(7))
	for i := 0; i < 60000; i++ {
		user := fmt.Sprintf("u%d", rng.Intn(20))
		if rng.Intn(1000) == 0 {
			user = "rare"
		}
		recs = append(recs, zoRec{id: i, user: user, schedd: fmt.Sprintf("s%d", rng.Intn(12)), cid: int64(rng.Intn(100000)),
			t: zoBase + int64(i) + int64(rng.Intn(50))})
	}
	hist := buildZoArchive(b, recs, 1<<16, true)
	var segs collections.ScanStats
	q, _ := vm.Parse("true")
	for range hist.a.QueryProjectStats(q, []string{"Id"}, &segs) {
	}
	b.Logf("%d records in %d segments", len(recs), segs.SegmentsTotal)
	if segs.SegmentsTotal < 100 {
		b.Fatalf("%d segments, want at least 100", segs.SegmentsTotal)
	}
	var schedds []string
	for i := 0; i < 12; i++ {
		schedds = append(schedds, fmt.Sprintf("ScheddName == \"s%d\"", i))
	}
	all := "(" + strings.Join(schedds, " || ") + ")"
	cases := []struct{ name, constraint string }{
		{"broad", all + " && EnteredHistoryTime >= 1700000000"},
		{"selective", `User == "rare" && ` + all + " && EnteredHistoryTime >= 1700000000"},
		{"numeric", "EnteredHistoryTime >= 1700000000"},
	}
	attrs := []string{"Id", "User", "ScheddName", "ClusterId"}
	for _, tc := range cases {
		b.Run(tc.name+"/old", func(b *testing.B) {
			for b.Loop() {
				if _, err := oldArchiveTopK(hist, tc.constraint, attrs, "EnteredHistoryTime", true, 51, false, true); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(tc.name+"/new", func(b *testing.B) {
			for b.Loop() {
				if _, err := hist.TopK(tc.constraint, attrs, "EnteredHistoryTime", true, 51); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
