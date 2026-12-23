package collections

import (
	"fmt"
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
)

// TestAppendBatchSpanningSegmentsSurvivesReopen: one Update batch on an append-only collection
// commits every ad at a single seq, and its ads carry no key. A batch larger than a segment fills
// several segments whose seq range is just that seq, and once columnarized their records are
// stripped of their bodies. Every ad in the batch is distinct; a reopen must bring back all of them.
func TestAppendBatchSpanningSegmentsSurvivesReopen(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	dir := t.TempDir()
	opts := Options{Dir: dir, Shards: 1, SegmentSize: 1 << 12, GroupSchemaCount: -1,
		ColumnarSegmentBudget: 1 << 20, AppendOnly: true}
	c, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	const n = 400
	batch := make([]AdUpdate, 0, n)
	for i := range n {
		ad, perr := classad.ParseOld(fmt.Sprintf("ClusterId = %d\nOwner = \"u%d\"\nPad = %q", i, i%7, strings.Repeat("x", 40)))
		if perr != nil {
			t.Fatal(perr)
		}
		batch = append(batch, AdUpdate{Key: nil, Ad: ad})
	}
	if err = c.Update(batch); err != nil {
		t.Fatal(err)
	}
	// A second, ordinary append so the batch's last segment is sealed too.
	ad, _ := classad.ParseOld("ClusterId = 100000\nOwner = \"z\"")
	if err = c.Put(nil, ad); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		c.BuildAndEnableSchemaScan(4096, 8)
	}
	sh := c.shards[0]
	sh.mu.RLock()
	sameSeq, col := 0, 0
	for _, s := range sh.segs {
		if s != nil && s != sh.act && s.minSeq == s.maxSeq {
			sameSeq++
			if s.columnarized() {
				col++
			}
		}
	}
	sh.mu.RUnlock()
	if sameSeq < 2 || col == 0 {
		t.Fatalf("fixture: %d sealed segments hold only the batch's seq, %d of them columnar; want >=2 and >=1", sameSeq, col)
	}
	if got, scanned := c.Len(), countScan(c); got != n+1 || scanned != n+1 {
		t.Fatalf("before reopen: Len %d, scan %d, want %d", got, scanned, n+1)
	}
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}

	c2, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	if got, scanned := c2.Len(), countScan(c2); got != n+1 || scanned != n+1 {
		t.Fatalf("after reopen: Len %d, scan %d, want %d", got, scanned, n+1)
	}
}

func countScan(c *Collection) int {
	k := 0
	for range c.Scan() {
		k++
	}
	return k
}
