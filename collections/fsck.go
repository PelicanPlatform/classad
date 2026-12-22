package collections

// Fsck inspects a persistent collection's files WITHOUT opening it, and reports what
// is intact, what is damaged, and what a repair could recover.
//
// It does not go through Open deliberately. Open is the thing that fails when a store
// is damaged, and it also rewrites state as it recovers (rebuilding directories,
// pruning dictionaries, reindexing). An operator reaching for fsck needs to learn what
// is there BEFORE anything touches it, so everything here is read-only: files are
// opened O_RDONLY and nothing is created, renamed or removed.
//
// The two things it finds that Open cannot report:
//
//   - Damage past the first bad record. Open's recovery walk stops at a failed CRC
//     ("the durable data ends here"), which is right for a torn tail and wrong for a
//     bit flip in the middle: every valid record after it is silently dropped. Fsck
//     resyncs past the damage and counts what is still readable, so the operator sees
//     "1 record is gone" instead of a segment that quietly came back short.
//   - Files Open ignores. Recovery matches "seg-<n>.d<dict>.dat" exactly and skips
//     everything else without a word, so a renamed segment is invisible -- and because
//     an unreferenced dictionary is deleted at the next clean open, an invisible
//     segment can lose the dictionary it needs to be read at all. Fsck names such
//     files.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/klauspost/compress/zstd"
)

// FsckDamage is one unreadable region of a segment.
type FsckDamage struct {
	// Offset is where the unreadable run begins, and Length how far it extends
	// before a record verified again. A run that reaches the end of the written
	// data is reported with Trailing set.
	Offset int
	Length int
	// Records is how many record slots the run covers, when that could be
	// determined; 0 when the framing itself was unreadable.
	Records int
	// Trailing marks damage that runs to the end of the segment. This is the
	// ordinary shape of a crash (a half-written record), not corruption, and a
	// repair discards it rather than trying to recover past it.
	Trailing bool
	// Reason names what failed: "crc" (framing intact, contents corrupt) or
	// "framing" (the record header itself was not usable).
	Reason string
}

// FsckSegment is one segment data file's census.
type FsckSegment struct {
	Path   string
	Size   int
	DictID uint32 // the dictionary named in the file name
	// probed and probeFailures are how many sample records were decoded with the
	// dictionary named above, and how many refused. See dictprobe.go.
	probed, probeFailures int
	// DictUnusable is set when DictID names a compression dictionary this store cannot
	// supply -- no file in dicts/, or a file that does not load. The segment's framing and
	// checksums are still checked and Records still counts what verified, because that is
	// what a restored dictionary would recover. Nothing in the segment can be DECODED
	// while it holds, though, so those records are reported separately from the readable
	// ones (see Totals and Undecodable) rather than counted among them.
	DictUnusable bool
	Records      int // records that verified
	Bytes        int // bytes those records occupy
	Damage       []FsckDamage
	// Sidecar reports the state of this segment's .idx: "absent", "ok", or a
	// rejection reason. A sidecar is derived state, so a bad one costs only the
	// rebuild -- it is never data loss.
	Sidecar string
	// maxSeq and supersede are scratch for the supersession check, folded into the
	// report once every segment has been walked.
	maxSeq    uint64
	supersede []FsckSupersede

	// ExtentTrusted is true when the sidecar's recorded extent was usable, which is
	// how Open avoids walking the segment. When it is true and damage was found, the
	// damage is INSIDE the trusted extent: Open will not notice it, and queries will
	// hit it one record at a time.
	ExtentTrusted bool

	// Columnar is true when the segment holds a columnar payload that verified, and
	// ColumnarVersion is that payload's format version: 0 for one written before
	// payloads carried a version.
	Columnar bool
	// ColumnarUnsupported is set when ColumnarVersion is one this build cannot read.
	// That is not damage: the payload is intact, and it is the only copy of the
	// values its segment's records were written without. Open refuses the collection
	// (ErrUnsupportedColumnarVersion), Repair leaves the segment alone, and a build
	// that reads the version opens it normally.
	ColumnarUnsupported bool
	ColumnarVersion     uint32
	// ColumnarUnsupportedReason says why, when the version is one this build reads but the payload
	// carries something it does not (a version 5 flag a newer build set). Empty otherwise.
	ColumnarUnsupportedReason string
	// Columnarized is true when any record that frames carries the columnar flag --
	// the payload or a stripped remnant, whether or not it verified. Such a segment's
	// payload maps each row to its record by arena offset, so its records cannot
	// move, and Repair leaves it alone.
	Columnarized bool
	// ColumnarMismatch says how a verified columnar payload fails to describe this
	// segment's records, or is "" when it describes them or there is none to check. The
	// payload names each row's record by arena offset, so every row must name the start
	// of a keyed record and every keyed record must have a row. A segment whose records
	// were packed under an unchanged payload (by a Repair before columnarized segments
	// were left alone) fails this, and its reads would return other records' values; Open
	// refuses such a payload (ColNativeOffsetMismatches) when its ends do not fit. Rows
	// inside damage are not counted against it. The original is in quarantine/.
	ColumnarMismatch string
	// ColumnarMismatchRows counts the rows naming no keyed record plus the keyed records
	// no row names.
	ColumnarMismatchRows int
	// ListSectionDamage says which list column of a version 3 payload does not decompress or parse. Those
	// columns hold lists their records no longer do, so the records reading them fail; repair leaves the
	// segment alone, and the lists are not dropped.
	ListSectionDamage string
	// DictDamaged is true when the segment's attribute dictionary record failed its
	// checksum. Every record of an interned segment is keyed by it, so none can be read:
	// Open refuses the dictionary (SegDictCRCFailures), and Repair leaves the segment
	// alone rather than write one without it.
	DictDamaged bool
	// OpenStop is set when a normal open's recovery walk stops at damage in this segment
	// with something readable after it: the sidecar supplies no trusted extent, so Open
	// walks the records and stops at the first one that fails its checksum. When the
	// framing past the stop can be proven -- a verified columnar payload after it, or the
	// sidecar's key index -- Open continues past it and sets the damaged records aside
	// (OpenStop.Recovered). Otherwise what follows is not loaded, and when the dictionary
	// or columnar payload is among it, the records before the stop are unreadable too.
	OpenStop *OpenDamageStop
	// SidecarDamage is how many damaged spans the sidecar records for this segment. A normal
	// open that trusts the sidecar's extent skips them; they are not damage it fails to see.
	SidecarDamage int
}

