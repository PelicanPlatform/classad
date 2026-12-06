package db

import (
	"bufio"
	"bytes"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/ast"
	"github.com/PelicanPlatform/classad/classad"
)

// snapshotRoundTrip snapshots ads (by key) out of one store and restores them into another,
// returning the restored ads.
func snapshotRoundTrip(t *testing.T, ads map[string]*classad.ClassAd) map[string]*classad.ClassAd {
	t.Helper()
	src, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	tx := src.Begin()
	for k, ad := range ads {
		tx.NewClassAd(k, ad)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err = src.Snapshot(&buf); err != nil {
		t.Fatal(err)
	}
	dst, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if err = dst.Restore(&buf); err != nil {
		t.Fatalf("restore: %v", err)
	}
	out := map[string]*classad.ClassAd{}
	for k := range ads {
		ad, ok := dst.LookupClassAd(k)
		if !ok {
			t.Fatalf("ad %q missing after restore", k)
		}
		out[k] = ad
	}
	return out
}

// requireSameAd requires got to hold exactly want's attributes, each the same expression -- every
// string literal byte for byte.
func requireSameAd(t *testing.T, key string, want, got *classad.ClassAd) {
	t.Helper()
	wa, ga := want.AST().Attributes, got.AST().Attributes
	if len(wa) != len(ga) {
		t.Fatalf("ad %q: %d attributes restored, want %d\nwant %s\ngot  %s", key, len(ga), len(wa),
			want.StringWithPrivate(), got.StringWithPrivate())
	}
	for i := range wa {
		if wa[i].Name != ga[i].Name || !sameExpr(wa[i].Value, ga[i].Value) {
			t.Fatalf("ad %q attribute %q: restored %s, want %s", key, wa[i].Name, ga[i].Value, wa[i].Value)
		}
	}
}

// sameExpr compares two expressions by their rendering, after first comparing every string literal
// exactly: a rendering that escapes two different strings alike cannot hide a difference.
func sameExpr(a, b ast.Expr) bool {
	var sa, sb []string
	collectStrings(a, &sa)
	collectStrings(b, &sb)
	if len(sa) != len(sb) {
		return false
	}
	for i := range sa {
		if sa[i] != sb[i] {
			return false
		}
	}
	return a.String() == b.String()
}

func collectStrings(e ast.Expr, out *[]string) {
	switch v := e.(type) {
	case *ast.StringLiteral:
		*out = append(*out, v.Value)
	case *ast.ListLiteral:
		for _, el := range v.Elements {
			collectStrings(el, out)
		}
	case *ast.RecordLiteral:
		collectStrings(v.ClassAd, out)
	case *ast.ClassAd:
		for _, a := range v.Attributes {
			collectStrings(a.Value, out)
		}
	case *ast.FunctionCall:
		for _, a := range v.Args {
			collectStrings(a, out)
		}
	case *ast.BinaryOp:
		collectStrings(v.Left, out)
		collectStrings(v.Right, out)
	case *ast.ParenExpr:
		collectStrings(v.Inner, out)
	}
}

// snapshotHardStrings are values old-ClassAd text cannot carry, or carries only with care.
var snapshotHardStrings = []string{
	"CREATE SCHEDULE nightly\nEVERY 1d\nAS INSERT INTO daily SELECT Owner, COUNT(*) AS Jobs\n  FROM history WHERE Owner = \"alice\"\n",
	"a\nb", "a\r\nb", "a\rb", "\n", "\nX = 1\n", "trailing\n", "\tlead\ttab",
	"quote\"inside", "\"", "q\"\nr", "back\\slash", "back\\", "\\", "\\\"", "x\\ny",
	"nul\x00byte", "bad\xff\xfeutf8", "/* not a comment", "// nor this", "# nor this",
	"semi;colon", "=", "]", "[", "' single", "é世\U0001F600",
	strings.Repeat("long\n", 20000),
}

// TestSnapshotRoundTripsHardValues: every value the store holds comes back from a snapshot as it
// was -- strings holding newlines, carriage returns, tabs, quotes, backslashes, NUL and bytes that
// are not UTF-8, long ones, and the same inside lists, nested ads and expressions.
func TestSnapshotRoundTripsHardValues(t *testing.T) {
	ads := map[string]*classad.ClassAd{}
	for i, s := range snapshotHardStrings {
		ad := classad.New()
		ad.InsertAttrString("Statement", s)
		ad.InsertAttr("After", int64(i))
		ad.Insert("List", &ast.ListLiteral{Elements: []ast.Expr{
			&ast.StringLiteral{Value: s}, &ast.IntegerLiteral{Value: 1}, &ast.StringLiteral{Value: s + s},
		}})
		inner := &ast.ClassAd{Attributes: []*ast.AttributeAssignment{
			{Name: "S", Value: &ast.StringLiteral{Value: s}},
			{Name: "L", Value: &ast.ListLiteral{Elements: []ast.Expr{&ast.StringLiteral{Value: s}}}},
		}}
		ad.Insert("Nested", &ast.RecordLiteral{ClassAd: inner})
		ad.Insert("Expr", &ast.BinaryOp{Op: "==", Left: ast.NewAttributeReference("Statement", ast.NoScope),
			Right: &ast.FunctionCall{Name: "strcat", Args: []ast.Expr{&ast.StringLiteral{Value: s}, &ast.StringLiteral{Value: "!"}}}})
		ads[fmt.Sprintf("k%d", i)] = ad
	}
	got := snapshotRoundTrip(t, ads)
	for k, want := range ads {
		requireSameAd(t, k, want, got[k])
	}
}

// TestSnapshotRoundTripsRandomValues: the property over random strings drawn from the bytes old-ClassAd
// text treats specially.
func TestSnapshotRoundTripsRandomValues(t *testing.T) {
	rng := rand.New(rand.NewPCG(7, 11))
	const alphabet = "ab=;\n\r\t\"'\\/*#[] \x00\xff"
	ads := map[string]*classad.ClassAd{}
	for i := 0; i < 600; i++ {
		b := make([]byte, rng.IntN(40))
		for j := range b {
			b[j] = alphabet[rng.IntN(len(alphabet))]
		}
		ad := classad.New()
		ad.InsertAttrString("S", string(b))
		ad.Insert("L", &ast.ListLiteral{Elements: []ast.Expr{&ast.StringLiteral{Value: string(b)}}})
		ad.InsertAttr("Z", 1)
		ads[fmt.Sprintf("r%d", i)] = ad
	}
	got := snapshotRoundTrip(t, ads)
	for k, want := range ads {
		requireSameAd(t, k, want, got[k])
	}
}

// FuzzSnapshotRoundTrip: any string, as an attribute value, survives a snapshot.
func FuzzSnapshotRoundTrip(f *testing.F) {
	for _, s := range snapshotHardStrings[:len(snapshotHardStrings)-1] {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		ad := classad.New()
		ad.InsertAttrString("S", s)
		ad.Insert("L", &ast.ListLiteral{Elements: []ast.Expr{&ast.StringLiteral{Value: s}}})
		ad.InsertAttr("Z", 1)
		got := snapshotRoundTrip(t, map[string]*classad.ClassAd{"k": ad})
		requireSameAd(t, "k", ad, got["k"])
	})
}

