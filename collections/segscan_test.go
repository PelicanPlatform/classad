package collections

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections/vm"
)

// buildScanArchive writes a closed archive holding row-form segments under the base codec, row-form
// segments under a trained dictionary, and columnarized ones, with a sealed attribute. It returns
// the options it was written with and how many ads it holds.
func buildScanArchive(t *testing.T) (ArchiveOptions, int) {
	t.Helper()
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	codec, err := NewZSTDCodec(nil)
	if err != nil {
		t.Fatal(err)
	}
	opts := ArchiveOptions{Dir: t.TempDir(), SegmentSize: 1 << 14, Codec: codec, GroupSchemaCount: -1,
		DataKey: colMergeKey(), EncryptedAttrs: []string{"Secret"}}
	a, err := CreateArchive(opts)
	if err != nil {
		t.Fatal(err)
	}
	const n = 1600
	appendRange := func(lo, hi int) {
		for i := lo; i < hi; i++ {
			if err := a.Append(mustParse(t, colMergeAdText(i))); err != nil {
				t.Fatal(err)
			}
		}
	}
	appendRange(0, 500)
	if _, err := a.RetrainDict(0); err != nil {
		t.Fatal(err)
	}
	appendRange(500, 1000)
	a.c.waitColSeal()
	installFixtureSchema(t, a.c)
	appendRange(1000, n)
	a.c.waitColSeal()
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	return opts, n
}

// scannedSegment is what ScanSegments yields for one segment: its info and the canonical text of
// each record's ad.
type scannedSegment struct {
	info SegmentInfo
	ads  []string
	kept []*classad.ClassAd // the ads themselves, read only after the scan has unmapped everything
}

