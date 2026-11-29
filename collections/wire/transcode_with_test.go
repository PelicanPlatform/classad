package wire

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/PelicanPlatform/classad/collections/crypt"
	"github.com/PelicanPlatform/classad/parser"
)

// exactNames is a NameInterner that keeps each spelling distinct and refuses past limit names.
type exactNames struct {
	ids   map[string]uint32
	names []string
	limit int
}

func (e *exactNames) InternName(name []byte) (uint32, bool) {
	if id, ok := e.ids[string(name)]; ok {
		return id, true
	}
	if e.limit > 0 && len(e.names) >= e.limit {
		return 0, false
	}
	id := uint32(len(e.names))
	e.ids[string(name)] = id
	e.names = append(e.names, string(name))
	return id, true
}

func (e *exactNames) resolve(id uint32) (string, bool) {
	if int(id) >= len(e.names) {
		return "", false
	}
	return e.names[id], true
}

const transcodeWithSrc = `[ Owner = "u"; MemoryUsage = (ResidentSetSize_RAW + 1023) / 1024;
	Req = TARGET.Memory >= requestmemory && member("x", Groups); RequestMemory = 2048;
	Nested = [ Inner = owner; Deep = [ X = 1 ] ]; L = { Owner, strcat("a", Owner) } ]`

// The row path a transport takes: inline -> interned against a caller's exact table -> inline.
// The result decodes to the same ad, spelled the same -- names in expressions and nested records
// included -- and the hot-free transcode writes what the general one writes.
func TestAppendInternedFromInlineWithRoundTrip(t *testing.T) {
	ad, err := parser.ParseClassAd(transcodeWithSrc)
	if err != nil {
		t.Fatal(err)
	}
	inline := EncodeInline(nil, ad)
	in := &exactNames{ids: map[string]uint32{}}
	interned, ok := AppendInternedFromInlineWith(nil, Ad(inline), in)
	if !ok {
		t.Fatal("transcode refused a well-formed inline ad")
	}
	if !Ad(interned).Interned() || Ad(inline).Interned() {
		t.Fatal("Interned() does not tell the two forms apart")
	}
	if _, found := in.ids["requestmemory"]; !found {
		t.Fatal("the lower-case reference was not kept as its own name")
	}
	// The hot-free path and the general one -- forced by a hot set naming no attribute of this
	// ad -- write the same bytes.
	noHot, ok1 := AppendInternedFromInline(nil, Ad(inline), NewInternTable(), nil)
	general, ok2 := AppendInternedFromInline(nil, Ad(inline), NewInternTable(), map[uint32]struct{}{1 << 30: {}})
	if !ok1 || !ok2 || !bytes.Equal(noHot, general) {
		t.Fatalf("the hot-free transcode differs from the general one:\n %x\n %x", noHot, general)
	}
	back, ok := AppendInlineFromInternedUnopened(nil, Ad(interned), in.resolve)
	if !ok {
		t.Fatal("re-inline refused the transcoded ad")
	}
	want, _ := DecodeInline(inline)
	got, err := DecodeInline(back)
	if err != nil {
		t.Fatal(err)
	}
	if got.String() != want.String() {
		t.Fatalf("round trip changed the ad:\n want %s\n got  %s", want, got)
	}
}

// A refused name refuses the record, wherever in it the name sits, and leaves dst as passed.
func TestAppendInternedFromInlineWithRefusal(t *testing.T) {
	ad, err := parser.ParseClassAd(transcodeWithSrc)
	if err != nil {
		t.Fatal(err)
	}
	inline := EncodeInline(nil, ad)
	full := &exactNames{ids: map[string]uint32{}}
	if _, ok := AppendInternedFromInlineWith(nil, Ad(inline), full); !ok {
		t.Fatal("unbounded transcode refused")
	}
	for limit := 1; limit < len(full.names); limit++ {
		dst := []byte("prefix")
		out, ok := AppendInternedFromInlineWith(dst, Ad(inline), &exactNames{ids: map[string]uint32{}, limit: limit})
		if ok || string(out) != "prefix" {
			t.Fatalf("limit %d of %d names: ok=%v, dst %q", limit, len(full.names), ok, out)
		}
	}
}

// What AppendInternedFromInlineWith refuses, each leaving dst as passed: an ad already interned, a
// standalone ad, one carrying a sealed value, and every truncation of a good one. An inline ad with
// a hot header is accepted, the header dropped.
func TestAppendInternedFromInlineWithDeclines(t *testing.T) {
	ad, err := parser.ParseClassAd(transcodeWithSrc)
	if err != nil {
		t.Fatal(err)
	}
	inline := EncodeInline(nil, ad)
	declined := func(name string, src []byte) {
		t.Helper()
		out, ok := AppendInternedFromInlineWith([]byte("prefix"), Ad(src), &exactNames{ids: map[string]uint32{}})
		if ok || string(out) != "prefix" {
			t.Errorf("%s: ok=%v, dst %q; want refused and dst untouched", name, ok, out)
		}
	}
	declined("interned", Encode(nil, ad, NewInternTable()))
	declined("standalone", EncodeStandalone(ad))
	declined("empty", nil)
	for n := 3; n < len(inline); n++ {
		declined(fmt.Sprintf("truncated to %d of %d bytes", n, len(inline)), inline[:n])
	}

	dek, err := crypt.NewDEK()
	if err != nil {
		t.Fatal(err)
	}
	sealed := EncodeInlineWithHotEnc(nil, ad, nil, func(n string) bool { return n == "Nested" }, dekSealer{dek})
	declined("sealed value", sealed)

	// A hot header names the hot attributes by hash; the interned form has none, and the rest of the
	// ad is the same as without it.
	withHot := EncodeInlineWithHot(nil, ad, map[string]struct{}{"owner": {}, "requestmemory": {}})
	if bytes.Equal(withHot, inline) {
		t.Fatal("the hot set did not produce a hot header")
	}
	ia, ib := &exactNames{ids: map[string]uint32{}}, &exactNames{ids: map[string]uint32{}}
	a, okA := AppendInternedFromInlineWith(nil, Ad(withHot), ia)
	b, okB := AppendInternedFromInlineWith(nil, Ad(inline), ib)
	if !okA || !okB {
		t.Fatalf("refused (ok %v %v)", okA, okB)
	}
	if a[3] != 0 {
		t.Error("the interned ad kept a hot header")
	}
	adA, errA := DecodeResolve(a, ia.resolve)
	adB, errB := DecodeResolve(b, ib.resolve)
	if errA != nil || errB != nil || render(adA) != render(adB) {
		t.Errorf("the hot header changed the ad (%v, %v):\n %s\n %s", errA, errB, render(adA), render(adB))
	}
}

// Ad.Interned reads the header and nothing else: an interned ad yes; an inline ad, a short or
// foreign buffer no.
func TestAdInterned(t *testing.T) {
	ad, err := parser.ParseClassAd(`[ A = 1 ]`)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		b    []byte
		want bool
	}{
		{"interned", Encode(nil, ad, NewInternTable()), true},
		{"inline", EncodeInline(nil, ad), false},
		{"short", []byte{magicByte, formatVer}, false},
		{"bad magic", []byte{0x00, formatVer, 0}, false},
		{"bad version", []byte{magicByte, formatVer + 1, 0}, false},
	} {
		if got := Ad(tc.b).Interned(); got != tc.want {
			t.Errorf("%s: Interned() = %v, want %v", tc.name, got, tc.want)
		}
	}
}
