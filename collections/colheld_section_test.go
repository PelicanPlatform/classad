package collections

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"testing"

	"github.com/RoaringBitmap/roaring/v2"

	"github.com/PelicanPlatform/classad/collections/vm"
)

// TestHeldEntryCodec round-trips every entry shape the writer can produce over block sizes on both
// sides of each position width, and checks the mode it picks is the smallest that can express the set.
func TestHeldEntryCodec(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewSource(3))
	for _, n := range []int{1, 2, 7, 8, 9, 16, 17, 31, 64, 255, 256, 257, 1000, 65536, 65537} {
		for _, density := range []float64{0, 0.01, 0.1, 0.5, 0.9, 0.99, 1} {
			var m heldMarks
			m.reset(n)
			want := map[int][]int{}
			for _, ord := range []int{0, 3, 4, 200} {
				for k := 0; k < n; k++ {
					if rng.Float64() < density || (density > 0 && k == n/2) {
						m.mark(ord, k)
						want[ord] = append(want[ord], k)
					}
				}
			}
			ents := m.appendEntries(nil)
			if !heldEntriesValid(ents, n, 201) {
				t.Fatalf("n=%d density=%v: the writer's entries do not validate", n, density)
			}
			if heldEntriesValid(ents, n, 200) && len(want[200]) > 0 {
				t.Fatalf("n=%d: an ordinal outside the field space validated", n)
			}
			for _, ord := range []int{0, 1, 3, 4, 5, 200} {
				md, body, ok := heldFind(ents, n, ord)
				if ok != (len(want[ord]) > 0) {
					t.Fatalf("n=%d density=%v ord=%d: found=%v, want %v", n, density, ord, ok, len(want[ord]) > 0)
				}
				if !ok {
					continue
				}
				if c := len(want[ord]); md != heldChooseMode(n, c) {
					t.Fatalf("n=%d c=%d: mode %d, want %d", n, c, md, heldChooseMode(n, c))
				}
				var got []int
				heldEach(md, body, n, func(k int) bool { got = append(got, k); return true })
				if fmt.Sprint(got) != fmt.Sprint(want[ord]) {
					t.Fatalf("n=%d ord=%d mode=%d: covers %v, want %v", n, ord, md, got, want[ord])
				}
				set := map[int]bool{}
				for _, k := range want[ord] {
					set[k] = true
				}
				for k := 0; k < n; k++ {
					if heldHas(md, body, n, k) != set[k] {
						t.Fatalf("n=%d ord=%d mode=%d: record %d held=%v", n, ord, md, k, !set[k])
					}
				}
			}
		}
	}
	// The smallest mode: for every count in a 16-record block, no other mode is smaller.
	for c := 1; c <= 16; c++ {
		got := heldModeSize(heldChooseMode(16, c), 16, c)
		for m := heldAll; m <= heldExcept; m++ {
			if sz := heldModeSize(m, 16, c); sz >= 0 && sz < got {
				t.Errorf("c=%d: chose size %d, mode %d is %d", c, got, m, sz)
			}
		}
	}
	// Malformed entries never validate: a bitmap bit past the block, a list out of order, an empty set.
	for _, bad := range [][]byte{
		{heldBitmap, 0x00, 0x80, 0x01},             // n=9: bit 15 set
		{heldList, 2, 5, 3},                        // descending
		{heldBitmap, 0, 0},                         // nothing held
		{heldExcept, 9, 0, 1, 2, 3, 4, 5, 6, 7, 8}, // excepts every record
		{heldList, 1},                              // body short
	} {
		if heldEntriesValid(bad, 9, 4) {
			t.Errorf("%x validated", bad)
		}
	}
}

// heldStoreSegments returns c's columnarized segments' payloads, pinned by the caller's store being open.
func heldStoreSegments(c *Collection) []*colSegment {
	var out []*colSegment
	for _, sh := range c.shards {
		sh.mu.RLock()
		for _, seg := range sh.segs {
			if seg == nil {
				continue
			}
			if cn := seg.colNative.Load(); cn != nil {
				out = append(out, cn.seg)
			}
		}
		sh.mu.RUnlock()
	}
	return out
}

