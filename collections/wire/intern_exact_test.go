package wire

import (
	"bytes"
	"testing"

	"github.com/PelicanPlatform/classad/parser"
)

// An exact table gives each spelling its own id, so a name rewritten to an id and back is the
// name it was. A folding table respells every later casing as the first.
func TestInternTableExactKeepsSpelling(t *testing.T) {
	tt := NewInternTableExact()
	a, b := tt.Intern("Owner"), tt.Intern("OWNER")
	if a == b {
		t.Fatalf("Owner and OWNER share id %d in an exact table", a)
	}
	if again := tt.InternBytes([]byte("Owner")); again != a {
		t.Errorf("re-interning Owner gave %d, want %d", again, a)
	}
	if name, _ := tt.Name(b); name != "OWNER" {
		t.Errorf("id %d resolves to %q, want OWNER", b, name)
	}
	if _, ok := tt.LookupID("owner"); ok {
		t.Error("LookupID found owner, which was never interned in that spelling")
	}
	if f := NewInternTable(); f.Intern("Owner") != f.Intern("OWNER") {
		t.Error("the folding table stopped folding")
	}
}

// The row path a transport takes: inline -> interned against an exact table -> inline. The
// result decodes to the same ad, spelled the same, with names in expressions and nested records
// included -- and the hot-header-free transcode writes what the general one writes.
func TestInternedRoundTripThroughExactTable(t *testing.T) {
	src := `[ Owner = "u"; OWNER = "v"; MemoryUsage = (ResidentSetSize_RAW + 1023) / 1024;
		Req = TARGET.Memory >= requestmemory && member("x", Groups); RequestMemory = 2048;
		Nested = [ Inner = owner; Deep = [ X = 1 ] ]; L = { Owner, strcat("a", Owner) } ]`
	ad, err := parser.ParseClassAd(src)
	if err != nil {
		t.Fatal(err)
	}
	inline := EncodeInline(nil, ad)
	tt := NewInternTableExact()
	interned, ok := AppendInternedFromInline(nil, Ad(inline), tt, nil)
	if !ok {
		t.Fatal("transcode refused a well-formed inline ad")
	}
	if !Ad(interned).Interned() || Ad(inline).Interned() {
		t.Fatal("Interned() does not tell the two forms apart")
	}
	// The general path, forced by a hot set that names no attribute of this ad, must agree.
	general, ok := AppendInternedFromInline(nil, Ad(inline), NewInternTableExact(), map[uint32]struct{}{1 << 30: {}})
	if !ok || !bytes.Equal(general, interned) {
		t.Fatalf("the hot-free transcode differs from the general one:\n %x\n %x", interned, general)
	}
	back, ok := AppendInlineFromInternedUnopened(nil, Ad(interned), tt.Name)
	if !ok {
		t.Fatal("re-inline refused the transcoded ad")
	}
	want, err := DecodeInline(inline)
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeInline(back)
	if err != nil {
		t.Fatal(err)
	}
	if got.String() != want.String() {
		t.Fatalf("round trip changed the ad:\n want %s\n got  %s", want, got)
	}
}