// FsckSupersede is a record whose supersededBySeq cannot be true.
//
// That field is one of the two the record checksum does NOT cover (it is rewritten in
// place when a later version supersedes this one), so corruption there is invisible to
// every other check. It matters because the field alone decides whether a record is
// live: a live record whose supersededBySeq is corrupted simply stops being returned.
// The key does not come back wrong -- it comes back missing, with nothing anywhere
// saying why.
type FsckSupersede struct {
	Path string // the segment holding the record
	Off  int    // its offset within that segment
	Key  string
	Seq  uint64 // the record's own commit sequence
	Sup  uint64 // the superseding sequence it claims
	Why  string // which invariant it breaks
}

// FsckStray is a file in a shard directory that recovery will silently ignore.
type FsckStray struct {
	Path string
	Why  string
}

// FsckDictFile is a dictionary file that is present but unusable. Why says what is wrong
// with it, in the terms an operator can act on.
type FsckDictFile struct {
	ID   uint32
	Path string
	Why  string
}

// FsckDictLabel is a dictionary file filed under an id that is not the one it names,
// which only became a detectable condition once a dictionary carried its own id.
type FsckDictLabel struct {
	Path    string
	FiledAs uint32 // the id in the file name
	Names   uint32 // the id the dictionary itself carries
}

// FsckTrailer is damage in one segment's trailer. Exactly one of Why and Sections is set:
// a trailer whose directory will not read is lost whole, while a trailer that reads loses
// only the sections whose own checksum failed.
type FsckTrailer struct {
	Path string
	// Why says the trailer cannot be read at all. The segment's records are unaffected --
	// the trailer lives past them -- but nothing it carried can be recovered, and nothing
	// may be written to that tail again, since its extent is no longer knowable.
	Why string
	// Sections are the ids of sections whose body failed its own checksum. The rest of
	// the trailer is intact and still readable.
	Sections []uint16
}

// FsckReport is the whole collection's census.
type FsckReport struct {
	Dir      string
	Segments []FsckSegment
	Strays   []FsckStray
	// DictsPresent are the dictionary ids with a file in dicts/, and DictsMissing
	// the ids some segment names but which have no file -- those segments cannot be
	// decoded at all until the dictionary is restored.
	DictsPresent []uint32
	DictsMissing []uint32
	// DictsInAttic are missing dictionaries whose file is sitting in dicts/attic/,
	// retired by pruning. Those segments ARE recoverable: move the file back. A file
	// there that does not itself load is reported in DictsDamaged instead, since
	// telling an operator to restore a dictionary that will not open is worse than
	// saying nothing.
	DictsInAttic []uint32
	// DictsInSegments are missing dictionaries a copy of which is carried in a segment
	// trailer. Those segments are recoverable too, and more cheaply than from the attic:
	// Open restores such a copy by itself. A file here that does not load is not offered,
	// for the same reason as the attic.
	DictsInSegments []uint32
	// DictReplicas counts, per dictionary id, how many segment trailers carry a copy. It
	// is the answer to "how close is this store to losing a dictionary for good": a
	// dictionary present in dicts/ and nowhere else is one deletion away.
	DictReplicas map[uint32]int
	// DictsMislabelled are dictionary files stored under an id that is not the one they
	// carry -- two files that swapped names, or one restored into the wrong slot. They
	// are not damaged and nothing is lost; they are in the wrong places, and Repair puts
	// them right by re-filing each under the id it names.
	DictsMislabelled []FsckDictLabel
	// DictChecks are the segments where the dictionary recorded in the trailer and the
	// records themselves disagree about which dictionary this is, or where one of the two
	// could not be had. Checking twice is what separates a wrong dictionary from damaged
	// records; see dictprobe.go. Segments where both checks are content are not listed.
	DictChecks []FsckDictCheck
	// Trailers is damage in the segment trailers: one whose directory will not read at
	// all, or sections inside one that failed their own checksum. A trailer that was
	// never written is not damage and is not reported here.
	Trailers []FsckTrailer
	// DictsDamaged are dictionary files that exist but cannot be used -- empty, truncated,
	// or not a zstd dictionary at all. They are NOT in DictsPresent: a file that does not
	// load is not a dictionary the store has, and Open fails on it exactly as it does on
	// one that is absent.
	DictsDamaged []FsckDictFile
	// Supersede lists records whose supersededBySeq is impossible. Each one is a key
	// that may silently not be returned.
	Supersede []FsckSupersede
	// MaxSeq is the highest commit sequence a record could legitimately name: the
	// shard commit sequences recorded in the directory snapshots when available,
	// otherwise the highest sequence written into any record.
	MaxSeq uint64
	// CommitSeqKnown is true when a directory snapshot supplied the real commit
	// sequence. Without one, MaxSeq is only a floor -- a delete advances the commit
	// sequence without writing a record, so a legitimate tombstone can name a
	// sequence higher than any record's -- and the "superseded by a commit that
	// never happened" check is skipped rather than reporting healthy deletes.
	CommitSeqKnown bool
}

