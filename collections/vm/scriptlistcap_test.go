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
