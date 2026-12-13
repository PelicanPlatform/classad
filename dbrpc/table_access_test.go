package dbrpc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections"
	"github.com/PelicanPlatform/classad/db"
)

var fullTableAccess = TableAccess{Select: true, Insert: true, Update: true, Delete: true}

// accessRules is a TableAccess over a mutable map; a table it does not name gets full access.
// Every set bumps the version, as a registry change would.
type accessRules struct {
	mu  sync.Mutex
	m   map[string]TableAccess
	ver uint64
}

func newAccessRules() *accessRules { return &accessRules{m: map[string]TableAccess{}} }

func (a *accessRules) get(table string) TableAccess {
	a.mu.Lock()
	defer a.mu.Unlock()
	if x, ok := a.m[table]; ok {
		return x
	}
	return fullTableAccess
}

func (a *accessRules) set(table string, x TableAccess) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.ver++
	x.Version = a.ver
	a.m[table] = x
}

// accessFixture: mutable tables pub (full), hidden (no Select), dec and dec2 (full plus
// Decrypt), and the INSERT ... SELECT targets tgt (PRIMARY KEY Owner) and tgtrows (PRIMARY KEY
// K); archives pubhist and hiddenhist. Rows a and b in each mutable table carry a private
// attribute.
type accessFixture struct {
	s     *Server
	cat   *db.Catalog
	rules *accessRules
}

const accessAdText = "K = %q\nN = 1\nOwner = \"alice\"\nClaimId = \"" + privateSecret + "\""

