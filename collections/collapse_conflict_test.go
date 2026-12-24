package collections

import (
	"bytes"
	"fmt"
	"testing"
	"time"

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
// built on that read must not commit: for a transaction that missed the key, a collapse counts as
// the write it always did.
func TestCollapseThenReclaimStillConflicts(t *testing.T) {
	for _, read := range []string{"get", "has"} {
		t.Run(read, func(t *testing.T) {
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
			var found bool
			if read == "get" {
				_, found = tx.Get(key)
			} else {
				found = tx.Has(key)
			}
			if found {
				t.Fatal("k.0 still found at the snapshot: the reclaim did not drop what the test needs")
			}
			tx.Put(key, jobAd(9, nil)) // "absent, so create it"
			if r := tx.Commit(); len(r.Conflicts) != 1 || string(r.Conflicts[0]) != "k.0" {
				t.Fatalf("a transaction spanning a collapse and a reclaim did not conflict on k.0: %+v", r)
			}
			if got := getInt(t, c, "k.0", "ClusterId"); got != 1 {
				t.Errorf("ClusterId = %d, want 1: the conflicted write was applied", got)
			}
			if got := getInt(t, c, "k.0", "JobStatus"); got != 4 {
				t.Errorf("JobStatus = %d, want 4", got)
			}
		})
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

// A transaction that only writes the key needs no sound read of it, so a collapse followed by a
// reclaim that drops everything the snapshot resolved the key through is still not a conflict.
// So does one whose read succeeded before the drop: a successful read is the snapshot's value.
// This is the compaction pass's shape -- collapse, then reclaim -- and the common case for a
// mirror's writer.
func TestCollapseAndReclaimDoNotConflictASoundWrite(t *testing.T) {
	for _, tc := range []struct {
		name string
		buf  func(t *testing.T, tx *Txn, key []byte)
		kind string
	}{
		{"patch", func(t *testing.T, tx *Txn, key []byte) { bufferWrite(tx, "patch", key) }, "patch"},
		{"delete", func(t *testing.T, tx *Txn, key []byte) { bufferWrite(tx, "delete", key) }, "delete"},
		{"present", func(t *testing.T, tx *Txn, key []byte) {
			if !tx.Has(key) {
				t.Fatal("k.0 absent at the snapshot")
			}
			bufferWrite(tx, "patch", key)
		}, "patch"},
		{"read-then-put", func(t *testing.T, tx *Txn, key []byte) {
			ad, ok := tx.Get(key)
			if !ok {
				t.Fatal("k.0 unreadable at the snapshot")
			}
			ad.InsertAttr("Mark", int64(1))
			tx.Put(key, ad)
		}, "patch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, sh := openReclaimDelta(t)
			defer c.Close()
			key := []byte("k.0")
			seedPatched(t, c, "k.0")

			tx := c.Begin()
			tc.buf(t, tx, key)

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

			if r := tx.Commit(); r.Conflicted() || r.Committed != 1 {
				t.Fatalf("a collapse and reclaim conflicted a sound write: %+v", r)
			}
			checkWrite(t, c, tc.kind, key)
		})
	}
}

// A scan cannot say which rows it did not see, so a transaction that scanned counts a collapse
// as a write.
func TestCollapseConflictsATransactionThatScanned(t *testing.T) {
	c, _ := openDelta(t, 16)
	defer c.Close()
	key := []byte("k.0")
	seedPatched(t, c, "k.0")

	tx := c.Begin()
	for range tx.KeysWhere(mustQuery(t, "ClusterId == 1")) {
	}
	bufferWrite(tx, "patch", key)
	c.collapseLiveChains(false)

	if r := tx.Commit(); !r.Conflicted() {
		t.Fatalf("a transaction that scanned committed over a collapse: %+v", r)
	}
}

// A reseal (MigrateSealedAttrs) drops superseded deltas. With the key's chain collapsed after the
// snapshot, it drops the delta the snapshot resolved the key through, and a read at the snapshot
// then finds the key absent. A write built on that read conflicts.
func TestCollapseThenResealStillConflicts(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	dir := t.TempDir()
	const secret = "ClaimId-reseal"
	opts := Options{Shards: 1, Dir: dir, SegmentSize: 1 << 16, DeltaMax: 16}
	pre, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	key := []byte("k.0")
	tx0 := pre.Begin()
	tx0.Put(key, mustAd(t, `[ClusterId=1; JobStatus=1; ClaimId="`+secret+`"]`))
	if r := tx0.Commit(); r.Committed != 1 {
		t.Fatalf("seed: %+v", r)
	}
	p := classad.New()
	p.InsertAttr("JobStatus", int64(4))
	p.InsertAttrString("ClaimId", secret+"-2")
	tx1 := pre.Begin()
	tx1.PatchAttrs(key, p, nil)
	if r := tx1.Commit(); r.Committed != 1 {
		t.Fatalf("patch: %+v", r)
	}
	if err = pre.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopening with a data key gives MigrateSealedAttrs something to reseal.
	_, dataKey := deriveDataKey(t)
	opts.DataKey = dataKey
	c, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if !c.endsInDelta(key) {
		t.Fatal("k.0 does not end in a delta after reopen")
	}

	tx := c.Begin()
	tx.Has([]byte("other")) // the snapshot; nothing of k.0 read yet

	c.collapseLiveChains(true)
	if c.endsInDelta(key) {
		t.Fatal("collapse did not run")
	}
	before := resealDroppedDeltas.Load()
	c.MigrateSealedAttrs(1)
	if resealDroppedDeltas.Load() == before {
		t.Fatal("migration dropped no superseded delta")
	}

	if _, ok := tx.Get(key); ok {
		t.Fatal("k.0 still reads at the snapshot: the reseal did not drop what the test needs")
	}
	tx.Put(key, mustAd(t, `[ClusterId=9; JobStatus=2]`)) // "absent, so create it"
	if r := tx.Commit(); len(r.Conflicts) != 1 {
		t.Fatalf("a write built on a read the reseal invalidated committed: %+v", r)
	}
	if got := getInt(t, c, "k.0", "ClusterId"); got != 1 {
		t.Errorf("ClusterId = %d, want 1: the conflicted write was applied", got)
	}
}

// A delta store opened with time travel keeps reading deltas, and its retain floor is the window's,
// which can sit at or below a transaction's snapshot. Compaction then drops the base of a chain
// collapsed after the snapshot without moving gcFloor past it, and a read at the snapshot finds the
// key absent. A write built on that read conflicts.
func TestCollapseThenTimeTravelReclaimStillConflicts(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	clock := uint64(1_000_000_000)
	old := nowMillisFn
	nowMillisFn = func() uint64 { return clock }
	defer func() { nowMillisFn = old }()

	dir := t.TempDir()
	opts := Options{Shards: 1, Dir: dir, SegmentSize: 1 << 16, DeltaMax: 16}
	pre, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	seedPatched(t, pre, "k.0")
	if err = pre.Close(); err != nil {
		t.Fatal(err)
	}

	opts.DeltaMax = 0
	opts.TimeTravel = &TimeTravelOptions{MaxDistance: 10 * time.Second, CheckpointInterval: time.Millisecond}
	c, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	sh := c.shards[0]
	key := []byte("k.0")
	if !c.deltaRead || !c.endsInDelta(key) {
		t.Fatalf("deltaRead=%v endsInDelta=%v", c.deltaRead, c.endsInDelta(key))
	}

	clock += 5
	ftx := c.Begin()
	ftx.Put([]byte("f"), jobAd(7, nil)) // a commit records a checkpoint at this instant
	if r := ftx.Commit(); r.Committed != 1 {
		t.Fatalf("filler: %+v", r)
	}

	tx := c.Begin()
	tx.Has([]byte("other")) // the snapshot

	clock += 11_000 // the checkpoint is now older than MaxDistance

	c.collapseLiveChains(true)
	if c.endsInDelta(key) {
		t.Fatal("collapse did not run")
	}
	c.maintMu.Lock()
	c.compactShard(sh, c.currentCodec())
	c.maintMu.Unlock()
	c.reindexAfterCompaction()
	sh.mu.RLock()
	floor, s0 := sh.gcFloor, tx.snap[0]
	sh.mu.RUnlock()
	if floor > s0 {
		t.Fatalf("gcFloor %d passed the snapshot %d: not the case under test", floor, s0)
	}

	if _, ok := tx.Get(key); ok {
		t.Fatal("k.0 still reads at the snapshot: compaction did not drop what the test needs")
	}
	tx.Put(key, jobAd(9, nil)) // "absent, so create it"
	if r := tx.Commit(); len(r.Conflicts) != 1 {
		t.Fatalf("a write built on a read the reclaim invalidated committed: %+v", r)
	}
	if got := getInt(t, c, "k.0", "ClusterId"); got != 1 {
		t.Errorf("ClusterId = %d, want 1: the conflicted write was applied", got)
	}
}

// A read of one key can decide a write to another: "a.0 is absent, so b.0 starts over". When the
// miss on a.0 comes from versions dropped after a collapse, every write of the transaction counts a
// collapse as a write -- here b.0's, collapsed by the same pass.
func TestCollapseMissOnOneKeyMakesEveryWriteStrict(t *testing.T) {
	c, sh := openReclaimDelta(t)
	defer c.Close()
	a, b := []byte("a.0"), []byte("b.0")
	seedPatched(t, c, "a.0")
	seedPatched(t, c, "b.0")

	tx := c.Begin()
	tx.Has([]byte("other")) // the snapshot; nothing of a.0 or b.0 read yet

	deleteAll(t, c, fillUntilRoll(t, c, sh, "f"))
	if c.endsInDelta(a) || c.endsInDelta(b) {
		t.Fatal("the seal did not collapse both keys")
	}
	if c.Compact() == 0 {
		t.Fatal("compaction reclaimed nothing")
	}

	if _, ok := tx.Get(a); ok {
		t.Fatal("a.0 still reads at the snapshot: the reclaim did not drop what the test needs")
	}
	tx.Put(b, jobAd(9, nil))
	if r := tx.Commit(); len(r.Conflicts) != 1 || string(r.Conflicts[0]) != "b.0" {
		t.Fatalf("a write decided by a read the reclaim made wrong committed: %+v", r)
	}
	if got := getInt(t, c, "b.0", "ClusterId"); got != 1 {
		t.Errorf("b.0 ClusterId = %d, want 1: the conflicted write was applied", got)
	}
}

// A miss on a key that is simply absent is a sound read, and leaves the transaction's other writes
// free to commit over a collapse and reclaim.
func TestCollapseAbsentKeyMissIsSound(t *testing.T) {
	c, sh := openReclaimDelta(t)
	defer c.Close()
	key := []byte("k.0")
	seedPatched(t, c, "k.0")

	tx := c.Begin()
	if tx.Has([]byte("nobody.0")) {
		t.Fatal("nobody.0 exists")
	}
	if _, ok := tx.Get([]byte("nobody.0")); ok {
		t.Fatal("nobody.0 reads")
	}
	bufferWrite(tx, "patch", key)

	deleteAll(t, c, fillUntilRoll(t, c, sh, "f"))
	if c.Compact() == 0 {
		t.Fatal("compaction reclaimed nothing")
	}

	if r := tx.Commit(); r.Conflicted() || r.Committed != 1 {
		t.Fatalf("a miss on an absent key made the transaction conflict: %+v", r)
	}
	checkWrite(t, c, "patch", key)
}

// On a chained collection a child reads with its parent merged in, and a parent that misses leaves
// the child's read successful but partial. That miss makes the transaction's writes strict too.
func TestCollapseParentMissMakesChildWriteStrict(t *testing.T) {
	c, err := Open(Options{Dir: t.TempDir(), Shards: 1, SegmentSize: 1 << 16, DeltaMax: 16,
		ParentKeyFor: jobParentKey, IsStructural: jobStructural})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	parent, child := []byte("1.-1"), []byte("1.0")
	seed := c.Begin()
	seed.Put(parent, mustAd(t, `[ClusterId=1; Owner="alice"]`))
	seed.Put(child, mustAd(t, `[ClusterId=1; ProcId=0; JobStatus=1]`))
	if r := seed.Commit(); r.Committed != 2 {
		t.Fatalf("seed: %+v", r)
	}
	patchInt(t, c, "1.-1", "Prio", 5)
	patchInt(t, c, "1.0", "JobStatus", 2)

	tx := c.Begin()
	tx.Has([]byte("other")) // the snapshot
	c.collapseLiveChains(false)
	if c.endsInDelta(parent) || c.endsInDelta(child) {
		t.Fatal("the collapse did not run on both keys")
	}

	// The parent's snapshot versions going missing is what a reclaim after the collapse does; the
	// hook stands in for it so the child's own read stays whole.
	readStoredMissHook = func(key []byte) bool { return bytes.Equal(key, parent) }
	ad, ok := tx.Get(child)
	readStoredMissHook = nil
	if !ok {
		t.Fatal("the child does not read")
	}
	if _, has := ad.Lookup("Owner"); has {
		t.Fatal("the child read whole: the parent did not miss")
	}
	ad.InsertAttr("Mark", int64(1))
	tx.Put(child, ad)
	if r := tx.Commit(); len(r.Conflicts) != 1 || string(r.Conflicts[0]) != "1.0" {
		t.Fatalf("a write built on a partial chained read committed: %+v", r)
	}
}

// Crash recovery retires a stale-current version at its own sequence, and the chain-gap check
// skips such a version because its stamp no longer names its successor -- so a merge through one
// would not notice a later version going missing, and a read could succeed stale. Once a read has
// merged through one, no shard treats collapses as anything but writes: the stale read may decide
// a write to a key in another shard as well as its own.
func TestCollapseNotMappedAfterAMergeThroughARetiredVersion(t *testing.T) {
	for _, tc := range []struct {
		name      string
		sameShard bool
	}{{"same shard", true}, {"other shard", false}} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := openDelta(t, 16)
			defer c.Close()
			key := []byte("k.0")
			seedPatched(t, c, "k.0")
			patchInt(t, c, "k.0", "Other", 7)
			sh := c.shards[c.shardOf(key, c.h.Hash(key))]
			// The key the transaction writes: k.0 itself, or one in another shard.
			target := key
			if !tc.sameShard {
				for i := 0; ; i++ {
					k := []byte(fmt.Sprintf("b.%d", i))
					if c.shards[c.shardOf(k, c.h.Hash(k))] != sh {
						target = k
						break
					}
				}
				seedPatched(t, c, string(target))
			}

			// Retire the chain's whole record at its own sequence, as recovery does.
			retired := false
			sh.mu.Lock()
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
					if !recIsMarker(seg.data, o) && !recIsDelta(seg.data, o) && bytes.Equal(recKey(seg.data, o), key) {
						setRecSuperseded(seg.data, o, recSeq(seg.data, o))
						retired = true
					}
					off += int(total)
				}
			}
			sh.mu.Unlock()
			if !retired {
				t.Fatal("found no whole record of k.0 to retire")
			}

			tx := c.Begin()
			if _, ok := tx.Get(key); !ok {
				t.Fatal("k.0 does not read through the retired version")
			}
			for _, other := range c.shards {
				if !other.retiredSeen() {
					t.Fatal("a merge through a retired version was not noticed by every shard")
				}
			}
			bufferWrite(tx, "patch", target)
			c.collapseLiveChains(false)
			if c.endsInDelta(target) {
				t.Fatal("the collapse did not run")
			}
			if r := tx.Commit(); !r.Conflicted() {
				t.Fatalf("a collapse was mapped after a read that may be stale: %+v", r)
			}
		})
	}
}

