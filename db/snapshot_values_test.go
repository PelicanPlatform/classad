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

// v1Alphabet is the bytes old-ClassAd text treats specially, newlines weighted.
const v1Alphabet = "\"\\'\n\n= ;+[]{},abX1 \r"

func v1RandString(r *rand.Rand) string {
	b := make([]byte, r.IntN(8))
	for i := range b {
		b[i] = v1Alphabet[r.IntN(len(v1Alphabet))]
	}
	return string(b)
}

// v1RandExpr builds a random expression over hard strings: literals, lists, nested ads, calls and
// comparisons, up to three deep.
func v1RandExpr(r *rand.Rand, depth int) ast.Expr {
	k := r.IntN(6)
	if depth > 2 {
		k = 0
	}
	switch k {
	case 0, 1:
		return &ast.StringLiteral{Value: v1RandString(r)}
	case 2:
		l := &ast.ListLiteral{}
		for n := r.IntN(3) + 1; n > 0; n-- {
			l.Elements = append(l.Elements, v1RandExpr(r, depth+1))
		}
		return l
	case 3:
		return &ast.RecordLiteral{ClassAd: &ast.ClassAd{Attributes: []*ast.AttributeAssignment{
			{Name: "N", Value: v1RandExpr(r, depth+1)}}}}
	case 4:
		return &ast.FunctionCall{Name: "strcat", Args: []ast.Expr{v1RandExpr(r, depth+1), v1RandExpr(r, depth+1)}}
	default:
		return &ast.BinaryOp{Op: "==", Left: ast.NewAttributeReference("Q", ast.NoScope),
			Right: &ast.ParenExpr{Inner: v1RandExpr(r, depth+1)}}
	}
}

// v1RandAd is an ad of one to four attributes of v1RandExpr.
func v1RandAd(r *rand.Rand) *classad.ClassAd {
	ad := classad.New()
	for i := r.IntN(4) + 1; i > 0; i-- {
		ad.Insert(fmt.Sprintf("A%d", i), v1RandExpr(r, 0))
	}
	return ad
}

// requireV1ExactOrError requires reading ad's version-1 text to give back exactly ad, or an error.
func requireV1ExactOrError(t *testing.T, ad *classad.ClassAd) {
	t.Helper()
	text := ad.MarshalOldWithPrivate()
	got, err := parseSnapshotV1Ad(text)
	if err != nil {
		return
	}
	wa, ga := ad.AST().Attributes, got.AST().Attributes
	same := len(wa) == len(ga)
	for i := 0; same && i < len(wa); i++ {
		same = wa[i].Name == ga[i].Name && sameExpr(wa[i].Value, ga[i].Value)
	}
	if !same {
		t.Fatalf("version-1 text read as a different ad\ntext %q\nwant %s\ngot  %s", text, ad.StringWithPrivate(), got.StringWithPrivate())
	}
}

// TestSnapshotV1ExactOrError: reading a version-1 ad gives back exactly the ad written, or an error
// -- over random ads of several attributes holding lists, nested ads and expressions of hard strings.
func TestSnapshotV1ExactOrError(t *testing.T) {
	r := rand.New(rand.NewPCG(7, 9))
	for trial := 0; trial < 50000; trial++ {
		requireV1ExactOrError(t, v1RandAd(r))
	}
}

