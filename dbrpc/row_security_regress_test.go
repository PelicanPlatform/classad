package dbrpc

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/ast"
	"github.com/PelicanPlatform/classad/collections"
	"github.com/PelicanPlatform/classad/db"
)

// Regressions from review: each fails on the code before its fix.

// TestRowSecurityConstraintIsOneOperand: a constraint is parsed on its own and combined with the
// policy as an operand, so one built to close the policy's parenthesis is refused, not obeyed.
func TestRowSecurityConstraintIsOneOperand(t *testing.T) {
	f := newRLSFixture(t)
	ctx := context.Background()
	escapes := []string{`true) || (true`, `Owner == "x") || (true`, `false) || (Hidden`, `(true`, `true)`}
	for _, c := range escapes {
		if got, err := f.subject.QueryTable(ctx, "jobs", c, 0); err == nil {
			t.Errorf("query %q answered %d rows, want a refusal", c, len(got))
		}
		if got, err := f.subject.QueryKeysTable(ctx, "jobs", c); err == nil {
			t.Errorf("keys %q answered %d keys, want a refusal", c, len(got))
		}
		if got, err := f.subject.AggregateTable(ctx, "jobs", c, nil, []AggSpec{{Func: db.AggCount, Arg: "*"}}); err == nil {
			t.Errorf("aggregate %q answered %v, want a refusal", c, got)
		}
		if got, err := f.subject.TopK(ctx, "jobs", c, []string{"K"}, "Prio", true, 100); err == nil {
			t.Errorf("topk %q answered %d rows, want a refusal", c, len(got))
		}
		if got, err := f.subject.ArchiveQuery(ctx, "jobsarch", c, 0); err == nil {
			t.Errorf("archive %q answered %d rows, want a refusal", c, len(got))
		}
		spec := JoinRequest{Spec: db.JoinSpec{Kind: db.JoinInner, Left: db.JoinSide{Table: "jobs", Alias: "j", Constraint: c},
			Right: db.JoinSide{Table: "users", Alias: "u"}, Cond: []string{"j.Owner == u.Owner"},
			Equi: []db.JoinEqui{{Left: "Owner", Right: "Owner"}}}}
		if rows, err := f.subject.JoinRows(ctx, spec); err == nil {
			t.Errorf("join side %q answered %d rows, want a refusal", c, len(rows))
		}
	}
	d, _ := f.cat.Table("jobs")
	before := len(d.Keys())
	if n, err := f.subject.DeleteWhereTable(ctx, "jobs", `false) || (true`); err == nil || len(d.Keys()) != before {
		t.Fatalf("DeleteWhere with an escaping constraint removed %d rows (err %v); want a refusal and none", n, err)
	}
	// LocalSession (Flight) refuses it too.
	ls := f.s.LocalSession(ServeOptions{TableAccess: f.rules.get})
	err := ls.ScanColumns(ctx, "jobs", `true) || (true`, []string{"K"}, false, func(*collections.Batch) bool { return true })
	if err == nil || errors.Is(err, ErrLocalUnsupported) {
		t.Errorf("LocalSession with an escaping constraint: %v, want a refusal", err)
	}
	// An ordinary constraint still works, and DeleteWhere true removes only what DELETE admits.
	if _, err := f.subject.QueryTable(ctx, "jobs", `Prio > 1 && (Grp == "x" || Grp == "y")`, 0); err != nil {
		t.Fatal(err)
	}
	want := 0
	for _, r := range rlsRows() {
		if r.owner == "alice" && !r.hidden {
			want++
		}
	}
	if n, err := f.subject.DeleteWhereTable(ctx, "jobs", "true"); err != nil || n != want {
		t.Fatalf("DeleteWhere true removed %d (%v), want %d", n, err, want)
	}
}

