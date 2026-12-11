package collections

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections/vm"
)

var textHoldReasons = []string{
	"Job has gone over memory limit of 2048 megabytes.",
	"Error from slot1_1@e2340.chtc.wisc.edu: disk quota exceeded",
	"Transfer input files failure: connection refused",
	"Job was held by the user",
	"Memory usage exceeded request; peak RSS 4096 MB",
}

var textOwners = []string{"alice", "bob", "carol", "dave"}

// textFixtureIndexes are the text indexes every fixture configures: one attribute alone, two
// searched together, and the global index.
var textFixtureIndexes = [][]string{{"HoldReason"}, {"Cmd", "Args"}, {"*"}}

// textFixture builds a store with free text in HoldReason, Cmd and Args, plus the shapes a text
// index must not get wrong: an expression that evaluates to matching text (an exception), a
// number, an absent attribute, a list, and a private attribute whose text must never be found.
func textFixture(t *testing.T, opts Options, n int) *Collection {
	t.Helper()
	opts.TextIndexes = textFixtureIndexes
	c, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	for i := 0; i < n; i++ {
		if err := c.Put([]byte(fmt.Sprintf("k%05d.0", i)), textAd(t, i)); err != nil {
			t.Fatal(err)
		}
	}
	c.Reindex()
	return c
}

func textAd(t *testing.T, i int) *classad.ClassAd {
	t.Helper()
	ad := jobAd(i, nil)
	owner := textOwners[i%len(textOwners)]
	ad.InsertAttrString("Owner", owner)
	ad.InsertAttrString("Cmd", fmt.Sprintf("/home/%s/run_%d.sh", owner, i%7))
	ad.InsertAttrString("Args", fmt.Sprintf("--input data_%d.csv --mode fast", i%11))
	switch {
	case i%97 == 3:
		// An expression that EVALUATES to matching text: the set index must treat it as an
		// exception, or textMatch(HoldReason, "memory") loses it.
		e, err := classad.ParseExpr(`strcat("Job has gone over ", "memory limit")`)
		if err != nil {
			t.Fatal(err)
		}
		ad.InsertExpr("HoldReason", e)
	case i%89 == 5:
		ad.InsertAttr("HoldReason", int64(i)) // a number: never a field
	case i%83 == 7:
		// absent
	case i%79 == 9:
		e, err := classad.ParseExpr(`{"memory", "list"}`)
		if err != nil {
			t.Fatal(err)
		}
		ad.InsertExpr("HoldReason", e) // a list: textMatch(HoldReason, ...) searches its strings
	default:
		ad.InsertAttrString("HoldReason", textHoldReasons[i%len(textHoldReasons)])
	}
	if i%13 == 0 {
		ad.InsertAttrString("ClaimId", "<127.0.0.1:9618>#secretword") // private: never searched
	}
	return ad
}

