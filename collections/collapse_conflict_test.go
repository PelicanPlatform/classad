package collections

import (
	"bytes"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
)

// keyRecords counts the keyed records for key across every segment of sh, superseded ones
// included, so a test can tell whether compaction actually reclaimed a key's older versions.
func keyRecords(sh *shard, key []byte) int {
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	n := 0
	for _, seg := range sh.segs {
		if seg == nil {
			continue
		}
		for off := 0; off < seg.used; {
			o := uint32(off)
			total := recTotalLen(seg.data, o)
			if total == 0 {
				break
			}
			if !recIsMarker(seg.data, o) && bytes.Equal(recKey(seg.data, o), key) {
				n++
			}
			off += int(total)
		}
	}
	return n
}

// shardSeq returns the commit sequence of the shard holding key.
func shardSeq(c *Collection, key []byte) uint64 {
	sh := c.shards[c.shardOf(key, c.h.Hash(key))]
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	return sh.commitSeq
}

// bufferWrite buffers one write of the given kind to key in tx, which takes tx's snapshot of the
// key's shard.
func bufferWrite(tx *Txn, kind string, key []byte) {
	switch kind {
	case "patch":
		p := classad.New()
		p.InsertAttr("Mark", int64(1))
		tx.PatchAttrs(key, p, nil)
	case "put":
		tx.Put(key, jobAd(9, map[string]int64{"Mark": 1}))
	case "delete":
		tx.Delete(key)
	}
}

// checkWrite verifies key holds what the write of the given kind left: the transaction's value, not
// the one it was written over.
func checkWrite(t *testing.T, c *Collection, kind string, key []byte) {
	t.Helper()
	ad, ok := c.Get(key)
	if kind == "delete" {
		if ok {
			t.Fatalf("%s was deleted, and still reads: %v", key, ad)
		}
		return
	}
	if !ok {
		t.Fatalf("%s does not read", key)
	}
	want := map[string]int64{"Mark": 1, "ClusterId": 1, "JobStatus": 4}
	if kind == "put" {
		want = map[string]int64{"Mark": 1, "ClusterId": 9, "JobStatus": 2}
	}
	for attr, v := range want {
		if got, _ := ad.EvaluateAttrInt(attr); got != v {
			t.Errorf("%s %s = %d, want %d", key, attr, got, v)
		}
	}
}

// A collapse rewrites a key's current value as a whole record; the value itself does not change.
// A transaction whose snapshot predates the collapse must therefore commit over it. It conflicted
// instead, so a writer that was the only one changing the table lost commits to the background
// compaction pass, which collapses exactly the keys being written.
func TestCollapseIsNotAConflictingWrite(t *testing.T) {
	routes := []struct {
		name string
		run  func(t *testing.T, c *Collection)
	}{
		{"seal", func(t *testing.T, c *Collection) { c.collapseLiveChains(false) }},
		{"before-rewrite", func(t *testing.T, c *Collection) { c.collapseBeforeRewrite() }},
		// Two collapses of the key, the second committing over the first: the second must carry
		// the write the first one did, not the first one's own sequence.
		{"collapse-over-collapse", func(t *testing.T, c *Collection) {
			fired := false
			collapseRaceHook = func(key []byte) {
				if !fired {
					fired = true
					c.collapseKeys([][]byte{key})
				}
			}
			defer func() { collapseRaceHook = nil }()
			c.collapseLiveChains(false)
			if !fired {
				t.Fatal("the second collapse never ran")
			}
		}},
	}
	for _, route := range routes {
		for _, kind := range []string{"patch", "put", "delete"} {
			for _, atomic := range []bool{false, true} {
				name := route.name + "/" + kind
				if atomic {
					name += "/atomic"
				}
				t.Run(name, func(t *testing.T) {
					c, _ := openDelta(t, 16)
					defer c.Close()
					key := []byte("k.0")
					seedPatched(t, c, "k.0")

					tx := c.Begin()
					tx.SetAtomic(atomic)
					bufferWrite(tx, kind, key)
					before := shardSeq(c, key)

					route.run(t, c)
					if c.endsInDelta(key) {
						t.Fatal("the collapse did not run: k.0 still ends in a delta")
					}
					if shardSeq(c, key) == before {
						t.Fatal("the collapse committed nothing after the transaction's snapshot")
					}

					if r := tx.Commit(); r.Conflicted() || r.Committed != 1 {
						t.Fatalf("a collapse conflicted a transaction that started before it: %+v", r)
					}
					checkWrite(t, c, kind, key)
				})
			}
		}
	}
}

