package vm

import (
	"testing"
)

// TestListGrowthIsCapped: a list past the cap stops the run whatever the budget, through each of the
// three ways a script grows one.
func TestListGrowthIsCapped(t *testing.T) {
	defer func(old int) { maxScriptListLen = old }(maxScriptListLen)
	maxScriptListLen = 1 << 10
	for _, src := range []string{
		"L = {1}\ni = 0\nwhile i < 20:\n    L += L\n    i += 1\nresult = size(L)\n",
		"L = {1}\ni = 0\nwhile i < 20:\n    L = concat(L, L)\n    i += 1\nresult = size(L)\n",
		"L = {}\ni = 0\nwhile i < 2000:\n    L = append(L, i)\n    i += 1\nresult = size(L)\n",
	} {
		if v, ok := mustScript(t, src).RunLimited(mustAd(t, `[]`), 1<<40); ok {
			t.Errorf("%q grew past a %d-element cap and finished with %s", src, maxScriptListLen, v)
		}
	}
	// At the cap exactly, it finishes.
	src := "L = {1}\ni = 0\nwhile i < 10:\n    L += L\n    i += 1\nresult = size(L)\n"
	if v, ok := mustScript(t, src).RunLimited(mustAd(t, `[]`), 1<<40); !ok || v.String() != "1024" {
		t.Errorf("a %d-element list at the cap = %s, ok=%v", maxScriptListLen, v, ok)
	}
}
