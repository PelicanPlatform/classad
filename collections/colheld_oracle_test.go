package collections

import (
	"fmt"
	"math/bits"
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/collections/vm"
	"github.com/PelicanPlatform/classad/collections/wire"
)

// TestHeldEntryCodecExhaustive encodes every non-empty subset of every block of up to 12 records in
// every mode that can express it, and requires each to validate and to read back exactly that subset
// through heldFind, heldHas and heldEach. Then the same at the position-width switch (256/257 records)
// and the list limit (65536/65537), on subsets at the edges.
func TestHeldEntryCodecExhaustive(t *testing.T) {
	t.Parallel()
	check := func(n int, set []int) {
		t.Helper()
		bm := make([]byte, (n+7)/8)
		in := make(map[int]bool, len(set))
		for _, k := range set {
			setBit(bm, k)
			in[k] = true
		}
		c := len(set)
		for mode := heldAll; mode <= heldExcept; mode++ {
			if heldModeSize(mode, n, c) < 0 {
				continue
			}
			// Two entries, so the walk has to step over the first to find the second.
			var ents []byte
			ents = appendHeldEntryAs(ents, 2, n, bm, c, mode)
			ents = appendHeldEntryAs(ents, 0, n, bm, c, mode)
			if !heldEntriesValid(ents, n, 4) {
				t.Fatalf("n=%d mode=%d set=%v: does not validate", n, mode, set)
			}
			for _, ord := range []int{2, 3} {
				m, body, ok := heldFind(ents, n, ord)
				if !ok || m != mode {
					t.Fatalf("n=%d mode=%d set=%v ord=%d: found=%v mode=%d", n, mode, set, ord, ok, m)
				}
				for k := 0; k < n; k++ {
					if heldHas(m, body, n, k) != in[k] {
						t.Fatalf("n=%d mode=%d set=%v ord=%d: record %d held=%v", n, mode, set, ord, k, !in[k])
					}
				}
				var got []int
				heldEach(m, body, n, func(k int) bool { got = append(got, k); return true })
				if fmt.Sprint(got) != fmt.Sprint(set) {
					t.Fatalf("n=%d mode=%d set=%v ord=%d: heldEach gives %v", n, mode, set, ord, got)
				}
			}
			for _, ord := range []int{0, 1} {
				if _, _, ok := heldFind(ents, n, ord); ok {
					t.Fatalf("n=%d mode=%d: ordinal %d found", n, mode, ord)
				}
			}
		}
	}
	modesSeen := map[int]bool{}
	for n := 1; n <= 12; n++ {
		for mask := 1; mask < 1<<n; mask++ {
			var set []int
			for k := 0; k < n; k++ {
				if mask&(1<<k) != 0 {
					set = append(set, k)
				}
			}
			check(n, set)
			modesSeen[heldChooseMode(n, bits.OnesCount(uint(mask)))] = true
		}
	}
	// Over blocks this small a list never beats the bitmap; the writer reaches the other modes in larger
	// blocks, which the forced encodings above already read back.
	if !modesSeen[heldAll] || !modesSeen[heldBitmap] {
		t.Fatalf("the writer chose modes %v over the small blocks", modesSeen)
	}
	if heldChooseMode(64, 1) != heldList || heldChooseMode(64, 63) != heldExcept || heldChooseMode(64, 32) != heldBitmap {
		t.Fatal("the writer does not choose a list, an exception list and a bitmap where each is smallest")
	}
	for _, n := range []int{255, 256, 257, 65535, 65536, 65537} {
		edges := [][]int{{0}, {n - 1}, {0, n - 1}, {n / 2}}
		if n > 256 {
			edges = append(edges, []int{255}, []int{256}, []int{255, 256})
		}
		for _, set := range edges {
			check(n, set)
			// The complement too, which an exception list expresses.
			in := map[int]bool{}
			for _, k := range set {
				in[k] = true
			}
			var comp []int
			for k := 0; k < n; k++ {
				if !in[k] {
					comp = append(comp, k)
				}
			}
			check(n, comp)
		}
	}
	if heldModeSize(heldList, 65537, 1) >= 0 || heldModeSize(heldExcept, 65537, 65536) >= 0 {
		t.Fatal("a list is allowed in a block past the u16 position limit")
	}
}

