package dbrpc

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/ast"
	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections/wire"
	"github.com/PelicanPlatform/classad/db"
)

// A session without IncludePrivate is served no private attribute of any stored ad, whether the
// reply carries that ad at its top level or nested inside a row the server assembled -- a joined
// row's members, a join aggregate's group or list values. And redaction is by NAME at the top of
// each such ad: a nested ad inside one of an ad's own attributes is that attribute's value, so a
// GPU's compute Capability nested in a device ad is served to everyone.
//
// Every secret below is searched for as bytes in what the client receives, so a secret carried
// under another name or at another depth is caught as well as one in its usual place.

const (
	redJobClaim  = "rj-claimid-5e1d"
	redJobPriv   = "rj-condorpriv-77a0"
	redHistTKey  = "rh-transferkey-c3b9"
	redSlotCap   = "rs-capability-90f2"
	redGPUCap    = "Capability = 8.5" // nested data, not a private attribute
	redDevCap    = "Capability = 7.5" // nested in a list of ads, likewise
	redSlotGPU   = "Capability = 9.5"
	redJobsTable = "jobs"
)

var (
	redJobSecrets  = []string{redJobClaim, redJobPriv}
	redHistSecrets = []string{redHistTKey}
	redSlotSecrets = []string{redSlotCap}
	redAllSecrets  = []string{redJobClaim, redJobPriv, redHistTKey, redSlotCap}
)

type redactFixture struct {
	cat  *db.Catalog
	jobs *db.DB
}

func newRedactFixture(t *testing.T) *redactFixture {
	t.Helper()
	cat, err := db.OpenCatalog(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cat.Close() })
	mk := func(name string) *db.DB {
		d, cerr := cat.CreateTable(name)
		if cerr != nil {
			t.Fatal(cerr)
		}
		return d
	}
	jobs, hist, slots := mk(redJobsTable), mk("hist"), mk("slots")
	jobs.SetTimeTravel(time.Hour, time.Second)
	put := func(d *db.DB, key, text string) {
		t.Helper()
		ad, perr := classad.Parse(text)
		if perr != nil {
			t.Fatal(perr)
		}
		if werr := d.Put(key, ad); werr != nil {
			t.Fatal(werr)
		}
	}
	put(jobs, "1", `[ ClusterId = 1; Owner = "alice"; Cpus = 2; Requirements = true; Rank = 0;
		ClaimId = "`+redJobClaim+`"; _condor_privThing = "`+redJobPriv+`";
		Gpu = [ Id = "GPU-1"; Capability = 8.5 ]; Devs = { [ Capability = 7.5 ] } ]`)
	put(hist, "a", `[ ClusterId = 1; ExitCode = 0; TransferKey = "`+redHistTKey+`" ]`)
	put(slots, "x", `[ ClusterId = 1; Requirements = true; Capability = "`+redSlotCap+`";
		Gpus = [ Capability = 9.5 ] ]`)
	return &redactFixture{cat: cat, jobs: jobs}
}

func (f *redactFixture) client(t *testing.T, includePrivate bool) *Client {
	t.Helper()
	s := NewServerCatalog(f.cat)
	cconn, sconn := netPipe()
	go func() { _ = s.ServeConnOpts(sconn, ServeOptions{IncludePrivate: includePrivate}) }()
	c := NewClient(cconn, WithPeerSessionAttrs(s.SessionAttrs()))
	t.Cleanup(func() { c.Close(); s.Close() })
	return c
}

// Projections naming every attribute of interest, private ones included: what the request asks
// for must not decide what an unprivileged session is served.
var (
	redJobProj  = []string{"ClusterId", "Cpus", "ClaimId", "_condor_privThing", "Gpu", "Devs"}
	redHistProj = []string{"ClusterId", "ExitCode", "TransferKey"}
	redSlotProj = []string{"ClusterId", "Capability", "Gpus"}
)

