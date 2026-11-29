package collections

import (
	"bytes"
	"fmt"
	"math/rand"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections/vm"
)

// The scan's column prefilter over a sealed segment that has a SIDECAR block but has not been
// columnarized yet. The native rewrite is bounded per maintenance pass and goes oldest first, so on a
// table with a backlog the recent segments a time-bounded query reads are exactly the ones still in
// row form -- and the prefilter used to ask only columnarized segments, so every record there was
// decompressed and matched. These tests pin that the prefilter now asks the sidecar block, and that
// its answers are the record path's answers row for row.

// prefilterArchive builds an archive from ads under one of three columnar layouts:
//
//	"native":  every sealed segment columnarized (the converged state);
//	"sidecar": none columnarized, every sealed segment covered by a sidecar block (budget off);
//	"mixed":   a budget of two segments and one pass, so the oldest are columnarized and the rest
//	           are sidecar-covered -- the backlog shape;
//	"sidecar-reopened": "sidecar", closed and reopened, so the blocks are read back from their
//	           sidecar files and the intern table is rebuilt (a daemon restart).
func prefilterArchive(tb testing.TB, layout string, require []string, ads []*classad.ClassAd) *Archive {
	return prefilterArchiveSized(tb, layout, 64<<10, []string{"T"}, require, ads)
}

func prefilterArchiveSized(tb testing.TB, layout string, segSize int, zones, require []string, ads []*classad.ClassAd) *Archive {
	tb.Helper()
	codec, err := NewZSTDCodec(nil)
	if err != nil {
		tb.Fatal(err)
	}
	opts := ArchiveOptions{Dir: tb.TempDir(), Codec: codec, SegmentSize: segSize,
		ZoneAttrs: zones, SchemaRequireAttrs: require}
	co := archiveCollectionOptions(opts)
	passes := 3
	reopen := layout == "sidecar-reopened"
	if reopen {
		layout = "sidecar"
	}
	switch layout {
	case "native":
	case "sidecar":
		co.ColumnarSegmentBudget = -1
		passes = 1
	case "mixed":
		co.ColumnarSegmentBudget = 2
		passes = 1
	default:
		tb.Fatalf("unknown layout %q", layout)
	}
	c, err := Open(co)
	if err != nil {
		tb.Fatal(err)
	}
	a := &Archive{c: c, dir: opts.Dir}
	tb.Cleanup(func() { a.Close() })
	for i, ad := range ads {
		if i == len(ads)/4 {
			// Intern the later segments, as a long-running archive is: the prefilter must address a
			// segment dictionary's ids through the sidecar block too.
			if _, err := a.RetrainDict(0); err != nil {
				tb.Fatal(err)
			}
		}
		if err := a.Append(ad); err != nil {
			tb.Fatal(err)
		}
	}
	for i := 0; i < passes; i++ {
		if !a.BuildAndEnableSchemaScan(4096, 8) {
			tb.Fatal("no columnar schema derived")
		}
	}
	if reopen {
		if err := a.Close(); err != nil {
			tb.Fatal(err)
		}
		c, err := Open(co)
		if err != nil {
			tb.Fatal(err)
		}
		a = &Archive{c: c, dir: opts.Dir}
		if a.c.schemaScan.Load() == nil {
			tb.Fatal("reopen: the columnar schema did not survive")
		}
	}
	info := a.SchemaScanInfo()
	if info.SealedSegments < 4 || info.CoveredSegments != info.SealedSegments {
		tb.Fatalf("%s: want several sealed segments, all covered; got %+v", layout, info)
	}
	switch layout {
	case "native":
		if info.ColumnarSegments != info.SealedSegments {
			tb.Fatalf("native: %d of %d segments columnarized", info.ColumnarSegments, info.SealedSegments)
		}
	case "sidecar":
		if info.ColumnarSegments != 0 {
			tb.Fatalf("sidecar: %d segments columnarized, want none", info.ColumnarSegments)
		}
	case "mixed":
		if info.ColumnarSegments == 0 || info.ColumnarSegments == info.SealedSegments {
			tb.Fatalf("mixed: %d of %d segments columnarized, want some", info.ColumnarSegments, info.SealedSegments)
		}
	}
	return a
}

