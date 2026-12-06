package collections

import (
	"bytes"
	"encoding/binary"
	"math"
	"slices"
	"sort"
	"strings"
	"sync/atomic"

	"github.com/PelicanPlatform/classad/collections/wire"
)

// Merging columnar-native segments without leaving columnar form.
//
// A merge of columnarized segments used to read every record whole (remnant spliced with its
// columns), decode it, re-encode it, compress it under the collection's dictionary codec, and then
// columnarize the result -- decoding it all again to rebuild the columns it had just taken apart.
// The per-record dictionary compression alone is tens of microseconds whatever the record's size,
// because the codec restores its tables for every call, and a remnant is a few bytes.
//
// None of that is needed when the sources agree on layout. A columnar payload is a list of
// self-contained blocks (row groups) plus a record-offset map, and every per-block section -- the
// columns, the cold tail, the remnant dictionary, list columns, computed cells, group selections --
// describes only that block's records. So the merged payload is the sources' blocks in order, with
// the offset map rewritten to where each record landed, and each remnant record is copied as it is
// stored. Nothing is decoded, rebuilt or recompressed.
//
// What has to agree, and what happens when it does not:
//
//   - The schema, its hot set, and the group schemas: blocks are laid out by them, so every source
//     must carry byte-identical ones. Otherwise the merge falls back to the row-form rewrite.
//   - The payload must be fully described by what this build parses. Each source's payload is
//     re-marshaled from its parsed form and compared with the stored bytes; a payload that does not
//     round-trip (a section this code does not carry, a trailer that did not parse) falls back.
//   - The records' key space. An interned segment's records name attributes by ids into its own
//     dictionary, and a dictionary-keyed payload's cold tails do too. Sources whose dictionaries are
//     prefixes of one merged dictionary keep their ids, so their bytes are copied. Any other source --
//     an inline (dictionary-less) one merged with interned ones, or an interned one whose dictionary
//     disagrees -- is transcoded into the merged dictionary: each remnant is expanded against its
//     block's remnant dictionary, rewritten, and the block's dictionary rebuilt over the rewritten
//     remnants; moved-list placeholders are kept, since a list column holds literals, which read the
//     same in either key form; and the block's cold tails are rekeyed. A sealed value cannot be
//     transcoded (its plaintext is in the source's key form), so a source holding one falls back.
//   - A globally-keyed payload (an inline segment with cold tails) names its cold-tail ids in a section
//     the merged payload carries once, so the sources' id-to-name assignments must agree both ways.
//     When they do not (the sources were written by different processes), their cold tails are rekeyed
//     into this process's ids.
//   - The codec. Records stored raw, or under the target codec, are copied with their flag; the rest are
//     decompressed and stored again (raw where storeBody would store a remnant raw), which is where a
//     merge across a dictionary retrain still pays per record. A raw record is stored afresh when raw
//     remnants are off. The payload is marked raw (colPayloadFlagRaw) exactly when some record of the output is raw.
//   - Sealing. The row-form rewrite re-seals every value under the current policy as it re-encodes it,
//     so copying is only equivalent when the sources are known to hold no clear value the policy seals:
//     the store's seal marker certifies the current policy, or a migration in progress has verified
//     every source. Base and group schema fields the policy names fall back too, so no column ever
//     carries an attribute the policy has since named.
//   - Damage, deltas, a payload that does not cover every data record, an unreadable dictionary: fall
//     back, which is the path that already knows how to drop or refuse them.

// colMergeConcatenated counts merges built by concatenating columnar payloads, and colMergeFellBack
// the merges of columnarized sources that went to the row-form rewrite instead.
var (
	colMergeConcatenated atomic.Int64
	colMergeFellBack     atomic.Int64
	// colMergeTranscoded and colMergeRecompressed count the records concatenated merges rebuilt rather
	// than copied.
	colMergeTranscoded   atomic.Int64
	colMergeRecompressed atomic.Int64
)

// ColumnarMerges reports, since the process started, how many merges were built by concatenating
// their sources' columnar payloads, how many records those merges transcoded into the merged
// dictionary or recompressed under the merged codec rather than copied, and how many merges of
// columnarized sources fell back to the row-form rewrite.
func ColumnarMerges() (concatenated, transcoded, recompressed, fellBack int64) {
	return colMergeConcatenated.Load(), colMergeTranscoded.Load(), colMergeRecompressed.Load(), colMergeFellBack.Load()
}

// colMergeSeams are test seams for one collection's merges (Collection.colMergeSeams), per collection so
// that tests merging different archives can run in parallel. Production leaves them unset.
type colMergeSeams struct {
	// disabled sends every merge to the row-form rewrite, so a test can build the same merge both
	// ways and compare them.
	disabled bool
	// refused is called with the reason a run of columnarized sources was not concatenated.
	refused func(reason string)
	// built is called with what a concatenated merge rebuilt rather than copied.
	built func(colMergeStats)
	// staged is called with the staged output of a concatenated merge after it is built and before
	// it is committed. Returning false abandons the merge, as a crash before the commit would: the
	// sources stay in place and the row-form rewrite does not run.
	staged func(out *segment) bool
}

