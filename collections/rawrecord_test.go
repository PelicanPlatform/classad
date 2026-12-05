package collections

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections/vm"
)

// rawGuardCodec is a codec that never makes anything smaller, so with raw records allowed every body is
// stored raw. A frame is the body with its first byte -- wire's magic, 0xCA, on every record -- swapped for
// rawGuardTag, the same length, so a store written with raw records off lays its segments out exactly as
// one written with them on, and the two can be compared byte for byte. Decompress refuses anything not
// starting with the tag: a reader that hands it a raw body -- one that ignored rawFlag -- fails that read
// instead of quietly copying the bytes through. It counts every Decompress, and every one it refused.
type rawGuardCodec struct {
	calls, refused atomic.Int64
}

const rawGuardTag = 0x5A

func (g *rawGuardCodec) Compress(dst, src []byte) []byte {
	n := len(dst)
	dst = append(dst, src...)
	if len(src) > 0 {
		dst[n] ^= 0xCA ^ rawGuardTag
	}
	return dst
}

func (g *rawGuardCodec) Decompress(dst, src []byte) ([]byte, error) {
	g.calls.Add(1)
	if len(src) == 0 || src[0] != rawGuardTag {
		g.refused.Add(1)
		return nil, errors.New("rawGuardCodec: not a frame of mine (a raw body read with the segment codec)")
	}
	n := len(dst)
	dst = append(dst, src...)
	dst[n] ^= 0xCA ^ rawGuardTag
	return dst, nil
}

func (g *rawGuardCodec) Name() string { return "raw-guard" }

func TestStoreBody(t *testing.T) {
	z, err := NewZSTDCodec(nil)
	if err != nil {
		t.Fatal(err)
	}
	big := bytes.Repeat([]byte("ClusterId=12345;Owner=\"someone\";"), 20)
	noise := make([]byte, 200)
	for i := range noise {
		noise[i] = byte(i*131 + i*i*7)
	}
	tiny := []byte("abc")
	prefix := []byte("dst:")
	for _, tc := range []struct {
		name     string
		codec    Codec
		w        []byte
		allowRaw bool
		wantRaw  bool
	}{
		{"zstd compressible", z, big, true, false},
		{"zstd incompressible", z, noise, true, true},
		{"zstd below the floor", z, tiny, true, true},
		{"zstd below the floor, raw off", z, tiny, false, false},
		{"zstd incompressible, raw off", z, noise, false, false},
		{"identity never flags", identityCodec{}, tiny, true, false},
		{"raw codec never flags", rawCodec{}, tiny, true, false},
		{"a codec that never wins", &rawGuardCodec{}, big, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dst := append([]byte(nil), prefix...)
			out, f := storeBody(tc.codec, dst, tc.w, tc.allowRaw)
			if !bytes.HasPrefix(out, prefix) {
				t.Fatalf("storeBody did not append to dst")
			}
			body := out[len(prefix):]
			if got := f == rawFlag; got != tc.wantRaw {
				t.Fatalf("raw = %v, want %v (stored %d bytes of %d)", got, tc.wantRaw, len(body), len(tc.w))
			}
			if f != 0 && f != rawFlag {
				t.Fatalf("flags %#x: storeBody returns rawFlag or nothing", f)
			}
			dec := tc.codec
			if f == rawFlag {
				dec = rawCodec{}
				if !bytes.Equal(body, tc.w) {
					t.Fatalf("a raw body is not the bytes it was given")
				}
			} else if tc.allowRaw && len(body) >= len(tc.w) && dec.Name() != "identity" && dec.Name() != "raw" {
				t.Fatalf("stored %d compressed bytes for a %d-byte body with raw allowed", len(body), len(tc.w))
			}
			got, err := dec.Decompress(nil, body)
			if err != nil || !bytes.Equal(got, tc.w) {
				t.Fatalf("round trip: %v", err)
			}
		})
	}
}

// TestRawBodyBelowNeverWins pins rawBodyBelow to the encoder: no body shorter than it compresses smaller,
// with or without a dictionary, so skipping the attempt loses nothing. The bodies tried are the best case
// any content has (a run of one byte, which zstd stores as an RLE block): a frame's size depends on the
// length and the dictionary, not the content, so nothing compresses better than these do. It also checks
// the floor is tight -- at rawBodyBelow the best case does win -- so the constant is not set needlessly
// high.
func TestRawBodyBelowNeverWins(t *testing.T) {
	plain, err := NewZSTDCodec(nil)
	if err != nil {
		t.Fatal(err)
	}
	var samples [][]byte
	for i := range 400 {
		samples = append(samples, []byte(remDictAd(i)))
	}
	dict, err := TrainDict(samples)
	if err != nil {
		t.Fatal(err)
	}
	if dict, err = stampDictID(dict, 3); err != nil {
		t.Fatal(err)
	}
	withDict, err := NewZSTDCodec(dict)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []Codec{plain, withDict} {
		for n := 0; n < rawBodyBelow; n++ {
			for _, b := range []byte{0, 'a', 0xff} {
				if out := c.Compress(nil, bytes.Repeat([]byte{b}, n)); len(out) < n {
					t.Fatalf("%s: %d bytes of %#x compress to %d: rawBodyBelow (%d) skips a win",
						c.Name(), n, b, len(out), rawBodyBelow)
				}
			}
		}
	}
	if out := plain.Compress(nil, make([]byte, rawBodyBelow)); len(out) >= rawBodyBelow {
		t.Fatalf("%d zero bytes compress to %d: the floor is not tight, raise rawBodyBelow", rawBodyBelow, len(out))
	}
}