// requireHeldSectionsExact checks every columnarized segment of c that carries a held section against
// the set its remnants imply (scanHeld, the pass a payload without the section is read by), block by
// block, and returns how many segments carry one, how many do not, and how many held cells there are.
func requireHeldSectionsExact(t *testing.T, what string, c *Collection) (flagged, unflagged, cells int) {
	t.Helper()
	for _, cs := range heldStoreSegments(c) {
		if !cs.heldBitmaps {
			unflagged++
			continue
		}
		flagged++
		s, ok := cs.scanHeld()
		if !ok {
			t.Fatalf("%s: the remnants of a segment with a held section do not scan", what)
		}
		lo := uint32(0)
		for bi, b := range cs.blocks {
			var want []byte
			if len(s.ends) > 0 {
				want = s.ents[lo:s.ends[bi]]
				lo = s.ends[bi]
			}
			got := b.heldEntries()
			if !bytes.Equal(got, want) {
				t.Fatalf("%s: block %d (records %d+%d): held section\n %s\nremnants say\n %s", what, bi, b.segBase, b.n,
					renderHeld(got, b.n), renderHeld(want, b.n))
			}
			cells += heldCellCount(got, b.n)
		}
	}
	return flagged, unflagged, cells
}

// renderHeld renders a block's entries as ordinal: records.
func renderHeld(ents []byte, n int) string {
	var parts []string
	prev := -1
	for len(ents) > 0 {
		ord, m, body, rest, ok := heldNext(ents, n, prev)
		if !ok {
			return strings.Join(append(parts, "<malformed>"), " ")
		}
		var ks []int
		heldEach(m, body, n, func(k int) bool { ks = append(ks, k); return true })
		parts = append(parts, fmt.Sprintf("%d(m%d):%v", ord, m, ks))
		ents, prev = rest, ord
	}
	return strings.Join(parts, " ")
}

func heldCellCount(ents []byte, n int) int {
	c, prev := 0, -1
	for len(ents) > 0 {
		ord, m, body, rest, ok := heldNext(ents, n, prev)
		if !ok {
			return c
		}
		heldEach(m, body, n, func(int) bool { c++; return true })
		ents, prev = rest, ord
	}
	return c
}

// TestHeldSectionMatchesRemnants: in every store shape -- mutable and archive, inline and interned,
// encrypted (sealed values), group schemas, with and without remnant dictionaries -- every columnarized
// segment carries a held section, read back after a reopen, saying exactly what its remnants say; and
// running every read path over the store never scans a remnant for it.
func TestHeldSectionMatchesRemnants(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	for _, s := range remDictShapes {
		for _, dict := range []int{-1, 1} {
			t.Run(fmt.Sprintf("%s/dict%d", s.name, dict), func(t *testing.T) {
				t.Parallel()
				st := buildRemDictStore(t, s, dict, 1500, remDictAd, nil)
				flagged, unflagged, cells := requireHeldSectionsExact(t, s.name, st.c)
				if flagged == 0 || unflagged != 0 || cells == 0 {
					t.Fatalf("%d segments with a held section, %d without, %d held cells", flagged, unflagged, cells)
				}
				_ = remDictReads(t, st.c, st.keys)
				for _, cs := range heldStoreSegments(st.c) {
					if cs.heldIdx.built.Load() {
						t.Fatal("a segment with a held section scanned its remnants")
					}
				}
				info := st.c.SchemaScanInfo()
				if info.HeldSectionSegments != flagged || info.HeldScanSegments != 0 || info.HeldSectionBytes == 0 {
					t.Fatalf("SchemaScanInfo: %+v", info)
				}
			})
		}
	}
}

// TestHeldSectionReadsMatchScan is the read-side contract: a store written with held sections reads
// back, on every read path and with the same fast-path counters, exactly what the same records written
// without them (every payload before the flag, which learns the set from its remnants) read. Both arms
// are reopened from disk.
func TestHeldSectionReadsMatchScan(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	for _, s := range remDictShapes {
		t.Run(s.name, func(t *testing.T) {
			t.Parallel()
			on := buildRemDictStore(t, s, 1, 1500, remDictAd, nil)
			off := buildHeldOffStore(t, s, 1, 1500, remDictAd)
			if f, u, _ := requireHeldSectionsExact(t, "off", off.c); f != 0 || u == 0 {
				t.Fatalf("the store written without held sections has %d with and %d without", f, u)
			}
			diffRemDictReads(t, s.name, remDictReads(t, off.c, off.keys), remDictReads(t, on.c, on.keys),
				"QueryRawWire/projected MemoryUsage > 8", "Query Rare isnt undefined", "QueryRawWire Stats.Inner.B > 4040")
			for _, cs := range heldStoreSegments(off.c) {
				if !cs.heldIdx.built.Load() {
					continue
				}
				if !cs.heldIdx.ok {
					t.Fatal("the remnant scan of a store without held sections could not read it")
				}
			}
		})
	}
}

