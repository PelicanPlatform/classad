package dbrpc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	goast "go/ast"
	"go/parser"
	"go/token"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/db"
)

// --- combination ---

func TestRowSecurityCombination(t *testing.T) {
	ad := func(text string) *classad.ClassAd { return mustAd(t, text) }
	alice := ad(`Owner = "alice"` + "\nGrp = \"x\"\nPrio = 9\nHidden = false")
	aliceHidden := ad(`Owner = "alice"` + "\nGrp = \"y\"\nPrio = 1\nHidden = true")
	bobX9 := ad(`Owner = "bob"` + "\nGrp = \"x\"\nPrio = 9")
	bobY := ad(`Owner = "bob"` + "\nGrp = \"y\"\nPrio = 9")
	stringPrio := ad(`Owner = "bob"` + "\nGrp = \"x\"\nPrio = \"high\"")

	own := RowPolicy{Name: "own", Commands: RowAll, Using: `Owner == "alice"`}
	hot := RowPolicy{Name: "hot", Commands: RowSelect, Using: `Grp == "x" && Prio > 7`}
	noHidden := RowPolicy{Name: "nohidden", Restrictive: true, Commands: RowAll, Using: `Hidden =!= true`}

	cases := []struct {
		name string
		rs   *RowSecurity
		ph   rowPhase
		ad   *classad.ClassAd
		want bool
	}{
		{"one permissive admits", &RowSecurity{Policies: []RowPolicy{own}}, phaseSelect, alice, true},
		{"one permissive refuses", &RowSecurity{Policies: []RowPolicy{own}}, phaseSelect, bobX9, false},
		{"permissive OR: second admits", &RowSecurity{Policies: []RowPolicy{own, hot}}, phaseSelect, bobX9, true},
		{"permissive OR: neither admits", &RowSecurity{Policies: []RowPolicy{own, hot}}, phaseSelect, bobY, false},
		{"permissive OR: an erring arm does not hide the other", &RowSecurity{Policies: []RowPolicy{hot, own}}, phaseSelect,
			ad(`Owner = "alice"` + "\nGrp = \"x\"\nPrio = \"high\""), true},
		{"erring arm alone admits nothing", &RowSecurity{Policies: []RowPolicy{hot}}, phaseSelect, stringPrio, false},
		{"restrictive ANDs", &RowSecurity{Policies: []RowPolicy{own, noHidden}}, phaseSelect, aliceHidden, false},
		{"restrictive passes", &RowSecurity{Policies: []RowPolicy{own, noHidden}}, phaseSelect, alice, true},
		{"restrictive alone admits nothing", &RowSecurity{Policies: []RowPolicy{noHidden}}, phaseSelect, alice, false},
		{"no policy for the command admits nothing", &RowSecurity{Policies: []RowPolicy{hot}}, phaseDelete, bobX9, false},
		{"SELECT-only policy does not admit an insert", &RowSecurity{Policies: []RowPolicy{hot}}, phaseInsert, bobX9, false},
		{"FOR ALL USING checks an insert", &RowSecurity{Policies: []RowPolicy{own}}, phaseInsert, alice, true},
		{"FOR ALL USING refuses an insert", &RowSecurity{Policies: []RowPolicy{own}}, phaseInsert, bobX9, false},
		{"WITH CHECK overrides USING", &RowSecurity{Policies: []RowPolicy{{Name: "c", Commands: RowAll, Using: `Owner == "alice"`, Check: `Owner == "bob"`}}},
			phaseUpdateCheck, bobX9, true},
		{"FOR INSERT takes only WITH CHECK", &RowSecurity{Policies: []RowPolicy{own, {Name: "ins", Commands: RowInsert, Check: `Owner == "bob"`}}},
			phaseInsert, bobX9, true},
		{"UPDATE USING needs SELECT too", &RowSecurity{Policies: []RowPolicy{{Name: "u", Commands: RowUpdate, Using: "true"}}},
			phaseUpdateUsing, alice, false},
		{"UPDATE USING with SELECT", &RowSecurity{Policies: []RowPolicy{{Name: "u", Commands: RowUpdate, Using: "true"}, own}},
			phaseUpdateUsing, alice, true},
		{"DELETE needs SELECT too", &RowSecurity{Policies: []RowPolicy{{Name: "d", Commands: RowDelete, Using: "true"}}},
			phaseDelete, alice, false},
		{"an invalid policy fails its commands closed", &RowSecurity{Policies: []RowPolicy{own, {Name: "bad", Commands: RowSelect, Restrictive: true, Invalid: "uses time()"}}},
			phaseSelect, alice, false},
		{"an invalid policy leaves other commands", &RowSecurity{Policies: []RowPolicy{own, {Name: "bad", Commands: RowInsert, Invalid: "uses time()"}}},
			phaseSelect, alice, true},
		{"a layer ANDs", &RowSecurity{Policies: []RowPolicy{own}, And: &RowSecurity{Policies: []RowPolicy{noHidden, {Name: "all", Commands: RowAll, Using: "true"}}}},
			phaseSelect, aliceHidden, false},
		{"a layer passes", &RowSecurity{Policies: []RowPolicy{own}, And: &RowSecurity{Policies: []RowPolicy{noHidden, {Name: "all", Commands: RowAll, Using: "true"}}}},
			phaseSelect, alice, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rs := c.rs
			if got := rs.admits(c.ph, c.ad); got != c.want {
				t.Fatalf("admits = %v, want %v (where %s)", got, c.want, rs.where(c.ph))
			}
			// The expression a read conjoins must agree with the per-row evaluation: the store
			// evaluates the first, a watch and a commit the second.
			if got := evalTrue(rs.where(c.ph), c.ad); got != c.want {
				t.Fatalf("where %q = %v, want %v", rs.where(c.ph), got, c.want)
			}
		})
	}
}

