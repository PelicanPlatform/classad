package collections

import (
	"cmp"
	"slices"
	"sync/atomic"
	"time"
)

// collapseOutcome is what a collapse does with a key whose chain would not materialize.
type collapseOutcome uint8

const (
	collapseParkedUnresolved collapseOutcome = iota // parked in collapseUnresolved
	collapseRetried                                 // parked in collapseRetry
	collapseDropped                                 // let go: nothing of the key is live to protect
)

func (o collapseOutcome) String() string {
	switch o {
	case collapseParkedUnresolved:
		return "unresolved"
	case collapseRetried:
		return "retry"
	case collapseDropped:
		return "dropped"
	}
	return "unknown"
}

// collapseOutcomeOf is the outcome collapseKeys gives a materialize failure of reason why.
func collapseOutcomeOf(why readFail) collapseOutcome {
	switch {
	case why == failDeltaNoVersions || why == failNotVisible:
		return collapseDropped
	case collapseFailureTransient(why):
		return collapseRetried
	}
	return collapseParkedUnresolved
}

// collapseFailures counts collapse materialize failures, indexed by reason.
var collapseFailures [failMax]atomic.Int64

// collapseConflictParks counts keys parked for retry because their collapse commit kept losing to a
// concurrent writer.
var collapseConflictParks atomic.Int64

// collapseConflictReason is the Reason for a key parked after losing its commit conflicts.
const collapseConflictReason = "commit-conflict"

// parkedReason names the reason a key was parked with.
func parkedReason(why readFail) string {
	if why == failNone {
		return collapseConflictReason
	}
	return why.String()
}

// CollapseFailureCount is one row of CollapseFailureCounts.
type CollapseFailureCount struct {
	// Reason is a materialize failure's name (the names UnreadableBaseReasons uses), or
	// "commit-conflict" for a collapse whose commit kept losing to a concurrent writer.
	Reason string
	// Outcome is what the collapse did with the key: "unresolved" (counted by
	// Collection.UnresolvedCollapses), "retry" (parked for the next pass), or "dropped" (no live
	// version of the key to protect, so nothing parked).
	Outcome string
	Count   int64
}

// CollapseFailureCounts reports how many times a delta-chain collapse could not finish a key, by
// reason, across every collection in this process since it started. Every reason is present,
// including those at zero. A key retried by later passes counts once per pass.
func CollapseFailureCounts() []CollapseFailureCount {
	out := make([]CollapseFailureCount, 0, failMax+1)
	for r := failNotVisible; r < failMax; r++ {
		out = append(out, CollapseFailureCount{Reason: r.String(), Outcome: collapseOutcomeOf(r).String(), Count: collapseFailures[r].Load()})
	}
	out = append(out, CollapseFailureCount{Reason: collapseConflictReason, Outcome: collapseRetried.String(), Count: collapseConflictParks.Load()})
	// A materialize failure without a reason is not expected; listed only if one happens.
	if n := collapseFailures[failNone].Load(); n != 0 {
		out = append(out, CollapseFailureCount{Reason: failNone.String(), Outcome: collapseOutcomeOf(failNone).String(), Count: n})
	}
	return out
}

// ParkedCollapse is one key a collapse could not finish, as ParkedCollapseSample reports it.
type ParkedCollapse struct {
	Key []byte
	// Reason is why the key was parked by the most recent pass that tried it: see
	// CollapseFailureCount.Reason.
	Reason string
	// Unresolved is true for a key UnresolvedCollapses counts, false for one parked for retry.
	Unresolved bool
	// Since is when the key was first parked. A key that later passes try and park again keeps
	// its first time.
	Since time.Time
	// Read is what a point read of the key finds, checked when the sample was taken.
	Read KeyReadCheck
}

// KeyReadCheck is the result of Collection.ReadCheck.
type KeyReadCheck struct {
	// OK is true when the key reads: a current record was found and decoded, merging its delta
	// chain if it ends in one.
	OK bool
	// Reason names why the key did not read, and is empty when it did. "not-visible" means
	// neither the bucket chain nor a sealed segment's key index has a current record for the key;
	// the other names are the materialize and read failures CollapseFailureCounts uses.
	Reason string
	// Via is where the current record was found: "chain" (the bucket chain) or "sealed-index" (a
	// sealed segment's key index). Empty when none was found.
	Via string
	// Delta is true when the current record found is a delta record.
	Delta bool
}

// ReadCheck reads key the way Get does -- the bucket chain, then the sealed segments' key indexes,
// then the delta chain if the record is a delta -- and reports whether it reads, and if not, why.
// The read counts in the store's read and chain-link counters like any other.
func (c *Collection) ReadCheck(key []byte) KeyReadCheck {
	h := c.h.Hash(key)
	sh := c.shards[c.shardOf(key, h)]
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	var out KeyReadCheck
	fail := func(why readFail) KeyReadCheck {
		out.Reason = why.String()
		return out
	}
	l, ok := sh.findCurrent(sh.dirGet(h), key)
	if ok {
		out.Via = "chain"
	} else {
		if l, ok = sh.lookupSealed(key, h); !ok {
			return fail(failNotVisible)
		}
		out.Via = "sealed-index"
	}
	seg := sh.segForLoc(l, siteResolve)
	if seg == nil {
		return fail(failSegGone)
	}
	out.Delta = recIsDelta(seg.data, l.off)
	stored, codec, ok2, why := segStoredOrReassembledWhy(c, seg, l.off)
	if !ok2 {
		return fail(why)
	}
	dict := seg.dict.Load()
	if dict != nil {
		dict.ensureNames()
	}
	raw, rc, obj, handled, ok3, why3 := sh.resolveDelta(c, key, h, seqMax, out.Delta, stored, codec, mObj)
	if handled {
		if !ok3 {
			return fail(why3)
		}
		if obj != nil {
			out.OK = true
			return out
		}
		stored, codec = raw, rc
	}
	if _, err := c.decodeAdDict(dict, stored, codec); err != nil {
		return fail(failDecode)
	}
	out.OK = true
	return out
}

// ParkedCollapseSample returns up to n of the keys the delta-chain collapse has parked, with why
// each was parked, when, and what a point read of it finds now. Unresolved keys come first, then
// keys parked for retry; within each, the longest-parked first. A collapse pass takes the keys
// out while it runs, so a sample taken during one can miss keys it is retrying.
func (c *Collection) ParkedCollapseSample(n int) []ParkedCollapse {
	if n <= 0 {
		return nil
	}
	c.collapseMu.Lock()
	all := make([]ParkedCollapse, 0, len(c.collapseUnresolved)+len(c.collapseRetry))
	for _, set := range []struct {
		m          map[string]readFail
		unresolved bool
	}{{c.collapseUnresolved, true}, {c.collapseRetry, false}} {
		for k, why := range set.m {
			all = append(all, ParkedCollapse{Key: []byte(k), Reason: parkedReason(why), Unresolved: set.unresolved, Since: c.collapseSince[k]})
		}
	}
	c.collapseMu.Unlock()
	slices.SortFunc(all, func(a, b ParkedCollapse) int {
		if a.Unresolved != b.Unresolved {
			if a.Unresolved {
				return -1
			}
			return 1
		}
		if d := a.Since.Compare(b.Since); d != 0 {
			return d
		}
		return cmp.Compare(string(a.Key), string(b.Key))
	})
	if len(all) > n {
		all = slices.Clone(all[:n])
	}
	for i := range all {
		all[i].Read = c.ReadCheck(all[i].Key)
	}
	return all
}
