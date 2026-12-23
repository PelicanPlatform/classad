package collections

// Reading a CLOSED store one segment file at a time.
//
// Open answers "what does the store hold", which is the question almost every caller has. It
// cannot answer "what does THIS FILE hold": it merges every segment into one view, and on the
// way it finishes interrupted merges, rewrites sidecars and snapshots, and prunes dictionaries.
// ScanSegments answers the per-file question without writing anything, so an application can
// decide by its own record identity which segment files to set aside (QuarantineSegments).
//
// It decodes through the same code Open and Get use: each file is mapped and its extent,
// damage and ordering key derived by mapSegmentFileMode (recovery's mapping, read-only), its
// framing settled by walkAppendSeg, its attribute dictionary and columnar payload published by
// publishSegDictAt and publishColNative, and each record read by segStoredOrReassembledWhy and
// decodeAdDict -- the path Get takes.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/PelicanPlatform/classad/classad"
)

// ErrSkipSegment, returned by a ScanSegments callback, skips the rest of the current
// segment's records and goes on with the next segment.
var ErrSkipSegment = errors.New("collections: skip this segment")

// ErrPendingRecovery is returned when a shard holds the marker of a segment rewrite that a
// crash interrupted. Open completes such a rewrite before it loads anything, which changes the
// set of segment files; open the store once (and close it) before reading or moving segments.
var ErrPendingRecovery = errors.New("collections: store has an interrupted segment rewrite; open it once to complete it")

// SegmentRecordKind says what a SegmentRecord is.
type SegmentRecordKind uint8

const (
	// SegmentAd is a whole ad.
	SegmentAd SegmentRecordKind = iota
	// SegmentDelta holds only the attributes one write changed (Options.DeltaMax); Ad holds
	// those attributes and nothing else.
	SegmentDelta
	// SegmentDelete is a delete marker: Key was deleted at Seq. Ad is nil.
	SegmentDelete
)

func (k SegmentRecordKind) String() string {
	switch k {
	case SegmentAd:
		return "ad"
	case SegmentDelta:
		return "delta"
	case SegmentDelete:
		return "delete"
	}
	return fmt.Sprintf("SegmentRecordKind(%d)", uint8(k))
}

// SegmentInfo describes one segment file of a closed store.
type SegmentInfo struct {
	// Path is the segment file: <dir>/<shard>/seg-<FileNum>.d<DictID>.dat.
	Path    string
	Shard   int
	FileNum uint64
	// DictID is the compression dictionary the file name says its records were written under.
	DictID uint32
	// Size is the file's size in bytes; Extent is how much of it holds records, as recovery
	// determines it.
	Size   int64
	Extent int
	// Records is how many records the scan yields for this segment: every ad, delta and delete
	// record whose checksum verifies. Time checkpoints and the segment's dictionary and
	// columnar payload records are not records here.
	Records int
	// MinSeq and MaxSeq are the smallest and largest commit sequence of those records; both are
	// 0 when Records is 0.
	MinSeq, MaxSeq uint64
	// Columnar says the segment's columnar payload was published: its records were rewritten
	// without the attributes the payload holds, and each is read back whole.
	Columnar bool
	// Interned says the segment carries its own attribute dictionary.
	Interned bool
	// Damaged says some of the segment cannot be read: a record that fails its checksum or that
	// recovery already recorded as damaged, an extent that stops at damage, or a dictionary or
	// columnar payload that did not verify. Damage lists why, one line each. A record that
	// verifies but will not decode is reported on the record (SegmentRecord.Err).
	Damaged        bool
	DamagedRecords int
	Damage         []string
	// Err is set when the segment could not be read at all -- its dictionary is missing, it
	// will not map, its columnar payload is in a format this build does not read. No records
	// follow for it.
	Err error
}

