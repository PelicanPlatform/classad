//go:build race

package collections

// raceEnabled reports whether this binary was built with the race detector, under which
// allocation counts are not deterministic: the detector's own bookkeeping allocates.
const raceEnabled = true