// heldOracle walks a columnarized segment's stored remnants directly -- decompressed, expanded,
// attribute keys resolved to names -- and returns the (field id, segment record) pairs whose schema field
// (base or group, matched by name) the record keeps. It shares nothing with the held section's encoder or
// reader, nor with the remnant scan's resolution of ids to ordinals.
func heldOracle(t *testing.T, c *Collection, cs *colSegment) (held map[[2]uint32]bool, fields []uint32) {
	t.Helper()
	byName := map[string]uint32{}
	add := func(s *adSchema) {
		for _, f := range s.fields {
			nm, ok := c.intern.Name(f.id)
			if !ok {
				t.Fatalf("schema field %d has no name", f.id)
			}
			if _, dup := byName[strings.ToLower(nm)]; !dup {
				byName[strings.ToLower(nm)] = f.id
				fields = append(fields, f.id)
			}
		}
	}
	add(cs.schema())
	for _, g := range cs.groups {
		add(g.schema)
	}
	seg := cs.arena
	d := seg.dict.Load()
	held = map[[2]uint32]bool{}
	gk := 0
	for _, blk := range cs.blocks {
		for k := 0; k < blk.n; k++ {
			raw, err := decompressRec(seg.data, cs.offAt(gk), seg.codec, nil)
			if err != nil {
				t.Fatal(err)
			}
			if e, expanded, err := blk.expandRemnant(raw, k, c.sharedColCache(), nil); err != nil {
				t.Fatal(err)
			} else if expanded {
				raw = e
			}
			if !wire.Ad(raw).ForEachRaw(func(id uint32, name string, _ []byte) bool {
				if name == "" {
					if d != nil {
						name = string(d.name(id))
					} else {
						name, _ = c.intern.Name(id)
					}
				}
				if name == "" {
					t.Fatalf("record %d names an attribute the oracle cannot resolve", gk)
				}
				if fid, ok := byName[strings.ToLower(name)]; ok {
					held[[2]uint32{fid, uint32(gk)}] = true
				}
				return true
			}) {
				t.Fatalf("record %d's remnant does not walk", gk)
			}
			gk++
		}
	}
	return held, fields
}

// requireHeldAnswersMatchOracle asks heldAt, heldKnown and heldAny about every schema field of every
// record of every columnarized segment of c, and requires heldOracle's answer. It returns how many held
// cells it saw and how many segments answered from a held section and from the remnant scan.
func requireHeldAnswersMatchOracle(t *testing.T, what string, c *Collection) (cells, sections, scans int) {
	t.Helper()
	for _, cs := range heldStoreSegments(c) {
		if cs.heldBitmaps {
			sections++
		} else {
			scans++
		}
		held, fields := heldOracle(t, c, cs)
		cells += len(held)
		for bi, blk := range cs.blocks {
			if _, known, native := blk.heldView(); !native || !known {
				t.Fatalf("%s: block %d cannot say what it holds (native=%v known=%v)", what, bi, native, known)
			}
			for _, id := range fields {
				anyHeld := false
				for k := 0; k < blk.n; k++ {
					want := held[[2]uint32{id, blk.segBase + uint32(k)}]
					anyHeld = anyHeld || want
					if got := blk.heldKnown(k, id); got != want {
						t.Fatalf("%s: block %d record %d field %d: heldKnown=%v, the remnant says %v (section=%v)",
							what, bi, k, id, got, want, cs.heldBitmaps)
					}
					if got := blk.heldAt(k, id); got != want {
						t.Fatalf("%s: block %d record %d field %d: heldAt=%v, the remnant says %v (section=%v)",
							what, bi, k, id, got, want, cs.heldBitmaps)
					}
				}
				if got := blk.heldAny(id); got != anyHeld {
					t.Fatalf("%s: block %d field %d: heldAny=%v, the remnants say %v (section=%v)",
						what, bi, id, got, anyHeld, cs.heldBitmaps)
				}
			}
		}
	}
	return cells, sections, scans
}