// buildHeldOffStore is buildRemDictStore with held sections off while the store is columnarized.
func buildHeldOffStore(t *testing.T, s remDictShape, dict, n int, gen func(int) string) remDictStore {
	t.Helper()
	return buildRemDictStoreWith(t, s, dict, n, gen, nil, func(c *Collection) { c.heldBitmapsOff.Store(true) })
}

// TestHeldFlagRefusedByOlderBuild: a build that does not know colPayloadFlagHeldBitmaps refuses a store
// holding it with ErrUnsupportedColumnarVersion, rather than opening it with the section taken for a
// trailer; and the same store opens once the flag is known again.
func TestHeldFlagRefusedByOlderBuild(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	st := buildRemDictStore(t, remDictShapes[0], 1, 600, remDictAd, nil)
	opts := remDictShapes[0].options(st.dir, 1)
	if err := st.c.Close(); err != nil {
		t.Fatal(err)
	}
	saved := colPayloadKnownFlags
	colPayloadKnownFlags = colPayloadFlagRaw
	c, err := Open(opts)
	colPayloadKnownFlags = saved
	if err == nil {
		_ = c.Close()
		t.Fatal("a build without the held flag opened a store holding it")
	}
	if !errors.Is(err, ErrUnsupportedColumnarVersion) {
		t.Fatalf("refused with %v, want ErrUnsupportedColumnarVersion", err)
	}
	c, err = Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if f, _, _ := requireHeldSectionsExact(t, "reopened", c); f == 0 {
		t.Fatal("no segment carries a held section")
	}
}

// TestHeldSectionDamagedFallsBack: a held section whose entries do not validate is dropped, and the
// segment is read as one without it.
func TestHeldSectionDamagedFallsBack(t *testing.T) {
	t.Parallel()
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	st := buildRemDictStore(t, remDictShapes[0], 1, 600, remDictAd, nil)
	segs := heldStoreSegments(st.c)
	cs := segs[0]
	nameOf := func(id uint32) (string, bool) { return st.c.intern.Name(id) }
	blob := marshalColPayload(cs, nameOf)
	good, err := unmarshalColPayload(blob, st.c.regionCodec(), st.c.intern.Intern)
	if err != nil || !good.heldBitmaps {
		t.Fatalf("round trip: %v, held=%v", err, good != nil && good.heldBitmaps)
	}
	// Find the first block with entries and flip its first entry's mode to a bitmap past its length.
	sec := bytes.Index(blob, appendHeldSection(nil, cs))
	if sec < 0 {
		t.Fatal("the held section is not in the payload")
	}
	p := sec + 4
	for _, b := range cs.blocks {
		l, m := binary.Uvarint(blob[p:])
		if l > 0 {
			blob[p+m] = blob[p+m]&^3 | heldExcept
			blob[p+m+1] = 0 // an exception list of no records
			break
		}
		p += m + int(l)
		_ = b
	}
	bad, err := unmarshalColPayload(blob, st.c.regionCodec(), st.c.intern.Intern)
	if err != nil || bad == nil {
		t.Fatalf("a payload with a bad held section did not parse: %v", err)
	}
	if bad.heldBitmaps {
		t.Fatal("a held section that does not validate was trusted")
	}
	if bad.remnants == nil {
		t.Fatal("the trailers after a dropped held section were lost")
	}
}

// heldJobAd is a job-history-shaped ad: MemoryUsage an expression in about 95% of records,
// Requirements in all of them, RequestDisk in about 30% and JobPrio in about 1%; the rest literals.
// Every expression refers only to the ad itself, so each is a schema field the columns compute.
func heldJobAd(i int) string { return heldJobAdPadded(i, 150) }

// heldJobAdNarrow is heldJobAd without the long tail, so a row group holds hundreds of records.
func heldJobAdNarrow(i int) string { return heldJobAdPadded(i, 0) }

