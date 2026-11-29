package collections

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections/vm"
)

// quiesceColSeal turns the seal-time columnarizing worker off for c and waits until it is idle. For a
// test that then swaps c.sealer for a counting one, or reads segments without pins: the worker
// rewrites sealed segments in the background, opening sealed values with the key as every rewrite
// does, and would race the swap and add its opens to a count that is about the reads under test.
func quiesceColSeal(c *Collection) {
	c.colSealMode.Store(int32(colSealOff))
	c.waitColSeal()
}

// colsealAdText is a job-shaped ad: schema'd numerics and strings, an attribute only some ads carry
// (so the schema escapes it), one no schema will cover, and -- rarely -- an EXPRESSION in a field the
// schema carries, which must stay in the record (storableInColumn).
func colsealAdText(i int) string {
	mem := fmt.Sprintf("%d", (i%16)*1024)
	if i%97 == 3 {
		mem = "ProcId * 512 + 7"
	}
	extra := ""
	switch i % 5 {
	case 0:
		extra = fmt.Sprintf("; Rare%d = %d", i%3, i)
	case 1:
		extra = fmt.Sprintf("; Wide = %d", int64(i)*1000003)
	}
	return fmt.Sprintf(`[ ClusterId = %d; ProcId = %d; Owner = "user%d"; JobStatus = %d; RequestMemory = %s; `+
		`CompletionDate = %d; Cmd = "/bin/sleep"%s ]`, i, i%10, i%7, 1+i%5, mem, 1700000000+i, extra)
}

func colsealAd(t testing.TB, i int) *classad.ClassAd {
	t.Helper()
	ad, err := classad.Parse(colsealAdText(i))
	if err != nil {
		t.Fatal(err)
	}
	return ad
}

// segCensus counts sealed segments and how many of them are columnarized, across every shard.
func colsealCensus(c *Collection) (sealed, columnar int) {
	for _, sh := range c.shards {
		sh.mu.RLock()
		for _, seg := range sh.segs {
			if seg != nil && seg != sh.act && seg.used > 0 {
				sealed++
				if seg.columnarized() {
					columnar++
				}
			}
		}
		sh.mu.RUnlock()
	}
	return sealed, columnar
}

// sealedSet returns the pointers of every sealed segment, for a test to tell which ones a pass replaced.
func sealedSet(c *Collection) map[*segment]bool {
	out := map[*segment]bool{}
	for _, sh := range c.shards {
		sh.mu.RLock()
		for _, seg := range sh.segs {
			if seg != nil && seg != sh.act && seg.used > 0 {
				out[seg] = true
			}
		}
		sh.mu.RUnlock()
	}
	return out
}

// installFixtureSchema derives and publishes a schema WITHOUT the schema-review pass, which would
// columnarize the backlog and leave nothing to tell seal-time conversion apart from it.
func installFixtureSchema(t testing.TB, c *Collection) {
	t.Helper()
	s, hot, ok := c.deriveSchema(4096, 8)
	if !ok || !c.installSchemaScan(s, hot) {
		t.Fatal("no schema could be derived and installed")
	}
}

// colsealExprs are the scans a differential compares: a full scan, columnar-servable conjunctions, a
// string equality, a disjunction (never column-served), a predicate on the expression-valued field and
// one on an escaped attribute.
var colsealExprs = []string{
	"true",
	"ProcId >= 5",
	`Owner == "user3"`,
	"ProcId >= 5 && JobStatus <= 3",
	"ProcId < 2 || ProcId > 7",
	"RequestMemory > 4096",
	"Wide > 1000000",
	"CompletionDate >= 1700001500",
}

// colsealProjections are the projections a differential reads, each under a constraint.
var colsealProjections = [][]string{
	{"ClusterId", "Owner"},
	{"RequestMemory", "ProcId"},
	{"Wide", "Rare1", "Cmd"},
}

// readsOf is everything a differential compares, keyed by a description of the read. Each value is
// the sorted list of ad summaries the read returned, so two stores compare equal regardless of order.
func colsealReadsOf(t *testing.T, c *Collection) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for _, e := range colsealExprs {
		rows := readAll(t, c, e)
		sort.Strings(rows)
		out["scan "+e] = rows
		q, err := vm.Parse(e)
		if err != nil {
			t.Fatal(err)
		}
		if n, ok := c.CountQuery(q); ok {
			out["count "+e] = []string{fmt.Sprint(n)}
		} else {
			out["count "+e] = []string{fmt.Sprint(len(rows))}
		}
		for _, p := range colsealProjections {
			var proj []string
			for w := range c.QueryRawWire(q, p, false) {
				proj = append(proj, adSummary(t, c, w))
			}
			sort.Strings(proj)
			out[fmt.Sprintf("project %v where %s", p, e)] = proj
		}
	}
	return out
}

// getsOf reads every key through Get and renders each ad attribute by attribute.
func colsealGetsOf(t *testing.T, c *Collection, keys []string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, k := range keys {
		ad, ok := c.Get([]byte(k))
		if !ok {
			out[k] = "<missing>"
			continue
		}
		names := ad.GetAttributes()
		sort.Strings(names)
		var parts []string
		for _, n := range names {
			e, _ := ad.Lookup(n)
			parts = append(parts, strings.ToLower(n)+"="+e.String())
		}
		out[k] = strings.Join(parts, ";")
	}
	return out
}

func colsealDiffReads(t *testing.T, what string, want, got map[string][]string) {
	t.Helper()
	bad := 0
	for k, w := range want {
		g := got[k]
		if !slices.Equal(w, g) {
			bad++
			if bad <= 5 {
				t.Errorf("%s: %s: %d rows, want %d", what, k, len(g), len(w))
			}
		}
	}
	if len(want) == 0 {
		t.Fatalf("%s: nothing was read", what)
	}
}

func colsealDiffGets(t *testing.T, what string, want, got map[string]string) {
	t.Helper()
	bad := 0
	for k, w := range want {
		if got[k] != w {
			bad++
			if bad <= 5 {
				t.Errorf("%s: key %s\n  got  %s\n  want %s", what, k, got[k], w)
			}
		}
	}
}