// TestSnapshotV1RefusesAmbiguousText: version-1 texts that two different ads would have written --
// one read an attribute at a time, one read whole by ParseOld -- are refused, not read as the other.
func TestSnapshotV1RefusesAmbiguousText(t *testing.T) {
	split := classad.New()
	split.InsertAttrString("A1", "x\"\ny")
	split.InsertAttrString("A2", "\"\nz")
	whole, err := classad.Parse(`[A = strcat("a\\", Q == " \nb", Q == "\",")]`)
	if err != nil {
		t.Fatal(err)
	}
	for name, ad := range map[string]*classad.ClassAd{"per-attribute": split, "whole": whole} {
		t.Run(name, func(t *testing.T) {
			text := ad.MarshalOldWithPrivate()
			if got, err := parseSnapshotV1Ad(text); err == nil {
				t.Fatalf("read %q as %s, want a refusal", text, got.StringWithPrivate())
			}
			snap := v1Snapshot(t, map[string]*classad.ClassAd{"bad": ad})
			dst, err := Open("")
			if err != nil {
				t.Fatal(err)
			}
			defer dst.Close()
			if err := dst.Restore(bytes.NewReader(snap)); err == nil || !strings.Contains(err.Error(), `"bad"`) {
				t.Errorf("restore = %v, want a refusal naming the ad", err)
			}
		})
	}
}

// TestSnapshotV1RestoresOrdinaryAds: the exactness check refuses nothing an ordinary ad's version-1
// text holds -- reals, negative numbers, scoped references, operators, nested lists and ads, quoted
// names, regexps and Windows paths with backslashes, NaN and infinities.
func TestSnapshotV1RestoresOrdinaryAds(t *testing.T) {
	for _, src := range []string{
		`[ClusterId = 12; ProcId = 0; Owner = "alice"; Args = "-c 'echo hi'"; RequestMemory = ifThenElse(MemoryUsage =!= undefined, MemoryUsage, 2048); Requirements = (TARGET.Arch == "X86_64") && (TARGET.Memory >= RequestMemory); Rank = 0.0; NiceUser = false; JobPrio = -5; ExitCode = undefined; Err = error; Regex = regexp("^\\d+$", Name); Path = "C:\\Program Files\\x"; Uni = "h\u00e9llo"]`,
		`[A = 0.1; B = 1e-300; C = 3.0; D = -2.5; F = 123456789012345; G = -9223372036854775807; H = 2.5E10; I = 1.0 / 3; N = real("NaN"); P = real("INF"); Z = -0.0]`,
		`[A = {1, "two", 3.0, {4, [X = 5]}}; B = [Inner = "x"; L = {undefined, error, true}]; C = B.Inner; D = A[1]; E = X ?: "dflt"; F = !Y; G = -(Z); H = X =?= Y; I = X is Y; K = MY.A + PARENT.B; L = strcat("/*", "*/"); M = "// x"; N = "# y"]`,
		`['odd name' = 2; Q = 'odd name' + 1; Bs = "back\\slash"; Qq = "q\"q"; Mix = "x\\\"y"; Tab = "a\tb"; Empty = ""]`,
	} {
		ad, err := classad.Parse(src)
		if err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		got, err := parseSnapshotV1Ad(ad.MarshalOldWithPrivate())
		if err != nil {
			t.Fatalf("refused an ordinary ad: %v\n%s", err, ad.MarshalOldWithPrivate())
		}
		requireSameAd(t, "ordinary", ad, got)
	}
	ad := classad.New()
	ad.InsertAttr("user:condor_tail_X", 1)
	if _, err := parseSnapshotV1Ad(ad.MarshalOldWithPrivate()); err != nil {
		t.Errorf("refused a verbatim name: %v", err)
	}
}

// FuzzSnapshotV1NeverRestoresWrong: a version-1 snapshot of any string, and of a random ad of
// several attributes built from a seed, either restores exactly or fails -- it never restores a
// different value.
func FuzzSnapshotV1NeverRestoresWrong(f *testing.F) {
	for i, s := range snapshotHardStrings[:len(snapshotHardStrings)-1] {
		f.Add(s, uint64(i))
	}
	f.Fuzz(func(t *testing.T, s string, seed uint64) {
		requireV1ExactOrError(t, v1RandAd(rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))))
		ad := classad.New()
		ad.InsertAttrString("S", s)
		ad.Insert("L", &ast.ListLiteral{Elements: []ast.Expr{&ast.StringLiteral{Value: s}}})
		ad.InsertAttr("Z", 1)
		requireV1ExactOrError(t, ad)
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