func heldJobAdPadded(i, pad int) string {
	h := func(salt uint64) int { return int(((uint64(i)+salt)*0x9E3779B97F4A7C15)>>40) % 100 }
	cl := i / 10
	var b strings.Builder
	fmt.Fprintf(&b, `[ ClusterId = %d; ProcId = %d; Owner = "user%d"; JobStatus = 4; JobUniverse = 5; `+
		`QDate = %d; JobStartDate = %d; CompletionDate = %d; RemoteWallClockTime = %d; RemoteUserCpu = %d; `+
		`ResidentSetSize = %d; ImageSize = %d; DiskUsage = %d; RequestCpus = %d; RequestMemory = %d; `+
		`NumJobStarts = %d; ExitCode = %d; ExitBySignal = false; `+
		`Cmd = "/home/user%d/analysis/run_%d.sh"; Iwd = "/home/user%d/analysis/batch%d"; `+
		`Arguments = "--input data_%d.root --events %d --seed %d"; `+
		`GlobalJobId = "ap40.example.org#%d.%d#%d"; LastRemoteHost = "slot1_%d@node%04d.example.org"; `+
		`TransferInput = "data_%d.root,config.json"; AccountingGroup = "group_%d.user%d"; `,
		cl, i%10, cl%37, 1700000000+i, 1700000100+i, 1700003600+i, 3500+i%600, 3000+i%500,
		200000+i*13%500000, 250000+i%90000, 40000+i%7000, 1+i%4, 1024*(1+i%8),
		1+i%3, i%7, cl%37, i%20, cl%37, cl, i, 1000+i%9000, i*31, cl, i%10, 1700000000+i, i%8, i%3000, i, cl%9, cl%37)
	if h(1) < 95 {
		b.WriteString(`MemoryUsage = ((ResidentSetSize + 1023) / 1024); `)
	} else {
		fmt.Fprintf(&b, `MemoryUsage = %d; `, 200+i%800)
	}
	b.WriteString(`Requirements = (RequestCpus >= 1) && (RequestMemory >= 512) && (NumJobStarts < 10); `)
	if h(2) < 30 {
		b.WriteString(`RequestDisk = DiskUsage * 2; `)
	} else {
		fmt.Fprintf(&b, `RequestDisk = %d; `, 100000+i%5000)
	}
	if h(3) < 1 {
		b.WriteString(`JobPrio = ProcId + 1; `)
	} else {
		b.WriteString(`JobPrio = 0; `)
	}
	b.WriteString(`Environment = "PATH=/usr/bin:/bin HOME=/home/user OMP_NUM_THREADS=1"; LeaveJobInQueue = false; `)
	// The long tail of a real history ad: ~150 more literals, so a 128 KiB row group holds a few dozen
	// records rather than hundreds, as it does on job history.
	for j := range pad {
		switch j % 4 {
		case 0:
			fmt.Fprintf(&b, `JobAttr%03d = %d; `, j, (i*(j+7))%100000)
		case 1, 2:
			fmt.Fprintf(&b, `JobAttr%03d = "/srv/condor/execute/dir_%d/value-%d/%d-some-longer-text"; `, j, j, (i/(j+1))%1000, i%97)
		default:
			fmt.Fprintf(&b, `JobAttr%03d = %v; `, j, (i+j)%2 == 0)
		}
	}
	b.WriteString(`LastAttr = 1 ]`)
	return b.String()
}

// heldCost is what a columnarized store spends on held sections, and what the alternatives would.
type heldCost struct {
	records, segments, blocks, entries, cells int
	section, payload, segBytes                int64
	// Encodings of the same sets, in bytes, including entry headers and block length prefixes:
	adaptive, bitmapOnly, listOnly int64
	roaringPerField                int64 // one segment-wide run-optimized roaring bitmap per held field
	perField                       map[int]int
	// In memory: the held index main built from the remnants (map of []uint32 record lists, as
	// appended), and the compact index a payload without a section now gets.
	oldIndex, newIndex int64
}