// TestHeldAnswersMatchRemnantWalk holds every held answer -- from a held section, and from the remnant
// scan of the same records written without one -- to the oracle, cell by cell, in every store shape and
// on the job-history and per-record fixtures.
func TestHeldAnswersMatchRemnantWalk(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	run := func(t *testing.T, name string, on, off *Collection) {
		t.Helper()
		cells, sec, scan := requireHeldAnswersMatchOracle(t, name+"/section", on)
		if cells == 0 || sec == 0 || scan != 0 {
			t.Fatalf("%s with sections: %d held cells, %d section segments, %d scan segments", name, cells, sec, scan)
		}
		cells, sec, scan = requireHeldAnswersMatchOracle(t, name+"/scan", off)
		if cells == 0 || sec != 0 || scan == 0 {
			t.Fatalf("%s without sections: %d held cells, %d section segments, %d scan segments", name, cells, sec, scan)
		}
	}
	for _, s := range remDictShapes {
		for _, dict := range []int{-1, 1} {
			t.Run(fmt.Sprintf("%s/dict%d", s.name, dict), func(t *testing.T) {
				t.Parallel()
				on := buildRemDictStore(t, s, dict, 1500, remDictAd, nil)
				off := buildHeldOffStore(t, s, dict, 1500, remDictAd)
				run(t, s.name, on.c, off.c)
			})
		}
	}
	for _, fx := range []struct {
		name string
		gen  func(int) string
	}{{"job-history", heldJobAd}, {"job-history-narrow", heldJobAdNarrow}, {"per-record", heldPrecisionAd}} {
		t.Run(fx.name, func(t *testing.T) {
			t.Parallel()
			on := buildHeldJobArchiveOpts(t, heldJobArchiveOptions(t.TempDir()), 4000, false, fx.gen)
			off := buildHeldJobArchiveOpts(t, heldJobArchiveOptions(t.TempDir()), 4000, true, fx.gen)
			run(t, fx.name, on.c, off.c)
		})
	}
}

// heldPrecisionAd is a narrow job ad whose Slot is an int literal in most records and, in about one in
// sixteen (under the schema's 90% presence floor), an expression over an attribute the record does not
// hold. Slot is a schema field; the columns cannot compute those cells (a computed value's closure must
// name only attributes the record holds), yet each evaluates alone to a defined int. So a held Slot cell is answered one record
// at a time (heldValueNode), and a reader told it is not held reads it as undefined -- a wrong count rather
// than a slow one.
func heldPrecisionAd(i int) string {
	h := int(((uint64(i) + 11) * 0x9E3779B97F4A7C15) >> 40)
	slot := fmt.Sprintf("%d", 1+i%6)
	switch h % 32 {
	case 0:
		slot = "ifThenElse(isUndefined(NoSuchAttr), 7, 8)"
	case 1:
		slot = "ifThenElse(isUndefined(NoSuchAttr), 0, 9)"
	}
	return fmt.Sprintf(`[ ClusterId = %d; ProcId = %d; Owner = "user%d"; CompletionDate = %d; Cpus = %d; `+
		`Slot = %s; Cmd = "/home/user%d/run_%d.sh"; Iwd = "/home/user%d/dir%d"; Pad = "%s" ]`,
		i/10, i%10, i%7, 1700000000+i, 1+i%4, slot, i%7, i, i%7, i/10, strings.Repeat("x", 4000))
}

