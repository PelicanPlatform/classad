package db

import (
	"fmt"
	"math/rand"
	"sort"
	"sync/atomic"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections"
)

// The vectorized rung's index read (EvalExprRows through exprRowsReadPlan) against a brute force
// over a model of the table, with the read forced through the index, forced to a full walk, and
// left to the planner (collections.SetExprRowsReadForTest), across the states a table passes
// through: delta records that carry an indexed attribute and deltas that inherit it, deletions and
// reinsertions, compaction, reindexing, an index added with its backfill pending, merges, records
// that define their own CurrentTime, and writers running concurrently with the queries.

// vecIdxReads is every read the differential drives.
var vecIdxReads = []struct {
	name string
	read collections.ExprRowsRead
}{
	{"planned", collections.ExprRowsReadPlanned},
	{"index", collections.ExprRowsReadIndex},
	{"full", collections.ExprRowsReadFull},
}

var vecIdxConstraints = []string{
	`User == "needle"`,
	`User =?= "needle"`,
	`User != "needle"`,
	`!(User == "needle")`,
	`User =!= "needle"`,
	`isUndefined(User)`,
	`User is undefined`,
	`User isnt undefined`,
	`User isnt undefined && User == "needle"`,
	`User == "needle" || Wall > 4900`,
	`User == "needle" || false`,
	`User == "needle" || (ClusterId < 0 && ClusterId > 5)`,
	`User == "needle" || User == "nobody"`,
	`User == "needle" || Owner == "own1"`,
	`ClusterId >= 100 && ClusterId < 300`,
	`ClusterId == 77 || User == "needle"`,
	`Owner == "own1" && User == "needle"`,
	`User == "NEEDLE"`,
	`User == "needle" && Wall > 1000`,
	`Wall == 9999 || ClusterId == 5`,
	`ClusterId > 1500`,
	`ClusterId isnt undefined && ClusterId < 10`,
	`User == "needle" && CurrentTime > 0`,
	`(User == "needle" || ClusterId < 50) && Cpus > 1`,
	`User == "needle" && User == "user01"`,
	`User == "nobody"`,
	`regexp("^nee", User)`,
	`Wall >= 9000`,
	`Wall == 9999`,
	`Wall < 3`,
	`Wall isnt undefined && Wall < 100`,
	`User == "needle" || CurrentTime < 5`,
	`ClusterId == 77 || CurrentTime < 5`,
	`User == "needle" && User == "NEEDLE"`,
	`User is undefined || User == "needle"`,
}

type vecIdxModel struct {
	ads map[string]*classad.ClassAd
}

func (m *vecIdxModel) list() []*classad.ClassAd {
	keys := make([]string, 0, len(m.ads))
	for k := range m.ads {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]*classad.ClassAd, 0, len(keys))
	for _, k := range keys {
		out = append(out, m.ads[k])
	}
	return out
}

func vecIdxAd(tb testing.TB, key string, i int) *classad.ClassAd {
	tb.Helper()
	ad, err := classad.ParseOld(pruneAd(i) + fmt.Sprintf("Key = %q\n", key))
	if err != nil {
		tb.Fatal(err)
	}
	return ad
}

func vecIdxSet(tb testing.TB, ad *classad.ClassAd, attr, expr string) {
	tb.Helper()
	e, err := classad.ParseExprOld(expr)
	if err != nil {
		tb.Fatal(err)
	}
	ad.InsertExpr(attr, e)
}

func vecIdxClone(tb testing.TB, ad *classad.ClassAd) *classad.ClassAd {
	tb.Helper()
	c, err := classad.ParseOld(ad.MarshalOld())
	if err != nil {
		tb.Fatal(err)
	}
	return c
}