// rawShape is one store configuration the raw-record differential runs under.
type rawShape struct {
	name    string
	archive bool
	encrypt bool // Secret sealed at rest
	delta   bool // delta records (no columnarization: the two are not combined)
	compact bool // overwrite every key twice and compact before columnarizing
}

var rawShapes = []rawShape{
	{name: "mutable"},
	{name: "mutable-compacted", compact: true},
	{name: "mutable-encrypted", encrypt: true, compact: true},
	{name: "mutable-delta", delta: true},
	{name: "archive", archive: true},
}

// rawStore is a store built for one shape, closed and reopened, so every record is read back from disk.
type rawStore struct {
	c     *Collection
	a     *Archive
	dir   string
	keys  []string
	guard *rawGuardCodec
	opts  Options
	aopts ArchiveOptions
}

func (s rawShape) options(dir string, codec Codec, raw int) Options {
	o := Options{Dir: dir, Shards: 1, SegmentSize: 1 << 16, GroupSchemaCount: -1, Codec: codec, RawRecords: raw,
		ZoneAttrs: []string{"W"}, CategoricalAttrs: []string{"Owner"}, ValueAttrs: []string{"X"}, WatchHistory: 64}
	if s.encrypt {
		o.DataKey = remDictDataKey
		o.EncryptedAttrs = []string{"Secret"}
	}
	if s.delta {
		o.DeltaMax = 4
	}
	return o
}

func (s rawShape) archiveOptions(dir string, codec Codec, raw int) ArchiveOptions {
	return ArchiveOptions{Dir: dir, SegmentSize: 1 << 16, GroupSchemaCount: -1, Codec: codec, RawRecords: raw,
		ZoneAttrs: []string{"W"}}
}

// rawPatch is the delta a delta-shape store applies to key i.
func rawPatch(t *testing.T, i, round int) *classad.ClassAd {
	return mustAd(t, fmt.Sprintf(`[ W = %d; Patched = %d ]`, 5000+i+round, round))
}

// buildRawStore writes n records of remDictAd into a store of shape s whose base codec is codec, with
// Options.RawRecords raw, then columnarizes, closes and reopens it.
func buildRawStore(t *testing.T, s rawShape, codec Codec, raw, n int) rawStore {
	t.Helper()
	dir := t.TempDir()
	st := rawStore{dir: dir}
	if g, ok := codec.(*rawGuardCodec); ok {
		st.guard = g
	}
	// One attribute layout for both arms of a differential (see buildRemDictStore).
	pin := func(c *Collection) {
		for i := range min(n, 400) {
			for _, a := range mustAd(t, remDictAd(i)).AST().Attributes {
				c.intern.Intern(a.Name)
			}
		}
	}
	if s.archive {
		st.aopts = s.archiveOptions(dir, codec, raw)
		a, err := CreateArchive(st.aopts)
		if err != nil {
			t.Fatal(err)
		}
		pin(a.c)
		for i := range n {
			if err = a.Append(mustAd(t, remDictAd(i))); err != nil {
				t.Fatal(err)
			}
		}
		a.c.colBudget = 1 << 20
		if !a.BuildAndEnableSchemaScan(4096, 8) {
			t.Fatal("schema scan did not enable")
		}
		for a.c.ColumnarizeSealed() > 0 {
		}
		if err = a.Close(); err != nil {
			t.Fatal(err)
		}
		if a, err = OpenArchive(st.aopts); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = a.Close() })
		st.a, st.c = a, a.c
		return st
	}
	st.opts = s.options(dir, codec, raw)
	c, err := Open(st.opts)
	if err != nil {
		t.Fatal(err)
	}
	pin(c)
	for i := range n {
		k := fmt.Sprintf("%d.0", i)
		st.keys = append(st.keys, k)
		if err = c.Put([]byte(k), mustAd(t, remDictAd(i))); err != nil {
			t.Fatal(err)
		}
	}
	if s.compact {
		for range 2 {
			for i := range n {
				if err = c.Put([]byte(st.keys[i]), mustAd(t, remDictAd(i))); err != nil {
					t.Fatal(err)
				}
			}
		}
		if c.Compact() == 0 {
			t.Fatal("nothing was compacted")
		}
	}
	if s.delta {
		for round := range 3 {
			tx := c.Begin()
			for i := 0; i < n; i += 3 {
				tx.PatchAttrs([]byte(st.keys[i]), rawPatch(t, i, round), nil)
			}
			if r := tx.Commit(); r.Conflicted() {
				t.Fatal("patch conflicted")
			}
		}
		if deltas, _ := c.DeltaStats(); deltas == 0 {
			t.Fatal("no delta record was written")
		}
	} else {
		c.colBudget = 1 << 20
		if !c.BuildAndEnableSchemaScan(4096, 8) {
			t.Fatal("schema scan did not enable")
		}
		for c.ColumnarizeSealed() > 0 {
		}
	}
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}
	if c, err = Open(st.opts); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	st.c = c
	return st
}