// TestRowSecurityTxnHiddenWrite: a transaction cannot write a row its policies hide, so it cannot
// read one back either; the refusal is the same whether the key's row is hidden for SELECT or
// for UPDATE, and names no policy.
func TestRowSecurityTxnHiddenWrite(t *testing.T) {
	f := newRLSFixture(t)
	ctx := context.Background()
	tx, err := f.subject.BeginTable(ctx, "jobs")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Abort(ctx) }()
	// j01 is bob's, grp y: hidden.
	err = tx.SetAttribute(ctx, "j01", "Owner", `"alice"`)
	if !errors.Is(err, ErrRowPolicy) {
		t.Fatalf("SetAttribute on a hidden row: %v, want ErrRowPolicy", err)
	}
	if _, ok, _ := tx.LookupClassAd(ctx, "j01"); ok {
		t.Fatal("a hidden row read back after a blind write")
	}
	for i := range 60 {
		_ = tx.SetAttribute(ctx, fmt.Sprintf("j%02d", i), "Owner", `"alice"`)
		_ = tx.SetAttribute(ctx, fmt.Sprintf("j%02d", i), "Hidden", `false`)
	}
	rows, err := tx.Query(ctx, "true", 0)
	if err != nil {
		t.Fatal(err)
	}
	want := 0
	for _, r := range rlsRows() {
		if rlsVisible(r) {
			want++
		}
	}
	if len(rows) != want {
		t.Fatalf("a transaction query after blind writes reads %d rows, want %d", len(rows), want)
	}
	for _, key := range []string{"j01", "j00"} { // j01 hidden to SELECT, j00 alice's but Hidden
		for _, w := range []func(tx *Tx) error{
			func(tx *Tx) error { return tx.NewClassAd(ctx, key, rlsRow{key: key, owner: "alice", grp: "y"}.text()) },
			func(tx *Tx) error { return tx.DestroyClassAd(ctx, key) },
			func(tx *Tx) error { return tx.DeleteAttribute(ctx, key, "Prio") },
		} {
			t2, _ := f.subject.BeginTable(ctx, "jobs")
			err := w(t2)
			_ = t2.Abort(ctx)
			if err == nil {
				t.Fatalf("a write to hidden %s was accepted", key)
			}
			want := rowHiddenMsg("jobs", key)
			if !strings.HasSuffix(err.Error(), want) || strings.Contains(err.Error(), "policy") || strings.Contains(err.Error(), "update") {
				t.Fatalf("write to hidden %s: %q, want the generic %q", key, err, want)
			}
		}
	}
	// A key that does not exist is an insert, judged at Commit.
	t3, _ := f.subject.BeginTable(ctx, "jobs")
	if err := t3.NewClassAd(ctx, "zzz-new", rlsRow{key: "zzz-new", owner: "alice", grp: "y"}.text()); err != nil {
		t.Fatal(err)
	}
	if err := t3.Commit(ctx); err != nil {
		t.Fatalf("an insert of a new admitted row: %v", err)
	}
}

// TestRowSecurityNonLiteralPolicyAttr: a policy attribute held as an expression is refused on a
// subject's write, and a row holding one -- written by anyone -- is admitted by no policy.
func TestRowSecurityNonLiteralPolicyAttr(t *testing.T) {
	f := newRLSFixture(t)
	ctx := context.Background()
	deadline := time.Now().Add(time.Hour).Unix()
	text := fmt.Sprintf("K = \"w-evil\"\nOwner = ifThenElse(time() < %d, \"alice\", \"bob\")\nGrp = \"y\"\nPrio = 0\nHidden = false", deadline)
	tx, err := f.subject.BeginTable(ctx, "jobs")
	if err != nil {
		t.Fatal(err)
	}
	if ierr := tx.NewClassAd(ctx, "w-evil", text); ierr != nil {
		t.Fatal(ierr)
	}
	err = tx.Commit(ctx)
	if !errors.Is(err, ErrRowPolicy) || !strings.Contains(err.Error(), "literal") {
		t.Fatalf("a subject writing an expression into a policy attribute: %v, want a refusal", err)
	}
	// Written by a full writer, the row is admitted by neither the alice nor a bob policy.
	d, _ := f.cat.Table("jobs")
	wt := d.Begin()
	wt.NewClassAd("w-evil", mustAd(t, text))
	wt.NewClassAd("w-redact", mustAd(t, "K = \"w-redact\"\nOwner = ifThenElse(isUndefined(ClaimId), \"alice\", \"bob\")\nGrp = \"y\"\nHidden = false\nClaimId = \"s\""))
	if err := wt.Commit(); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.subject.QueryTable(ctx, "jobs", `K == "w-evil" || K == "w-redact"`, 0); len(got) != 0 {
		t.Fatalf("alice reads a row whose Owner is an expression: %v", got)
	}
	bob := f.serve(t, ServeOptions{TableAccess: func(string) TableAccess {
		return TableAccess{Select: true, Rows: &RowSecurity{Policies: []RowPolicy{{Name: "own", Commands: RowAll, Using: `Owner == "bob"`}}}}
	}})
	if got, _ := bob.QueryTable(ctx, "jobs", `K == "w-evil" || K == "w-redact"`, 0); len(got) != 0 {
		t.Fatalf("bob reads a row whose Owner is an expression: %v", got)
	}
	// A literal row, and an absent policy attribute, are unaffected.
	if got, _ := f.subject.QueryTable(ctx, "jobs", `K == "j03"`, 0); len(got) != 1 {
		t.Fatalf("alice's literal row j03: %d rows", len(got))
	}
}