func measureHeldCost(t *testing.T, c *Collection) heldCost {
	t.Helper()
	r := heldCost{perField: map[int]int{}}
	for _, sh := range c.shards {
		sh.mu.RLock()
		segs := append([]*segment(nil), sh.segs...)
		sh.mu.RUnlock()
		for _, seg := range segs {
			if seg == nil {
				continue
			}
			cn := seg.colNative.Load()
			if cn == nil {
				continue
			}
			cs := cn.seg
			if !cs.heldBitmaps {
				t.Fatal("a columnarized segment has no held section")
			}
			r.segments++
			r.records += cs.offsLen()
			r.section += int64(cs.heldSecBytes)
			r.payload += int64(len(recPayload(seg.data, cn.rec)))
			r.segBytes += int64(seg.used)
			fields := map[int]*roaring.Bitmap{}
			lists := map[int][]uint32{}
			var adaptive, bitmapOnly, listOnly int64
			for _, b := range cs.blocks {
				r.blocks++
				ents := b.heldEntries()
				var bmLen, liLen int
				prev := -1
				for len(ents) > 0 {
					ord, m, body, rest, ok := heldNext(ents, b.n, prev)
					if !ok {
						t.Fatal("malformed entries")
					}
					cnt := 0
					heldEach(m, body, b.n, func(k int) bool {
						cnt++
						gk := uint32(int(b.segBase) + k)
						if fields[ord] == nil {
							fields[ord] = roaring.New()
						}
						fields[ord].Add(gk)
						lists[ord] = append(lists[ord], gk)
						return true
					})
					r.entries++
					r.cells += cnt
					r.perField[ord] += cnt
					hdr := uvarintLen(uint64(ord-prev-1)<<2 | 3)
					if cnt == b.n {
						bmLen += hdr
						liLen += hdr
					} else {
						bmLen += hdr + heldModeSize(heldBitmap, b.n, cnt)
						if sz := heldModeSize(heldList, b.n, cnt); sz >= 0 {
							liLen += hdr + sz
						} else {
							liLen += hdr + heldModeSize(heldBitmap, b.n, cnt)
						}
					}
					ents, prev = rest, ord
				}
				el := len(b.heldEntries())
				adaptive += int64(uvarintLen(uint64(el)) + el)
				bitmapOnly += int64(uvarintLen(uint64(bmLen)) + bmLen)
				listOnly += int64(uvarintLen(uint64(liLen)) + liLen)
			}
			if len(fields) == 0 {
				adaptive, bitmapOnly, listOnly = 0, 0, 0 // the section is its length word alone
			}
			r.adaptive += 4 + adaptive
			r.bitmapOnly += 4 + bitmapOnly
			r.listOnly += 4 + listOnly
			for _, bm := range fields {
				bm.RunOptimize()
				r.roaringPerField += int64(bm.GetSerializedSizeInBytes()) + 2 + 4 // ordinal, length
			}
			for _, l := range lists {
				r.oldIndex += int64(cap(l))*4 + 24 + 8 // the list, its header, its map key and slot
			}
			if s, ok := cs.scanHeld(); ok {
				r.newIndex += int64(cap(s.ents) + 4*cap(s.bases) + 4*cap(s.ends))
			}
		}
	}
	return r
}

func (r heldCost) report(t *testing.T, label string) {
	t.Helper()
	pr := func(v int64) string {
		return fmt.Sprintf("%7d B  %.3f B/rec  %.3f%% payload  %.3f%% segment", v, float64(v)/float64(r.records),
			100*float64(v)/float64(r.payload), 100*float64(v)/float64(r.segBytes))
	}
	t.Logf("%s: %d records, %d segments, %d blocks (%.1f rec/block), %d entries, %d held cells; payload %d B, segments %d B",
		label, r.records, r.segments, r.blocks, float64(r.records)/float64(r.blocks), r.entries, r.cells, r.payload, r.segBytes)
	t.Logf("%s: on disk (as written, adaptive)    %s", label, pr(r.section))
	t.Logf("%s:   adaptive, recomputed           %s", label, pr(r.adaptive))
	t.Logf("%s:   bitmap + all-held marker       %s", label, pr(r.bitmapOnly))
	t.Logf("%s:   sorted list + all-held marker  %s", label, pr(r.listOnly))
	t.Logf("%s:   roaring per field per segment  %s", label, pr(r.roaringPerField))
	t.Logf("%s: in memory, remnant-scan index: main's []uint32 lists %d B (%.2f B/rec), now %d B (%.2f B/rec)",
		label, r.oldIndex, float64(r.oldIndex)/float64(r.records), r.newIndex, float64(r.newIndex)/float64(r.records))
	ords := make([]int, 0, len(r.perField))
	for o := range r.perField {
		ords = append(ords, o)
	}
	sort.Ints(ords)
	var fs []string
	for _, o := range ords {
		fs = append(fs, fmt.Sprintf("%d:%.1f%%", o, 100*float64(r.perField[o])/float64(r.records)))
	}
	t.Logf("%s: held share by field ordinal: %s", label, strings.Join(fs, " "))
}

