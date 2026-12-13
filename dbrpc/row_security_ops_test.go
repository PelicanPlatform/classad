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
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/collections"
	"github.com/PelicanPlatform/classad/db"
)

// The behavioural half of the row-security inventory: every op in rowSecured is issued against a
// table whose hidden rows carry a marker, by a session held to a policy that hides them, and its
// answer must carry no marker -- or the op must be refused. TestRowSecurityInventory then fails
// for an op in rowSecured that this battery did not dispatch.

const hiddenMark = "HIDDENMARK"

// mkPolicy hides every row whose Tag is the marker.
func mkPolicy() *RowSecurity {
	return &RowSecurity{Policies: []RowPolicy{{Name: "seen", Commands: RowAll, Using: `Tag == "seen"`}}}
}

func mkRow(k, tag string, n int) string {
	return fmt.Sprintf("K = %q\nTag = %q\nN = %d\nOwner = \"u\"\nLo = 0", k, tag, n)
}

type mkFixture struct {
	cat   *db.Catalog
	s     *Server
	rules *accessRules
}

func newMKFixture(t *testing.T) *mkFixture {
	t.Helper()
	cat, err := db.OpenCatalog(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mk, _ := cat.CreateTable("mk")
	tx := mk.Begin()
	for i := range 5 {
		tx.NewClassAd(fmt.Sprintf("s-%d", i), mustAd(t, mkRow(fmt.Sprintf("s-%d", i), "seen", i)))
		tx.NewClassAd(fmt.Sprintf("h-%d", i), mustAd(t, mkRow(fmt.Sprintf("h-%d", i), hiddenMark, i)))
	}
	if ierr := tx.Commit(); ierr != nil {
		t.Fatal(ierr)
	}
	users, _ := cat.CreateTable("mkusers")
	tx = users.Begin()
	tx.NewClassAd("u", mustAd(t, "Owner = \"u\"\nDept = \"D\"\nN = 1"))
	if ierr := tx.Commit(); ierr != nil {
		t.Fatal(ierr)
	}
	a, err := cat.CreateArchiveTable("mkarch", db.ArchiveConfig{})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
		_ = a.AppendOld(mkRow(fmt.Sprintf("s-%d", i), "seen", i))
		_ = a.AppendOld(mkRow(fmt.Sprintf("h-%d", i), hiddenMark, i))
	}
	pk, _ := cat.CreateTable("mkpk")
	if err := pk.SetPrimaryKey([]string{"K"}); err != nil {
		t.Fatal(err)
	}
	agg, _ := cat.CreateTable("mkagg")
	if err := agg.SetPrimaryKey([]string{"Tag"}); err != nil {
		t.Fatal(err)
	}
	f := &mkFixture{cat: cat, s: NewServerCatalog(cat), rules: newAccessRules()}
	for _, tb := range []string{"mk", "mkarch", "mkpk", "mkagg"} {
		f.rules.set(tb, TableAccess{Select: true, Insert: true, Update: true, Delete: true, Rows: mkPolicy()})
	}
	t.Cleanup(func() { f.s.Close(); cat.Close() })
	return f
}

func (f *mkFixture) client(t *testing.T, feats map[string]string) *Client {
	t.Helper()
	cconn, sconn := netPipe()
	go func() { _ = f.s.ServeConnOpts(sconn, ServeOptions{TableAccess: f.rules.get}) }()
	c := NewClient(cconn, WithPeerSessionAttrs(feats))
	t.Cleanup(func() { c.Close() })
	return c
}

// rawCall sends one request and gathers its answer: the bytes of every frame, and the error a
// refusing frame carried.
func rawCall(ctx context.Context, c *Client, build func(uint64) []byte) ([]byte, error) {
	_, frames, p, err := c.callStream(ctx, build)
	if err != nil {
		return nil, err
	}
	var body []byte
	for frame := range frames {
		_, st, r, ok := respHeader(frame)
		if !ok {
			return body, errShort
		}
		switch st {
		case stStream, stStreamStats, stStreamCursor, stStreamJoinStats:
			body = append(body, r.b...)
		case stStreamEnd, stOK, stMissing:
			body = append(body, r.b...)
			c.cancelPending(p.id)
			return body, nil
		default:
			c.cancelPending(p.id)
			return body, statusErr(st, r)
		}
	}
	return body, c.streamEnd(p)
}