var textQueries = []struct {
	expr    string
	indexed bool // the plan answers from a text index
}{
	{`textMatch(HoldReason, "memory")`, true},
	{`textMatch(HoldReason, "MEMORY limit")`, true},
	{`textMatch(HoldReason, "mem*")`, true},
	{`textMatch(HoldReason, "\"gone over\"")`, true},
	{`textMatch(HoldReason, "\"over gone\"")`, true},
	{`textMatch(HoldReason, "memory -limit")`, true},
	{`textMatch(HoldReason, "e2340")`, true},
	{`textMatch(HoldReason, "zzzznothing")`, true},
	{`textMatch(HoldReason, "list")`, true},
	{`textMatch({Cmd, Args}, "alice csv")`, true},
	{`textMatch({Args, Cmd}, "bob data_3")`, true},
	{`textMatch(Cmd, "carol")`, true}, // answered by the Cmd+Args index
	{`textMatch({HoldReason, Cmd}, "memory dave")`, true},
	{`textMatchAll("memory alice")`, true},
	{`textMatchAll("secretword")`, true},
	{`textMatchAll("comp*")`, true},
	{`textMatch(HoldReason, "memory") && ClusterId < 100`, true},
	{`textMatch(Owner, "alice")`, false},        // no text index holds Owner
	{`textMatch(HoldReason, "-memory")`, false}, // no positive term: no probe
	{`!textMatch(HoldReason, "memory")`, false},
	{`textMatch(HoldReason, "memory") || textMatchAll("refused")`, true},
	// Suffix and substring terms, answered by scanning each segment's token dictionary.
	{`textMatch(HoldReason, "*mory")`, true},
	{`textMatch(HoldReason, "*EMOR*")`, true},
	{`textMatch(HoldReason, "*xceed* *uota")`, true},
	{`textMatch(HoldReason, "*2340.chtc*")`, true},
	{`textMatch(HoldReason, "*ot1_1@e23*")`, true},
	{`textMatch(HoldReason, "\"*one over mem*\"")`, true},
	{`textMatch(HoldReason, "\"*one mem*\"")`, true},
	{`textMatch(HoldReason, "*ist")`, true}, // the list exceptions
	{`textMatch(HoldReason, "*zzz*")`, true},
	{`textMatch({Cmd, Args}, "*lice -*ast*")`, true},
	{`textMatch({Cmd, Args}, "*ata_3 *sv")`, true},
	{`textMatchAll("*lic* *emor*")`, true},
	{`textMatchAll("*cretwor*")`, true},         // a private attribute: never found
	{`textMatch(HoldReason, "-*emor*")`, false}, // no positive term: no probe
	{`textMatch(HoldReason, "* *-*")`, false},
}

func textPlan(t *testing.T, c *Collection, expr string) QueryExplain {
	t.Helper()
	q, err := vm.Parse(expr)
	if err != nil {
		t.Fatal(err)
	}
	return c.ExplainQuery(q)
}

// TestTextIndexAnswersTextMatch is the correctness half: every query returns exactly what an
// evaluator scan returns, on an in-memory store and on one whose sealed segments answer from
// their sidecars.
func TestTextIndexAnswersTextMatch(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		opts Options
	}{
		{"memory", Options{Shards: 2}},
		{"sealed", Options{Shards: 2, SegmentSize: 1 << 15}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			opts := tc.opts
			if opts.SegmentSize > 0 {
				if !mmapSupported {
					t.Skip("persistence is unix-only")
				}
				opts.Dir = t.TempDir()
			}
			c := textFixture(t, opts, 600)
			if opts.Dir != "" {
				if sidecar, total := dnfSidecarCounts(c); sidecar == 0 {
					t.Fatalf("no sealed segment is served by a sidecar (%d segments)", total)
				}
			}
			for _, tq := range textQueries {
				ex := textPlan(t, c, tq.expr)
				indexed := ex.Plan == "indexed" || ex.Plan == "indexed-union"
				if indexed != tq.indexed {
					t.Errorf("%s: plan %q (%s), want indexed=%v", tq.expr, ex.Plan, ex.Reason, tq.indexed)
				}
				q, err := vm.Parse(tq.expr)
				if err != nil {
					t.Fatal(err)
				}
				want := scanMatches(t, c, q)
				sigsEqual(t, tq.expr, collectQuery(t, c, tq.expr), want)
			}
			// The fixture must actually exercise the exceptions and the private attribute.
			if n := len(collectQuery(t, c, `textMatch(HoldReason, "memory") && isString(HoldReason) == false`)); n == 0 {
				t.Error("no exceptional HoldReason matched: the exception path is untested")
			}
			if n := len(collectQuery(t, c, `textMatchAll("secretword")`)); n != 0 {
				t.Errorf("textMatchAll found %d records by a private attribute's text", n)
			}
		})
	}
}