// TestHeldSectionCost measures what held sections cost on disk, and the encodings they were chosen
// over, on the committed real-ad corpus and on a job-history-shaped fixture. The section must stay a
// small fraction of the payload, and the adaptive encoding must be no larger than any alternative.
func TestHeldSectionCost(t *testing.T) {
	if testing.Short() {
		t.Skip("measurement")
	}
	check := func(t *testing.T, r heldCost) {
		if r.section != r.adaptive {
			t.Errorf("recomputed adaptive size %d, written %d", r.adaptive, r.section)
		}
		if r.adaptive > r.bitmapOnly || r.adaptive > r.listOnly {
			t.Errorf("adaptive %d is larger than bitmap %d or list %d", r.adaptive, r.bitmapOnly, r.listOnly)
		}
		if 100*r.section > r.payload {
			t.Errorf("held sections are %.2f%% of the payload", 100*float64(r.section)/float64(r.payload))
		}
	}
	t.Run("corpus", func(t *testing.T) {
		t.Parallel()
		sample := loadCorpus(t)
		c := populate(t, sample, 20000)
		if !c.BuildAndEnableSchemaScan(1<<16, 8) {
			t.Skip("schema scan did not enable")
		}
		for c.ColumnarizeSealed() > 0 {
		}
		if f, u, _ := requireHeldSectionsExact(t, "corpus", c); f == 0 || u != 0 {
			t.Fatalf("%d segments with a held section, %d without", f, u)
		}
		r := measureHeldCost(t, c)
		r.report(t, "corpus")
		check(t, r)
	})
	for _, fx := range []struct {
		name string
		gen  func(int) string
	}{{"job-history", heldJobAd}, {"job-history-narrow", heldJobAdNarrow}} {
		t.Run(fx.name, func(t *testing.T) {
			t.Parallel()
			if !mmapSupported {
				t.Skip("persistence is unix-only")
			}
			a := buildHeldJobArchiveOpts(t, heldJobArchiveOptions(t.TempDir()), 20000, false, fx.gen)
			if f, u, _ := requireHeldSectionsExact(t, fx.name, a.c); f == 0 || u != 0 {
				t.Fatalf("%d segments with a held section, %d without", f, u)
			}
			r := measureHeldCost(t, a.c)
			r.report(t, fx.name)
			check(t, r)
			if r.cells == 0 {
				t.Fatal("no held cells")
			}
		})
	}
}

// buildHeldJobArchive appends n heldJobAd records to an archive in dir, columnarizes every sealed
// segment (without held sections when off), and returns it reopened.
func buildHeldJobArchive(tb testing.TB, dir string, n int, off bool) *Archive {
	tb.Helper()
	return buildHeldJobArchiveOpts(tb, heldJobArchiveOptions(dir), n, off, heldJobAd)
}

func buildHeldJobArchiveOpts(tb testing.TB, opts ArchiveOptions, n int, off bool, gen func(int) string) *Archive {
	tb.Helper()
	a, err := CreateArchive(opts)
	if err != nil {
		tb.Fatal(err)
	}
	a.c.heldBitmapsOff.Store(off)
	for i := range n {
		if err = a.Append(mustAd(tb, gen(i))); err != nil {
			tb.Fatal(err)
		}
	}
	a.c.colBudget = 1 << 20
	if !a.BuildAndEnableSchemaScan(4096, 8) {
		tb.Fatal("schema scan did not enable")
	}
	for a.c.ColumnarizeSealed() > 0 {
	}
	if err = a.Close(); err != nil {
		tb.Fatal(err)
	}
	if a, err = OpenArchive(opts); err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = a.Close() })
	return a
}

func heldJobArchiveOptions(dir string) ArchiveOptions {
	return ArchiveOptions{Dir: dir, SegmentSize: 1 << 20, GroupSchemaCount: -1}
}

// heldJobQueries are the reads the job-history differential compares.
var heldJobQueries = []string{
	"true",
	"MemoryUsage > 100",
	"MemoryUsage is undefined",
	"MemoryUsage isnt undefined",
	"RequestDisk > 90000",
	"RequestDisk is undefined",
	"JobPrio > 0",
	"JobPrio isnt undefined",
	"Requirements",
	`Owner == "user3" && MemoryUsage > 50`,
}

