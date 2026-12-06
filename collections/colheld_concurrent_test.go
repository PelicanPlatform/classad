package collections

import (
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// heldConcurrentStores builds the two segment kinds heldAttrBits serves: with a held section, and
// without one, whose first ask can share its pass with the schema fields' set.
func heldConcurrentStores(t *testing.T) map[string]remDictStore {
	t.Helper()
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	s := remDictShape{name: "archive", archive: true, rowGroup: 2000}
	return map[string]remDictStore{
		"section":    buildRemDictStore(t, s, 1, 1500, remDictAd, nil),
		"no-section": buildHeldOffStore(t, s, 1, 1500, remDictAd),
	}
}

// heldNonSchemaIDs returns the ids of the remDictAd attributes that are not schema fields of cs.
func heldNonSchemaIDs(t *testing.T, c *Collection, cs *colSegment) []uint32 {
	t.Helper()
	var ids []uint32
	for _, name := range []string{"Stats", "Lst", "Rare"} {
		if id, ok := c.intern.LookupID(name); ok && !cs.isSchemaField(id) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		t.Fatal("no non-schema attribute to ask about")
	}
	return ids
}

// TestHeldAttrBitsDoesNotWaitOnAnotherPass: a query asking for a segment's held bitmap does not
// wait while another query's remnant pass over the same segment is in progress -- it gets its
// answer, and the two agree.
func TestHeldAttrBitsDoesNotWaitOnAnotherPass(t *testing.T) {
	for name, st := range heldConcurrentStores(t) {
		t.Run(name, func(t *testing.T) {
			cs := heldStoreSegments(st.c)[0]
			// A segment with no held section learns its schema fields' set in its first pass, under
			// a once every reader of it waits on; learn it first, so the passes below are the
			// attributes' own.
			cs.held()
			id := heldNonSchemaIDs(t, st.c, cs)[0]

			var calls atomic.Int32
			entered, release := make(chan struct{}), make(chan struct{})
			heldAttrWalkHook = func() {
				if calls.Add(1) == 1 {
					close(entered)
					<-release
				}
			}
			defer func() { heldAttrWalkHook = nil }()

			first := make(chan []uint64, 1)
			go func() {
				bits, _ := cs.heldAttrBits(id, nil)
				first <- bits
			}()
			<-entered // the first query is inside its pass

			second := make(chan []uint64, 1)
			go func() {
				bits, _ := cs.heldAttrBits(id, nil)
				second <- bits
			}()
			var got2 []uint64
			select {
			case got2 = <-second:
			case <-time.After(30 * time.Second):
				close(release)
				<-first
				t.Fatal("the second query waited for the first one's remnant pass")
			}
			close(release)
			got1 := <-first
			if !slices.Equal(got1, got2) {
				t.Fatal("the two passes disagree")
			}
			if again, _ := cs.heldAttrBits(id, nil); !slices.Equal(again, got1) {
				t.Fatal("the installed bitmap is not the one both passes built")
			}
		})
	}
}

// TestHeldAttrBitsConcurrent: many queries asking for held bitmaps of the same segments at once all
// get the bitmap a lone ask gets. Run under -race.
func TestHeldAttrBitsConcurrent(t *testing.T) {
	for name, st := range heldConcurrentStores(t) {
		t.Run(name, func(t *testing.T) {
			segs := heldStoreSegments(st.c)
			ids := heldNonSchemaIDs(t, st.c, segs[0])
			// The reference: each segment's remnants walked directly, before any ask.
			want := map[*colSegment]map[uint32][]uint64{}
			for _, cs := range segs {
				want[cs] = map[uint32][]uint64{}
				for _, id := range ids {
					want[cs][id] = make([]uint64, (cs.offsLen()+63)/64)
				}
				if !cs.walkRemnants(func(i int, gid uint32) {
					if bits, asked := want[cs][gid]; asked {
						bits[i/64] |= 1 << uint(i%64)
					}
				}) {
					t.Fatal("the remnants could not be read")
				}
			}
			var wg sync.WaitGroup
			for g := 0; g < 16; g++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for _, cs := range segs {
						id := ids[g%len(ids)]
						bits, ok := cs.heldAttrBits(id, ids)
						if !ok {
							t.Error("the remnants could not be read")
							return
						}
						if !slices.Equal(bits, want[cs][id]) {
							t.Errorf("a concurrent ask got a different bitmap for attribute %d", id)
						}
						if g%2 == 0 {
							cs.held() // a reader of the schema fields' set, racing the shared pass
						}
					}
				}()
			}
			wg.Wait()
		})
	}
}
