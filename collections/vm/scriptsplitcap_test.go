package vm

import (
	"math/rand/v2"
	"runtime"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
)

// TestScriptSplitMatchesClassAd: split in a script answers what classad's split answers -- the same
// tokens for any string and delimiter set, and the same ERROR for arguments split refuses.
func TestScriptSplitMatchesClassAd(t *testing.T) {
	sp := mustScript(t, "result = split(MY.S, MY.D)\n")
	sp1 := mustScript(t, "result = split(MY.S)\n")
	ev := (&VecScratch{}).evaluator()
	check := func(ad *classad.ClassAd) {
		t.Helper()
		s, d := ad.EvaluateAttr("S"), ad.EvaluateAttr("D")
		for _, c := range []struct {
			sp   *ScriptProgram
			args []classad.Value
		}{{sp, []classad.Value{s, d}}, {sp1, []classad.Value{s}}} {
			want := classad.ApplyFunction(ev, "split", c.args)
			if got := c.sp.Run(ad); got.String() != want.String() {
				t.Fatalf("split%v: script %s, classad %s", c.args, got, want)
			}
		}
	}
	rng := rand.New(rand.NewPCG(1, 2))
	const alphabet = "ab,; \t\n\r\v\f:x"
	delims := []string{"", ",", ";", ", ", " \t", ":;,", "a"}
	for trial := 0; trial < 2000; trial++ {
		b := make([]byte, rng.IntN(24))
		for i := range b {
			b[i] = alphabet[rng.IntN(len(alphabet))]
		}
		ad := classad.New()
		ad.InsertAttrString("S", string(b))
		ad.InsertAttrString("D", delims[trial%len(delims)])
		check(ad)
	}
	for _, src := range []string{`[S = 1; D = ","]`, `[D = ","]`, `[S = "a,b"; D = 1]`, `[S = "a,b"]`, `[S = error; D = ","]`} {
		check(mustAd(t, src))
	}
}

// TestSplitPastTheCapBuildsNothing: a split whose list would pass the value cap ends the run without
// building the list. Measured by the run's allocation: the list of an 8 MiB string of commas is 8 Mi
// elements, hundreds of MiB, where the cap is 16 MiB.
func TestSplitPastTheCapBuildsNothing(t *testing.T) {
	sp := mustScript(t, "s = \",\"\ni = 0\nwhile i < 23:\n    s = join(\"\", s, s)\n    i += 1\nresult = size(split(s))\n")
	scope := mustAd(t, `[]`)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	v, ok := sp.RunLimited(scope, 1<<40)
	runtime.ReadMemStats(&after)
	if ok {
		t.Fatalf("a split past the %d-byte cap finished with %s", maxScriptValueBytes, v)
	}
	mib := (after.TotalAlloc - before.TotalAlloc) >> 20
	t.Logf("allocated %d MiB", mib)
	if mib > 96 {
		t.Errorf("a run ending at a split past the cap allocated %d MiB", mib)
	}
	// The same split under the cap finishes.
	if v, ok := mustScript(t, "result = size(split(\"a, b,,c\"))\n").RunLimited(scope, 1<<40); !ok || v.String() != "4" {
		t.Errorf("size(split(\"a, b,,c\")) = %s, ok=%v", v, ok)
	}
}