func heldJobReads(t *testing.T, c *Collection) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	add := func(path, v string) { out[path] = append(out[path], v) }
	proj := []string{"MemoryUsage", "Requirements", "RequestDisk", "JobPrio", "Owner"}
	for ad := range c.Scan() {
		add("Scan", canonAd(ad))
	}
	for w := range c.ScanRawWire(nil, false) {
		add("ScanRawWire", adSummary(t, c, w))
	}
	for _, expr := range heldJobQueries {
		q, err := vm.Parse(expr)
		if err != nil {
			t.Fatal(err)
		}
		var rows []string
		var st ScanStats
		for w := range c.QueryRawWireStats(q, proj, false, &st) {
			rows = append(rows, adSummary(t, c, w))
		}
		sort.Strings(rows)
		out["projected "+expr] = rows
		add("projected/stats "+expr, fmt.Sprintf("visited=%d reassembled=%d decided=%d matched=%d",
			st.RecordsVisited, st.RecordsReassembled, st.RecordsColumnDecided, st.RowsMatched))
		var vals []string
		for row := range c.QueryProject(q, proj) {
			vals = append(vals, fmt.Sprint(row))
		}
		sort.Strings(vals)
		out["values "+expr] = vals
		n, ok := c.CountQuery(q)
		add("count "+expr, fmt.Sprint(n, ok))
		p, ok := c.PresenceCountQuery(q)
		add("presence "+expr, fmt.Sprint(p, ok))
		ns, ok := c.NumStatsQuery(q, "MemoryUsage")
		add("numstats "+expr, fmt.Sprintf("%+v %v", ns, ok))
		gs, ok := c.GroupStatsQuery(q, "Owner", []string{"MemoryUsage", "RequestDisk", "JobPrio"})
		add("groupstats "+expr, fmt.Sprint(gs, ok))
	}
	return out
}

// TestHeldSectionJobHistoryReadsMatchScan runs the read differential over the job-history fixture,
// whose held fields are dense (MemoryUsage, Requirements), partial (RequestDisk) and sparse (JobPrio),
// so blocks hold every record, some, and none of each.
func TestHeldSectionJobHistoryReadsMatchScan(t *testing.T) {
	t.Parallel()
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	on := buildHeldJobArchive(t, t.TempDir(), 4000, false)
	off := buildHeldJobArchive(t, t.TempDir(), 4000, true)
	f, u, cells := requireHeldSectionsExact(t, "on", on.c)
	if f == 0 || u != 0 || cells == 0 {
		t.Fatalf("%d segments with a held section, %d without, %d cells", f, u, cells)
	}
	modes := map[int]int{}
	for _, cs := range heldStoreSegments(on.c) {
		for _, b := range cs.blocks {
			ents, prev := b.heldEntries(), -1
			for len(ents) > 0 {
				ord, m, _, rest, _ := heldNext(ents, b.n, prev)
				modes[m]++
				ents, prev = rest, ord
			}
		}
	}
	if modes[heldAll] == 0 || modes[heldList]+modes[heldExcept]+modes[heldBitmap] == 0 {
		t.Fatalf("the fixture does not cover both all-held and partly-held blocks: %v", modes)
	}
	want, got := heldJobReads(t, off.c), heldJobReads(t, on.c)
	diffRemDictReads(t, "job-history", want, got, "projected MemoryUsage > 100", "projected JobPrio > 0",
		"projected RequestDisk > 90000")
	for _, cs := range heldStoreSegments(on.c) {
		if cs.heldIdx.built.Load() {
			t.Fatal("a segment with a held section scanned its remnants")
		}
	}
}

// TestHeldSectionNoRemnantScan: on a store whose payloads carry held sections, a projection that asks
// about held cells on every block builds no remnant index at all.
func TestHeldSectionNoRemnantScan(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	for _, off := range []bool{false, true} {
		a := buildHeldJobArchive(t, t.TempDir(), 3000, off)
		q, err := vm.Parse("true")
		if err != nil {
			t.Fatal(err)
		}
		before := heldIndexBuilds.Load()
		rows := 0
		for range a.c.QueryRawWire(q, []string{"MemoryUsage", "Owner"}, false) {
			rows++
		}
		builds := heldIndexBuilds.Load() - before
		segs := len(heldStoreSegments(a.c))
		t.Logf("held sections off=%v: %d rows over %d segments built %d remnant indexes", off, rows, segs, builds)
		if rows != 3000 {
			t.Fatalf("%d rows", rows)
		}
		if !off && builds != 0 {
			t.Fatalf("%d remnant indexes built over segments with held sections", builds)
		}
		if off && builds != int64(segs) {
			t.Fatalf("%d remnant indexes built over %d segments without held sections", builds, segs)
		}
	}
}

// BenchmarkHeldFirstQuery is the cold-index cost: open a 60-segment job-history archive and run one
// projection that asks about held cells on every block, with and without held sections. The open is
// outside the timer.
func BenchmarkHeldFirstQuery(b *testing.B) {
	benchHeld(b, true)
}

