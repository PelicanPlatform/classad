package dbrpc

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/PelicanPlatform/classad/db"
)

// TestTxnUsedOnlyOnItsConnection: a transaction id is meaningful only on the connection that
// began it. Another connection naming it -- to read through it, write into it, commit it or
// abort it -- is told there is no such transaction, and the owner's transaction is untouched.
func TestTxnUsedOnlyOnItsConnection(t *testing.T) {
	cat, err := db.OpenCatalog(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = cat.CreateTable("t"); err != nil {
		t.Fatal(err)
	}
	s := NewServerCatalog(cat)
	t.Cleanup(func() { s.Close(); cat.Close() })
	open := func() *Client {
		cconn, sconn := netPipe()
		go func() { _ = s.ServeConnOpts(sconn, ServeOptions{}) }()
		c := NewClient(cconn, WithPeerSessionAttrs(ServerSessionAttrs()))
		t.Cleanup(func() { c.Close() })
		return c
	}
	ctx := context.Background()
	owner, other := open(), open()

	tx, err := owner.BeginTable(ctx, "t")
	if err != nil {
		t.Fatal(err)
	}
	if err = tx.NewClassAd(ctx, "k", "A = 1"); err != nil {
		t.Fatal(err)
	}
	borrowed := &Tx{c: other, id: tx.id}
	noSuch := func(what string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "no such transaction") {
			t.Errorf("%s through another connection's transaction: err = %v, want no such transaction", what, err)
		}
	}
	_, _, err = borrowed.LookupClassAd(ctx, "k")
	noSuch("LookupClassAd", err)
	_, err = borrowed.Query(ctx, "true", 0)
	noSuch("Query", err)
	noSuch("NewClassAd", borrowed.NewClassAd(ctx, "intruder", "B = 2"))
	noSuch("SetAttribute", borrowed.SetAttribute(ctx, "k", "A", "3"))
	noSuch("Commit", borrowed.Commit(ctx))
	if err := borrowed.Abort(ctx); err != nil {
		t.Fatalf("Abort of an unknown id: %v", err)
	}

	// The owner's transaction is intact: its write is there, nothing else was added, and it
	// commits.
	if text, ok, err := tx.LookupClassAd(ctx, "k"); err != nil || !ok || !strings.Contains(text, "A = 1") {
		t.Fatalf("owner's read after the other connection's attempts: %q %v %v", text, ok, err)
	}
	if _, ok, _ := tx.LookupClassAd(ctx, "intruder"); ok {
		t.Fatal("another connection wrote into the transaction")
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("owner's commit after the other connection's Abort: %v", err)
	}
	d, _ := cat.Table("t")
	if _, ok := d.LookupClassAd("k"); !ok {
		t.Fatal("the owner's write did not land")
	}
}

// TestTxnIDsAreNotSequential: ids are drawn at random, so one says nothing about the next.
func TestTxnIDsAreNotSequential(t *testing.T) {
	cat, err := db.OpenCatalog("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = cat.CreateTable("t"); err != nil {
		t.Fatal(err)
	}
	s := NewServerCatalog(cat)
	t.Cleanup(func() { s.Close(); cat.Close() })
	cconn, sconn := netPipe()
	go func() { _ = s.ServeConnOpts(sconn, ServeOptions{}) }()
	c := NewClient(cconn, WithPeerSessionAttrs(ServerSessionAttrs()))
	t.Cleanup(func() { c.Close() })
	ctx := context.Background()
	var prev uint64
	sequential := 0
	for i := 0; i < 8; i++ {
		tx, err := c.BeginTable(ctx, "t")
		if err != nil {
			t.Fatal(err)
		}
		if tx.id == 0 {
			t.Fatal("transaction id 0")
		}
		if i > 0 && tx.id == prev+1 {
			sequential++
		}
		prev = tx.id
		_ = tx.Abort(ctx)
	}
	if sequential == 7 {
		t.Fatal("transaction ids are sequential")
	}
}