// TestRowSecurityViewOverPolicyTable: a view whose base table holds the session to policies is
// not read by it; sessions the base does not hold read it.
func TestRowSecurityViewOverPolicyTable(t *testing.T) {
	f := newRLSFixture(t)
	ctx := context.Background()
	spec := db.ViewSpec{BaseTable: "jobs", Groups: []db.ViewGroupCol{{Attr: "Owner", Alias: "Owner"}},
		Metrics: []db.ViewMetric{{Func: db.ViewCount, Arg: "*", Alias: "n"}}, Cardinality: 100}
	if err := f.subject.CreateView(ctx, "byowner", spec); err != nil {
		t.Fatal(err)
	}
	if got, err := f.subject.QueryTable(ctx, "byowner", "true", 0); !errors.Is(err, ErrTableNotReadable) {
		t.Fatalf("a subject reads a view over a table under policies: %v %v", got, err)
	}
	if _, _, err := f.subject.WatchTable(ctx, "byowner", nil); err != nil && !errors.Is(err, ErrTableNotReadable) {
		t.Fatalf("watch of the view: %v", err)
	}
	if got, err := f.full.QueryTable(ctx, "byowner", "true", 0); err != nil || len(got) == 0 {
		t.Fatalf("a full reader of the view: %v %v", got, err)
	}
}

// TestRowSecurityExplainHidesCounts: a plan shown to a subject carries no table-wide count.
func TestRowSecurityExplainHidesCounts(t *testing.T) {
	f := newRLSFixture(t)
	ctx := context.Background()
	d, _ := f.cat.Table("jobs")
	d.AddIndex([]string{"Owner", "Hidden"}, nil)
	for _, c := range []string{`Owner == "bob"`, `Hidden == true`} {
		ex, _, err := f.subject.ExplainTableRows(ctx, "jobs", c)
		if err != nil {
			t.Fatal(err)
		}
		if ex.TotalAds != 0 || ex.EstCandidates != 0 || ex.EstVisited != 0 {
			t.Fatalf("%s: TotalAds=%d EstCandidates=%d EstVisited=%d, want none", c, ex.TotalAds, ex.EstCandidates, ex.EstVisited)
		}
		for _, p := range ex.Probes {
			if p.HasSelectivity || p.EstCandidates != 0 {
				t.Fatalf("%s: a probe carries an estimate: %+v", c, p)
			}
		}
		full, _, _ := f.full.ExplainTableRows(ctx, "jobs", c)
		if full.TotalAds == 0 {
			t.Fatalf("a full reader's plan lost its count")
		}
	}
}

// TestRowSecurityRowCopyLimit: a row copy under the target's policies over the row limit is
// refused, not cut short.
func TestRowSecurityRowCopyLimit(t *testing.T) {
	f := newRLSFixture(t)
	ctx := context.Background()
	old := rowCopyMaxRows
	rowCopyMaxRows = 3
	defer func() { rowCopyMaxRows = old }()
	n, err := f.subject.InsertRows(ctx, "tgt", "jobs", `Owner == "alice"`, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "more than 3 rows") {
		t.Fatalf("a copy over the limit: wrote %d, err %v; want a refusal", n, err)
	}
	if tg, _ := f.cat.Table("tgt"); len(tg.Keys()) != 0 {
		t.Fatalf("a refused copy wrote %d rows", len(tg.Keys()))
	}
}