// Totals sums the per-segment counts. records counts only records that can actually be
// READ: a record in a segment whose compression dictionary is unusable is not among them,
// however well it verifies, because nothing can decode it. Those are reported by
// Undecodable instead.
//
// The distinction is the whole point. Record framing and checksums say nothing about
// whether the bytes can be decompressed, so counting a dictionary-less segment's records
// as readable made the headline contradict the MISSING dictionary line in the same report
// -- and the headline is what an operator reads first.
func (r *FsckReport) Totals() (records, damagedRuns, damagedRecords int) {
	for i := range r.Segments {
		s := &r.Segments[i]
		if !s.DictUnusable {
			records += s.Records
		}
		for _, d := range s.Damage {
			if d.Trailing {
				continue // a torn tail is not loss; it was never committed
			}
			damagedRuns++
			damagedRecords += d.Records
		}
	}
	return
}

// Undecodable reports the segments whose compression dictionary is unusable and the
// records in them. Those records verified -- they are intact on disk and a restored
// dictionary brings every one of them back -- but nothing can read them as the store
// stands, and Open refuses the collection rather than serve it.
func (r *FsckReport) Undecodable() (segments, records int) {
	for i := range r.Segments {
		if r.Segments[i].DictUnusable {
			segments++
			records += r.Segments[i].Records
		}
	}
	return
}

// String renders the report the way an operator wants to read it.
func (r *FsckReport) String() string {
	var b strings.Builder
	rec, runs, lost := r.Totals()
	undecSegs, undecRecs := r.Undecodable()
	fmt.Fprintf(&b, "fsck %s\n", r.Dir)
	fmt.Fprintf(&b, "  %d segment(s), %d record(s) readable\n", len(r.Segments), rec)
	if undecSegs > 0 {
		fmt.Fprintf(&b, "  %d segment(s), %d record(s) UNDECODABLE: their compression "+
			"dictionary is missing or does not load\n", undecSegs, undecRecs)
	}
	mismatched, dictDamaged := 0, 0
	for i := range r.Segments {
		if r.Segments[i].ColumnarMismatch != "" {
			mismatched++
		}
		if r.Segments[i].DictDamaged {
			dictDamaged++
		}
	}
	switch {
	case runs > 0:
		fmt.Fprintf(&b, "  %d damaged run(s), %d record(s) unreadable\n", runs, lost)
	case mismatched == 0 && dictDamaged == 0:
		b.WriteString("  no damage found\n")
	}
	if mismatched > 0 {
		fmt.Fprintf(&b, "  %d segment(s) whose columnar payload does not match its records\n", mismatched)
	}
	if dictDamaged > 0 {
		fmt.Fprintf(&b, "  %d segment(s) with a damaged attribute dictionary\n", dictDamaged)
	}
	for i := range r.Segments {
		s := &r.Segments[i]
		if len(s.Damage) == 0 && s.Sidecar == "ok" && !s.ColumnarUnsupported && s.ColumnarMismatch == "" && s.ListSectionDamage == "" {
			continue
		}
		fmt.Fprintf(&b, "  %s: %d records, sidecar %s\n", filepath.Base(s.Path), s.Records, s.Sidecar)
		if s.ColumnarUnsupported {
			why := ""
			if s.ColumnarUnsupportedReason != "" {
				why = " [" + s.ColumnarUnsupportedReason + "]"
			}
			fmt.Fprintf(&b, "    UNSUPPORTED columnar payload format version %d (this build reads 0-%d)%s: "+
				"not damage; open the collection with a build that reads it, and repair will not touch this segment\n",
				s.ColumnarVersion, colPayloadMaxVersion, why)
		}
		for _, d := range s.Damage {
			kind := "DAMAGE"
			if d.Trailing {
				kind = "torn tail"
			}
			count := fmt.Sprintf("%d record(s)", d.Records)
			if d.Records == 0 {
				count = "record count unknown (framing lost)"
			}
			fmt.Fprintf(&b, "    %s at %d (+%d bytes, %s, %s)\n",
				kind, d.Offset, d.Length, count, d.Reason)
		}
		if s.ColumnarMismatch != "" {
			fmt.Fprintf(&b, "    COLUMNAR PAYLOAD DOES NOT MATCH ITS RECORDS (%d row(s) or record(s)): %s; "+
				"read through it, records would return other records' values; if a repair rewrote "+
				"this segment, the original is in %s/\n", s.ColumnarMismatchRows, s.ColumnarMismatch, quarantineDir)
		}
		if s.ListSectionDamage != "" {
			fmt.Fprintf(&b, "    LIST COLUMNS DAMAGED: %s; the records of that block hold placeholders for "+
				"lists stored only there, so reading them fails; repair leaves this segment alone\n", s.ListSectionDamage)
		}
		if s.DictDamaged {
			b.WriteString("    DICTIONARY DAMAGED: every record of this segment is keyed by its attribute " +
				"dictionary, so none can be read; repair leaves this segment alone\n")
		}
		if s.Columnarized && segmentNeedsRepair(s) {
			b.WriteString("    columnarized: repair leaves this segment alone; its records cannot move " +
				"without rewriting its columnar payload\n")
		}
		if s.ExtentTrusted && len(s.Damage) > 0 {
			if s.SidecarDamage > 0 {
				fmt.Fprintf(&b, "    note: inside the sidecar's trusted extent, which records %d damaged span(s) "+
					"that a normal open skips\n", s.SidecarDamage)
			} else {
				b.WriteString("    note: inside the sidecar's trusted extent -- a normal open will not notice\n")
			}
		}
		if st := s.OpenStop; st != nil && st.Recovered {
			fmt.Fprintf(&b, "    note: no trusted extent, so a normal open walks to the damage at %d; the framing "+
				"past it is proven, so the open continues and loads the %d readable record(s) after it, "+
				"setting %d damaged span(s) aside", st.Offset, st.Loaded, st.Damaged)
			if s.DictDamaged {
				b.WriteString("; the attribute dictionary is among them, so the segment's records cannot be read")
			}
			b.WriteString("\n")
		} else if st != nil {
			fmt.Fprintf(&b, "    note: no trusted extent, so a normal open stops at %d and does not load "+
				"the %d readable record(s) after it", st.Offset, st.Records)
			switch {
			case st.Dictionary:
				b.WriteString("; the attribute dictionary is past it too, so the records before it cannot be read either")
			case st.ColumnarPayload:
				b.WriteString("; the columnar payload is past it too, so the records before it cannot be read either")
			}
			b.WriteString("\n")
		}
	}
	if n := len(r.Supersede); n > 0 {
		fmt.Fprintf(&b, "  %d record(s) with an impossible supersededBySeq "+
			"(highest commit seen: %d):\n", n, r.MaxSeq)
		for _, f := range r.Supersede {
			fmt.Fprintf(&b, "    %s@%d key=%q seq=%d supersededBy=%d -- %s\n",
				filepath.Base(f.Path), f.Off, f.Key, f.Seq, f.Sup, f.Why)
		}
		b.WriteString("    That field is not covered by the record checksum, and it alone\n")
		b.WriteString("    decides whether a record is live, so such a key may simply not be\n")
		b.WriteString("    returned. Repair is a JUDGEMENT CALL and fsck will not make it: a\n")
		b.WriteString("    corrupted tombstone is indistinguishable from a real delete, so\n")
		b.WriteString("    restoring the record could un-delete data someone removed.\n")
	}
	for _, s := range r.Strays {
		fmt.Fprintf(&b, "  IGNORED %s: %s\n", s.Path, s.Why)
	}
	attic := make(map[uint32]bool, len(r.DictsInAttic))
	for _, id := range r.DictsInAttic {
		attic[id] = true
	}
	for _, d := range r.DictsDamaged {
		fmt.Fprintf(&b, "  DAMAGED dictionary %d: %s -- %s\n", d.ID, d.Path, d.Why)
	}
	for _, c := range r.DictChecks {
		fmt.Fprintf(&b, "  DICTIONARY MISMATCH %s: %s\n", filepath.Base(c.Path), c.Verdict())
	}
	for _, m := range r.DictsMislabelled {
		fmt.Fprintf(&b, "  MISLABELLED %s: it carries dictionary id %d, not %d -- "+
			"the segments naming %d would decode to nothing\n",
			m.Path, m.Names, m.FiledAs, m.FiledAs)
	}
	for _, tr := range r.Trailers {
		if tr.Why != "" {
			fmt.Fprintf(&b, "  DAMAGED trailer %s: %s (the segment's records are unaffected)\n",
				filepath.Base(tr.Path), tr.Why)
			continue
		}
		fmt.Fprintf(&b, "  DAMAGED trailer section(s) %v in %s (the rest of the trailer is intact)\n",
			tr.Sections, filepath.Base(tr.Path))
	}
	inSeg := make(map[uint32]bool, len(r.DictsInSegments))
	for _, id := range r.DictsInSegments {
		inSeg[id] = true
	}
	// Every dictionary the store HAS, not just those a copy was found for: a dictionary
	// carried nowhere is the one worth saying something about, and it is absent from the
	// replica map entirely.
	for _, id := range r.DictsPresent {
		if n := r.DictReplicas[id]; n < dictReplicaTarget {
			fmt.Fprintf(&b, "  THIN dictionary %d: %d of %d segment copies -- "+
				"losing dicts/%d.zst would take the segments naming it\n",
				id, n, dictReplicaTarget, id)
		}
	}
	for _, id := range r.DictsMissing {
		if inSeg[id] {
			fmt.Fprintf(&b, "  RECOVERABLE dictionary %d: a copy is carried in a segment -- "+
				"reopening the store restores it\n", id)
			continue
		}
		if attic[id] {
			fmt.Fprintf(&b, "  RECOVERABLE dictionary %d: in dicts/attic/%d.zst -- "+
				"move it back to dicts/ to read those segments\n", id, id)
			continue
		}
		fmt.Fprintf(&b, "  MISSING dictionary %d: segments naming it cannot be decoded\n", id)
	}
	return b.String()
}