// SegmentRecord is one record of a segment.
type SegmentRecord struct {
	Kind SegmentRecordKind
	// Offset is the record's byte offset in the segment file.
	Offset uint32
	// Key is the record's key, copied; empty for an archive record.
	Key []byte
	// Seq is the commit sequence the record was written at. Every ad of one commit shares it,
	// so it does not identify a record.
	Seq uint64
	// SupersededBy is the commit sequence at which a newer version or a delete replaced this
	// one, as recorded in the file, or 0 while it is current. An append-only store never
	// supersedes.
	SupersededBy uint64
	// System says the key is in the store's reserved system keyspace; such records are never
	// returned by Get, Scan or Query.
	System bool
	// Ad is the decoded record: whole for SegmentAd (a columnarized record reassembled), the
	// changed attributes for SegmentDelta, nil for SegmentDelete or when Err is set.
	Ad *classad.ClassAd
	// Err is set when the record verifies but cannot be decoded.
	Err error
}

// ScanArchiveSegments is ScanSegments for an Archive, given the options it is opened with.
func ScanArchiveSegments(opts ArchiveOptions, fn func(seg SegmentInfo, rec *SegmentRecord) error) error {
	if opts.Dir == "" {
		return errors.New("archive: Dir is required")
	}
	return ScanSegments(archiveCollectionOptions(opts), fn)
}

// ScanSegments reads every segment file of the closed store at opts.Dir and calls fn for each
// segment and each of its records, without writing anything: no file is created, modified,
// renamed or removed, and every segment is mapped read-only.
//
// The segments are the files Open would load: every seg-<n>.d<dict>.dat directly inside the
// numbered shard directories Open reads for these options (one for an append-only store), in
// shard order and, within a shard, file-number order -- not the commit order Open sorts them
// into. For each segment fn is called first with rec == nil, then once per record in file
// order. Returning ErrSkipSegment from fn skips the rest of that segment; any other error
// stops the scan and is returned.
//
// The records yielded for a shard are what Open serves when it rebuilds the shard from its
// segment files without a directory snapshot -- which is what Open serves after
// QuarantineSegments, since that drops the snapshot of every shard it touches. A shard Open
// loads from a snapshot written before a segment's framing was damaged can serve fewer of that
// segment's records than this yields, until the snapshot is removed and the shard rebuilt.
//
// opts must be what the store is opened with where decoding depends on it: Codec (the base
// codec of dictionary 0), DataKey (to open sealed values; without it they read as undefined
// or fail to decode), Shards, AppendOnly and Hasher. Index and policy options are ignored.
// Dictionaries are loaded from <dir>/dicts, and one missing there is taken from a copy carried
// in a segment trailer, in memory, as Open would restore it.
//
// The store must be closed. Nothing here takes a lock: a store open in another process can be
// read, but its newest records may be missing or torn. It refuses with ErrPendingRecovery while
// a shard holds an interrupted segment rewrite, since Open would change the segment set first.
//
// One segment is mapped at a time and records are decoded one at a time; the ads passed to fn
// do not refer to the mapping and may be kept.
func ScanSegments(opts Options, fn func(seg SegmentInfo, rec *SegmentRecord) error) error {
	if !mmapSupported {
		return errNoMmap
	}
	if opts.Dir == "" {
		return errors.New("collections: ScanSegments needs Dir")
	}
	if err := checkDataKey(opts.DataKey); err != nil {
		return err
	}
	if st, err := os.Stat(opts.Dir); err != nil {
		return err
	} else if !st.IsDir() {
		return fmt.Errorf("collections: %s is not a directory", opts.Dir)
	}
	s, err := newSegScanner(opts)
	if err != nil {
		return err
	}
	defer s.close()
	return s.scan(fn)
}

// segScanner is the decoding context of a ScanSegments pass: an in-memory collection that
// holds the store's dictionaries and its decode options, and maps nothing of its own.
type segScanner struct {
	c     *Collection
	dir   string
	files map[string][]segFile // segment files per shard directory, by file number
}

