package collections

import (
	"bytes"
	"fmt"
	"testing"
	"time"
)

func collapseFailureCount(reason string) (count int64, outcome string) {
	for _, f := range CollapseFailureCounts() {
		if f.Reason == reason {
			return f.Count, f.Outcome
		}
	}
	return -1, ""
}

func corruptLinkCount(kind, site string) int64 {
	for _, l := range CorruptChainLinkCounts() {
		if l.Kind == kind && l.Site == site {
			return l.Count
		}
	}
	return -1
}

func sumCorruptLinkCounts() int64 {
	var n int64
	for _, l := range CorruptChainLinkCounts() {
		n += l.Count
	}
	return n
}

// The sample names each parked key's reason and set, keeps the time it was first parked across a
// re-park, and checks what a point read of the key finds.
func TestParkedCollapseSample(t *testing.T) {
	c, _ := openDelta(t, 16)
	defer c.Close()
	seedPatched(t, c, "k.0")
	seedPatched(t, c, "k.1")

	c.parkCollapse([]byte("k.1"), failNone, false)
	c.parkCollapse([]byte("k.0"), failDeltaNoBase, true)
	c.parkCollapse([]byte("gone.0"), failDeltaChainBroken, true)

	got := c.ParkedCollapseSample(10)
	if len(got) != 3 {
		t.Fatalf("sample has %d keys, want 3: %+v", len(got), got)
	}
	// Unresolved first, oldest first within the set; the retry key last.
	if string(got[0].Key) != "k.0" || string(got[1].Key) != "gone.0" || string(got[2].Key) != "k.1" {
		t.Fatalf("sample order = %q, %q, %q; want k.0, gone.0, k.1", got[0].Key, got[1].Key, got[2].Key)
	}
	if got[0].Reason != "delta-no-base" || !got[0].Unresolved || got[0].Since.IsZero() {
		t.Errorf("k.0 = %+v, want unresolved delta-no-base with a first-parked time", got[0])
	}
	if !got[0].Read.OK || got[0].Read.Reason != "" || got[0].Read.Via != "chain" || !got[0].Read.Delta {
		t.Errorf("k.0 read = %+v, want a readable delta found through the chain", got[0].Read)
	}
	if got[1].Read.OK || got[1].Read.Reason != "not-visible" || got[1].Read.Via != "" {
		t.Errorf("gone.0 read = %+v, want not-visible", got[1].Read)
	}
	if got[2].Reason != collapseConflictReason || got[2].Unresolved {
		t.Errorf("k.1 = %+v, want a retry parked for commit-conflict", got[2])
	}

	if s := c.ParkedCollapseSample(1); len(s) != 1 || string(s[0].Key) != "k.0" {
		t.Errorf("ParkedCollapseSample(1) = %+v, want k.0 alone", s)
	}
	if s := c.ParkedCollapseSample(0); s != nil {
		t.Errorf("ParkedCollapseSample(0) = %+v, want nil", s)
	}

	// A pass takes the keys out and parks them again: the first time is kept.
	first := got[0].Since
	time.Sleep(2 * time.Millisecond)
	keys := c.liveDeltaKeys(false)
	if len(keys) == 0 {
		t.Fatal("liveDeltaKeys returned nothing")
	}
	c.parkCollapse([]byte("k.0"), failDeltaChainGap, true)
	again := c.ParkedCollapseSample(10)
	if len(again) == 0 || string(again[0].Key) != "k.0" {
		t.Fatalf("k.0 not re-parked: %+v", again)
	}
	if !again[0].Since.Equal(first) {
		t.Errorf("re-parked k.0 since = %v, want the first time %v", again[0].Since, first)
	}
	if again[0].Reason != "delta-chain-gap" {
		t.Errorf("re-parked k.0 reason = %q, want the latest, delta-chain-gap", again[0].Reason)
	}

	// A whole write lets the key go, time and all.
	c.forgetParked([][]byte{[]byte("k.0"), []byte("k.1"), []byte("gone.0")})
	c.collapseMu.Lock()
	left := len(c.collapseSince)
	c.collapseMu.Unlock()
	if left != 0 {
		t.Errorf("collapseSince holds %d keys after every key was forgotten", left)
	}
}

// A collapse that cannot materialize a chain counts the failure by reason, parks the key with
// that reason, and the sample's read check reports the same failure.
func TestCollapseFailureIsCountedAndSampled(t *testing.T) {
	c, err := Open(Options{Dir: t.TempDir(), Shards: 4, SegmentSize: 1 << 20, DeltaMax: 16})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	key := []byte("stranded0.0")
	strandDeltaBases(t, c, [][]byte{key})
	if !c.endsInDelta(key) {
		t.Fatal("the stranded key does not end in a delta")
	}

	before := map[string]int64{}
	for _, f := range CollapseFailureCounts() {
		before[f.Reason] = f.Count
	}
	start := time.Now()

	c.collapseLiveChains(true)

	if c.UnresolvedCollapses() != 1 {
		t.Fatalf("UnresolvedCollapses = %d, want 1", c.UnresolvedCollapses())
	}
	s := c.ParkedCollapseSample(10)
	if len(s) != 1 || !bytes.Equal(s[0].Key, key) {
		t.Fatalf("sample = %+v, want %s alone", s, key)
	}
	p := s[0]
	if !p.Unresolved || p.Reason == "" || p.Reason == collapseConflictReason {
		t.Errorf("parked = %+v, want unresolved with a materialize reason", p)
	}
	if p.Since.Before(start) || p.Since.After(time.Now()) {
		t.Errorf("since = %v, want within the pass that parked it", p.Since)
	}
	if p.Read.OK || p.Read.Reason != p.Reason || p.Read.Via == "" || !p.Read.Delta {
		t.Errorf("read = %+v, want the current delta found and failing %s, as the collapse did", p.Read, p.Reason)
	}
	var moved []string
	for _, f := range CollapseFailureCounts() {
		if f.Count != before[f.Reason] {
			moved = append(moved, fmt.Sprintf("%s+%d(%s)", f.Reason, f.Count-before[f.Reason], f.Outcome))
			if f.Reason != p.Reason || f.Count-before[f.Reason] != 1 || f.Outcome != "unresolved" {
				t.Errorf("%s moved by %d with outcome %s; want only %s, by 1, unresolved", f.Reason, f.Count-before[f.Reason], f.Outcome, p.Reason)
			}
		}
	}
	if len(moved) == 0 {
		t.Error("no collapse failure was counted")
	}
	t.Logf("parked %s: reason=%s read=%+v counted=%v", key, p.Reason, p.Read, moved)
}