// Fsck examines the collection rooted at dir. It never writes, and it returns a
// report even when parts of the store are unreadable -- an error means fsck could not
// look, not that the store is bad.
func Fsck(dir string) (*FsckReport, error) {
	r := &FsckReport{Dir: dir}

	present, badDicts, err := fsckDicts(filepath.Join(dir, "dicts"))
	if err != nil {
		return nil, err
	}
	r.DictsPresent = present
	r.DictsDamaged = badDicts
	have := make(map[uint32]bool, len(present))
	for _, id := range present {
		have[id] = true
	}
	have[0] = true // id 0 is the base codec, reconstructed from Options, never a file
	// One codec per usable dictionary, so each segment's probe costs a decode rather than
	// a dictionary load. See dictprobe.go.
	kits := newDictProbeKits(filepath.Join(dir, "dicts"), present)

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("fsck: reading %s: %w", dir, err)
	}
	missing := map[uint32]bool{}
	for _, e := range entries {
		if !e.IsDir() || e.Name() == "dicts" || e.Name() == quarantineDir {
			continue
		}
		shardDir := filepath.Join(dir, e.Name())
		files, shardErr := os.ReadDir(shardDir)
		if shardErr != nil {
			return nil, fmt.Errorf("fsck: reading %s: %w", shardDir, shardErr)
		}
		for _, f := range files {
			if f.IsDir() {
				continue
			}
			path := filepath.Join(shardDir, f.Name())
			var n uint64
			var dictID uint32
			switch {
			case strings.HasSuffix(f.Name(), ".idx"), f.Name() == dirSnapName:
				continue // sidecars and the directory snapshot: derived, checked per segment
			case strings.HasSuffix(f.Name(), retireNoteSuffix):
				r.Strays = append(r.Strays, FsckStray{path,
					"retire note: the next open deletes the segment files it names"})
				continue
			case !strings.HasSuffix(f.Name(), ".dat"):
				r.Strays = append(r.Strays, FsckStray{path,
					"not a segment data file; recovery ignores it"})
				continue
			}
			if _, sscanfErr := fmt.Sscanf(f.Name(), "seg-%d.d%d.dat", &n, &dictID); sscanfErr != nil {
				r.Strays = append(r.Strays, FsckStray{path,
					"does not match seg-<n>.d<dict>.dat; recovery ignores it, and the " +
						"dictionary it needs may be pruned at the next open"})
				continue
			}
			seg, segErr := fsckSegment(path, dictID, kits[dictID])
			if segErr != nil {
				r.Strays = append(r.Strays, FsckStray{path, segErr.Error()})
				continue
			}
			if !have[dictID] {
				missing[dictID] = true
				seg.DictUnusable = true
			}
			if dictID != 0 {
				if chk := checkSegDict(path, dictID, kits[dictID], seg.probed, seg.probeFailures); !chk.agrees() {
					r.DictChecks = append(r.DictChecks, chk)
				}
			}
			r.Segments = append(r.Segments, *seg)
		}
	}
	// A dictionary in the attic counts as recoverable only if it LOADS; one that does not
	// is reported as damaged, in its attic path, rather than offered as a restore.
	inAttic, badAttic, err := fsckDicts(filepath.Join(dir, "dicts", "attic"))
	if err != nil {
		return nil, err
	}
	r.DictsDamaged = append(r.DictsDamaged, badAttic...)
	retired := make(map[uint32]bool, len(inAttic))
	for _, id := range inAttic {
		retired[id] = true
	}
	// What the segments themselves carry. This is both the redundancy level for every
	// dictionary and, for a missing one, a recovery that costs nothing to offer.
	r.DictReplicas, r.Trailers = surveyTrailers(dir)
	r.DictsMislabelled = fsckDictLabels(filepath.Join(dir, "dicts"))
	inSegments := map[uint32]bool{}
	if len(missing) > 0 {
		for id, rep := range sweepDictReplicas(dir, countShardDirs(dir), missing) {
			_ = rep
			inSegments[id] = true
		}
	}
	for id := range missing {
		r.DictsMissing = append(r.DictsMissing, id)
		if retired[id] {
			r.DictsInAttic = append(r.DictsInAttic, id)
		}
		if inSegments[id] {
			r.DictsInSegments = append(r.DictsInSegments, id)
		}
	}
	sort.Slice(r.DictsInSegments, func(i, j int) bool { return r.DictsInSegments[i] < r.DictsInSegments[j] })
	sort.Slice(r.DictsInAttic, func(i, j int) bool { return r.DictsInAttic[i] < r.DictsInAttic[j] })
	sort.Slice(r.DictsMissing, func(i, j int) bool { return r.DictsMissing[i] < r.DictsMissing[j] })

	// Fold in the supersession findings. The "commit that never happened" ones were
	// collected against a running maximum, so a later segment may have raised it past
	// them; re-check against the whole store's maximum before reporting any of them.
	for i := range r.Segments {
		seg := &r.Segments[i]
		if seg.maxSeq > r.MaxSeq {
			r.MaxSeq = seg.maxSeq
		}
	}
	// A clean Close leaves each shard's commit sequence in its directory snapshot.
	// That is the only true upper bound: deletes advance it without writing records,
	// so the highest record sequence is a floor and nothing more.
	if cs, ok := fsckCommitSeq(dir); ok {
		r.CommitSeqKnown = true
		if cs > r.MaxSeq {
			r.MaxSeq = cs
		}
	}
	for i := range r.Segments {
		seg := &r.Segments[i]
		for _, f := range seg.supersede {
			if f.Sup > f.Seq {
				// "Never happened" is only decidable against a real commit sequence.
				if !r.CommitSeqKnown || f.Sup <= r.MaxSeq {
					continue
				}
			}
			r.Supersede = append(r.Supersede, f)
		}
	}
	sort.Slice(r.Supersede, func(i, j int) bool {
		if r.Supersede[i].Path != r.Supersede[j].Path {
			return r.Supersede[i].Path < r.Supersede[j].Path
		}
		return r.Supersede[i].Off < r.Supersede[j].Off
	})
	if len(r.Supersede) > fsckSupersedeMax {
		r.Supersede = r.Supersede[:fsckSupersedeMax]
	}
	sort.Slice(r.Segments, func(i, j int) bool { return r.Segments[i].Path < r.Segments[j].Path })
	return r, nil
}

