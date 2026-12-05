package vm

import (
	"fmt"
	"testing"
)

// LIST GROWTH IS CHARGED FOR WHAT IT COPIES. append, concat and `+=` on a list build a new list, so
// each costs the elements it produces; growing a list one element at a time is quadratic, and the
// budget has to see that, or a loop of a few thousand trips runs for seconds and allocates GiBs
// inside a budget meant to stop it.

// TestAppendIsChargedForWhatItCopies: n appends copy n(n-1)/2 elements.
func TestAppendIsChargedForWhatItCopies(t *testing.T) {
	const n = 1500
	src := fmt.Sprintf("s = {}\ni = 0\nwhile i < %d:\n    s = append(s, i)\n    i += 1\nresult = size(s)\n", n)
	if steps := stepsOf(t, src, `[]`); steps < n*(n-1)/2 {
		t.Errorf("%d appends charged %d steps; they copy %d elements", n, steps, n*(n-1)/2)
	}
}

// TestConcatIsChargedForWhatItCopies covers concat and `+=`, straight-line so the stack form is
// compared too.
func TestConcatIsChargedForWhatItCopies(t *testing.T) {
	const n = 4096
	for _, src := range []string{
		"t = concat(MY.L, MY.L)\nresult = size(t)\n",
		"t = MY.L\nt += MY.L\nresult = size(t)\n",
	} {
		if steps := stepsOf(t, src, bigListAd(n)); steps < 2*n {
			t.Errorf("%q over %d elements charged %d steps", src, n, steps)
		}
	}
}

// TestDoublingAListIsCharged: `L += L` doubles per trip, so sixteen trips build 65536 elements and
// were charged a handful of steps each.
func TestDoublingAListIsCharged(t *testing.T) {
	src := "L = {1}\ni = 0\nwhile i < 16:\n    L += L\n    i += 1\nresult = size(L)\n"
	if steps := stepsOf(t, src, `[]`); steps < 1<<16 {
		t.Errorf("building %d elements by doubling charged %d steps", 1<<16, steps)
	}
}
