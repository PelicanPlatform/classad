package collections

import (
	"testing"

	"github.com/PelicanPlatform/classad/collections/vm"
)

// colblkSnapshot maps every segment of c to its current columnar block.
func colblkSnapshot(c *Collection) map[*segment]*colSegment {
	out := map[*segment]*colSegment{}
	for _, sh := range c.shards {
		sh.mu.RLock()
		for _, seg := range sh.segs {
			if seg != nil {
				out[seg] = seg.colblk.Load()
			}
		}
		sh.mu.RUnlock()
	}
	return out
}

// walkComputedIDs is the walk computedFieldIDs replaced: the computed field ids of every current
// segment's block, or with since set, of only the blocks installed since that snapshot.
func walkComputedIDs(c *Collection, since map[*segment]*colSegment) map[uint32]struct{} {
	out := map[uint32]struct{}{}
	for seg, cs := range colblkSnapshot(c) {
		if cs == nil {
			continue
		}
		if since != nil {
			if old, ok := since[seg]; ok && old == cs {
				continue
			}
		}
		forEachComputedFieldID(cs, func(id uint32) { out[id] = struct{}{} })
	}
	return out
}

// requireComputedCovered fails unless every field the blocks installed since the snapshot (every
// current block, with since nil) keep computed values for is in c's computed-field set, and returns
// how many fields that was.
func requireComputedCovered(t *testing.T, c *Collection, stage string, since map[*segment]*colSegment) int {
	t.Helper()
	have := c.computedFieldIDs()
	walked := walkComputedIDs(c, since)
	for id := range walked {
		if _, ok := have[id]; !ok {
			name, _ := c.intern.Name(id)
			t.Errorf("%s: field %q (id %d) is computed in a segment but missing from the computed-field set", stage, name, id)
		}
	}
	return len(walked)
}

// requireKeylessHides checks that a read not entitled to sealed values of MemDouble, by name or by
// constraint, declines the columns while computed values are untrusted, and that one of ProcId (never
// computed) does not.
func requireKeylessHides(t *testing.T, c *Collection, stage string) {
	t.Helper()
	if c.computedTrusted() {
		t.Fatalf("%s: fixture: computed values are trusted, so nothing is hidden", stage)
	}
	if !c.keylessComputedHides(nil, "MemDouble") {
		t.Errorf("%s: a read of MemDouble is answered from untrusted computed values", stage)
	}
	if !c.keylessComputedHides(mustParseQ(t, "MemDouble > 2000"), "ProcId") {
		t.Errorf("%s: a constraint on MemDouble is answered from untrusted computed values", stage)
	}
	if c.keylessComputedHides(mustParseQ(t, "ProcId > 2"), "ProcId") {
		t.Errorf("%s: a read of ProcId alone declines the columns", stage)
	}
}

// computedIDsStore opens the parity records, interned, under a policy that leaves RequestMemory in
// the clear, so columnarizing them keeps computed values of MemDouble = RequestMemory * 2. The
// seal-time worker is off unless a subtest turns it on.
func computedIDsStore(t *testing.T, dir string) *Collection {
	t.Helper()
	opts := sealedParityOpts(dir)
	opts.EncryptedAttrs = nil
	c, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	quiesceColSeal(c)
	sealedPut(t, c, 0, sealedParityN)
	internAll(c)
	return c
}