func TestRowSecurityRefusalNamesThePolicy(t *testing.T) {
	rs := &RowSecurity{Policies: []RowPolicy{
		{Name: "own", Commands: RowAll, Using: `Owner == "alice"`},
		{Name: "nohidden", Restrictive: true, Commands: RowAll, Using: `Hidden =!= true`},
	}}
	if got := rs.refusal(phaseInsert, mustAd(t, `Owner = "alice"`+"\nHidden = true")); got != `policy "nohidden"` {
		t.Fatalf("refusal = %q", got)
	}
	if got := rs.refusal(phaseInsert, mustAd(t, `Owner = "bob"`)); got != `policy "own"` {
		t.Fatalf("refusal = %q", got)
	}
}

func TestProbeUse(t *testing.T) {
	for expr, want := range map[string]string{
		`User == "alice@x.org" && substr(User, 0, 6) =?= "alice@"`: "index User (equality) + residual",
		`Kind != "userhour"`:  "filter",
		`"bob" == Owner`:      "index Owner (equality) + residual",
		`TARGET.Owner == "x"`: "filter",
	} {
		if got := probeUse(expr); got != want {
			t.Errorf("probeUse(%q) = %q, want %q", expr, got, want)
		}
	}
}

// --- the fixture: jobs, its visible copy, and a full reader ---

type rlsRow struct {
	key    string
	owner  string
	grp    string
	prio   int
	cid    int
	hidden bool
}

func (r rlsRow) text() string {
	return fmt.Sprintf("K = %q\nOwner = %q\nGrp = %q\nPrio = %d\nCid = %d\nHidden = %v\nClaimId = %q",
		r.key, r.owner, r.grp, r.prio, r.cid, r.hidden, privateSecret)
}

func rlsRows() []rlsRow {
	owners := []string{"alice", "bob", "carol"}
	var out []rlsRow
	for i := range 60 {
		out = append(out, rlsRow{key: fmt.Sprintf("j%02d", i), owner: owners[i%3], grp: []string{"x", "y"}[i%2],
			prio: i % 10, cid: i % 5, hidden: i%7 == 0})
	}
	return out
}

// rlsPolicies: alice's own rows (FOR ALL), hot rows (SELECT only), never Hidden (restrictive).
func rlsPolicies() *RowSecurity {
	return &RowSecurity{Note: "acting as alice (test)", Policies: []RowPolicy{
		{Name: "own", Commands: RowAll, Using: `Owner == "alice"`},
		{Name: "hot", Commands: RowSelect, Using: `Grp == "x" && Prio > 7`},
		{Name: "nohidden", Restrictive: true, Commands: RowAll, Using: `Hidden =!= true`},
	}}
}

func rlsVisible(r rlsRow) bool {
	return !r.hidden && (r.owner == "alice" || (r.grp == "x" && r.prio > 7))
}

type rlsFixture struct {
	cat     *db.Catalog
	s       *Server
	rules   *accessRules
	subject *Client // held to rlsPolicies on jobs (and jobsarch)
	full    *Client // reads every table, no policies
}