func redPair(project bool) db.JoinSpec {
	sp := db.JoinSpec{
		Kind:  db.JoinInner,
		Left:  db.JoinSide{Table: redJobsTable, Alias: "j"},
		Right: db.JoinSide{Table: "hist", Alias: "h"},
		Cond:  []string{"j.ClusterId == h.ClusterId"},
		Equi:  []db.JoinEqui{{Left: "ClusterId", Right: "ClusterId"}},
	}
	if project {
		sp.Left.Project, sp.Right.Project = redJobProj, redHistProj
	}
	return sp
}

func redChain(project bool) db.JoinSpec {
	sp := db.JoinSpec{
		Left: db.JoinSide{Table: redJobsTable, Alias: "j"},
		Steps: []db.JoinStep{
			{
				Kind: db.JoinInner,
				Side: db.JoinSide{Table: "hist", Alias: "h"},
				Cond: []string{"j.ClusterId == h.ClusterId"},
				Equi: []db.JoinEqui{{Left: "ClusterId", Right: "ClusterId"}},
			},
			{
				Kind: db.JoinInner,
				Side: db.JoinSide{Table: "slots", Alias: "s"},
				Cond: []string{"h.ClusterId == s.ClusterId"},
				Equi: []db.JoinEqui{{Left: "h.ClusterId", Right: "ClusterId"}},
			},
		},
	}
	if project {
		sp.Left.Project = redJobProj
		sp.Steps[0].Side.Project = redHistProj
		sp.Steps[1].Side.Project = redSlotProj
	}
	return sp
}

func redBand(project bool) db.JoinSpec {
	sp := db.JoinSpec{
		Kind:  db.JoinInner,
		Left:  db.JoinSide{Table: redJobsTable, Alias: "j"},
		Right: db.JoinSide{Table: "hist", Alias: "h"},
		Cond:  []string{"h.ExitCode >= 0", "h.ExitCode <= j.Cpus"},
		Band:  []db.JoinBand{{Attr: "ExitCode", Lo: "0", Hi: "j.Cpus"}},
	}
	if project {
		sp.Left.Project, sp.Right.Project = redJobProj, redHistProj
	}
	return sp
}

// redWireText renders an inline wire row with every attribute it carries, so the search below
// sees all of it.
func redWireText(t *testing.T, row []byte) string {
	t.Helper()
	node, err := wire.DecodeInline(row)
	if err != nil {
		t.Fatalf("a served wire row did not decode: %v", err)
	}
	return classad.FromAST(node).StringWithPrivate()
}

type redactOp struct {
	name string
	run  func(t *testing.T, f *redactFixture, c *Client, priv bool) []string
	// secrets the PRIVILEGED session must be served, which is what makes their absence from the
	// unprivileged reply mean something. Empty for an op whose request cannot name them.
	secrets []string
	// nested is non-private data inside an ad's own attributes, which both sessions are served.
	nested []string
}