// TestRowSecurityAttrTypesWatchHead: a subject is refused the attribute profile and the watch
// head of a table under policies.
func TestRowSecurityAttrTypesWatchHead(t *testing.T) {
	f := newRLSFixture(t)
	ctx := context.Background()
	if _, err := f.subject.AttrTypeProfiles(ctx, "jobs", 100); !errors.Is(err, ErrTableNotReadable) {
		t.Errorf("attribute profile: %v", err)
	}
	if _, err := f.subject.WatchHead(ctx, "jobs"); !errors.Is(err, ErrTableNotReadable) {
		t.Errorf("watch head: %v", err)
	}
	if _, err := f.full.AttrTypeProfiles(ctx, "jobs", 100); err != nil {
		t.Errorf("a full reader's attribute profile: %v", err)
	}
}

// TestSetRoleFrameOrder: a request written right behind a SET ROLE runs under the new role, and
// one written right behind a RESET under none, without waiting for either reply.
func TestSetRoleFrameOrder(t *testing.T) {
	f := newActingFixture(t, ServeOptions{IncludePrivate: true})
	cconn, sconn := netPipe()
	go func() { _ = f.s.ServeConnOpts(sconn, ServeOptions{IncludePrivate: true, Act: f.actHook()}) }()
	defer cconn.Close()
	send := func(b []byte) {
		if err := cconn.WriteMsg(b); err != nil {
			t.Error(err)
		}
	}
	query := func(id uint64) []byte { return putStr(putI32(putStr(req(id, opQuery), "jobs"), 0), "true") }
	for round := range 20 {
		base := uint64(round * 10)
		// Written from their own goroutine: the pipe has no buffer, and the server answers SET
		// ROLE from its read loop.
		go func() {
			send(putStr(req(base+1, opSetRole), "bob@x")) // bob holds no SELECT on jobs
			send(query(base + 2))
			send(putStr(req(base+3, opSetRole), ""))
			send(query(base + 4))
		}()
		got := map[uint64]int32{} // the first status other than a row
		ended := map[uint64]bool{}
		rows := map[uint64]int{}
		for !ended[base+1] || !ended[base+2] || !ended[base+3] || !ended[base+4] {
			frame, err := cconn.ReadMsg()
			if err != nil {
				t.Fatal(err)
			}
			id, st, _, _ := respHeader(frame)
			if st == stStream {
				rows[id]++
				continue
			}
			if _, seen := got[id]; !seen {
				got[id] = st
			}
			// SET ROLE ends with its reply; a query with its stream end, which a refused one
			// also gets after its error.
			ended[id] = st == stStreamEnd || ((id == base+1 || id == base+3) && st != stStream)
		}
		if got[base+2] != stErr {
			t.Fatalf("round %d: the query behind SET ROLE ran as the connection (status %d, %d rows)", round, got[base+2], rows[base+2])
		}
		if got[base+4] != stStreamEnd || rows[base+4] != 60 {
			t.Fatalf("round %d: the query behind RESET ROLE: status %d, %d rows", round, got[base+4], rows[base+4])
		}
	}
}

// TestRowSecurityHiddenTargetRow: a server-side copy whose row would replace a target row the
// session cannot see is refused with the one generic message, naming no policy and no update.
func TestRowSecurityHiddenTargetRow(t *testing.T) {
	f := newRLSFixture(t)
	ctx := context.Background()
	tg, _ := f.cat.Table("tgt")
	tx := tg.Begin()
	tx.NewClassAd(`"j03"`, mustAd(t, rlsRow{key: "j03", owner: "bob", grp: "y"}.text())) // hidden to alice
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	keys := tg.Keys()
	_, err := f.subject.InsertRows(ctx, "tgt", "jobs_vis", `K == "j03"`, nil, nil)
	if err == nil {
		t.Fatal("a copy over a hidden target row was accepted")
	}
	want := rowHiddenMsg("tgt", keys[0])
	if !strings.HasSuffix(err.Error(), want) || strings.Contains(err.Error(), "policy") || strings.Contains(err.Error(), "update") {
		t.Fatalf("copy over a hidden target row: %q, want the generic %q", err, want)
	}
}