// TestTextIndexPrunes is the effect half: the index must narrow the read, not merely be planned.
func TestTextIndexPrunes(t *testing.T) {
	t.Parallel()
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	const n = 600
	c := textFixture(t, Options{Dir: t.TempDir(), Shards: 2, SegmentSize: 1 << 15}, n)
	visited := func(expr string) (ScanStats, int) {
		q, err := vm.Parse(expr)
		if err != nil {
			t.Fatal(err)
		}
		var st ScanStats
		rows := 0
		for range c.QueryRawWireStats(q, []string{"ClusterId"}, false, &st) {
			rows++
		}
		return st, rows
	}
	// "quota" is in one hold reason of five.
	st, rows := visited(`textMatch(HoldReason, "quota")`)
	if rows == 0 {
		t.Fatal("no rows: the fixture does not exercise the probe")
	}
	if st.RecordsVisited > n/3 {
		t.Errorf("visited %d of %d for a fifth of the store; %+v", st.RecordsVisited, n, st)
	}
	st, rows = visited(`textMatchAll("refused")`)
	if rows == 0 || st.RecordsVisited > n/3 {
		t.Errorf("global: %d rows, visited %d of %d; %+v", rows, st.RecordsVisited, n, st)
	}
	// A token no record holds skips every segment whose index has no exceptions -- the
	// global index and Cmd+Args here; HoldReason's exceptional records keep its segments open.
	for _, expr := range []string{`textMatchAll("zzzznothing")`, `textMatch(Cmd, "zzzznothing")`} {
		st, rows = visited(expr)
		if rows != 0 || st.SegmentsIndexSkipped == 0 || st.RecordsVisited > n/10 {
			t.Errorf("%s: %d rows, %+v", expr, rows, st)
		}
	}
	// A private attribute's text is not posted: one record in 13 carries "secretword" in
	// ClaimId, and the global index must not hand any of them to the scan.
	st, rows = visited(`textMatchAll("secretword")`)
	if rows != 0 || st.IndexCandidates != 0 {
		t.Errorf("private text reached the global index: %d rows, %+v", rows, st)
	}
	st, _ = visited(`textMatch(HoldReason, "zzzznothing")`)
	if st.RecordsVisited > n/10 {
		t.Errorf("HoldReason: visited %d, more than its exceptions; %+v", st.RecordsVisited, st)
	}
	// The intersection across tokens: alice's commands with input 3.
	st, rows = visited(`textMatch({Cmd, Args}, "alice data_3")`)
	if rows == 0 || st.RecordsVisited > n/10 {
		t.Errorf("two tokens: %d rows, visited %d of %d; %+v", rows, st.RecordsVisited, n, st)
	}
}

// TestTextIndexSurvivesReopen checks the sidecar round-trip: a reopened store answers from the
// text postings it wrote, without rebuilding them.
func TestTextIndexSurvivesReopen(t *testing.T) {
	t.Parallel()
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	dir := t.TempDir()
	opts := Options{Dir: dir, Shards: 1, SegmentSize: 1 << 15, TextIndexes: textFixtureIndexes}
	c, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 400; i++ {
		if putErr := c.Put([]byte(fmt.Sprintf("k%05d.0", i)), textAd(t, i)); putErr != nil {
			t.Fatal(putErr)
		}
	}
	c.Reindex()
	want := len(collectQuery(t, c, `textMatch(HoldReason, "memory")`))
	c.Close()

	c2, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	c2.Reindex()
	if got := len(collectQuery(t, c2, `textMatch(HoldReason, "memory")`)); got != want || want == 0 {
		t.Errorf("after reopen: %d rows, before %d", got, want)
	}
	ex := textPlan(t, c2, `textMatch(HoldReason, "memory")`)
	if ex.Plan != "indexed" || ex.IndexSegments == 0 {
		t.Errorf("after reopen: plan %q, %d index segments: %s", ex.Plan, ex.IndexSegments, ex.Reason)
	}
	if got := c2.TextIndexes(); len(got) != 3 {
		t.Errorf("TextIndexes after reopen = %v", got)
	}
}

