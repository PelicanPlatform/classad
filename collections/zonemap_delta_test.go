package collections

import (
	"fmt"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections/vm"
)

// TestZoneMapDoesNotBoundWhatADeltaInherits: a delta record holds only the attributes its write
// changed, and inherits the rest from its base. A zone map built from the delta's own bytes found
// none of the inherited values and left them out of the segment's range, so a read at a snapshot
// that sees the delta -- a paged read resumed from an older cursor -- pruned the segment and lost
// the record.
//
// The key's whole record (ClusterId=5) is sealed into an early segment; a patch writes a delta for
// it into the next one, and the snapshot is taken there. Filler with large ClusterIds then seals
// that segment, whose zone map is computed at seal, and the seal's collapse writes the key's whole
// record again, superseding the delta above the snapshot. At the snapshot the delta is the key's
// visible version, so `ClusterId < 10` has to find it.
func TestZoneMapDoesNotBoundWhatADeltaInherits(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	c, err := Open(Options{Dir: t.TempDir(), Shards: 1, SegmentSize: 1 << 12, DeltaMax: 8,
		ValueAttrs: []string{"ClusterId"}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	sh := c.shards[0]
	put := func(key string, cluster int) {
		t.Helper()
		ad, perr := classad.Parse(fmt.Sprintf(`[ ClusterId=%d; JobStatus=1; Cmd="/bin/sleep"; Pad="%0100d" ]`, cluster, cluster))
		if perr != nil {
			t.Fatal(perr)
		}
		if perr := c.Put([]byte(key), ad); perr != nil {
			t.Fatal(perr)
		}
	}
	fill := 0
	sealActive := func() {
		t.Helper()
		sh.mu.RLock()
		act := sh.act
		sh.mu.RUnlock()
		for {
			sh.mu.RLock()
			moved := sh.act != act
			sh.mu.RUnlock()
			if moved {
				return
			}
			put(fmt.Sprintf("fill%d", fill), 1000+fill)
			fill++
		}
	}

	put("k", 5)
	sealActive() // k's whole record is now in a sealed segment
	patch := classad.New()
	patch.InsertAttr("JobStatus", int64(2))
	tx := c.Begin()
	tx.PatchAttrs([]byte("k"), patch, nil)
	if res := tx.Commit(); res.Committed != 1 {
		t.Fatalf("the patch did not commit: %+v", res)
	}
	sh.mu.RLock()
	s0 := sh.commitSeq
	deltaSeg := sh.act
	sh.mu.RUnlock()
	sealActive() // the delta's segment seals (zone map computed) and the collapse supersedes it

	sh.mu.RLock()
	z := deltaSeg.zones
	sh.mu.RUnlock()
	if r, ok := z[c.intern.Intern("ClusterId")]; ok && r.Min > 5 {
		t.Errorf("the delta's segment has a ClusterId zone [%v,%v] that leaves out the 5 its delta inherits", r.Min, r.Max)
	}

	q, err := vm.Parse(`ClusterId < 10`)
	if err != nil {
		t.Fatal(err)
	}
	rows, page := c.QueryRawFromSeq(q, []string{"ClusterId", "JobStatus"}, SeqCursor{Shard: 0, Snapshot: s0}, 0)
	var got []string
	for ra := range rows {
		got = append(got, rawSig(ra))
	}
	if page.Err != nil {
		t.Fatal(page.Err)
	}
	if len(got) != 1 {
		t.Fatalf("a read at snapshot %d of ClusterId < 10 returned %q, want k with JobStatus = 2", s0, got)
	}
}