// battery is one op's call: what it read, and whether a refusal is the right answer.
type battery struct {
	name    string
	refused bool // the op is refused to this session
	run     func(ctx context.Context) (string, error)
}

// badConstraint names the battery entries whose request carries a constraint that cannot combine
// with the policies: any refusal is right, and an answer is wrong.
var badConstraint = map[string]bool{}

func TestRowSecurityBehaviour(t *testing.T) {
	f := newMKFixture(t)
	full := f.client(t, f.s.SessionAttrs())
	ctx := context.Background()

	var mu sync.Mutex
	dispatched := map[op]bool{}
	hook := func(o op) {
		mu.Lock()
		dispatched[o] = true
		mu.Unlock()
	}
	dispatchHook.Store(&hook)
	defer dispatchHook.Store(nil)

	str := func(v any, err error) (string, error) { return fmt.Sprint(v), err }
	wire := func(run func(yield func([]byte) bool) error) (string, error) {
		var b bytes.Buffer
		err := run(func(row []byte) bool { b.Write(row); return true })
		return b.String(), err
	}
	raw := func(build func(uint64) []byte) (string, error) {
		b, err := rawCall(ctx, full, build)
		return string(b), err
	}
	aggFrame := func(o op, table string, form aggSpecForm, widths, groupExpr bool) func(uint64) []byte {
		return func(id uint64) []byte {
			b := putStr(putStr(req(id, o), table), "true")
			b = putI32(b, 1)
			b = putStr(b, "Tag")
			if widths {
				b = putU64(b, 0)
			}
			if groupExpr {
				b = putStr(b, "")
			}
			b = putAggSpecs(b, []AggSpec{{Func: AggCount, Arg: "*"}}, form)
			if strings.HasPrefix(o.String(), "Archive") && form >= aggSpecNamed {
				b = putU8(b, 0) // the archive named frames end in the stats byte
			}
			return b
		}
	}
	join := db.JoinSpec{Kind: db.JoinInner, Left: db.JoinSide{Table: "mk", Alias: "j", Project: []string{"Tag", "Owner", "N"}},
		Right: db.JoinSide{Table: "mkusers", Alias: "u", Project: []string{"Dept", "Owner"}},
		Cond:  []string{"j.Owner == u.Owner"}, Equi: []db.JoinEqui{{Left: "Owner", Right: "Owner"}}}
	chain := db.JoinSpec{Left: join.Left, Steps: []db.JoinStep{{Kind: db.JoinInner, Side: join.Right, Cond: join.Cond, Equi: join.Equi}}}
	band := db.JoinSpec{Kind: db.JoinInner, Left: db.JoinSide{Table: "mkusers", Alias: "u", Project: []string{"Dept", "N"}},
		Right: db.JoinSide{Table: "mk", Alias: "j", Project: []string{"Tag", "N"}},
		Cond:  []string{"j.N >= 0", "j.N <= 10"}, Band: []db.JoinBand{{Attr: "N", Lo: "0", Hi: "10"}}}

	ops := []battery{
		{"Query", false, func(ctx context.Context) (string, error) { return str(full.QueryTable(ctx, "mk", "true", 0)) }},
		{"QueryAsOf", false, func(ctx context.Context) (string, error) {
			return str(full.QueryAsOfTable(ctx, "mk", "true", 0, time.Now()))
		}},
		{"QueryRaw", false, func(ctx context.Context) (string, error) { return str(full.QueryRawTable(ctx, "mk", "true", 0)) }},
		{"QueryRawProj", false, func(ctx context.Context) (string, error) {
			return str(full.QueryRawProject(ctx, "mk", "true", []string{"Tag"}, 0))
		}},
		{"QueryRawProjSeq", false, func(ctx context.Context) (string, error) {
			rows, _, err := full.QueryRawProjectedFromSeq(ctx, "mk", "true", []string{"Tag"}, SeqCursor{}, 100)
			return fmt.Sprint(rows), err
		}},
		{"QueryRawProjRefs", false, func(ctx context.Context) (string, error) {
			return str(full.QueryRawProjectRefs(ctx, "mk", "true", []string{"Tag"}, 0))
		}},
		{"QueryRawProjRefsStats", false, func(ctx context.Context) (string, error) {
			var rows []string
			err := full.QueryRawProjectRefsStreamStats(ctx, "mk", "true", []string{"Tag"}, 0,
				func(r string) bool { rows = append(rows, r); return true }, nil)
			return fmt.Sprint(rows), err
		}},
		{"QueryRawWireStream", false, func(ctx context.Context) (string, error) {
			return wire(func(y func([]byte) bool) error {
				return full.QueryRawWireStream(ctx, "mk", "true", []string{"Tag"}, 0, false, y)
			})
		}},
		{"QueryRawWire", false, func(ctx context.Context) (string, error) {
			return raw(func(id uint64) []byte {
				b := putU8(putI32(putStr(req(id, opQueryRawWire), "mk"), 0), 1)
				return putStr(putI32(putStr(b, "true"), 1), "Tag")
			})
		}},
		{"QueryRawWireOpts", false, func(ctx context.Context) (string, error) {
			return wire(func(y func([]byte) bool) error {
				return full.QueryRawWireRefsStream(ctx, "mk", "true", []string{"Tag"}, 0, false, y)
			})
		}},
		{"QueryValues", false, func(ctx context.Context) (string, error) {
			return str(full.QueryValues(ctx, "mk", "true", []string{"Tag"}, 0, false))
		}},
		{"QueryKeys", false, func(ctx context.Context) (string, error) {
			keys, err := full.QueryKeysTable(ctx, "mk", "true")
			return strings.ReplaceAll(fmt.Sprint(keys), "h-", hiddenMark), err
		}},
		{"TopK", false, func(ctx context.Context) (string, error) {
			return str(full.TopK(ctx, "mk", "true", []string{"Tag"}, "N", true, 20))
		}},
		{"TopKStats", false, func(ctx context.Context) (string, error) {
			return str(full.TopKStats(ctx, "mk", "true", []string{"Tag"}, "N", true, 20, nil))
		}},
		{"TopKRows", false, func(ctx context.Context) (string, error) {
			groups, err := full.TopKRowsPerGroupTable(ctx, "mk", "true", TopKRowsSpec{GroupCols: []GroupCol{{Attr: "Owner"}},
				OrderBy: db.OrderOne("N", false), K: 20, Attrs: []string{"Tag", "N"}})
			var b strings.Builder
			for _, g := range groups {
				for _, r := range g.Rows {
					b.Write(r) // wire rows: the marker's bytes appear as written
				}
			}
			return b.String(), err
		}},
		{"MatchSorted", false, func(ctx context.Context) (string, error) {
			return str(full.MatchSortedTable(ctx, "mk", "Requirements = true\nRank = TARGET.N", 20))
		}},
		{"Aggregate", false, func(ctx context.Context) (string, error) {
			return raw(aggFrame(opAggregate, "mk", aggSpecBase, false, false))
		}},
		{"AggregateBucketed", false, func(ctx context.Context) (string, error) {
			return raw(aggFrame(opAggregateBucketed, "mk", aggSpecBase, true, false))
		}},
		{"AggregateFiltered", false, func(ctx context.Context) (string, error) {
			return raw(aggFrame(opAggregateFiltered, "mk", aggSpecFiltered, true, false))
		}},
		{"AggregateNamed", false, func(ctx context.Context) (string, error) {
			return raw(aggFrame(opAggregateNamed, "mk", aggSpecNamed, true, false))
		}},
		{"AggregateTyped", false, func(ctx context.Context) (string, error) {
			return raw(aggFrame(opAggregateTyped, "mk", aggSpecNamed, true, false))
		}},
		{"AggregateGroupExpr", false, func(ctx context.Context) (string, error) {
			return raw(aggFrame(opAggregateGroupExpr, "mk", aggSpecNamed, true, true))
		}},
		{"AggregateExpr", false, func(ctx context.Context) (string, error) {
			return raw(aggFrame(opAggregateExpr, "mk", aggSpecExpr, true, true))
		}},
		{"ArchiveQuery", false, func(ctx context.Context) (string, error) { return str(full.ArchiveQuery(ctx, "mkarch", "true", 0)) }},
		{"ArchiveAggregate", false, func(ctx context.Context) (string, error) {
			return raw(aggFrame(opArchiveAggregate, "mkarch", aggSpecBase, false, false))
		}},
		{"ArchiveAggregateFiltered", false, func(ctx context.Context) (string, error) {
			return raw(aggFrame(opArchiveAggregateFiltered, "mkarch", aggSpecFiltered, true, false))
		}},
		{"ArchiveAggregateStats", false, func(ctx context.Context) (string, error) {
			return raw(aggFrame(opArchiveAggregateStats, "mkarch", aggSpecFiltered, true, false))
		}},
		{"ArchiveAggregateNamed", false, func(ctx context.Context) (string, error) {
			return raw(aggFrame(opArchiveAggregateNamed, "mkarch", aggSpecNamed, true, false))
		}},
		{"ArchiveAggregateTyped", false, func(ctx context.Context) (string, error) {
			return raw(aggFrame(opArchiveAggregateTyped, "mkarch", aggSpecNamed, true, false))
		}},
		{"ArchiveAggregateGroupExpr", false, func(ctx context.Context) (string, error) {
			return raw(aggFrame(opArchiveAggregateGroupExpr, "mkarch", aggSpecNamed, true, true))
		}},
		{"ArchiveAggregateExpr", false, func(ctx context.Context) (string, error) {
			return raw(aggFrame(opArchiveAggregateExpr, "mkarch", aggSpecExpr, true, true))
		}},
		{"WatchHead", true, func(ctx context.Context) (string, error) { return str(full.WatchHead(ctx, "mk")) }},
		{"Snapshot", true, func(ctx context.Context) (string, error) {
			var b bytes.Buffer
			err := full.SnapshotTable(ctx, "mk", &b)
			return b.String(), err
		}},
		{"Diag", true, func(ctx context.Context) (string, error) { return str(full.DiagnosticsTable(ctx, "mk")) }},
		{"AttrTypes", true, func(ctx context.Context) (string, error) { return str(full.AttrTypeProfiles(ctx, "mk", 100)) }},
		{"Explain", false, func(ctx context.Context) (string, error) {
			ex, _, err := full.ExplainTableRows(ctx, "mk", `Tag == "`+hiddenMark+`"`)
			if err == nil && ex.TotalAds != 0 {
				return hiddenMark + ": explain reported a table-wide count", nil
			}
			return "", err
		}},
		{"PrimaryKey", false, func(ctx context.Context) (string, error) { return str(full.PrimaryKey(ctx, "mk")) }},
		{"MatchTables", false, func(ctx context.Context) (string, error) {
			rows, err := full.MatchTables(ctx, "mk", "mkusers", "K", "true", "", 100, nil)
			return strings.ReplaceAll(fmt.Sprint(rows), "h-", hiddenMark), err
		}},
		{"MatchExplain", false, func(ctx context.Context) (string, error) {
			_, err := full.MatchExplain(ctx, "mk", `Tag == "`+hiddenMark+`"`, "mkusers", "")
			if err == nil {
				return hiddenMark + ": the selector found a hidden request", nil
			}
			if strings.Contains(err.Error(), "no request ad matches") {
				return "", nil
			}
			return "", err
		}},
		{"InsertSelect", false, func(ctx context.Context) (string, error) {
			_, err := full.InsertSelect(ctx, "mkagg", "mk", "true", []db.GroupCol{{Attr: "Tag"}},
				[]db.AggSpec{{Func: db.AggCount, Arg: "*"}}, []string{"Tag", "Count"})
			return f.dump(t, "mkagg"), err
		}},
		{"InsertSelectExpr", false, func(ctx context.Context) (string, error) {
			_, err := full.InsertSelect(ctx, "mkagg", "mk", "true", []db.GroupCol{{Attr: "Tag", Expr: "Tag"}},
				[]db.AggSpec{{Func: db.AggCount, Arg: "*"}}, []string{"Tag", "Count"})
			return f.dump(t, "mkagg"), err
		}},
		{"InsertRows", false, func(ctx context.Context) (string, error) {
			_, err := full.InsertRows(ctx, "mkpk", "mk", "true", nil, nil)
			return f.dump(t, "mkpk"), err
		}},
		{"DeleteWhere", false, func(ctx context.Context) (string, error) {
			n, err := full.DeleteWhereTable(ctx, "mk", `N == 4`)
			if err == nil && n != 1 {
				return hiddenMark + fmt.Sprintf(": DeleteWhere removed %d rows, want 1", n), nil
			}
			return "", err
		}},
		{"CreateView", false, func(ctx context.Context) (string, error) {
			spec := db.ViewSpec{BaseTable: "mk", Groups: []db.ViewGroupCol{{Attr: "Tag", Alias: "Tag"}},
				Metrics: []db.ViewMetric{{Func: db.ViewCount, Arg: "*", Alias: "n"}}, Cardinality: 100}
			if err := full.CreateView(ctx, "mkview", spec); err != nil {
				return "", err
			}
			rows, err := full.QueryTable(ctx, "mkview", "true", 0)
			if !errors.Is(err, ErrTableNotReadable) {
				return hiddenMark + fmt.Sprintf(": a view over a table under policies read: %v %v", rows, err), nil
			}
			return "", nil
		}},
		{"LookupAd", false, func(ctx context.Context) (string, error) {
			tx, err := full.BeginTable(ctx, "mk")
			if err != nil {
				return "", err
			}
			defer func() { _ = tx.Abort(ctx) }()
			ad, ok, err := tx.LookupClassAd(ctx, "h-0")
			if ok {
				return ad, err
			}
			return "", err
		}},
		{"LookupAttr", false, func(ctx context.Context) (string, error) {
			tx, err := full.BeginTable(ctx, "mk")
			if err != nil {
				return "", err
			}
			defer func() { _ = tx.Abort(ctx) }()
			v, ok, err := tx.LookupAttr(ctx, "h-0", "Tag")
			if ok {
				return v, err
			}
			return "", err
		}},
		{"TxnQuery", false, func(ctx context.Context) (string, error) {
			tx, err := full.BeginTable(ctx, "mk")
			if err != nil {
				return "", err
			}
			defer func() { _ = tx.Abort(ctx) }()
			return str(tx.Query(ctx, "true", 0))
		}},
		{"TxnQueryKeys", false, func(ctx context.Context) (string, error) {
			tx, err := full.BeginTable(ctx, "mk")
			if err != nil {
				return "", err
			}
			defer func() { _ = tx.Abort(ctx) }()
			keys, err := tx.KeysWhere(ctx, "true")
			return strings.ReplaceAll(fmt.Sprint(keys), "h-", hiddenMark), err
		}},
		{"Join", false, func(ctx context.Context) (string, error) { return str(full.JoinRows(ctx, JoinRequest{Spec: join})) }},
		{"JoinWire", false, func(ctx context.Context) (string, error) {
			return wire(func(y func([]byte) bool) error { return full.JoinWire(ctx, JoinRequest{Spec: join}, true, y) })
		}},
		{"JoinChain", false, func(ctx context.Context) (string, error) { return str(full.JoinRows(ctx, JoinRequest{Spec: chain})) }},
		{"JoinChainWire", false, func(ctx context.Context) (string, error) {
			return wire(func(y func([]byte) bool) error { return full.JoinWire(ctx, JoinRequest{Spec: chain}, true, y) })
		}},
		{"JoinBand", false, func(ctx context.Context) (string, error) { return str(full.JoinRows(ctx, JoinRequest{Spec: band})) }},
		{"JoinBandWire", false, func(ctx context.Context) (string, error) {
			return wire(func(y func([]byte) bool) error { return full.JoinWire(ctx, JoinRequest{Spec: band}, true, y) })
		}},
		{"JoinExplain", false, func(ctx context.Context) (string, error) { return str(full.ExplainJoin(ctx, JoinRequest{Spec: join})) }},
		{"JoinChainExplain", false, func(ctx context.Context) (string, error) {
			return str(full.ExplainJoin(ctx, JoinRequest{Spec: chain}))
		}},
		{"JoinBandExplain", false, func(ctx context.Context) (string, error) { return str(full.ExplainJoin(ctx, JoinRequest{Spec: band})) }},
		{"JoinAgg", false, func(ctx context.Context) (string, error) {
			return str(full.JoinAggregate(ctx, JoinAggRequest{Spec: db.JoinAggSpec{Join: join,
				GroupCols: []db.GroupCol{{Attr: "j.Tag"}}, Aggs: []db.AggSpec{{Func: db.AggCount, Arg: "*"}}}}))
		}},
	}
	// The multi-arm and multi-constraint ops again, each with a constraint on the arm under
	// policies that does not combine with them: refused, never answered with any arm unscoped.
	const escape = `true) || (true`
	withLeft := func(spec db.JoinSpec, c string) db.JoinSpec {
		spec.Left.Constraint = c
		return spec
	}
	withRight := func(spec db.JoinSpec, c string) db.JoinSpec { // band: mk is the right arm
		spec.Right.Constraint = c
		return spec
	}
	ops = append(ops,
		battery{name: "Join refused", run: func(ctx context.Context) (string, error) {
			return str(full.JoinRows(ctx, JoinRequest{Spec: withLeft(join, escape)}))
		}},
		battery{name: "JoinWire refused", run: func(ctx context.Context) (string, error) {
			return wire(func(y func([]byte) bool) error {
				return full.JoinWire(ctx, JoinRequest{Spec: withLeft(join, escape)}, true, y)
			})
		}},
		battery{name: "JoinChain refused", run: func(ctx context.Context) (string, error) {
			return str(full.JoinRows(ctx, JoinRequest{Spec: withLeft(chain, escape)}))
		}},
		battery{name: "JoinBand refused", run: func(ctx context.Context) (string, error) {
			return str(full.JoinRows(ctx, JoinRequest{Spec: withRight(band, escape)}))
		}},
		battery{name: "JoinBandWire refused", run: func(ctx context.Context) (string, error) {
			return wire(func(y func([]byte) bool) error {
				return full.JoinWire(ctx, JoinRequest{Spec: withRight(band, escape)}, true, y)
			})
		}},
		battery{name: "JoinExplain refused", run: func(ctx context.Context) (string, error) {
			return str(full.ExplainJoin(ctx, JoinRequest{Spec: withLeft(join, escape)}))
		}},
		battery{name: "JoinAgg refused", run: func(ctx context.Context) (string, error) {
			return str(full.JoinAggregate(ctx, JoinAggRequest{Spec: db.JoinAggSpec{Join: withLeft(join, escape),
				GroupCols: []db.GroupCol{{Attr: "j.Tag"}}, Aggs: []db.AggSpec{{Func: db.AggCount, Arg: "*"}}}}))
		}},
		battery{name: "MatchTables refused", run: func(ctx context.Context) (string, error) {
			return str(full.MatchTables(ctx, "mk", "mkusers", "K", escape, "", 100, nil))
		}},
		battery{name: "MatchTables resource refused", run: func(ctx context.Context) (string, error) {
			return str(full.MatchTables(ctx, "mkusers", "mk", "Owner", "true", escape, 100, nil))
		}},
		battery{name: "MatchExplain refused", run: func(ctx context.Context) (string, error) {
			return str(full.MatchExplain(ctx, "mkusers", "true", "mk", escape))
		}},
		battery{name: "InsertRows source refused", run: func(ctx context.Context) (string, error) {
			_, err := full.InsertRows(ctx, "mkpk", "mk", escape, nil, nil)
			return f.dump(t, "mkpk"), err
		}},
		// Counts: none may exceed the 5 rows the policy admits.
		battery{name: "QueryRawProjRefsStats counts", run: func(ctx context.Context) (string, error) {
			var st collections.ScanStats
			err := full.QueryRawProjectRefsStreamStats(ctx, "mk", "true", []string{"Tag"}, 0, func(string) bool { return true }, &st)
			return countsOver(st.RecordsVisited, st.RecordsReassembled, st.RowsMatched), err
		}},
		battery{name: "TopKStats counts", run: func(ctx context.Context) (string, error) {
			var st collections.ScanStats
			_, err := full.TopKStats(ctx, "mk", "true", []string{"Tag"}, "N", true, 20, &st)
			return countsOver(st.RecordsVisited, st.RecordsReassembled), err
		}},
		battery{name: "ArchiveAggregateStats counts", run: func(ctx context.Context) (string, error) {
			var st collections.ScanStats
			_, err := full.ArchiveAggregateStats(ctx, "mkarch", "true", []GroupCol{{Attr: "Tag"}}, []AggSpec{{Func: AggCount, Arg: "*"}}, &st)
			return countsOver(st.RecordsVisited, st.RecordsReassembled), err
		}},
		battery{name: "JoinStats counts", run: func(ctx context.Context) (string, error) {
			var rep JoinStatsReport
			err := full.JoinStats(ctx, JoinRequest{Spec: join}, func(string) bool { return true }, &rep)
			return countsOver(rep.Stats.ScanRows, rep.Stats.HashRows), err
		}},
		battery{name: "JoinExplain counts", run: func(ctx context.Context) (string, error) {
			ex, err := full.ExplainJoin(ctx, JoinRequest{Spec: join})
			if err != nil {
				return "", err
			}
			n := []int{ex.EstHashRows, ex.OrderCost}
			for _, sd := range ex.Sides {
				if sd.Read != nil {
					n = append(n, sd.Read.TotalAds, int(sd.Read.EstVisited), int(sd.Read.EstCandidates))
				}
			}
			for _, st := range ex.Steps {
				n = append(n, st.EstRecords)
			}
			return countsOver(n...), nil
		}},
		battery{name: "MatchExplain counts", run: func(ctx context.Context) (string, error) {
			ex, err := full.MatchExplain(ctx, "mkusers", "true", "mk", "")
			if err != nil {
				return "", err
			}
			return countsOver(ex.TotalResources), nil
		}},
		battery{name: "Join inf literal", run: func(ctx context.Context) (string, error) {
			return str(full.JoinRows(ctx, JoinRequest{Spec: withLeft(join, `1e999 > 0`)}))
		}},
	)
	for _, n := range []string{"Join refused", "JoinWire refused", "JoinChain refused", "JoinBand refused", "JoinBandWire refused", "JoinExplain refused", "JoinAgg refused", "MatchTables refused", "MatchTables resource refused", "MatchExplain refused", "InsertRows source refused"} {
		badConstraint[n] = true
	}
	for _, b := range ops {
		t.Run(b.name, func(t *testing.T) {
			bctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			out, err := b.run(bctx)
			switch {
			case badConstraint[b.name] && err == nil:
				t.Fatalf("%s: answered %.200s, want a refusal", b.name, out)
			case badConstraint[b.name]:
			case b.refused && !errors.Is(err, ErrTableNotReadable):
				t.Fatalf("%s: err = %v, want a refusal under row-level security", b.name, err)
			case b.refused:
			case err != nil && !strings.Contains(err.Error(), "time travel") && !strings.Contains(err.Error(), "retained"):
				t.Fatalf("%s: %v", b.name, err)
			}
			if strings.Contains(out, hiddenMark) {
				t.Fatalf("%s answered with a row the policy hides: %.300s", b.name, out)
			}
		})
	}
	t.Run("Ordered", func(t *testing.T) { orderedBehaviour(t, hook) })
	t.Run("Watch", func(t *testing.T) { watchBehaviour(t, f, full, false) })
	t.Run("WatchWire", func(t *testing.T) { watchBehaviour(t, f, full, true) })

	mu.Lock()
	defer mu.Unlock()
	behaviourDispatched = dispatched
}