// fsckDicts lists the dictionary ids that have a file on disk.
// fsckDicts lists the dictionaries in dictsDir, separating the ones that LOAD from the
// ones that merely exist. A dictionary is the only thing that can decode the segments
// naming it, and nothing else in the store carries a copy, so "the file is there" is not
// the question an operator needs answered -- "will Open accept it" is.
//
// Checking the name alone let fsck report a truncated or empty dictionary as present and
// pronounce the store healthy, after which Open failed with "rebuild codec for dict N".
func fsckDicts(dictsDir string) ([]uint32, []FsckDictFile, error) {
	entries, err := os.ReadDir(dictsDir)
	if os.IsNotExist(err) {
		return nil, nil, nil // an identity-codec collection has no dicts directory
	}
	if err != nil {
		return nil, nil, fmt.Errorf("fsck: reading %s: %w", dictsDir, err)
	}
	var ids []uint32
	var bad []FsckDictFile
	for _, e := range entries {
		var id uint32
		if _, serr := fmt.Sscanf(e.Name(), "%d.zst", &id); serr != nil {
			continue
		}
		path := filepath.Join(dictsDir, e.Name())
		if why := fsckDictFile(path); why != "" {
			bad = append(bad, FsckDictFile{ID: id, Path: path, Why: why})
			continue
		}
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	sort.Slice(bad, func(i, j int) bool { return bad[i].ID < bad[j].ID })
	return ids, bad, nil
}

// zstdDictMagic prefixes every dictionary klauspost's BuildDict produces, little-endian
// 0xEC30A437. A file without it is not one of ours, whatever its name says.
var zstdDictMagic = []byte{0x37, 0xA4, 0x30, 0xEC}

// fsckDictFile reports why a dictionary file cannot be used, or "" if it can. The final
// check is the one Open makes -- building a decoder from the bytes -- so fsck's verdict and
// Open's cannot disagree.
func fsckDictFile(path string) string {
	dict, err := os.ReadFile(path)
	if err != nil {
		return fmt.Sprintf("unreadable: %v", err)
	}
	switch {
	case len(dict) == 0:
		return "empty file"
	case !bytes.HasPrefix(dict, zstdDictMagic):
		return fmt.Sprintf("not a zstd dictionary (%d bytes, wrong magic)", len(dict))
	}
	dec, err := zstd.NewReader(nil, zstd.WithDecoderDicts(dict), zstd.WithDecoderConcurrency(1))
	if err != nil {
		return fmt.Sprintf("does not load: %v", err)
	}
	dec.Close()
	return ""
}

// fsckSegment walks one segment file, resyncing past damage instead of stopping at
// it, and reports every readable record and every unreadable run.
func fsckSegment(path string, dictID uint32, kit *dictProbeKit) (*FsckSegment, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("cannot read: %w", err)
	}
	s := &FsckSegment{Path: path, Size: len(data), DictID: dictID}

	// Report the sidecar's state, and whether Open would trust its extent -- damage
	// inside a trusted extent is damage a normal open will not see.
	// A trusted sidecar also records where the dictionary record is, which names a damaged
	// dictionary even when the damage cleared its flag.
	dictAt := -1
	if facts := readSidecarTrailer(path + ".idx"); facts.used > 0 {
		extent, dictRec, dmg := facts.used, facts.dictRec, facts.damage
		s.Sidecar = "ok"
		if extent <= len(data) && recExtentEndsCleanly(data, extent) && damageFits(data, extent, dmg) {
			s.ExtentTrusted = true
			s.SidecarDamage = dmg.len()
			if dictRec > 0 {
				dictAt = int(dictRec)
			}
		} else {
			s.Sidecar = "extent does not match the segment; recovery will rewalk"
		}
	} else if _, err := os.Stat(path + ".idx"); os.IsNotExist(err) {
		s.Sidecar = "absent"
	} else {
		s.Sidecar = "unreadable trailer; recovery will rewalk and rebuild"
	}

	// Walk the segment. A record whose FRAMING is intact can be stepped over exactly,
	// even when its contents fail the CRC -- so a corrupt record costs one record, not
	// the rest of the file. Only when the framing itself is unusable do we fall back to
	// scanning for the next offset that verifies.
	var run *FsckDamage
	// probes are the largest compressed ads seen, kept for the dictionary probe below.
	var probes [][]byte
	// starts records each framed record's start for the columnar offset check: true for a
	// keyed record that verified, false for a record that did not.
	starts := map[int]bool{}
	payloadAt, dictBadAt := -1, -1
	dictVerified := false
	for off := 0; off+recHeaderSize <= len(data); {
		total := int(recTotalLen(data, uint32(off)))
		framed := total > 0 && total%8 == 0 && off+total <= len(data)

		if framed && recVerifyCRC(data, uint32(off)) {
			run = nil // a good record ends any run of damage
			s.Records++
			s.Bytes += total
			noteSupersede(s, data, off)
			noteColPayload(s, data, off)
			s.Columnarized = s.Columnarized || recIsCol(data, uint32(off))
			if recIsCol(data, uint32(off)) && recIsMarker(data, uint32(off)) {
				payloadAt = off
			}
			dictVerified = dictVerified || recIsDict(data, uint32(off))
			if !recIsMarker(data, uint32(off)) {
				starts[off] = true
				// Keep the largest compressed ads as probe samples. Largest first
				// because a record that compressed well is one that leaned on the
				// dictionary, and an incompressible record decodes under any of them.
				// A raw record is not compressed at all, so it says nothing about the
				// dictionary and would fail the probe under every one.
				if !recIsRaw(data, uint32(off)) {
					probes = keepLargestProbe(probes, recPayload(data, uint32(off)))
				}
			}
			off += total
			continue
		}
		// A record that does not verify, whether or not it frames, may be the dictionary.
		// Its header failed the CRC, so recMayBeDict asks for corroboration; a false positive
		// only keeps Repair from rewriting the segment.
		if recMayBeDict(data, uint32(off)) || off == dictAt {
			s.DictDamaged = true
			dictBadAt = off
		}
		if framed {
			starts[off] = false
			// The flag is read from a record that failed its CRC, so it may be wrong; a
			// false positive only keeps Repair from rewriting the segment.
			s.Columnarized = s.Columnarized || recIsCol(data, uint32(off))
			// Contents corrupt, framing fine: count exactly one record and step over it,
			// merging into the current run so consecutive bad records read as one region.
			if run == nil {
				s.Damage = append(s.Damage, FsckDamage{Offset: off, Reason: "crc"})
				run = &s.Damage[len(s.Damage)-1]
			}
			run.Length += total
			run.Records++
			off += total
			continue
		}
		// Framing unusable: the rest is unreachable by stepping, so scan for a resync
		// point. Anything before it is lost, and its record count is unknowable.
		run = nil
		off = fsckResync(s, data, off)
		if off < 0 {
			break
		}
	}

	// Damage with nothing but zeroes after it is the LAST written record, which is
	// what an interrupted write leaves behind: the record never committed, and Open
	// already does the right thing by stopping there.
	//
	// A genuinely corrupt last record is indistinguishable from a torn one -- both are
	// a bad record followed by unwritten space -- so this treats the ambiguous case as
	// the benign one. The cost of being wrong is one uncommitted record; the cost of
	// the other choice is rewriting the active segment on every run forever.
	//
	// A dictionary record is the exception. It is written only when a segment is sealed,
	// into a complete segment, so it is never what an interrupted append leaves behind --
	// and every record of the segment needs it.
	//
	// The sidecar's dictionary offset also catches a dictionary the walk never reached
	// as a record, lost inside damage whose framing was gone.
	if dictAt >= 0 && !dictVerified && dictBadAt < 0 {
		s.DictDamaged = true
		dictBadAt = dictAt
	}
	if n := len(s.Damage); n > 0 {
		last := &s.Damage[n-1]
		end := last.Offset + last.Length
		switch {
		case dictBadAt >= last.Offset && dictBadAt < end:
			last.Trailing = false
		case end <= len(data) && allZero(data[end:]):
			last.Trailing = true
		}
	}
	if payloadAt >= 0 && !s.ColumnarUnsupported {
		fsckColOffsets(s, data, payloadAt, starts)
	}
	// Where a normal open stops, when the sidecar does not hand it the extent.
	if !s.ExtentTrusted {
		if used, _, crcStop := recoveryExtent(data); crcStop {
			if st := surveyPastDamage(data, used); st.Records > 0 || st.Dictionary || st.ColumnarPayload {
				st.Path, st.Offset = path, used
				// The store's hasher is not known offline; the default is the one the key-index
				// proof is checked against.
				if _, spans, ok := proveFramingPastDamage(data, used, path+".idx", fnvHasher{}); ok {
					st.Recovered, st.Loaded, st.Records, st.Damaged = true, st.Records, 0, len(spans)
				}
				s.OpenStop = &st
			}
		}
	}
	s.probed, s.probeFailures = runDictProbe(kit, probes)
	return s, nil
}