// TestRowSecurityJoinArmsRefused: every op combining several arms or constraints refuses a
// constraint that does not combine with an arm's policies, and with none refused runs each arm
// under its policies -- including a constraint whose literal has no printed form (1e999 parses as
// +Inf).
func TestRowSecurityJoinArmsRefused(t *testing.T) {
	f := newRLSFixture(t)
	ctx := context.Background()
	jobsUsers := func(left, right string) db.JoinSpec {
		return db.JoinSpec{Kind: db.JoinInner,
			Left:  db.JoinSide{Table: "jobs", Alias: "j", Constraint: left, Project: []string{"K", "Owner"}},
			Right: db.JoinSide{Table: "users", Alias: "u", Constraint: right, Project: []string{"Owner", "Dept"}},
			Cond:  []string{"j.Owner == u.Owner"}, Equi: []db.JoinEqui{{Left: "Owner", Right: "Owner"}}}
	}
	usersJobs := func(left, right string) db.JoinSpec { // jobs as a later arm
		return db.JoinSpec{Left: db.JoinSide{Table: "users", Alias: "u", Constraint: left, Project: []string{"Owner", "Dept"}},
			Steps: []db.JoinStep{{Kind: db.JoinInner, Side: db.JoinSide{Table: "jobs", Alias: "j", Constraint: right, Project: []string{"K", "Owner"}},
				Cond: []string{"j.Owner == u.Owner"}, Equi: []db.JoinEqui{{Left: "Owner", Right: "Owner"}}}}}
	}
	visible := 0
	for _, r := range rlsRows() {
		if rlsVisible(r) {
			visible++
		}
	}
	type run func(spec db.JoinSpec) (int, error)
	runs := map[string]run{
		"Join": func(spec db.JoinSpec) (int, error) {
			rows, err := f.subject.JoinRows(ctx, JoinRequest{Spec: spec})
			return len(rows), err
		},
		"JoinWire": func(spec db.JoinSpec) (int, error) {
			n := 0
			err := f.subject.JoinWire(ctx, JoinRequest{Spec: spec}, true, func([]byte) bool { n++; return true })
			return n, err
		},
		"JoinExplain": func(spec db.JoinSpec) (int, error) {
			_, err := f.subject.ExplainJoin(ctx, JoinRequest{Spec: spec})
			return -1, err
		},
		"JoinAgg": func(spec db.JoinSpec) (int, error) {
			rows, err := f.subject.JoinAggregate(ctx, JoinAggRequest{Spec: db.JoinAggSpec{Join: spec,
				Aggs: []db.AggSpec{{Func: db.AggCount, Arg: "*"}}}})
			if err != nil || len(rows) != 1 {
				return 0, err
			}
			var n int
			_, _ = fmt.Sscan(rows[0].Values[0], &n)
			return n, nil
		},
	}
	for name, r := range runs {
		for shape, spec := range map[string]func(l, r string) db.JoinSpec{"jobs first": jobsUsers, "jobs later": usersJobs} {
			jobsArm := func(c string) db.JoinSpec {
				if shape == "jobs first" {
					return spec(c, "")
				}
				return spec("", c)
			}
			// The arm under policies refuses a constraint that does not combine with them; an arm
			// under none passes its constraint to the store as it would without policies.
			for _, bad := range []string{`true) || (true`, `(true`} {
				if n, err := r(jobsArm(bad)); err == nil {
					t.Errorf("%s (%s), constraint %q on the jobs arm: answered %d, want a refusal", name, shape, bad, n)
				}
			}
			n, err := r(jobsArm(`1e999 > 0`))
			if err != nil {
				t.Errorf("%s (%s) with 1e999 > 0: %v", name, shape, err)
			} else if n >= 0 && n != visible {
				t.Errorf("%s (%s) with 1e999 > 0: %d rows, want the %d visible ones", name, shape, n, visible)
			}
		}
	}
	// Matches: both sides' constraints.
	for _, c := range [][2]string{{`true) || (true`, ""}, {"", `true) || (true`}} {
		// jobs as the request side, then as the resource side: the side under policies refuses.
		if _, err := f.subject.MatchTables(ctx, "jobs", "users", "K", orTrue(c[0]), "", 100, nil); c[0] != "" && err == nil {
			t.Errorf("MatchTables with request constraint %q: want a refusal", c[0])
		}
		if _, err := f.subject.MatchTables(ctx, "users", "jobs", "Owner", "true", c[1], 100, nil); c[1] != "" && err == nil {
			t.Errorf("MatchTables with resource constraint %q: want a refusal", c[1])
		}
		if _, err := f.subject.MatchExplain(ctx, "jobs", orTrue(c[0]), "users", ""); c[0] != "" && err == nil {
			t.Errorf("MatchExplain with selector %q: want a refusal", c[0])
		}
		if _, err := f.subject.MatchExplain(ctx, "users", "true", "jobs", c[1]); c[1] != "" && err == nil {
			t.Errorf("MatchExplain with resource constraint %q: want a refusal", c[1])
		}
	}
	if rows, err := f.subject.QueryTable(ctx, "jobs", `1e999 > 0`, 0); err != nil || len(rows) != visible {
		t.Errorf("query 1e999 > 0: %d rows %v, want %d", len(rows), err, visible)
	}
}