// A key with nothing live to protect is dropped, not parked, and counted under its own reason with
// the dropped outcome.
func TestCollapseDropIsCounted(t *testing.T) {
	c, _ := openDelta(t, 16)
	defer c.Close()
	seedPatched(t, c, "k.0")
	keys := c.liveDeltaKeys(false)
	deleteKey(t, c, "k.0")

	before, outcome := collapseFailureCount("not-visible")
	if outcome != "dropped" {
		t.Errorf("not-visible outcome = %q, want dropped", outcome)
	}
	if _, o := collapseFailureCount("delta-no-versions"); o != "dropped" {
		t.Errorf("delta-no-versions outcome = %q, want dropped", o)
	}
	if _, o := collapseFailureCount("delta-index-pending"); o != "retry" {
		t.Errorf("delta-index-pending outcome = %q, want retry", o)
	}

	c.collapseKeys(keys)

	if n, _ := collapseFailureCount("not-visible"); n != before+1 {
		t.Errorf("not-visible count = %d, want %d", n, before+1)
	}
	if retry, unresolved := parkedCount(c); retry+unresolved != 0 {
		t.Errorf("a dropped key was parked (retry %d, unresolved %d)", retry, unresolved)
	}
	if s := c.ParkedCollapseSample(10); len(s) != 0 {
		t.Errorf("sample = %+v, want empty", s)
	}
}

// Every reason and every (kind, site) pair is listed, zero or not, so a metrics consumer has a
// stable set of series.
func TestCollapseDiagnosticNamesAreStable(t *testing.T) {
	counts := CollapseFailureCounts()
	if len(counts) < int(failMax) {
		t.Errorf("CollapseFailureCounts lists %d rows, want at least %d", len(counts), failMax)
	}
	seen := map[string]bool{}
	for _, f := range counts {
		if seen[f.Reason] {
			t.Errorf("reason %q listed twice", f.Reason)
		}
		seen[f.Reason] = true
	}
	if !seen[collapseConflictReason] {
		t.Error("commit-conflict is not listed")
	}
	links := CorruptChainLinkCounts()
	if want := len(CorruptChainLinkKindNames()) * len(CorruptChainLinkSiteNames()); len(links) != want {
		t.Errorf("CorruptChainLinkCounts lists %d cells, want %d", len(links), want)
	}
}

// Each kind of unusable link is counted as that kind, at the walk that found it, and the cells
// still sum to the total.
func TestCorruptChainLinkKinds(t *testing.T) {
	c, _ := openDelta(t, 16)
	defer c.Close()
	seedPatched(t, c, "k.0")
	key := []byte("k.0")
	h := c.h.Hash(key)
	sh := c.shards[c.shardOf(key, h)]

	pointAt := func(l loc) loc {
		sh.mu.Lock()
		defer sh.mu.Unlock()
		old := sh.dirGet(h)
		sh.dir[h] = l
		return old
	}
	restore := func(l loc) {
		sh.mu.Lock()
		defer sh.mu.Unlock()
		sh.dir[h] = l
	}

	for _, tc := range []struct {
		kind string
		at   func() loc
	}{
		{"segment-out-of-range", func() loc { return loc{seg: uint32(len(sh.segs)) + 100, off: 0} }},
		{"offset-outside-segment", func() loc {
			l := sh.dirGet(h)
			l.off = uint32(len(sh.segForLoc(l, siteOther).data)) + 4096
			return l
		}},
		{"segment-reaped", func() loc {
			sh.mu.Lock()
			defer sh.mu.Unlock()
			sh.segs = append(sh.segs, nil)
			return loc{seg: uint32(len(sh.segs) - 1), off: 0}
		}},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			before := corruptLinkCount(tc.kind, "find-current")
			total := CorruptChainLinks()
			sum := sumCorruptLinkCounts()
			old := pointAt(tc.at())
			_, _ = c.Get(key)
			restore(old)
			if n := corruptLinkCount(tc.kind, "find-current"); n <= before {
				t.Errorf("%s at find-current = %d, did not rise from %d", tc.kind, n, before)
			}
			if d, ds := CorruptChainLinks()-total, sumCorruptLinkCounts()-sum; d == 0 || d != ds {
				t.Errorf("total rose by %d, the cells by %d; want equal and nonzero", d, ds)
			}
		})
	}
	if _, ok := c.Get(key); !ok {
		t.Error("k.0 does not read after its bucket head was restored")
	}
}
