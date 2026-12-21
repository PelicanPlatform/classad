package collections

import (
	"testing"

	"github.com/PelicanPlatform/classad/classad"
)

// lostBaseStore leaves k.0 ending in a delta whose whole record is gone, as stores written by a
// reclaim without keepDeltaChainVersions are, and parks it as unresolved the way a collapse does.
func lostBaseStore(t *testing.T) *Collection {
	t.Helper()
	c, sh := openReclaimDelta(t)
	tx := c.Begin()
	tx.Put([]byte("k.0"), jobAd(1, nil))
	if r := tx.Commit(); r.Conflicted() {
		t.Fatal("seed conflicted")
	}
	deleteAll(t, c, fillUntilRoll(t, c, sh, "f"))
	patchInt(t, c, "k.0", "JobStatus", 4)
	reclaimIgnoresDeltaChains = true
	n := c.reclaimDeadShard(sh)
	reclaimIgnoresDeltaChains = false
	if n == 0 {
		c.Close()
		t.Fatal("no segment reclaimed: k.0's base is still there")
	}
	if _, ok := c.Get([]byte("k.0")); ok {
		c.Close()
		t.Fatal("k.0 still reads: the state under test was not created")
	}
	c.collapseLiveChains(true)
	if _, unresolved := parkedCount(c); unresolved != 1 {
		c.Close()
		t.Fatalf("%d keys unresolved, want k.0", unresolved)
	}
	// And refuses a patch, which is what leaves a sync writer unable to fix it that way.
	p := classad.New()
	p.InsertAttr("JobStatus", int64(5))
	tx = c.Begin()
	tx.PatchAttrs([]byte("k.0"), p, nil)
	if res := tx.Commit(); !res.HasUnapplied() {
		c.Close()
		t.Fatalf("a patch to k.0 was applied with its base gone: %+v", res)
	}
	return c
}

// A key whose chain lost its base is repaired by writing its whole ad: a whole write does not read
// or merge the old chain. Afterwards the key reads, takes patches, and is no longer parked.
func TestWholeWriteRepairsALostBaseKey(t *testing.T) {
	writes := map[string]func(*testing.T, *Collection, *classad.ClassAd){
		"Txn.Put": func(t *testing.T, c *Collection, ad *classad.ClassAd) {
			tx := c.Begin()
			tx.Put([]byte("k.0"), ad)
			if r := tx.Commit(); r.Committed != 1 {
				t.Fatalf("Txn.Put: %+v", r)
			}
		},
		"Txn.PutOld": func(t *testing.T, c *Collection, ad *classad.ClassAd) {
			tx := c.Begin()
			if !tx.PutOld([]byte("k.0"), ad.MarshalOld()) {
				t.Fatal("PutOld declined the fast path")
			}
			if r := tx.Commit(); r.Committed != 1 {
				t.Fatalf("Txn.PutOld: %+v", r)
			}
		},
		"Collection.Put": func(t *testing.T, c *Collection, ad *classad.ClassAd) {
			if err := c.Put([]byte("k.0"), ad); err != nil {
				t.Fatal(err)
			}
		},
		"Collection.UpdateOld": func(t *testing.T, c *Collection, ad *classad.ClassAd) {
			if err := c.UpdateOld([]OldAdUpdate{{Key: []byte("k.0"), Text: ad.MarshalOld()}}); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, write := range writes {
		t.Run(name, func(t *testing.T) {
			c := lostBaseStore(t)
			defer c.Close()
			c.rememberCollapse([]byte("k.0")) // parked for retry as well

			write(t, c, jobAd(1, map[string]int64{"JobStatus": 5}))

			if retry, unresolved := parkedCount(c); retry+unresolved != 0 {
				t.Errorf("k.0 still parked after its whole write (retry %d, unresolved %d)", retry, unresolved)
			}
			if v := getInt(t, c, "k.0", "JobStatus"); v != 5 {
				t.Errorf("JobStatus = %d, want 5", v)
			}
			patchInt(t, c, "k.0", "JobStatus", 6)
			if v := getInt(t, c, "k.0", "JobStatus"); v != 6 {
				t.Errorf("JobStatus = %d after a patch, want 6", v)
			}
			c.Compact()
			if v := getInt(t, c, "k.0", "ClusterId"); v != 1 {
				t.Errorf("ClusterId = %d after Compact, want 1", v)
			}
			if v := getInt(t, c, "k.0", "JobStatus"); v != 6 {
				t.Errorf("JobStatus = %d after Compact, want 6", v)
			}
		})
	}
}

// A delete removes a parked key from the sets too: there is nothing left of it to collapse.
func TestDeleteUnparksALostBaseKey(t *testing.T) {
	c := lostBaseStore(t)
	defer c.Close()
	if !c.Delete([]byte("k.0")) {
		t.Fatal("k.0 was not deleted")
	}
	if retry, unresolved := parkedCount(c); retry+unresolved != 0 {
		t.Errorf("k.0 still parked after its delete (retry %d, unresolved %d)", retry, unresolved)
	}
}