// TestComputedFieldIDsCoverEveryInstall: the computed-field set keylessComputedHides reads must hold
// every field a block installed in the collection keeps computed values for, whichever path installed
// it -- or a read not entitled to sealed values is answered from them. Each subtest clears the set,
// drives one install path, and requires every block that path installed to be covered; then widens the
// policy and requires the keyless reads of a computed field to decline the columns.
func TestComputedFieldIDsCoverEveryInstall(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	widen := func(t *testing.T, c *Collection, stage string) {
		t.Helper()
		if err := c.SetEncryptedAttrs([]string{"RequestMemory"}); err != nil {
			t.Fatal(err)
		}
		requireKeylessHides(t, c, stage)
	}
	// install runs one path against a store whose set was cleared, and requires what it installed to be
	// covered -- and to keep computed values, or the subtest proves nothing.
	install := func(t *testing.T, c *Collection, stage string, run func()) {
		t.Helper()
		c.computedIDs.Store(nil)
		before := colblkSnapshot(c)
		run()
		if n := requireComputedCovered(t, c, stage, before); n == 0 {
			t.Fatalf("%s: fixture: the path installed no block with computed values", stage)
		}
	}

	t.Run("convert", func(t *testing.T) {
		t.Parallel()
		c := computedIDsStore(t, t.TempDir())
		installFixtureSchema(t, c)
		install(t, c, "ColumnarizeSealed", func() { c.ColumnarizeSealed() })
		widen(t, c, "convert")
	})

	t.Run("seal", func(t *testing.T) {
		t.Parallel()
		c := computedIDsStore(t, t.TempDir())
		installFixtureSchema(t, c)
		c.colSealMode.Store(int32(colSealInline))
		install(t, c, "seal-time columnarize", func() {
			sealedPut(t, c, sealedParityN, 2*sealedParityN)
			c.waitColSeal()
		})
		widen(t, c, "seal")
	})

	// A compaction or rewrite leaves row segments; their computed values come back when they are
	// columnarized again.
	for _, rw := range []struct {
		name string
		run  func(c *Collection)
	}{
		{"compact", func(c *Collection) { internAll(c); c.ColumnarizeSealed() }},
		{"rewrite", func(c *Collection) { c.Rewrite(); c.ColumnarizeSealed() }},
	} {
		t.Run(rw.name, func(t *testing.T) {
			t.Parallel()
			c := computedIDsStore(t, t.TempDir())
			if !c.BuildAndEnableSchemaScan(2000, 8) {
				t.Fatal("no columnar schema derived")
			}
			if len(c.computedFieldIDs()) == 0 {
				t.Fatal("fixture: columnarizing kept no computed value")
			}
			install(t, c, rw.name, func() { rw.run(c) })
			widen(t, c, rw.name)
		})
	}

	// A sidecar block is built without computed values today. Its installs still go through the set,
	// so this only pins that they stay covered if that changes.
	t.Run("sidecar", func(t *testing.T) {
		t.Parallel()
		c := computedIDsStore(t, t.TempDir())
		installFixtureSchema(t, c)
		st := c.schemaScan.Load()
		before := colblkSnapshot(c)
		c.coverSealedSegments(st.schema, st.hot)
		built := 0
		for seg, cs := range colblkSnapshot(c) {
			if cs != nil && before[seg] != cs {
				built++
			}
		}
		if built == 0 {
			t.Fatal("fixture: no sidecar block was built")
		}
		requireComputedCovered(t, c, "sidecar", before)
	})

	t.Run("archive", func(t *testing.T) {
		t.Parallel()
		key := sealedParityOpts("").DataKey
		opts := ArchiveOptions{Dir: t.TempDir(), SegmentSize: 1 << 14, DataKey: key}
		a, err := CreateArchive(opts)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < sealedParityN; i++ {
			if err = a.Append(mustAd(t, sealedParityAd(i, false))); err != nil {
				t.Fatal(err)
			}
		}
		if !a.BuildAndEnableSchemaScan(2000, 8) {
			t.Fatal("no columnar schema derived")
		}
		if len(a.c.computedFieldIDs()) == 0 {
			t.Fatal("fixture: columnarizing kept no computed value")
		}
		install(t, a.c, "archive merge", func() {
			a.MergePass(MergeOptions{TargetSegments: 2, TriggerSegments: 3, MinMergeBytes: 1, KeepRecent: 1, MaxRun: 64})
			a.c.ColumnarizeSealed()
		})
		if err = a.Close(); err != nil {
			t.Fatal(err)
		}
		opts.EncryptedAttrs = []string{"RequestMemory"}
		if a, err = OpenArchive(opts); err != nil {
			t.Fatal(err)
		}
		defer a.Close()
		if n := requireComputedCovered(t, a.c, "archive reopen", nil); n == 0 {
			t.Fatal("archive reopen: fixture: no segment keeps computed values after the reopen")
		}
		requireKeylessHides(t, a.c, "archive reopen")
	})

	t.Run("reopen", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		opts := sealedParityOpts(dir)
		opts.EncryptedAttrs = nil
		c, err := Open(opts)
		if err != nil {
			t.Fatal(err)
		}
		quiesceColSeal(c)
		sealedPut(t, c, 0, sealedParityN)
		internAll(c)
		if !c.BuildAndEnableSchemaScan(2000, 8) {
			t.Fatal("no columnar schema derived")
		}
		c.ColumnarizeSealed()
		if err = c.Close(); err != nil {
			t.Fatal(err)
		}
		// Reopened under the widened policy: the computed values were kept under the old one, and a
		// store with records opens uncertified.
		opts.EncryptedAttrs = []string{"RequestMemory"}
		c, err = Open(opts)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if n := requireComputedCovered(t, c, "reopen", nil); n == 0 {
			t.Fatal("reopen: fixture: no segment keeps computed values after the reopen")
		}
		requireKeylessHides(t, c, "reopen")
	})
}