// TestAddTextIndexAtRuntime covers the dynamic path: a query scans until the index is added and
// reindexed, then answers from it with the same rows.
func TestAddTextIndexAtRuntime(t *testing.T) {
	t.Parallel()
	c, err := Open(Options{Shards: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for i := 0; i < 300; i++ {
		if err := c.Put([]byte(fmt.Sprintf("k%05d.0", i)), textAd(t, i)); err != nil {
			t.Fatal(err)
		}
	}
	const expr = `textMatch(HoldReason, "quota")`
	before := len(collectQuery(t, c, expr))
	if ex := textPlan(t, c, expr); ex.Plan == "indexed" {
		t.Fatalf("indexed before any text index exists: %s", ex.Reason)
	}
	if changed, err := c.AddTextIndex([]string{"HoldReason"}); !changed || err != nil {
		t.Fatalf("AddTextIndex = %v, %v", changed, err)
	}
	if changed, _ := c.AddTextIndex([]string{"holdreason"}); changed {
		t.Error("adding the same index again reported a change")
	}
	if _, err := c.AddTextIndex([]string{"*", "Cmd"}); err == nil {
		t.Error("mixing * with named attributes was accepted")
	}
	c.Reindex()
	if ex := textPlan(t, c, expr); ex.Plan != "indexed" {
		t.Errorf("after AddTextIndex+Reindex: plan %q: %s", ex.Plan, ex.Reason)
	}
	if after := len(collectQuery(t, c, expr)); after != before || before == 0 {
		t.Errorf("rows changed with the index: %d before, %d after", before, after)
	}
	if !c.DropTextIndex([]string{"HOLDREASON"}) {
		t.Error("DropTextIndex found nothing")
	}
	if ex := textPlan(t, c, expr); ex.Plan == "indexed" {
		t.Errorf("still indexed after drop: %s", ex.Reason)
	}
}

func TestNormalizeTextAttrs(t *testing.T) {
	for _, tc := range []struct {
		in   []string
		key  string
		fail bool
	}{
		{[]string{"Cmd", "Args"}, "args+cmd", false},
		{[]string{"args", "CMD", "Args"}, "args+cmd", false},
		{[]string{"*"}, "*", false},
		{[]string{"*", "Cmd"}, "", true},
		{[]string{"Res.Mem"}, "", true},
		{nil, "", true},
	} {
		key, _, _, why := normalizeTextAttrs(tc.in)
		if (why != "") != tc.fail || key != tc.key {
			t.Errorf("normalizeTextAttrs(%q) = %q, %q", tc.in, key, why)
		}
	}
}

// TestTextIndexRoutesCount checks a constrained count over a text-indexed attribute is routed to
// the index rather than to the columnar path, which would evaluate every record.
func TestTextIndexRoutesCount(t *testing.T) {
	t.Parallel()
	c := textFixture(t, Options{Shards: 2}, 200)
	for _, expr := range []string{`textMatch(HoldReason, "quota")`, `textMatchAll("refused")`} {
		q, err := vm.Parse(expr)
		if err != nil {
			t.Fatal(err)
		}
		if !c.indexCanPrune(q) {
			t.Errorf("%s: indexCanPrune = false with a text index configured", expr)
		}
	}
	q, err := vm.Parse(`textMatch(Owner, "alice")`)
	if err != nil {
		t.Fatal(err)
	}
	if c.indexCanPrune(q) {
		t.Error("indexCanPrune = true for an attribute no text index holds")
	}
}

// TestTextIndexDifferential compares indexed answers with a scan over random documents and random
// queries drawn from a small vocabulary whose words share prefixes, so prefix runs span several
// tokens, phrases both hit and miss, and negated terms exclude some candidates the index admits.
func TestTextIndexDifferential(t *testing.T) {
	t.Parallel()
	words := []string{"alpha", "alpine", "alp", "beta", "bet", "betamax", "gamma", "Gam", "delta", "x9", "x90"}
	for _, tc := range []struct {
		name string
		opts Options
	}{
		{"memory", Options{Shards: 2}},
		{"sealed", Options{Shards: 2, SegmentSize: 1 << 13}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			opts := tc.opts
			if opts.SegmentSize > 0 {
				if !mmapSupported {
					t.Skip("persistence is unix-only")
				}
				opts.Dir = t.TempDir()
			}
			opts.TextIndexes = [][]string{{"A"}, {"B", "C"}, {"*"}}
			c, err := Open(opts)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { c.Close() })
			rng := rand.New(rand.NewPCG(7, 11))
			text := func() string {
				n := 1 + rng.IntN(5)
				out := make([]string, n)
				for i := range out {
					out[i] = words[rng.IntN(len(words))]
				}
				return strings.Join(out, []string{" ", "-", "/", ", "}[rng.IntN(4)])
			}
			for i := 0; i < 400; i++ {
				ad := classad.New()
				ad.InsertAttr("N", int64(i))
				for _, a := range []string{"A", "B", "C", "D"} {
					if rng.IntN(5) > 0 {
						ad.InsertAttrString(a, text())
					}
				}
				if err = c.Put([]byte(fmt.Sprintf("k%04d", i)), ad); err != nil {
					t.Fatal(err)
				}
			}
			c.Reindex()
			term := func() string {
				w := strings.ToLower(words[rng.IntN(len(words))])
				// A substring of w, possibly empty.
				sub := func() string {
					i := rng.IntN(len(w))
					return w[i : i+rng.IntN(len(w)-i+1)]
				}
				switch rng.IntN(11) {
				case 0:
					return w[:1+rng.IntN(len(w))] + "*"
				case 1:
					return `"` + w + " " + strings.ToLower(words[rng.IntN(len(words))]) + `"`
				case 2:
					return "-" + w
				case 3:
					return "*" + sub() + "*"
				case 4:
					return "*" + w[rng.IntN(len(w)):]
				case 5:
					return "-*" + sub() + "*"
				case 6:
					// A phrase spanning a separator, as *ap2140@uw* does.
					v := strings.ToLower(words[rng.IntN(len(words))])
					return "*" + w[rng.IntN(len(w)):] + []string{"@", "-", "/", "."}[rng.IntN(4)] + v[:1+rng.IntN(len(v))] + "*"
				case 7:
					v := strings.ToLower(words[rng.IntN(len(words))])
					return `"*` + sub() + " " + v + `"`
				}
				return w
			}
			subjects := []string{"A", "B", "C", "{B, C}", "{A, C}", "{A, B, C}"}
			for i := 0; i < 150; i++ {
				n := 1 + rng.IntN(3)
				terms := make([]string, n)
				for j := range terms {
					terms[j] = term()
				}
				// %q escapes a quote and a backslash exactly as a ClassAd string literal does,
				// and the vocabulary holds nothing else that needs it.
				q := strings.Join(terms, " ")
				var expr string
				if rng.IntN(4) == 0 {
					expr = fmt.Sprintf(`textMatchAll(%q)`, q)
				} else {
					expr = fmt.Sprintf(`textMatch(%s, %q)`, subjects[rng.IntN(len(subjects))], q)
				}
				vq, err := vm.Parse(expr)
				if err != nil {
					t.Fatalf("%s: %v", expr, err)
				}
				sigsEqual(t, expr, collectQuery(t, c, expr), scanMatches(t, c, vq))
			}
		})
	}
}