func newSegScanner(opts Options) (*segScanner, error) {
	// Only what decoding reads. Dir stays empty so New builds nothing on disk, and index options
	// are left out because nothing here queries.
	c := New(Options{
		Shards:                  opts.Shards,
		AppendOnly:              opts.AppendOnly,
		Codec:                   opts.Codec,
		Hasher:                  opts.Hasher,
		DataKey:                 opts.DataKey,
		DisableReadVerification: opts.DisableReadVerification,
	})
	// Records on disk are inline-encoded, as Open sets.
	c.inline = true
	c.verifyReads = !opts.DisableReadVerification
	s := &segScanner{c: c, dir: opts.Dir, files: map[string][]segFile{}}

	for i := range c.shards {
		shardDir := filepath.Join(opts.Dir, fmt.Sprintf("%d", i))
		if _, err := os.Stat(shardDir); os.IsNotExist(err) {
			continue // Open creates it empty
		}
		if err := checkNoPendingRewrite(shardDir); err != nil {
			return nil, err
		}
		files, err := shardSegFiles(shardDir)
		if err != nil {
			return nil, err
		}
		sort.Slice(files, func(a, b int) bool { return files[a].num < files[b].num })
		s.files[shardDir] = files
	}

	if _, err := c.loadDicts(filepath.Join(opts.Dir, "dicts")); err != nil {
		c.dicts.closePins()
		return nil, fmt.Errorf("load dictionaries: %w", err)
	}
	// A dictionary missing from dicts/ is taken from a segment trailer's copy, as Open restores
	// it -- but only into memory: Open writes it back, and this writes nothing.
	want := map[uint32]bool{}
	for _, files := range s.files {
		for _, sf := range files {
			if _, ok := c.dicts.codecFor(sf.dictID); !ok {
				want[sf.dictID] = true
			}
		}
	}
	for id, rep := range sweepDictReplicas(opts.Dir, len(c.shards), want) {
		if codec, err := NewZSTDCodec(rep.dict); err == nil {
			c.dicts.install(id, codec, nil)
		}
	}
	return s, nil
}

func (s *segScanner) close() { s.c.dicts.closePins() }

func (s *segScanner) scan(fn func(SegmentInfo, *SegmentRecord) error) error {
	for i := range s.c.shards {
		shardDir := filepath.Join(s.dir, fmt.Sprintf("%d", i))
		for _, sf := range s.files[shardDir] {
			if err := s.scanSegment(i, shardDir, sf, fn); err != nil {
				return err
			}
		}
	}
	return nil
}

// scanSegment maps one segment file, settles its framing, publishes its dictionary and columnar
// payload, and hands fn the segment and then each record.
func (s *segScanner) scanSegment(shard int, shardDir string, sf segFile,
	fn func(SegmentInfo, *SegmentRecord) error) error {
	c := s.c
	info := SegmentInfo{
		Path: filepath.Join(shardDir, sf.name), Shard: shard, FileNum: sf.num, DictID: sf.dictID,
	}
	if st, err := os.Stat(info.Path); err == nil {
		info.Size = st.Size()
	}
	announce := func() error {
		if err := fn(info, nil); err != nil && !errors.Is(err, ErrSkipSegment) {
			return err
		}
		return nil
	}
	if _, ok := c.dicts.codecFor(sf.dictID); !ok {
		info.Err = &MissingDictionaryError{IDs: []uint32{sf.dictID},
			Example: map[uint32]string{sf.dictID: info.Path}, Segments: 1}
		return announce()
	}
	m := c.mapSegmentFileMode(shardDir, sf, 0, true)
	if m.err != nil {
		info.Err = m.err
		return announce()
	}
	seg := m.seg
	defer seg.unmapAndHook() //nolint:errcheck // a read-only mapping: there is nothing to flush
	damage := func(format string, a ...any) {
		info.Damaged = true
		info.Damage = append(info.Damage, fmt.Sprintf(format, a...))
	}
	if m.dictMismatch {
		damage("dictionary %d in dicts/ is not the one this segment's trailer records", sf.dictID)
	}
	// The open's walk: settles a misframed segment's damage set the way recovery does.
	w := c.walkAppendSeg(seg)
	for _, st := range append(m.notes.DamageStops, w.notes.DamageStops...) {
		if st.Recovered {
			damage("damage at offset %d: %d damaged record(s) skipped", st.Offset, st.Damaged)
		} else {
			damage("recovery stops at offset %d: %d record(s) past it are not read", st.Offset, st.Records+st.Damaged)
		}
	}
	info.Extent = seg.used
	// Publish the segment's dictionary, then its columnar payload, in the order Open does.
	publishSegDictAt(seg, m.dictHint, m.flags)
	markSegDictNeed(seg)
	if err := publishColNative(c, seg, m.colHint, m.flags); err != nil {
		info.Err = err
		return announce()
	}
	if seg.dictUnusable.Load() {
		damage("the segment's attribute dictionary did not verify; its records cannot be decoded")
	}
	if seg.colDamaged.Load() {
		damage("the segment's columnar payload did not verify; its columnarized records cannot be read")
	}
	dict := seg.dict.Load()
	if dict != nil {
		// Names resolved through the dictionary must not alias the mapping, which goes when the
		// segment is done but the ads handed out may be kept.
		dict.ensureNames()
	}
	info.Interned = dict != nil
	info.Columnar = seg.colNative.Load() != nil

	// First pass: which records there are, so the segment is described before its records.
	dm := seg.damaged()
	info.DamagedRecords = dm.len()
	var offs []uint32
	for off := 0; off < seg.used; {
		o := uint32(off)
		if end, ok := dm.skip(o); ok {
			off = int(end)
			continue
		}
		total := recTotalLen(seg.data, o)
		if total == 0 || total%8 != 0 || off+int(total) > seg.used {
			break // walkAppendSeg has settled the framing, so this is the extent's end
		}
		off += int(total)
		if !recVerifyCRC(seg.data, o) {
			info.DamagedRecords++
			continue
		}
		if recIsMarker(seg.data, o) {
			if _, isDel := recDeleteMarkerKey(seg.data, o); !isDel {
				continue // a time checkpoint, the dictionary, the columnar payload
			}
		}
		seq := recSeq(seg.data, o)
		if info.Records == 0 || seq < info.MinSeq {
			info.MinSeq = seq
		}
		info.MaxSeq = max(info.MaxSeq, seq)
		info.Records++
		offs = append(offs, o)
	}
	if info.DamagedRecords > 0 {
		damage("%d damaged record(s)", info.DamagedRecords)
	}
	if err := fn(info, nil); err != nil {
		if errors.Is(err, ErrSkipSegment) {
			return nil
		}
		return err
	}
	for _, o := range offs {
		rec := s.readRecord(seg, dict, o)
		if err := fn(info, rec); err != nil {
			if errors.Is(err, ErrSkipSegment) {
				return nil
			}
			return err
		}
	}
	return nil
}