// TestComputedFieldIDsNeverShrink: retiring every block leaves the set as it was. A field no segment
// still computes costs a read its columns; dropping one some segment still computes would leak.
func TestComputedFieldIDsNeverShrink(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	t.Parallel()
	c := computedIDsStore(t, t.TempDir())
	if !c.BuildAndEnableSchemaScan(2000, 8) {
		t.Fatal("no columnar schema derived")
	}
	c.ColumnarizeSealed()
	want := len(c.computedFieldIDs())
	if want == 0 {
		t.Fatal("fixture: no computed field")
	}
	c.Truncate()
	if got := len(c.computedFieldIDs()); got != want {
		t.Errorf("after Truncate the set holds %d fields, want %d", got, want)
	}
}

// BenchmarkKeylessComputedHides measures the per-query cost of deciding whether a keyless read of a
// computed field must decline the columns, while computed values are untrusted, on a store of about a
// thousand columnar segments. "walk" is the per-query walk the computed-field set replaced.
func BenchmarkKeylessComputedHides(b *testing.B) {
	if !mmapSupported {
		b.Skip("persistence is unix-only")
	}
	opts := sealedParityOpts(b.TempDir())
	opts.EncryptedAttrs = nil
	opts.Shards = 4
	opts.SegmentSize = 1 << 12
	c, err := Open(opts)
	if err != nil {
		b.Fatal(err)
	}
	defer c.Close()
	c.colSealMode.Store(int32(colSealOff))
	c.waitColSeal()
	const n = 12000
	for lo := 0; lo < n; lo += 2000 {
		sealedPut(b, c, lo, lo+2000)
	}
	internAll(c)
	if !c.BuildAndEnableSchemaScan(2000, 8) {
		b.Fatal("no columnar schema derived")
	}
	c.ColumnarizeSealed()
	if err = c.SetEncryptedAttrs([]string{"RequestMemory"}); err != nil {
		b.Fatal(err)
	}
	segs, blocks := 0, 0
	for _, cs := range colblkSnapshot(c) {
		if cs != nil {
			segs++
			blocks += len(cs.blocks)
		}
	}
	if c.computedTrusted() || len(c.computedFieldIDs()) == 0 {
		b.Fatal("fixture: computed values trusted, or none kept")
	}
	b.Logf("%d columnar segments, %d blocks", segs, blocks)
	q, err := vm.Parse(`ClusterId == 4242 && ProcId == 0`)
	if err != nil {
		b.Fatal(err)
	}
	names := []string{"ClusterId", "ProcId", "MemDouble", "Owner"}
	arms := func(b *testing.B) {
		b.Run("walk", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if !keylessHidesWith(c, walkComputedIDsLocked(c), q, names) {
					b.Fatal("MemDouble not hidden")
				}
			}
		})
		b.Run("cached", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if !c.keylessComputedHides(q, names...) {
					b.Fatal("MemDouble not hidden")
				}
			}
		})
	}
	b.Run("blocks=1", arms)
	// A production segment holds many row groups, each a block with its own computed entries. Each
	// segment's block list repeated stands in for that: the walk visits every block, and nothing in
	// this benchmark reads the rows.
	for seg, cs := range colblkSnapshot(c) {
		if cs == nil {
			continue
		}
		rep := make([]*columnarBlock, 0, 64*len(cs.blocks))
		for range 64 {
			rep = append(rep, cs.blocks...)
		}
		c.installColblk(seg, &colSegment{blocks: rep, offsB: cs.offsB, dictKeyed: cs.dictKeyed})
	}
	b.Run("blocks=64", arms)
}

// walkComputedIDsLocked is the replaced computedFieldIDs as it ran per query: every block of every
// segment of every shard, under the shard's read lock, into a fresh map.
func walkComputedIDsLocked(c *Collection) map[uint32]struct{} {
	var out map[uint32]struct{}
	for _, sh := range c.shards {
		sh.mu.RLock()
		for _, seg := range sh.segs {
			if seg == nil {
				continue
			}
			if cs := seg.colblk.Load(); cs != nil {
				forEachComputedFieldID(cs, func(id uint32) {
					if out == nil {
						out = map[uint32]struct{}{}
					}
					out[id] = struct{}{}
				})
			}
		}
		sh.mu.RUnlock()
	}
	return out
}

// keylessHidesWith is keylessComputedHides's decision against a given field set, as it read before the
// set was cached.
func keylessHidesWith(c *Collection, fields map[uint32]struct{}, q *vm.Query, names []string) bool {
	if len(fields) == 0 {
		return false
	}
	has := func(name string) bool {
		id, ok := c.intern.LookupID(name)
		if !ok {
			return false
		}
		_, computed := fields[id]
		return computed
	}
	for _, n := range names {
		if has(n) {
			return true
		}
	}
	rp := q.ReadPlan()
	if !rp.PartialSafe {
		return true
	}
	for _, n := range rp.Seeds {
		if has(n) {
			return true
		}
	}
	return false
}
