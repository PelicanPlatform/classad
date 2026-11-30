package collections

import "sync/atomic"

// Keeping rewritten segments columnar.
//
// Every rewrite that goes through the reseal (resealSegmentsFiltered) reads each record whole and
// writes it whole: a merge, a retention trim, an append-only Rewrite. With columnarization at seal
// (colseal.go) the sources are columnar-native, so the output used to come out in row form -- and
// the segments maintenance touches were exactly the ones that lost the format. A merged segment then
// sat in row form, with a duplicate columnar block in its sidecar, until the budgeted backlog pass
// (newest first, so old merged segments last) rewrote it a second time.
//
// So a rewrite that produces a staged row-form segment columnarizes it before it is committed, the
// same rewrite the seal-time worker runs, and the swap publishes one columnar file. A rewrite that
// swaps its output in directly instead (resealAppendOnly) hands it to the seal-time worker.

// rewriteColumnarized counts staged rewrite outputs columnarized before commit.
var rewriteColumnarized atomic.Int64

// columnarizeStaged returns the columnar form of out, a row-form rewrite output staged under
// mergeTmpPrefix and not yet part of the shard, when the collection columnarizes sealed segments;
// out itself is then discarded. It returns out unchanged when columnarizing is off, no schema is
// committed, or the rewrite is refused -- the output is still correct, just row-form, and the
// backlog pass picks it up as it would any row-form segment.
//
// The caller holds maintMu and commits the result with commitSegmentRewrite. A columnar result
// carries its key index in RAM (columnarizeSegment attaches it), which suppresses the deferred
// sidecar build, so the caller writes the sidecar with persistColumnarizedSidecar after the swap.
//
// Append-only only: out holds records no writer can supersede, which is what lets this skip the
// delta plan and the reconcile a mutable segment's columnarize needs.
func (c *Collection) columnarizeStaged(sh *shard, out *segment) *segment {
	if out == nil || !c.appendOnly() || out.columnarized() || !c.colSealEnabled() {
		return out
	}
	st := c.schemaScan.Load()
	if st == nil || st.schema == nil {
		return out
	}
	dst, _, _ := c.columnarizeSegment(sh, out, st.schema, st.hot, nil)
	if dst == nil {
		return out
	}
	// The zone map is carried by columnarizeSegment; the retention profile describes the same
	// records with the same values, so it travels too.
	dst.profile = out.profile
	out.retire()
	_ = out.reapAndHook() //nolint:errcheck // best effort: a staged file nothing names
	rewriteColumnarized.Add(1)
	return dst
}

// RewritesColumnarized reports how many rewrite outputs (merges, retention trims) were columnarized
// before they were committed, since the process started.
func RewritesColumnarized() int64 { return rewriteColumnarized.Load() }

// queueColSealLocked hands seg, a sealed segment swapped in by a rewrite that does not columnarize
// its output itself, to the seal-time worker, as a seal does. The worker runs once maintMu is free.
// Caller holds the shard write lock.
func (sh *shard) queueColSealLocked(seg *segment) {
	sh.colSealQ = append(sh.colSealQ, seg)
	sh.colSealPending.Store(true)
}