// TestHeldReadsPerRecordPrecision: on a field the columns cannot compute, held in a few records of most
// blocks, the column readers' counts -- CountQuery, PresenceCountQuery and NumStats -- equal the counts
// of the same records in a store that is not columnar at all, both with held sections and without. The
// readers answer (they do not decline), so a held answer wrong for one record is a wrong number here.
func TestHeldReadsPerRecordPrecision(t *testing.T) {
	t.Parallel()
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	const n = 4000
	on := buildHeldJobArchiveOpts(t, heldJobArchiveOptions(t.TempDir()), n, false, heldPrecisionAd)
	off := buildHeldJobArchiveOpts(t, heldJobArchiveOptions(t.TempDir()), n, true, heldPrecisionAd)
	rowOpts := heldJobArchiveOptions(t.TempDir())
	row, err := CreateArchive(rowOpts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = row.Close() })
	for i := range n {
		if err := row.Append(mustAd(t, heldPrecisionAd(i))); err != nil {
			t.Fatal(err)
		}
	}
	if len(heldStoreSegments(row.c)) != 0 {
		t.Fatal("the reference store is columnar")
	}
	// Slot is a schema field, and held in some but not all records of most blocks.
	slot, ok := on.c.intern.LookupID("Slot")
	if !ok {
		t.Fatal("no Slot")
	}
	partial, blocks := 0, 0
	for _, cs := range heldStoreSegments(on.c) {
		if _, isField := cs.schema().byID[slot]; !isField {
			t.Fatal("Slot is not a schema field")
		}
		for _, blk := range cs.blocks {
			blocks++
			c := 0
			for k := 0; k < blk.n; k++ {
				if blk.heldKnown(k, slot) {
					c++
				}
			}
			if c > 0 && c < blk.n {
				partial++
			}
		}
	}
	if partial*2 < blocks {
		t.Fatalf("Slot is held in some but not all records of only %d of %d blocks", partial, blocks)
	}
	evals := heldExceptionEvals.Load()
	truth := func(e string) int {
		q, err := vm.Parse(e)
		if err != nil {
			t.Fatal(err)
		}
		cnt := 0
		for range row.Query(q) {
			cnt++
		}
		return cnt
	}
	for _, e := range []string{"Slot is undefined", "Slot isnt undefined", "Slot > 3", "Slot < 1", "Slot =?= undefined", "true"} {
		q, err := vm.Parse(e)
		if err != nil {
			t.Fatal(err)
		}
		want := truth(e)
		if want == 0 && e != "Slot is undefined" && e != "Slot =?= undefined" {
			t.Fatalf("%s matches nothing in the reference", e)
		}
		for _, arm := range []struct {
			name string
			a    *Archive
		}{{"section", on}, {"scan", off}} {
			got, ok := arm.a.c.CountQuery(q)
			if !ok {
				t.Fatalf("%s %s: CountQuery declined", arm.name, e)
			}
			if got != want {
				t.Errorf("%s CountQuery %s = %d, a full scan of the same records counts %d", arm.name, e, got, want)
			}
			if p, pok := arm.a.c.PresenceCountQuery(q); pok && p != want {
				t.Errorf("%s PresenceCountQuery %s = %d, a full scan counts %d", arm.name, e, p, want)
			} else if !pok && strings.Contains(e, "undefined") {
				t.Errorf("%s PresenceCountQuery %s declined", arm.name, e)
			}
			// NumStats of Cpus over the records a numeric constraint on Slot matches: N is the matched count,
			// so a held Slot read as undefined moves it. (It answers numeric constraints only.)
			if !strings.ContainsAny(e, "<>") {
				continue
			}
			ns, ok := arm.a.c.NumStatsQuery(q, "Cpus")
			if !ok {
				t.Errorf("%s NumStats(Cpus) where %s declined", arm.name, e)
			} else if w := heldNumStatsByScan(t, row, q); ns.N != w {
				t.Errorf("%s NumStats(Cpus) where %s counts %d, a full scan %d", arm.name, e, ns.N, w)
			}
		}
	}
	// The held cells were answered one record at a time: the readers asked the held set per record.
	if heldExceptionEvals.Load() == evals {
		t.Fatal("no held Slot cell was evaluated on its own; the counts did not depend on the held set")
	}
}

