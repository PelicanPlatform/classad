package dbrpc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/PelicanPlatform/classad/ast"
	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections/wire"
	"github.com/PelicanPlatform/classad/db"
)

// wireHardStrings are values old-ClassAd text cannot carry, or carries only with care.
var wireHardStrings = []string{
	"CREATE SCHEDULE nightly\nEVERY 1d\nAS SELECT * FROM history WHERE Owner = \"alice\"\n",
	"a\r\nb", "\tlead", "back\\", "q\"\nr", "/* not a comment", "nul\x00byte", "bad\xff\xfe",
}

// wireHardAd is an ad holding s as a value, in a list and in a nested ad.
func wireHardAd(i int, s string) *classad.ClassAd {
	ad := classad.New()
	ad.InsertAttr("Seq", int64(i))
	ad.InsertAttrString("Statement", s)
	ad.Insert("List", &ast.ListLiteral{Elements: []ast.Expr{&ast.StringLiteral{Value: s}, &ast.IntegerLiteral{Value: 1}}})
	ad.Insert("Nested", &ast.RecordLiteral{ClassAd: &ast.ClassAd{Attributes: []*ast.AttributeAssignment{
		{Name: "S", Value: &ast.StringLiteral{Value: s}}}}})
	return ad
}

// requireSameWireAd requires got to be exactly want: the same attributes, every string byte for byte.
func requireSameWireAd(t *testing.T, what string, want, got *classad.ClassAd) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s: no ad", what)
	}
	if !bytes.Equal(wire.EncodeInline(nil, want.AST()), wire.EncodeInline(nil, got.AST())) {
		t.Fatalf("%s: stored\n%s\nwant\n%s", what, got.StringWithPrivate(), want.StringWithPrivate())
	}
}

