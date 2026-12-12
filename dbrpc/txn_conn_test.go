package dbrpc

import (
	"context"
	"strings"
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
	if _, err := cat.CreateTable("t"); err != nil {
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
	if err := tx.NewClassAd(ctx, "k", "A = 1"); err != nil {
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
	if _, err := cat.CreateTable("t"); err != nil {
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