// TestTableAccessGateFailsClosed: under TableAccess the gate refuses a request it cannot decide
// -- an op through a transaction id this connection does not hold, or a read or write whose
// frame is too short to name its table -- instead of passing it through with nothing decided.
func TestTableAccessGateFailsClosed(t *testing.T) {
	f := newAccessFixture(t)
	sc := &serverConn{s: f.s, opts: ServeOptions{TableAccess: f.rules.get}, connState: &connState{txns: map[uint64]struct{}{}}}
	cases := []struct {
		name  string
		frame []byte
		want  string
	}{
		{"LookupAd naming an unknown transaction", putStr(putU64(req(1, opLookupAd), 4242), "k"), "no such transaction"},
		{"TxnQuery naming an unknown transaction", putStr(putI32(putU64(req(1, opTxnQuery), 4242), 0), "true"), "no such transaction"},
		{"NewAd naming an unknown transaction", putStr(putStr(putU64(req(1, opNewAd), 4242), "k"), "A = 1"), "no such transaction"},
		{"DestroyAd naming an unknown transaction", putStr(putU64(req(1, opDestroyAd), 4242), "k"), "no such transaction"},
		{"LookupAd with no transaction id", req(1, opLookupAd), "bad request"},
		{"Query naming no table", req(1, opQuery), "bad request"},
		{"MatchTables naming one table", putStr(req(1, opMatchTables), "pub"), "bad request"},
		{"DeleteWhere naming no table", req(1, opDeleteWhere), "bad request"},
		{"SetPrimaryKey naming no table", req(1, opSetPrimaryKey), "bad request"},
		{"ArchiveAppend naming no table", req(1, opArchiveAppend), "bad request"},
	}
	for _, c := range cases {
		_, o, body, ok := reqHeader(c.frame)
		if !ok {
			t.Fatalf("%s: frame does not parse", c.name)
		}
		var got []byte
		g, admitted := sc.gateAccess(1, o, body, func(b []byte) { got = b })
		g.release()
		if admitted {
			t.Errorf("%s: admitted, want refused", c.name)
			continue
		}
		_, status, rb, _ := respHeader(got)
		msg := "bad request"
		if status == stErr {
			msg = rb.str()
		}
		if !strings.Contains(msg, c.want) {
			t.Errorf("%s: refusal %q, want %q", c.name, msg, c.want)
		}
	}
}

// TestTxnHandlerRedecidesAccess: an op through a transaction is decided again by its handler,
// on the transaction it looked up, so a decision that changes after the gate admitted the op
// still applies to it.
func TestTxnHandlerRedecidesAccess(t *testing.T) {
	f := newAccessFixture(t)
	var calls, allow atomic.Int64
	allow.Store(1 << 30)
	access := func(table string) TableAccess {
		if calls.Add(1) > allow.Load() {
			return TableAccess{}
		}
		return fullTableAccess
	}
	c := f.serve(t, ServeOptions{TableAccess: access})
	ctx := context.Background()
	tx, err := c.BeginTable(ctx, "pub")
	if err != nil {
		t.Fatal(err)
	}
	// The gate decides once; everything after that sees no privilege at all.
	allow.Store(calls.Load() + 1)
	_, _, err = tx.LookupClassAd(ctx, "a")
	wantNotReadable(t, "LookupClassAd re-decided in its handler", err, "pub")

	allow.Store(1 << 30)
	tx2, err := c.BeginTable(ctx, "pub")
	if err != nil {
		t.Fatal(err)
	}
	allow.Store(calls.Load() + 1)
	if err := tx2.NewClassAd(ctx, "z", "A = 1"); !errors.Is(err, ErrTableReadOnly) {
		t.Fatalf("NewClassAd re-decided in its handler: err = %v, want ErrTableReadOnly", err)
	}
}