// rawCensus is what a store holds on disk.
type rawCensus struct {
	data, raw, markers, rawMarkers int
	colSegs, colV4                 int
	segsMixed                      int // segments holding raw and compressed data records both
	rawDelta, rawRemnant, rawWhole int
}

func takeRawCensus(t *testing.T, c *Collection) rawCensus {
	t.Helper()
	var r rawCensus
	for _, sh := range c.shards {
		sh.mu.RLock()
		segs := append([]*segment(nil), sh.segs...)
		sh.mu.RUnlock()
		for _, seg := range segs {
			if seg == nil {
				continue
			}
			nRaw, nComp := 0, 0
			for off := 0; off < seg.used; {
				o := uint32(off)
				total := recTotalLen(seg.data, o)
				if total == 0 {
					break
				}
				off += int(total)
				if recIsMarker(seg.data, o) {
					r.markers++
					if recIsRaw(seg.data, o) {
						r.rawMarkers++
					}
					continue
				}
				r.data++
				if !recIsRaw(seg.data, o) {
					nComp++
					continue
				}
				nRaw++
				r.raw++
				switch {
				case recIsDelta(seg.data, o):
					r.rawDelta++
				case recIsStripped(seg.data, o):
					r.rawRemnant++
				default:
					r.rawWhole++
				}
			}
			if nRaw > 0 && nComp > 0 {
				r.segsMixed++
			}
			if cn := seg.colNative.Load(); cn != nil {
				r.colSegs++
				if _, v, err := splitColPayload(recPayload(seg.data, cn.rec)); err == nil && v >= colPayloadVersionRaw && cn.seg.rawRecords {
					r.colV4++
				}
				if cn.seg.rawRecords != (nRaw > 0) && nRaw > 0 {
					t.Errorf("%s holds %d raw records under a payload that does not say so", seg.path, nRaw)
				}
			}
		}
	}
	return r
}