func redactOps() []redactOp {
	ctx := context.Background()
	must := func(t *testing.T, rows []string, err error) []string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	join := func(spec func(bool) db.JoinSpec, project bool) func(*testing.T, *redactFixture, *Client, bool) []string {
		return func(t *testing.T, _ *redactFixture, c *Client, _ bool) []string {
			rows, err := c.JoinRows(ctx, JoinRequest{Spec: spec(project)})
			return must(t, rows, err)
		}
	}
	joinWire := func(spec func(bool) db.JoinSpec, project bool) func(*testing.T, *redactFixture, *Client, bool) []string {
		return func(t *testing.T, _ *redactFixture, c *Client, priv bool) []string {
			jr := JoinRequest{Spec: spec(project)}
			var rows []string
			// redact=false: the request asks for everything, and the session's privilege wins.
			err := c.JoinWire(ctx, jr, false, func(r []byte) bool {
				rows = append(rows, redWireText(t, r))
				return true
			})
			if !priv && !project && errors.Is(err, ErrJoinWireUnsupported) {
				// A whole-ad side cannot be narrowed, so the wire form is refused and the
				// caller takes the text join: the reply this session actually gets.
				rows, err = c.JoinRows(ctx, jr)
			}
			return must(t, rows, err)
		}
	}
	joinAgg := func(groups []db.GroupCol, aggs []db.AggSpec) func(*testing.T, *redactFixture, *Client, bool) []string {
		return func(t *testing.T, _ *redactFixture, c *Client, _ bool) []string {
			got, err := c.JoinAggregate(ctx, JoinAggRequest{Spec: db.JoinAggSpec{
				Join: redPair(false), GroupCols: groups, Aggs: aggs}})
			if err != nil {
				t.Fatal(err)
			}
			var rows []string
			for _, r := range got {
				var b strings.Builder
				for _, g := range r.Group {
					b.WriteString(g)
					b.WriteByte('\n')
				}
				for _, v := range r.Values {
					b.WriteString(v)
					b.WriteByte('\n')
				}
				rows = append(rows, b.String())
			}
			return rows
		}
	}
	jobNested := []string{redGPUCap, redDevCap}
	joinNested := []string{redGPUCap, redDevCap}
	chainNested := []string{redGPUCap, redDevCap, redSlotGPU}
	pairSecrets := append(append([]string{}, redJobSecrets...), redHistSecrets...)

	return []redactOp{
		// The join family: rows the server assembles, one member ad per side.
		{name: "Join", run: join(redPair, false), secrets: pairSecrets, nested: joinNested},
		{name: "Join/projected", run: join(redPair, true), secrets: pairSecrets, nested: joinNested},
		{name: "JoinChain", run: join(redChain, false), secrets: redAllSecrets, nested: chainNested},
		{name: "JoinChain/projected", run: join(redChain, true), secrets: redAllSecrets, nested: chainNested},
		{name: "JoinBand", run: join(redBand, false), secrets: pairSecrets, nested: joinNested},
		{name: "JoinWire/projected", run: joinWire(redPair, true), secrets: pairSecrets, nested: joinNested},
		{name: "JoinWire/whole", run: joinWire(redPair, false), secrets: pairSecrets, nested: joinNested},
		{name: "JoinChainWire/projected", run: joinWire(redChain, true), secrets: redAllSecrets, nested: chainNested},
		{name: "JoinChainWire/whole", run: joinWire(redChain, false), secrets: redAllSecrets, nested: chainNested},
		{name: "JoinBandWire/projected", run: joinWire(redBand, true), secrets: pairSecrets, nested: joinNested},
		// A join aggregate's values are rendered as values, which withholds a nested ad's private
		// attributes from every session, so there is no privileged premise to state.
		{name: "JoinAgg/group-by-member", run: joinAgg([]db.GroupCol{{Attr: "j"}},
			[]db.AggSpec{{Func: db.AggCount, Arg: "*"}}), nested: joinNested},
		{name: "JoinAgg/list-of-members", run: joinAgg([]db.GroupCol{{Attr: "j.Owner"}},
			[]db.AggSpec{{Func: db.AggList, Arg: "j"}, {Func: db.AggList, Arg: "h"}}), nested: joinNested},

		// Single-table reads: the stored ad at the top level, its nested data inside it.
		{name: "Query", secrets: redJobSecrets, nested: jobNested,
			run: func(t *testing.T, _ *redactFixture, c *Client, _ bool) []string {
				rows, err := c.QueryTable(ctx, redJobsTable, "true", 0)
				return must(t, rows, err)
			}},
		{name: "QueryAsOf", secrets: redJobSecrets, nested: jobNested,
			run: func(t *testing.T, _ *redactFixture, c *Client, _ bool) []string {
				rows, err := c.QueryAsOfTable(ctx, redJobsTable, "true", 0, time.Now())
				return must(t, rows, err)
			}},
		{name: "TxnQuery+LookupClassAd", secrets: redJobSecrets, nested: jobNested,
			run: func(t *testing.T, _ *redactFixture, c *Client, _ bool) []string {
				tx, err := c.BeginTable(ctx, redJobsTable)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = tx.Abort(ctx) }()
				rows, err := tx.Query(ctx, "true", 0)
				rows = must(t, rows, err)
				ad, ok, err := tx.LookupClassAd(ctx, "1")
				if err != nil || !ok {
					t.Fatalf("LookupClassAd: ok=%v err=%v", ok, err)
				}
				return append(rows, ad)
			}},
		{name: "MatchSorted", secrets: redSlotSecrets, nested: []string{redSlotGPU},
			run: func(t *testing.T, _ *redactFixture, c *Client, _ bool) []string {
				rows, err := c.MatchSortedTable(ctx, "slots", "Requirements = true\nRank = 0\n", 0)
				return must(t, rows, err)
			}},
		{name: "Watch", secrets: redJobSecrets, nested: jobNested,
			run: func(t *testing.T, f *redactFixture, c *Client, _ bool) []string {
				events, stop, err := c.WatchTable(ctx, redJobsTable, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer stop()
				f.rewriteJob(t)
				deadline := time.After(10 * time.Second)
				for {
					select {
					case ev := <-events:
						if ev.Kind == uint8(db.WatchUpsert) && ev.Key == "1" {
							return []string{ev.AdText}
						}
					case <-deadline:
						t.Fatal("no watch event for job 1")
					}
				}
			}},
		{name: "WatchWire", secrets: redJobSecrets, nested: jobNested,
			run: func(t *testing.T, f *redactFixture, c *Client, _ bool) []string {
				events, stop, err := c.WatchWireTable(ctx, redJobsTable, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer stop()
				f.rewriteJob(t)
				deadline := time.After(10 * time.Second)
				for {
					select {
					case ev := <-events:
						if ev.Kind == uint8(db.WatchUpsert) && ev.Key == "1" {
							return []string{redWireText(t, ev.Ad)}
						}
					case <-deadline:
						t.Fatal("no watch event for job 1")
					}
				}
			}},
		{name: "QueryRaw", secrets: redJobSecrets, nested: jobNested,
			run: func(t *testing.T, _ *redactFixture, c *Client, _ bool) []string {
				rows, err := c.QueryRawTable(ctx, redJobsTable, "true", 0)
				return must(t, rows, err)
			}},
		{name: "QueryRawProject", secrets: redJobSecrets, nested: jobNested,
			run: func(t *testing.T, _ *redactFixture, c *Client, _ bool) []string {
				rows, err := c.QueryRawProject(ctx, redJobsTable, "true", redJobProj, 0)
				return must(t, rows, err)
			}},
		{name: "QueryRawWire", secrets: redJobSecrets, nested: jobNested,
			run: func(t *testing.T, _ *redactFixture, c *Client, _ bool) []string {
				var rows []string
				err := c.QueryRawWireStream(ctx, redJobsTable, "true", redJobProj, 0, false, func(r []byte) bool {
					rows = append(rows, redWireText(t, r))
					return true
				})
				return must(t, rows, err)
			}},
		{name: "QueryValues", secrets: redJobSecrets, nested: jobNested,
			run: func(t *testing.T, _ *redactFixture, c *Client, _ bool) []string {
				var rows []string
				err := c.QueryValuesStream(ctx, redJobsTable, "true", redJobProj, 0, false, func(b *ValueBatch) bool {
					for row := 0; row < b.Rows; row++ {
						var line []string
						for col, name := range redJobProj {
							v := b.ValueAt(col, row)
							txt, ok := v.Unparse()
							if !ok {
								txt = v.String()
							}
							line = append(line, name+" = "+txt)
						}
						rows = append(rows, strings.Join(line, "\n"))
					}
					return true
				})
				return must(t, rows, err)
			}},
		// TopK refuses a private name in its projection, so it can only be asked for the rest.
		// Its cells are rendered with classad.Value.String, which drops the private names of a
		// nested ad for every session, so it carries no nested-data expectation here.
		{name: "TopK",
			run: func(t *testing.T, _ *redactFixture, c *Client, _ bool) []string {
				rows, err := c.TopK(ctx, redJobsTable, "true", []string{"ClusterId", "Gpu", "Devs"}, "ClusterId", true, 5)
				return must(t, rows, err)
			}},
	}
}

// rewriteJob stores job 1 again, unchanged, so a watch started from now has an event to report.
func (f *redactFixture) rewriteJob(t *testing.T) {
	t.Helper()
	ad, ok := f.jobs.LookupClassAd("1")
	if !ok {
		t.Fatal("job 1 is missing")
	}
	if err := f.jobs.Put("1", ad); err != nil {
		t.Fatal(err)
	}
}

func TestPrivateAttributesWithheldAtEveryAdAReplyCarries(t *testing.T) {
	f := newRedactFixture(t)
	pc, uc := f.client(t, true), f.client(t, false)
	for _, op := range redactOps() {
		t.Run(op.name, func(t *testing.T) {
			prows := op.run(t, f, pc, true)
			if len(prows) == 0 {
				t.Fatal("the privileged session read no rows; the test proves nothing")
			}
			pall := strings.Join(prows, "\n")
			for _, s := range op.secrets {
				if !strings.Contains(pall, s) {
					t.Fatalf("the privileged session was not served %q, so its absence below proves nothing: %s", s, pall)
				}
			}
			urows := op.run(t, f, uc, false)
			if len(urows) != len(prows) {
				t.Errorf("unprivileged session read %d rows, privileged %d: redaction withholds attributes, not rows",
					len(urows), len(prows))
			}
			uall := strings.Join(urows, "\n")
			for _, s := range redAllSecrets {
				if strings.Contains(uall, s) {
					t.Errorf("an unprivileged session was served a private attribute's value %q: %s", s, uall)
				}
			}
			for _, rows := range [][]string{prows, urows} {
				all := strings.Join(rows, "\n")
				for _, n := range op.nested {
					if !strings.Contains(all, n) {
						t.Errorf("nested data %q, which is not a private attribute, was withheld: %s", n, all)
					}
				}
			}
		})
	}
}

// joinRowString redacts each member whether the composite holds it as a record literal (what the
// join builds) or as a bare ad, leaves a row with nothing to withhold exactly as adString renders
// it, and withholds nothing from a privileged session.
func TestJoinRowStringRedactsEachMember(t *testing.T) {
	member := func(text string) *ast.ClassAd {
		ad, err := classad.Parse(text)
		if err != nil {
			t.Fatal(err)
		}
		return ad.AST()
	}
	row := func(bare bool, members ...string) *classad.ClassAd {
		out := &ast.ClassAd{}
		for i, m := range members {
			var v ast.Expr = &ast.RecordLiteral{ClassAd: member(m)}
			if bare {
				v = member(m)
			}
			out.Attributes = append(out.Attributes, &ast.AttributeAssignment{Name: string(rune('a' + i)), Value: v})
		}
		return classad.FromAST(out)
	}
	for _, bare := range []bool{false, true} {
		// The first member has nothing to withhold and A sorts before ClaimId, so what precedes
		// the first redaction -- in the row and in a member -- must be kept too.
		r := row(bare, `[Z = 3]`, `[A = 0; X = 1; ClaimId = "c1"; Y = 2]`,
			`[_condor_privK = "p"; TransferKey = "t"; Capability = "k"]`)
		got := joinRowString(r, false)
		for _, s := range []string{"c1", `"p"`, `"t"`, `"k"`} {
			if strings.Contains(got, s) {
				t.Errorf("bare=%v: unprivileged render carries %s: %s", bare, s, got)
			}
		}
		for _, s := range []string{"a = [Z = 3]", "A = 0", "X = 1", "Y = 2", "c = []"} {
			if !strings.Contains(got, s) {
				t.Errorf("bare=%v: unprivileged render lost %q: %s", bare, s, got)
			}
		}
		if p := joinRowString(r, true); p != r.StringWithPrivate() {
			t.Errorf("bare=%v: privileged render %s, want %s", bare, p, r.StringWithPrivate())
		}
		clean := row(bare, `[X = 1; Nest = [ClaimId = "n"]]`, `[Z = 3]`)
		if got, want := joinRowString(clean, false), adString(clean, false); got != want {
			t.Errorf("bare=%v: a row with no member to redact rendered %s, want %s", bare, got, want)
		}
	}
}