// heldNumStatsByScan counts the records matching q whose Cpus evaluates to a number, by reading them.
func heldNumStatsByScan(t *testing.T, a *Archive, q *vm.Query) int {
	t.Helper()
	n := 0
	for ad := range a.Query(q) {
		if _, ok := ad.EvaluateAttrNumber("Cpus"); ok {
			n++
		}
	}
	return n
}

// TestHeldAttrBitsSharesTheSchemaPass: a non-schema attribute's held bitmap (heldAttrBits) is exactly
// the records whose remnant holds it, on segments with a held section and without. On one without, the
// first ask also learns the schema fields' set in the same remnant pass, so the heldAt that follows reads
// nothing more; on one with, it learns nothing about schema fields, which the section answers.
func TestHeldAttrBitsSharesTheSchemaPass(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	s := remDictShape{name: "archive", archive: true, rowGroup: 2000}
	for _, off := range []bool{false, true} {
		var st remDictStore
		if off {
			st = buildHeldOffStore(t, s, 1, 1500, remDictAd)
		} else {
			st = buildRemDictStore(t, s, 1, 1500, remDictAd, nil)
		}
		c := st.c
		stats, ok := c.intern.LookupID("Stats")
		if !ok {
			t.Fatal("no Stats")
		}
		segs := heldStoreSegments(c)
		cells := 0
		for _, cs := range segs {
			if cs.isSchemaField(stats) {
				t.Fatal("Stats is a schema field; the test needs one that is not")
			}
			// The oracle: Stats's records, by walking the stored remnants.
			want := map[int]bool{}
			seg, d := cs.arena, cs.arena.dict.Load()
			gk := 0
			for _, blk := range cs.blocks {
				for k := 0; k < blk.n; k++ {
					raw, err := decompressRec(seg.data, cs.offAt(gk), seg.codec, nil)
					if err != nil {
						t.Fatal(err)
					}
					if e, expanded, err := blk.expandRemnant(raw, k, c.sharedColCache(), nil); err != nil {
						t.Fatal(err)
					} else if expanded {
						raw = e
					}
					wire.Ad(raw).ForEachRaw(func(id uint32, name string, _ []byte) bool {
						if name == "" && d != nil {
							name = string(d.name(id))
						} else if name == "" {
							name, _ = c.intern.Name(id)
						}
						if strings.EqualFold(name, "Stats") {
							want[gk] = true
						}
						return true
					})
					gk++
				}
			}
			before := heldIndexBuilds.Load()
			hb, ok := cs.heldAttrBits(stats, nil)
			if !ok {
				t.Fatal("the remnants could not be read")
			}
			for i := range cs.offsLen() {
				if bitSet(hb, i) != want[i] {
					t.Fatalf("off=%v: record %d holds Stats=%v, heldAttrBits says %v", off, i, want[i], !want[i])
				}
			}
			cells += len(want)
			if got := heldIndexBuilds.Load() - before; got != 1 {
				t.Fatalf("off=%v: the first ask made %d remnant passes", off, got)
			}
			if cs.heldIdx.built.Load() == cs.heldBitmaps {
				t.Fatalf("off=%v: the schema fields' set built=%v on a segment with a held section=%v",
					off, cs.heldIdx.built.Load(), cs.heldBitmaps)
			}
			// heldAt now reads nothing more: from the section, or from the set the shared pass learned.
			before = heldIndexBuilds.Load()
			for _, blk := range cs.blocks {
				for _, f := range cs.schema().fields {
					blk.heldAt(0, f.id)
				}
			}
			if got := heldIndexBuilds.Load() - before; got != 0 {
				t.Fatalf("off=%v: heldAt after the shared pass made %d remnant passes", off, got)
			}
		}
		if cells == 0 {
			t.Fatal("no record holds Stats")
		}
		if !off {
			continue
		}
		// The set the shared pass learned is the one a pass of its own learns.
		requireHeldAnswersMatchOracle(t, "shared pass", c)
	}
}