// rawExtraReads adds the read paths remDictReads does not cover: watch catch-up, ForEachAd, Match,
// time travel, CodecStats' record count, samples, index- and zone-pruned queries, and aggregates.
func rawExtraReads(t *testing.T, c *Collection, out map[string][]string) {
	t.Helper()
	add := func(path, v string) { out[path] = append(out[path], v) }

	ctx, cancel := context.WithCancel(context.Background())
	seq, err := c.Watch(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var watched []string
	for ev := range seq {
		if ev.Kind == WatchSynced {
			break
		}
		if ev.Kind == WatchUpsert && ev.Ad != nil {
			watched = append(watched, string(ev.Key)+" "+canonAd(ev.Ad))
		}
	}
	cancel()
	sort.Strings(watched)
	out["Watch catch-up"] = watched

	var each []string
	c.ForEachAd(func(key string, ad *classad.ClassAd) bool {
		each = append(each, key+" "+canonAd(ad))
		return true
	})
	sort.Strings(each)
	out["ForEachAd"] = each

	job := mustAd(t, `[ MyType = "Job"; Requirements = TARGET.W > 1010 && TARGET.Owner == "user1"; Memory = 5000; Arch = "X86_64" ]`)
	for ad := range c.Match(job) {
		add("Match", canonAd(ad))
	}
	for _, ad := range c.MatchSorted(job, 50) {
		add("MatchSorted", canonAd(ad))
	}
	for _, expr := range []string{`Owner == "user3"`, "X > 2030", "W >= 1030 && W <= 1032", "Patched =!= undefined"} {
		q, err := vm.Parse(expr)
		if err != nil {
			t.Fatal(err)
		}
		for ad := range c.Query(q) {
			add("Query/indexed "+expr, canonAd(ad))
		}
		ns, ok := c.NumStatsQuery(q, "X")
		add("NumStatsQuery "+expr, fmt.Sprint(ns, ok))
	}
	cs := c.CodecStats(1 << 20)
	add("CodecStats", fmt.Sprint(cs.SampleRecords, cs.UncompressedBytes))
	samples := c.CollectSamples(1 << 20)
	add("CollectSamples", fmt.Sprint(len(samples)))
}

// TestRawRecordsEveryReadPath is the coverage argument for rawFlag. The store's codec never makes a
// body smaller, so with raw records allowed every data record is stored raw -- whole records, remnants,
// deltas, compaction output, records with sealed values -- and its Decompress refuses anything that is
// not one of its own frames. A read site that ignored the flag would hand it a raw body: the read fails,
// the record drops out of that path's results, and the guard counts it. So every read path is compared
// with the same store written with raw records off, and the guard must never have been asked to
// decompress anything in the raw store at all.
func TestRawRecordsEveryReadPath(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	for _, s := range rawShapes {
		t.Run(s.name, func(t *testing.T) {
			t.Parallel()
			const n = 1200
			off := buildRawStore(t, s, &rawGuardCodec{}, -1, n)
			on := buildRawStore(t, s, &rawGuardCodec{}, 1, n)

			offC, onC := takeRawCensus(t, off.c), takeRawCensus(t, on.c)
			t.Logf("off: %+v", offC)
			t.Logf(" on: %+v", onC)
			if offC.raw != 0 {
				t.Fatalf("raw records off, but %d records are raw", offC.raw)
			}
			if onC.data == 0 || onC.raw != onC.data {
				t.Fatalf("raw records on under a codec that never wins: %d of %d data records raw", onC.raw, onC.data)
			}
			if onC.rawMarkers != 0 || offC.rawMarkers != 0 {
				t.Fatalf("a marker carries rawFlag")
			}
			if s.delta && onC.rawDelta == 0 {
				t.Fatalf("no raw delta record: the delta case is not covered")
			}
			if !s.delta && (onC.rawRemnant == 0 || onC.colSegs == 0 || onC.colV4 != onC.colSegs) {
				t.Fatalf("columnarized: want raw remnants under version 4 payloads: %+v", onC)
			}

			offReads := remDictReads(t, off.c, off.keys)
			onReads := remDictReads(t, on.c, on.keys)
			rawExtraReads(t, off.c, offReads)
			rawExtraReads(t, on.c, onReads)
			nonEmpty := []string{"Watch catch-up", "ForEachAd", "Match", "Query/indexed Owner == \"user3\""}
			if s.delta {
				nonEmpty = append(nonEmpty, "Query/indexed Patched =!= undefined")
			}
			// Compared as sets: a delta store collapses its chains in the background, so the order a scan
			// meets keys in is not the same from one store to the next even when the records are.
			for _, m := range []map[string][]string{offReads, onReads} {
				for _, v := range m {
					sort.Strings(v)
				}
			}
			diffRemDictReads(t, s.name, offReads, onReads, nonEmpty...)

			if g := off.guard; g.refused.Load() != 0 {
				t.Errorf("raw off: the guard refused %d decompressions", g.refused.Load())
			}
			if g := on.guard; g.calls.Load() != 0 {
				t.Errorf("raw on: the segment codec was asked to decompress %d times (%d of them raw bodies); "+
					"every record is raw, so some read site ignored rawFlag", g.calls.Load(), g.refused.Load())
			}
		})
	}
}

// TestRawRecordsMixedSegment stores raw and compressed records side by side in one segment under a
// trained dictionary -- the production shape, where the flag varies record by record -- and checks
// they read back, survive a reopen whose recovery has to walk every record, and pass fsck with the
// dictionary probe intact.
func TestRawRecordsMixedSegment(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	dir := t.TempDir()
	opts := Options{Dir: dir, Shards: 1, SegmentSize: 1 << 16, RawRecords: 1}
	c, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{}
	put := func(k, src string) {
		ad := mustAd(t, src)
		if perr := c.Put([]byte(k), ad); perr != nil {
			t.Fatal(perr)
		}
		want[k] = canonAd(ad)
	}
	for i := range 300 {
		put(fmt.Sprintf("big%d", i), remDictAd(i))
	}
	if _, err = c.RetrainDict(0); err != nil {
		t.Fatal(err)
	}
	// Interleaved: a tiny ad is below rawBodyBelow, an ordinary one compresses well under the
	// dictionary, and one holding a long run of noise does not compress at all. The noisy ones are
	// the largest records, which are what fsck takes as dictionary probe samples.
	noise := func(i int) string {
		b := make([]byte, 600)
		x := uint32(i)*2654435761 + 1
		for j := range b {
			x ^= x << 13
			x ^= x >> 17
			x ^= x << 5
			b[j] = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"[x%62]
		}
		return string(b)
	}
	for i := range 3000 {
		switch {
		case i%50 == 1:
			put(fmt.Sprintf("n%d", i), fmt.Sprintf(`[ Noise = %q ]`, noise(i)))
		case i%2 == 0:
			put(fmt.Sprintf("t%d", i), fmt.Sprintf(`[ A = %d ]`, i%7))
		default:
			put(fmt.Sprintf("big%d", 300+i), remDictAd(300+i))
		}
	}
	cen := takeRawCensus(t, c)
	if cen.segsMixed == 0 || cen.rawWhole == 0 || cen.raw == cen.data {
		t.Fatalf("no segment mixes raw and compressed records: %+v", cen)
	}
	check := func(c *Collection, when string) {
		t.Helper()
		got := 0
		for k, w := range want {
			ad, ok := c.Get([]byte(k))
			if !ok {
				t.Fatalf("%s: Get %s: missing", when, k)
			}
			if canonAd(ad) != w {
				t.Fatalf("%s: Get %s:\n%s\nwant\n%s", when, k, canonAd(ad), w)
			}
			got++
		}
		n := 0
		for range c.Scan() {
			n++
		}
		if n != len(want) {
			t.Fatalf("%s: Scan returned %d ads, want %d", when, n, len(want))
		}
		if cs := c.CodecStats(1 << 20); cs.SampleRecords != len(want) {
			t.Fatalf("%s: CodecStats decoded %d records, want %d", when, cs.SampleRecords, len(want))
		}
	}
	check(c, "live")
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}

	rep, err := Fsck(dir)
	if err != nil {
		t.Fatal(err)
	}
	if recs, runs, bad := rep.Totals(); runs != 0 || bad != 0 || recs == 0 {
		t.Fatalf("fsck: %d records, %d damaged runs, %d damaged records\n%s", recs, runs, bad, rep)
	}
	if segs, recs := rep.Undecodable(); segs != 0 || recs != 0 {
		t.Fatalf("fsck: %d undecodable segments, %d records\n%s", segs, recs, rep)
	}
	probed := 0
	for _, s := range rep.Segments {
		probed += s.probed
		if s.probeFailures != 0 || s.DictUnusable {
			t.Fatalf("fsck: the dictionary probe failed %d of %d samples in %s", s.probeFailures, s.probed, s.Path)
		}
	}
	if probed == 0 {
		t.Fatal("fsck probed no dictionary: the probe is not covered")
	}

	// Recovery: with the sidecars and the directory snapshot gone, Open walks every record and verifies
	// its checksum, which reads the key length through the flag bits.
	removeRecoveryShortcuts(t, dir)
	pastDamage := RecordsPastDamage()
	if c, err = Open(opts); err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if d := RecordsPastDamage() - pastDamage; d != 0 {
		t.Fatalf("recovery stopped at %d records it took for damage", d)
	}
	check(c, "recovered")
	if after := takeRawCensus(t, c); after.raw != cen.raw || after.data != cen.data {
		t.Fatalf("recovery changed the records: %+v, was %+v", after, cen)
	}
	// And a compaction carries them: overwrite every key once so the shard is worth compacting.
	for k := range want {
		ad, _ := c.Get([]byte(k))
		if err := c.Put([]byte(k), ad); err != nil {
			t.Fatal(err)
		}
	}
	if c.Compact() == 0 {
		t.Fatal("nothing was compacted")
	}
	check(c, "compacted")
	if after := takeRawCensus(t, c); after.rawWhole == 0 {
		t.Fatalf("compaction stored nothing raw: %+v", after)
	}
}