// vecIdxMatchKeys is the brute force: the Key of every model ad the constraint holds for.
func vecIdxMatchKeys(tb testing.TB, ads []*classad.ClassAd, constraint string) map[string]int {
	tb.Helper()
	cons, err := classad.ParseExpr(constraint)
	if err != nil {
		tb.Fatal(err)
	}
	out := map[string]int{}
	for _, ad := range ads {
		if b, err := cons.Eval(ad).BoolValue(); err == nil && b {
			k, _ := ad.EvaluateAttrString("Key")
			out[k]++
		}
	}
	return out
}

type vecIdxRows interface {
	EvalExprRows(constraint string, exprs []string, redact bool, stats *collections.ScanStats,
		yield func([]classad.Value) bool) bool
}

// vecIdxCheckRows compares the vector rung's row set against the brute force. served is false when
// EvalExprRows declined the constraint; ok is false when the rows differed.
func vecIdxCheckRows(t *testing.T, what string, src vecIdxRows, ads []*classad.ClassAd, constraint string) (served, ok bool) {
	t.Helper()
	got := map[string]int{}
	var st collections.ScanStats
	if !src.EvalExprRows(constraint, []string{"Key"}, false, &st, func(r []classad.Value) bool {
		s, _ := r[0].StringValue()
		got[s]++
		return true
	}) {
		return false, true
	}
	want := vecIdxMatchKeys(t, ads, constraint)
	var missing, extra, dup []string
	for k := range want {
		if got[k] == 0 {
			missing = append(missing, k)
		}
	}
	for k, n := range got {
		if want[k] == 0 {
			extra = append(extra, k)
		} else if n > 1 {
			dup = append(dup, k)
		}
	}
	if len(missing)+len(extra)+len(dup) > 0 {
		sort.Strings(missing)
		sort.Strings(extra)
		sort.Strings(dup)
		trunc := func(s []string) []string {
			if len(s) > 8 {
				return s[:8]
			}
			return s
		}
		t.Errorf("%s %q: got %d rows want %d; missing %d %v extra %d %v dup %d %v; stats idx=%d skip=%d unidx=%d pruned=%d/%d visited=%d",
			what, constraint, len(got), len(want), len(missing), trunc(missing), len(extra), trunc(extra), len(dup), trunc(dup),
			st.SegmentsIndexed, st.SegmentsIndexSkipped, st.SegmentsUnindexed, st.SegmentsPruned, st.SegmentsTotal, st.RecordsVisited)
		return true, false
	}
	return true, true
}

// vecIdxCheckAll checks every constraint under every read: the rows, and when aggs is set every
// aggregate shape against the brute force (under the planner's read). It fails the test when EvalExprRows declined every
// constraint, which would leave nothing compared.
func vecIdxCheckAll(t *testing.T, label string, src vecIdxRows, ads []*classad.ClassAd, aggs func(c string, sh pruneShape) ([]AggRow, collections.AggTier, error)) {
	t.Helper()
	served := 0
	for _, r := range vecIdxReads {
		restore := collections.SetExprRowsReadForTest(r.read)
		for _, c := range vecIdxConstraints {
			s, ok := vecIdxCheckRows(t, label+"/"+r.name, src, ads, c)
			if s {
				served++
			}
			// The aggregates under the planner's choice only: every rung above the vectorized one
			// is unaffected by the read, and the rows above already compare the reads.
			if !s || !ok || aggs == nil || r.read != collections.ExprRowsReadPlanned {
				continue
			}
			for _, sh := range pruneShapes() {
				got, tier, err := aggs(c, sh)
				if err != nil {
					t.Errorf("%s/%s %q %s: %v", label, r.name, c, sh.name, err)
					continue
				}
				compareVecAgg(t, fmt.Sprintf("%s/%s %q %s (%v)", label, r.name, c, sh.name, tier), got, bruteAggregateQ(t, ads, c, sh.groups, sh.aggs))
			}
		}
		restore()
	}
	if served == 0 {
		t.Errorf("%s: EvalExprRows declined every constraint", label)
	}
}