// scanIDs runs constraint through the projected scan the dbrpc relay serves an archive with, and
// returns the Id of every row in the order yielded (newest first).
func prefilterScanIDs(tb testing.TB, a *Archive, constraint string, st *ScanStats) []int {
	tb.Helper()
	q, err := vm.Parse(constraint)
	if err != nil {
		tb.Fatalf("parse %q: %v", constraint, err)
	}
	var ids []int
	for raw := range a.c.QueryRawProjectedStats(q, []string{"Id"}, false, false, st) {
		id := -1
		for _, e := range raw.Exprs {
			if rest, ok := bytes.CutPrefix(e, []byte("Id = ")); ok {
				if n, err := strconv.Atoi(string(rest)); err == nil {
					id = n
				}
			}
		}
		if id < 0 {
			tb.Fatalf("%q: row without an Id: %q", constraint, raw.Exprs)
		}
		ids = append(ids, id)
	}
	return ids
}

// referenceIDs is the answer by definition: the constraint evaluated on each ad as appended, kept
// only when exactly true, newest first. It shares nothing with the store.
func prefilterReferenceIDs(tb testing.TB, ads []*classad.ClassAd, constraint string) []int {
	tb.Helper()
	expr, err := classad.ParseExpr(constraint)
	if err != nil {
		tb.Fatalf("parse %q: %v", constraint, err)
	}
	var ids []int
	for i := len(ads) - 1; i >= 0; i-- {
		v := ads[i].EvaluateExprWithTarget(expr, nil)
		if b, err := v.BoolValue(); err == nil && b {
			id, _ := ads[i].EvaluateAttrInt("Id")
			ids = append(ids, int(id))
		}
	}
	return ids
}

func firstIDDiff(a, b []int) (int, bool) {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			return i, false
		}
	}
	return min(len(a), len(b)), len(a) == len(b)
}

// TestPrefilterSidecarEpochShape is the production report: the web API's issues query over an epoch
// history whose recent segments are sidecar-covered but not columnarized. Every record was
// reassembled and none decided from columns; most of them are rejected, by the columns.
func TestPrefilterSidecarEpochShape(t *testing.T) {
	const n = 6000
	ads := make([]*classad.ClassAd, n)
	for i := range ads {
		ads[i] = epochBenchAd(t, i)
		ads[i].InsertAttr("Id", int64(i))
	}
	since := epochBenchBaseT + (n/2)*7
	for _, layout := range []string{"sidecar", "mixed", "native"} {
		a := prefilterArchiveEpoch(t, layout, ads)
		for _, scope := range []string{"true", `Owner == "user3"`} {
			constraint := fmt.Sprintf(`(%s) && EpochWriteDate >= %d && VacateReasonCode isnt undefined`+
				` && (EpochAdType =?= undefined || EpochAdType == "EPOCH")`, scope, since)
			var st ScanStats
			got := prefilterScanIDs(t, a, constraint, &st)
			want := prefilterReferenceIDs(t, ads, constraint)
			if i, ok := firstIDDiff(got, want); !ok {
				t.Fatalf("%s %s: %d rows, want %d; first difference at row %d", layout, scope, len(got), len(want), i)
			}
			if len(want) == 0 {
				t.Fatalf("%s %s: the fixture matches nothing", layout, scope)
			}
			// The records the columns can answer are those of sealed segments: everything but the
			// active one. Most of them must have been answered there.
			if st.RecordsColumnDecided*2 < st.RecordsVisited {
				t.Errorf("%s %s: %d of %d visited records decided from columns (reassembled %d)",
					layout, scope, st.RecordsColumnDecided, st.RecordsVisited, st.RecordsReassembled)
			}
		}
	}
}

func prefilterArchiveEpoch(tb testing.TB, layout string, ads []*classad.ClassAd) *Archive {
	tb.Helper()
	// The epoch archive's production configuration: VacateReasonCode is required in the schema (see
	// htcondordb's defaultEpochSchemaRequireAttrs) and the write time zone-mapped.
	return prefilterArchiveSized(tb, layout, 256<<10, []string{"EpochWriteDate", "EnteredHistoryTime"},
		[]string{"VacateReasonCode"}, ads)
}

