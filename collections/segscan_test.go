package collections

import (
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

// TestScanSegmentsRefusesPendingRecovery: an interrupted rewrite changes the segment set when the
// store is opened, so the reader refuses rather than read the set Open would not load.
func TestScanSegmentsRefusesPendingRecovery(t *testing.T) {
	opts, _ := buildScanArchive(t)
	marker := filepath.Join(opts.Dir, "0", "tmp-merge-99.d0.dat"+mergeMarkerSuffix)
	if err := os.WriteFile(marker, []byte("seg-1.d0.dat\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := ScanArchiveSegments(opts, func(SegmentInfo, *SegmentRecord) error { return nil })
	if !errors.Is(err, ErrPendingRecovery) {
		t.Fatalf("ScanSegments over a pending merge: %v", err)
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