// A reclaim after the collapse can take every version a reader at the transaction's snapshot
// resolves the key through, so a read of it through the transaction comes back empty. A write
// built on that read must not commit: once anything has been reclaimed since the snapshot, a
// collapse counts as the write it always did.
func TestCollapseThenReclaimStillConflicts(t *testing.T) {
	c, sh := openReclaimDelta(t)
	defer c.Close()
	key := []byte("k.0")
	seedPatched(t, c, "k.0")

	tx := c.Begin()
	tx.Has([]byte("other")) // takes the snapshot of the (only) shard

	deleteAll(t, c, fillUntilRoll(t, c, sh, "f"))
	if c.endsInDelta(key) {
		t.Fatal("the seal did not collapse k.0")
	}
	if c.Compact() == 0 {
		t.Fatal("compaction reclaimed nothing")
	}
	if n := keyRecords(sh, key); n != 1 {
		t.Fatalf("k.0 has %d records after compaction, want only the collapse's", n)
	}

	// What the transaction sees of k.0 now is not what it held at the snapshot.
	if _, ok := tx.Get(key); !ok {
		tx.Put(key, jobAd(9, nil)) // "absent, so create it"
	} else {
		bufferWrite(tx, "patch", key)
	}
	if r := tx.Commit(); len(r.Conflicts) != 1 || string(r.Conflicts[0]) != "k.0" {
		t.Fatalf("a transaction spanning a collapse and a reclaim did not conflict on k.0: %+v", r)
	}
	if got := getInt(t, c, "k.0", "ClusterId"); got != 1 {
		t.Errorf("ClusterId = %d, want 1: the conflicted write was applied", got)
	}
	if got := getInt(t, c, "k.0", "JobStatus"); got != 4 {
		t.Errorf("JobStatus = %d, want 4", got)
	}
}

// A genuine write after the snapshot is still a conflict, whether it lands before the collapse, after
// it, or is a delete -- and the transaction's write is not applied over it.
func TestCollapseKeepsGenuineConflicts(t *testing.T) {
	patchOther := func(t *testing.T, c *Collection) { patchInt(t, c, "k.0", "Other", 7) }
	deleteOther := func(t *testing.T, c *Collection) { deleteKey(t, c, "k.0") }
	collapse := func(t *testing.T, c *Collection) { c.collapseLiveChains(false) }
	for _, tc := range []struct {
		name    string
		steps   []func(*testing.T, *Collection)
		deleted bool
	}{
		{"write-then-collapse", []func(*testing.T, *Collection){patchOther, collapse}, false},
		{"collapse-then-write", []func(*testing.T, *Collection){collapse, patchOther}, false},
		{"collapse-then-delete", []func(*testing.T, *Collection){collapse, deleteOther}, true},
		{"collapse-write-collapse", []func(*testing.T, *Collection){collapse, patchOther, collapse}, false},
	} {
		for _, atomic := range []bool{false, true} {
			name := tc.name
			if atomic {
				name += "/atomic"
			}
			t.Run(name, func(t *testing.T) {
				c, _ := openDelta(t, 16)
				defer c.Close()
				key := []byte("k.0")
				seedPatched(t, c, "k.0")

				tx := c.Begin()
				tx.SetAtomic(atomic)
				bufferWrite(tx, "patch", key)
				for _, step := range tc.steps {
					step(t, c)
				}

				if r := tx.Commit(); !r.Conflicted() {
					t.Fatalf("a write after the snapshot did not conflict: %+v", r)
				}
				ad, ok := c.Get(key)
				if tc.deleted {
					if ok {
						t.Fatalf("the conflicted transaction brought back a deleted key: %v", ad)
					}
					return
				}
				if !ok {
					t.Fatal("k.0 does not read")
				}
				if v, _ := ad.EvaluateAttrInt("Other"); v != 7 {
					t.Errorf("Other = %d, want 7 from the concurrent writer", v)
				}
				if _, has := ad.Lookup("Mark"); has {
					t.Error("the conflicted transaction's write was applied")
				}
			})
		}
	}
}