// A redacted transaction composes a patch that removes an attribute whole at commit, without the
// data key, by reading at its snapshot. When that read misses, the transaction's other writes must
// be strict, as for a keyed composition's miss.
func TestCollapseKeylessCompositionMissIsSuspect(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	_, dk := deriveDataKey(t)
	c, err := Open(Options{Dir: t.TempDir(), Shards: 1, SegmentSize: 1 << 16, DeltaMax: 16, DataKey: dk})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if !c.SealsValues() {
		t.Skip("store does not seal values")
	}
	sh := c.shards[0]
	a, b := []byte("a.0"), []byte("b.0")
	seedPatched(t, c, "a.0")
	seedPatched(t, c, "b.0")

	tx := c.BeginRedacted()
	tx.Has([]byte("other"))

	deleteAll(t, c, fillUntilRoll(t, c, sh, "f"))
	if c.endsInDelta(a) || c.endsInDelta(b) {
		t.Fatal("the seal did not collapse both keys")
	}
	if c.Compact() == 0 {
		t.Fatal("compaction reclaimed nothing")
	}
	p := classad.New()
	p.InsertAttr("Mark", int64(1))
	tx.PatchAttrs(a, p, []string{"Pad00"}) // a removal: composed whole at commit, keyless
	tx.Put(b, jobAd(9, nil))
	r := tx.Commit()
	if len(r.Unapplied) != 1 || string(r.Unapplied[0]) != "a.0" {
		t.Fatalf("a.0's keyless composition did not miss: %+v", r)
	}
	if len(r.Conflicts) != 1 || string(r.Conflicts[0]) != "b.0" {
		t.Fatalf("b.0 committed beside a keyless composition that missed a.0: %+v", r)
	}
}