func scanAll(t *testing.T, scan func(fn func(SegmentInfo, *SegmentRecord) error) error) []*scannedSegment {
	t.Helper()
	var out []*scannedSegment
	err := scan(func(seg SegmentInfo, rec *SegmentRecord) error {
		if rec == nil {
			if seg.Err != nil {
				t.Errorf("%s: %v", seg.Path, seg.Err)
			}
			out = append(out, &scannedSegment{info: seg})
			return nil
		}
		cur := out[len(out)-1]
		if cur.info.Path != seg.Path {
			t.Fatalf("record of %s announced under %s", seg.Path, cur.info.Path)
		}
		if rec.Err != nil {
			t.Errorf("%s at %d: %v", seg.Path, rec.Offset, rec.Err)
			return nil
		}
		if rec.Kind != SegmentAd {
			t.Errorf("%s at %d: kind %v", seg.Path, rec.Offset, rec.Kind)
			return nil
		}
		if rec.Seq < seg.MinSeq || rec.Seq > seg.MaxSeq {
			t.Errorf("%s at %d: seq %d outside [%d, %d]", seg.Path, rec.Offset, rec.Seq, seg.MinSeq, seg.MaxSeq)
		}
		cur.kept = append(cur.kept, rec.Ad)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// Rendered only now, with every segment unmapped: an ad that still referred to a mapping
	// would fault here.
	for _, s := range out {
		for _, ad := range s.kept {
			s.ads = append(s.ads, canonAd(ad))
		}
		s.kept = nil
	}
	for _, s := range out {
		if len(s.ads) != s.info.Records {
			t.Errorf("%s: %d records yielded, info says %d", s.info.Path, len(s.ads), s.info.Records)
		}
	}
	return out
}

func multiset(segs []*scannedSegment) map[string]int {
	out := map[string]int{}
	for _, s := range segs {
		for _, a := range s.ads {
			out[a]++
		}
	}
	return out
}

func archiveAds(t *testing.T, opts ArchiveOptions) map[string]int {
	t.Helper()
	a, err := OpenArchive(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	q, err := vm.Parse("true")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]int{}
	for ad := range a.Query(q) {
		out[canonAd(ad)]++
	}
	return out
}

func diffMultisets(t *testing.T, what string, got, want map[string]int) {
	t.Helper()
	bad := 0
	for k, n := range want {
		if got[k] != n {
			if bad < 3 {
				t.Errorf("%s: %d of %s; want %d", what, got[k], k, n)
			}
			bad++
		}
	}
	for k, n := range got {
		if _, ok := want[k]; !ok {
			if bad < 3 {
				t.Errorf("%s: %d unexpected %s", what, n, k)
			}
			bad++
		}
	}
	if bad > 0 {
		t.Errorf("%s: %d differences", what, bad)
	}
}

// treeState records every file under dir with its mode, size, modification time and contents, to
// show a pass changed nothing.
func treeState(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.Walk(dir, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		sum := uint32(0)
		if fi.Mode().IsRegular() {
			b, rerr := os.ReadFile(p)
			if rerr != nil {
				return rerr
			}
			sum = crc32.ChecksumIEEE(b)
		}
		out[p] = fmt.Sprintf("%v %v %d %d %08x", fi.IsDir(), fi.Mode(), fi.Size(), fi.ModTime().UnixNano(), sum)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestScanSegmentsYieldsWhatOpenReturns: the reader's records over every segment are exactly the
// ads Open and a scan return, across row-form, dictionary-compressed, interned and columnarized
// segments and a sealed attribute -- and the reader writes nothing.
func TestScanSegmentsYieldsWhatOpenReturns(t *testing.T) {
	opts, n := buildScanArchive(t)
	before := treeState(t, opts.Dir)
	segs := scanAll(t, func(fn func(SegmentInfo, *SegmentRecord) error) error { return ScanArchiveSegments(opts, fn) })
	if after := treeState(t, opts.Dir); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Errorf("ScanSegments changed the store:\nbefore %v\nafter  %v", before, after)
	}

	var columnar, rowForm, dicted, interned, total int
	seqs := map[uint64]bool{}
	for _, s := range segs {
		t.Logf("%s: %d records, seq [%d, %d], dict %d, columnar %v, interned %v, damaged %v",
			filepath.Base(s.info.Path), s.info.Records, s.info.MinSeq, s.info.MaxSeq, s.info.DictID,
			s.info.Columnar, s.info.Interned, s.info.Damaged)
		if s.info.Damaged {
			t.Errorf("%s: damaged: %v", s.info.Path, s.info.Damage)
		}
		if s.info.Shard != 0 || filepath.Dir(s.info.Path) != filepath.Join(opts.Dir, "0") {
			t.Errorf("%s: shard %d", s.info.Path, s.info.Shard)
		}
		total += s.info.Records
		if s.info.Records == 0 {
			continue
		}
		if seqs[s.info.FileNum] {
			t.Errorf("file number %d twice", s.info.FileNum)
		}
		seqs[s.info.FileNum] = true
		switch {
		case s.info.Columnar:
			columnar++
		default:
			rowForm++
		}
		if s.info.DictID != 0 {
			dicted++
		}
		if s.info.Interned {
			interned++
		}
	}
	if columnar == 0 || rowForm == 0 || dicted == 0 {
		t.Fatalf("fixture: %d columnar, %d row-form, %d dictionary-compressed segments; want some of each",
			columnar, rowForm, dicted)
	}
	t.Logf("%d segments: %d columnar, %d row-form, %d dictionary-compressed, %d interned",
		len(segs), columnar, rowForm, dicted, interned)
	if total != n {
		t.Errorf("%d records over all segments; want %d", total, n)
	}
	got := multiset(segs)
	want := archiveAds(t, opts)
	if len(want) == 0 {
		t.Fatal("control: the archive returned nothing")
	}
	diffMultisets(t, "scan vs Open", got, want)
	// The sealed attribute was opened, not withheld.
	for k := range got {
		if !strings.Contains(k, `secret="s`) {
			t.Fatalf("an ad without its sealed value: %s", k)
		}
		break
	}
}

// TestScanSegmentsSeesADuplicatedSegment: a copy of a sealed segment under a new file number is its
// own segment to the reader, with the same records, so the application can tell the two apart.
func TestScanSegmentsSeesADuplicatedSegment(t *testing.T) {
	opts, _ := buildScanArchive(t)
	orig, dup := duplicateSealedSegment(t, opts.Dir, true)

	segs := scanAll(t, func(fn func(SegmentInfo, *SegmentRecord) error) error { return ScanArchiveSegments(opts, fn) })
	var o, d *scannedSegment
	for _, s := range segs {
		switch s.info.Path {
		case orig:
			o = s
		case dup:
			d = s
		}
	}
	if o == nil || d == nil {
		t.Fatalf("original %v, copy %v: both must be scanned", o != nil, d != nil)
	}
	if o.info.FileNum == d.info.FileNum {
		t.Errorf("both copies report file number %d", o.info.FileNum)
	}
	if o.info.Records == 0 || o.info.Records != d.info.Records || o.info.MinSeq != d.info.MinSeq ||
		o.info.MaxSeq != d.info.MaxSeq {
		t.Errorf("original %+v; copy %+v", o.info, d.info)
	}
	diffMultisets(t, "copy vs original", multiset([]*scannedSegment{d}), multiset([]*scannedSegment{o}))
}

// TestScanSegmentsSkipAndStop: ErrSkipSegment skips one segment's records; any other error stops
// the scan and comes back.
func TestScanSegmentsSkipAndStop(t *testing.T) {
	opts, _ := buildScanArchive(t)
	announced, records := 0, 0
	err := ScanArchiveSegments(opts, func(seg SegmentInfo, rec *SegmentRecord) error {
		if rec == nil {
			announced++
			return ErrSkipSegment
		}
		records++
		return nil
	})
	if err != nil || announced < 2 || records != 0 {
		t.Fatalf("skip: err %v, %d segments, %d records", err, announced, records)
	}
	err = ScanArchiveSegments(opts, func(seg SegmentInfo, rec *SegmentRecord) error {
		if rec != nil {
			return io.ErrUnexpectedEOF
		}
		return nil
	})
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("stop: %v", err)
	}
}

// TestScanSegmentsRefusesPendingRecovery: an interrupted rewrite or a retire note changes the
// segment set when the store is opened, so the reader refuses rather than read the set Open would
// not load.
func TestScanSegmentsRefusesPendingRecovery(t *testing.T) {
	for _, name := range []string{"tmp-merge-99.d0.dat" + mergeMarkerSuffix, "seg-1.d0.dat" + retireNoteSuffix} {
		t.Run(name, func(t *testing.T) {
			opts, _ := buildScanArchive(t)
			if err := os.WriteFile(filepath.Join(opts.Dir, "0", name), []byte("seg-1.d0.dat\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			err := ScanArchiveSegments(opts, func(SegmentInfo, *SegmentRecord) error { return nil })
			if !errors.Is(err, ErrPendingRecovery) {
				t.Fatalf("ScanSegments over %s: %v", name, err)
			}
		})
	}
}

// TestScanSegmentsMissingDictionary: a segment whose dictionary is gone is reported with an error,
// not skipped in silence, and the others are still read.
func TestScanSegmentsMissingDictionary(t *testing.T) {
	opts, _ := buildScanArchive(t)
	ids, derr := dictFilesIn(filepath.Join(opts.Dir, "dicts"))
	if derr != nil || len(ids) == 0 {
		t.Fatalf("fixture has no dictionary file: %v", derr)
	}
	for id := range ids {
		if err := os.Remove(filepath.Join(opts.Dir, "dicts", fmt.Sprintf("%d.zst", id))); err != nil {
			t.Fatal(err)
		}
	}
	// Copies carried in segment trailers would stand in for the files; drop those too.
	stripTrailers(t, filepath.Join(opts.Dir, "0"))
	var missing, read int
	err := ScanArchiveSegments(opts, func(seg SegmentInfo, rec *SegmentRecord) error {
		if rec != nil {
			read++
			return nil
		}
		var mde *MissingDictionaryError
		if errors.As(seg.Err, &mde) {
			missing++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if missing == 0 || read == 0 {
		t.Fatalf("%d segments reported missing a dictionary, %d records read; want some of each", missing, read)
	}
}

// stripTrailers removes the dictionary copies segments carry, by cutting every segment file that has
// a trailer back to its arena.
func stripTrailers(t *testing.T, shardDir string) {
	t.Helper()
	files, err := shardSegFiles(shardDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, sf := range files {
		p := filepath.Join(shardDir, sf.name)
		f, err := os.OpenFile(p, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		st, _ := f.Stat()
		if tr, state := readSegTrailerAt(f, st.Size()); state == segTrailerOK {
			if err := f.Truncate(st.Size() - int64(tr.bytes)); err != nil {
				t.Fatal(err)
			}
		}
		f.Close()
	}
}

// duplicateSealedSegment copies a sealed segment holding records -- the first in file order, or with
// columnar the first columnarized one -- to the shard's next file number, as a crash that left a
// rewritten segment beside its source would. It returns the original's path and the copy's.
func duplicateSealedSegment(t *testing.T, dir string, columnar bool) (orig, dup string) {
	t.Helper()
	shardDir := filepath.Join(dir, "0")
	files, err := shardSegFiles(shardDir)
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].num < files[j].num })
	var pick *segFile
	for i := range files[:len(files)-1] { // never the newest
		sf := &files[i]
		p := filepath.Join(shardDir, sf.name)
		if st, serr := os.Stat(p + ".idx"); serr != nil || st.Size() == 0 {
			continue // not sealed
		}
		if columnar && !segFileColumnar(t, p) {
			continue
		}
		pick = sf
		break
	}
	if pick == nil {
		t.Fatal("fixture: no sealed segment to copy")
	}
	orig = filepath.Join(shardDir, pick.name)
	dup = filepath.Join(shardDir, fmt.Sprintf("seg-%d.d%d.dat", files[len(files)-1].num+1, pick.dictID))
	b, err := os.ReadFile(orig)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dup, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return orig, dup
}

// segFileColumnar reports whether a segment file holds a columnar payload record.
func segFileColumnar(t *testing.T, path string) bool {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for off := 0; off+recHeaderSize <= len(data); {
		total := int(recTotalLen(data, uint32(off)))
		if total == 0 || off+total > len(data) {
			return false
		}
		if recIsCol(data, uint32(off)) && recIsMarker(data, uint32(off)) {
			return true
		}
		off += total
	}
	return false
}

// scanArchiveAdsOK is the multiset of ads ScanArchiveSegments yields without a record error,
// logging each damaged segment.
func scanArchiveAdsOK(t *testing.T, opts ArchiveOptions) map[string]int {
	t.Helper()
	got := map[string]int{}
	err := ScanArchiveSegments(opts, func(seg SegmentInfo, rec *SegmentRecord) error {
		if rec == nil {
			if seg.Damaged || seg.Err != nil {
				t.Logf("%s: damage %v err %v", filepath.Base(seg.Path), seg.Damage, seg.Err)
			}
			return nil
		}
		if rec.Err == nil && rec.Kind == SegmentAd && !rec.System {
			got[canonAd(rec.Ad)]++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// sealedRowSegment returns the lowest-numbered segment file of shardDir that has a .idx
// sidecar, is not the write target and is not columnar.
func sealedRowSegment(t *testing.T, shardDir string) string {
	t.Helper()
	target, _, err := shardWriteTarget(shardDir)
	if err != nil {
		t.Fatal(err)
	}
	files, err := shardSegFiles(shardDir)
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].num < files[j].num })
	for _, sf := range files {
		p := filepath.Join(shardDir, sf.name)
		if _, serr := os.Stat(p + ".idx"); serr == nil && sf.name != target && !segFileColumnar(t, p) {
			return p
		}
	}
	t.Fatal("fixture: no sealed row-form segment")
	return ""
}

// rewriteRecord applies edit to the k-th record of a segment file, given the file's bytes, the
// record's offset and its total length.
func rewriteRecord(t *testing.T, path string, k int, edit func(data []byte, off, total int)) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	off := 0
	for i := 0; ; i++ {
		total := int(recTotalLen(data, uint32(off)))
		if total == 0 || off+total > len(data) {
			t.Fatalf("%s has fewer than %d records", path, k+1)
		}
		if i == k {
			edit(data, off, total)
			break
		}
		off += total
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// flipInRecord flips one byte in the middle of the k-th record of a segment file.
func flipInRecord(t *testing.T, path string, k int) {
	t.Helper()
	rewriteRecord(t, path, k, func(data []byte, off, total int) { data[off+total/2] ^= 0x5a })
}

// misframeRecord lengthens the k-th record's length field by 8, so the walk loses its framing
// there: a length that is a multiple of 8 but runs into the next record.
func misframeRecord(t *testing.T, path string, k int) {
	t.Helper()
	rewriteRecord(t, path, k, func(data []byte, off, total int) {
		binary.LittleEndian.PutUint32(data[off+recTotalLenOff:], uint32(total+8))
	})
}

// TestScanSegmentsDamagedMatchesOpen: with a damaged record in a sealed segment (whose sidecar
// records its extent) and one in the write target (no sidecar), the scan writes nothing and
// yields exactly what Open serves.
func TestScanSegmentsDamagedMatchesOpen(t *testing.T) {
	opts, _ := buildScanArchive(t)
	shardDir := filepath.Join(opts.Dir, "0")
	target, _, err := shardWriteTarget(shardDir)
	if err != nil {
		t.Fatal(err)
	}
	flipInRecord(t, sealedRowSegment(t, shardDir), 3)
	flipInRecord(t, filepath.Join(shardDir, target), 2)
	before := treeState(t, opts.Dir)
	got := scanArchiveAdsOK(t, opts)
	if after := treeState(t, opts.Dir); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Error("ScanSegments changed a damaged store")
	}
	diffMultisets(t, "damaged: scan vs Open", got, archiveAds(t, opts))
}

// TestScanSegmentsMisframedAgainstADirectorySnapshot: for a sealed segment misframed at rest,
// the scan yields what Open serves when it rebuilds the shard without a directory snapshot.
// With the snapshot of the clean close still present, Open serves a subset of that, and serves
// all of it once the snapshot is removed.
func TestScanSegmentsMisframedAgainstADirectorySnapshot(t *testing.T) {
	for _, keepSnap := range []bool{true, false} {
		t.Run(fmt.Sprintf("snapshot=%v", keepSnap), func(t *testing.T) {
			opts, _ := buildScanArchive(t)
			shardDir := filepath.Join(opts.Dir, "0")
			snap := filepath.Join(shardDir, dirSnapName)
			if _, err := os.Stat(snap); err != nil {
				t.Fatalf("fixture: no directory snapshot: %v", err)
			}
			misframeRecord(t, sealedRowSegment(t, shardDir), 3)
			if !keepSnap {
				if err := os.Remove(snap); err != nil {
					t.Fatal(err)
				}
			}
			before := treeState(t, opts.Dir)
			got := scanArchiveAdsOK(t, opts)
			if after := treeState(t, opts.Dir); fmt.Sprint(after) != fmt.Sprint(before) {
				t.Error("ScanSegments changed the store")
			}
			open := archiveAds(t, opts)
			if !keepSnap {
				diffMultisets(t, "misframed, no snapshot: scan vs Open", got, open)
				return
			}
			for k, n := range open {
				if got[k] < n {
					t.Errorf("Open from the snapshot serves %d of %s; the scan yields %d", n, k, got[k])
				}
			}
			if err := os.Remove(snap); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			diffMultisets(t, "misframed, snapshot removed: scan vs Open", got, archiveAds(t, opts))
		})
	}
}

// TestShardWriteTargetWithEmptySegments: empty segment files (allocated, no record yet) sort
// last, and the write target shardWriteTarget names is Open's. The newest-records segment is
// then not the write target and may be quarantined, and the next append does not reissue its
// sequence numbers.
func TestShardWriteTargetWithEmptySegments(t *testing.T) {
	opts, _ := buildScanArchive(t)
	shardDir := filepath.Join(opts.Dir, "0")
	files, err := shardSegFiles(shardDir)
	if err != nil {
		t.Fatal(err)
	}
	var hi uint64
	for _, sf := range files {
		hi = max(hi, sf.num)
	}
	for _, n := range []uint64{hi + 7, hi + 3} {
		if werr := os.WriteFile(filepath.Join(shardDir, fmt.Sprintf("seg-%d.d0.dat", n)), make([]byte, 1<<14), 0o644); werr != nil {
			t.Fatal(werr)
		}
	}
	target, ok, err := shardWriteTarget(shardDir)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	a, err := OpenArchive(opts)
	if err != nil {
		t.Fatal(err)
	}
	sh := a.c.shards[0]
	sh.mu.RLock()
	act := ""
	if sh.act != nil {
		act = filepath.Base(sh.act.path)
	}
	sh.mu.RUnlock()
	if cerr := a.Close(); cerr != nil {
		t.Fatal(cerr)
	}
	if target != act {
		t.Errorf("write target %s; Open appends to %s", target, act)
	}
	var best string
	var bestSeq uint64
	if serr := ScanArchiveSegments(opts, func(seg SegmentInfo, rec *SegmentRecord) error {
		if rec == nil && seg.Records > 0 && seg.MaxSeq >= bestSeq {
			best, bestSeq = seg.Path, seg.MaxSeq
		}
		return ErrSkipSegment
	}); serr != nil {
		t.Fatal(serr)
	}
	if filepath.Base(best) == target {
		t.Fatalf("fixture: the newest-records segment %s is the write target", target)
	}
	if _, qerr := QuarantineSegments(opts.Dir, []string{best}, QuarantineOptions{}); qerr != nil {
		t.Fatalf("quarantine of the newest-records segment %s: %v", filepath.Base(best), qerr)
	}
	a, err = OpenArchive(opts)
	if err != nil {
		t.Fatal(err)
	}
	if aerr := a.Append(mustParse(t, colMergeAdText(99999))); aerr != nil {
		t.Fatal(aerr)
	}
	if cerr := a.Close(); cerr != nil {
		t.Fatal(cerr)
	}
	var newSeq uint64
	if serr := ScanArchiveSegments(opts, func(seg SegmentInfo, rec *SegmentRecord) error {
		if rec != nil && rec.Ad != nil && strings.Contains(canonAd(rec.Ad), "clusterid=99999") {
			newSeq = rec.Seq
		}
		return nil
	}); serr != nil {
		t.Fatal(serr)
	}
	if newSeq <= bestSeq {
		t.Errorf("seq %d reissued (the quarantined segment holds up to %d)", newSeq, bestSeq)
	}
}

// segTally is what one ScanSegments pass yields per segment path.
type segTally struct {
	info    SegmentInfo
	records int // records yielded with an ad
	errs    int // records yielded with an error
}

// tallyScan runs ScanSegments over opts and tallies each segment's records.
func tallyScan(t *testing.T, opts Options) (map[string]*segTally, error) {
	t.Helper()
	out := map[string]*segTally{}
	err := ScanSegments(opts, func(seg SegmentInfo, rec *SegmentRecord) error {
		if rec == nil {
			if _, dup := out[seg.Path]; dup {
				t.Errorf("%s announced twice", seg.Path)
			}
			out[seg.Path] = &segTally{info: seg}
			return nil
		}
		st := out[seg.Path]
		if st == nil {
			t.Fatalf("a record of %s before its announcement", seg.Path)
		}
		if st.info.Err != nil {
			t.Errorf("%s: a record after an unreadable segment's announcement", seg.Path)
		}
		if rec.Err != nil {
			st.errs++
		} else {
			st.records++
		}
		return nil
	})
	return out, err
}

// TestScanSegmentsReportsEachSegment: a segment that cannot be read, or reads only in part, is
// reported on its own announcement -- an error, or its damage -- and every other segment is
// still read whole. Nothing is written in any case.
func TestScanSegmentsReportsEachSegment(t *testing.T) {
	aopts, n := buildScanArchive(t)
	base := aopts.Dir
	optsFor := func(dir string) Options {
		o := aopts
		o.Dir = dir
		return archiveCollectionOptions(o)
	}
	clean, err := tallyScan(t, optsFor(base))
	if err != nil {
		t.Fatal(err)
	}
	pick := func(dir string, want func(*segTally) bool) (string, *segTally) {
		t.Helper()
		var names []string
		for p := range clean {
			names = append(names, p)
		}
		sort.Strings(names)
		for _, p := range names {
			if want(clean[p]) {
				return filepath.Join(dir, "0", filepath.Base(p)), clean[p]
			}
		}
		t.Fatal("fixture: no such segment")
		return "", nil
	}
	// run scans a copy of the store, edited by edit, and checks that every segment but the one
	// named reads exactly as in the clean store.
	run := func(t *testing.T, edit func(dir string) string, check func(t *testing.T, got *segTally)) {
		t.Helper()
		dir := copyStore(t, base)
		odd := edit(dir)
		before := treeState(t, dir)
		got, err := tallyScan(t, optsFor(dir))
		if err != nil {
			t.Fatal(err)
		}
		if after := treeState(t, dir); fmt.Sprint(after) != fmt.Sprint(before) {
			t.Error("the scan changed the store")
		}
		for p, want := range clean {
			p = filepath.Join(dir, "0", filepath.Base(p))
			if p == odd {
				continue
			}
			if g := got[p]; g == nil || g.info.Err != nil || g.info.Damaged || g.records != want.records || g.errs != 0 {
				t.Errorf("%s: %+v; want %d records read as in the clean store", filepath.Base(p), g, want.records)
			}
		}
		check(t, got[odd])
	}

	t.Run("will not map", func(t *testing.T) {
		run(t, func(dir string) string {
			p := filepath.Join(dir, "0", "seg-9999.d0.dat")
			if werr := os.WriteFile(p, nil, 0o644); werr != nil {
				t.Fatal(werr)
			}
			return p
		}, func(t *testing.T, got *segTally) {
			if got == nil || got.info.Err == nil || got.records+got.errs != 0 {
				t.Errorf("an empty file: %+v; want an error and no records", got)
			}
		})
	})

	t.Run("unsupported columnar version", func(t *testing.T) {
		run(t, func(dir string) string {
			var target string
			editPayloads(t, dir, func(p string, blob []byte) []byte {
				if target != "" {
					return nil
				}
				target = p
				nb := append([]byte(nil), blob...)
				binary.LittleEndian.PutUint32(nb[4:], uint32(colPayloadMaxVersion+1))
				return nb
			})
			if target == "" {
				t.Fatal("fixture: no columnar payload")
			}
			return target
		}, func(t *testing.T, got *segTally) {
			if got == nil || !errors.Is(got.info.Err, ErrUnsupportedColumnarVersion) || got.records+got.errs != 0 {
				t.Errorf("a future payload version: %+v; want ErrUnsupportedColumnarVersion and no records", got)
			}
		})
	})

	t.Run("columnar payload damaged", func(t *testing.T) {
		var want *segTally
		run(t, func(dir string) string {
			var p string
			p, want = pick(dir, func(s *segTally) bool { return s.info.Columnar })
			data, rerr := os.ReadFile(p)
			if rerr != nil {
				t.Fatal(rerr)
			}
			off, ok := payloadOffset(data)
			if !ok {
				t.Fatal("fixture: no payload record")
			}
			flipInRecordAt(t, p, off)
			return p
		}, func(t *testing.T, got *segTally) {
			if got == nil || got.info.Err != nil || !damageSays(got.info, "columnar payload did not verify") ||
				got.errs == 0 || got.records+got.errs != want.records {
				t.Errorf("a damaged columnar payload: %+v; want it reported, and each of %d records an error", got, want.records)
			}
		})
	})

	t.Run("segment dictionary damaged", func(t *testing.T) {
		var want *segTally
		run(t, func(dir string) string {
			var p string
			p, want = pick(dir, func(s *segTally) bool { return s.info.Interned })
			data, rerr := os.ReadFile(p)
			if rerr != nil {
				t.Fatal(rerr)
			}
			off := -1
			for o := 0; o+recHeaderSize <= len(data); {
				total := int(recTotalLen(data, uint32(o)))
				if total == 0 || o+total > len(data) {
					break
				}
				if recIsDict(data, uint32(o)) {
					off = o
					break
				}
				o += total
			}
			if off < 0 {
				t.Fatal("fixture: no dictionary record")
			}
			flipInRecordAt(t, p, off)
			return p
		}, func(t *testing.T, got *segTally) {
			if got == nil || got.info.Err != nil || !damageSays(got.info, "attribute dictionary did not verify") ||
				got.records != 0 || got.errs != want.records {
				t.Errorf("a damaged segment dictionary: %+v; want it reported, and each of %d records an error", got, want.records)
			}
		})
	})

	t.Run("dictionary mismatch", func(t *testing.T) {
		run(t, func(dir string) string {
			// A census, so segment trailers record the fingerprint of their dictionary.
			o := aopts
			o.Dir = dir
			a, err := OpenArchive(o)
			if err != nil {
				t.Fatal(err)
			}
			a.EnsureDictReplicas()
			if cerr := a.Close(); cerr != nil {
				t.Fatal(cerr)
			}
			for p, st := range clean {
				p = filepath.Join(dir, "0", filepath.Base(p))
				if st.info.DictID == 0 {
					continue
				}
				if tr, ok := readSegTrailerFile(p); !ok {
					continue
				} else if _, _, _, has := tr.dictFingerprint(); !has {
					continue
				}
				if uerr := updateSegTrailer(p, st.info.Extent, func(have []segTrailerSection) []segTrailerSection {
					out := have[:0]
					for _, s := range have {
						if s.id != segSecDictFingerprint {
							out = append(out, s)
						}
					}
					return append(out, segTrailerSection{id: segSecDictFingerprint,
						body: encodeDictFingerprint(st.info.DictID, 999, 0xBADBAD)})
				}); uerr != nil {
					t.Fatal(uerr)
				}
				return p
			}
			t.Fatal("fixture: no fingerprinted segment")
			return ""
		}, func(t *testing.T, got *segTally) {
			if got == nil || !damageSays(got.info, "is not the one this segment's trailer records") {
				t.Errorf("a fingerprint that disagrees: %+v; want it reported", got)
			}
		})
	})

	t.Run("callback errors", func(t *testing.T) {
		stop := errors.New("stop")
		dir := copyStore(t, base)
		bad := filepath.Join(dir, "0", "seg-9999.d0.dat")
		if werr := os.WriteFile(bad, nil, 0o644); werr != nil {
			t.Fatal(werr)
		}
		o := optsFor(dir)
		// Stopping on an unreadable segment's announcement, and on a readable one's.
		for _, at := range []func(SegmentInfo) bool{
			func(s SegmentInfo) bool { return s.Err != nil },
			func(s SegmentInfo) bool { return s.Records > 0 },
		} {
			calls := 0
			err := ScanSegments(o, func(seg SegmentInfo, rec *SegmentRecord) error {
				calls++
				if rec == nil && at(seg) {
					return stop
				}
				return nil
			})
			if !errors.Is(err, stop) {
				t.Errorf("stop at an announcement: %v after %d calls", err, calls)
			}
		}
		// ErrSkipSegment from a record skips the rest of that segment, and the scan goes on.
		yielded, nonEmpty := 0, 0
		err := ScanSegments(o, func(seg SegmentInfo, rec *SegmentRecord) error {
			if rec == nil {
				if seg.Records > 0 {
					nonEmpty++
				}
				return nil
			}
			yielded++
			return ErrSkipSegment
		})
		if err != nil || yielded != nonEmpty || nonEmpty < 2 {
			t.Errorf("skip after one record: err %v, %d records over %d non-empty segments", err, yielded, nonEmpty)
		}
		// ErrSkipSegment from an unreadable segment's announcement goes on too.
		if err := ScanSegments(o, func(seg SegmentInfo, rec *SegmentRecord) error {
			if rec == nil && seg.Err != nil {
				return ErrSkipSegment
			}
			return nil
		}); err != nil {
			t.Errorf("skip at an unreadable segment: %v", err)
		}
	})

	t.Run("wrong data key", func(t *testing.T) {
		// Every record holds a sealed value, so under another key none decodes: each is reported
		// as an error rather than as an ad without the value.
		o := optsFor(base)
		o.DataKey = make([]byte, len(o.DataKey))
		got, err := tallyScan(t, o)
		if err != nil {
			t.Fatal(err)
		}
		recs, errs := 0, 0
		for _, g := range got {
			recs += g.records
			errs += g.errs
		}
		if recs != 0 || errs != n {
			t.Errorf("under the wrong key: %d ads, %d record errors; want 0 and %d", recs, errs, n)
		}
	})
}

// damageSays reports whether one of a segment's damage lines contains s.
func damageSays(info SegmentInfo, s string) bool {
	for _, d := range info.Damage {
		if strings.Contains(d, s) {
			return info.Damaged
		}
	}
	return false
}

// flipInRecordAt flips one byte in the middle of the record at off of a segment file.
func flipInRecordAt(t *testing.T, path string, off int) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	total := int(recTotalLen(data, uint32(off)))
	data[off+total/2] ^= 0x5a
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestATrailerCopyStandsInForAMissingDictionary: a dictionary missing from dicts/ that a segment
// trailer carries a copy of is no obstacle. ScanSegments takes the copy, in memory only: every
// record reads as it did with the file, and the file is not written back. RestoreQuarantined
// restores segments naming it when one of them carries it, and Open then loads them.
func TestATrailerCopyStandsInForAMissingDictionary(t *testing.T) {
	dir, _ := fingerprintedStore(t)
	carriers := trailerCarriers(t, dir, 1, 1)
	if len(carriers) == 0 {
		t.Fatal("fixture: no segment carries dictionary 1")
	}
	var carrier string
	for _, name := range carriers {
		if strings.HasSuffix(name, ".d1.dat") {
			carrier = filepath.Join(dir, "0", name)
			break
		}
	}
	if carrier == "" {
		t.Fatal("fixture: no segment under dictionary 1 carries it")
	}
	t.Run("restore", func(t *testing.T) { testRestoreWithATrailerCopy(t, carrier) })
	t.Run("scan", func(t *testing.T) { testScanWithATrailerCopy(t, dir) })
}

func testScanWithATrailerCopy(t *testing.T, dir string) {
	opts := Options{Dir: dir, Shards: 1}
	want, err := tallyScan(t, opts)
	if err != nil {
		t.Fatal(err)
	}
	dictFile := filepath.Join(dir, "dicts", "1.zst")
	if rerr := os.Remove(dictFile); rerr != nil {
		t.Fatal(rerr)
	}
	before := treeState(t, dir)
	got, err := tallyScan(t, opts)
	if err != nil {
		t.Fatal(err)
	}
	if after := treeState(t, dir); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Error("the scan changed the store")
	}
	underDict := 0
	for p, w := range want {
		g := got[p]
		if g == nil || g.info.Err != nil || g.errs != 0 || g.records != w.records {
			t.Errorf("%s: %+v; want %d records", filepath.Base(p), g, w.records)
		}
		if w.info.DictID == 1 {
			underDict += w.records
		}
	}
	if underDict == 0 {
		t.Fatal("fixture: no records under dictionary 1")
	}
}

// TestScanSegmentsRefusesBadArguments: a store that is not there, not a directory, or whose
// dictionaries or shard directory cannot be read, and a malformed data key, are refused without a
// call; a directory with no shard directory yet holds no segments.
func TestScanSegmentsRefusesBadArguments(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	badDicts := filepath.Join(dir, "baddicts")
	if err := os.MkdirAll(badDicts, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badDicts, "dicts"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	fn := func(SegmentInfo, *SegmentRecord) error {
		t.Error("a refused scan called fn")
		return nil
	}
	cases := []struct {
		name string
		opts Options
		is   error
	}{
		{"no Dir", Options{}, nil},
		{"missing", Options{Dir: filepath.Join(dir, "missing")}, os.ErrNotExist},
		{"a file", Options{Dir: file}, nil},
		{"a short data key", Options{Dir: dir, DataKey: make([]byte, 5)}, ErrInvalidDataKey},
		{"dicts/ a file", Options{Dir: badDicts}, nil},
	}
	for _, tc := range cases {
		err := ScanSegments(tc.opts, fn)
		if err == nil || (tc.is != nil && !errors.Is(err, tc.is)) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	if err := ScanArchiveSegments(ArchiveOptions{}, fn); err == nil {
		t.Error("ScanArchiveSegments with no Dir succeeded")
	}

	empty := t.TempDir()
	if err := ScanSegments(Options{Dir: empty, Shards: 2}, fn); err != nil {
		t.Errorf("a store with no shard directory: %v", err)
	}

	if os.Geteuid() == 0 {
		return // root reads any directory
	}
	shardDir := filepath.Join(empty, "0")
	writeFiles(t, 4096, filepath.Join(shardDir, "seg-1.d0.dat"))
	if err := os.Chmod(shardDir, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(shardDir, 0o755) })
	if err := ScanSegments(Options{Dir: empty}, fn); !errors.Is(err, os.ErrPermission) {
		t.Errorf("an unreadable shard directory: %v", err)
	}
}

// TestScanSegmentsRecordKinds: a keyed store's whole ads, delta records and delete markers are
// each reported as what they are, with the version a later write superseded marked so.
func TestScanSegmentsRecordKinds(t *testing.T) {
	if !mmapSupported {
		t.Skip("persistence is unix-only")
	}
	opts := Options{Dir: t.TempDir(), Shards: 1, SegmentSize: 1 << 14, DeltaMax: 8, GroupSchemaCount: -1}
	c, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"patched", "replaced", "deleted"} {
		if perr := c.Put([]byte(k), mustParse(t, fmt.Sprintf(`[ Name = %q; JobStatus = 1 ]`, k))); perr != nil {
			t.Fatal(perr)
		}
	}
	patch := classad.New()
	patch.InsertAttr("JobStatus", int64(2))
	tx := c.Begin()
	tx.PatchAttrs([]byte("patched"), patch, nil)
	if res := tx.Commit(); res.Committed != 1 {
		t.Fatalf("patch commit: %+v", res)
	}
	if perr := c.Put([]byte("replaced"), mustParse(t, `[ Name = "replaced"; JobStatus = 4 ]`)); perr != nil {
		t.Fatal(perr)
	}
	if !c.Delete([]byte("deleted")) {
		t.Fatal("Delete found nothing")
	}
	if cerr := c.Close(); cerr != nil {
		t.Fatal(cerr)
	}

	type seen struct {
		kind       SegmentRecordKind
		superseded bool
		ad         string
	}
	var got []seen
	if err := ScanSegments(opts, func(seg SegmentInfo, rec *SegmentRecord) error {
		if rec == nil || rec.System {
			return nil
		}
		if rec.Err != nil {
			t.Errorf("%s at %d: %v", seg.Path, rec.Offset, rec.Err)
			return nil
		}
		s := seen{kind: rec.Kind, superseded: rec.SupersededBy != 0}
		if rec.Ad != nil {
			s.ad = canonAd(rec.Ad)
		}
		got = append(got, s)
		t.Logf("%s %v key %q superseded by %d: %s", rec.Kind, rec.Seq, rec.Key, rec.SupersededBy, s.ad)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var deltas, deletes, superseded int
	for _, s := range got {
		switch s.kind {
		case SegmentDelta:
			deltas++
			if strings.Contains(s.ad, "name") || !strings.Contains(s.ad, "jobstatus=2") {
				t.Errorf("delta record %s: want only the changed attribute", s.ad)
			}
		case SegmentDelete:
			deletes++
			if s.ad != "" {
				t.Errorf("a delete marker with an ad: %s", s.ad)
			}
		}
		if s.superseded {
			superseded++
		}
	}
	if deltas != 1 || deletes != 1 || superseded == 0 {
		t.Errorf("%d deltas, %d deletes, %d superseded among %+v; want 1, 1 and some", deltas, deletes, superseded, got)
	}
	for k, want := range map[SegmentRecordKind]string{SegmentAd: "ad", SegmentDelta: "delta", SegmentDelete: "delete",
		SegmentRecordKind(9): "SegmentRecordKind(9)"} {
		if k.String() != want {
			t.Errorf("%d.String() = %q; want %q", uint8(k), k.String(), want)
		}
	}
}