// TestRowSecurityTxnSnapshotHidden: a transaction cannot write, and so read back, a row its own
// snapshot holds but the session may not see -- one deleted since the snapshot, or one hidden at
// the snapshot and visible now.
func TestRowSecurityTxnSnapshotHidden(t *testing.T) {
	f := newRLSFixture(t)
	ctx := context.Background()
	d, _ := f.cat.Table("jobs")
	tx, err := f.subject.BeginTable(ctx, "jobs")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Abort(ctx) }()
	if _, ierr := tx.Query(ctx, "true", 0); ierr != nil { // pin the snapshot
		t.Fatal(ierr)
	}
	w := d.Begin()
	w.DestroyClassAd("j04") // bob's, hidden to alice
	r := rlsRows()[21]      // j21: alice's, Hidden at the snapshot
	r.hidden, r.prio = false, 99
	w.NewClassAd(r.key, mustAd(t, r.text()))
	if ierr := w.Commit(); ierr != nil {
		t.Fatal(ierr)
	}
	if ad, ok, _ := tx.LookupClassAd(ctx, "j21"); ok {
		t.Fatalf("the transaction reads j21, hidden in its snapshot: %s", ad)
	}
	for _, key := range []string{"j04", "j21"} {
		if ierr := tx.SetAttribute(ctx, key, "Owner", `"alice"`); !errors.Is(ierr, ErrRowPolicy) {
			t.Errorf("SetAttribute on %s, hidden in the snapshot: %v, want a refusal", key, ierr)
		}
		_ = tx.SetAttribute(ctx, key, "Hidden", "false")
		if ad, ok, _ := tx.LookupClassAd(ctx, key); ok {
			t.Errorf("the snapshot row %s read back: %s", key, ad)
		}
	}
	rows, err := tx.Query(ctx, `K == "j04" || K == "j21"`, 0)
	if err != nil || len(rows) != 0 {
		t.Errorf("transaction query of the snapshot rows: %v %v", rows, err)
	}
}

// TestRowSecurityArchiveRotate: rotating an archive under row-level security is refused to a
// subject (it removes rows the subject may not see and says how many).
func TestRowSecurityArchiveRotate(t *testing.T) {
	f := newRLSFixture(t)
	ctx := context.Background()
	if n, err := f.subject.ArchiveRotate(ctx, "jobsarch"); !errors.Is(err, ErrTableReadOnly) {
		t.Fatalf("ArchiveRotate under policies: %d, %v; want a refusal", n, err)
	}
}

// TestPrintExprNonFinite: a real with no literal prints as error (which admits nothing) rather
// than as text the store would read as something else.
func TestPrintExprNonFinite(t *testing.T) {
	for _, v := range []float64{math.Inf(1), math.Inf(-1), math.NaN()} {
		if got := printExpr(&ast.RealLiteral{Value: v}); got != "error" {
			t.Errorf("printExpr(%v) = %q, want error", v, got)
		}
	}
	if got := printExpr(&ast.RealLiteral{Value: 2}); got != "2.0" {
		t.Errorf("printExpr(2.0) = %q", got)
	}
}