// colMergeStats is what one concatenated merge rebuilt: records transcoded into the merged dictionary,
// records stored afresh under the merged codec, and sources whose cold tails were rekeyed.
type colMergeStats struct {
	transcoded, recompressed, rekeyed int
	// heldCarried and heldLearned count the sources whose held sections were copied, and those whose
	// held sets were learned from their remnants because their payloads carry none.
	heldCarried, heldLearned int
}

// colMergeSource is one source of a concatenated merge: its parsed payload and how its records reach
// the output.
type colMergeSource struct {
	seg  *segment
	cs   *colSegment // parsed from the source's payload record; blocks alias the source's mapping
	offs []uint32    // the source's data records, in order; exactly the payload's offset map
	dict []string    // the source's dictionary names, nil for an inline segment
	// transcode means the records are rewritten into the merged dictionary rather than copied.
	transcode bool
	// recompress means the records are stored under another codec than the output's.
	recompress bool
}

// published returns the source segment's published payload, bound to its records, for the passes that
// read them (carryHeldSections); nil when there is none.
func (src *colMergeSource) published() *colSegment {
	if cn := src.seg.colNative.Load(); cn != nil {
		return cn.seg
	}
	return nil
}

// concatColumnarRun builds the merge of run by concatenating the sources' columnar payloads and
// copying their remnant records, staged under mergeTmpPrefix for commitSegmentRewrite. It returns nil
// when the run cannot be merged that way, and the caller then runs the row-form rewrite; nil is never
// an error. The caller holds maintMu.
func (c *Collection) concatColumnarRun(sh *shard, run []*segment, sealCap sealRewriteStamp) *segment {
	seams := c.colMergeSeams.Load()
	if (seams != nil && seams.disabled) || !c.appendOnly() || !c.inline || len(run) < 2 {
		return nil
	}
	all := true
	for _, s := range run {
		if !s.columnarized() {
			all = false
			break
		}
	}
	if !all {
		return nil // a row-form source: the rewrite columnarizes the whole run, as it did before
	}
	var st colMergeStats
	out, reason := c.concatColumnar(sh, run, sealCap, &st)
	if out == nil {
		colMergeFellBack.Add(1)
		if seams != nil && seams.refused != nil {
			seams.refused(reason)
		}
		return nil
	}
	colMergeConcatenated.Add(1)
	colMergeTranscoded.Add(int64(st.transcoded))
	colMergeRecompressed.Add(int64(st.recompressed))
	if seams != nil && seams.built != nil {
		seams.built(st)
	}
	return out
}

