package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
)

// DATA FROM THE AD COUNTS AT ITS REAL SIZE once a script builds it into a value of its own. A lazy
// list read from the ad measures as its source text, and an ad as its text; nesting either in a list
// the script builds, and doubling that, must not build past the cap while measuring under it.

// lazyBlobAd holds S, a string of strLen bytes; L, a lazy list naming S n times; and N, an ad
// holding a copy of S as a literal. An ad is measured as its text, which is what printing or
// sending it produces, so N's literal is what makes it large.
func lazyBlobAd(strLen, n int) string {
	refs := make([]string, n)
	for i := range refs {
		refs[i] = "S"
	}
	blob := strings.Repeat("x", strLen)
	return fmt.Sprintf(`[S = %q; L = {%s}; N = [Blob = %q]]`, blob, strings.Join(refs, ", "), blob)
}

const doubleItInAModule = "def f(s, x):\n    W = {x}\n    i = 0\n    while i < 14:\n        W = {W, W}\n        i += 1\n    return W\n"

// TestModuleListOfALazyListIsMeasuredAtItsRealSize: {s.L}, with s.L 64 KiB once evaluated, doubled
// fourteen times is a GiB.
func TestModuleListOfALazyListIsMeasuredAtItsRealSize(t *testing.T) {
	ad := mustAd(t, lazyBlobAd(1024, 64))
	got := compileFunc(t, doubleItInAModule).Call([]classad.Value{classad.NewClassAdValue(ad), ad.EvaluateAttr("L")})
	if !got.IsError() {
		t.Errorf("a list of a 64 KiB lazy list doubled 14 times was returned (type %v), not stopped", got.Type())
	}
}

// TestModuleListOfAnAdIsMeasuredAtItsRealSize: an ad holding 4 KiB, doubled fourteen times, prints
// to 64 MiB.
func TestModuleListOfAnAdIsMeasuredAtItsRealSize(t *testing.T) {
	ad := mustAd(t, lazyBlobAd(4096, 1))
	got := compileFunc(t, doubleItInAModule).Call([]classad.Value{classad.NewClassAdValue(ad), ad.EvaluateAttr("N")})
	if !got.IsError() {
		t.Errorf("a list of a 4 KiB ad doubled 14 times was returned (type %v), not stopped", got.Type())
	}
}

// TestStackMakeListIsCapped reaches the stack form's list literal cap, which only a program with no
// ad emits.
func TestStackMakeListIsCapped(t *testing.T) {
	lowCap(t, 64)
	s := NewScript()
	s.c.noAd = true
	sp, err := s.Result(mustExpr(t, `{"`+strings.Repeat("a", 40)+`", "`+strings.Repeat("b", 40)+`"}`)).Compile()
	if err != nil {
		t.Fatal(err)
	}
	if opcodeCount(sp.Program(), OpMakeList) != 1 || sp.Program().hasStatements {
		t.Fatal("not a straight-line program with one list literal; this test is not reaching the stack form's cap")
	}
	if v, ok := RunLimited(sp.Program(), mustAd(t, `[]`), 1<<40); ok {
		t.Errorf("stack form: a 104-byte list literal finished under a 64-byte cap with %s", v)
	}
	if v, ok := sp.RunLimited(mustAd(t, `[]`), 1<<40); ok {
		t.Errorf("register form: a 104-byte list literal finished under a 64-byte cap with %s", v)
	}
}

// TestDelegatedSubtreeIsCapped reaches the cap on a delegated subtree's value in both forms.
func TestDelegatedSubtreeIsCapped(t *testing.T) {
	lowCap(t, 64)
	ad := mustAd(t, `[Big = "`+strings.Repeat("z", 100)+`"]`)
	sp := mustScript(t, "result = size(eval(\"Big\"))\n")
	if len(sp.Program().nodes) == 0 || sp.Program().hasStatements {
		t.Fatal("eval did not delegate in a straight-line script; this test is not reaching the delegated cap")
	}
	if v, ok := RunLimited(sp.Program(), ad, 1<<40); ok {
		t.Errorf("stack form: a delegated 100-byte value finished under a 64-byte cap with %s", v)
	}
	if v, ok := sp.RunLimited(ad, 1<<40); ok {
		t.Errorf("register form: a delegated 100-byte value finished under a 64-byte cap with %s", v)
	}
}
