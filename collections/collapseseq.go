package collections

import "time"

// A delta-chain collapse writes a whole record for a key whose current record is a delta. The
// record gets a fresh commit sequence like any other, but the key's value does not change: the
// collapse reads the current value and commits only if nothing else wrote the key in between. To
// conflictSince, though, a record newer than a transaction's snapshot is a write, so every
// transaction that had touched a key before its collapse failed its commit -- and the keys a
// collapse rewrites are by construction the ones being written.
//
// A shard therefore remembers, per key, which of its sequences are collapses and which write they
// carry, and conflictSince asks about that write instead -- unless the transaction missed the key
// in a read, or scanned (see conflictSince for why). The memory is in RAM only, which is
// enough: a transaction never spans an open. It is also only ever a way to REMOVE a conflict:
// when an entry is missing (forgotten, aged out, or never made), a collapse's record counts as a
// write, which is what it did before.

// collapseVer says that every record of one key whose sequence lies in (logical, last], and every
// supersession stamped with such a sequence, is a collapse carrying the value the key's write at
// sequence logical gave it.
//
// It holds because a key's sequences are assigned in order and nothing but a collapse is ever
// recorded here: a genuine write or delete of the key drops the entry (see forget) and is stamped
// with a sequence above last, and a later collapse either extends the entry, when the record it
// replaces is the previous collapse, or starts a new one from the write it replaces.
type collapseVer struct {
	logical uint64
	last    uint64
}

// logicalOf maps seq -- a record's commit sequence or a supersession stamp of the key v describes --
// to the sequence of the write whose value it carries.
func (v collapseVer) logicalOf(seq uint64) uint64 {
	if seq > v.logical && seq <= v.last {
		return v.logical
	}
	return seq
}

// collapseMemo is a shard's memory of its collapses, by key. It is guarded by the shard lock and
// changed only under the write lock.
//
// Its size is bounded two ways. A genuine write or delete of a key removes the key's entry: every
// transaction it could still help conflicts with that write anyway. And entries live in two
// generations, rotated when the current one is older than collapseMemoAge or holds
// collapseMemoMax keys, so a key collapsed and never written again is forgotten after at most two
// rotations. A transaction is short next to that; one that is not just conflicts.
type collapseMemo struct {
	cur, prev map[string]collapseVer
	since     time.Time // when cur became the current generation
}

const (
	collapseMemoAge = 10 * time.Minute
	collapseMemoMax = 1 << 14
)

// lookup returns what is remembered about key's collapses.
func (m *collapseMemo) lookup(key []byte) (collapseVer, bool) {
	if v, ok := m.cur[string(key)]; ok {
		return v, true
	}
	v, ok := m.prev[string(key)]
	return v, ok
}

// logicalOf maps seq, a commit sequence of key's, to the sequence of the write it carries.
func (m *collapseMemo) logicalOf(key []byte, seq uint64) uint64 {
	if v, ok := m.lookup(key); ok {
		return v.logicalOf(seq)
	}
	return seq
}

// forget drops what is remembered about key. Called for every genuine write and delete.
func (m *collapseMemo) forget(key []byte) {
	if len(m.cur) > 0 {
		delete(m.cur, string(key))
	}
	if len(m.prev) > 0 {
		delete(m.prev, string(key))
	}
}

// note records that key's record at seq is a collapse carrying the write at logical.
func (m *collapseMemo) note(key []byte, logical, seq uint64, now time.Time) {
	if m.cur == nil || len(m.cur) >= collapseMemoMax || now.Sub(m.since) > collapseMemoAge {
		m.prev, m.cur, m.since = m.cur, make(map[string]collapseVer), now
	}
	if len(m.prev) > 0 {
		delete(m.prev, string(key))
	}
	m.cur[string(key)] = collapseVer{logical: logical, last: seq}
}

// reset forgets everything.
func (m *collapseMemo) reset() { *m = collapseMemo{} }

// currentLogicalLocked returns the sequence of the write whose value key currently holds: its
// current record's sequence, or, when that record is itself a collapse, the write the collapse
// carries. Caller holds the shard lock.
func (sh *shard) currentLogicalLocked(h uint64, key []byte) (uint64, bool) {
	cur, ok := sh.findCurrent(sh.dirGet(h), key)
	if !ok {
		if cur, ok = sh.lookupSealed(key, h); !ok {
			return 0, false
		}
	}
	seg := sh.segForLoc(cur, siteFindCurrent)
	if seg == nil {
		return 0, false
	}
	return sh.collapsed.logicalOf(key, recSeq(seg.data, cur.off)), true
}

// putCollapseLocked stores a collapse's whole record for w at seq and remembers which write it
// carries. Caller holds the shard write lock and has already found w free of conflicts, so the
// value w holds is the key's current one.
func (sh *shard) putCollapseLocked(w *txnWrite, seq uint64) {
	logical, ok := sh.currentLogicalLocked(w.hash, w.key)
	sh.put(w.hash, w.key, w.ad, seq, w.codec, w.hdrFlags(), w.ct)
	if ok {
		sh.collapsed.note(w.key, logical, seq, time.Now())
	}
}