// concatColumnar is concatColumnarRun's body: the staged output, or nil and why not. st receives what the
// merge rebuilt rather than copied.
func (c *Collection) concatColumnar(sh *shard, run []*segment, sealCap sealRewriteStamp, st *colMergeStats) (*segment, string) {
	if c.SealsValues() && !c.colMergeSealClean(sh, run, sealCap) {
		return nil, "sealing policy not certified for the sources"
	}
	polHolder := c.encAttrs.Load()
	policy := c.encryptedAttrs()
	policyNames := func(name string) bool { return policy != nil && foldedHas(policy, name) }
	nameOf := func(id uint32) (string, bool) { return c.intern.Name(id) }

	srcs := make([]*colMergeSource, 0, len(run))
	var schemaBytes []byte
	var groupBytes [][]byte
	var hot []int
	for i, s := range run {
		src, reason := c.parseColMergeSource(s)
		if src == nil {
			return nil, reason
		}
		sb := marshalAdSchema(nil, src.cs.schema(), nameOf)
		gb := make([][]byte, len(src.cs.groups))
		for gi, g := range src.cs.groups {
			gb[gi] = marshalAdSchema(nil, g.schema, nameOf)
		}
		switch {
		case i == 0:
			schemaBytes, groupBytes, hot = sb, gb, src.cs.hotNum()
		case !bytes.Equal(sb, schemaBytes) || !slices.Equal(src.cs.hotNum(), hot):
			return nil, "schemas differ"
		case !slices.EqualFunc(gb, groupBytes, bytes.Equal):
			return nil, "group schemas differ"
		}
		srcs = append(srcs, src)
	}
	// No column may hold an attribute the sealing policy names: columnarization keeps such an
	// attribute in the record, and a schema built before the policy named it would otherwise carry its
	// column into the merged segment.
	for _, f := range srcs[0].cs.schema().fields {
		if nm, ok := c.intern.Name(f.id); ok && policyNames(nm) {
			return nil, "a column holds an attribute the sealing policy names"
		}
	}
	for _, g := range srcs[0].cs.groups {
		for _, f := range g.schema.fields {
			if nm, ok := c.intern.Name(f.id); ok && policyNames(nm) {
				return nil, "a group column holds an attribute the sealing policy names"
			}
		}
	}
	// Lists need no agreement. A version 3 payload carries its blocks' list columns in its body and an
	// older one in a trailer, but either way each block says how many of its cells it moved out of its
	// records (none, for an older payload), and a reader expands only those. The merged payload is
	// written at the current version, and an older source's lists move into its body unmoved.
	// The key space. Any interned source makes the output interned.
	interned := false
	for _, src := range srcs {
		if src.dict != nil {
			interned = true
		}
	}
	var table *wire.InternTable
	var base []string
	if interned {
		// The merged dictionary starts from a chain of interned sources whose dictionaries are
		// prefixes of one another, taken in order; those sources are copied. Every other source is
		// transcoded into it.
		for _, src := range srcs {
			if src.dict == nil {
				continue
			}
			switch {
			case isPrefix(src.dict, base):
			case isPrefix(base, src.dict):
				base = src.dict
			}
		}
		table = wire.NewInternTable()
		for _, n := range base {
			table.Intern(n)
		}
		if table.Len() != len(base) {
			return nil, "dictionary names fold together"
		}
		for _, src := range srcs {
			if src.dict == nil || !isPrefix(src.dict, base) {
				src.transcode = true
			} else if !src.cs.dictKeyed {
				return nil, "an interned source's payload is not keyed by its dictionary"
			}
		}
		// Every field a column can emit has to be in the dictionary, or a transcoded record's row
		// would name a field the reader cannot translate into the record's key space.
		for _, f := range srcs[0].cs.schema().fields {
			if nm, ok := c.intern.Name(f.id); ok {
				table.Intern(nm)
			}
		}
		for _, g := range srcs[0].cs.groups {
			for _, f := range g.schema.fields {
				if nm, ok := c.intern.Name(f.id); ok {
					table.Intern(nm)
				}
			}
		}
		for _, src := range srcs {
			if !src.transcode {
				continue
			}
			// The cold tails are keyed by the source's ids: its dictionary's, or the ids its writer
			// assigned, named by the payload's section. Rekey them into the merged dictionary.
			name := src.storedName(c)
			if name == nil {
				return nil, "a transcoded source's cold tail has no key space"
			}
			if !rekeyColdTails(src.cs, func(stored uint32) (uint32, bool) {
				nm, ok := name(stored)
				if !ok {
					return 0, false
				}
				return table.Intern(nm), true
			}) {
				return nil, "a transcoded source's cold tail does not rekey"
			}
			if src.cs.hasColdTail() {
				st.rekeyed++
			}
		}
	} else if !globalRemapsAgree(c, srcs) {
		// Each source names its cold-tail ids as the process that wrote it numbered them, and those
		// numberings disagree. Rekey every globally-keyed tail into this process's ids, which then name
		// themselves.
		for _, src := range srcs {
			if src.cs.dictKeyed {
				continue
			}
			name := src.storedName(c)
			if name == nil {
				return nil, "a cold tail has no key space"
			}
			ids := map[uint32]struct{}{}
			if !rekeyColdTails(src.cs, func(stored uint32) (uint32, bool) {
				nm, ok := name(stored)
				if !ok {
					return 0, false
				}
				cur := c.intern.Intern(nm)
				ids[cur] = struct{}{}
				return cur, true
			}) {
				return nil, "a cold tail does not rekey"
			}
			st.rekeyed++
			rm := &idRemap{toStored: make(map[uint32]uint32, len(ids)), toCurrent: make(map[uint32]uint32, len(ids))}
			for id := range ids {
				rm.toStored[id], rm.toCurrent[id] = id, id
			}
			for _, b := range src.cs.blocks {
				b.remap = rm
			}
			for _, g := range src.cs.groups {
				setGroupRemap(g.blocks, rm)
			}
		}
		if !globalRemapsAgree(c, srcs) {
			return nil, "cold-tail name sections disagree"
		}
	}

	// The codec. A run on one codec keeps it; a mixed run is written under the current one.
	codec := srcs[0].seg.codec
	for _, src := range srcs[1:] {
		if src.seg.codec != codec {
			codec = c.currentCodec()
			break
		}
	}
	for _, src := range srcs {
		src.recompress = src.seg.codec != codec
	}

	cs := &colSegment{}
	// The records' stored bodies, as they will be written, each with the header flag saying how it is
	// stored. A copied record keeps its bytes and its flag; a transcoded or recompressed one is rebuilt
	// here and stored as columnarization stores a remnant (storeBody).
	bodies := make([][]colMergeBody, len(srcs))
	total := 0
	var transcoded, recompressed int
	comp := newColMergeCompressor(codec, c.rawRemnants())
	for si, src := range srcs {
		var reason string
		if src.transcode {
			bodies[si], reason = c.transcodeBodies(src, table, comp)
			transcoded += len(src.offs)
		} else {
			var rebuilt int
			bodies[si], rebuilt, reason = copyBodies(src, comp)
			recompressed += rebuilt
		}
		if reason != "" {
			return nil, reason
		}
		for i, o := range src.offs {
			total += recordLen(len(recKey(src.seg.data, o)), len(bodies[si][i].b))
			if bodies[si][i].flag&rawFlag != 0 {
				cs.rawRecords = true
			}
		}
	}

	// The merged payload: every source's blocks in order, group selections likewise.
	cs.dictKeyed = interned
	if !interned {
		cs.dictKeyed = true
		for _, src := range srcs {
			if !src.cs.dictKeyed {
				cs.dictKeyed = false
			}
		}
	}
	// The held sections. A source's bitmaps name its own records by field ordinal, and the sources'
	// schemas are byte-identical, so each is moved to where its records land and unioned. A source
	// written without a section has its set learned from its remnants (the pass its readers would make),
	// so the merge leaves no segment behind on the format; when that cannot be done the merged payload
	// goes without, and its readers learn the set from the records exactly as they did from the source's.
	{
		parsed := make([]*colSegment, len(srcs))
		published := make([]*colSegment, len(srcs))
		nrecs := make([]int, len(srcs))
		for i, src := range srcs {
			parsed[i], published[i], nrecs[i] = src.cs, src.published(), len(src.offs)
		}
		if learned, ok := mergeHeldSections(cs, parsed, published, nrecs); ok {
			st.heldCarried, st.heldLearned = len(srcs)-learned, learned
		}
	}
	nrec := 0
	for _, src := range srcs {
		cs.blocks = append(cs.blocks, src.cs.blocks...)
		nrec += len(src.offs)
	}
	for gi, g := range srcs[0].cs.groups {
		mg := &colGroup{schema: g.schema, ids: g.ids}
		for _, src := range srcs {
			mg.blocks = append(mg.blocks, src.cs.groups[gi].blocks...)
		}
		cs.groups = append(cs.groups, mg)
	}
	// The remnant-name trailer is exact only when every source carries one.
	remNames := map[string]string{}
	withNames := true
	for _, src := range srcs {
		if src.cs.remnants == nil {
			withNames = false
			break
		}
		for _, n := range src.cs.remnants.names {
			if f := strings.ToLower(n); remNames[f] == "" {
				remNames[f] = n
			}
		}
	}
	if withNames {
		names := make([]string, 0, len(remNames))
		for _, n := range remNames {
			names = append(names, n)
		}
		sort.Strings(names)
		cs.remnants = &remnantSet{names: names}
	}
	// Sized with a placeholder offset map: the map's length, not its values, decides the size.
	cs.offsB = make([]byte, 4*nrec)
	blob := marshalColPayload(cs, nameOf)
	if blob == nil {
		return nil, "the merged payload does not marshal"
	}
	total += recordLen(0, len(blob)) + recHeaderSize
	var dictBlob []byte
	if interned {
		// A source whose dictionary is exactly the merged one lends its stored bytes; otherwise the
		// dictionary is built. Equal names, not equal length: a transcoded source can hold the merged
		// names in another order.
		names := table.Names()
		for _, src := range srcs {
			if slices.Equal(src.dict, names) {
				dictBlob = segDictBlob(src.seg)
				break
			}
		}
		if dictBlob == nil {
			dictBlob = appendSegDict(nil, names)
		}
		total += recordLen(0, len(dictBlob))
	}
	for _, src := range srcs {
		forEachCarriedMarker(src.seg, func(_ uint64, body []byte) { total += recordLen(0, len(body)) })
	}

	dst := sh.allocRewrite(run[0].id, total, codec, mergeTmpPrefix)
	if dst == nil {
		return nil, "allocation failed"
	}
	fail := func(reason string) (*segment, string) {
		dst.retire()
		dst.reapAndHook() //nolint:errcheck // best effort: the staged file is not part of the shard
		return nil, reason
	}
	newOffs := make([]uint32, 0, nrec)
	for si, src := range srcs {
		for i, o := range src.offs {
			// A remnant, stored as its body says. No other flag travels: a source holding a delta was
			// refused.
			no, ok := dst.appendRawRecordFlags(src.seg.data, o, bodies[si][i].b, colFlag|bodies[si][i].flag)
			if !ok {
				return fail("a record did not fit")
			}
			newOffs = append(newOffs, no)
		}
	}
	// Markers after the records, in source order, as a columnarized segment holds them.
	markersOK := true
	for _, src := range srcs {
		forEachCarriedMarker(src.seg, func(seq uint64, body []byte) {
			if markersOK && !dst.appendMarkerBody(seq, body) {
				markersOK = false
			}
		})
	}
	if !markersOK {
		return fail("a marker did not fit")
	}
	if interned {
		doff, ok := dst.appendDict(dictBlob)
		if !ok {
			return fail("the dictionary did not fit")
		}
		dst.dict.Store(&segDictHandle{data: dst.data, base: doff + recKeyOff + 4, rec: doff})
	}
	cs.offsB = packU32s(newOffs)
	if blob = marshalColPayload(cs, nameOf); len(blob) == 0 {
		return fail("the merged payload does not marshal")
	}
	if !dst.appendCol(blob) {
		return fail("the payload did not fit")
	}
	if err := dst.syncAll(); err != nil {
		return fail("sync failed")
	}
	// Read the payload back the way an open would. A merged payload that does not publish, or a key
	// index that does not parse, is refused like a columnarization that did not.
	perr := publishColNative(c, dst, 0, 0)
	ki, kerr := parseKeyIndex(c.segKeyIndex(dst))
	if perr != nil || !dst.columnarized() || kerr != nil || dst.colNative.Load().seg.offsLen() != nrec {
		return fail("the merged payload does not read back")
	}
	dst.keyIdx.Store(ki)
	// A widen of the sealing policy during the build would leave the copied records unsealed under the
	// new set; the row-form rewrite seals them.
	if c.SealsValues() && (c.sealGen.Load() != sealCap.gen || c.sealMigrationStamp() != sealCap.stamp) {
		return fail("the sealing policy changed during the merge")
	}
	if c.encAttrs.Load() != polHolder {
		return fail("the sealing policy changed during the merge")
	}
	// The zone map, the retention profile and the CurrentTime proof describe exactly the sources'
	// records with the same values, so they are assembled from the sources'.
	dst.zones = c.rewriteZones(sh, run, dst)
	dst.profile = c.rewriteProfile(sh, run, dst)
	dst.ctInheritAll(run)
	st.transcoded, st.recompressed = transcoded, recompressed
	return dst, ""
}