// fsckColOffsets checks a verified columnar payload's offset map against the records the walk
// found: each row must name the start of a keyed record, in ascending order, and each keyed record
// that verified must be named by a row. A row naming a record that did not verify, or a spot inside
// a run whose framing was lost, is not held against the payload: the damage is already reported.
//
// Keyed rather than remnant: segments columnarized before remnants carried colFlag hold unmarked
// remnants, which read correctly.
func fsckColOffsets(s *FsckSegment, data []byte, payloadAt int, starts map[int]bool) {
	cs, err := unmarshalColPayload(recPayload(data, uint32(payloadAt)), identityCodec{}, fsckInterner())
	if errors.Is(err, ErrUnsupportedColumnarVersion) {
		// A version this build reads, carrying something a newer build wrote: as unreadable as an unknown
		// version, and no more damaged.
		s.ColumnarUnsupported = true
		s.ColumnarUnsupportedReason = err.Error()
		return
	}
	if err != nil {
		s.ColumnarMismatch = fmt.Sprintf("the payload at %d verifies but does not parse: %v", payloadAt, err)
		s.ColumnarMismatchRows = 1
		return
	}
	fsckListSection(s, cs)
	inLostFraming := func(o int) bool {
		for _, d := range s.Damage {
			if d.Reason == "framing" && o >= d.Offset && o < d.Offset+d.Length {
				return true
			}
		}
		return false
	}
	named := make(map[int]bool, cs.offsLen())
	bad, first := 0, ""
	note := func(why string) {
		bad++
		if first == "" {
			first = why
		}
	}
	prev := -1
	for k := 0; k < cs.offsLen(); k++ {
		o := int(cs.offAt(k))
		named[o] = true
		switch verified, ok := starts[o]; {
		case o <= prev:
			note(fmt.Sprintf("row %d names offset %d, not after row %d's %d", k, o, k-1, prev))
		case ok && !verified:
			// A damaged record: reported as damage already.
		case ok:
			// A keyed record that verified: the row is where it should be.
		case inLostFraming(o):
			// Inside damage whose records cannot be told apart.
		case o+recHeaderSize <= len(data) && recIsMarker(data, uint32(o)):
			note(fmt.Sprintf("row %d names offset %d, which is a marker, not a record", k, o))
		default:
			note(fmt.Sprintf("row %d names offset %d, which is not the start of a record", k, o))
		}
		prev = o
	}
	for o, verified := range starts {
		if verified && !named[o] {
			note(fmt.Sprintf("the record at %d (key %q) has no row", o, recKey(data, uint32(o))))
		}
	}
	if bad > 0 {
		s.ColumnarMismatch = first
		s.ColumnarMismatchRows = bad
	}
}