// BenchmarkHeldSteadyProjection is the same projection on an archive already open and warm, so the
// held answers come from a built index (no section) or the section: the hot path.
func BenchmarkHeldSteadyProjection(b *testing.B) {
	benchHeld(b, false)
}

func benchHeld(b *testing.B, cold bool) {
	if !mmapSupported {
		b.Skip("persistence is unix-only")
	}
	q, err := vm.Parse("true")
	if err != nil {
		b.Fatal(err)
	}
	for _, off := range []bool{true, false} {
		name := "section"
		if off {
			name = "scan"
		}
		b.Run(name, func(b *testing.B) {
			dir := b.TempDir()
			opts := heldJobArchiveOptions(dir)
			opts.SegmentSize = 1 << 18
			a := buildHeldJobArchiveOpts(b, opts, 30000, off, heldJobAd)
			if segs := len(heldStoreSegments(a.c)); segs < 50 {
				b.Fatalf("%d segments", segs)
			}
			run := func(a *Archive) int {
				n := 0
				for range a.c.QueryRawWire(q, []string{"MemoryUsage", "Owner"}, false) {
					n++
				}
				return n
			}
			if !cold {
				run(a)
				b.ResetTimer()
				for range b.N {
					run(a)
				}
				return
			}
			_ = a.Close()
			b.ResetTimer()
			for range b.N {
				b.StopTimer()
				r, err := OpenArchive(opts)
				if err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
				run(r)
				b.StopTimer()
				_ = r.Close()
				b.StartTimer()
			}
		})
	}
}

// BenchmarkHeldColdIndex isolates what the held section removes: per iteration, every segment's held
// set is made cold (as a fresh open leaves it) and one held question is asked of every block, so the
// scan arm pays each segment's remnant pass and the section arm reads the payload. Reports the remnant
// bytes the scan arm reads per pass.
func BenchmarkHeldColdIndex(b *testing.B) {
	if !mmapSupported {
		b.Skip("persistence is unix-only")
	}
	for _, off := range []bool{true, false} {
		name := "section"
		if off {
			name = "scan"
		}
		b.Run(name, func(b *testing.B) {
			opts := heldJobArchiveOptions(b.TempDir())
			opts.SegmentSize = 1 << 18
			a := buildHeldJobArchiveOpts(b, opts, 30000, off, heldJobAd)
			segs := heldStoreSegments(a.c)
			if len(segs) < 50 {
				b.Fatalf("%d segments", len(segs))
			}
			id, ok := a.c.intern.LookupID("MemoryUsage")
			if !ok {
				b.Fatal("no MemoryUsage")
			}
			var remnantBytes int64
			for _, cs := range segs {
				for i := range cs.offsLen() {
					body, _ := recBody(cs.arena.data, cs.offAt(i), cs.arena.codec)
					remnantBytes += int64(len(body))
				}
			}
			held := 0
			b.ResetTimer()
			for range b.N {
				for _, cs := range segs {
					cs.heldIdx = &heldIndex{}
					for _, blk := range cs.blocks {
						blk.native = cs
						if blk.heldKnown(0, id) {
							held++
						}
					}
				}
			}
			if held == 0 {
				b.Fatal("no held cell answered")
			}
			b.ReportMetric(float64(len(segs)), "segments")
			b.ReportMetric(float64(remnantBytes), "remnantB")
		})
	}
}

// TestHeldSectionLookupAllocatesNothing: answering from a held section allocates nothing.
func TestHeldSectionLookupAllocatesNothing(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	a := buildHeldJobArchive(t, t.TempDir(), 2000, false)
	segs := heldStoreSegments(a.c)
	ids := []uint32{}
	for _, n := range []string{"MemoryUsage", "Requirements", "RequestDisk", "JobPrio", "Owner"} {
		id, ok := a.c.intern.LookupID(n)
		if !ok {
			t.Fatal(n)
		}
		ids = append(ids, id)
	}
	held := 0
	allocs := testing.AllocsPerRun(20, func() {
		for _, cs := range segs {
			for _, blk := range cs.blocks {
				for _, id := range ids {
					for k := range blk.n {
						if blk.heldAt(k, id) || blk.heldKnown(k, id) {
							held++
						}
					}
					if blk.heldAny(id) {
						held++
					}
				}
			}
		}
	})
	if held == 0 {
		t.Fatal("no held cell answered")
	}
	if allocs != 0 {
		t.Fatalf("%.0f allocations per pass over the held sections", allocs)
	}
}