// TestRowSecurityScopeSelectGuarded: (MY).A reads the row's attribute A, and the literal guard
// checks it; MY as a value is no attribute the guard can check, so such a policy admits nothing.
func TestRowSecurityScopeSelectGuarded(t *testing.T) {
	f := newRLSFixture(t)
	ctx := context.Background()
	d, _ := f.cat.Table("jobs")
	w := d.Begin()
	w.NewClassAd("w-expr", mustAd(t, "K = \"w-expr\"\nOwner = ifThenElse(time() > 0, \"alice\", \"bob\")\nHidden = false"))
	if err := w.Commit(); err != nil {
		t.Fatal(err)
	}
	read := func(using string) []string {
		c := f.serve(t, ServeOptions{TableAccess: func(string) TableAccess {
			return TableAccess{Select: true, Rows: &RowSecurity{Policies: []RowPolicy{{Name: "p", Commands: RowAll, Using: using}}}}
		}})
		rows, err := c.QueryTable(ctx, "jobs", "true", 0)
		if err != nil {
			t.Fatal(err)
		}
		return keysOf(t, rows)
	}
	for _, using := range []string{`(MY).Owner == "alice"`, `(my).owner == "alice"`} {
		got := read(using)
		if slices.Contains(got, "w-expr") {
			t.Errorf("policy %s admitted a row whose Owner is an expression", using)
		}
		if !slices.Contains(got, "j03") {
			t.Errorf("policy %s lost alice's literal row j03: %v", using, got)
		}
	}
	for _, using := range []string{`size(MY) > 0`, `string(MY) != ""`, `(TARGET).Owner =?= undefined`} {
		if got := read(using); len(got) != 0 {
			t.Errorf("policy %s admitted %d rows; MY or TARGET as a value admits none", using, len(got))
		}
	}
}