// colMergeMemoMax bounds the per-source memo of rebuilt record bodies.
const colMergeMemoMax = 1 << 14

// colMergeBody is a record body as the merged segment stores it, and the header flag saying how
// (rawFlag, or 0 for the segment's codec).
type colMergeBody struct {
	b    []byte
	flag uint32
}

// colMergeCompressor stores rebuilt record bodies under the merged segment's codec, raw where
// columnarization would store a remnant raw (storeBody). Remnants repeat heavily -- most records of a
// block often hold the same few bytes -- and a dictionary codec costs tens of microseconds per call
// whatever the input's size, so a body already stored is reused.
type colMergeCompressor struct {
	codec    Codec
	allowRaw bool
	memo     map[string]colMergeBody
}

func newColMergeCompressor(codec Codec, allowRaw bool) *colMergeCompressor {
	return &colMergeCompressor{codec: codec, allowRaw: allowRaw, memo: map[string]colMergeBody{}}
}

func (m *colMergeCompressor) store(raw []byte) colMergeBody {
	if out, ok := m.memo[string(raw)]; ok {
		return out
	}
	b, flag := storeBody(m.codec, nil, raw, m.allowRaw)
	out := colMergeBody{b: b, flag: flag}
	if len(m.memo) < colMergeMemoMax {
		m.memo[string(raw)] = out
	}
	return out
}