// behaviourDispatched is the set of ops TestRowSecurityBehaviour issued.
var behaviourDispatched map[op]bool

func (f *mkFixture) dump(t *testing.T, table string) string {
	t.Helper()
	d, _ := f.cat.Table(table)
	tx := d.Begin()
	defer tx.Abort()
	var b strings.Builder
	for _, k := range d.Keys() {
		if ad, ok := tx.LookupClassAd(k); ok {
			b.WriteString(ad.String())
		}
	}
	return b.String()
}

func watchBehaviour(t *testing.T, f *mkFixture, c *Client, wireForm bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	type ev struct {
		kind uint8
		key  string
		ad   string
	}
	events := make(chan ev, 64)
	if wireForm {
		ch, stop, err := c.WatchWireTable(ctx, "mk", nil)
		if err != nil {
			t.Fatal(err)
		}
		defer stop()
		go func() {
			for e := range ch {
				events <- ev{e.Kind, e.Key, string(e.Ad)}
			}
		}()
	} else {
		ch, stop, err := c.WatchTable(ctx, "mk", nil)
		if err != nil {
			t.Fatal(err)
		}
		defer stop()
		go func() {
			for e := range ch {
				events <- ev{e.Kind, e.Key, e.AdText}
			}
		}()
	}
	time.Sleep(50 * time.Millisecond)
	d, _ := f.cat.Table("mk")
	tx := d.Begin()
	tx.NewClassAd("h-1", mustAd(t, mkRow("h-1", hiddenMark, 77)))
	tx.NewClassAd("s-done", mustAd(t, mkRow("s-done", "seen", 9)))
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case e := <-events:
			if e.kind == uint8(db.WatchUpsert) && strings.Contains(e.ad, hiddenMark) {
				t.Fatalf("the watch delivered a hidden row: %s", e.ad)
			}
			if e.key == "s-done" {
				return
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for the watch")
		}
	}
}