// prefilterDiffAd is ad i of the differential fixture, drawn from r. Each attribute a constraint
// reads takes every form the columns treat differently: absent, the column's own type, another
// type (an escape to the cold tail), an undefined or error literal, an expression (which the columns
// must hand back), and strings differing only in case (== folds case, =?= does not).
func prefilterDiffAd(r *rand.Rand, i int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[ Id = %d; T = %d", i, 1000+i)
	pick := func(forms ...string) string { return forms[r.Intn(len(forms))] }
	// A: mostly an int, so the schema keeps it as an int column.
	switch x := r.Intn(20); {
	case x < 11:
		fmt.Fprintf(&b, "; A = %d", r.Intn(100))
	case x < 13:
		// absent
	default:
		fmt.Fprintf(&b, "; A = %s", pick(`7.5`, `"7"`, `undefined`, `error`, `T - 1000`, `Missing + 1`, `true`))
	}
	// S: mostly one of a few strings (a dictionary column), in several cases.
	switch x := r.Intn(20); {
	case x < 12:
		fmt.Fprintf(&b, "; S = %s", pick(`"EPOCH"`, `"epoch"`, `"Epoch"`, `"SPAWN"`, `""`))
	case x < 15:
		// absent
	default:
		fmt.Fprintf(&b, "; S = %s", pick(`5`, `undefined`, `error`, `strcat("EP", "OCH")`, `Owner`, `false`))
	}
	// P: a presence test's subject, sparse but required into the schema.
	switch x := r.Intn(10); {
	case x < 3:
		fmt.Fprintf(&b, "; P = %d", r.Intn(30))
	case x < 8:
		// absent
	default:
		fmt.Fprintf(&b, "; P = %s", pick(`"x"`, `undefined`, `error`, `A`, `Missing`))
	}
	// Owner: every record, mixed case.
	fmt.Fprintf(&b, "; Owner = %s", pick(`"alice"`, `"Alice"`, `"bob"`, `"carol"`))
	// R: rare, so never a schema field -- a query reading it can only have its other conjuncts asked.
	if r.Intn(10) == 0 {
		fmt.Fprintf(&b, "; R = %s", pick(`3`, `"three"`, `undefined`, `A`))
	}
	for f := 0; f < 6; f++ {
		fmt.Fprintf(&b, "; Filler%d = \"filler %d %d\"", f, i%97, f)
	}
	b.WriteString(" ]")
	return b.String()
}

// prefilterAtoms are the leaves of the generated constraints.
var prefilterAtoms = []string{
	`S == "EPOCH"`, `S == "epoch"`, `S =?= "EPOCH"`, `S =!= "EPOCH"`, `S != "SPAWN"`,
	`S =?= undefined`, `S isnt undefined`, `S is undefined`, `S == ""`,
	`A isnt undefined`, `A =?= undefined`, `A >= 50`, `A < 20`, `A == 7`, `A =?= 7`, `A != 3`,
	`P isnt undefined`, `P =?= undefined`, `P > 10`,
	`T >= 2500`, `T < 1800`,
	`Owner == "alice"`, `Owner =?= "Alice"`, `Owner != "bob"`,
	`R =?= undefined`, `R == 3`,
	`true`, `false`, `undefined`, `error`,
}

// prefilterConstraint draws a random boolean combination of atoms, depth at most d.
func prefilterConstraint(r *rand.Rand, d int) string {
	if d == 0 || r.Intn(3) == 0 {
		return prefilterAtoms[r.Intn(len(prefilterAtoms))]
	}
	switch r.Intn(5) {
	case 0, 1:
		return "(" + prefilterConstraint(r, d-1) + " || " + prefilterConstraint(r, d-1) + ")"
	case 2, 3:
		return "(" + prefilterConstraint(r, d-1) + " && " + prefilterConstraint(r, d-1) + ")"
	default:
		return "!(" + prefilterConstraint(r, d-1) + ")"
	}
}

// TestPrefilterSidecarDifferential compares the projected scan with the reference evaluation row for
// row, over every layout, for the production shape and hundreds of generated constraints of the
// shapes the prefilter now serves on sidecar blocks: disjunctions, presence tests, case-sensitive and
// case-folding string comparisons, three-valued literals, and conjunctions reading an attribute the
// schema does not carry (which only the conjunct rejection can use).
func TestPrefilterSidecarDifferential(t *testing.T) {
	r := rand.New(rand.NewSource(20261129))
	const n = 3000
	ads := make([]*classad.ClassAd, n)
	for i := range ads {
		ads[i] = mustAd(t, prefilterDiffAd(r, i))
	}
	constraints := []string{
		`(true) && T >= 2000 && P isnt undefined && (S =?= undefined || S == "EPOCH")`,
		`(Owner == "alice") && T >= 2000 && P isnt undefined && (S =?= undefined || S == "EPOCH")`,
		`T >= 2000 && R isnt undefined && (S =?= undefined || S == "EPOCH")`,
	}
	for len(constraints) < 400 {
		constraints = append(constraints, prefilterConstraint(r, 4))
	}
	for _, layout := range []string{"sidecar", "sidecar-reopened", "mixed", "native"} {
		a := prefilterArchive(t, layout, []string{"A", "S", "P"}, ads)
		if layout == "sidecar" {
			fields := map[string]bool{}
			for _, f := range a.c.schemaScan.Load().schema.fields {
				if name, ok := a.c.intern.Name(f.id); ok {
					fields[name] = true
				}
			}
			for _, want := range []string{"A", "S", "P", "T", "Owner"} {
				if !fields[want] {
					t.Fatalf("schema lacks %s, so the fixture does not exercise its column: %v", want, fields)
				}
			}
		}
		var decided, conj, visited int
		for _, constraint := range constraints {
			var st ScanStats
			got := prefilterScanIDs(t, a, constraint, &st)
			want := prefilterReferenceIDs(t, ads, constraint)
			if i, ok := firstIDDiff(got, want); !ok {
				t.Fatalf("%s: %q: %d rows, want %d; first difference at row %d", layout, constraint, len(got), len(want), i)
			}
			decided += st.RecordsColumnDecided
			conj += st.RecordsConjunctRejected
			visited += st.RecordsVisited
		}
		// The comparison above is only evidence if the columns actually answered: a prefilter that
		// declined every record would agree trivially.
		if decided*2 < visited || conj == 0 {
			t.Errorf("%s: columns decided %d and conjuncts rejected %d of %d visited records", layout, decided, conj, visited)
		}
		t.Logf("%s: %d constraints, %d of %d visited records decided from columns (%d by a conjunct)",
			layout, len(constraints), decided, visited, conj)
	}
}

// BenchmarkEpochSidecarPrefilter times the issues query and two regression shapes over the epoch
// fixture, on a backlog (sidecar-covered, not columnarized) and on a converged archive, reporting
// each one's median over interleaved rounds and its scan counts.
//
//	go test -run '^$' -bench BenchmarkEpochSidecarPrefilter -benchtime 1x
func BenchmarkEpochSidecarPrefilter(b *testing.B) {
	n := epochBenchN()
	ads := make([]*classad.ClassAd, n)
	for i := range ads {
		ads[i] = epochBenchAd(b, i)
		ads[i].InsertAttr("Id", int64(i))
	}
	since := epochBenchBaseT + (n*3/4)*7 // the newest quarter: a recent window
	queries := []struct{ name, expr string }{
		{"issues", fmt.Sprintf(`(true) && EpochWriteDate >= %d && VacateReasonCode isnt undefined`+
			` && (EpochAdType =?= undefined || EpochAdType == "EPOCH")`, since)},
		{"columnar", fmt.Sprintf(`EpochWriteDate >= %d && NumShadowStarts == 2`, since)},
		{"unselective", fmt.Sprintf(`EpochWriteDate >= %d`, since)},
	}
	for _, layout := range []string{"sidecar", "native"} {
		a := prefilterArchiveEpoch(b, layout, ads)
		for _, qc := range queries {
			q, err := vm.Parse(qc.expr)
			if err != nil {
				b.Fatal(err)
			}
			b.Run(layout+"/"+qc.name, func(b *testing.B) {
				for i := 0; i < b.N; i++ {
					const rounds = 9
					times := make([]time.Duration, 0, rounds)
					var st ScanStats
					rows := 0
					for r := 0; r < rounds; r++ {
						st, rows = ScanStats{}, 0
						t0 := time.Now()
						for range a.c.QueryRawProjectedStats(q, epochBenchProjection, false, false, &st) {
							rows++
							if rows >= 20000 {
								break
							}
						}
						times = append(times, time.Since(t0))
					}
					sort.Slice(times, func(x, y int) bool { return times[x] < times[y] })
					b.ReportMetric(float64(times[rounds/2].Microseconds())/1000, "median-ms")
					b.Logf("rows=%d visited=%d decided=%d conjRejected=%d narrow=%d reassembled=%d segs=%d/%d",
						rows, st.RecordsVisited, st.RecordsColumnDecided, st.RecordsConjunctRejected,
						st.RecordsNarrowMatched, st.RecordsReassembled, st.SegmentsScanned, st.SegmentsTotal)
				}
			})
		}
	}
}