// TestVectorRungMutableModel drives a mutable table through random rounds of writes -- an indexed
// attribute set, changed to an expression and deleted, records destroyed and inserted -- with
// compaction, reindexing and schema rebuilds between them, checking the model after each.
func TestVectorRungMutableModel(t *testing.T) {
	seeds := []int64{1}
	for _, seed := range seeds {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			vecIdxMutableModel(t, seed)
		})
	}
}

func vecIdxMutableModel(t *testing.T, seed int64) {
	rng := rand.New(rand.NewSource(seed))
	d, err := OpenConfig(Config{Dir: t.TempDir(), CategoricalAttrs: []string{"User", "Owner"},
		ValueAttrs: []string{"ClusterId", "Wall"}, DeltaMax: 4, SegmentSize: 16 << 10})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	m := &vecIdxModel{ads: map[string]*classad.ClassAd{}}
	next := 0
	put := func(tx *Txn) {
		k := fmt.Sprintf("k%05d", next)
		ad := vecIdxAd(t, k, next)
		next++
		tx.NewClassAd(k, ad)
		m.ads[k] = vecIdxClone(t, ad)
	}
	tx := d.Begin()
	for i := 0; i < 2000; i++ {
		put(tx)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	d.EnableSchemaScan(4000, 8)
	d.Reindex()
	aggs := func(c string, sh pruneShape) ([]AggRow, collections.AggTier, error) {
		var st collections.ScanStats
		rows, err := d.AggregateColsStats(c, sh.groups, sh.aggs, &st, nil)
		return rows, st.Tier, err
	}
	vecIdxCheckAll(t, "initial", d, m.list(), aggs)
	for round := 0; round < 5; round++ {
		keys := make([]string, 0, len(m.ads))
		for k := range m.ads {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		tx := d.Begin()
		touched := map[string]bool{}
		for op := 0; op < 200; op++ {
			k := keys[rng.Intn(len(keys))]
			if touched[k] && rng.Intn(2) == 0 {
				continue
			}
			ad, live := m.ads[k]
			if !live {
				continue
			}
			touched[k] = true
			switch rng.Intn(10) {
			case 0, 1:
				tx.SetAttribute(k, "User", `"needle"`)
				vecIdxSet(t, ad, "User", `"needle"`)
			case 2, 3:
				v := fmt.Sprintf(`"user%02d"`, rng.Intn(40))
				tx.SetAttribute(k, "User", v)
				vecIdxSet(t, ad, "User", v)
			case 4:
				tx.SetAttribute(k, "User", `strcat("nee", "dle")`)
				vecIdxSet(t, ad, "User", `strcat("nee", "dle")`)
			case 5:
				tx.DeleteAttribute(k, "User")
				ad.Delete("User")
			case 6:
				tx.DestroyClassAd(k)
				delete(m.ads, k)
			case 7:
				put(tx)
			case 8:
				v := fmt.Sprint(rng.Intn(10000))
				if rng.Intn(3) == 0 {
					v = "9999"
				}
				tx.SetAttribute(k, "Wall", v)
				vecIdxSet(t, ad, "Wall", v)
			case 9:
				v := fmt.Sprint(rng.Intn(3000))
				tx.SetAttribute(k, "ClusterId", v)
				vecIdxSet(t, ad, "ClusterId", v)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		switch rng.Intn(5) {
		case 0:
			d.Reindex()
		case 1:
			d.Compact()
		case 2:
			d.Compact()
			d.Reindex()
		case 3:
			d.EnableSchemaScan(4000, 8)
		}
		vecIdxCheckAll(t, fmt.Sprintf("round%d", round), d, m.list(), aggs)
		if t.Failed() {
			return
		}
	}
}

func vecIdxArchAd(tb testing.TB, i int) *classad.ClassAd {
	tb.Helper()
	ad := vecIdxAd(tb, fmt.Sprintf("a%05d", i), i)
	switch {
	case i%97 == 3:
		vecIdxSet(tb, ad, "User", `strcat("nee", "dle")`)
	case i%89 == 4:
		ad.Delete("User")
	case i%83 == 5:
		vecIdxSet(tb, ad, "User", `"NEEDLE"`)
	case i%113 == 6:
		vecIdxSet(tb, ad, "User", `ifThenElse(Cpus > 2, "needle", "other")`)
	case i%127 == 7:
		vecIdxSet(tb, ad, "Wall", `Cpus * 2500`)
	case i%131 == 8:
		vecIdxSet(tb, ad, "ClusterId", `1000 + Cpus`)
	case i%137 == 9:
		vecIdxSet(tb, ad, "CurrentTime", `1`)
	case i%139 == 10:
		vecIdxSet(tb, ad, "User", `NoSuchAttr`)
	}
	return ad
}

// TestVectorRungArchiveIndexLifecycle walks an archive through an index's life: User unindexed,
// then added with its backfill pending (old segments carry no index for it), appended to, merged,
// partly backfilled and fully reindexed. Its records include expressions in the indexed attributes
// and records defining their own CurrentTime, which a CurrentTime-folded probe must not prune.
func TestVectorRungArchiveIndexLifecycle(t *testing.T) {
	cat, err := OpenCatalogConfig(CatalogConfig{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer cat.Close()
	a, err := cat.CreateArchiveTable("history", ArchiveConfig{
		SegmentSize:        1 << 12,
		CategoricalAttrs:   []string{"Owner"},
		ValueAttrs:         []string{"ClusterId"},
		IndexBackfillBytes: 32 << 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	var ads []*classad.ClassAd
	appendN := func(from, to int) {
		for i := from; i < to; i++ {
			ad := vecIdxArchAd(t, i)
			if err := a.Append(ad); err != nil {
				t.Fatal(err)
			}
			ads = append(ads, vecIdxClone(t, ad))
		}
	}
	aggs := func(c string, sh pruneShape) ([]AggRow, collections.AggTier, error) {
		var st collections.ScanStats
		rows, err := a.AggregateColsStats(c, sh.groups, sh.aggs, &st)
		return rows, st.Tier, err
	}
	appendN(0, 3000)
	if !a.BuildAndEnableSchemaScan(4000, 8) {
		t.Fatal("no columnar state")
	}
	a.Reindex()
	vecIdxCheckAll(t, "base", a, ads, aggs)
	if !a.AddIndex([]string{"User"}, []string{"Wall"}) {
		t.Log("AddIndex reported no change")
	}
	segs, bytes := a.IndexBackfillPending()
	t.Logf("backfill pending: %d segments, %d bytes", segs, bytes)
	vecIdxCheckAll(t, "addindex", a, ads, aggs)
	appendN(3000, 4500)
	vecIdxCheckAll(t, "appended", a, ads, aggs)
	n := a.MergePass(MergeOptions{})
	t.Logf("merged %d", n)
	vecIdxCheckAll(t, "merged", a, ads, aggs)
	a.BackfillIndexes(64 << 10)
	vecIdxCheckAll(t, "partial-backfill", a, ads, aggs)
	a.ReindexAll()
	vecIdxCheckAll(t, "reindexall", a, ads, aggs)
}

// TestVectorRungMutableConcurrent: K keys always satisfy each checked predicate in every version
// (writers move their indexed value between matching values, delete-and-reinsert them in one
// transaction), the rest never do; queries run concurrently with writers, compaction and reindex
// and must always see exactly K rows.
func TestVectorRungMutableConcurrent(t *testing.T) {
	d, err := OpenConfig(Config{Dir: t.TempDir(), CategoricalAttrs: []string{"User", "Owner"},
		ValueAttrs: []string{"ClusterId", "Wall"}, DeltaMax: 4, SegmentSize: 16 << 10})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	const n, k = 3000, 120
	isHot := func(i int) bool { return i%25 == 0 }
	tx := d.Begin()
	for i := 0; i < n; i++ {
		key := fmt.Sprintf("k%05d", i)
		ad := vecIdxAd(t, key, i)
		if isHot(i) {
			vecIdxSet(t, ad, "User", `"needle"`)
			vecIdxSet(t, ad, "ClusterId", "100000")
		} else {
			vecIdxSet(t, ad, "User", fmt.Sprintf(`"user%02d"`, i%40))
		}
		tx.NewClassAd(key, ad)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	d.EnableSchemaScan(4000, 8)
	d.Reindex()
	stop := make(chan struct{})
	done := make(chan struct{})
	var werr error
	go func() {
		defer close(done)
		rng := rand.New(rand.NewSource(7))
		hotVals := []string{`"needle"`, `"needle2"`, `strcat("nee", "dle")`}
		for it := 0; ; it++ {
			select {
			case <-stop:
				return
			default:
			}
			tx := d.Begin()
			for j := 0; j < 20; j++ {
				i := rng.Intn(n)
				key := fmt.Sprintf("k%05d", i)
				switch {
				case isHot(i) && rng.Intn(4) == 0:
					// Delete and reinsert in one transaction.
					tx.DestroyClassAd(key)
					ad := vecIdxAd(t, key, i)
					vecIdxSet(t, ad, "User", hotVals[rng.Intn(2)])
					vecIdxSet(t, ad, "ClusterId", "100000")
					tx.NewClassAd(key, ad)
				case isHot(i):
					if err := tx.SetAttribute(key, "User", hotVals[rng.Intn(len(hotVals))]); err != nil {
						werr = err
						return
					}
				default:
					if err := tx.SetAttribute(key, "User", fmt.Sprintf(`"user%02d"`, rng.Intn(40))); err != nil {
						werr = err
						return
					}
				}
				if err := tx.SetAttribute(key, "Wall", fmt.Sprint(rng.Intn(5000))); err != nil {
					werr = err
					return
				}
			}
			if err := tx.Commit(); err != nil {
				werr = err
				return
			}
			switch it % 17 {
			case 5:
				d.Compact()
			case 11:
				d.Reindex()
			}
		}
	}()
	preds := []string{
		`User == "needle" || User == "needle2"`,
		`ClusterId == 100000`,
		`ClusterId >= 100000 && User isnt undefined`,
		`regexp("^needle", User)`,
		`(User == "needle" || User == "needle2") && ClusterId == 100000`,
	}
	check := func(iter int, p string) {
		got := map[string]int{}
		var st collections.ScanStats
		if !d.EvalExprRows(p, []string{"Key"}, false, &st, func(r []classad.Value) bool {
			s, _ := r[0].StringValue()
			got[s]++
			return true
		}) {
			t.Errorf("declined %q", p)
			return
		}
		total := 0
		for _, c := range got {
			total += c
		}
		read := vecIdxReads[iter%len(vecIdxReads)].name
		if total != k || len(got) != k {
			var bad []string
			for key, c := range got {
				var i int
				fmt.Sscanf(key, "k%05d", &i) //nolint:errcheck // a key that does not parse stays 0 and is reported
				if c != 1 || !isHot(i) {
					bad = append(bad, fmt.Sprintf("%s x%d", key, c))
				}
			}
			var missing []string
			for i := 0; i < n; i += 25 {
				key := fmt.Sprintf("k%05d", i)
				if got[key] == 0 {
					missing = append(missing, key)
				}
			}
			t.Errorf("iter %d read %s %q: %d rows over %d keys, want %d; bad %v missing %v; idx=%d skip=%d unidx=%d",
				iter, read, p, total, len(got), k, bad, missing, st.SegmentsIndexed, st.SegmentsIndexSkipped, st.SegmentsUnindexed)
		}
		var ast collections.ScanStats
		rows, err := d.AggregateColsStats(p, nil, []AggSpec{{Func: AggCount, Arg: "*"}}, &ast, nil)
		if err != nil {
			t.Error(err)
			return
		}
		if len(rows) != 1 || ValueText(rows[0].TypedValues[0]) != fmt.Sprint(k) {
			t.Errorf("iter %d read %s %q: COUNT(*) = %v (%v), want %d", iter, read, p, rows, ast.Tier, k)
		}
	}
	iters := 0
	for iters = 0; iters < 150 && !t.Failed(); iters++ {
		restore := collections.SetExprRowsReadForTest(vecIdxReads[iters%len(vecIdxReads)].read)
		for _, p := range preds {
			check(iters, p)
		}
		restore()
	}
	close(stop)
	<-done
	if werr != nil {
		t.Fatal(werr)
	}
	t.Logf("iterations %d", iters)
}

// TestVectorRungArchiveConcurrent: appends and merge passes run while the vector rung counts needles; an
// append-only count must lie between the counts committed before and after each query.
func TestVectorRungArchiveConcurrent(t *testing.T) {
	cat, err := OpenCatalogConfig(CatalogConfig{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer cat.Close()
	a, err := cat.CreateArchiveTable("history", ArchiveConfig{
		SegmentSize: 1 << 12, CategoricalAttrs: []string{"User", "Owner"}, ValueAttrs: []string{"ClusterId"},
	})
	if err != nil {
		t.Fatal(err)
	}
	isNeedle := func(i int) bool { return i%31 == 0 }
	mk := func(i int) *classad.ClassAd {
		ad := vecIdxAd(t, fmt.Sprintf("a%06d", i), i)
		if isNeedle(i) {
			if i%3 == 0 {
				vecIdxSet(t, ad, "User", `strcat("nee", "dle")`)
			} else {
				vecIdxSet(t, ad, "User", `"needle"`)
			}
		} else {
			vecIdxSet(t, ad, "User", fmt.Sprintf(`"user%02d"`, i%40))
		}
		return ad
	}
	for i := 0; i < 3000; i++ {
		if err := a.Append(mk(i)); err != nil {
			t.Fatal(err)
		}
	}
	if !a.BuildAndEnableSchemaScan(4000, 8) {
		t.Fatal("no columnar state")
	}
	a.Reindex()
	var committed atomicInt
	committed.store(3000)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 3000; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if err := a.Append(mk(i)); err != nil {
				t.Error(err)
				return
			}
			committed.store(i + 1)
			if i%400 == 0 {
				a.MergePass(MergeOptions{})
			}
			if i%700 == 0 {
				a.SealMigratePass(MaintainOptions{})
			}
		}
	}()
	needles := func(n int) int {
		c := 0
		for i := 0; i < n; i++ {
			if isNeedle(i) {
				c++
			}
		}
		return c
	}
	for it := 0; it < 150 && !t.Failed(); it++ {
		mode := vecIdxReads[it%len(vecIdxReads)]
		restore := collections.SetExprRowsReadForTest(mode.read)
		lo := committed.load()
		got := map[string]int{}
		ok := a.EvalExprRows(`User == "needle"`, []string{"Key"}, false, nil, func(r []classad.Value) bool {
			s, _ := r[0].StringValue()
			got[s]++
			return true
		})
		hi := committed.load() + 1 // an Append is visible before the writer records it
		restore()
		if !ok {
			t.Fatal("declined")
		}
		total := 0
		for k, c := range got {
			total += c
			if c != 1 {
				t.Errorf("iter %d: %s seen %d times", it, k, c)
			}
		}
		if total < needles(lo) || total > needles(hi) {
			var odd []string
			for k := range got {
				var i int
				fmt.Sscanf(k, "a%06d", &i)
				if !isNeedle(i) || i >= hi {
					odd = append(odd, k)
				}
			}
			t.Errorf("iter %d read %s: %d needles, want between %d and %d; odd %v", it, mode.name, total, needles(lo), needles(hi), odd)
		}
	}
	close(stop)
	<-done
}

type atomicInt struct{ v atomic.Int64 }

func (a *atomicInt) store(n int) { a.v.Store(int64(n)) }
func (a *atomicInt) load() int   { return int(a.v.Load()) }
