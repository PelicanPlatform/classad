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
