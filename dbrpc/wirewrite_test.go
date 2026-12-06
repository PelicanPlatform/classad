package dbrpc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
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
		if f != FeatWireWrites && f != FeatArchiveAppendWire {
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
	if c.Supports(FeatWireWrites) != SupportNo || c.Supports(FeatArchiveAppendWire) != SupportNo {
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
	if werr := c.wireWriteStatus(FeatWireWrites, status, body); !errors.As(werr, &se) {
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

// TestWireWritesReachTheProposeHook: a wire-form write recorded for a propose hook that applies wire
// records carries its record, which reads back as exactly the ad written, beside the old-ClassAd text.
func TestWireWritesReachTheProposeHook(t *testing.T) {
	d, err := db.Open("")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	s := NewServer(d)
	var got []WriteOp
	s.SetProposeHookWire(func(_ string, ops []WriteOp) error { got = append(got, ops...); return nil })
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

// TestWireWritesValidateAttributeNames: a wire-form write is refused when a top-level attribute
// name is one old-ClassAd text cannot write and read back as itself -- empty, holding a control
// character, an '=', a comment marker or surrounding space -- and a batch rejects that ad alone.
// Names old-ClassAd text does carry are stored, and the stored ad reads back from its text.
func TestWireWritesValidateAttributeNames(t *testing.T) {
	ctx := context.Background()
	c, jobs, arch, _ := wireCatalogPair(t, ServeOptions{IncludePrivate: true})
	named := func(name string) *classad.ClassAd {
		return classad.FromAST(&ast.ClassAd{Attributes: []*ast.AttributeAssignment{
			{Name: name, Value: &ast.IntegerLiteral{Value: 7}},
			{Name: "Z", Value: &ast.IntegerLiteral{Value: 1}},
		}})
	}
	refused := []string{"", "a\x00b", "x\ny", "a\rb", "tab\there", "a=b", "# x", "// x", "/* x */", " lead", "trail "}
	tx, err := c.BeginTable(ctx, "jobs")
	if err != nil {
		t.Fatal(err)
	}
	var batch []AdWire
	for i, name := range refused {
		var se *ServerError
		if err = tx.NewClassAdWire(ctx, fmt.Sprintf("r%d", i), named(name)); !errors.As(err, &se) {
			t.Errorf("NewClassAdWire with name %q: err = %v, want a refusal", name, err)
		}
		if err = c.ArchiveAppendWire(ctx, "history", named(name)); !errors.As(err, &se) {
			t.Errorf("ArchiveAppendWire with name %q: err = %v, want a refusal", name, err)
		}
		batch = append(batch, AdWire{Key: fmt.Sprintf("b%d", i), Ad: named(name)})
	}
	accepted := []string{"Owner", "my", "TARGET", "a.b", "user:condor_tail_X", "a b", "_x9"}
	for i, name := range accepted {
		batch = append(batch, AdWire{Key: fmt.Sprintf("ok%d", i), Ad: named(name)})
	}
	rej, err := tx.NewClassAdBatchWire(ctx, batch)
	if err != nil {
		t.Fatal(err)
	}
	if len(rej) != len(refused) {
		t.Errorf("batch rejected %d ads, want %d: %+v", len(rej), len(refused), rej)
	}
	for i, r := range rej {
		if r.Index != i {
			t.Errorf("batch reject %d is index %d, want %d", i, r.Index, i)
		}
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for i := range refused {
		if _, ok := jobs.LookupClassAd(fmt.Sprintf("b%d", i)); ok {
			t.Errorf("an ad with name %q was stored", refused[i])
		}
	}
	for i, name := range accepted {
		got, ok := jobs.LookupClassAd(fmt.Sprintf("ok%d", i))
		if !ok {
			t.Fatalf("an ad with name %q was not stored", name)
		}
		back, perr := classad.ParseOld(got.MarshalOldWithPrivate())
		if perr != nil {
			t.Fatalf("name %q: the stored ad's text does not parse: %v", name, perr)
		}
		requireSameWireAd(t, "name "+name, got, back)
	}
	seq, err := arch.Query("true")
	if err != nil {
		t.Fatal(err)
	}
	for range seq {
		t.Fatal("an archive record with a refused name was appended")
	}
}

// TestWireNewAdsNeedAWireProposeHook: with a propose hook that replicates only old-ClassAd text, the
// server neither advertises nor accepts the wire-form NewClassAd writes -- nothing reaches the hook
// -- while the wire-form archive append, which no hook carries, stays. A hook set with
// SetProposeHookWire takes them.
func TestWireNewAdsNeedAWireProposeHook(t *testing.T) {
	d, err := db.Open("")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	s := NewServer(d)
	var proposed []WriteOp
	s.SetProposeHook(func(_ string, ops []WriteOp) error { proposed = append(proposed, ops...); return nil })
	attrs := s.SessionAttrs()
	feats := attrs[SessionAttrFeatures]
	if strings.Contains(","+feats+",", ","+string(FeatWireWrites)+",") {
		t.Errorf("a server with a text-only propose hook advertises %q: %s", FeatWireWrites, feats)
	}
	if !strings.Contains(","+feats+",", ","+string(FeatArchiveAppendWire)+",") {
		t.Errorf("a server with a propose hook stopped advertising %q: %s", FeatArchiveAppendWire, feats)
	}
	cconn, sconn := netPipe()
	go func() { _ = s.ServeConn(sconn) }()
	c := NewClient(cconn) // advertises nothing, so the client asks
	defer func() { c.Close(); s.Close() }()
	ctx := context.Background()
	ad := wireHardAd(0, "line1\nX = 5")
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
	if len(proposed) != 0 {
		t.Errorf("the text-only hook was given %d wire-form writes", len(proposed))
	}

	s.SetProposeHookWire(func(_ string, ops []WriteOp) error { proposed = append(proposed, ops...); return nil })
	if feats := s.SessionAttrs()[SessionAttrFeatures]; !strings.Contains(","+feats+",", ","+string(FeatWireWrites)+",") {
		t.Errorf("a server with a wire propose hook does not advertise %q: %s", FeatWireWrites, feats)
	}
	if tx, err = c.Begin(ctx); err != nil {
		t.Fatal(err)
	}
	if err = tx.NewClassAdWire(ctx, "1", ad); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if len(proposed) != 1 || len(proposed[0].Wire) == 0 {
		t.Errorf("the wire hook was given %+v", proposed)
	}
}

// TestWireWriteBadRequestFromASupportingServer: a malformed request to a server that advertised the
// op is reported as the bad request it is, not as the op being unsupported.
func TestWireWriteBadRequestFromASupportingServer(t *testing.T) {
	c, cleanup := testPair(t)
	defer cleanup()
	WithPeerSessionAttrs(sessionAttrsFor(serverFeatures))(c)
	if c.Supports(FeatArchiveAppendWire) != SupportYes {
		t.Fatal("the client does not read the advertisement as a yes; the test proves nothing")
	}
	status, body, err := c.callCtx(context.Background(), func(id uint64) []byte {
		return putStr(req(id, opArchiveAppendWire), "history") // the record is missing
	})
	if err != nil {
		t.Fatal(err)
	}
	if werr := c.wireWriteStatus(FeatArchiveAppendWire, status, body); !errors.Is(werr, ErrBadRequest) || errors.Is(werr, ErrWireWritesUnsupported) {
		t.Errorf("a truncated frame: err = %v, want ErrBadRequest", werr)
	}
}