// removeRecoveryShortcuts deletes every per-segment sidecar and directory snapshot under dir, so the
// next Open walks every record of every segment.
func removeRecoveryShortcuts(t *testing.T, dir string) {
	t.Helper()
	err := filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		name := info.Name()
		if strings.HasSuffix(name, ".idx") || strings.HasSuffix(name, ".kidx") || name == dirSnapName {
			return os.Remove(p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestRawRemnantsDefaultAndRollback: by default a columnarized segment's remnants are stored raw when
// that is smaller, under payload version 4 -- the version an older build refuses rather than misread.
// A store opened with RawRecords negative stores nothing raw, and its schema review rewrites the version
// 4 payloads back to ones an older build reads.
func TestRawRemnantsDefaultAndRollback(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	z, err := NewZSTDCodec(nil)
	if err != nil {
		t.Fatal(err)
	}
	gen := func(i int) string {
		return fmt.Sprintf(`[ ClusterId = %d; ProcId = %d; Owner = "u%d"; W = %d; X = %d ]`, i/10, i%10, i%5, i%97, i*3)
	}
	dir := t.TempDir()
	opts := Options{Dir: dir, Shards: 1, SegmentSize: 1 << 16, GroupSchemaCount: -1, Codec: z}
	c, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	const n = 3000
	for i := range n {
		if err = c.Put([]byte(fmt.Sprint(i)), mustAd(t, gen(i))); err != nil {
			t.Fatal(err)
		}
	}
	c.colBudget = 1 << 20
	if !c.BuildAndEnableSchemaScan(4096, 8) {
		t.Fatal("schema scan did not enable")
	}
	for c.ColumnarizeSealed() > 0 {
	}
	cen := takeRawCensus(t, c)
	if cen.colSegs == 0 || cen.colV4 != cen.colSegs || cen.rawRemnant == 0 || cen.rawWhole != 0 {
		t.Fatalf("default: want raw remnants under version 4 payloads and no raw whole record: %+v", cen)
	}
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}
	rep, err := Fsck(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, runs, bad := rep.Totals(); runs != 0 || bad != 0 {
		t.Fatalf("fsck reports damage on a store of raw remnants:\n%s", rep)
	}
	v4 := 0
	for _, s := range rep.Segments {
		if s.ColumnarUnsupported {
			t.Fatalf("fsck: this build does not read its own payload:\n%s", rep)
		}
		if s.ColumnarVersion >= colPayloadVersionRaw {
			v4++
		}
	}
	if v4 != cen.colSegs {
		t.Fatalf("fsck: %d version 4 payloads, want %d", v4, cen.colSegs)
	}

	opts.RawRecords = -1
	if c, err = Open(opts); err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	// The committed schema comes back with the store, so the review can tell the version 4 payloads
	// are stale before anything rewrites them.
	st := c.schemaScan.Load()
	if st == nil {
		t.Fatal("no committed schema after reopen")
	}
	if got := c.staleSegmentCount(st); got != cen.colSegs {
		t.Fatalf("raw records off: %d stale segments, want every version 4 one (%d)", got, cen.colSegs)
	}
	if recolumnarizeAll(t, c) == 0 {
		t.Fatal("nothing was re-columnarized")
	}
	after := takeRawCensus(t, c)
	if after.raw != 0 || after.colV4 != 0 || after.colSegs != cen.colSegs {
		t.Fatalf("after the rollback rewrite: %+v", after)
	}
	for i := range n {
		ad, ok := c.Get([]byte(fmt.Sprint(i)))
		if !ok || canonAd(ad) != canonAd(mustAd(t, gen(i))) {
			t.Fatalf("record %d after the rollback rewrite: %v", i, ok)
		}
	}
}

// TestColPayloadRefusedBesideUnmarkedRaw: a columnar payload that does not admit raw records is never
// written into a segment holding one, so a writer that stored a remnant raw and forgot the version
// leaves no segment an older build would open and misread.
func TestColPayloadRefusedBesideUnmarkedRaw(t *testing.T) {
	s := newSegment(0, 1<<12, identityCodec{})
	if _, ok := s.appendFlagged(1, noLoc, []byte("k"), []byte("tiny"), colFlag|rawFlag); !ok {
		t.Fatal("append")
	}
	blob := func(v uint32) []byte {
		b := appendU32(nil, colPayloadMagic)
		return appendU32(b, v)
	}
	if s.appendCol(blob(colPayloadVersionLists)) {
		t.Fatal("a version 3 payload was written beside a raw record")
	}
	if !s.appendCol(blob(colPayloadVersionRaw)) {
		t.Fatal("a version 4 payload was refused")
	}
	plain := newSegment(0, 1<<12, identityCodec{})
	if !plain.appendCol(blob(colPayloadVersionLists)) {
		t.Fatal("a segment with no raw record refused a version 3 payload")
	}
}

// TestColPayloadRawFlagGuardsAppend: every payload is version 5, so beside a raw record appendCol decides
// by the payload's raw flag, not its version: a payload whose flag is clear is refused there, one whose
// flag is set is written, and a segment with no raw record takes either.
func TestColPayloadRawFlagGuardsAppend(t *testing.T) {
	c := New(Options{Shards: 1})
	defer c.Close()
	cs := metaHeapSegment(t, c, 1, 16)
	cs.rawRecords = false
	unmarked := marshalColPayload(cs, c.intern.Name)
	cs.rawRecords = true
	marked := marshalColPayload(cs, c.intern.Name)
	for _, blob := range [][]byte{unmarked, marked} {
		if _, v, err := splitColPayload(blob); err != nil || v != colPayloadVersionSortedMeta {
			t.Fatalf("setup: payload version %d, err %v", v, err)
		}
	}
	newRaw := func() *segment {
		s := newSegment(0, 1<<20, identityCodec{})
		if _, ok := s.appendFlagged(1, noLoc, []byte("k"), []byte("tiny"), colFlag|rawFlag); !ok {
			t.Fatal("append")
		}
		return s
	}
	if newRaw().appendCol(unmarked) {
		t.Error("a payload not marked raw was written beside a raw record")
	}
	if !newRaw().appendCol(marked) {
		t.Error("a payload marked raw was refused beside a raw record")
	}
	if !newSegment(0, 1<<20, identityCodec{}).appendCol(unmarked) {
		t.Error("a segment with no raw record refused a payload not marked raw")
	}
}

// TestRecBodyReadsTheFlag: recBody hands back rawCodec for a raw record and the segment's codec for any
// other, and the flag does not leak into the key length.
func TestRecBodyReadsTheFlag(t *testing.T) {
	z, err := NewZSTDCodec(nil)
	if err != nil {
		t.Fatal(err)
	}
	s := newSegment(0, 1<<12, z)
	key := []byte("a-key")
	w := []byte("wire bytes, long enough to compress: aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	comp := z.Compress(nil, w)
	o1, _ := s.appendFlagged(1, noLoc, key, comp, deltaFlag)
	o2, _ := s.appendFlagged(2, noLoc, key, w, deltaFlag|rawFlag)
	for _, o := range []uint32{o1, o2} {
		if !bytes.Equal(recKey(s.data, o), key) || !recIsDelta(s.data, o) || recIsMarker(s.data, o) {
			t.Fatalf("record at %d: key %q delta %v", o, recKey(s.data, o), recIsDelta(s.data, o))
		}
		body, codec := recBody(s.data, o, z)
		got, err := codec.Decompress(nil, body)
		if err != nil || !bytes.Equal(got, w) {
			t.Fatalf("record at %d (raw %v) under %s: %v", o, recIsRaw(s.data, o), codec.Name(), err)
		}
	}
	if _, c := recBody(s.data, o1, z); c != z {
		t.Fatalf("a compressed record decodes under %s", c.Name())
	}
	if _, c := recBody(s.data, o2, z); bodyFlags(c) != rawFlag {
		t.Fatalf("a raw record decodes under %s", c.Name())
	}
	if srcHdrFlags(s.data, o2)&rawFlag != 0 {
		t.Fatal("srcHdrFlags carries rawFlag: a copy that re-encodes the body would label its output raw")
	}
}

// TestRawRecordsLiveWatch: a watcher is handed each committed write's stored bytes with the codec that
// decodes them, not the record it was written into, so every write path has to say when those bytes are
// raw. The codec never wins, so every write is raw, and an event decoded with the segment codec is
// refused by it and never arrives.
func TestRawRecordsLiveWatch(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	t.Run("mutable", func(t *testing.T) {
		g := &rawGuardCodec{}
		c, err := Open(Options{Dir: t.TempDir(), Shards: 2, Codec: g, RawRecords: 1, WatchHistory: 1024, DeltaMax: 4})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if err := c.Put([]byte("base"), mustAd(t, `[ Id = 0; W = 1 ]`)); err != nil {
			t.Fatal(err)
		}
		events := rawLiveWatch(t, c)
		writes := map[string]bool{}
		if err := c.Put([]byte("put"), mustAd(t, `[ Id = 1; W = 2 ]`)); err != nil {
			t.Fatal(err)
		}
		writes["put"] = true
		if err := c.Update([]AdUpdate{{Key: []byte("update"), Ad: mustAd(t, `[ Id = 2; W = 3 ]`)}}); err != nil {
			t.Fatal(err)
		}
		writes["update"] = true
		if err := c.UpdateOld([]OldAdUpdate{{Key: []byte("old"), Text: "Id = 3\nW = 4"}}); err != nil {
			t.Fatal(err)
		}
		writes["old"] = true
		tx := c.Begin()
		tx.Put([]byte("txn"), mustAd(t, `[ Id = 4; W = 5 ]`))
		tx.PatchAttrs([]byte("base"), mustAd(t, `[ W = 6 ]`), nil)
		if r := tx.Commit(); r.Conflicted() {
			t.Fatal("conflicted")
		}
		writes["txn"], writes["base"] = true, true
		rawCheckLiveEvents(t, c, events, writes)
		if n := g.calls.Load(); n != 0 {
			t.Fatalf("the segment codec was asked to decompress %d times; every record is raw", n)
		}
	})
	t.Run("archive-deferred", func(t *testing.T) {
		g := &rawGuardCodec{}
		a, err := CreateArchive(ArchiveOptions{Dir: t.TempDir(), Codec: g, RawRecords: 1})
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		seq, err := a.Watch(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		events := make(chan WatchEvent, 128)
		go func() {
			for ev := range seq {
				events <- ev
			}
			close(events)
		}()
		for ev := range events {
			if ev.Kind == WatchSynced {
				break
			}
		}
		const n = 20
		for i := range n {
			if err := a.AppendDeferred(mustAd(t, fmt.Sprintf(`[ Id = %d; W = %d ]`, i, i*3))); err != nil {
				t.Fatal(err)
			}
		}
		if err := a.Flush(); err != nil {
			t.Fatal(err)
		}
		got := map[int64]bool{}
		deadline := time.After(5 * time.Second)
		for len(got) < n {
			select {
			case ev := <-events:
				if ev.Kind != WatchUpsert {
					continue
				}
				if ev.Ad == nil {
					t.Fatal("a live event arrived with no ad")
				}
				id, _ := ev.Ad.EvaluateAttrInt("Id")
				w, _ := ev.Ad.EvaluateAttrInt("W")
				if w != id*3 {
					t.Fatalf("event for Id %d has W %d", id, w)
				}
				got[id] = true
			case <-deadline:
				t.Fatalf("%d of %d deferred appends reached the watcher", len(got), n)
			}
		}
		if calls := g.calls.Load(); calls != 0 {
			t.Fatalf("the segment codec was asked to decompress %d times; every record is raw", calls)
		}
	})
}

// rawLiveWatch starts a watch on c and drains its catch-up, returning the live events.
func rawLiveWatch(t *testing.T, c *Collection) <-chan WatchEvent {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	seq, err := c.Watch(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	events := make(chan WatchEvent, 128)
	go func() {
		for ev := range seq {
			events <- ev
		}
		close(events)
	}()
	for ev := range events {
		if ev.Kind == WatchSynced {
			break
		}
	}
	return events
}

// rawCheckLiveEvents waits for an upsert of every key in writes and checks each against Get.
func rawCheckLiveEvents(t *testing.T, c *Collection, events <-chan WatchEvent, writes map[string]bool) {
	t.Helper()
	got := map[string]string{}
	deadline := time.After(5 * time.Second)
	for len(got) < len(writes) {
		select {
		case ev := <-events:
			if ev.Kind != WatchUpsert {
				continue
			}
			if ev.Ad == nil {
				t.Fatalf("live event for %s arrived with no ad", ev.Key)
			}
			got[string(ev.Key)] = canonAd(ev.Ad)
		case <-deadline:
			t.Fatalf("live events: got %d of %d (%v)", len(got), len(writes), got)
		}
	}
	for k := range writes {
		ad, ok := c.Get([]byte(k))
		if !ok {
			t.Fatalf("Get %s: missing", k)
		}
		if got[k] != canonAd(ad) {
			t.Fatalf("live event for %s:\n%s\nGet:\n%s", k, got[k], canonAd(ad))
		}
	}
}

// TestRawRecordsInMemoryCompaction: an in-memory collection compacts by copying each record's bytes
// as they are stored, and the copy has to keep the flag that says how.
func TestRawRecordsInMemoryCompaction(t *testing.T) {
	g := &rawGuardCodec{}
	c := New(Options{Shards: 1, SegmentSize: 1 << 14, Codec: g, RawRecords: 1})
	const n = 600
	// Three keys in four deleted, so every segment is mostly dead but none wholly: the shard is
	// rewritten rather than merely having dead segments unlinked.
	for i := range n {
		if err := c.Put([]byte(fmt.Sprint(i)), mustAd(t, remDictAd(i))); err != nil {
			t.Fatal(err)
		}
	}
	for i := range n {
		if i%4 != 0 && !c.Delete([]byte(fmt.Sprint(i))) {
			t.Fatalf("delete %d", i)
		}
	}
	sh := c.shards[0]
	sh.mu.RLock()
	rewrite := sh.shouldCompact()
	sh.mu.RUnlock()
	if !rewrite {
		t.Fatal("the shard is not over the compaction threshold: nothing would be rewritten")
	}
	if c.Compact() == 0 {
		t.Fatal("nothing was compacted")
	}
	if cen := takeRawCensus(t, c); cen.raw != cen.data || cen.data == 0 {
		t.Fatalf("after compaction: %+v", cen)
	}
	for i := 0; i < n; i += 4 {
		ad, ok := c.Get([]byte(fmt.Sprint(i)))
		if !ok || canonAd(ad) != canonAd(mustAd(t, remDictAd(i))) {
			t.Fatalf("record %d after compaction: found=%v", i, ok)
		}
	}
	if got := c.Len(); got != n/4 {
		t.Fatalf("%d records after compaction, want %d", got, n/4)
	}
	if calls := g.calls.Load(); calls != 0 {
		t.Fatalf("the segment codec was asked to decompress %d times; every record is raw", calls)
	}
}

// decompressRec decodes the data record at off in data, honoring rawFlag: segCodec is the codec of
// the segment the record is in, which a raw record is not decoded with.
func decompressRec(data []byte, off uint32, segCodec Codec, dst []byte) ([]byte, error) {
	body, codec := recBody(data, off, segCodec)
	return codec.Decompress(dst, body)
}