// orderedBehaviour: an ordered index partition read under a policy streams no hidden row.
func orderedBehaviour(t *testing.T, hook func(op)) {
	d, err := db.OpenConfig(db.Config{Ordered: []db.OrderSpec{{Partition: "Owner", Keys: []db.SortKey{{Expr: "N"}}}}})
	if err != nil {
		t.Fatal(err)
	}
	s := NewServer(d)
	t.Cleanup(func() { s.Close(); d.Close() })
	tx := d.Begin()
	tx.NewClassAd("s", mustAd(t, mkRow("s", "seen", 1)))
	tx.NewClassAd("h", mustAd(t, mkRow("h", hiddenMark, 2)))
	if ierr := tx.Commit(); ierr != nil {
		t.Fatal(ierr)
	}
	cconn, sconn := netPipe()
	go func() {
		_ = s.ServeConnOpts(sconn, ServeOptions{TableAccess: func(string) TableAccess {
			return TableAccess{Select: true, Rows: mkPolicy()}
		}})
	}()
	c := NewClient(cconn)
	t.Cleanup(func() { c.Close() })
	rows, err := c.Ordered(context.Background(), 0, "u")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || strings.Contains(fmt.Sprint(rows), hiddenMark) {
		t.Fatalf("ordered partition under a policy: %+v", rows)
	}
}