// colMergeDecompressor decodes a source's stored bodies, raw or compressed, reusing the result for a
// stored form it has already seen. Decoding is a function of the stored bytes and how they are stored.
type colMergeDecompressor struct {
	seg  *segment
	memo map[string][]byte
}

func (d *colMergeDecompressor) raw(o uint32) ([]byte, bool) {
	stored, codec := recBody(d.seg.data, o, d.seg.codec)
	if stored == nil {
		return nil, false
	}
	// Keyed by how the bytes are stored as well: a raw body and a compressed one are different inputs.
	key := string(append([]byte{byte(bodyFlags(codec) >> 24)}, stored...))
	if raw, ok := d.memo[key]; ok {
		return raw, true
	}
	raw, err := codec.Decompress(nil, stored)
	if err != nil {
		return nil, false
	}
	if len(d.memo) < colMergeMemoMax {
		d.memo[key] = raw
	}
	return raw, true
}

// copyBodies returns src's record bodies as the merged segment stores them, and how many it rebuilt. A
// raw body is copied whatever the codec, unless raw remnants are off, when it is stored afresh; a
// compressed one is copied when src is on the merged codec and recompressed otherwise. The records keep
// their key space and their bytes, so any block reference they hold still resolves in the same block.
func copyBodies(src *colMergeSource, comp *colMergeCompressor) ([]colMergeBody, int, string) {
	dec := &colMergeDecompressor{seg: src.seg, memo: map[string][]byte{}}
	out := make([]colMergeBody, len(src.offs))
	rebuilt := 0
	for i, o := range src.offs {
		stored, codec := recBody(src.seg.data, o, src.seg.codec)
		if stored == nil {
			return nil, 0, "a record's stored length runs past its segment"
		}
		flag := bodyFlags(codec)
		if (flag != 0 && comp.allowRaw) || (flag == 0 && !src.recompress) {
			out[i] = colMergeBody{b: stored, flag: flag}
			continue
		}
		raw, ok := dec.raw(o)
		if !ok {
			return nil, 0, "a record does not decompress"
		}
		out[i] = comp.store(raw)
		rebuilt++
	}
	return out, rebuilt, ""
}