// TestSealColumnarizesMutable: with a schema committed, a mutable table's segments become
// columnar-native as they seal, with no maintenance pass. Segments sealed BEFORE the schema existed are
// the backlog's, and the seal-time worker must leave them alone.
func TestSealColumnarizesMutable(t *testing.T) {
	c, err := Open(Options{Dir: t.TempDir(), Shards: 2, SegmentSize: 1 << 14, GroupSchemaCount: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for i := range 1500 {
		if err := c.Put([]byte(fmt.Sprintf("%d.0", i)), colsealAd(t, i)); err != nil {
			t.Fatal(err)
		}
	}
	installFixtureSchema(t, c)
	before, col0 := colsealCensus(c)
	if before < 4 || col0 != 0 {
		t.Fatalf("setup: %d sealed, %d columnarized; want several row-form sealed segments", before, col0)
	}
	conv0, _, _ := ColumnarizedAtSeal()
	for i := 1500; i < 4500; i++ {
		if err := c.Put([]byte(fmt.Sprintf("%d.0", i)), colsealAd(t, i)); err != nil {
			t.Fatal(err)
		}
	}
	c.waitColSeal()
	after, col := colsealCensus(c)
	if after <= before {
		t.Fatalf("no segment sealed after the schema was installed (%d -> %d)", before, after)
	}
	if want := after - before; col != want {
		t.Errorf("%d segments columnarized, want exactly the %d sealed after the schema (of %d sealed)", col, want, after)
	}
	if conv, _, _ := ColumnarizedAtSeal(); conv-conv0 < int64(after-before) {
		t.Errorf("worker reports %d conversions, want at least %d", conv-conv0, after-before)
	}
}

// TestSealColumnarizesArchive is TestSealColumnarizesMutable for an archive, through the production
// entry point: BuildAndEnableSchemaScan converts the backlog, and every segment sealed afterwards is
// columnarized with no further maintenance.
func TestSealColumnarizesArchive(t *testing.T) {
	a, err := CreateArchive(ArchiveOptions{Dir: t.TempDir(), SegmentSize: 1 << 14, GroupSchemaCount: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	for i := range 1500 {
		if err := a.Append(colsealAd(t, i)); err != nil {
			t.Fatal(err)
		}
	}
	if !a.BuildAndEnableSchemaScan(4096, 8) {
		t.Fatal("schema scan did not enable")
	}
	before, col0 := colsealCensus(a.c)
	if before < 4 || col0 != before {
		t.Fatalf("setup: %d of %d sealed segments columnarized by the enable pass", col0, before)
	}
	for i := 1500; i < 4500; i++ {
		if err := a.Append(colsealAd(t, i)); err != nil {
			t.Fatal(err)
		}
	}
	a.c.waitColSeal()
	after, col := colsealCensus(a.c)
	if after <= before+3 {
		t.Fatalf("too few seals after the schema (%d -> %d)", before, after)
	}
	if col != after {
		t.Errorf("%d of %d sealed segments columnarized with no maintenance pass", col, after)
	}
	if got := a.Count(); got != 4500 {
		t.Errorf("Count = %d, want 4500", got)
	}
}

// TestSealColumnarizeDisabled: with the rewrite disabled (negative budget) or no schema committed, a
// seal behaves exactly as before -- nothing is converted, and the segment gets its sidecar block.
func TestSealColumnarizeDisabled(t *testing.T) {
	for _, tc := range []struct {
		name   string
		budget int
		schema bool
	}{
		{"budget-negative", -1, true},
		{"no-schema", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := Open(Options{Dir: t.TempDir(), Shards: 1, SegmentSize: 1 << 14, GroupSchemaCount: -1,
				ColumnarSegmentBudget: tc.budget})
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			for i := range 1500 {
				if err := c.Put([]byte(fmt.Sprintf("%d.0", i)), colsealAd(t, i)); err != nil {
					t.Fatal(err)
				}
			}
			if tc.schema {
				installFixtureSchema(t, c)
			}
			for i := 1500; i < 3000; i++ {
				if err := c.Put([]byte(fmt.Sprintf("%d.0", i)), colsealAd(t, i)); err != nil {
					t.Fatal(err)
				}
			}
			c.waitColSeal()
			if _, col := colsealCensus(c); col != 0 {
				t.Errorf("%d segments columnarized with the rewrite unavailable", col)
			}
			for _, sh := range c.shards {
				sh.mu.RLock()
				for _, seg := range sh.segs {
					if seg != nil && seg.colPending.Load() {
						t.Errorf("segment %d left marked for a rewrite that will not happen", seg.id)
					}
				}
				sh.mu.RUnlock()
			}
		})
	}
}

// colsealMutableOps drives the same mutable workload into c: inserts, then updates and deletes that
// land on records in segments that have already sealed, so the rewrite's supersession reconcile is
// exercised against a live table.
func colsealMutableOps(t *testing.T, c *Collection, n int) []string {
	t.Helper()
	var keys []string
	for i := range n {
		k := fmt.Sprintf("%d.0", i)
		keys = append(keys, k)
		if err := c.Put([]byte(k), colsealAd(t, i)); err != nil {
			t.Fatal(err)
		}
		if i > 400 && i%7 == 0 {
			// Rewrite an older key: its previous version is in a sealed segment.
			j := i - 400
			if err := c.Put([]byte(fmt.Sprintf("%d.0", j)), colsealAd(t, j+100000)); err != nil {
				t.Fatal(err)
			}
		}
		if i > 300 && i%11 == 0 {
			c.Delete([]byte(fmt.Sprintf("%d.0", i-300)))
		}
		if i == n/3 {
			installFixtureSchema(t, c)
		}
	}
	return keys
}

// TestSealColumnarizeDifferential: a store whose segments are columnarized at seal reads exactly like
// one whose segments are not -- every key through Get, every scan, count and projection -- before and
// after a reopen. The reference arm is the same workload with the seal-time worker off.
func TestSealColumnarizeDifferential(t *testing.T) {
	t.Run("mutable", func(t *testing.T) {
		open := func(dir string, mode colSealModeT) *Collection {
			c, err := Open(Options{Dir: dir, Shards: 3, SegmentSize: 1 << 14, GroupSchemaCount: -1})
			if err != nil {
				t.Fatal(err)
			}
			c.colSealMode.Store(int32(mode))
			return c
		}
		refDir, gotDir := t.TempDir(), t.TempDir()
		ref, got := open(refDir, colSealOff), open(gotDir, colSealBackground)
		keys := colsealMutableOps(t, ref, 4000)
		colsealMutableOps(t, got, 4000)
		got.waitColSeal()
		sealed, col := colsealCensus(got)
		if col < sealed/2 {
			t.Fatalf("only %d of %d sealed segments columnarized; the arm under test is not exercised", col, sealed)
		}
		if _, rc := colsealCensus(ref); rc != 0 {
			t.Fatalf("reference arm columnarized %d segments", rc)
		}
		colsealDiffReads(t, "live", colsealReadsOf(t, ref), colsealReadsOf(t, got))
		colsealDiffGets(t, "live", colsealGetsOf(t, ref, keys), colsealGetsOf(t, got, keys))
		if err := ref.Close(); err != nil {
			t.Fatal(err)
		}
		if err := got.Close(); err != nil {
			t.Fatal(err)
		}
		ref, got = open(refDir, colSealOff), open(gotDir, colSealBackground)
		defer ref.Close()
		defer got.Close()
		if _, c2 := colsealCensus(got); c2 < col {
			t.Errorf("%d columnarized segments after reopen, %d before", c2, col)
		}
		colsealDiffReads(t, "reopened", colsealReadsOf(t, ref), colsealReadsOf(t, got))
		colsealDiffGets(t, "reopened", colsealGetsOf(t, ref, keys), colsealGetsOf(t, got, keys))
	})
	t.Run("archive", func(t *testing.T) {
		open := func(dir string, mode colSealModeT, create bool) *Archive {
			f := OpenArchive
			if create {
				f = CreateArchive
			}
			a, err := f(ArchiveOptions{Dir: dir, SegmentSize: 1 << 14, GroupSchemaCount: -1,
				CategoricalAttrs: []string{"Owner"}, ZoneAttrs: []string{"CompletionDate"}})
			if err != nil {
				t.Fatal(err)
			}
			a.c.colSealMode.Store(int32(mode))
			return a
		}
		refDir, gotDir := t.TempDir(), t.TempDir()
		ref, got := open(refDir, colSealOff, true), open(gotDir, colSealBackground, true)
		for _, a := range []*Archive{ref, got} {
			for i := range 4000 {
				if err := a.Append(colsealAd(t, i)); err != nil {
					t.Fatal(err)
				}
				if i == 1200 {
					installFixtureSchema(t, a.c)
				}
			}
		}
		got.c.waitColSeal()
		sealed, col := colsealCensus(got.c)
		if col < sealed/2 {
			t.Fatalf("only %d of %d sealed segments columnarized", col, sealed)
		}
		colsealDiffReads(t, "live", colsealReadsOf(t, ref.c), colsealReadsOf(t, got.c))
		if err := ref.Close(); err != nil {
			t.Fatal(err)
		}
		if err := got.Close(); err != nil {
			t.Fatal(err)
		}
		ref, got = open(refDir, colSealOff, false), open(gotDir, colSealBackground, false)
		defer ref.Close()
		defer got.Close()
		colsealDiffReads(t, "reopened", colsealReadsOf(t, ref.c), colsealReadsOf(t, got.c))
	})
}

// TestSealColumnarizeCrashBetweenSealAndConversion: a store imaged while a just-sealed segment waits for
// the worker -- sealed, row form, not yet rewritten -- reopens to every record exactly once, and the
// backlog pass converts the segment afterwards. A second image taken mid-commit (the rewrite built and
// staged, not yet swapped) reopens just as cleanly.
func TestSealColumnarizeCrashBetweenSealAndConversion(t *testing.T) {
	const n = 3000
	for _, point := range []string{"before-rewrite", "before-commit"} {
		t.Run(point, func(t *testing.T) {
			dir := t.TempDir()
			c, err := Open(Options{Dir: dir, Shards: 1, SegmentSize: 1 << 14, GroupSchemaCount: -1})
			if err != nil {
				t.Fatal(err)
			}
			for i := range 1000 {
				if err = c.Put([]byte(fmt.Sprintf("%d.0", i)), colsealAd(t, i)); err != nil {
					t.Fatal(err)
				}
			}
			installFixtureSchema(t, c)
			var once sync.Once
			reached, release := make(chan struct{}), make(chan struct{})
			hook := func() {
				once.Do(func() {
					close(reached)
					<-release
				})
			}
			if point == "before-rewrite" {
				colSealConvertHook = func(*segment) { hook() }
			} else {
				colCommitStallHook = hook
			}
			defer func() { colSealConvertHook, colCommitStallHook = nil, nil }()
			for i := 1000; i < n; i++ {
				if err = c.Put([]byte(fmt.Sprintf("%d.0", i)), colsealAd(t, i)); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case <-reached:
			case <-time.After(30 * time.Second):
				t.Fatal("the worker never reached the hook")
			}
			if err = c.syncAll(); err != nil {
				t.Fatal(err)
			}
			img := copyStore(t, dir)
			close(release)
			c.waitColSeal()
			want := colsealReadsOf(t, c)
			if err = c.Close(); err != nil {
				t.Fatal(err)
			}

			r, err := Open(Options{Dir: img, Shards: 1, SegmentSize: 1 << 14, GroupSchemaCount: -1})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			if got := r.Len(); got != n {
				t.Fatalf("Len = %d after reopening the crash image, want %d", got, n)
			}
			colsealDiffReads(t, "crash image", want, colsealReadsOf(t, r))
			sealed, col := colsealCensus(r)
			if col == sealed {
				t.Fatalf("every segment was already columnarized in the image; the crash window was not hit")
			}
			if r.ColumnarizeSealed() == 0 {
				t.Error("the backlog pass converted nothing after the reopen")
			}
			colsealDiffReads(t, "crash image after backlog pass", want, colsealReadsOf(t, r))
		})
	}
}

// TestBacklogOrderNewestFirstFair checks the order a budgeted pass takes its candidates in.
func TestBacklogOrderNewestFirstFair(t *testing.T) {
	mk := func(si int, ids ...uint32) []colSealItem {
		var out []colSealItem
		for _, id := range ids {
			out = append(out, colSealItem{sh: &shard{}, seg: &segment{id: id, used: si}})
		}
		return out
	}
	per := [][]colSealItem{mk(0, 1, 2, 3, 4), mk(1, 7), {}, mk(3, 5, 9)}
	var got []string
	for _, it := range backlogOrder(per) {
		got = append(got, fmt.Sprintf("s%d:%d", it.seg.used, it.seg.id))
	}
	want := []string{"s0:4", "s1:7", "s3:9", "s0:3", "s3:5", "s0:2", "s0:1"}
	if !slices.Equal(got, want) {
		t.Errorf("order %v, want %v", got, want)
	}
}

// TestColumnarBacklogNewestFirstAcrossShards: the budgeted backlog pass spends its budget on each
// shard's newest segments, round-robin, rather than on shard 0's oldest.
func TestColumnarBacklogNewestFirstAcrossShards(t *testing.T) {
	const shards, budget = 4, 6
	c, err := Open(Options{Dir: t.TempDir(), Shards: shards, SegmentSize: 1 << 13, GroupSchemaCount: -1,
		ColumnarSegmentBudget: budget})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for i := range 4000 {
		if err := c.Put([]byte(fmt.Sprintf("%d.0", i)), colsealAd(t, i)); err != nil {
			t.Fatal(err)
		}
	}
	installFixtureSchema(t, c) // after the seals: nothing is columnarized at seal
	if n := c.ColumnarizeSealed(); n != budget {
		t.Fatalf("pass rewrote %d segments, want the budget %d", n, budget)
	}
	perShard := make([]int, shards)
	for si, sh := range c.shards {
		sh.mu.RLock()
		var sealedIDs, colIDs []uint32
		for _, seg := range sh.segs {
			if seg != nil && seg != sh.act && seg.used > 0 {
				sealedIDs = append(sealedIDs, seg.id)
				if seg.columnarized() {
					colIDs = append(colIDs, seg.id)
				}
			}
		}
		sh.mu.RUnlock()
		perShard[si] = len(colIDs)
		if len(sealedIDs) < 3 {
			t.Fatalf("shard %d has only %d sealed segments", si, len(sealedIDs))
		}
		// The columnarized ones are exactly the newest len(colIDs) sealed segments.
		if newest := sealedIDs[len(sealedIDs)-len(colIDs):]; !slices.Equal(colIDs, newest) {
			t.Errorf("shard %d columnarized %v, want its newest %v", si, colIDs, newest)
		}
	}
	if want := []int{2, 2, 1, 1}; !slices.Equal(perShard, want) {
		t.Errorf("per-shard rewrites %v, want %v (round-robin over the budget)", perShard, want)
	}
}

// TestRecolumnarizeStaleNewestFirstAcrossShards: re-converging after a schema change takes the same
// order as the initial backlog.
func TestRecolumnarizeStaleNewestFirstAcrossShards(t *testing.T) {
	const shards, budget = 4, 6
	c, err := Open(Options{Dir: t.TempDir(), Shards: shards, SegmentSize: 1 << 13, GroupSchemaCount: -1,
		ColumnarSegmentBudget: 1000})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for i := range 3000 {
		if err := c.Put([]byte(fmt.Sprintf("%d.0", i)), colsealAd(t, i)); err != nil {
			t.Fatal(err)
		}
	}
	installFixtureSchema(t, c)
	c.ColumnarizeSealed()
	sealed, col := colsealCensus(c)
	if col != sealed {
		t.Fatalf("setup: %d of %d columnarized", col, sealed)
	}
	// A different committed schema makes every columnarized segment stale.
	st := c.schemaScan.Load()
	s2, hot2, ok := c.deriveSchema(4096, 2)
	if !ok {
		t.Fatal("no second schema")
	}
	if s2 == st.schema || len(s2.fields) == len(st.schema.fields) && slices.Equal(hot2, st.hot) {
		// Drop a field to force a material difference.
		fs := slices.Clone(s2.fields[:len(s2.fields)-1])
		s2 = layoutSchema(fs)
		hot2 = nil
	}
	if !c.installSchemaScan(s2, hot2) {
		t.Fatal("second schema did not install")
	}
	if len(c.shards) != shards {
		t.Fatalf("setup: %d shards, want %d", len(c.shards), shards)
	}
	old := sealedSet(c)
	c.colBudget = budget
	if n := c.recolumnarizeStale(); n != budget {
		t.Fatalf("recolumnarizeStale rewrote %d, want %d", n, budget)
	}
	perShard := make([]int, shards)
	for si, sh := range c.shards {
		sh.mu.RLock()
		var sealedIDs, newIDs []uint32
		for _, seg := range sh.segs {
			if seg != nil && seg != sh.act && seg.used > 0 {
				sealedIDs = append(sealedIDs, seg.id)
				if !old[seg] {
					newIDs = append(newIDs, seg.id)
				}
			}
		}
		sh.mu.RUnlock()
		perShard[si] = len(newIDs)
		if newest := sealedIDs[len(sealedIDs)-len(newIDs):]; !slices.Equal(newIDs, newest) {
			t.Errorf("shard %d rewrote %v, want its newest %v", si, newIDs, newest)
		}
	}
	if want := []int{2, 2, 1, 1}; !slices.Equal(perShard, want) {
		t.Errorf("per-shard rewrites %v, want %v", perShard, want)
	}
}

// TestSealColumnarizeEvictsEachSegmentOnce is TestArchiveSealEvictsEachSegmentOnce with a schema
// committed, so every seal is followed by a rewrite that replaces the segment. Each sealed segment
// costs at most two key-eviction walks -- one of the row-form segment by the per-seal reindex, one of
// its columnarized replacement in the swap -- however many seals follow. A re-walk per later seal is
// the quadratic #741 removed; a third walk per segment is the replacement's file-backed key index
// being taken for a fresh one.
func TestSealColumnarizeEvictsEachSegmentOnce(t *testing.T) {
	t.Run("archive", func(t *testing.T) {
		a, err := CreateArchive(ArchiveOptions{Dir: t.TempDir(), SegmentSize: 1 << 12,
			CategoricalAttrs: []string{"Owner"}, GroupSchemaCount: -1})
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()
		for i := range 300 {
			if err := a.Append(colsealAd(t, i)); err != nil {
				t.Fatal(err)
			}
		}
		installFixtureSchema(t, a.c)
		a.c.waitColSeal()
		s0, _ := colsealCensus(a.c)
		w0 := keyEvictWalks(a.c)
		const n = 4000
		for i := 300; i < 300+n; i++ {
			if err := a.Append(colsealAd(t, i)); err != nil {
				t.Fatal(err)
			}
		}
		a.c.waitColSeal()
		a.Reindex()
		sealed, col := colsealCensus(a.c)
		newSeals := sealed - s0
		if newSeals < 20 || col < newSeals {
			t.Fatalf("%d new seals, %d columnarized; the test needs many seals converted", newSeals, col)
		}
		walks := keyEvictWalks(a.c) - w0
		if walks > 2*newSeals {
			t.Errorf("%d key-eviction walks for %d new seals: segments re-walked", walks, newSeals)
		}
		a.Reindex()
		if again := keyEvictWalks(a.c) - w0; again != walks {
			t.Errorf("a Reindex with nothing new sealed walked %d segments", again-walks)
		}
	})
	t.Run("mutable", func(t *testing.T) {
		c, err := Open(Options{Dir: t.TempDir(), Shards: 2, SegmentSize: 1 << 12, GroupSchemaCount: -1})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		for i := range 300 {
			if err := c.Put([]byte(fmt.Sprintf("%d.0", i)), colsealAd(t, i)); err != nil {
				t.Fatal(err)
			}
		}
		installFixtureSchema(t, c)
		c.waitColSeal()
		c.Reindex()
		s0, _ := colsealCensus(c)
		w0 := keyEvictWalks(c)
		for i := 300; i < 4300; i++ {
			if err := c.Put([]byte(fmt.Sprintf("%d.0", i)), colsealAd(t, i)); err != nil {
				t.Fatal(err)
			}
			if i%500 == 0 {
				c.Reindex() // the periodic reindex a daemon runs, interleaved with seals
			}
		}
		c.waitColSeal()
		c.Reindex()
		sealed, col := colsealCensus(c)
		newSeals := sealed - s0
		if newSeals < 20 || col < newSeals {
			t.Fatalf("%d new seals, %d columnarized", newSeals, col)
		}
		if walks := keyEvictWalks(c) - w0; walks > 2*newSeals {
			t.Errorf("%d key-eviction walks for %d new seals", walks, newSeals)
		}
		if after := residentDir(c); after > 4300/4 {
			t.Errorf("directory holds %d entries after conversion and Reindex, want only the active segments'", after)
		}
		for i := range 4300 {
			if _, ok := c.Get([]byte(fmt.Sprintf("%d.0", i))); !ok {
				t.Fatalf("%d.0 missing", i)
			}
		}
	})
}

// TestSealColumnarizeSkipsSidecarBlock: a segment queued for the seal-time rewrite gets no sidecar
// columnar block from the per-seal reindex -- the rewrite is about to store those columns inside it.
// The worker is held until the append (and its reindex) has returned, so the reindex sees the segment
// queued but not yet rewritten.
func TestSealColumnarizeSkipsSidecarBlock(t *testing.T) {
	a, err := CreateArchive(ArchiveOptions{Dir: t.TempDir(), SegmentSize: 1 << 14,
		CategoricalAttrs: []string{"Owner"}, GroupSchemaCount: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	for i := range 1000 {
		if err := a.Append(colsealAd(t, i)); err != nil {
			t.Fatal(err)
		}
	}
	if !a.BuildAndEnableSchemaScan(4096, 8) {
		t.Fatal("schema scan did not enable")
	}
	release := make(chan struct{})
	colSealConvertHook = func(*segment) { <-release }
	defer func() { colSealConvertHook = nil }()
	s0, _ := colsealCensus(a.c)
	builds0 := colSegmentBuilds.Load()
	i := 1000
	for {
		if err := a.Append(colsealAd(t, i)); err != nil {
			t.Fatal(err)
		}
		i++
		if s, _ := colsealCensus(a.c); s > s0 {
			break
		}
	}
	if b := colSegmentBuilds.Load() - builds0; b != 0 {
		t.Errorf("%d sidecar columnar blocks built for a segment queued for the rewrite", b)
	}
	// And the schema pass's cover step, run while the segment is still queued, passes it over too.
	st := a.c.schemaScan.Load()
	a.c.coverSealedSegments(st.schema, st.hot)
	if b := colSegmentBuilds.Load() - builds0; b != 0 {
		t.Errorf("the cover pass built %d sidecar blocks for a segment queued for the rewrite", b)
	}
	close(release)
	a.c.waitColSeal()
	if s, col := colsealCensus(a.c); col != s {
		t.Errorf("%d of %d sealed segments columnarized", col, s)
	}
}

// TestSealColumnarizeCloseWaitsForWorker: Close does not return while the worker is mid-rewrite, since
// the teardown unmaps the segment it is reading.
func TestSealColumnarizeCloseWaitsForWorker(t *testing.T) {
	c, err := Open(Options{Dir: t.TempDir(), Shards: 1, SegmentSize: 1 << 14, GroupSchemaCount: -1})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 800 {
		if err := c.Put([]byte(fmt.Sprintf("%d.0", i)), colsealAd(t, i)); err != nil {
			t.Fatal(err)
		}
	}
	installFixtureSchema(t, c)
	var once sync.Once
	reached, release := make(chan struct{}), make(chan struct{})
	colSealConvertHook = func(*segment) { once.Do(func() { close(reached); <-release }) }
	defer func() { colSealConvertHook = nil }()
	for i := 800; i < 2000; i++ {
		if err := c.Put([]byte(fmt.Sprintf("%d.0", i)), colsealAd(t, i)); err != nil {
			t.Fatal(err)
		}
	}
	<-reached
	closed := make(chan error, 1)
	go func() { closed <- c.Close() }()
	select {
	case <-closed:
		t.Fatal("Close returned while the worker was mid-rewrite")
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Close never returned")
	}
}

// TestSealColumnarizeKeepsRetentionProfile: a columnarized segment keeps the retention profile its row
// form had, in RAM and through a reopen, so value-ordered eviction still sees it.
func TestSealColumnarizeKeepsRetentionProfile(t *testing.T) {
	dir := t.TempDir()
	opts := ArchiveOptions{Dir: dir, SegmentSize: 1 << 14, GroupSchemaCount: -1,
		ZoneAttrs: []string{"CompletionDate"},
		Retention: Retention{MaxAgeAttr: "CompletionDate", MaxAge: 1e12}}
	a, err := CreateArchive(opts)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 1000 {
		if err = a.Append(colsealAd(t, i)); err != nil {
			t.Fatal(err)
		}
	}
	installFixtureSchema(t, a.c)
	for i := 1000; i < 3000; i++ {
		if err = a.Append(colsealAd(t, i)); err != nil {
			t.Fatal(err)
		}
	}
	a.c.waitColSeal()
	check := func(what string, c *Collection) {
		t.Helper()
		col, missing := 0, 0
		for _, sh := range c.shards {
			sh.mu.RLock()
			for _, seg := range sh.segs {
				if seg != nil && seg != sh.act && seg.used > 0 && seg.columnarized() {
					col++
					if seg.profile == nil || !seg.profile.haveValues {
						missing++
					}
				}
			}
			sh.mu.RUnlock()
		}
		if col == 0 {
			t.Fatalf("%s: no columnarized segment", what)
		}
		if missing != 0 {
			t.Errorf("%s: %d of %d columnarized segments have no retention profile", what, missing, col)
		}
	}
	check("live", a.c)
	if err = a.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := OpenArchive(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	check("reopened", r.c)
}

// TestSealColumnarizeDeltaMode: in a delta-mode table the worker rewrites a segment only after the
// seal's collapse, so it never meets a live delta -- nothing has to be materialized -- and every key
// reads back as in a store that never columnarized.
func TestSealColumnarizeDeltaMode(t *testing.T) {
	open := func(mode colSealModeT) *Collection {
		c, err := Open(Options{Dir: t.TempDir(), Shards: 2, SegmentSize: 1 << 14, DeltaMax: 16, GroupSchemaCount: -1})
		if err != nil {
			t.Fatal(err)
		}
		c.colSealMode.Store(int32(mode))
		return c
	}
	ref, got := open(colSealOff), open(colSealBackground)
	defer ref.Close()
	defer got.Close()
	var keys []string
	run := func(c *Collection) {
		keys = keys[:0]
		for i := range 400 {
			k := fmt.Sprintf("z%d.0", i)
			keys = append(keys, k)
			tx := c.Begin()
			tx.Put([]byte(k), jobAd(i, map[string]int64{"N": 0}))
			if r := tx.Commit(); r.Conflicted() {
				t.Fatal("seed conflicted")
			}
		}
		installFixtureSchema(t, c)
		for round := 1; round <= 6; round++ {
			for i := range 40 {
				patch := classad.New()
				patch.InsertAttr("N", int64(round))
				w := c.Begin()
				w.PatchAttrs([]byte(fmt.Sprintf("z%d.0", i)), patch, nil)
				if r := w.Commit(); r.Conflicted() {
					t.Fatal("patch conflicted")
				}
			}
			for i := 400 + (round-1)*150; i < 400+round*150; i++ {
				k := fmt.Sprintf("z%d.0", i)
				tx := c.Begin()
				tx.Put([]byte(k), jobAd(i, map[string]int64{"N": 0}))
				if r := tx.Commit(); r.Conflicted() {
					t.Fatal("filler conflicted")
				}
			}
		}
		for i := 400; i < 1300; i++ {
			keys = append(keys, fmt.Sprintf("z%d.0", i))
		}
	}
	run(ref)
	_, mat0, unres0 := ColumnarDeltaDisposition()
	run(got)
	got.waitColSeal()
	_, mat, unres := ColumnarDeltaDisposition()
	if d, _ := got.DeltaStats(); d == 0 {
		t.Fatal("no deltas written; the test is not exercising delta mode")
	}
	sealed, col := colsealCensus(got)
	if col < sealed/2 {
		t.Fatalf("only %d of %d sealed segments columnarized", col, sealed)
	}
	if mat != mat0 || unres != unres0 {
		t.Errorf("the seal-time rewrite met live deltas: %d materialized, %d unresolved", mat-mat0, unres-unres0)
	}
	colsealDiffGets(t, "delta", colsealGetsOf(t, ref, keys), colsealGetsOf(t, got, keys))
}

// TestSealColumnarizeEncrypted: an encryption-at-rest table columnarized at seal reads every sealed value
// back and writes none of them to disk in the clear.
func TestSealColumnarizeEncrypted(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	dir := t.TempDir()
	_, dataKey := deriveDataKey(t)
	const secret = "ClaimId-seal-time-secret-71c2"
	c, err := Open(Options{Shards: 1, Dir: dir, SegmentSize: 1 << 14, GroupSchemaCount: -1,
		DataKey: dataKey, EncryptedAttrs: []string{"ClaimId"}})
	if err != nil {
		t.Fatal(err)
	}
	const n = 3000
	put := func(i int) {
		if err = c.Put([]byte(fmt.Sprintf("k%d", i)),
			mustAd(t, fmt.Sprintf(`[Owner="alice"; Cpus=%d; JobStatus=%d; ClaimId=%q]`, i, 1+i%5, secret))); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 500 {
		put(i)
	}
	installFixtureSchema(t, c)
	for i := 500; i < n; i++ {
		put(i)
	}
	c.waitColSeal()
	if s, col := colsealCensus(c); col < s/2 {
		t.Fatalf("%d of %d sealed segments columnarized", col, s)
	}
	q, err := vm.Parse("Cpus >= 0")
	if err != nil {
		t.Fatal(err)
	}
	rows, withValue := 0, 0
	for ad := range c.Query(q) {
		rows++
		if v, err := ad.EvaluateAttr("ClaimId").StringValue(); err == nil && v == secret {
			withValue++
		}
	}
	if rows != n || withValue != n {
		t.Errorf("read %d ads (%d carrying the sealed value), want %d of each", rows, withValue, n)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if hits := diskBytesContaining(t, dir, secret); len(hits) != 0 {
		t.Errorf("seal-time columnarization put the secret on disk in the clear, in: %v", hits)
	}
}

// TestSealColumnarizeReconcileQueuesStamp: a delete that lands on a record while its segment is being
// rewritten is carried to the replacement, and the carried stamp is queued for the next sync against the
// REPLACEMENT -- the original names a segment that is being unmapped.
func TestSealColumnarizeReconcileQueuesStamp(t *testing.T) {
	c, err := Open(Options{Dir: t.TempDir(), Shards: 1, SegmentSize: 1 << 14, GroupSchemaCount: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for i := range 600 {
		if err := c.Put([]byte(fmt.Sprintf("%d.0", i)), colsealAd(t, i)); err != nil {
			t.Fatal(err)
		}
	}
	installFixtureSchema(t, c)
	sh := c.shards[0]
	var once sync.Once
	var src *segment
	reached, release := make(chan struct{}), make(chan struct{})
	// The convert hook names the segment; the commit stall holds the build at the reconcile window.
	colSealConvertHook = func(seg *segment) {
		if src == nil {
			src = seg
		}
	}
	colCommitStallHook = func() { once.Do(func() { close(reached); <-release }) }
	defer func() { colCommitStallHook, colSealConvertHook = nil, nil }()
	i := 600
	for {
		if err := c.Put([]byte(fmt.Sprintf("%d.0", i)), colsealAd(t, i)); err != nil {
			t.Fatal(err)
		}
		i++
		select {
		case <-reached:
		default:
			continue
		}
		break
	}
	sh.mu.RLock()
	var victim []byte
	if src != nil {
		for off := 0; off < src.used; {
			o := uint32(off)
			rl := recTotalLen(src.data, o)
			if rl == 0 {
				break
			}
			if !recIsMarker(src.data, o) && recSuperseded(src.data, o) == seqMax && len(recKey(src.data, o)) > 0 {
				victim = append([]byte(nil), recKey(src.data, o)...)
				break
			}
			off += int(rl)
		}
	}
	sh.mu.RUnlock()
	if victim == nil {
		close(release)
		t.Fatal("setup: no live record in the segment being rewritten")
	}
	if !c.Delete(victim) {
		t.Fatal("setup: the delete removed nothing")
	}
	sh.mu.RLock()
	pendingOnSrc := slices.ContainsFunc(sh.dirtySup, func(s supRef) bool { return s.seg == src })
	sh.mu.RUnlock()
	// Stamp flushes are narrow msyncs (msyncSups: one stamp's span), unlike the whole-segment syncs
	// the rewrite itself does before the reconcile. Recorded so a later sync that already flushed the
	// carried stamp -- another rewrite's horizon raise, say -- counts as the stamp having been queued.
	type span struct {
		seg        *segment
		start, end int
	}
	var mu sync.Mutex
	var narrow []span
	rec := func(seg *segment, start int, b []byte) {
		if seg.used > 0 && len(b) < seg.used/2 {
			mu.Lock()
			narrow = append(narrow, span{seg, start, start + len(b)})
			mu.Unlock()
		}
	}
	msyncCopyHook.Store(&rec)
	defer msyncCopyHook.Store(nil)
	close(release)
	c.waitColSeal()
	if _, ok := c.Get(victim); ok {
		t.Fatalf("%s came back after the rewrite", victim)
	}
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	dst := sh.segs[src.id]
	if dst == src || !dst.columnarized() {
		t.Fatal("the segment was not rewritten")
	}
	onSrc := slices.ContainsFunc(sh.dirtySup, func(s supRef) bool { return s.seg == src })
	onDst := slices.ContainsFunc(sh.dirtySup, func(s supRef) bool { return s.seg == dst })
	if !onDst {
		mu.Lock()
		onDst = slices.ContainsFunc(narrow, func(s span) bool { return s.seg == dst })
		mu.Unlock()
	}
	if onSrc {
		t.Errorf("a pending stamp still names the retired source segment")
	}
	if pendingOnSrc && !onDst {
		t.Errorf("the delete's stamp was pending on the source, and nothing queues the copy on the replacement")
	}
	t.Logf("stamp pending on source before the swap: %v; queued or flushed on the replacement after: %v", pendingOnSrc, onDst)
}

// TestSealColumnarizeInMemory: an in-memory collection is columnarized at seal too, and since the
// seal-time path runs no Reindex, the replacement gets its attribute index directly; reads match a
// store that never columnarized.
func TestSealColumnarizeInMemory(t *testing.T) {
	open := func(mode colSealModeT) *Collection {
		c, err := Open(Options{Shards: 2, SegmentSize: 1 << 14, GroupSchemaCount: -1, CategoricalAttrs: []string{"Owner"}})
		if err != nil {
			t.Fatal(err)
		}
		c.colSealMode.Store(int32(mode))
		return c
	}
	ref, got := open(colSealOff), open(colSealBackground)
	defer ref.Close()
	defer got.Close()
	keys := colsealMutableOps(t, ref, 3000)
	colsealMutableOps(t, got, 3000)
	got.waitColSeal()
	sealed, col := colsealCensus(got)
	if col < sealed/2 {
		t.Fatalf("only %d of %d sealed segments columnarized", col, sealed)
	}
	unindexed := 0
	for _, sh := range got.shards {
		sh.mu.RLock()
		for _, seg := range sh.segs {
			if seg != nil && seg != sh.act && seg.columnarized() && seg.idx.Load() == nil && seg.msidx.Load() == nil {
				unindexed++
			}
		}
		sh.mu.RUnlock()
	}
	if unindexed != 0 {
		t.Errorf("%d columnarized segments have no attribute index", unindexed)
	}
	colsealDiffReads(t, "in-memory", colsealReadsOf(t, ref), colsealReadsOf(t, got))
	colsealDiffGets(t, "in-memory", colsealGetsOf(t, ref, keys), colsealGetsOf(t, got, keys))
}

// TestSealColumnarizeInternAtSeal: an archive that interns at seal columnarizes the INTERNED segment.
// Columnarizing first would hand InternSealed a segment without a dictionary, which it reseals back to
// row form.
func TestSealColumnarizeInternAtSeal(t *testing.T) {
	a, err := CreateArchive(ArchiveOptions{Dir: t.TempDir(), SegmentSize: 1 << 14, GroupSchemaCount: -1, InternAtSeal: true})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	for i := range 1000 {
		if err := a.Append(colsealAd(t, i)); err != nil {
			t.Fatal(err)
		}
	}
	installFixtureSchema(t, a.c)
	before, _ := colsealCensus(a.c)
	for i := 1000; i < 4000; i++ {
		if err := a.Append(colsealAd(t, i)); err != nil {
			t.Fatal(err)
		}
	}
	a.c.waitColSeal()
	sealed, col := colsealCensus(a.c)
	if want := sealed - before; col < want {
		t.Errorf("%d segments columnarized, want the %d sealed after the schema", col, want)
	}
	noDict := 0
	for _, sh := range a.c.shards {
		sh.mu.RLock()
		for _, seg := range sh.segs {
			if seg != nil && seg != sh.act && seg.used > 0 && seg.dict.Load() == nil {
				noDict++
			}
		}
		sh.mu.RUnlock()
	}
	if noDict != 0 {
		t.Errorf("%d sealed segments are not interned", noDict)
	}
	if got := a.Count(); got != 4000 {
		t.Errorf("Count = %d, want 4000", got)
	}
}

// TestSealColumnarizeWaitsForCollapse: in delta mode a sealed segment is not handed to the worker
// while a collapse is still owed -- here, another goroutine holds the collapse -- because until it
// runs the segment can hold a live delta. The next hook after the collapse hands it over.
func TestSealColumnarizeWaitsForCollapse(t *testing.T) {
	c, err := Open(Options{Dir: t.TempDir(), Shards: 1, SegmentSize: 1 << 14, DeltaMax: 16, GroupSchemaCount: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	put := func(i int) {
		tx := c.Begin()
		tx.Put([]byte(fmt.Sprintf("z%d.0", i)), jobAd(i, map[string]int64{"N": 0}))
		if r := tx.Commit(); r.Conflicted() {
			t.Fatal("conflicted")
		}
	}
	for i := range 300 {
		put(i)
	}
	installFixtureSchema(t, c)
	c.waitColSeal()
	s0, _ := colsealCensus(c)
	c.collapsing.Store(true) // a collapse in flight elsewhere
	i := 300
	for {
		put(i)
		i++
		if s, _ := colsealCensus(c); s > s0 {
			break
		}
	}
	c.columnarizeAtSealNow()
	sh := c.shards[0]
	if !sh.colSealPending.Load() {
		t.Error("the seal was consumed while a collapse was still owed")
	}
	if _, col := colsealCensus(c); col != 0 {
		t.Errorf("%d segments columnarized while a collapse was in flight", col)
	}
	c.collapsing.Store(false)
	put(i)
	c.waitColSeal()
	if s, col := colsealCensus(c); col != s-s0 {
		t.Errorf("%d columnarized after the collapse, want the %d sealed since the schema", col, s-s0)
	}
}

// TestSealColumnarizeTruncateWhileQueued: a Truncate (which retires segments without maintMu) landing
// while sealed segments wait for the worker leaves nothing for the worker to read: the queued segments
// are refused rather than rewritten from released memory, and the reopened store holds only what was
// written after the truncate.
func TestSealColumnarizeTruncateWhileQueued(t *testing.T) {
	dir := t.TempDir()
	c, err := Open(Options{Dir: dir, Shards: 1, SegmentSize: 1 << 13, GroupSchemaCount: -1})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 500 {
		if err = c.Put([]byte(fmt.Sprintf("%d.0", i)), colsealAd(t, i)); err != nil {
			t.Fatal(err)
		}
	}
	installFixtureSchema(t, c)
	var once sync.Once
	reached, release := make(chan struct{}), make(chan struct{})
	colSealConvertHook = func(*segment) { once.Do(func() { close(reached); <-release }) }
	defer func() { colSealConvertHook = nil }()
	// Several seals queue up behind the one the worker is held on.
	for i := 500; i < 2500; i++ {
		if err = c.Put([]byte(fmt.Sprintf("%d.0", i)), colsealAd(t, i)); err != nil {
			t.Fatal(err)
		}
	}
	<-reached
	c.Truncate()
	close(release)
	c.waitColSeal()
	for i := range 50 {
		if err = c.Put([]byte(fmt.Sprintf("after%d", i)), colsealAd(t, i)); err != nil {
			t.Fatal(err)
		}
	}
	if got := c.Len(); got != 50 {
		t.Fatalf("Len = %d after the truncate, want 50", got)
	}
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := Open(Options{Dir: dir, Shards: 1, SegmentSize: 1 << 13, GroupSchemaCount: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if got := r.Len(); got != 50 {
		t.Errorf("Len = %d after reopen, want 50: truncated records came back", got)
	}
}

// TestSealColumnarizeDeferredDiscard: a Discard deferred behind a reader is torn down on that reader's
// goroutine when it releases, and the teardown's wait for the worker -- here held mid-rewrite --
// completes once the rewrite does. The worker never enters the close gate, so it is never the
// goroutine running that teardown.
func TestSealColumnarizeDeferredDiscard(t *testing.T) {
	c, err := Open(Options{Dir: t.TempDir(), Shards: 1, SegmentSize: 1 << 14, GroupSchemaCount: -1})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 800 {
		if err = c.Put([]byte(fmt.Sprintf("%d.0", i)), colsealAd(t, i)); err != nil {
			t.Fatal(err)
		}
	}
	installFixtureSchema(t, c)
	var once sync.Once
	reached, release := make(chan struct{}), make(chan struct{})
	colSealConvertHook = func(*segment) { once.Do(func() { close(reached); <-release }) }
	defer func() { colSealConvertHook = nil }()
	for i := 800; i < 2000; i++ {
		if err = c.Put([]byte(fmt.Sprintf("%d.0", i)), colsealAd(t, i)); err != nil {
			t.Fatal(err)
		}
	}
	<-reached
	if !c.AcquireRead() {
		t.Fatal("reader not admitted")
	}
	if err = c.Discard(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		c.ReleaseRead() // the last reader out runs the deferred teardown, here
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("the teardown did not wait for the rewrite in progress")
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the deferred teardown never finished: deadlocked on the worker")
	}
}

// TestSealColumnarizeCloseDuringMaintenance: a worker waiting for maintMu behind a long maintenance
// pass does not make Close wait out the pass; it abandons its queue once closing starts.
func TestSealColumnarizeCloseDuringMaintenance(t *testing.T) {
	c, err := Open(Options{Dir: t.TempDir(), Shards: 1, SegmentSize: 1 << 14, GroupSchemaCount: -1})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 800 {
		if err = c.Put([]byte(fmt.Sprintf("%d.0", i)), colsealAd(t, i)); err != nil {
			t.Fatal(err)
		}
	}
	installFixtureSchema(t, c)
	c.maintMu.Lock() // a retrain or merge in progress
	for i := 800; i < 2000; i++ {
		if err = c.Put([]byte(fmt.Sprintf("%d.0", i)), colsealAd(t, i)); err != nil {
			c.maintMu.Unlock()
			t.Fatal(err)
		}
	}
	closed := make(chan error, 1)
	go func() { closed <- c.Close() }()
	select {
	case err = <-closed:
		c.maintMu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		c.maintMu.Unlock()
		t.Fatal("Close waited on the maintenance pass the worker was queued behind")
	}
}

// TestColumnarizeAfterPolicyWidenKeepsValues: a segment holding values in the clear for an attribute the
// sealing policy has since been widened to cover is columnarized -- at seal, and by the backlog pass --
// without losing that attribute. The canonical form the columns are built from re-seals the value, the
// stored form holds it as a literal, and deciding "is this in a column" from each form separately had
// the column leave it out and the remnant strip it: every record of the segment lost it.
func TestColumnarizeAfterPolicyWidenKeepsValues(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	for _, path := range []string{"seal-time", "backlog"} {
		t.Run(path, func(t *testing.T) {
			_, dataKey := deriveDataKey(t)
			c, err := Open(Options{Dir: t.TempDir(), Shards: 1, SegmentSize: 1 << 14, GroupSchemaCount: -1, DataKey: dataKey})
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if path == "backlog" {
				c.colSealMode.Store(int32(colSealOff))
			}
			const n = 1500
			for i := range 400 {
				if err = c.Put([]byte(fmt.Sprintf("%d.0", i)), colsealAd(t, i)); err != nil {
					t.Fatal(err)
				}
			}
			installFixtureSchema(t, c)
			if _, ok := c.schemaScan.Load().schema.byID[c.intern.Intern("Owner")]; !ok {
				t.Fatal("fixture: Owner is not a schema field")
			}
			for i := 400; i < 900; i++ {
				if err = c.Put([]byte(fmt.Sprintf("%d.0", i)), colsealAd(t, i)); err != nil {
					t.Fatal(err)
				}
			}
			c.waitColSeal()
			// Widen: Owner is sealed from here on, and the segments still to be columnarized hold it in
			// the clear.
			if err = c.SetEncryptedAttrs([]string{"Owner"}); err != nil {
				t.Fatal(err)
			}
			for i := 900; i < n; i++ {
				if err = c.Put([]byte(fmt.Sprintf("%d.0", i)), colsealAd(t, i)); err != nil {
					t.Fatal(err)
				}
			}
			if path == "backlog" {
				if c.ColumnarizeSealed() == 0 {
					t.Fatal("the backlog pass converted nothing")
				}
			} else {
				c.waitColSeal()
			}
			if _, col := colsealCensus(c); col == 0 {
				t.Fatal("nothing columnarized")
			}
			for i := range n {
				ad, ok := c.Get([]byte(fmt.Sprintf("%d.0", i)))
				if !ok {
					t.Fatalf("%d.0 missing", i)
				}
				if got, _ := ad.EvaluateAttrString("Owner"); got != fmt.Sprintf("user%d", i%7) {
					t.Fatalf("%d.0: Owner = %q, want user%d", i, got, i%7)
				}
			}
			q := mustQuery(t, `Owner == "user3"`)
			want := 0
			for i := range n {
				if i%7 == 3 {
					want++
				}
			}
			got := 0
			for range c.Query(q) {
				got++
			}
			if got != want {
				t.Errorf(`Owner == "user3": %d records, want %d`, got, want)
			}
		})
	}
}

// TestSealColumnarizeRefusedRewriteGetsSidecar: when the worker's rewrite is refused, the segment keeps
// its row form, is no longer marked as queued, and gets the sidecar columnar block its seal skipped.
func TestSealColumnarizeRefusedRewriteGetsSidecar(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	c, err := Open(Options{Dir: t.TempDir(), Shards: 1, SegmentSize: 1 << 14, GroupSchemaCount: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for i := range 600 {
		if err = c.Put([]byte(fmt.Sprintf("%d.0", i)), colsealAd(t, i)); err != nil {
			t.Fatal(err)
		}
	}
	installFixtureSchema(t, c)
	var refused *segment
	colSealConvertHook = func(seg *segment) {
		if refused == nil {
			refused = seg
			seg.stoppedAtDamage = true // verifyForRewrite refuses it
		}
	}
	defer func() { colSealConvertHook = nil }()
	_, failed0, _ := ColumnarizedAtSeal()
	s0, _ := colsealCensus(c)
	for i := 600; ; i++ {
		if err = c.Put([]byte(fmt.Sprintf("%d.0", i)), colsealAd(t, i)); err != nil {
			t.Fatal(err)
		}
		if s, _ := colsealCensus(c); s > s0 {
			break
		}
	}
	c.waitColSeal()
	if refused == nil {
		t.Fatal("the worker never reached the segment")
	}
	if _, failed, _ := ColumnarizedAtSeal(); failed == failed0 {
		t.Error("the refusal was not counted")
	}
	if refused.columnarized() {
		t.Fatal("the refused segment is columnarized")
	}
	if refused.colPending.Load() {
		t.Error("the refused segment is still marked queued")
	}
	if refused.colblk.Load() == nil {
		t.Error("the refused segment has no sidecar columnar block")
	}
}

// TestColumnarizeAfterPolicyWidenWritesNoPlaintextColumn: once the sealing policy covers an attribute,
// columnarizing a segment that still holds that attribute's values in the clear -- at seal and in the
// backlog pass -- writes none of them into a column or a sidecar. They stay in the records, as written,
// until a migration seals them; a fresh column of them would be a new plaintext copy on disk of values
// the policy says are secret, with every read still correct.
//
// The columns are read back decompressed (every block's record reconstruction), because their regions
// are compressed and a plaintext value there is not a byte substring of the file. Sidecar files are
// scanned raw. The records themselves are not scanned: their clear values are the legacy ones this
// leaves alone.
func TestColumnarizeAfterPolicyWidenWritesNoPlaintextColumn(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	dir := t.TempDir()
	_, dataKey := deriveDataKey(t)
	c, err := Open(Options{Dir: dir, Shards: 1, SegmentSize: 1 << 14, GroupSchemaCount: -1, DataKey: dataKey})
	if err != nil {
		t.Fatal(err)
	}
	owner := func(i int) string { return fmt.Sprintf("widened-owner-%d", i%5) }
	put := func(i int) {
		t.Helper()
		ad := mustAd(t, fmt.Sprintf(`[ ClusterId = %d; ProcId = %d; Owner = %q; JobStatus = %d; Cmd = "/bin/sleep" ]`,
			i, i%10, owner(i), 1+i%5))
		if perr := c.Put([]byte(fmt.Sprintf("%d.0", i)), ad); perr != nil {
			t.Fatal(perr)
		}
	}
	// Every pre-widen record is written, and the schema committed, with nothing columnarized yet: each
	// segment the test inspects is converted after the widen.
	c.colSealMode.Store(int32(colSealOff))
	for i := range 1200 {
		put(i)
	}
	installFixtureSchema(t, c)
	if _, ok := c.schemaScan.Load().schema.byID[c.intern.Intern("Owner")]; !ok {
		t.Fatal("fixture: Owner is not a schema field")
	}
	if _, col := colsealCensus(c); col != 0 {
		t.Fatalf("fixture: %d segments columnarized before the widen", col)
	}
	if err = c.SetEncryptedAttrs([]string{"Owner"}); err != nil {
		t.Fatal(err)
	}
	// Seal-time: the segment that was active at the widen seals now and is converted by the worker.
	c.colSealMode.Store(int32(colSealBackground))
	conv0, _, _ := ColumnarizedAtSeal()
	for i := 1200; i < 1500; i++ {
		put(i)
	}
	c.waitColSeal()
	if conv, _, _ := ColumnarizedAtSeal(); conv == conv0 {
		t.Fatal("the seal-time worker converted nothing after the widen")
	}
	// Backlog: the older pre-widen segments.
	if c.ColumnarizeSealed() == 0 {
		t.Fatal("the backlog pass converted nothing")
	}
	sealed, col := colsealCensus(c)
	if col != sealed {
		t.Fatalf("%d of %d sealed segments columnarized", col, sealed)
	}

	// Every read still sees every owner.
	for i := range 1500 {
		ad, ok := c.Get([]byte(fmt.Sprintf("%d.0", i)))
		if !ok {
			t.Fatalf("%d.0 missing", i)
		}
		if got, _ := ad.EvaluateAttrString("Owner"); got != owner(i) {
			t.Fatalf("%d.0: Owner = %q, want %q", i, got, owner(i))
		}
	}

	// What the columns hold.
	inColumns := 0
	for _, sh := range c.shards {
		segs := sh.pinSealed(func(seg *segment) bool { return seg.columnarized() })
		for _, seg := range segs {
			cs := seg.colblk.Load()
			if cs == nil {
				continue
			}
			for _, b := range cs.blocks {
				for k := 0; k < b.n; k++ {
					w, rerr := b.reconstruct(k, nil)
					if rerr != nil {
						unpinAll(segs)
						t.Fatalf("segment %d: %v", seg.id, rerr)
					}
					if bytes.Contains(w, []byte("widened-owner-")) {
						inColumns++
					}
				}
			}
		}
		unpinAll(segs)
	}
	if inColumns != 0 {
		t.Errorf("%d column rows hold a widened attribute's value in the clear", inColumns)
	}
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}
	var sidecars []string
	err = filepath.WalkDir(dir, func(p string, d os.DirEntry, werr error) error {
		if werr != nil || d.IsDir() || !strings.HasSuffix(p, ".idx") {
			return werr
		}
		b, rerr := os.ReadFile(p)
		if rerr != nil {
			return rerr
		}
		if bytes.Contains(b, []byte("widened-owner-")) {
			sidecars = append(sidecars, d.Name())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(sidecars) != 0 {
		t.Errorf("sidecars hold a widened attribute's value in the clear: %v", sidecars)
	}
}
