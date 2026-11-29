package collections

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// widenFixture opens an encryption-at-rest collection whose policy seals only the private attributes,
// writes n job ads holding Owner (owner(i)) in the clear, and commits a schema carrying Owner without
// columnarizing anything, so every segment a test then converts is converted after it widens the
// policy.
func widenFixture(t *testing.T, dir string, n int, owner func(int) string) *Collection {
	t.Helper()
	_, dataKey := deriveDataKey(t)
	c, err := Open(Options{Dir: dir, Shards: 1, SegmentSize: 1 << 14, GroupSchemaCount: -1, DataKey: dataKey})
	if err != nil {
		t.Fatal(err)
	}
	for i := range n {
		ad := mustAd(t, fmt.Sprintf(`[ ClusterId = %d; ProcId = %d; Owner = %q; JobStatus = %d; RequestMemory = %d; Cmd = "/bin/sleep" ]`,
			i, i%10, owner(i), 1+i%5, (i%16)*1024))
		if err = c.Put([]byte(fmt.Sprintf("%d.0", i)), ad); err != nil {
			t.Fatal(err)
		}
	}
	s, hot, ok := c.deriveSchema(4096, 8)
	if !ok || !c.installSchemaScan(s, hot) {
		t.Fatal("no schema could be derived and installed")
	}
	if _, ok := c.schemaScan.Load().schema.byID[c.intern.Intern("Owner")]; !ok {
		t.Fatal("fixture: Owner is not a schema field")
	}
	if columnarSegmentsForTest(c) != 0 {
		t.Fatal("fixture: a segment was columnarized before the widen")
	}
	return c
}

// widenColumnarizeAll columnarizes every sealed segment through the backlog pass and checks it did.
func widenColumnarizeAll(t *testing.T, c *Collection) {
	t.Helper()
	if c.ColumnarizeSealed() == 0 {
		t.Fatal("the backlog pass converted nothing")
	}
	sealed := 0
	for _, sh := range c.shards {
		sh.mu.RLock()
		for _, seg := range sh.segs {
			if seg != nil && seg != sh.act && seg.used > 0 {
				sealed++
			}
		}
		sh.mu.RUnlock()
	}
	if col := columnarSegmentsForTest(c); col != sealed {
		t.Fatalf("%d of %d sealed segments columnarized", col, sealed)
	}
}

// TestColumnarizeAfterPolicyWidenKeepsValues: a segment holding values in the clear for an attribute the
// sealing policy has since been widened to cover is columnarized without losing that attribute. The
// canonical form the columns are built from re-seals the value, the stored form holds it as a literal,
// and deciding "is this in a column" from each form separately had the column leave it out and the
// remnant strip it: every record of the segment lost it, from every read path.
func TestColumnarizeAfterPolicyWidenKeepsValues(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	for _, interned := range []bool{false, true} {
		t.Run(fmt.Sprintf("interned=%v", interned), func(t *testing.T) {
			testWidenKeepsValues(t, interned)
		})
	}
}

// testWidenKeepsValues is TestColumnarizeAfterPolicyWidenKeepsValues over inline segments, whose records
// reach the columns through the transcode that copies values as stored, or over interned ones (by
// compaction), whose records reach them through the decode that re-seals what the policy names.
func testWidenKeepsValues(t *testing.T, interned bool) {
	const n = 1500
	owner := func(i int) string { return fmt.Sprintf("user%d", i%7) }
	c := widenFixture(t, t.TempDir(), n, owner)
	defer c.Close()
	if interned {
		internAll(c)
		if columnarSegmentsForTest(c) != 0 {
			t.Fatal("fixture: compaction columnarized a segment")
		}
	}
	if err := c.SetEncryptedAttrs([]string{"Owner"}); err != nil {
		t.Fatal(err)
	}
	widenColumnarizeAll(t, c)
	lost := 0
	for i := range n {
		ad, ok := c.Get([]byte(fmt.Sprintf("%d.0", i)))
		if !ok {
			t.Fatalf("%d.0 missing", i)
		}
		if got, _ := ad.EvaluateAttrString("Owner"); got != owner(i) {
			lost++
			if lost <= 3 {
				t.Errorf("%d.0: Owner = %q, want %q", i, got, owner(i))
			}
		}
	}
	if lost > 0 {
		t.Errorf("%d of %d records lost Owner", lost, n)
	}
	want := 0
	for i := range n {
		if i%7 == 3 {
			want++
		}
	}
	got := 0
	for range c.Query(mustQuery(t, `Owner == "user3"`)) {
		got++
	}
	if got != want {
		t.Errorf(`Owner == "user3": %d records, want %d`, got, want)
	}
}

// TestColumnarizeAfterPolicyWidenWritesNoPlaintextColumn: once the sealing policy covers an attribute,
// columnarizing a segment that still holds that attribute's values in the clear writes none of them into
// a column or a sidecar. They stay in the records, as written, until a migration seals them; a fresh
// column of them would be a new plaintext copy on disk of values the policy says are secret, with every
// read still correct.
//
// The columns are read back decompressed (every block's record reconstruction), because their regions
// are compressed and a plaintext value there is not a byte substring of the file. Sidecar files are
// scanned raw. The records themselves are not scanned: their clear values are the legacy ones this
// leaves alone.
func TestColumnarizeAfterPolicyWidenWritesNoPlaintextColumn(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	const n = 1500
	dir := t.TempDir()
	owner := func(i int) string { return fmt.Sprintf("widened-owner-%d", i%5) }
	c := widenFixture(t, dir, n, owner)
	if err := c.SetEncryptedAttrs([]string{"Owner"}); err != nil {
		t.Fatal(err)
	}
	widenColumnarizeAll(t, c)
	for i := range n {
		ad, ok := c.Get([]byte(fmt.Sprintf("%d.0", i)))
		if !ok {
			t.Fatalf("%d.0 missing", i)
		}
		if got, _ := ad.EvaluateAttrString("Owner"); got != owner(i) {
			t.Fatalf("%d.0: Owner = %q, want %q", i, got, owner(i))
		}
	}
	inColumns := 0
	for _, sh := range c.shards {
		segs := sh.pinSealed(func(seg *segment) bool { return seg.columnarized() })
		for _, seg := range segs {
			cs := seg.colblk.Load()
			if cs == nil {
				continue
			}
			for _, b := range cs.blocks {
				for k := 0; k < b.n; k++ {
					w, err := b.reconstruct(k, nil)
					if err != nil {
						unpinAll(segs)
						t.Fatalf("segment %d: %v", seg.id, err)
					}
					if bytes.Contains(w, []byte("widened-owner-")) {
						inColumns++
					}
				}
			}
		}
		unpinAll(segs)
	}
	if inColumns != 0 {
		t.Errorf("%d column rows hold a widened attribute's value in the clear", inColumns)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	var sidecars []string
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, werr error) error {
		if werr != nil || d.IsDir() || !strings.HasSuffix(p, ".idx") {
			return werr
		}
		b, rerr := os.ReadFile(p)
		if rerr != nil {
			return rerr
		}
		if bytes.Contains(b, []byte("widened-owner-")) {
			sidecars = append(sidecars, d.Name())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(sidecars) != 0 {
		t.Errorf("sidecars hold a widened attribute's value in the clear: %v", sidecars)
	}
}