// transcodeBodies returns src's record bodies rewritten into the merged dictionary (table) and
// compressed under comp's codec, block by block.
//
// A remnant dictionary's entries are stored in the records' key space, so a block's dictionary does not
// survive the transcode: each record is expanded against it first, and the block's dictionary is
// rebuilt over the transcoded bodies, as columnarization builds one. The block is this merge's own parse
// of the source's payload, so replacing its dictionary touches nothing published.
func (c *Collection) transcodeBodies(src *colMergeSource, table *wire.InternTable, comp *colMergeCompressor) ([]colMergeBody, string) {
	dec := &colMergeDecompressor{seg: src.seg, memo: map[string][]byte{}}
	var resolve func(uint32) (string, bool)
	if src.dict != nil {
		d := src.seg.dict.Load()
		if d == nil {
			return nil, "a source's dictionary is gone"
		}
		resolve = d.resolve
	}
	// The transcode is a function of the expanded record and the source's dictionary alone.
	memo := map[string][]byte{}
	transcode := func(raw []byte) ([]byte, bool) {
		if out, ok := memo[string(raw)]; ok {
			return out, true
		}
		out, ok := transcodeRemnant(raw, resolve, table)
		if !ok {
			return nil, false
		}
		if len(memo) < colMergeMemoMax {
			memo[string(raw)] = out
		}
		return out, true
	}
	out := make([]colMergeBody, 0, len(src.offs))
	k := 0
	var exp []byte
	for _, b := range src.cs.blocks {
		if k+b.n > len(src.offs) {
			return nil, "a source's blocks do not cover its records"
		}
		var region []byte
		if b.remDictN > 0 {
			r, err := b.codec.Decompress(nil, b.remDictCompBytes())
			if err != nil {
				return nil, "a remnant dictionary does not decompress"
			}
			region = r
		}
		raws := make([][]byte, b.n)
		for j := range b.n {
			raw, ok := dec.raw(src.offs[k+j])
			if !ok {
				return nil, "a record does not decompress"
			}
			if b.remDictN > 0 {
				e, expanded, err := expandRemnantWith(raw, region, b.remDictN, nil, exp[:0])
				if err != nil {
					return nil, "a remnant reference does not resolve"
				}
				if expanded {
					exp = e
					raw = e
				}
			}
			tr, ok := transcode(raw)
			if !ok {
				return nil, "a record does not transcode"
			}
			raws[j] = tr
		}
		b.remDictN = 0
		b.setBytes(&b.remDictCompS, nil)
		if c.writeRemnantDict() {
			attachRemnantDicts([]*columnarBlock{b}, raws, c.regionCodec())
		}
		for _, r := range raws {
			out = append(out, comp.store(r))
		}
		k += b.n
	}
	if k != len(src.offs) {
		return nil, "a source's blocks do not cover its records"
	}
	return out, ""
}

// parseColMergeSource checks one source of a concatenated merge and parses its payload afresh. A
// fresh parse, not the published one: the published payload carries per-segment bindings (the
// dictionary translation, the arena) that must not travel.
func (c *Collection) parseColMergeSource(s *segment) (*colMergeSource, string) {
	if s.dictUnusable.Load() || s.colDamaged.Load() || !verifyForRewrite(s) {
		return nil, "a source is damaged"
	}
	if dm := s.damaged(); dm != nil && len(dm.spans) > 0 {
		return nil, "a source has damaged records"
	}
	cn := s.colNative.Load()
	if cn == nil || !colRecordAt(s, cn.rec) {
		return nil, "a source's payload record is not where it was published"
	}
	blob := recPayload(s.data, cn.rec)
	cs, err := unmarshalColPayload(blob, c.regionCodec(), func(name string) uint32 { return c.intern.Intern(name) })
	if err != nil || cs == nil || cs.schema() == nil {
		return nil, "a source's payload does not parse"
	}
	// The parsed form must say everything the stored one does, or the merged payload would drop what it
	// leaves out.
	body, version, err := splitColPayload(blob)
	if err != nil || !bytes.Equal(appendColSegmentAs(nil, cs, func(id uint32) (string, bool) { return c.intern.Name(id) }, version), body) {
		return nil, "a source's payload does not round-trip"
	}
	src := &colMergeSource{seg: s, cs: cs}
	// Every data record must be a row of the payload, in order, and none may be a delta.
	n := cs.offsLen()
	src.offs = make([]uint32, 0, n)
	for off := 0; off < s.used; {
		o := uint32(off)
		total := recTotalLen(s.data, o)
		if total == 0 {
			break
		}
		if !recIsMarker(s.data, o) {
			if recIsDelta(s.data, o) {
				return nil, "a source holds a delta record"
			}
			if len(src.offs) >= n || cs.offAt(len(src.offs)) != o {
				return nil, "a source's payload does not cover its records"
			}
			src.offs = append(src.offs, o)
		}
		off += int(total)
	}
	if len(src.offs) != n {
		return nil, "a source's payload does not cover its records"
	}
	if d := s.dict.Load(); d != nil {
		cnt := d.count()
		src.dict = make([]string, cnt)
		for id := uint32(0); id < cnt; id++ {
			nm := d.name(id)
			if nm == nil {
				return nil, "a source's dictionary does not read"
			}
			src.dict[id] = string(nm)
		}
	} else if cs.dictKeyed && cs.hasColdTail() {
		// A cold tail with neither a dictionary nor a name section to key it by.
		return nil, "a source's cold tail has no key space"
	}
	return src, ""
}

