package collections

import (
	"sync"
	"testing"
	"time"
)

// TestColumnarizeCarriesTheCurrentTimeProof: a columnarized segment holds exactly its source's
// records, so it holds the source's CurrentTime proof from the moment the swap makes it visible. It
// used to start with none and get one only from the sidecar written after the swap. Job ads name
// CurrentTime in their expressions, which puts the name in every interned dictionary, so the dictionary
// could not prove it either. A CurrentTime query in that window walked the segment, or declined its
// folded count path on a store that had been proven a moment before. CI caught it as an intermittent
// "count declined on a proven store" in TestCurrentTimeFoldArchive.
//
// Not parallel: colSwapHook is a package variable.
func TestColumnarizeCarriesTheCurrentTimeProof(t *testing.T) {
	now := time.Now().Unix()
	const n = 600
	a, err := CreateArchive(ArchiveOptions{Dir: t.TempDir(), SegmentSize: 1 << 14,
		ValueAttrs: []string{"CompletionDate"}, ZoneAttrs: []string{"CompletionDate"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	for i := 0; i < n; i++ {
		if e := a.Append(mustAdOld(t, ctAd(now, i, n, ""))); e != nil {
			t.Fatal(e)
		}
	}

	var mu sync.Mutex
	var swapped, unproven []uint32
	colSwapHook = func(dst *segment) {
		mu.Lock()
		defer mu.Unlock()
		swapped = append(swapped, dst.id)
		if !dst.ctProven(dst.used) {
			unproven = append(unproven, dst.id)
		}
	}
	defer func() { colSwapHook = nil }()

	// The write path proved every record it appended (segCT.track). Enabling the schema scan hands the
	// sealed segments to the seal-time worker, which replaces each with a columnar copy.
	if !a.BuildAndEnableSchemaScan(n, 8) {
		t.Fatal("schema scan not enabled")
	}
	a.c.waitColSeal()

	mu.Lock()
	defer mu.Unlock()
	if len(swapped) == 0 {
		t.Fatal("no segment was columnarized, so the window was never reached")
	}
	if len(unproven) > 0 {
		t.Errorf("segments %v were visible and unproven between the swap and their sidecar (of %d swapped)", unproven, len(swapped))
	}
	t.Logf("%d segments swapped", len(swapped))
}