// fsckListSection checks that every list column of a version 3 payload decompresses and parses into a
// cell per record. Version 1 and 2 payloads carry list columns only as copies in a trailer, which a reader
// drops on its own, so only the body's are checked.
func fsckListSection(s *FsckSegment, cs *colSegment) {
	if !cs.listsInBody {
		return
	}
	codec, err := NewZSTDCodec(nil) // the region codec (see Collection.regionCodec)
	if err != nil {
		return
	}
	for i, b := range cs.blocks {
		if len(b.x().listIDs) == 0 {
			continue
		}
		raw, err := codec.Decompress(nil, b.x().listComp)
		if err != nil {
			s.ListSectionDamage = fmt.Sprintf("block %d's list columns do not decompress: %v", i, err)
			return
		}
		if _, ok := renderListNodes(b, raw); !ok {
			s.ListSectionDamage = fmt.Sprintf("block %d's list columns (%s) do not parse", i, strings.Join(b.x().listNames, ", "))
			return
		}
	}
}

// fsckInterner returns an intern function for parsing a payload offline: the ids it assigns are
// local to the parse, which is all the offset check needs.
func fsckInterner() func(string) uint32 {
	ids := map[string]uint32{}
	return func(name string) uint32 {
		k := strings.ToLower(name)
		id, ok := ids[k]
		if !ok {
			id = uint32(len(ids))
			ids[k] = id
		}
		return id
	}
}