// transcodeRemnant rewrites one remnant into the merged dictionary: through inline names when it is
// interned against another dictionary (resolve non-nil), then interned against table.
//
// A moved list's placeholder (wire.TagListRef) is not a node the wire transcoders read, and it needs no
// rewriting: the list it stands for is a list of literals, the same bytes in either key form, held by
// the block's list column. So placeholders are taken out, the rest of the record is transcoded, and each
// placeholder goes back under its attribute's new key at its old position. A remnant dictionary
// reference must already have been expanded; one that remains refuses the record, as does a sealed
// value, whose plaintext is in the source's key form.
func transcodeRemnant(raw []byte, resolve func(uint32) (string, bool), table *wire.InternTable) ([]byte, bool) {
	hdr, ents, n, inline, ok := wire.Ad(raw).SplitBody()
	if !ok {
		return nil, false
	}
	type placeholder struct {
		pos  int
		name string
		node []byte
	}
	var phs []placeholder
	var rest []byte
	kept, pos := 0, 0
	bad := false
	if !remnantEntries(ents, n, inline, func(key, node []byte) bool {
		switch node[0] {
		case wire.TagExternalRef:
			bad = true
			return false
		case wire.TagListRef:
			name, named := remnantKeyName(key, inline, resolve)
			if !named {
				bad = true
				return false
			}
			phs = append(phs, placeholder{pos: pos, name: name, node: node})
		default:
			rest = append(rest, key...)
			rest = append(rest, node...)
			kept++
		}
		pos++
		return true
	}) || bad {
		return nil, false
	}
	in := raw
	if len(phs) > 0 {
		in = wire.BuildAd(nil, hdr, kept, rest)
	}
	if resolve != nil {
		inl, named := wire.AppendInlineFromInternedUnopened(nil, wire.Ad(in), resolve)
		if !named {
			return nil, false
		}
		in = inl
	}
	out, ok := wire.AppendInternedFromInlineWith(nil, wire.Ad(in), table)
	if !ok || len(phs) == 0 {
		return out, ok
	}
	ohdr, oents, on, oinline, ok := wire.Ad(out).SplitBody()
	if !ok || oinline || on != kept {
		return nil, false
	}
	var merged []byte
	i, j := 0, 0
	put := func() {
		for i < len(phs) && phs[i].pos == j {
			merged = wire.AppendKey(merged, false, table.Intern(phs[i].name), "")
			merged = append(merged, phs[i].node...)
			i++
			j++
		}
	}
	if !remnantEntries(oents, on, false, func(key, node []byte) bool {
		put()
		merged = append(merged, key...)
		merged = append(merged, node...)
		j++
		return true
	}) {
		return nil, false
	}
	put()
	if i != len(phs) {
		return nil, false
	}
	return wire.BuildAd(nil, ohdr, on+len(phs), merged), true
}

// remnantKeyName names an attribute key as remnantEntries hands it over: an inline name's length and
// bytes, or an interned id resolved through the record's dictionary.
func remnantKeyName(key []byte, inline bool, resolve func(uint32) (string, bool)) (string, bool) {
	v, w := binary.Uvarint(key)
	if w <= 0 {
		return "", false
	}
	if inline {
		if uint64(len(key)-w) != v {
			return "", false
		}
		return string(key[w:]), true
	}
	if resolve == nil || v > math.MaxUint32 {
		return "", false
	}
	return resolve(uint32(v))
}

// storedName returns how src names the ids its cold tails are stored with: through its dictionary for
// an interned source, through the payload's name section for a globally-keyed one, and nil when it has
// neither but holds a cold tail anyway.
func (src *colMergeSource) storedName(c *Collection) func(uint32) (string, bool) {
	if src.dict != nil {
		return func(id uint32) (string, bool) {
			if int(id) >= len(src.dict) {
				return "", false
			}
			return src.dict[id], true
		}
	}
	if !src.cs.dictKeyed {
		var rm *idRemap
		for _, b := range src.cs.blocks {
			if b.remap != nil {
				rm = b.remap
				break
			}
		}
		if rm == nil {
			return nil
		}
		return func(id uint32) (string, bool) {
			cur, ok := rm.toCurrent[id]
			if !ok {
				return "", false
			}
			return c.intern.Name(cur)
		}
	}
	if src.cs.hasColdTail() {
		return nil
	}
	return func(uint32) (string, bool) { return "", false }
}