// wireCatalogPair serves a catalog holding a mutable table "jobs" and an archive "history".
func wireCatalogPair(t *testing.T, opts ServeOptions) (*Client, *db.DB, *db.ArchiveTable, *Server) {
	t.Helper()
	cat, err := db.OpenCatalog(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := cat.CreateTable("jobs")
	if err != nil {
		t.Fatal(err)
	}
	arch, err := cat.CreateArchiveTable("history", db.ArchiveConfig{})
	if err != nil {
		t.Fatal(err)
	}
	s := NewServerCatalog(cat)
	cconn, sconn := netPipe()
	go func() { _ = s.ServeConnOpts(sconn, opts) }()
	c := NewClient(cconn)
	t.Cleanup(func() { c.Close(); s.Close(); cat.Close() })
	return c, jobs, arch, s
}

// TestWireWritesCarryEveryValue: an ad written in wire form -- appended to an archive, created in a
// transaction, or created in a batch -- is stored exactly as the client held it, including strings
// old-ClassAd text cannot carry.
func TestWireWritesCarryEveryValue(t *testing.T) {
	c, jobs, arch, _ := wireCatalogPair(t, ServeOptions{IncludePrivate: true})
	ctx := context.Background()
	want := map[int64]*classad.ClassAd{}
	for i, s := range wireHardStrings {
		ad := wireHardAd(i, s)
		want[int64(i)] = ad
		if err := c.ArchiveAppendWire(ctx, "history", ad); err != nil {
			t.Fatalf("ArchiveAppendWire %q: %v", s, err)
		}
	}
	seq, err := arch.Query("true")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for got := range seq {
		i, _ := got.EvaluateAttrInt("Seq")
		requireSameWireAd(t, fmt.Sprintf("archive record %d", i), want[i], got)
		n++
	}
	if n != len(wireHardStrings) {
		t.Fatalf("archive holds %d records, want %d", n, len(wireHardStrings))
	}

	tx, err := c.BeginTable(ctx, "jobs")
	if err != nil {
		t.Fatal(err)
	}
	var batch []AdWire
	for i, s := range wireHardStrings {
		if i%2 == 0 {
			if err = tx.NewClassAdWire(ctx, fmt.Sprint(i), want[int64(i)]); err != nil {
				t.Fatalf("NewClassAdWire %q: %v", s, err)
			}
		} else {
			batch = append(batch, AdWire{Key: fmt.Sprint(i), Ad: want[int64(i)]})
		}
	}
	rej, err := tx.NewClassAdBatchWire(ctx, batch)
	if err != nil || len(rej) != 0 {
		t.Fatalf("NewClassAdBatchWire: rejects %v, err %v", rej, err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for i := range wireHardStrings {
		got, _ := jobs.LookupClassAd(fmt.Sprint(i))
		requireSameWireAd(t, fmt.Sprintf("job %d", i), want[int64(i)], got)
	}
}

// TestWireWritesRefusedByAnOlderServer: a server whose build predates the wire-form writes answers
// stBadReq, which every method reports as ErrWireWritesUnsupported; nothing is written.
func TestWireWritesRefusedByAnOlderServer(t *testing.T) {
	c, cleanup := testPairOps(t, func(o op) bool {
		return o != opArchiveAppendWire && o != opNewAdWire && o != opNewAdBatchWire
	})
	defer cleanup()
	checkWireWritesRefused(t, c)
}

// TestWireWritesRefusedWithoutTheFeature: a server that advertised its features without
// FeatWireWrites is refused before a round trip.
func TestWireWritesRefusedWithoutTheFeature(t *testing.T) {
	var feats []Feature
	for _, f := range serverFeatures {
		if f != FeatWireWrites {
			feats = append(feats, f)
		}
	}
	var mu sync.Mutex
	sent := false
	c, cleanup := testPairOps(t, func(o op) bool {
		if o == opArchiveAppendWire || o == opNewAdWire || o == opNewAdBatchWire {
			mu.Lock()
			sent = true
			mu.Unlock()
		}
		return true
	})
	defer cleanup()
	WithPeerSessionAttrs(sessionAttrsFor(feats))(c)
	if c.Supports(FeatWireWrites) != SupportNo {
		t.Fatal("the client does not read the advertisement as a no; the test proves nothing")
	}
	checkWireWritesRefused(t, c)
	mu.Lock()
	defer mu.Unlock()
	if sent {
		t.Error("a wire-form write was sent to a server that advertised it lacks them")
	}
}

func checkWireWritesRefused(t *testing.T, c *Client) {
	t.Helper()
	ctx := context.Background()
	ad := wireHardAd(0, "a\nb")
	if err := c.ArchiveAppendWire(ctx, "history", ad); !errors.Is(err, ErrWireWritesUnsupported) {
		t.Errorf("ArchiveAppendWire: err = %v, want ErrWireWritesUnsupported", err)
	}
	tx, err := c.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = tx.NewClassAdWire(ctx, "1", ad); !errors.Is(err, ErrWireWritesUnsupported) {
		t.Errorf("NewClassAdWire: err = %v, want ErrWireWritesUnsupported", err)
	}
	if _, err = tx.NewClassAdBatchWire(ctx, []AdWire{{Key: "2", Ad: ad}}); !errors.Is(err, ErrWireWritesUnsupported) {
		t.Errorf("NewClassAdBatchWire: err = %v, want ErrWireWritesUnsupported", err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if rows, err := c.Query(ctx, "true"); err != nil || len(rows) != 0 {
		t.Errorf("a refused wire-form write stored %d ads (err %v)", len(rows), err)
	}
}

// TestWireWritesChecks: the wire-form writes are refused where their text counterparts are -- a
// system key, a read-only connection, a table this connection may not write -- and a record that is
// not a readable wire ad is refused, rejected by index in a batch.
func TestWireWritesChecks(t *testing.T) {
	ctx := context.Background()
	ad := wireHardAd(0, "x\ny")

	c, jobs, _, _ := wireCatalogPair(t, ServeOptions{})
	tx, err := c.BeginTable(ctx, "jobs")
	if err != nil {
		t.Fatal(err)
	}
	if err = tx.NewClassAdWire(ctx, db.SystemKey("x"), ad); !errors.Is(err, ErrSystemKey) {
		t.Errorf("system key: err = %v, want ErrSystemKey", err)
	}
	// A record that is not a wire ad, sent as the client would send one.
	status, body, err := c.callCtx(ctx, func(id uint64) []byte {
		return putBytes(putStr(putU64(req(id, opNewAdWire), tx.id), "bad"), []byte("not a wire ad"))
	})
	if err != nil {
		t.Fatal(err)
	}
	var se *ServerError
	if werr := wireWriteStatus(status, body); !errors.As(werr, &se) {
		t.Errorf("a malformed record: err = %v, want a ServerError", werr)
	}
	status, body, err = c.callCtx(ctx, func(id uint64) []byte {
		b := putI32(putU64(req(id, opNewAdBatchWire), tx.id), 2)
		b = putBytes(putStr(b, "good"), encodeWireAd(ad))
		return putBytes(putStr(b, "bad"), []byte{0xff, 0x00})
	})
	if err != nil || status != stOK {
		t.Fatalf("batch: status %d, err %v", status, err)
	}
	if rej := parseAdBatchReply(body, 0, nil); len(rej) != 1 || rej[0].Index != 1 {
		t.Errorf("batch rejects = %+v, want index 1", rej)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := jobs.LookupClassAd("bad"); ok {
		t.Error("a malformed record was stored")
	}
	got, _ := jobs.LookupClassAd("good")
	requireSameWireAd(t, "the batch's good ad", ad, got)

	ro, _, _, _ := wireCatalogPair(t, ServeOptions{ReadOnly: true})
	if err = ro.ArchiveAppendWire(ctx, "history", ad); err == nil {
		t.Error("a read-only connection appended")
	}
	gated, _, _, _ := wireCatalogPair(t, ServeOptions{TableWritable: func(string) bool { return false }})
	if err = gated.ArchiveAppendWire(ctx, "history", ad); !errors.Is(err, ErrTableReadOnly) {
		t.Errorf("a gated archive: err = %v, want ErrTableReadOnly", err)
	}
	gtx, err := gated.BeginTable(ctx, "jobs")
	if err != nil {
		t.Fatal(err)
	}
	if err = gtx.NewClassAdWire(ctx, "1", ad); !errors.Is(err, ErrTableReadOnly) {
		t.Errorf("a gated table: err = %v, want ErrTableReadOnly", err)
	}
}

// TestWireWritesReachTheProposeHook: a wire-form write recorded for a propose hook carries its wire
// record, which reads back as exactly the ad written, beside the old-ClassAd text.
func TestWireWritesReachTheProposeHook(t *testing.T) {
	d, err := db.Open("")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	s := NewServer(d)
	var got []WriteOp
	s.SetProposeHook(func(_ string, ops []WriteOp) error { got = append(got, ops...); return nil })
	cconn, sconn := netPipe()
	go func() { _ = s.ServeConn(sconn) }()
	c := NewClient(cconn)
	defer func() { c.Close(); s.Close() }()
	ctx := context.Background()
	ad := wireHardAd(0, "a\nb")
	tx, err := c.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = tx.NewClassAdWire(ctx, "1", ad); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.NewClassAdBatchWire(ctx, []AdWire{{Key: "2", Ad: ad}}); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("the hook got %d ops, want 2", len(got))
	}
	for _, op := range got {
		if op.Kind != WriteNewClassAd || op.Value == "" || len(op.Wire) == 0 {
			t.Fatalf("op %+v: want a NewClassAd with text and wire", op)
		}
		a, err := wire.DecodeInline(op.Wire)
		if err != nil {
			t.Fatal(err)
		}
		requireSameWireAd(t, "the hook's wire record", ad, classad.FromAST(a))
	}
}
