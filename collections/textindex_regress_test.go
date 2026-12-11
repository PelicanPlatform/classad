package collections

// Regression tests from an independent review of the text index: delta records, parenthesized
// literals, a narrowed encryption policy, redacted reads, and matchmaking over textMatchAll.

import (
	"fmt"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections/vm"
)

func TestTextIndexRegressDeltaSealed(t *testing.T) {
	dir := t.TempDir()
	opts := Options{Dir: dir, Shards: 1, SegmentSize: 1 << 13, DeltaMax: 16,
		TextIndexes: [][]string{{"Cmd", "Args"}, {"*"}}}
	c, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 50; i++ {
		ad := classad.New()
		ad.InsertAttr("N", int64(i))
		ad.InsertAttrString("Cmd", "foo")
		ad.InsertAttrString("Args", "x")
		if err := c.Put([]byte(fmt.Sprintf("k%04d.0", i)), ad); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 50; i++ {
		patch := classad.New()
		patch.InsertAttrString("Args", "bar")
		w := c.Begin()
		w.PatchAttrs([]byte(fmt.Sprintf("k%04d.0", i)), patch, nil)
		if r := w.Commit(); r.Conflicted() {
			t.Fatal("conflict")
		}
	}
	for i := 0; i < 1500; i++ {
		ad := classad.New()
		ad.InsertAttr("N", int64(i))
		ad.InsertAttrString("Cmd", "filler")
		if err := c.Put([]byte(fmt.Sprintf("f%05d", i)), ad); err != nil {
			t.Fatal(err)
		}
	}
	c.Reindex()
	if d, _ := c.DeltaStats(); d == 0 {
		t.Fatal("no deltas")
	}
	defer c.Close()
	{
		q, _ := vm.Parse(`textMatch({Cmd, Args}, "foo bar")`)
		up := c.planIndex(q.Probes())
		sh := c.shards[0]
		for i, seg := range sh.segs {
			si := seg.readIdx()
			if si == nil {
				t.Logf("seg %d act=%v no index used=%d", i, seg == sh.act, seg.used)
				continue
			}
			cand := si.candidateOffsets(up)
			n := uint64(0)
			if cand != nil {
				n = cand.GetCardinality()
			}
			nd := 0
			for off := 0; off < seg.used; {
				tl := recTotalLen(seg.data, uint32(off))
				if tl == 0 {
					break
				}
				if !recIsMarker(seg.data, uint32(off)) && recIsDelta(seg.data, uint32(off)) {
					nd++
					if cand != nil && cand.Contains(uint32(off)) {
						t.Logf("delta at %d is a candidate", off)
					}
				}
				off += int(tl)
			}
			t.Logf("deltas=%d", nd)
			t.Logf("seg %d act=%v %T covers=%v upto=%d used=%d cand=%d", i, seg == sh.act, si, si.covers(up), si.coveredUpto(), seg.used, n)
		}
	}
	s, tot := dnfSidecarCounts(c)
	t.Logf("sidecar segments %d/%d", s, tot)
	for _, expr := range []string{
		`textMatch({Cmd, Args}, "foo bar")`,
		`textMatchAll("foo bar")`,
		`textMatch(Cmd, "foo")`,
		`textMatch({Cmd, Args}, "*oo *a*")`,
		`textMatchAll("*o* *ar")`,
		`textMatch(Cmd, "*o*")`,
		`textMatch(Cmd, "*oo -*ar*")`,
	} {
		q, _ := vm.Parse(expr)
		want := scanMatches(t, c, q)
		got := collectQuery(t, c, expr)
		t.Logf("%s: got %d want %d plan=%s", expr, len(got), len(want), textPlan(t, c, expr).Plan)
		sigsEqual(t, expr, got, want)
		var st ScanStats
		for range c.QueryRawWireStats(q, []string{"N"}, false, &st) {
		}
		d1, d2 := c.DeltaStats()
		t.Logf("stats %+v deltaRead=%v deltas=%v %v", st, c.deltaRead, d1, d2)
	}
}

func TestTextIndexRegressSealedNarrowed(t *testing.T) {
	_, dataKey := deriveDataKey(t)
	c, err := Open(Options{Shards: 1, Dir: t.TempDir(), DataKey: dataKey,
		EncryptedAttrs: []string{"Note"}, TextIndexes: [][]string{{"*"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for i := 0; i < 50; i++ {
		if err := c.Put([]byte(fmt.Sprintf("k%d", i)), mustAd(t, fmt.Sprintf(`[N=%d; Note="hello world"]`, i))); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.SetEncryptedAttrs(nil); err != nil {
		t.Fatal(err)
	}
	c.Reindex()
	for _, expr := range []string{`textMatchAll("hello")`, `textMatchAll("*ell*")`, `textMatchAll("*orld")`} {
		q, _ := vm.Parse(expr)
		want := scanMatches(t, c, q)
		got := collectQuery(t, c, expr)
		t.Logf("got %d want %d plan=%s", len(got), len(want), textPlan(t, c, expr).Plan)
		sigsEqual(t, expr, got, want)
	}
}

func TestTextIndexRegressRedacted(t *testing.T) {
	_, dataKey := deriveDataKey(t)
	for _, idx := range [][][]string{nil, {{"*"}}} {
		c, err := Open(Options{Shards: 1, Dir: t.TempDir(), DataKey: dataKey,
			EncryptedAttrs: []string{"Note"}, TextIndexes: idx})
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 20; i++ {
			if err := c.Put([]byte(fmt.Sprintf("k%d", i)), mustAd(t, fmt.Sprintf(`[N=%d; Note="hello world"; ClaimId="secretword"; _condor_Foo = "secrettwo"]`, i))); err != nil {
				t.Fatal(err)
			}
		}
		c.Reindex()
		for _, expr := range []string{`textMatchAll("hello")`, `Note == "hello world"`, `textMatch(Note, "hello")`, `textMatchAll("secretword")`, `textMatchAll("secrettwo")`} {
			q, _ := vm.Parse(expr)
			n, nr := 0, 0
			for range c.Query(q) {
				n++
			}
			for range c.QueryRedacted(q) {
				nr++
			}
			nw := 0
			for range c.QueryRawWire(q, []string{"N"}, true) {
				nw++
			}
			t.Logf("idx=%v %s: full=%d redacted=%d rawwire-redacted=%d", idx, expr, n, nr, nw)
		}
		c.Close()
	}
}

func TestTextIndexRegressMatchmaking(t *testing.T) {
	for _, idx := range [][][]string{nil, {{"*"}}} {
		c, err := Open(Options{Shards: 1, TextIndexes: idx})
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 20; i++ {
			slot := mustAd(t, fmt.Sprintf(`[Name="slot%d"; Arch="X86_64"; Requirements=true]`, i))
			if err := c.Put([]byte(fmt.Sprintf("s%d", i)), slot); err != nil {
				t.Fatal(err)
			}
		}
		c.Reindex()
		job := classad.New()
		job.InsertAttrString("Cmd", "/bin/gpujob")
		e, _ := classad.ParseExpr(`textMatchAll("gpujob")`)
		job.InsertExpr("Requirements", e)
		n := 0
		for range c.Match(job) {
			n++
		}
		t.Logf("idx=%v matches=%d", idx, n)
		c.Close()
	}
}

func TestTextIndexRegressDelta(t *testing.T) {
	for _, persist := range []bool{true} { // an in-memory store writes no deltas
		t.Run(fmt.Sprint("persist=", persist), func(t *testing.T) {
			opts := Options{Shards: 1, DeltaMax: 16, ValueAttrs: []string{"N"},
				TextIndexes: [][]string{{"Cmd", "Args"}, {"*"}}}
			if persist {
				opts.Dir = t.TempDir()
				opts.SegmentSize = 1 << 14
			}
			c, err := Open(opts)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			for i := 0; i < 50; i++ {
				ad := classad.New()
				ad.InsertAttr("N", int64(i))
				ad.InsertAttrString("Cmd", "foo")
				ad.InsertAttrString("Args", "x")
				if err := c.Put([]byte(fmt.Sprintf("k%04d.0", i)), ad); err != nil {
					t.Fatal(err)
				}
			}
			c.Reindex()
			for i := 0; i < 50; i++ {
				patch := classad.New()
				patch.InsertAttrString("Args", "bar")
				w := c.Begin()
				w.PatchAttrs([]byte(fmt.Sprintf("k%04d.0", i)), patch, nil)
				if r := w.Commit(); r.Conflicted() {
					t.Fatal("conflict")
				}
			}
			c.Reindex()
			if d, _ := c.DeltaStats(); d == 0 {
				t.Fatal("no deltas")
			}
			for _, expr := range []string{
				`textMatch({Cmd, Args}, "foo bar")`,
				`textMatchAll("foo bar")`,
				`textMatch(Cmd, "foo")`,
				`textMatch({Cmd, Args}, "*oo *a*")`,
				`textMatchAll("*o* *ar")`,
				`textMatch(Cmd, "*o*")`,
				`textMatch(Cmd, "*oo -*ar*")`,
			} {
				q, _ := vm.Parse(expr)
				want := scanMatches(t, c, q)
				got := collectQuery(t, c, expr)
				t.Logf("%s: got %d want %d plan=%s", expr, len(got), len(want), textPlan(t, c, expr).Plan)
				sigsEqual(t, expr, got, want)
			}
		})
	}
}

func TestTextIndexRegressParenLiteral(t *testing.T) {
	for _, persist := range []bool{false, true} {
		t.Run(fmt.Sprint("persist=", persist), func(t *testing.T) {
			opts := Options{Shards: 1, TextIndexes: [][]string{{"*"}}}
			if persist {
				opts.Dir = t.TempDir()
				opts.SegmentSize = 1 << 13
			}
			c, err := Open(opts)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			for i := 0; i < 200; i++ {
				ad := classad.New()
				ad.InsertAttr("N", int64(i))
				if i%10 == 0 {
					e, err := classad.ParseExpr(`("hello world")`)
					if err != nil {
						t.Fatal(err)
					}
					ad.InsertExpr("Note", e)
				} else {
					ad.InsertAttrString("Note", "other text")
				}
				if err := c.Put([]byte(fmt.Sprintf("k%04d", i)), ad); err != nil {
					t.Fatal(err)
				}
			}
			c.Reindex()
			for _, expr := range []string{`textMatchAll("hello")`, `textMatchAll("*ell*")`, `textMatchAll("*llo")`} {
				q, _ := vm.Parse(expr)
				want := scanMatches(t, c, q)
				got := collectQuery(t, c, expr)
				t.Logf("got %d want %d plan=%s", len(got), len(want), textPlan(t, c, expr).Plan)
				sigsEqual(t, expr, got, want)
			}
		})
	}
}