// TestCatalogSnapshotRestoresMultiLineStatement: the case that made a catalog backup unrestorable --
// a schedules row whose Statement is a multi-line body with an assignment on a later line.
func TestCatalogSnapshotRestoresMultiLineStatement(t *testing.T) {
	src, err := OpenCatalog("")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	tbl, err := src.CreateTable("schedules")
	if err != nil {
		t.Fatal(err)
	}
	stmt := snapshotHardStrings[0]
	ad := classad.New()
	ad.InsertAttrString("Name", "nightly")
	ad.InsertAttrString("Statement", stmt)
	if err = tbl.Put("nightly", ad); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err = src.Snapshot(&buf); err != nil {
		t.Fatal(err)
	}
	dst, err := OpenCatalog("")
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if err = dst.Restore(&buf); err != nil {
		t.Fatalf("catalog restore: %v", err)
	}
	got, ok := dst.Table("schedules")
	if !ok {
		t.Fatal("no schedules table after restore")
	}
	r, ok := got.LookupClassAd("nightly")
	if !ok {
		t.Fatal("no schedules row after restore")
	}
	if s, _ := r.EvaluateAttrString("Statement"); s != stmt {
		t.Errorf("Statement restored as %q, want %q", s, stmt)
	}
}

// v1Snapshot writes ads into a version-1 snapshot, as a build before version 2 wrote it.
func v1Snapshot(t *testing.T, ads map[string]*classad.ClassAd) []byte {
	t.Helper()
	src, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	tx := src.Begin()
	for k, ad := range ads {
		tx.NewClassAd(k, ad)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	bw := bufio.NewWriter(&buf)
	if _, err = src.snapshotToVersion(bw, 1); err != nil {
		t.Fatal(err)
	}
	if err = bw.Flush(); err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(buf.Bytes(), snapMagicV1) {
		t.Fatal("not a version-1 snapshot")
	}
	return buf.Bytes()
}

// TestSnapshotV1Restores: a snapshot an older build wrote restores, including the strings its
// old-ClassAd text could not delimit by line -- a newline, a carriage return before one, a later
// line holding an assignment -- in lists and nested ads too, and an attribute whose whole value is
// a string ending in a backslash.
func TestSnapshotV1Restores(t *testing.T) {
	var vals []string
	for _, s := range snapshotHardStrings {
		if !strings.Contains(s, "\"\n") { // see TestSnapshotV1Unreadable
			vals = append(vals, s)
		}
	}
	vals = append(vals, "plain", "")
	ads := map[string]*classad.ClassAd{}
	for i, s := range vals {
		ad := classad.New()
		ad.InsertAttrString("Statement", s)
		ad.InsertAttr("After", int64(i))
		ads[fmt.Sprintf("k%d", i)] = ad
		if strings.HasSuffix(s, "\\") {
			continue // only as a whole value; see TestSnapshotV1Unreadable
		}
		ad.Insert("List", &ast.ListLiteral{Elements: []ast.Expr{&ast.StringLiteral{Value: s}, &ast.IntegerLiteral{Value: 2}}})
		ad.Insert("Nested", &ast.RecordLiteral{ClassAd: &ast.ClassAd{Attributes: []*ast.AttributeAssignment{
			{Name: "S", Value: &ast.StringLiteral{Value: s}},
		}}})
	}
	snap := v1Snapshot(t, ads)
	dst, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if err = dst.Restore(bytes.NewReader(snap)); err != nil {
		t.Fatalf("restoring a version-1 snapshot: %v", err)
	}
	for k, want := range ads {
		got, ok := dst.LookupClassAd(k)
		if !ok {
			t.Fatalf("ad %q missing", k)
		}
		requireSameAd(t, k, want, got)
	}
}

// TestSnapshotV1Unreadable: what version 1 could not write unambiguously -- a double quote followed
// by a newline, which old-ClassAd text reads as a string ending in a backslash, and a string ending
// in a backslash inside a list, whose closing quote reads as escaped -- fails the restore, naming
// the ad, rather than restoring something else.
func TestSnapshotV1Unreadable(t *testing.T) {
	quoteNewline := classad.New()
	quoteNewline.InsertAttrString("S", "q\"\nr")
	quoteNewline.InsertAttr("Z", 1)
	listBackslash := classad.New()
	listBackslash.Insert("L", &ast.ListLiteral{Elements: []ast.Expr{&ast.StringLiteral{Value: "back\\"}, &ast.IntegerLiteral{Value: 2}}})
	listBackslash.InsertAttrString("S", "x\ny")
	for name, ad := range map[string]*classad.ClassAd{"quote-newline": quoteNewline, "list-backslash": listBackslash} {
		t.Run(name, func(t *testing.T) {
			snap := v1Snapshot(t, map[string]*classad.ClassAd{"bad": ad})
			dst, err := Open("")
			if err != nil {
				t.Fatal(err)
			}
			defer dst.Close()
			err = dst.Restore(bytes.NewReader(snap))
			if err == nil {
				got, _ := dst.LookupClassAd("bad")
				t.Fatalf("restored an ambiguous version-1 ad as %v", got)
			}
			if !strings.Contains(err.Error(), `"bad"`) {
				t.Errorf("the refusal %q does not name the ad", err)
			}
		})
	}
}

// FuzzSnapshotV1NeverRestoresWrong: a version-1 snapshot of any string either restores it exactly
// or fails -- it never restores a different value.
func FuzzSnapshotV1NeverRestoresWrong(f *testing.F) {
	for _, s := range snapshotHardStrings[:len(snapshotHardStrings)-1] {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		ad := classad.New()
		ad.InsertAttrString("S", s)
		ad.Insert("L", &ast.ListLiteral{Elements: []ast.Expr{&ast.StringLiteral{Value: s}}})
		ad.InsertAttr("Z", 1)
		snap := v1Snapshot(t, map[string]*classad.ClassAd{"k": ad})
		dst, err := Open("")
		if err != nil {
			t.Fatal(err)
		}
		defer dst.Close()
		if dst.Restore(bytes.NewReader(snap)) != nil {
			return
		}
		got, ok := dst.LookupClassAd("k")
		if !ok {
			t.Fatal("restore succeeded without the ad")
		}
		requireSameAd(t, "k", ad, got)
	})
}