// TestRowSecurityCountsWithheld: a session under policies is shown no count of rows it cannot
// see: not in a scan-stats trailer, a join's statistics, a join plan or a match plan.
func TestRowSecurityCountsWithheld(t *testing.T) {
	f := newRLSFixture(t)
	ctx := context.Background()
	visible := 0
	for _, r := range rlsRows() {
		if rlsVisible(r) {
			visible++
		}
	}
	over := func(what string, n int) {
		t.Helper()
		if n > visible {
			t.Errorf("%s reports %d, more than the %d visible rows", what, n, visible)
		}
	}
	var st collections.ScanStats
	if err := f.subject.QueryRawProjectRefsStreamStats(ctx, "jobs", `Cid == 3`, []string{"K"}, 0,
		func(string) bool { return true }, &st); err != nil {
		t.Fatal(err)
	}
	over("QueryRawProjectRefsStreamStats RecordsVisited", st.RecordsVisited)
	over("QueryRawProjectRefsStreamStats RecordsReassembled", st.RecordsReassembled)
	st = collections.ScanStats{}
	if _, err := f.subject.TopKStats(ctx, "jobs", "true", []string{"K"}, "Prio", true, 3, &st); err != nil {
		t.Fatal(err)
	}
	over("TopKStats RecordsVisited", st.RecordsVisited)
	st = collections.ScanStats{}
	if _, err := f.subject.ArchiveAggregateStats(ctx, "jobsarch", "true", []GroupCol{{Attr: "Grp"}},
		[]AggSpec{{Func: AggCount, Arg: "*"}}, &st); err != nil {
		t.Fatal(err)
	}
	over("ArchiveAggregateStats RecordsVisited", st.RecordsVisited)

	spec := db.JoinSpec{Kind: db.JoinInner, Left: db.JoinSide{Table: "jobs", Alias: "j", Project: []string{"K", "Owner"}},
		Right: db.JoinSide{Table: "users", Alias: "u", Project: []string{"Owner"}},
		Cond:  []string{"j.Owner == u.Owner"}, Equi: []db.JoinEqui{{Left: "Owner", Right: "Owner"}}}
	var rep JoinStatsReport
	if err := f.subject.JoinStats(ctx, JoinRequest{Spec: spec}, func(string) bool { return true }, &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Reported {
		// Withheld rather than redacted: the trailer's counts are the join's own, over what each
		// side read.
		t.Errorf("join statistics were sent to a session under policies: %+v", rep.Stats)
	}
	var frep JoinStatsReport
	if err := f.full.JoinStats(ctx, JoinRequest{Spec: spec}, func(string) bool { return true }, &frep); err != nil || !frep.Reported {
		t.Errorf("a full reader's join statistics: reported=%v %v", frep.Reported, err)
	}
	ex, err := f.subject.ExplainJoin(ctx, JoinRequest{Spec: spec})
	if err != nil {
		t.Fatal(err)
	}
	over("join plan EstHashRows", ex.EstHashRows)
	for _, sd := range ex.Sides {
		if sd.Read != nil {
			over("join plan side TotalAds", sd.Read.TotalAds)
			over("join plan side EstVisited", int(sd.Read.EstVisited))
		}
	}
	for _, s := range ex.Steps {
		over("join plan step EstRecords", s.EstRecords)
	}
	// The policed table as a later step: its estimate is a read of the whole table.
	chain := db.JoinSpec{Left: db.JoinSide{Table: "users", Alias: "u", Project: []string{"Owner"}},
		Steps: []db.JoinStep{{Kind: db.JoinInner, Side: db.JoinSide{Table: "jobs", Alias: "j", Project: []string{"K", "Owner"}},
			Cond: []string{"j.Owner == u.Owner"}, Equi: []db.JoinEqui{{Left: "Owner", Right: "Owner"}}}}}
	cex, err := f.subject.ExplainJoin(ctx, JoinRequest{Spec: chain})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range cex.Steps {
		over("chain plan step EstRecords", s.EstRecords)
	}
	if fex, _ := f.full.ExplainJoin(ctx, JoinRequest{Spec: chain}); len(fex.Steps) == 0 || fex.Steps[0].EstRecords <= visible {
		t.Logf("a full reader's chain step estimate: %+v", fex.Steps)
	}
	mex, err := f.subject.MatchExplain(ctx, "users", "true", "jobs", "")
	if err != nil {
		t.Fatal(err)
	}
	over("match plan TotalResources", mex.TotalResources)
	for _, c := range mex.EvalOrder {
		if c.HasSelectivity || c.TrueFrac != 0 {
			t.Errorf("match plan conjunct %q carries a fraction measured over every resource", c.Text)
		}
	}
	// A full reader still gets them.
	full, _ := f.full.MatchExplain(ctx, "users", "true", "jobs", "")
	if full.TotalResources != 60 {
		t.Errorf("a full reader's match plan: TotalResources %d", full.TotalResources)
	}
}

// TestQueryStatsScoped: below DAEMON, query-shape statistics -- aggregated over every session --
// cover only tables the connection may read and is held to no row-level security on.
func TestQueryStatsScoped(t *testing.T) {
	f := newRLSFixture(t)
	ctx := context.Background()
	f.s.EnableQueryStats(QueryStatsOptions{})
	f.rules.set("jobs_vis", TableAccess{}) // the subject may not read it
	for _, tb := range []string{"jobs", "users", "jobs_vis"} {
		if _, err := f.full.QueryTable(ctx, tb, "true", 0); err != nil {
			t.Fatal(err)
		}
	}
	tables := func(c *Client) map[string]bool {
		out := map[string]bool{}
		for range 200 {
			rep, err := c.QueryStats(ctx, "")
			if err != nil {
				t.Fatal(err)
			}
			out = map[string]bool{}
			for _, sh := range rep.Shapes {
				out[sh.Table] = true
			}
			if c != f.full || len(out) >= 3 {
				return out
			}
			time.Sleep(10 * time.Millisecond)
		}
		return out
	}
	if got := tables(f.full); !got["jobs"] || !got["users"] || !got["jobs_vis"] {
		t.Fatalf("the full reader's shapes: %v", got)
	}
	got := tables(f.subject)
	if got["jobs"] || got["jobs_vis"] || !got["users"] {
		t.Fatalf("the subject's shapes: %v, want users only", got)
	}
	if rep, _ := f.subject.QueryStats(ctx, "jobs"); len(rep.Shapes) != 0 || rep.Recorded != 0 {
		t.Fatalf("the subject asking for jobs: %+v", rep)
	}
}