// rekeyColdTails rewrites the attribute ids of every cold tail of cs, base and group blocks, through
// mapID. A cold tail is, per record, a run of uvarint id + literal node, so only the ids change; each
// block's tail is decompressed, rewritten and recompressed once. The blocks are this merge's own parse,
// so nothing published is touched. Reports false when a tail does not parse or an id does not map.
func rekeyColdTails(cs *colSegment, mapID func(stored uint32) (uint32, bool)) bool {
	rekey := func(b *columnarBlock) bool {
		if b == nil || (len(b.coldOffBytes()) >= (b.n+1)*4 && b.coldOffAt(b.n) == 0) {
			return true // no record has a cold-tail entry
		}
		if len(b.coldOffBytes()) < (b.n+1)*4 {
			return false
		}
		tail, err := b.codec.Decompress(nil, b.coldCompBytes())
		if err != nil {
			return false
		}
		out := make([]byte, 0, len(tail)+len(tail)/8)
		offs := make([]byte, 0, len(b.coldOffBytes()))
		offs = binary.LittleEndian.AppendUint32(offs, 0)
		for k := range b.n {
			lo, hi := b.coldOffAt(k), b.coldOffAt(k+1)
			if lo > hi || hi > len(tail) {
				return false
			}
			cold := tail[lo:hi]
			for len(cold) > 0 {
				id, m := binary.Uvarint(cold)
				if m <= 0 || id > math.MaxUint32 {
					return false
				}
				cold = cold[m:]
				nl, ok := wire.NodeLen(cold)
				if !ok || nl > len(cold) {
					return false
				}
				nid, ok := mapID(uint32(id))
				if !ok {
					return false
				}
				out = binary.AppendUvarint(out, uint64(nid))
				out = append(out, cold[:nl]...)
				cold = cold[nl:]
			}
			offs = binary.LittleEndian.AppendUint32(offs, uint32(len(out)))
		}
		b.setBytes(&b.coldCompS, b.codec.Compress(nil, out))
		b.setBytes(&b.coldOffS, offs)
		return true
	}
	for _, b := range cs.blocks {
		if !rekey(b) {
			return false
		}
	}
	for _, g := range cs.groups {
		for _, gb := range g.blocks {
			if gb != nil && !rekey(gb.blk) {
				return false
			}
		}
	}
	return true
}

// globalRemapsAgree reports whether the cold-tail name sections of inline sources can be carried as
// one: the merged payload names each stored id once and reads every block through that one
// translation, so a stored id must name the same attribute in every source, and an attribute must have
// the same stored id in every source (a reader looks a name up by its one stored id).
func globalRemapsAgree(c *Collection, srcs []*colMergeSource) bool {
	toName := map[uint32]string{}
	toStored := map[string]uint32{}
	check := func(b *columnarBlock) bool {
		if b == nil || b.remap == nil {
			return true
		}
		for stored, cur := range b.remap.toCurrent {
			nm, ok := c.intern.Name(cur)
			if !ok {
				return false
			}
			f := strings.ToLower(nm)
			if have, seen := toName[stored]; seen && have != nm {
				return false
			}
			if have, seen := toStored[f]; seen && have != stored {
				return false
			}
			toName[stored], toStored[f] = nm, stored
		}
		return true
	}
	for _, src := range srcs {
		for _, b := range src.cs.blocks {
			if !check(b) {
				return false
			}
		}
		for _, g := range src.cs.groups {
			for _, gb := range g.blocks {
				if gb != nil && !check(gb.blk) {
					return false
				}
			}
		}
	}
	return true
}

// colMergeSealClean reports whether copying the sources' bytes is what re-encoding them under the
// current sealing policy would write: the store is certified clean under that policy, or a migration
// toward it has verified every source.
func (c *Collection) colMergeSealClean(sh *shard, run []*segment, sealCap sealRewriteStamp) bool {
	if !sealCap.ok {
		return false
	}
	if c.sealMarkerCertifies(sealCap.stamp) {
		return true
	}
	prog := c.loadSealProgress()
	if prog == nil || prog.Stamp != sealCap.stamp {
		return false
	}
	verified := make(map[string]bool, len(prog.Verified))
	for _, n := range prog.Verified {
		verified[n] = true
	}
	for _, s := range run {
		if name := c.sealProgNameIn(sh, s); name == "" || !verified[name] {
			return false
		}
	}
	return true
}

// isPrefix reports whether p is a prefix of s, name for name.
func isPrefix(p, s []string) bool {
	return len(p) <= len(s) && slices.Equal(p, s[:len(p)])
}

// ctInheritAll gives s, a merge holding exactly the records of srcs, their combined CurrentTime state:
// it names CurrentTime if any source does, and is proven clean when every source is. Called before s is
// visible.
func (s *segment) ctInheritAll(srcs []*segment) {
	for _, src := range srcs {
		if src.ct.defines.Load() {
			s.ct.defines.Store(true)
			return
		}
	}
	for _, src := range srcs {
		if !src.ctProven(src.used) {
			return
		}
	}
	s.ctAdvance(s.used)
}