// readRecord decodes the verified record at o the way Get does.
func (s *segScanner) readRecord(seg *segment, dict *segDictHandle, o uint32) *SegmentRecord {
	rec := &SegmentRecord{Offset: o, Seq: recSeq(seg.data, o)}
	if sup := recSuperseded(seg.data, o); sup != seqMax {
		rec.SupersededBy = sup
	}
	if key, isDel := recDeleteMarkerKey(seg.data, o); isDel {
		rec.Kind = SegmentDelete
		rec.Key = append([]byte{}, key...)
		rec.System = isSystemKeyBytes(rec.Key)
		return rec
	}
	rec.Key = append([]byte{}, recKey(seg.data, o)...)
	rec.System = isSystemKeyBytes(rec.Key)
	if recIsDelta(seg.data, o) {
		rec.Kind = SegmentDelta
	}
	stored, codec, ok, why := segStoredOrReassembledWhy(s.c, seg, o)
	if !ok {
		rec.Err = fmt.Errorf("collections: record at offset %d of %s cannot be read (%s)", o, seg.path, why)
		return rec
	}
	ad, err := s.c.decodeAdDict(dict, stored, codec)
	if err != nil {
		rec.Err = fmt.Errorf("collections: record at offset %d of %s does not decode: %w", o, seg.path, err)
		return rec
	}
	rec.Ad = ad
	return rec
}

// checkNoPendingRewrite refuses a shard holding the marker of a segment rewrite a crash
// interrupted (see finishPendingMerges), which Open completes before loading anything.
func checkNoPendingRewrite(shardDir string) error {
	entries, err := os.ReadDir(shardDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), mergeMarkerSuffix) {
			return fmt.Errorf("%w: %s", ErrPendingRecovery, filepath.Join(shardDir, e.Name()))
		}
	}
	return nil
}

// shardSegFiles lists the segment data files Open loads from shardDir.
func shardSegFiles(shardDir string) ([]segFile, error) {
	entries, err := os.ReadDir(shardDir)
	if err != nil {
		return nil, err
	}
	var files []segFile
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if sf, ok := parseSegFileName(e.Name()); ok {
			files = append(files, sf)
		}
	}
	return files, nil
}
