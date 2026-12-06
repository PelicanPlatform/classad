package vm

import (
	"testing"
)

// TestListGrowthIsCapped: a list past the value cap stops the run whatever the budget, through each
// of the three ways a script grows one. 1024 integers are 8 + 1024*8 bytes.
func TestListGrowthIsCapped(t *testing.T) {
	lowCap(t, 8+1024*8)
	for _, src := range []string{
		"L = {1}\ni = 0\nwhile i < 20:\n    L += L\n    i += 1\nresult = size(L)\n",
		"L = {1}\ni = 0\nwhile i < 20:\n    L = concat(L, L)\n    i += 1\nresult = size(L)\n",
		"L = {}\ni = 0\nwhile i < 2000:\n    L = append(L, i)\n    i += 1\nresult = size(L)\n",
	} {
		if v, ok := mustScript(t, src).RunLimited(mustAd(t, `[]`), 1<<40); ok {
			t.Errorf("%q grew past a %d-byte cap and finished with %s", src, maxScriptValueBytes, v)
		}
	}
	// At the cap exactly, it finishes.
	src := "L = {1}\ni = 0\nwhile i < 10:\n    L += L\n    i += 1\nresult = size(L)\n"
	if v, ok := mustScript(t, src).RunLimited(mustAd(t, `[]`), 1<<40); !ok || v.String() != "1024" {
		t.Errorf("a 1024-element list at a %d-byte cap = %s, ok=%v", maxScriptValueBytes, v, ok)
	}
}

// TestNestedAppendGrowthIsCapped: nesting a list in itself through append, concat or `+=` doubles its
// leaves per trip while the top level stays at two elements, so a cap on length never saw it. The
// value cap counts the leaves; this runs at the shipped cap.
func TestNestedAppendGrowthIsCapped(t *testing.T) {
	for _, src := range []string{
		"L = {1}\ni = 0\nwhile i < 40:\n    L = append(append({}, L), L)\n    i += 1\nresult = size(L)\n",
		"L = {1}\ni = 0\nwhile i < 40:\n    L = concat(append({}, L), append({}, L))\n    i += 1\nresult = size(L)\n",
		"L = {1}\ni = 0\nwhile i < 40:\n    M = append({}, L)\n    M += append({}, L)\n    L = M\n    i += 1\nresult = size(L)\n",
	} {
		if v, ok := finishes(t, src); ok {
			t.Errorf("%q nested a list to 2^40 leaves and finished with %s", src, v)
		}
	}
}

// TestGrowthCapturesAdDataAtItsRealSize: a list grown by append, concat or `+=` around a lazy list
// from the ad -- 64 references to a 1 KiB string -- or around an ad holding 4 KiB, doubled fourteen
// times, is a GiB or 64 MiB once evaluated or printed, and must be stopped at the cap rather than
// measured as its source.
func TestGrowthCapturesAdDataAtItsRealSize(t *testing.T) {
	for _, tc := range []struct{ ad, seed string }{
		{lazyBlobAd(1024, 64), "MY.L"},
		{lazyBlobAd(4096, 1), "MY.N"},
	} {
		for _, grow := range []string{
			"W = append(append({}, W), W)",
			"W = concat(append({}, W), append({}, W))",
			"M = append({}, W)\n    M += append({}, W)\n    W = M",
		} {
			src := "W = append({}, " + tc.seed + ")\ni = 0\nwhile i < 14:\n    " + grow + "\n    i += 1\nresult = size(W)\n"
			if v, ok := mustScript(t, src).RunLimited(mustAd(t, tc.ad), 1<<40); ok {
				t.Errorf("seeded from %s, %q finished with %s", tc.seed, grow, v)
			}
		}
	}
}