// noteColPayload records a verified columnar payload's format version. Only the
// header is read: the version decides whether this build can interpret the payload
// at all, which is what an operator needs to know before anything opens it.
func noteColPayload(s *FsckSegment, data []byte, off int) {
	if !recIsCol(data, uint32(off)) || !recIsMarker(data, uint32(off)) {
		return
	}
	_, version, err := splitColPayload(recPayload(data, uint32(off)))
	s.Columnar = true
	s.ColumnarVersion = version
	s.ColumnarUnsupported = errors.Is(err, ErrUnsupportedColumnarVersion)
}

// fsckResync scans forward from a bad record for the next offset that frames and
// verifies, records the gap, and returns that offset. It returns -1 when nothing
// verifies before the end of the file, having recorded the run as trailing.
//
// Records are 8-byte aligned (recAlign), so candidate offsets step by 8 rather than
// by 1: an eighth of the work, and an offset that is not 8-aligned could not have
// been a record start anyway. A candidate is accepted only if its CRC verifies, which
// is what makes this safe -- a 32-bit checksum over a plausible header and body is not
// something random bytes produce.
func fsckResync(s *FsckSegment, data []byte, from int) int {
	start := from
	skipped := 0
	for off := from + 8; off+recHeaderSize <= len(data); off += 8 {
		total := int(recTotalLen(data, uint32(off)))
		if total <= 0 || total%8 != 0 || off+total > len(data) {
			continue
		}
		if !recVerifyCRC(data, uint32(off)) {
			continue
		}
		// The framing is gone, so the record count in this gap is genuinely unknown.
		// Report 0 rather than inventing a number from the byte length.
		_ = skipped
		s.Damage = append(s.Damage, FsckDamage{
			Offset: start, Length: off - start, Records: 0, Reason: "framing",
		})
		return off
	}
	// Nothing verified again. If the rest of the file is zeroes this is simply the
	// unwritten tail of a preallocated segment, not damage worth reporting.
	if allZero(data[start:]) {
		return -1
	}
	s.Damage = append(s.Damage, FsckDamage{
		Offset: start, Length: len(data) - start, Records: 0, Trailing: true, Reason: "framing",
	})
	return -1
}

func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

// fsckSupersedeMax bounds how many impossible supersededBySeq records are kept. The
// point is to name the problem and some of its keys, not to materialize a list as long
// as the damage.
const fsckSupersedeMax = 64

// noteSupersede records a verified record's sequence numbers for the supersession
// check, and keeps the ones that are already impossible on their own terms.
//
// Two invariants need no knowledge of the rest of the store:
//
//   - A record cannot be superseded by a commit at or before the one that wrote it.
//   - A marker record carries no supersession at all.
//
// The third -- superseded by a commit that never happened -- needs the highest sequence
// in the store, which is only known once every segment has been walked, so candidates
// above the running maximum are kept provisionally and filtered at the end.
func noteSupersede(s *FsckSegment, data []byte, off int) {
	if recIsMarker(data, uint32(off)) {
		return
	}
	seq := recSeq(data, uint32(off))
	if seq > s.maxSeq {
		s.maxSeq = seq
	}
	sup := recSuperseded(data, uint32(off))
	if sup == seqMax {
		return // current: the ordinary case
	}
	switch {
	case sup <= seq:
		s.supersede = append(s.supersede, FsckSupersede{
			Path: s.Path, Off: off, Key: string(recKey(data, uint32(off))), Seq: seq, Sup: sup,
			Why: "superseded at or before the commit that wrote it",
		})
	case sup > s.maxSeq:
		// Provisional: a later segment may raise the maximum past this. Re-checked
		// against the whole store's maximum in Fsck.
		s.supersede = append(s.supersede, FsckSupersede{
			Path: s.Path, Off: off, Key: string(recKey(data, uint32(off))), Seq: seq, Sup: sup,
			Why: "superseded by a commit that never happened",
		})
	}
	if len(s.supersede) > fsckSupersedeMax {
		s.supersede = s.supersede[:fsckSupersedeMax]
	}
}

// fsckCommitSeq reads the highest shard commit sequence recorded in the directory
// snapshots under dir, and whether any snapshot was found.
//
// A snapshot is written on a clean Close and consumed by the next open, so it is
// present exactly when the database was shut down cleanly and not reopened since --
// which is the state an operator running fsck is usually in. After a crash there is
// none, and the supersession upper bound is simply unavailable.
//
// Only the header is read, and only after the trailing CRC verifies, so a corrupt
// snapshot contributes nothing rather than a wild bound.
func fsckCommitSeq(dir string) (uint64, bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, false
	}
	var highest uint64
	var found bool
	for _, e := range entries {
		if !e.IsDir() || e.Name() == "dicts" || e.Name() == quarantineDir {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name(), dirSnapName))
		if err != nil || len(data) < 4+4+4+8 {
			continue
		}
		body := data[:len(data)-4]
		if crc32.ChecksumIEEE(body) != binary.LittleEndian.Uint32(data[len(data)-4:]) {
			continue
		}
		if binary.LittleEndian.Uint32(body[0:]) != dirSnapMagic ||
			!dirSnapVersionKnown(binary.LittleEndian.Uint32(body[4:])) {
			continue
		}
		if cs := binary.LittleEndian.Uint64(body[8:]); cs > highest {
			highest = cs
		}
		found = true
	}
	return highest, found
}
