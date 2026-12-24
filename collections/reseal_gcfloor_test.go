package collections

import (
	"errors"
	"fmt"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
)

// openResealable writes a store without a data key, lets setup fill it, and reopens it with one,
// which gives MigrateSealedAttrs every segment holding a ClaimId to reseal.
func openResealable(t *testing.T, opts Options, setup func(c *Collection)) *Collection {
	t.Helper()
	opts.Dir = t.TempDir()
	pre, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	setup(pre)
	if err = pre.Close(); err != nil {
		t.Fatal(err)
	}
	_, opts.DataKey = deriveDataKey(t)
	c, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// A reseal drops superseded delta records. When the record a delete superseded is one, the delete's
// only evidence goes with it, so the reseal must raise gcFloor: a write from a snapshot older than
// the delete then conflicts rather than bringing the key back.
func TestResealKeepsDeleteEvidence(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	key := []byte("k.0")
	c := openResealable(t, Options{Shards: 1, SegmentSize: 1 << 16, DeltaMax: 16}, func(pre *Collection) {
		tx := pre.Begin()
		tx.Put(key, mustAd(t, `[ClusterId=1; JobStatus=1; ClaimId="reseal-delete"]`))
		if r := tx.Commit(); r.Committed != 1 {
			t.Fatalf("seed: %+v", r)
		}
		p := classad.New()
		p.InsertAttr("JobStatus", int64(4))
		tx = pre.Begin()
		tx.PatchAttrs(key, p, nil)
		if r := tx.Commit(); r.Committed != 1 {
			t.Fatalf("patch: %+v", r)
		}
		if !pre.endsInDelta(key) {
			t.Fatal("k.0 does not end in a delta")
		}
	})
	defer c.Close()

	tx := c.Begin()
	tx.Has([]byte("other")) // the snapshot, before the delete

	del := c.Begin()
	del.Delete(key)
	if r := del.Commit(); r.Committed != 1 {
		t.Fatalf("delete: %+v", r)
	}
	before := resealDroppedDeltas.Load()
	c.MigrateSealedAttrs(1)
	if resealDroppedDeltas.Load() == before {
		t.Fatal("the reseal dropped no delta: the state under test was not created")
	}

	tx.Put(key, mustAd(t, `[ClusterId=9]`)) // a blind write from before the delete
	if r := tx.Commit(); len(r.Conflicts) != 1 {
		t.Fatalf("a write from before a delete committed after the reseal dropped its evidence: %+v", r)
	}
	if ad, ok := c.Get(key); ok {
		t.Fatalf("k.0 was deleted and came back: %v", ad)
	}
}

// A paged read whose snapshot could see a delta the reseal dropped is refused on resume, as it is
// after compaction or columnarization drops one.
func TestSeqCursorResealDropRaisesFloor(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	const n = 30
	c := openResealable(t, Options{Shards: 1, SegmentSize: 1 << 16, DeltaMax: 16, SeqCursorLease: -1}, func(pre *Collection) {
		tx := pre.Begin()
		for i := range n {
			tx.Put([]byte(fmt.Sprintf("%d.0", i)), mustAd(t, fmt.Sprintf(`[Id=%d; JobStatus=1; ClaimId="cursor-%d"]`, i, i)))
		}
		if r := tx.Commit(); r.Committed != n {
			t.Fatalf("seed: %+v", r)
		}
		for i := range n {
			patchInt(t, pre, fmt.Sprintf("%d.0", i), "JobStatus", 2)
		}
	})
	defer c.Close()

	seq, page := c.QueryRawFromSeq(nil, nil, SeqCursor{}, 5)
	for range seq {
	}
	if page.Err != nil || !page.More {
		t.Fatalf("first page: err %v more %v", page.Err, page.More)
	}

	c.collapseLiveChains(true) // supersedes every delta after the cursor's snapshot
	before := resealDroppedDeltas.Load()
	c.MigrateSealedAttrs(1)
	if resealDroppedDeltas.Load() == before {
		t.Fatal("the reseal dropped no delta: the state under test was not created")
	}

	seq, resumed := c.QueryRawFromSeq(nil, nil, page.Next, 5)
	for range seq {
		t.Fatal("a cursor from before the reseal yielded a row")
	}
	if !errors.Is(resumed.Err, ErrSeqCursorExpired) {
		t.Fatalf("err %v, want ErrSeqCursorExpired", resumed.Err)
	}
}

// A reseal rewrites only the segments holding an unsealed value. When a chain's earlier delta sits
// in such a segment and a later delta of the same superseded chain sits in one it does not
// rewrite, the reseal drops the earlier delta and keeps the later one. A snapshot between the later
// delta and the chain's collapse reads the later delta, finds a gap, and does not see the key, far
// above the dropped delta's own stamp. A cursor at that snapshot must be refused, not resumed
// without the key.
func TestSeqCursorPartialResealRaisesFloor(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	key := []byte("k.0")
	const others = 12
	c := openResealable(t, Options{Shards: 1, SegmentSize: 1 << 16, DeltaMax: 16, SeqCursorLease: -1}, func(pre *Collection) {
		pre.collapsing.Store(true) // keep the seal from collapsing k.0
		sh := pre.shards[0]
		for i := range others {
			tx := pre.Begin()
			tx.Put([]byte(fmt.Sprintf("a.%02d", i)), jobAd(i, nil))
			tx.Commit()
		}
		tx := pre.Begin()
		tx.Put(key, mustAd(t, `[ClusterId=1; JobStatus=1; ClaimId="gap-1"]`))
		tx.Commit()
		p := classad.New()
		p.InsertAttrString("ClaimId", "gap-2") // the earlier delta: an unsealed value, in a segment the reseal rewrites
		tx = pre.Begin()
		tx.PatchAttrs(key, p, nil)
		tx.Commit()
		fillUntilRoll(t, pre, sh, "f")
		p2 := classad.New()
		p2.InsertAttr("JobStatus", int64(4)) // the later delta: nothing to seal, in a segment the reseal leaves
		tx = pre.Begin()
		tx.PatchAttrs(key, p2, nil)
		tx.Commit()
		if !pre.endsInDelta(key) {
			t.Fatal("k.0 does not end in a delta")
		}
	})
	defer c.Close()
	sh := c.shards[0]

	total := 0
	seq, page := c.QueryRawFromSeq(nil, nil, SeqCursor{}, 5)
	for range seq {
		total++
	}
	if page.Err != nil || !page.More {
		t.Fatalf("first page: err %v more %v", page.Err, page.More)
	}
	want := c.Len()

	fillUntilRoll(t, c, sh, "g") // seal the later delta's segment, so the collapse lands after it
	c.collapseLiveChains(true)
	if c.endsInDelta(key) {
		t.Fatal("collapse did not run")
	}
	before := resealDroppedDeltas.Load()
	c.MigrateSealedAttrs(1)
	if resealDroppedDeltas.Load() == before {
		t.Fatal("the reseal dropped no delta")
	}

	next := page.Next
	for {
		seq, p := c.QueryRawFromSeq(nil, nil, next, 5)
		for range seq {
			total++
		}
		if errors.Is(p.Err, ErrSeqCursorExpired) {
			return
		}
		if p.Err != nil {
			t.Fatalf("err %v", p.Err)
		}
		if !p.More {
			break
		}
		next = p.Next
	}
	t.Fatalf("a cursor from before the reseal resumed (%d rows of %d) instead of being refused", total, want)
}