func newAccessFixture(t *testing.T) *accessFixture {
	t.Helper()
	cat, err := db.OpenCatalog(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"pub", "hidden", "dec", "dec2", "tgt", "tgtrows"} {
		d, err := cat.CreateTable(name)
		if err != nil {
			t.Fatal(err)
		}
		if name == "tgt" || name == "tgtrows" {
			continue
		}
		tx := d.Begin()
		for _, k := range []string{"a", "b"} {
			tx.NewClassAd(k, mustAd(t, fmt.Sprintf(accessAdText, k)))
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	for name, pk := range map[string]string{"tgt": "Owner", "tgtrows": "K"} {
		d, _ := cat.Table(name)
		if err := d.SetPrimaryKey([]string{pk}); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"pubhist", "hiddenhist"} {
		a, err := cat.CreateArchiveTable(name, db.ArchiveConfig{})
		if err != nil {
			t.Fatal(err)
		}
		if err := a.AppendOld("K = \"h\"\nN = 1\nOwner = \"alice\""); err != nil {
			t.Fatal(err)
		}
	}
	f := &accessFixture{s: NewServerCatalog(cat), cat: cat, rules: newAccessRules()}
	f.rules.set("hidden", TableAccess{Insert: true, Update: true, Delete: true})
	f.rules.set("hiddenhist", TableAccess{Insert: true, Update: true, Delete: true})
	f.rules.set("dec", TableAccess{Select: true, Insert: true, Update: true, Delete: true, Decrypt: true})
	f.rules.set("dec2", TableAccess{Select: true, Insert: true, Update: true, Delete: true, Decrypt: true})
	t.Cleanup(func() { f.s.Close(); cat.Close() })
	return f
}

// serve opens a connection with opts; TableAccess defaults to the fixture's rules.
func (f *accessFixture) serve(t *testing.T, opts ServeOptions) *Client {
	t.Helper()
	cconn, sconn := netPipe()
	go func() { _ = f.s.ServeConnOpts(sconn, opts) }()
	c := NewClient(cconn, WithPeerSessionAttrs(ServerSessionAttrs()))
	t.Cleanup(func() { c.Close() })
	return c
}

func (f *accessFixture) attr(t *testing.T, table, key, name string) (string, bool) {
	t.Helper()
	d, ok := f.cat.Table(table)
	if !ok {
		t.Fatalf("no table %q", table)
	}
	tx := d.Begin()
	defer tx.Abort()
	return tx.LookupAttr(key, name)
}

func wantNotReadable(t *testing.T, what string, err error, table string) {
	t.Helper()
	if !errors.Is(err, ErrTableNotReadable) {
		t.Fatalf("%s on %q: err = %v, want ErrTableNotReadable", what, table, err)
	}
	var se *ServerError
	if !errors.As(err, &se) || !strings.HasPrefix(se.Msg, `not readable table "`+table+`"`) {
		t.Fatalf("%s on %q: err = %v, want a *ServerError opening with the not-readable prefix", what, table, err)
	}
	if errors.Is(err, ErrTableReadOnly) {
		t.Fatalf("%s: a read refusal must not read as a write refusal: %v", what, err)
	}
}

func joinOn(left, right string) JoinRequest {
	return JoinRequest{Spec: db.JoinSpec{
		Kind:  db.JoinInner,
		Left:  db.JoinSide{Table: left, Alias: "l"},
		Right: db.JoinSide{Table: right, Alias: "r"},
		Cond:  []string{"l.K == r.K"},
		Equi:  []db.JoinEqui{{Left: "K", Right: "K"}},
	}}
}

// streamOutcome opens a raw stream and reports how it began: the message of an error frame, or
// "" once a row or the end arrives. A watch's client channel does not carry a stream's error,
// which is why this reads the frames.
func streamOutcome(c *Client, build func(rid uint64) []byte) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, frames, _, err := c.callStream(ctx, build)
	if err != nil {
		return "", err
	}
	for {
		select {
		case frame, ok := <-frames:
			if !ok {
				return "", errors.New("stream closed with no frame")
			}
			_, status, body, ok := respHeader(frame)
			if !ok {
				continue
			}
			switch status {
			case stErr:
				return body.str(), nil
			case stStream, stStreamEnd:
				return "", nil
			}
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
}

// readCase is one read opcode family, run against a named table (and, where the op reads two,
// pub as the other).
type readCase struct {
	name string
	run  func(ctx context.Context, c *Client, table string) error
	// otherErr: against pub the op may fail for a reason of its own (no time travel, no ordered
	// index); what matters there is that it is not the access refusal.
	otherErr bool
}

func readCases(t *testing.T, f *accessFixture) []readCase {
	count := []AggSpec{{Func: AggCount, Arg: "*"}}
	return []readCase{
		{name: "Query", run: func(ctx context.Context, c *Client, tb string) error {
			_, err := c.QueryTable(ctx, tb, "true", 0)
			return err
		}},
		{name: "QueryAsOf", otherErr: true, run: func(ctx context.Context, c *Client, tb string) error {
			_, err := c.QueryAsOfTable(ctx, tb, "true", 0, time.Now())
			return err
		}},
		{name: "QueryRaw", run: func(ctx context.Context, c *Client, tb string) error {
			_, err := c.QueryRawTable(ctx, tb, "true", 0)
			return err
		}},
		{name: "QueryRawProject", run: func(ctx context.Context, c *Client, tb string) error {
			_, err := c.QueryRawProject(ctx, tb, "true", []string{"N"}, 0)
			return err
		}},
		{name: "QueryRawProjectRefs", run: func(ctx context.Context, c *Client, tb string) error {
			_, err := c.QueryRawProjectRefs(ctx, tb, "true", []string{"N"}, 0)
			return err
		}},
		{name: "QueryRawWire", run: func(ctx context.Context, c *Client, tb string) error {
			return c.QueryRawWireStream(ctx, tb, "true", []string{"N"}, 0, false, func([]byte) bool { return true })
		}},
		{name: "QueryValues", run: func(ctx context.Context, c *Client, tb string) error {
			_, err := c.QueryValues(ctx, tb, "true", []string{"N"}, 0, false)
			return err
		}},
		{name: "QueryKeys", run: func(ctx context.Context, c *Client, tb string) error {
			_, err := c.QueryKeysTable(ctx, tb, "true")
			return err
		}},
		{name: "TopK", run: func(ctx context.Context, c *Client, tb string) error {
			_, err := c.TopK(ctx, tb, "true", []string{"N"}, "N", true, 1)
			return err
		}},
		{name: "TopKRows", run: func(ctx context.Context, c *Client, tb string) error {
			_, err := c.TopKRowsPerGroupTable(ctx, tb, "true", TopKRowsSpec{OrderBy: db.OrderOne("N", true), K: 1, Attrs: []string{"N"}})
			return err
		}},
		{name: "Aggregate", run: func(ctx context.Context, c *Client, tb string) error {
			_, err := c.AggregateTable(ctx, tb, "true", []string{"Owner"}, count)
			return err
		}},
		{name: "AggregateBucketed", run: func(ctx context.Context, c *Client, tb string) error {
			_, err := c.AggregateBucketedTable(ctx, tb, "true", []GroupCol{{Attr: "N", BucketWidth: 10}}, count)
			return err
		}},
		{name: "Join/right-arm", run: func(ctx context.Context, c *Client, tb string) error {
			_, err := c.JoinRows(ctx, joinOn("pub", tb))
			return err
		}},
		{name: "Join/left-arm", run: func(ctx context.Context, c *Client, tb string) error {
			_, err := c.JoinRows(ctx, joinOn(tb, "pub"))
			return err
		}},
		{name: "JoinWire", run: func(ctx context.Context, c *Client, tb string) error {
			jr := joinOn("pub", tb)
			jr.Spec.Left.Project, jr.Spec.Right.Project = []string{"K", "N"}, []string{"K", "N"}
			return c.JoinWire(ctx, jr, false, func([]byte) bool { return true })
		}},
		{name: "JoinExplain", run: func(ctx context.Context, c *Client, tb string) error {
			_, err := c.ExplainJoin(ctx, joinOn("pub", tb))
			return err
		}},
		{name: "JoinAggregate", run: func(ctx context.Context, c *Client, tb string) error {
			_, err := c.JoinAggregate(ctx, JoinAggRequest{Spec: db.JoinAggSpec{Join: joinOn("pub", tb).Spec, Aggs: count}})
			return err
		}},
		{name: "MatchTables/resources", run: func(ctx context.Context, c *Client, tb string) error {
			_, err := c.MatchTables(ctx, "pub", tb, "K", "true", "true", 0, nil)
			return err
		}},
		{name: "MatchTables/requests", run: func(ctx context.Context, c *Client, tb string) error {
			_, err := c.MatchTables(ctx, tb, "pub", "K", "true", "true", 0, nil)
			return err
		}},
		{name: "MatchExplain", run: func(ctx context.Context, c *Client, tb string) error {
			_, err := c.MatchExplain(ctx, "pub", "true", tb, "true")
			return err
		}},
		{name: "MatchSorted", run: func(ctx context.Context, c *Client, tb string) error {
			_, err := c.MatchSortedTable(ctx, tb, "Requirements = true", 1)
			return err
		}},
		{name: "Ordered", otherErr: true, run: func(ctx context.Context, c *Client, tb string) error {
			_, err := c.OrderedTable(ctx, tb, 0, "")
			return err
		}},
		{name: "WatchHead", run: func(ctx context.Context, c *Client, tb string) error { _, err := c.WatchHead(ctx, tb); return err }},
		{name: "Watch", run: func(_ context.Context, c *Client, tb string) error {
			// From a cursor taken before a write, so a watch that is served has an event to send
			// at once and one that is refused has its error.
			d, ok := f.cat.Table(tb)
			if !ok {
				return fmt.Errorf("no table %q", tb)
			}
			cur, err := d.WatchCursor()
			if err != nil {
				return err
			}
			tx := d.Begin()
			tx.NewClassAd("watched", mustAd(t, fmt.Sprintf(accessAdText, "watched")))
			if xerr := tx.Commit(); xerr != nil {
				return xerr
			}
			msg, err := streamOutcome(c, func(rid uint64) []byte { return putBytes(putStr(req(rid, opWatch), tb), cur) })
			if err != nil {
				return err
			}
			if msg != "" {
				return &ServerError{Msg: msg}
			}
			return nil
		}},
		{name: "TxLookupAd", run: func(ctx context.Context, c *Client, tb string) error {
			tx, err := c.BeginTable(ctx, tb)
			if err != nil {
				return err
			}
			defer tx.Abort(ctx) //nolint:errcheck // test cleanup
			_, _, err = tx.LookupClassAd(ctx, "a")
			return err
		}},
		{name: "TxLookupAttr", run: func(ctx context.Context, c *Client, tb string) error {
			tx, err := c.BeginTable(ctx, tb)
			if err != nil {
				return err
			}
			defer tx.Abort(ctx) //nolint:errcheck // test cleanup
			_, _, err = tx.LookupAttr(ctx, "a", "N")
			return err
		}},
		{name: "TxQuery", run: func(ctx context.Context, c *Client, tb string) error {
			tx, err := c.BeginTable(ctx, tb)
			if err != nil {
				return err
			}
			defer tx.Abort(ctx) //nolint:errcheck // test cleanup
			_, err = tx.Query(ctx, "true", 0)
			return err
		}},
		{name: "TxQueryKeys", run: func(ctx context.Context, c *Client, tb string) error {
			tx, err := c.BeginTable(ctx, tb)
			if err != nil {
				return err
			}
			defer tx.Abort(ctx) //nolint:errcheck // test cleanup
			_, err = tx.KeysWhere(ctx, "true")
			return err
		}},
		{name: "InsertSelect/source", run: func(ctx context.Context, c *Client, tb string) error {
			_, err := c.InsertSelect(ctx, "tgt", tb, "true", []db.GroupCol{{Attr: "Owner"}}, count, []string{"Owner", "Jobs"})
			return err
		}},
		{name: "InsertRows/source", run: func(ctx context.Context, c *Client, tb string) error {
			_, err := c.InsertRows(ctx, "tgtrows", tb, "true", nil, nil)
			return err
		}},
		{name: "AttrTypes", run: func(ctx context.Context, c *Client, tb string) error {
			_, err := c.AttrTypeProfiles(ctx, tb, 0)
			return err
		}},
		{name: "Diag", run: func(ctx context.Context, c *Client, tb string) error {
			_, err := c.DiagnosticsTable(ctx, tb)
			return err
		}},
		{name: "Explain", run: func(ctx context.Context, c *Client, tb string) error {
			_, err := c.ExplainTable(ctx, tb, "N == 1")
			return err
		}},
		{name: "PrimaryKey", run: func(ctx context.Context, c *Client, tb string) error { _, err := c.PrimaryKey(ctx, tb); return err }},
		{name: "Snapshot", run: func(ctx context.Context, c *Client, tb string) error { return c.SnapshotTable(ctx, tb, io.Discard) }},
		{name: "ArchiveQuery", run: func(ctx context.Context, c *Client, tb string) error {
			_, err := c.ArchiveQuery(ctx, tb+"hist", "true", 0)
			return err
		}},
		{name: "ArchiveAggregate", run: func(ctx context.Context, c *Client, tb string) error {
			_, err := c.ArchiveAggregate(ctx, tb+"hist", "true", []string{"Owner"}, count)
			return err
		}},
	}
}

// TestTableAccessReadRefused: without Select, every read opcode family is refused with the
// not-readable prefix, which the client reports as ErrTableNotReadable; the same op on a table
// with Select is not.
func TestTableAccessReadRefused(t *testing.T) {
	f := newAccessFixture(t)
	c := f.serve(t, ServeOptions{Privileged: true, Administrator: true, TableAccess: f.rules.get})
	ctx := context.Background()
	refused, allowed := 0, 0
	cases := readCases(t, f)
	for _, rc := range cases {
		t.Run(rc.name, func(t *testing.T) {
			// The archive cases name pubhist/hiddenhist; the rest pub/hidden.
			err := rc.run(ctx, c, "hidden")
			table := "hidden"
			if strings.HasPrefix(rc.name, "Archive") {
				table = "hiddenhist"
			}
			wantNotReadable(t, rc.name, err, table)
			refused++

			err = rc.run(ctx, c, "pub")
			if errors.Is(err, ErrTableNotReadable) {
				t.Fatalf("%s on pub (Select held): refused %v", rc.name, err)
			}
			if err != nil && !rc.otherErr {
				t.Fatalf("%s on pub: %v", rc.name, err)
			}
			allowed++
		})
	}
	if want := len(cases); refused != want || allowed != want {
		t.Fatalf("ran %d refusals and %d allowed reads, want %d each", refused, allowed, want)
	}
}

// TestTableAccessListTables: only tables with Select are listed, by every listing.
func TestTableAccessListTables(t *testing.T) {
	f := newAccessFixture(t)
	c := f.serve(t, ServeOptions{TableAccess: f.rules.get})
	ctx := context.Background()
	names, err := c.Tables(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"pub", "dec", "pubhist"} {
		if !slices.Contains(names, want) {
			t.Fatalf("Tables = %v, missing %q", names, want)
		}
	}
	for _, hidden := range []string{"hidden", "hiddenhist"} {
		if slices.Contains(names, hidden) {
			t.Fatalf("Tables = %v lists %q, which this connection may not read", names, hidden)
		}
	}
	arch, err := c.ArchiveTables(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(arch, "pubhist") || slices.Contains(arch, "hiddenhist") {
		t.Fatalf("ArchiveTables = %v, want pubhist and not hiddenhist", arch)
	}
}

// TestTableAccessNilIsToday: a TableAccess granting everything but Decrypt serves exactly what
// no TableAccess serves -- the same rows, the same redaction, the same listings.
func TestTableAccessNilIsToday(t *testing.T) {
	f := newAccessFixture(t)
	full := func(string) TableAccess { return fullTableAccess }
	ctx := context.Background()
	for _, includePrivate := range []bool{false, true} {
		plain := f.serve(t, ServeOptions{IncludePrivate: includePrivate})
		gated := f.serve(t, ServeOptions{IncludePrivate: includePrivate, TableAccess: full})
		checks := 0
		same := func(what string, run func(c *Client) (any, error)) {
			t.Helper()
			a, aerr := run(plain)
			b, berr := run(gated)
			if fmt.Sprint(aerr) != fmt.Sprint(berr) || fmt.Sprint(a) != fmt.Sprint(b) {
				t.Fatalf("includePrivate=%v %s: nil TableAccess gave (%v, %v), full gave (%v, %v)",
					includePrivate, what, a, aerr, b, berr)
			}
			checks++
		}
		same("Query", func(c *Client) (any, error) { return c.QueryTable(ctx, "pub", "true", 0) })
		same("QueryRaw", func(c *Client) (any, error) { return c.QueryRawTable(ctx, "pub", "true", 0) })
		same("private constraint", func(c *Client) (any, error) {
			return c.QueryTable(ctx, "pub", `ClaimId == "`+privateSecret+`"`, 0)
		})
		same("Aggregate", func(c *Client) (any, error) {
			return c.AggregateTable(ctx, "pub", "true", []string{"Owner"}, []AggSpec{{Func: AggCount, Arg: "*"}})
		})
		same("Join", func(c *Client) (any, error) {
			rows, err := c.JoinRows(ctx, joinOn("pub", "dec"))
			sort.Strings(rows)
			return rows, err
		})
		same("Tables", func(c *Client) (any, error) { return c.Tables(ctx) })
		same("TxLookupAd", func(c *Client) (any, error) {
			tx, err := c.BeginTable(ctx, "pub")
			if err != nil {
				return nil, err
			}
			defer tx.Abort(ctx) //nolint:errcheck // test cleanup
			ad, _, err := tx.LookupClassAd(ctx, "a")
			return ad, err
		})
		if checks != 7 {
			t.Fatalf("ran %d parity checks, want 7", checks)
		}
	}
}

// TestTableAccessInsertOnly: an INSERT-only connection adds new keys and cannot replace or
// change an existing one; the refusal is the read-only-table one and names the privilege.
func TestTableAccessInsertOnly(t *testing.T) {
	f := newAccessFixture(t)
	f.rules.set("pub", TableAccess{Select: true, Insert: true})
	c := f.serve(t, ServeOptions{TableAccess: f.rules.get})
	ctx := context.Background()
	commit := func(write func(tx *Tx) error) error {
		t.Helper()
		tx, err := c.BeginTable(ctx, "pub")
		if err != nil {
			t.Fatal(err)
		}
		if err := write(tx); err != nil {
			_ = tx.Abort(ctx) //nolint:errcheck // test cleanup
			return err
		}
		return tx.Commit(ctx)
	}

	if err := commit(func(tx *Tx) error { return tx.NewClassAd(ctx, "c", `K = "c"`) }); err != nil {
		t.Fatalf("insert of a new key: %v", err)
	}
	if _, ok := f.attr(t, "pub", "c", "K"); !ok {
		t.Fatal("inserted key c is not in the table")
	}
	if err := commit(func(tx *Tx) error {
		_, err := tx.NewClassAdBatchWire(ctx, []AdWire{{Key: "w", Ad: mustAd(t, `K = "w"`)}})
		return err
	}); err != nil {
		t.Fatalf("wire batch insert of a new key: %v", err)
	}

	err := commit(func(tx *Tx) error { return tx.NewClassAd(ctx, "a", `K = "a"`+"\nN = 99") })
	wantTableReadOnly(t, "NewClassAd over an existing key", err, "pub")
	if !strings.Contains(err.Error(), `update of key "a"`) {
		t.Fatalf("refusal %v does not say which privilege was missing", err)
	}
	if v, _ := f.attr(t, "pub", "a", "N"); v != "1" {
		t.Fatalf("refused replace landed: a.N = %q", v)
	}
	err = commit(func(tx *Tx) error { return tx.SetAttribute(ctx, "b", "N", "7") })
	wantTableReadOnly(t, "SetAttribute on an existing key", err, "pub")
	if v, _ := f.attr(t, "pub", "b", "N"); v != "1" {
		t.Fatalf("refused update landed: b.N = %q", v)
	}
	err = commit(func(tx *Tx) error { return tx.DestroyClassAd(ctx, "a") })
	wantTableReadOnly(t, "DestroyClassAd", err, "pub")
	if !strings.Contains(err.Error(), "delete not permitted") {
		t.Fatalf("refusal %v does not name delete", err)
	}
	_, err = c.DeleteWhereTable(ctx, "pub", "true")
	wantTableReadOnly(t, "DeleteWhere", err, "pub")

	// CommitIdempotent decides the same way.
	tx, err := c.BeginTable(ctx, "pub")
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.SetAttribute(ctx, "a", "N", "5"); err != nil {
		t.Fatal(err)
	}
	wantTableReadOnly(t, "CommitIdempotent of an update", tx.CommitIdempotent(ctx, "idem-1"), "pub")
}

// TestTableAccessUpdateOnly is the reverse: existing keys change, new keys are refused.
func TestTableAccessUpdateOnly(t *testing.T) {
	f := newAccessFixture(t)
	f.rules.set("pub", TableAccess{Select: true, Update: true})
	c := f.serve(t, ServeOptions{TableAccess: f.rules.get})
	ctx := context.Background()
	commit := func(write func(tx *Tx) error) error {
		t.Helper()
		tx, err := c.BeginTable(ctx, "pub")
		if err != nil {
			t.Fatal(err)
		}
		if err := write(tx); err != nil {
			_ = tx.Abort(ctx) //nolint:errcheck // test cleanup
			return err
		}
		return tx.Commit(ctx)
	}
	if err := commit(func(tx *Tx) error { return tx.NewClassAd(ctx, "a", `K = "a"`+"\nN = 2") }); err != nil {
		t.Fatalf("replace of an existing key: %v", err)
	}
	if err := commit(func(tx *Tx) error { return tx.SetAttribute(ctx, "b", "N", "3") }); err != nil {
		t.Fatalf("SetAttribute on an existing key: %v", err)
	}
	if v, _ := f.attr(t, "pub", "b", "N"); v != "3" {
		t.Fatalf("b.N = %q, want 3", v)
	}
	err := commit(func(tx *Tx) error { return tx.NewClassAd(ctx, "z", `K = "z"`) })
	wantTableReadOnly(t, "NewClassAd of a new key", err, "pub")
	if !strings.Contains(err.Error(), `insert of key "z"`) {
		t.Fatalf("refusal %v does not say which privilege was missing", err)
	}
	err = commit(func(tx *Tx) error { return tx.SetAttribute(ctx, "y", "N", "1") })
	wantTableReadOnly(t, "SetAttribute creating a key", err, "pub")
	for _, k := range []string{"z", "y"} {
		if _, ok := f.attr(t, "pub", k, "K"); ok {
			t.Fatalf("refused insert of %q landed", k)
		}
	}
}

// TestTableAccessDelete: Delete gates DestroyClassAd and DeleteWhere, and nothing else
// substitutes for it.
func TestTableAccessDelete(t *testing.T) {
	f := newAccessFixture(t)
	f.rules.set("pub", TableAccess{Select: true, Delete: true})
	c := f.serve(t, ServeOptions{TableAccess: f.rules.get})
	ctx := context.Background()
	tx, err := c.BeginTable(ctx, "pub")
	if err != nil {
		t.Fatal(err)
	}
	wantTableReadOnly(t, "NewClassAd without insert or update", tx.NewClassAd(ctx, "q", `K = "q"`), "pub")
	if xerr := tx.DestroyClassAd(ctx, "a"); xerr != nil {
		t.Fatal(xerr)
	}
	if xerr := tx.Commit(ctx); xerr != nil {
		t.Fatalf("delete-only commit of a destroy: %v", xerr)
	}
	if _, ok := f.attr(t, "pub", "a", "K"); ok {
		t.Fatal("destroyed key a is still there")
	}
	if n, xerr := c.DeleteWhereTable(ctx, "pub", "true"); xerr != nil || n != 1 {
		t.Fatalf("DeleteWhere = %d, %v; want 1 row removed", n, xerr)
	}

	f.rules.set("dec", TableAccess{Select: true, Insert: true, Update: true})
	_, err = c.DeleteWhereTable(ctx, "dec", "true")
	wantTableReadOnly(t, "DeleteWhere without delete", err, "dec")
	tx, err = c.BeginTable(ctx, "dec")
	if err != nil {
		t.Fatal(err)
	}
	wantTableReadOnly(t, "DestroyClassAd without delete", tx.DestroyClassAd(ctx, "a"), "dec")
	// A delete accepted while the table allowed it is decided again at Commit.
	f.rules.set("dec2", fullTableAccess)
	tx2, err := c.BeginTable(ctx, "dec2")
	if err != nil {
		t.Fatal(err)
	}
	if err := tx2.DestroyClassAd(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	f.rules.set("dec2", TableAccess{Select: true, Insert: true, Update: true})
	wantTableReadOnly(t, "Commit of a destroy after delete was revoked", tx2.Commit(ctx), "dec2")
	if _, ok := f.attr(t, "dec2", "a", "K"); !ok {
		t.Fatal("destroy refused at commit landed anyway")
	}
}

// TestTableAccessArchiveAndCopy: ArchiveAppend needs Insert; INSERT ... SELECT and InsertRows
// need Insert and, because their rows replace by primary key, Update.
func TestTableAccessArchiveAndCopy(t *testing.T) {
	f := newAccessFixture(t)
	c := f.serve(t, ServeOptions{TableAccess: f.rules.get})
	ctx := context.Background()
	f.rules.set("pubhist", TableAccess{Select: true, Update: true, Delete: true})
	wantTableReadOnly(t, "ArchiveAppend without insert", c.ArchiveAppend(ctx, "pubhist", `K = "x"`), "pubhist")
	wantTableReadOnly(t, "ArchiveAppendWire without insert", c.ArchiveAppendWire(ctx, "pubhist", mustAd(t, `K = "x"`)), "pubhist")
	f.rules.set("pubhist", TableAccess{Select: true, Insert: true})
	if err := c.ArchiveAppend(ctx, "pubhist", `K = "x"`); err != nil {
		t.Fatalf("ArchiveAppend with insert: %v", err)
	}

	count := []AggSpec{{Func: AggCount, Arg: "*"}}
	f.rules.set("tgt", TableAccess{Select: true, Insert: true})
	_, err := c.InsertSelect(ctx, "tgt", "pub", "true", []db.GroupCol{{Attr: "Owner"}}, count, []string{"Owner", "Jobs"})
	wantTableReadOnly(t, "InsertSelect into a keyed table without update", err, "tgt")
	f.rules.set("tgtrows", TableAccess{Select: true, Update: true})
	_, err = c.InsertRows(ctx, "tgtrows", "pub", "true", nil, nil)
	wantTableReadOnly(t, "InsertRows without insert", err, "tgtrows")
	f.rules.set("tgt", TableAccess{Insert: true, Update: true}) // no Select needed on the target
	if n, err := c.InsertSelect(ctx, "tgt", "pub", "true", []db.GroupCol{{Attr: "Owner"}}, count, []string{"Owner", "Jobs"}); err != nil || n != 1 {
		t.Fatalf("InsertSelect with insert and update = %d, %v", n, err)
	}
}

// TestTableAccessDecrypt: Decrypt serves private attributes on that table alone, and lets a
// constraint name them there. A join is served them only when every joined table has Decrypt.
func TestTableAccessDecrypt(t *testing.T) {
	f := newAccessFixture(t)
	c := f.serve(t, ServeOptions{TableAccess: f.rules.get})
	ctx := context.Background()
	has := func(rows []string) bool {
		for _, r := range rows {
			if strings.Contains(r, privateSecret) {
				return true
			}
		}
		return false
	}
	rows, err := c.QueryTable(ctx, "dec", "true", 0)
	if err != nil || len(rows) != 2 || !has(rows) {
		t.Fatalf("Query on a Decrypt table = %v, %v; want both rows with the private attribute", rows, err)
	}
	rows, err = c.QueryTable(ctx, "pub", "true", 0)
	if err != nil || len(rows) != 2 || has(rows) {
		t.Fatalf("Query on a table without Decrypt = %v, %v; want both rows, private attribute stripped", rows, err)
	}
	priv := `ClaimId == "` + privateSecret + `"`
	if got, xerr := c.QueryTable(ctx, "dec", priv, 0); xerr != nil || len(got) != 2 {
		t.Fatalf("private constraint on a Decrypt table = %v, %v; want 2 got", got, xerr)
	}
	if _, xerr := c.QueryTable(ctx, "pub", priv, 0); xerr == nil || !strings.Contains(xerr.Error(), "private") {
		t.Fatalf("private constraint without Decrypt: xerr = %v, want the private-attribute refusal", xerr)
	}
	if got, xerr := c.ArchiveQuery(ctx, "pubhist", "true", 0); xerr != nil || len(got) != 1 {
		t.Fatalf("ArchiveQuery = %v, %v", got, xerr)
	}
	rows, err = c.JoinRows(ctx, joinOn("dec", "dec2"))
	if err != nil || len(rows) != 2 || !has(rows) {
		t.Fatalf("join of two Decrypt tables = %v, %v; want the private attribute", rows, err)
	}
	// A join is decided as one request: a private attribute is served, and may be named in a
	// constraint, only when every joined table has Decrypt.
	privJoin := func(right string) JoinRequest {
		jr := joinOn("dec", right)
		jr.Spec.Left.Constraint = priv
		return jr
	}
	if got, xerr := c.JoinRows(ctx, privJoin("dec2")); xerr != nil || len(got) != 2 {
		t.Fatalf("private constraint in a join of Decrypt tables = %v, %v; want 2 got", got, xerr)
	}
	if _, xerr := c.JoinRows(ctx, privJoin("pub")); xerr == nil || !strings.Contains(xerr.Error(), "private") {
		t.Fatalf("private constraint in a join with a table without Decrypt: xerr = %v, want the private-attribute refusal", xerr)
	}
	tx, err := c.BeginTable(ctx, "dec")
	if err != nil {
		t.Fatal(err)
	}
	ad, ok, err := tx.LookupClassAd(ctx, "a")
	if err != nil || !ok || !strings.Contains(ad, privateSecret) {
		t.Fatalf("LookupAd in a Decrypt table = %q, %v, %v; want the private attribute", ad, ok, err)
	}
	// Decrypt revoked under an open transaction: its reads are refused, not served the secret.
	f.rules.set("dec", TableAccess{Select: true})
	if _, _, err := tx.LookupClassAd(ctx, "a"); err == nil || !strings.Contains(err.Error(), `access to table "dec" changed`) {
		t.Fatalf("LookupAd after Decrypt was revoked: err = %v, want access changed", err)
	}
	_ = tx.Abort(ctx) //nolint:errcheck // test cleanup
}

// TestTableAccessWatchEndsOnChange: a watch ends with `access to table "T" changed` at its
// first event after the table's Version moved.
func TestTableAccessWatchEndsOnChange(t *testing.T) {
	f := newAccessFixture(t)
	c := f.serve(t, ServeOptions{TableAccess: f.rules.get})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	head, err := c.WatchHead(ctx, "pub")
	if err != nil {
		t.Fatal(err)
	}
	_, frames, _, err := c.callStream(ctx, func(rid uint64) []byte {
		return putBytes(putStr(req(rid, opWatch), "pub"), head)
	})
	if err != nil {
		t.Fatal(err)
	}
	d, _ := f.cat.Table("pub")
	write := func(key string) {
		tx := d.Begin()
		tx.NewClassAd(key, mustAd(t, `K = "`+key+`"`))
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	// next returns the next row event's status and key, or an error frame's text. Reset, synced
	// and resync markers carry no row and are skipped.
	next := func() (int32, string) {
		for {
			select {
			case frame, ok := <-frames:
				if !ok {
					return -1, "closed"
				}
				_, status, body, _ := respHeader(frame)
				switch status {
				case stStream:
					if kind := body.u8(); kind > byte(db.WatchDelete) {
						continue
					}
					return status, body.str()
				case stErr:
					return status, body.str()
				}
				return status, ""
			case <-ctx.Done():
				t.Fatal("timed out waiting for a watch frame")
				return 0, ""
			}
		}
	}
	write("w1")
	if st, key := next(); st != stStream || key != "w1" {
		t.Fatalf("first event = (%d, %q), want w1", st, key)
	}
	f.rules.set("pub", fullTableAccess) // same privileges, new Version
	write("w2")
	st, msg := next()
	if st != stErr || msg != `access to table "pub" changed` {
		t.Fatalf("event after the version moved = (%d, %q), want the access-changed error", st, msg)
	}
}

// staticVirtual serves fixed rows; rows counts Rows calls.
type staticVirtual struct {
	tables map[string]map[string]*classad.ClassAd
	rows   atomic.Int64
}

func (v *staticVirtual) Names() []string {
	out := make([]string, 0, len(v.tables))
	for n := range v.tables {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func (v *staticVirtual) Rows(name string) (map[string]*classad.ClassAd, bool) {
	v.rows.Add(1)
	for n, r := range v.tables {
		if strings.EqualFold(n, name) {
			return r, true
		}
	}
	return nil, false
}

func newStaticVirtual(t *testing.T) *staticVirtual {
	acl := map[string]*classad.ClassAd{}
	for i, priv := range []string{"SELECT", "INSERT", "SELECT"} {
		acl[fmt.Sprintf("r%d", i)] = mustAd(t, fmt.Sprintf("Table = \"t%d\"\nPrivilege = %q\nK = \"r%d\"", i, priv, i))
	}
	pol := map[string]*classad.ClassAd{"p0": mustAd(t, "K = \"r0\"\nName = \"own\"")}
	shadow := map[string]*classad.ClassAd{"v": mustAd(t, "K = \"v\"\nFrom = \"virtual\"")}
	return &staticVirtual{tables: map[string]map[string]*classad.ClassAd{
		"htcondordb_acl": acl, "htcondordb_policies": pol, "pub": shadow,
	}}
}

// TestTableAccessVirtualTables: virtual tables are read like any table, are not listed, shadow a
// catalog table of the same name, and refuse every write.
func TestTableAccessVirtualTables(t *testing.T) {
	f := newAccessFixture(t)
	vt := newStaticVirtual(t)
	c := f.serve(t, ServeOptions{TableAccess: f.rules.get, Virtual: vt, Administrator: true, Privileged: true})
	ctx := context.Background()

	names, err := c.Tables(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Listed: neither virtual table, nor the catalog table one shadows, nor hidden.
	for _, unlisted := range []string{"htcondordb_acl", "htcondordb_policies", "pub", "hidden"} {
		if slices.Contains(names, unlisted) {
			t.Fatalf("Tables = %v lists %q", names, unlisted)
		}
	}
	if !slices.Contains(names, "dec") {
		t.Fatalf("Tables = %v; want the readable catalog tables", names)
	}

	before := vt.rows.Load()
	rows, err := c.QueryTable(ctx, "HTCondorDB_ACL", `Privilege == "SELECT"`, 0)
	if err != nil || len(rows) != 2 {
		t.Fatalf("Query on a virtual table = %v, %v; want 2 rows", rows, err)
	}
	if got := vt.rows.Load() - before; got != 1 {
		t.Fatalf("one read called Rows %d times, want 1", got)
	}
	agg, err := c.AggregateTable(ctx, "htcondordb_acl", "true", []string{"Privilege"}, []AggSpec{{Func: AggCount, Arg: "*"}})
	if err != nil || len(agg) != 2 {
		t.Fatalf("Aggregate on a virtual table = %v, %v; want 2 groups", agg, err)
	}
	if raw, xerr := c.QueryRawProject(ctx, "htcondordb_acl", "true", []string{"Table"}, 0); xerr != nil || len(raw) != 3 {
		t.Fatalf("QueryRawProject on a virtual table = %v, %v", raw, xerr)
	}
	if _, xerr := c.AttrTypeProfiles(ctx, "htcondordb_acl", 0); xerr != nil {
		t.Fatalf("AttrTypes on a virtual table: %v", xerr)
	}
	tx, err := c.BeginTable(ctx, "htcondordb_acl")
	if err != nil {
		t.Fatal(err)
	}
	if ad, ok, err := tx.LookupClassAd(ctx, "r1"); err != nil || !ok || !strings.Contains(ad, "INSERT") {
		t.Fatalf("LookupAd on a virtual table = %q, %v, %v", ad, ok, err)
	}
	wantTableReadOnly(t, "NewClassAd through a virtual transaction", tx.NewClassAd(ctx, "x", `K = "x"`), "htcondordb_acl")
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit of a read-only virtual transaction: %v", err)
	}
	if rows, err := c.QueryTable(ctx, "pub", "true", 0); err != nil || len(rows) != 1 || !strings.Contains(rows[0], "virtual") {
		t.Fatalf("Query on a shadowed name = %v, %v; want the virtual row", rows, err)
	}
	vjoin := JoinRequest{Spec: db.JoinSpec{
		Kind: db.JoinInner, Left: db.JoinSide{Table: "htcondordb_acl", Alias: "a"},
		Right: db.JoinSide{Table: "htcondordb_policies", Alias: "p"},
		Cond:  []string{"a.K == p.K"}, Equi: []db.JoinEqui{{Left: "K", Right: "K"}},
	}}
	if rows, err := c.JoinRows(ctx, vjoin); err != nil || len(rows) != 1 {
		t.Fatalf("join of two virtual tables = %v, %v; want 1 row", rows, err)
	}
	if _, err := c.JoinRows(ctx, joinOn("htcondordb_acl", "dec")); err == nil || !strings.Contains(err.Error(), "virtual table") {
		t.Fatalf("join of a virtual and a catalog table: err = %v, want a refusal naming the virtual table", err)
	}

	writes := map[string]func() error{
		"CreateTable": func() error { return c.CreateTable(ctx, "htcondordb_acl") },
		"DropTable":   func() error { return c.DropTable(ctx, "HTCONDORDB_ACL") },
		"DeleteWhere": func() error { _, err := c.DeleteWhereTable(ctx, "htcondordb_acl", "true"); return err },
		"Admin":       func() error { _, err := c.AdminTable(ctx, "htcondordb_acl", "compact"); return err },
		"Truncate":    func() error { _, err := c.TruncateTable(ctx, "htcondordb_acl"); return err },
		"SetPK":       func() error { return c.SetPrimaryKey(ctx, "htcondordb_acl", []string{"K"}) },
		"InsertRows": func() error {
			_, err := c.InsertRows(ctx, "htcondordb_acl", "dec", "true", nil, nil)
			return err
		},
		"ArchiveAppend": func() error { return c.ArchiveAppend(ctx, "htcondordb_acl", `K = "x"`) },
		"WatchHead":     func() error { _, err := c.WatchHead(ctx, "htcondordb_acl"); return err },
		"Snapshot":      func() error { return c.SnapshotTable(ctx, "htcondordb_acl", io.Discard) },
		"Restore":       func() error { return c.RestoreTable(ctx, "htcondordb_acl", bytes.NewReader(nil)) },
		"NewAdShadowed": func() error {
			tx, err := c.BeginTable(ctx, "pub")
			if err != nil {
				return err
			}
			defer tx.Abort(ctx) //nolint:errcheck // test cleanup
			return tx.NewClassAd(ctx, "x", `K = "x"`)
		},
	}
	for name, w := range writes {
		table := "htcondordb_acl"
		if name == "DropTable" {
			table = "HTCONDORDB_ACL"
		}
		if name == "NewAdShadowed" {
			table = "pub"
		}
		wantTableReadOnly(t, name+" on a virtual table", w(), table)
	}
	if len(writes) != 12 {
		t.Fatalf("checked %d virtual writes, want 12", len(writes))
	}
}

// localAccessTable seeds a columnar table, so ScanColumns actually serves it rather than falling
// through; see localPair.
func localAccessTable(t *testing.T, cat *db.Catalog, name string) {
	t.Helper()
	d, err := cat.CreateTable(name)
	if err != nil {
		t.Fatal(err)
	}
	tx := d.Begin()
	for i := 0; i < 2000; i++ {
		tx.NewClassAdOld(fmt.Sprintf("j%d", i), fmt.Sprintf("Cpus = %d\nClaimId = %q", i%8, privateSecret))
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 8; i++ {
		d.EnableSchemaScan(2000, 8)
	}
}

// TestTableAccessLocalSession: the in-process reader refuses a table without Select and decides
// private attributes by Decrypt, exactly as the framed path does.
func TestTableAccessLocalSession(t *testing.T) {
	cat, err := db.OpenCatalog(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"pub", "dec", "hidden"} {
		localAccessTable(t, cat, n)
	}
	s := NewServerCatalog(cat)
	defer func() { s.Close(); cat.Close() }()
	rules := newAccessRules()
	rules.set("dec", TableAccess{Select: true, Decrypt: true})
	rules.set("hidden", TableAccess{})
	opts := ServeOptions{ReadOnly: true, TableAccess: rules.get}
	ls := s.LocalSession(opts)
	cconn, sconn := netPipe()
	go func() { _ = s.ServeConnOpts(sconn, opts) }()
	c := NewClient(cconn, WithPeerSessionAttrs(ServerSessionAttrs()))
	defer c.Close()
	ctx := context.Background()

	scan := func(table, constraint string) (secret int, err error) {
		err = ls.ScanColumns(ctx, table, constraint, []string{"Cpus", "ClaimId"}, false, func(b *collections.Batch) bool {
			for i := 0; i < b.N; i++ {
				if strings.Contains(cellText(&b.Cols[1], i), privateSecret) {
					secret++
				}
			}
			return true
		})
		return secret, err
	}
	_, err = scan("hidden", "true")
	wantNotReadable(t, "LocalSession ScanColumns", err, "hidden")
	_, werr := c.QueryValues(ctx, "hidden", "true", []string{"Cpus"}, 0, false)
	wantNotReadable(t, "QueryValues", werr, "hidden")

	n, err := scan("dec", "true")
	if err != nil || n != 2000 {
		t.Fatalf("local scan of a Decrypt table: %d rows with the secret, err %v; want 2000", n, err)
	}
	n, err = scan("pub", "true")
	if err != nil || n != 0 {
		t.Fatalf("local scan without Decrypt: %d rows with the secret, err %v; want 0", n, err)
	}
	priv := `ClaimId == "` + privateSecret + `"`
	if _, err := scan("dec", priv); err != nil && !errors.Is(err, ErrLocalUnsupported) {
		t.Fatalf("private constraint on a Decrypt table refused locally: %v", err)
	}
	if _, err := scan("pub", priv); err == nil || !strings.Contains(err.Error(), "private") {
		t.Fatalf("private constraint without Decrypt: err = %v, want the private-attribute refusal", err)
	}
	// The framed path agrees on the values.
	wire := 0
	if err := c.QueryValuesStream(ctx, "dec", "true", []string{"ClaimId"}, 0, false, func(vb *ValueBatch) bool {
		for _, v := range vb.Column(0, nil) {
			if strings.Contains(v.String(), privateSecret) {
				wire++
			}
		}
		return true
	}); err != nil || wire != 2000 {
		t.Fatalf("framed read of a Decrypt table: %d rows with the secret, err %v; want 2000", wire, err)
	}
}

// TestTableAccessInventory: every opcode is classified for the access gate -- it reads a table
// (tableReadTargets), modifies one (tableModifyTarget, or gatedInHandler), or names none
// (namesNoTable). An opcode in none of them would reach a table without being gated.
func TestTableAccessInventory(t *testing.T) {
	fset := token.NewFileSet()
	proto, err := parser.ParseFile(fset, "proto.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var ops []string
	for _, d := range proto.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			if id, ok := vs.Type.(*ast.Ident); !ok || id.Name != "op" {
				continue
			}
			for _, n := range vs.Names {
				ops = append(ops, n.Name)
			}
		}
	}
	if len(ops) < 97 {
		t.Fatalf("found %d opcode constants in proto.go; the parse is missing some", len(ops))
	}

	gate, err := parser.ParseFile(fset, "table_access.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	cases := func(fn string) map[string]bool {
		out := map[string]bool{}
		for _, d := range gate.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Name.Name != fn {
				continue
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				if cc, ok := n.(*ast.CaseClause); ok {
					for _, e := range cc.List {
						if id, ok := e.(*ast.Ident); ok && strings.HasPrefix(id.Name, "op") {
							out[id.Name] = true
						}
					}
				}
				return true
			})
		}
		if len(out) == 0 {
			t.Fatalf("no cases found in %s", fn)
		}
		return out
	}
	reads, mods := cases("tableReadTargets"), cases("tableModifyTarget")
	handler, none := cases("gatedInHandler"), cases("namesNoTable")

	classified := 0
	for _, o := range ops {
		r, m, h, n := reads[o], mods[o], handler[o], none[o]
		if !r && !m && !h && !n {
			t.Errorf("%s is in no inventory: add it to tableReadTargets, tableModifyTarget, gatedInHandler or namesNoTable", o)
			continue
		}
		if n && (r || m || h) {
			t.Errorf("%s is listed as naming no table and as touching one", o)
		}
		classified++
	}
	// Every case label must be a real opcode, so a rename cannot leave a stale entry that hides a
	// missing one.
	known := map[string]bool{}
	for _, o := range ops {
		known[o] = true
	}
	for _, set := range []map[string]bool{reads, mods, handler, none} {
		for o := range set {
			if !known[o] {
				t.Errorf("inventory names %s, which is not an opcode", o)
			}
		}
	}
	if classified != len(ops) {
		t.Fatalf("classified %d of %d opcodes", classified, len(ops))
	}
}

// TestTableAccessRowWritesBypassTableWritable: under TableAccess a row write is decided by
// Insert/Update/Delete alone, so an owner's grant lets another session insert into a table
// TableWritable refuses -- while dropping or truncating it is still refused by TableWritable.
// Without TableAccess, TableWritable gates the row write as before.
func TestTableAccessRowWritesBypassTableWritable(t *testing.T) {
	f := newAccessFixture(t)
	owned := func(table string) bool { return table != "pub" && table != "pubhist" }
	f.rules.set("pub", TableAccess{Select: true, Insert: true})
	f.rules.set("pubhist", TableAccess{Select: true, Insert: true})
	granted := f.serve(t, ServeOptions{Administrator: true, TableAccess: f.rules.get, TableWritable: owned})
	ownerGated := f.serve(t, ServeOptions{Administrator: true, TableWritable: owned})
	ctx := context.Background()

	tx, err := granted.BeginTable(ctx, "pub")
	if err != nil {
		t.Fatal(err)
	}
	if xerr := tx.NewClassAd(ctx, "g", `K = "g"`); xerr != nil {
		t.Fatalf("granted insert into an owned table refused at arrival: %v", xerr)
	}
	if xerr := tx.Commit(ctx); xerr != nil {
		t.Fatalf("granted insert into an owned table refused at commit: %v", xerr)
	}
	if _, ok := f.attr(t, "pub", "g", "K"); !ok {
		t.Fatal("granted insert did not land")
	}
	if xerr := granted.ArchiveAppend(ctx, "pubhist", `K = "g"`); xerr != nil {
		t.Fatalf("granted ArchiveAppend into an owned archive: %v", xerr)
	}
	// The grant is Insert only: an update is still refused, by TableAccess.
	tx, err = granted.BeginTable(ctx, "pub")
	if err != nil {
		t.Fatal(err)
	}
	if xerr := tx.SetAttribute(ctx, "a", "N", "9"); xerr != nil {
		t.Fatal(xerr)
	}
	wantTableReadOnly(t, "granted-insert session updating", tx.Commit(ctx), "pub")

	// Definition and data removal stay the owner's.
	wantTableReadOnly(t, "DropTable of an owned table", granted.DropTable(ctx, "pub"), "pub")
	_, err = granted.TruncateTable(ctx, "pub")
	wantTableReadOnly(t, "truncate of an owned table", err, "pub")
	if _, xerr := granted.ArchiveRotate(ctx, "pubhist"); !errors.Is(xerr, ErrTableReadOnly) {
		t.Fatalf("ArchiveRotate of an owned archive: xerr = %v, want ErrTableReadOnly", xerr)
	}

	// Without TableAccess, TableWritable decides the row write, as before.
	tx, err = ownerGated.BeginTable(ctx, "pub")
	if err != nil {
		t.Fatal(err)
	}
	wantTableReadOnly(t, "insert with no TableAccess", tx.NewClassAd(ctx, "h", `K = "h"`), "pub")
}

// TestWatchTableClosesOnServerError: when the server ends a watch with an error frame (here,
// access to its table changed), WatchTable's channel closes rather than staying open forever.
func TestWatchTableClosesOnServerError(t *testing.T) {
	f := newAccessFixture(t)
	c := f.serve(t, ServeOptions{TableAccess: f.rules.get})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	head, err := c.WatchHead(ctx, "pub")
	if err != nil {
		t.Fatal(err)
	}
	events, stop, err := c.WatchTable(ctx, "pub", head)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	d, _ := f.cat.Table("pub")
	write := func(key string) {
		tx := d.Begin()
		tx.NewClassAd(key, mustAd(t, `K = "`+key+`"`))
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	write("w1")
	seen := 0
	for seen == 0 {
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatal("closed before the first event")
			}
			if ev.Key == "w1" {
				seen++
			}
		case <-ctx.Done():
			t.Fatal("no first event")
		}
	}
	f.rules.set("pub", fullTableAccess)
	write("w2")
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				return
			}
			if ev.Key == "w2" {
				t.Fatal("w2 delivered after the table's access changed")
			}
		case <-ctx.Done():
			t.Fatal("the channel did not close after the server ended the watch")
		}
	}
}