// opByName is the value of the opcode constant name in proto.go.
func opByName(name string) (op, bool) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "proto.go", nil, 0)
	if err != nil {
		return 0, false
	}
	for _, d := range f.Decls {
		gd, ok := d.(*goast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*goast.ValueSpec)
			if !ok || len(vs.Names) != 1 || vs.Names[0].Name != name || len(vs.Values) != 1 {
				continue
			}
			lit, ok := vs.Values[0].(*goast.BasicLit)
			if !ok {
				return 0, false
			}
			v, err := strconv.Atoi(lit.Value)
			return op(v), err == nil
		}
	}
	return 0, false
}

// rowSecuredDispatched checks every op in rowSecured was issued by TestRowSecurityBehaviour.
func rowSecuredDispatched(t *testing.T) {
	if behaviourDispatched == nil {
		t.Run("behaviour", TestRowSecurityBehaviour)
	}
	var missing []string
	for name := range rowSecured {
		o, ok := opByName(name)
		if !ok {
			t.Errorf("%s: no such op", name)
			continue
		}
		if !behaviourDispatched[o] {
			missing = append(missing, name)
		}
	}
	slices.Sort(missing)
	for _, m := range missing {
		t.Errorf("%s is in rowSecured but TestRowSecurityBehaviour never issued it; add a call showing it applies the policy", m)
	}
}

// countsOver is the marker when any count exceeds the rows mkPolicy admits (5), else "".
func countsOver(counts ...int) string {
	for _, n := range counts {
		if n > 5 {
			return fmt.Sprintf("%s: a count of %d exceeds the visible rows", hiddenMark, n)
		}
	}
	return ""
}
