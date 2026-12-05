package collections

import "sync/atomic"

// The set of fields some columnar block keeps computed values for (colcomputed.go).
//
// keylessComputedHides needs it on every keyless read while computed values are not trusted. Walking
// every block of every segment to rebuild it per query cost an archive of a thousand segments
// milliseconds of planning per point query, so the collection keeps it instead, grown as blocks are
// installed.
//
// It must never lack a field a current segment keeps computed values for: a read not entitled to
// sealed values would then be answered from those values. Two things hold that:
//
//   - A block reaches a segment only through installColblk, which adds the block's computed fields to
//     the set BEFORE publishing the block. colblkSlot has no Store, so an install site that bypassed
//     it would not compile. A block's computed entries are attached while it is built or read back,
//     never after it is published.
//   - The set only grows. Retiring a segment, or replacing its block, leaves the fields behind. A
//     field no segment still computes costs a read its columns while computed values are untrusted,
//     never a wrong answer.
//
// So at any instant the set holds every field the old per-query walk would have found.

// computedIDSet is one immutable snapshot of Collection.computedIDs.
type computedIDSet struct {
	ids map[uint32]struct{}
}

// colblkSlot holds a segment's columnar block (segment.colblk). It has no Store, so that every install
// goes through Collection.installColblk.
type colblkSlot struct {
	p atomic.Pointer[colSegment]
}

// Load returns the segment's columnar block, or nil.
func (s *colblkSlot) Load() *colSegment { return s.p.Load() }

// clearIf drops the block if it is still old. Dropping a block publishes no computed value, so it needs
// no bookkeeping.
func (s *colblkSlot) clearIf(old *colSegment) { s.p.CompareAndSwap(old, nil) }

// installColblk publishes cs (possibly nil) as seg's columnar block, after recording the fields it keeps
// computed values for.
func (c *Collection) installColblk(seg *segment, cs *colSegment) {
	if cs != nil {
		c.noteComputedFields(cs)
	}
	seg.colblk.p.Store(cs)
}

// noteComputedFields adds every field cs keeps computed values for to c.computedIDs.
func (c *Collection) noteComputedFields(cs *colSegment) {
	cur := c.computedIDs.Load()
	var add []uint32
	forEachComputedFieldID(cs, func(id uint32) {
		if cur != nil {
			if _, ok := cur.ids[id]; ok {
				return // already there, and the set never shrinks
			}
		}
		add = append(add, id)
	})
	if len(add) == 0 {
		return
	}
	c.computedIDsMu.Lock()
	defer c.computedIDsMu.Unlock()
	cur = c.computedIDs.Load()
	n := len(add)
	if cur != nil {
		n += len(cur.ids)
	}
	next := make(map[uint32]struct{}, n)
	if cur != nil {
		for id := range cur.ids {
			next[id] = struct{}{}
		}
	}
	for _, id := range add {
		next[id] = struct{}{}
	}
	c.computedIDs.Store(&computedIDSet{ids: next})
}

// forEachComputedFieldID calls fn with the schema field id of each computed entry and computed column of
// cs's blocks, in the column or in a legacy region beside it. An id may repeat.
func forEachComputedFieldID(cs *colSegment, fn func(id uint32)) {
	for _, b := range cs.blocks {
		if b == nil || b.schema == nil {
			continue
		}
		for _, e := range b.x().computed {
			if e.idx < len(b.schema.fields) {
				fn(b.schema.fields[e.idx].id)
			}
		}
		for i := range b.x().ccols {
			if idx := b.x().ccols[i].idx; idx < len(b.schema.fields) {
				fn(b.schema.fields[idx].id)
			}
		}
	}
}

// computedFieldIDs returns the ids of every schema field some columnar block installed in c keeps
// computed values for, or nil when there is none. The map is shared and must not be modified.
func (c *Collection) computedFieldIDs() map[uint32]struct{} {
	if s := c.computedIDs.Load(); s != nil {
		return s.ids
	}
	return nil
}