func newRLSFixture(t *testing.T) *rlsFixture {
	t.Helper()
	cat, err := db.OpenCatalog(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fill := func(name string, keep func(rlsRow) bool) {
		d, err := cat.CreateTable(name)
		if err != nil {
			t.Fatal(err)
		}
		tx := d.Begin()
		for _, r := range rlsRows() {
			if keep(r) {
				tx.NewClassAd(r.key, mustAd(t, r.text()))
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	fill("jobs", func(rlsRow) bool { return true })
	fill("jobs_vis", rlsVisible)
	users, _ := cat.CreateTable("users")
	tx := users.Begin()
	for _, u := range []string{"alice", "bob", "carol"} {
		tx.NewClassAd(u, mustAd(t, fmt.Sprintf("Owner = %q\nDept = %q", u, strings.ToUpper(u))))
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"jobsarch", "jobsarch_vis"} {
		a, err := cat.CreateArchiveTable(name, db.ArchiveConfig{})
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rlsRows() {
			if name == "jobsarch" || rlsVisible(r) {
				if err := a.AppendOld(r.text()); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	tgt, _ := cat.CreateTable("tgt")
	if err := tgt.SetPrimaryKey([]string{"K"}); err != nil {
		t.Fatal(err)
	}
	f := &rlsFixture{cat: cat, s: NewServerCatalog(cat), rules: newAccessRules()}
	rs := rlsPolicies()
	f.rules.set("jobs", TableAccess{Select: true, Insert: true, Update: true, Delete: true, Rows: rs})
	f.rules.set("jobsarch", TableAccess{Select: true, Insert: true, Update: true, Delete: true, Rows: rs})
	f.rules.set("tgt", TableAccess{Select: true, Insert: true, Update: true, Delete: true, Rows: rs})
	t.Cleanup(func() { f.s.Close(); cat.Close() })
	f.subject = f.serve(t, ServeOptions{TableAccess: f.rules.get})
	f.full = f.serve(t, ServeOptions{TableAccess: func(string) TableAccess { return fullTableAccess }})
	return f
}

func (f *rlsFixture) serve(t *testing.T, opts ServeOptions) *Client {
	t.Helper()
	cconn, sconn := netPipe()
	go func() { _ = f.s.ServeConnOpts(sconn, opts) }()
	c := NewClient(cconn, WithPeerSessionAttrs(f.s.SessionAttrs()))
	t.Cleanup(func() { c.Close() })
	return c
}

// keysOf is the sorted K of each ad text.
func keysOf(t *testing.T, ads []string) []string {
	t.Helper()
	out := make([]string, 0, len(ads))
	for _, a := range ads {
		ad := rlsParse(t, a)
		k, _ := ad.EvaluateAttrString("K")
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// rlsConstraints are the requests the differential test asks, each both ways.
var rlsConstraints = []string{"true", `Prio >= 5`, `Owner == "bob"`, `Cid == 2 || Hidden`, `Grp == "y"`, `K == "j08"`}

// TestRowSecurityDifferential: a session held to policies gets exactly what a full reader gets from
// a copy of the table holding only the rows the policies admit -- for queries, keys, projections,
// aggregates, top-K, joins, archives, matches and watches.
func TestRowSecurityDifferential(t *testing.T) {
	f := newRLSFixture(t)
	ctx := context.Background()
	for _, c := range rlsConstraints {
		t.Run("query "+c, func(t *testing.T) {
			got, err := f.subject.QueryTable(ctx, "jobs", c, 0)
			if err != nil {
				t.Fatal(err)
			}
			want, err := f.full.QueryTable(ctx, "jobs_vis", c, 0)
			if err != nil {
				t.Fatal(err)
			}
			if g, w := keysOf(t, got), keysOf(t, want); !slices.Equal(g, w) {
				t.Fatalf("query %q: got %v, want %v", c, g, w)
			}
			gk, err := f.subject.QueryKeysTable(ctx, "jobs", orTrue(c))
			if err != nil {
				t.Fatal(err)
			}
			wk, _ := f.full.QueryKeysTable(ctx, "jobs_vis", orTrue(c))
			sort.Strings(gk)
			sort.Strings(wk)
			if !slices.Equal(gk, wk) {
				t.Fatalf("keys %q: got %v, want %v", c, gk, wk)
			}
			gp, err := f.subject.QueryRawProject(ctx, "jobs", orTrue(c), []string{"K"}, 0)
			if err != nil {
				t.Fatal(err)
			}
			wp, _ := f.full.QueryRawProject(ctx, "jobs_vis", orTrue(c), []string{"K"}, 0)
			if g, w := keysOf(t, gp), keysOf(t, wp); !slices.Equal(g, w) {
				t.Fatalf("projection %q: got %v, want %v", c, g, w)
			}
			// LIMIT counts admitted rows.
			gl, _ := f.subject.QueryTable(ctx, "jobs", c, 3)
			wl, _ := f.full.QueryTable(ctx, "jobs_vis", c, 3)
			if len(gl) != len(wl) {
				t.Fatalf("limit 3 %q: got %d rows, want %d", c, len(gl), len(wl))
			}
			ga, err := f.subject.ArchiveQuery(ctx, "jobsarch", orTrue(c), 0)
			if err != nil {
				t.Fatal(err)
			}
			wa, _ := f.full.ArchiveQuery(ctx, "jobsarch_vis", orTrue(c), 0)
			if g, w := keysOf(t, ga), keysOf(t, wa); !slices.Equal(g, w) {
				t.Fatalf("archive %q: got %v, want %v", c, g, w)
			}
		})
		t.Run("aggregate "+c, func(t *testing.T) {
			aggs := []AggSpec{{Func: AggCount, Arg: "*"}, {Func: AggSum, Arg: "Prio"}}
			got, err := f.subject.AggregateTable(ctx, "jobs", orTrue(c), []string{"Grp"}, aggs)
			if err != nil {
				t.Fatal(err)
			}
			want, err := f.full.AggregateTable(ctx, "jobs_vis", orTrue(c), []string{"Grp"}, aggs)
			if err != nil {
				t.Fatal(err)
			}
			if g, w := fmt.Sprint(sortedAgg(got)), fmt.Sprint(sortedAgg(want)); g != w {
				t.Fatalf("aggregate %q: got %s, want %s", c, g, w)
			}
		})
		t.Run("topk "+c, func(t *testing.T) {
			got, err := f.subject.TopK(ctx, "jobs", orTrue(c), []string{"K", "Prio"}, "Prio", true, 5)
			if err != nil {
				t.Fatal(err)
			}
			want, err := f.full.TopK(ctx, "jobs_vis", orTrue(c), []string{"K", "Prio"}, "Prio", true, 5)
			if err != nil {
				t.Fatal(err)
			}
			if g, w := prios(t, got), prios(t, want); !slices.Equal(g, w) {
				t.Fatalf("topk %q: got %v, want %v", c, g, w)
			}
		})
		t.Run("join "+c, func(t *testing.T) {
			spec := func(left string) JoinRequest {
				return JoinRequest{Spec: db.JoinSpec{Kind: db.JoinInner,
					Left:  db.JoinSide{Table: left, Alias: "j", Constraint: c},
					Right: db.JoinSide{Table: "users", Alias: "u"},
					Cond:  []string{"j.Owner == u.Owner"},
					Equi:  []db.JoinEqui{{Left: "Owner", Right: "Owner"}}}}
			}
			collect := func(cl *Client, left string) []string {
				var ks []string
				err := cl.Join(ctx, spec(left), func(row string) bool {
					ad := rlsParse(t, row)
					v := ad.EvaluateAttr("j")
					in, _ := v.ClassAdValue()
					k, _ := in.EvaluateAttrString("K")
					ks = append(ks, k)
					return true
				})
				if err != nil {
					t.Fatal(err)
				}
				sort.Strings(ks)
				return ks
			}
			if g, w := collect(f.subject, "jobs"), collect(f.full, "jobs_vis"); !slices.Equal(g, w) {
				t.Fatalf("join %q: got %v, want %v", c, g, w)
			}
		})
	}
	t.Run("match", func(t *testing.T) {
		job := `Requirements = TARGET.Prio >= 0` + "\nRank = TARGET.Prio"
		got, err := f.subject.MatchSortedTable(ctx, "jobs", job, 4)
		if err != nil {
			t.Fatal(err)
		}
		want, _ := f.full.MatchSortedTable(ctx, "jobs_vis", job, 4)
		if g, w := prios(t, got), prios(t, want); !slices.Equal(g, w) {
			t.Fatalf("match: got %v, want %v", g, w)
		}
	})
	t.Run("as of", func(t *testing.T) {
		// Time travel is off on these tables; whatever the server answers, the session never
		// sees more than the visible copy.
		got, gerr := f.subject.QueryAsOfTable(ctx, "jobs", "true", 0, time.Now())
		want, werr := f.full.QueryAsOfTable(ctx, "jobs_vis", "true", 0, time.Now())
		if (gerr == nil) != (werr == nil) {
			t.Fatalf("as of: errors differ: %v / %v", gerr, werr)
		}
		if g, w := keysOf(t, got), keysOf(t, want); !slices.Equal(g, w) {
			t.Fatalf("as of: got %v, want %v", g, w)
		}
	})
}

func sortedAgg(rows []AggRow) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = fmt.Sprint(r.Group, r.Values)
	}
	sort.Strings(out)
	return out
}

func prios(t *testing.T, ads []string) []int64 {
	t.Helper()
	out := make([]int64, len(ads))
	for i, a := range ads {
		out[i], _ = rlsParse(t, a).EvaluateAttrInt("Prio")
	}
	return out
}

// TestRowSecurityWatch: a watch held to policies, under upserts and deletes that move rows in and
// out of view, leaves the subscriber's copy equal to a policy-bound query.
func TestRowSecurityWatch(t *testing.T) {
	f := newRLSFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, stop, err := f.subject.WatchTable(ctx, "jobs", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	copyOf := map[string]string{}
	// Mutations through a full writer: alice's j01 becomes bob's (leaves view), bob's j04
	// becomes alice's (enters), j03 is deleted, a hidden row is added, an alice row added.
	d, _ := f.cat.Table("jobs")
	apply := func(fn func(tx *db.Txn)) {
		tx := d.Begin()
		fn(tx)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(50 * time.Millisecond) // nothing to drain yet: the watch starts from now
	rows := rlsRows()
	apply(func(tx *db.Txn) {
		r := rows[3] // j03, alice (3%3==0), x? 3%2=1 -> y
		r.owner = "bob"
		tx.NewClassAd(r.key, mustAd(t, r.text()))
	})
	apply(func(tx *db.Txn) {
		r := rows[4] // j04 bob
		r.owner = "alice"
		tx.NewClassAd(r.key, mustAd(t, r.text()))
	})
	apply(func(tx *db.Txn) { tx.DestroyClassAd("j06") })
	apply(func(tx *db.Txn) {
		tx.NewClassAd("new-hidden", mustAd(t, rlsRow{key: "new-hidden", owner: "alice", grp: "x", hidden: true}.text()))
		tx.NewClassAd("new-alice", mustAd(t, rlsRow{key: "new-alice", owner: "alice", grp: "y"}.text()))
	})
	apply(func(tx *db.Txn) {
		tx.NewClassAd("zz-done", mustAd(t, rlsRow{key: "zz-done", owner: "alice", grp: "y"}.text()))
	})
	sawDeleteFor := map[string]bool{}
	deadline := time.After(10 * time.Second)
	for done := false; !done; {
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatal("watch ended")
			}
			switch ev.Kind {
			case uint8(db.WatchUpsert):
				if ev.AdText == "" {
					t.Fatalf("upsert of %q with no ad", ev.Key)
				}
				if strings.Contains(ev.AdText, `"bob"`) && !strings.Contains(ev.AdText, `Grp = "x"`) {
					t.Fatalf("watch delivered a row the policies do not admit: %s", ev.AdText)
				}
				copyOf[ev.Key] = ev.AdText
				done = ev.Key == "zz-done"
			case uint8(db.WatchDelete):
				sawDeleteFor[ev.Key] = true
				delete(copyOf, ev.Key)
			}
		case <-deadline:
			t.Fatal("timed out waiting for the watch")
		}
	}
	for _, k := range []string{"j03", "new-hidden", "j06"} {
		if !sawDeleteFor[k] {
			t.Errorf("no delete delivered for %s", k)
		}
	}
	if _, ok := copyOf["j04"]; !ok {
		t.Error("j04, which entered the view, was not delivered")
	}
	// The copy holds only changed keys; every one of them is what a bound query says.
	want, _ := f.subject.QueryTable(ctx, "jobs", "true", 0)
	visible := map[string]bool{}
	for _, k := range keysOf(t, want) {
		visible[k] = true
	}
	for k := range copyOf {
		if !visible[k] {
			t.Errorf("the subscriber holds %s, which the policies do not admit", k)
		}
	}
}

// --- writes ---

func TestRowSecurityWrites(t *testing.T) {
	f := newRLSFixture(t)
	ctx := context.Background()
	commit := func(fn func(tx *Tx) error) error {
		tx, err := f.subject.BeginTable(ctx, "jobs")
		if err != nil {
			t.Fatal(err)
		}
		if err := fn(tx); err != nil {
			_ = tx.Abort(ctx)
			return err
		}
		return tx.Commit(ctx)
	}
	wantRow := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, ErrRowPolicy) || !errors.Is(err, ErrTableReadOnly) {
			t.Fatalf("%s: err = %v, want ErrRowPolicy (and ErrTableReadOnly)", what, err)
		}
	}
	wantOK := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	bobRow := rlsRow{key: "w-bob", owner: "bob", grp: "y"}
	aliceRow := rlsRow{key: "w-alice", owner: "alice", grp: "y"}

	wantRow("insert of a row INSERT does not admit", commit(func(tx *Tx) error { return tx.NewClassAd(ctx, bobRow.key, bobRow.text()) }))
	wantOK("insert of an admitted row", commit(func(tx *Tx) error { return tx.NewClassAd(ctx, aliceRow.key, aliceRow.text()) }))
	hidden := aliceRow
	hidden.key, hidden.hidden = "w-hidden", true
	wantRow("insert failing a restrictive policy", commit(func(tx *Tx) error { return tx.NewClassAd(ctx, hidden.key, hidden.text()) }))
	// j00 is alice's but Hidden: not visible, so not updatable.
	wantRow("update of a row USING does not admit", commit(func(tx *Tx) error { return tx.SetAttribute(ctx, "j00", "Prio", "5") }))
	// j03 is alice's and visible: moving it to bob fails WITH CHECK (USING, for FOR ALL).
	wantRow("update leaving a row WITH CHECK refuses", commit(func(tx *Tx) error { return tx.SetAttribute(ctx, "j03", "Owner", `"bob"`) }))
	wantOK("update within the policy", commit(func(tx *Tx) error { return tx.SetAttribute(ctx, "j03", "Prio", "4") }))
	// j01 is bob's: delete needs DELETE USING, which only own gives.
	wantRow("delete of a row DELETE does not admit", commit(func(tx *Tx) error { return tx.DestroyClassAd(ctx, "j01") }))
	wantOK("delete of an admitted row", commit(func(tx *Tx) error { return tx.DestroyClassAd(ctx, "w-alice") }))
	// One failing key fails the whole commit: nothing of it lands.
	both := rlsRow{key: "w-both", owner: "alice", grp: "y"}
	wantRow("a batch with one refused row", commit(func(tx *Tx) error {
		if _, err := tx.NewClassAdBatch(ctx, []AdKV{{Key: both.key, Ad: both.text()}, {Key: bobRow.key, Ad: bobRow.text()}}); err != nil {
			return err
		}
		return nil
	}))
	if _, ok := f.cat.Table("jobs"); ok {
		d, _ := f.cat.Table("jobs")
		if _, there := d.LookupClassAd("w-both"); there {
			t.Fatal("a refused commit applied part of its writes")
		}
	}

	// DeleteWhere skips the rows DELETE does not admit.
	d, _ := f.cat.Table("jobs")
	before := len(d.Keys())
	n, err := f.subject.DeleteWhereTable(ctx, "jobs", `Grp == "x"`)
	wantOK("DeleteWhere", err)
	want := 0
	for _, r := range rlsRows() {
		if r.grp == "x" && r.owner == "alice" && !r.hidden {
			want++
		}
	}
	if n != want || len(d.Keys()) != before-want {
		t.Fatalf("DeleteWhere removed %d rows (table %d -> %d), want %d", n, before, len(d.Keys()), want)
	}

	// Transaction reads: a row not admitted reads as not found.
	tx, err := f.subject.BeginTable(ctx, "jobs")
	wantOK("begin", err)
	if _, ok, ierr := tx.LookupClassAd(ctx, "j01"); ierr != nil || ok {
		t.Fatalf("LookupClassAd of a row not admitted: ok=%v err=%v", ok, ierr)
	}
	if _, ok, ierr := tx.LookupAttr(ctx, "j01", "Owner"); ierr != nil || ok {
		t.Fatalf("LookupAttr of a row not admitted: ok=%v err=%v", ok, ierr)
	}
	if _, ok, ierr := tx.LookupClassAd(ctx, "j09"); ierr != nil || !ok {
		t.Fatalf("LookupClassAd of an admitted row: ok=%v err=%v", ok, ierr)
	}
	got, err := tx.Query(ctx, "true", 0)
	wantOK("txn query", err)
	for _, k := range keysOf(t, got) {
		r := rlsParse(t, got[0])
		_ = r
		if k == "j01" || k == "j00" {
			t.Fatalf("transaction query returned %s", k)
		}
	}
	_ = tx.Abort(ctx)

	// Archive appends are checked against INSERT.
	wantRow("archive append refused", f.subject.ArchiveAppend(ctx, "jobsarch", bobRow.text()))
	wantOK("archive append", f.subject.ArchiveAppend(ctx, "jobsarch", aliceRow.text()))

	// INSERT ... SELECT copies: the source is read under its policies, the target checked.
	_, err = f.subject.InsertRows(ctx, "tgt", "jobs_vis", `Owner == "bob"`, nil, nil)
	wantRow("row copy of rows the target's INSERT does not admit", err)
	n2, err := f.subject.InsertRows(ctx, "tgt", "jobs", "true", nil, nil)
	if err == nil {
		t.Fatalf("copy of every visible jobs row (some bob's hot rows) into tgt: wrote %d, want a refusal", n2)
	}
	wantRow("row copy including hot rows", err)
	n3, err := f.subject.InsertRows(ctx, "tgt", "jobs", `Owner == "alice"`, nil, nil)
	wantOK("row copy of admitted rows", err)
	tg, _ := f.cat.Table("tgt")
	if n3 == 0 || len(tg.Keys()) != n3 {
		t.Fatalf("row copy wrote %d, target holds %d", n3, len(tg.Keys()))
	}
}

func TestRowSecurityRefusedPaths(t *testing.T) {
	f := newRLSFixture(t)
	ctx := context.Background()
	if err := f.subject.SnapshotTable(ctx, "jobs", &bytes.Buffer{}); !errors.Is(err, ErrTableNotReadable) {
		t.Fatalf("snapshot under row-level security: %v, want ErrTableNotReadable", err)
	}
	if _, err := f.subject.DiagnosticsTable(ctx, "jobs"); !errors.Is(err, ErrTableNotReadable) {
		t.Fatalf("diagnostics under row-level security: %v, want ErrTableNotReadable", err)
	}
	// A table with no policies is unaffected.
	if _, err := f.subject.DiagnosticsTable(ctx, "users"); err != nil {
		t.Fatalf("diagnostics on a table with no policies: %v", err)
	}
}

func TestRowSecurityExplain(t *testing.T) {
	f := newRLSFixture(t)
	ctx := context.Background()
	_, rows, err := f.subject.ExplainTableRows(ctx, "jobs", `Prio > 1`)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || len(rows[0].Policies) != 3 || rows[0].Note == "" {
		t.Fatalf("explain row security = %+v", rows)
	}
	if rows[0].Policies[2].Kind != "restrictive" || rows[0].Policies[0].Use != "filter (one of several permissive policies)" {
		t.Fatalf("explain lines = %+v", rows[0].Policies)
	}
	_, rows, err = f.full.ExplainTableRows(ctx, "jobs", `Prio > 1`)
	if err != nil || len(rows) != 0 {
		t.Fatalf("a full reader's explain: %v %+v", err, rows)
	}
}

// TestRowSecurityIndexPushdown: one permissive equality policy reaches the planner as an index
// probe.
func TestRowSecurityIndexPushdown(t *testing.T) {
	f := newRLSFixture(t)
	ctx := context.Background()
	f.rules.set("jobs", TableAccess{Select: true, Rows: &RowSecurity{Policies: []RowPolicy{
		{Name: "own", Commands: RowAll, Using: `Owner == "alice"`}}}})
	d, _ := f.cat.Table("jobs")
	d.AddIndex([]string{"Owner"}, nil)
	ex, rows, err := f.subject.ExplainTableRows(ctx, "jobs", `Prio > 1`)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || !strings.HasPrefix(rows[0].Policies[0].Use, "index Owner") {
		t.Fatalf("explain lines = %+v", rows)
	}
	if !strings.Contains(fmt.Sprintf("%+v", ex), "Owner") {
		t.Fatalf("the plan does not use the Owner index: %+v", ex)
	}
}

// parseRow parses a row as a server returns it: new ClassAd syntax, or old.
func rlsParse(t *testing.T, text string) *classad.ClassAd {
	t.Helper()
	if ad, err := classad.Parse(text); err == nil {
		return ad
	}
	return mustAd(t, text)
}

// rowSecured is how row-level security reaches each op that reads a table: the op that reads it
// conjoins the policy into its constraint, filters per row, or is refused under policies. A read
// op added to tableReadTargets without an entry here fails TestRowSecurityInventory.
var rowSecured = map[string]string{
	"opQuery": "constraint", "opQueryAsOf": "constraint", "opQueryRaw": "constraint",
	"opQueryRawProj": "constraint", "opQueryRawProjSeq": "constraint", "opQueryRawProjRefs": "constraint",
	"opQueryRawProjRefsStats": "constraint", "opQueryRawWire": "constraint", "opQueryRawWireOpts": "constraint",
	"opQueryValues": "constraint", "opQueryKeys": "constraint",
	"opTopK": "constraint", "opTopKStats": "constraint", "opTopKRows": "constraint",
	"opMatchSorted": "resource filter", "opOrdered": "per row",
	"opAggregate": "constraint", "opAggregateFiltered": "constraint", "opAggregateBucketed": "constraint",
	"opAggregateNamed": "constraint", "opAggregateTyped": "constraint", "opAggregateGroupExpr": "constraint",
	"opAggregateExpr": "constraint",
	"opArchiveQuery":  "constraint", "opArchiveAggregate": "constraint", "opArchiveAggregateFiltered": "constraint",
	"opArchiveAggregateStats": "constraint", "opArchiveAggregateNamed": "constraint",
	"opArchiveAggregateTyped": "constraint", "opArchiveAggregateGroupExpr": "constraint",
	"opArchiveAggregateExpr": "constraint",
	"opWatch":                "per event", "opWatchWire": "per event", "opWatchHead": "refused",
	"opSnapshot": "refused", "opDiag": "refused", "opExplain": "constraint; counts withheld", "opAttrTypes": "refused",
	"opPrimaryKey":  "no rows (definition)",
	"opMatchTables": "constraint (both sides)", "opMatchExplain": "constraint (both sides)",
	"opInsertSelect": "constraint (source) + commit check (target)", "opInsertSelectExpr": "constraint (source) + commit check (target)",
	"opInsertRows":  "constraint (source) + commit check (target)",
	"opDeleteWhere": "constraint (DELETE policies)", "opCreateView": "a definition; reading the view is refused under its base table's policies",
	"opLookupAd": "per row", "opLookupAttr": "per row", "opTxnQuery": "constraint", "opTxnQueryKeys": "constraint",
	"opJoin": "constraint (each arm)", "opJoinWire": "constraint (each arm)", "opJoinChain": "constraint (each arm)",
	"opJoinChainWire": "constraint (each arm)", "opJoinExplain": "constraint (each arm)",
	"opJoinChainExplain": "constraint (each arm)", "opJoinBand": "constraint (each arm)",
	"opJoinBandWire": "constraint (each arm)", "opJoinBandExplain": "constraint (each arm)",
	"opJoinAgg": "constraint (each arm)",
}

func TestRowSecurityInventory(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "table_access.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var seen int
	for _, d := range f.Decls {
		fd, ok := d.(*goast.FuncDecl)
		if !ok || fd.Name.Name != "tableReadTargets" {
			continue
		}
		goast.Inspect(fd.Body, func(n goast.Node) bool {
			cc, ok := n.(*goast.CaseClause)
			if !ok {
				return true
			}
			for _, e := range cc.List {
				id, ok := e.(*goast.Ident)
				if !ok {
					continue
				}
				seen++
				if _, ok := rowSecured[id.Name]; !ok {
					t.Errorf("%s reads a table and says nothing about row-level security: add it to rowSecured "+
						"once its handler applies TableAccess.Rows", id.Name)
				}
			}
			return true
		})
	}
	if seen < 50 {
		t.Fatalf("found %d read ops in tableReadTargets; the parse is missing some", seen)
	}
	rowSecuredDispatched(t)
}

// BenchmarkWatchRowPolicy is the per-event, per-subscriber cost a watch under row-level security
// pays: one evaluation of the bound SELECT expression on the event's post-image.
func BenchmarkWatchRowPolicy(b *testing.B) {
	ad, err := classad.ParseOld(rlsRow{key: "j01", owner: "bob", grp: "x", prio: 9}.text())
	if err != nil {
		b.Fatal(err)
	}
	for _, c := range []struct {
		name string
		rs   *RowSecurity
	}{
		{"one-equality", &RowSecurity{Policies: []RowPolicy{{Name: "own", Commands: RowAll, Using: `Owner == "alice"`}}}},
		{"three-policies", rlsPolicies()},
	} {
		b.Run(c.name, func(b *testing.B) {
			c.rs.where(phaseSelect)
			b.ReportAllocs()
			for b.Loop() {
				c.rs.admits(phaseSelect, ad)
			}
		})
	}
}