// The genuine write's record can itself be gone by the time the transaction commits: a seal
// collapses it into a whole record and compaction reclaims the segment it was in. The collapse's
// record is then the only evidence of the write, and it must still count as one.
func TestCollapseCarriesAReclaimedWriteForward(t *testing.T) {
	c, sh := openReclaimDelta(t)
	defer c.Close()
	key := []byte("k.0")
	seedPatched(t, c, "k.0")

	tx := c.Begin()
	bufferWrite(tx, "patch", key)

	patchInt(t, c, "k.0", "Other", 7) // the genuine write, a delta in the write target
	deleteAll(t, c, fillUntilRoll(t, c, sh, "f"))
	if c.endsInDelta(key) {
		t.Fatal("the seal did not collapse k.0")
	}
	if c.Compact() == 0 {
		t.Fatal("compaction reclaimed nothing")
	}
	if n := keyRecords(sh, key); n != 1 {
		t.Fatalf("k.0 has %d records after compaction, want only the collapse's", n)
	}

	if r := tx.Commit(); !r.Conflicted() {
		t.Fatalf("a write reclaimed behind a collapse did not conflict: %+v", r)
	}
	if got := getInt(t, c, "k.0", "Other"); got != 7 {
		t.Errorf("Other = %d, want 7", got)
	}
}

// What a shard remembers about its collapses only ever removes conflicts. Without it, a collapse
// is a write like any other.
func TestCollapseWithoutItsMemoryConflicts(t *testing.T) {
	c, _ := openDelta(t, 16)
	defer c.Close()
	key := []byte("k.0")
	seedPatched(t, c, "k.0")

	tx := c.Begin()
	bufferWrite(tx, "patch", key)
	c.collapseLiveChains(false)
	sh := c.shards[c.shardOf(key, c.h.Hash(key))]
	sh.mu.Lock()
	if _, ok := sh.collapsed.lookup(key); !ok {
		sh.mu.Unlock()
		t.Fatal("the collapse left no record of itself")
	}
	sh.collapsed.reset()
	sh.mu.Unlock()

	if r := tx.Commit(); !r.Conflicted() {
		t.Fatalf("with the collapse forgotten the commit did not conflict: %+v", r)
	}
}

// A genuine write to a key ends what the shard remembers about its collapse: every transaction
// that could use it conflicts with that write anyway.
func TestCollapseMemoryEndsAtTheNextWrite(t *testing.T) {
	c, _ := openDelta(t, 16)
	defer c.Close()
	key := []byte("k.0")
	sh := c.shards[c.shardOf(key, c.h.Hash(key))]
	remembered := func() bool {
		sh.mu.RLock()
		defer sh.mu.RUnlock()
		_, ok := sh.collapsed.lookup(key)
		return ok
	}
	for _, write := range []func(){
		func() { patchInt(t, c, "k.0", "Other", 1) },
		func() { deleteKey(t, c, "k.0") },
	} {
		seedPatched(t, c, "k.0")
		c.collapseLiveChains(false)
		if !remembered() {
			t.Fatal("the collapse left no record of itself")
		}
		write()
		if remembered() {
			t.Error("a genuine write left the collapse remembered")
		}
	}
}

// A collapse never overwrites a newer value. A write landing between the collapse's read and its
// commit wins, and the collapse redoes its read on top of it. A second collapse of the same key in
// that window is the same value, and the first commits over it.
func TestCollapseRaceKeepsTheNewerValue(t *testing.T) {
	for _, tc := range []struct {
		name  string
		racer func(c *Collection)
		other int64
	}{
		{"write", func(c *Collection) {
			p := classad.New()
			p.InsertAttr("Other", int64(7))
			w := c.Begin()
			w.PatchAttrs([]byte("k.0"), p, nil)
			w.Commit()
		}, 7},
		{"collapse", func(c *Collection) { c.collapseKeys([][]byte{[]byte("k.0")}) }, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := openDelta(t, 16)
			defer c.Close()
			seedPatched(t, c, "k.0")
			fired := false
			collapseRaceHook = func(key []byte) {
				if fired || string(key) != "k.0" {
					return
				}
				fired = true
				tc.racer(c)
			}
			defer func() { collapseRaceHook = nil }()

			c.collapseLiveChains(false)
			if !fired {
				t.Fatal("the collapse never reached k.0's commit")
			}
			if c.endsInDelta([]byte("k.0")) {
				t.Error("k.0 still ends in a delta after the collapse")
			}
			if retry, unresolved := parkedCount(c); retry+unresolved != 0 {
				t.Errorf("k.0 was parked (retry %d, unresolved %d)", retry, unresolved)
			}
			if got := getInt(t, c, "k.0", "JobStatus"); got != 4 {
				t.Errorf("JobStatus = %d, want 4", got)
			}
			if tc.other != 0 {
				if got := getInt(t, c, "k.0", "Other"); got != tc.other {
					t.Errorf("Other = %d, want %d: the collapse overwrote a newer write", got, tc.other)
				}
			}
		})
	}
}