// TestTextIndexArchiveInterned covers the archive whose sealed segments are interned at seal, so
// their records are keyed by a segment dictionary: the global index has to name every attribute
// through that dictionary to tell private attributes apart and post the rest. A record it fails
// to read posts nothing, which would drop matching rows -- so the answers, compared with a scan,
// are the check.
func TestTextIndexArchiveInterned(t *testing.T) {
	t.Parallel()
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	a, err := CreateArchive(ArchiveOptions{Dir: t.TempDir(), SegmentSize: 4096, InternAtSeal: true,
		TextIndexes: [][]string{{"*"}, {"HoldReason"}, {"Cmd", "Args"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	for i := range 300 {
		if err = a.Append(textAd(t, i)); err != nil {
			t.Fatal(err)
		}
	}
	a.Reindex()
	c := a.c
	if sidecar, total := dnfSidecarCounts(c); sidecar == 0 {
		t.Fatalf("no sealed segment is served by a sidecar (%d segments)", total)
	}
	for _, tq := range textQueries {
		q, perr := vm.Parse(tq.expr)
		if perr != nil {
			t.Fatal(perr)
		}
		sigsEqual(t, tq.expr, collectQuery(t, c, tq.expr), scanMatches(t, c, q))
	}
	if ex := textPlan(t, c, `textMatchAll("refused")`); ex.Plan != "indexed" || ex.IndexSegments == 0 {
		t.Errorf("global text probe on the archive: plan %q: %s", ex.Plan, ex.Reason)
	}
	var st ScanStats
	q, err := vm.Parse(`textMatchAll("secretword")`)
	if err != nil {
		t.Fatal(err)
	}
	for range c.QueryRawWireStats(q, []string{"ClusterId"}, false, &st) {
		t.Fatal("a private attribute's text matched")
	}
	if st.IndexCandidates != 0 {
		t.Errorf("private text reached the archive's global index: %+v", st)
	}
}

// TestTextIndexConfigAPI covers configuration on both table kinds: refusals at open, add, a
// duplicate add, a malformed add, listing and drop.
func TestTextIndexConfigAPI(t *testing.T) {
	t.Parallel()
	c, err := Open(Options{TextIndexes: [][]string{{"HoldReason"}, {"Res.Mem"}, {}, {"*", "Cmd"}, {"holdreason"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	refused := c.TextIndexRefusals()
	if len(refused) != 3 {
		t.Fatalf("refusals = %v", refused)
	}
	for _, r := range refused {
		if !strings.HasPrefix(r.String(), "text index on (") {
			t.Errorf("refusal renders as %q", r.String())
		}
	}
	if got := c.TextIndexes(); len(got) != 1 || got[0][0] != "HoldReason" {
		t.Errorf("TextIndexes = %v", got)
	}
	if c.DropTextIndex([]string{"*", "x"}) || c.DropTextIndex([]string{"Cmd"}) {
		t.Error("DropTextIndex removed an index that does not exist")
	}

	if !mmapSupported {
		return
	}
	a, err := CreateArchive(ArchiveOptions{Dir: t.TempDir(), SegmentSize: 4096, TextIndexes: [][]string{{"*", "Cmd"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if len(a.TextIndexRefusals()) != 1 {
		t.Errorf("archive refusals = %v", a.TextIndexRefusals())
	}
	for i := range 100 {
		if err = a.Append(textAd(t, i)); err != nil {
			t.Fatal(err)
		}
	}
	if changed, aerr := a.AddTextIndex([]string{"Cmd", "Args"}); !changed || aerr != nil {
		t.Fatalf("Archive.AddTextIndex = %v, %v", changed, aerr)
	}
	if changed, aerr := a.AddTextIndex([]string{"args", "cmd"}); changed || aerr != nil {
		t.Errorf("duplicate add = %v, %v", changed, aerr)
	}
	if _, aerr := a.AddTextIndex([]string{"a.b"}); aerr == nil {
		t.Error("a nested path was accepted")
	}
	if got := a.TextIndexes(); len(got) != 1 {
		t.Errorf("archive TextIndexes = %v", got)
	}
	if ex := textPlan(t, a.c, `textMatch(Cmd, "alice")`); ex.Plan != "indexed" {
		t.Errorf("after Archive.AddTextIndex: plan %q: %s", ex.Plan, ex.Reason)
	}
	if !a.DropTextIndex([]string{"CMD", "ARGS"}) {
		t.Error("Archive.DropTextIndex found nothing")
	}
}
