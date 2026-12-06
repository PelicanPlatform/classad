package collections

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"sort"
)

// Serialization of a sealed segment's columnar accelerator (schema + block streams + the
// arena-offset map), so it can be persisted beside the segment's index sidecar and rebuilt on
// reopen instead of re-transcoding the whole segment. The layout (field offsets, hot/cold
// partition) is recomputed from the persisted (schema, hot set, n) via layoutSchema /
// layoutColumnar -- the same helpers the encoder uses -- so a decoded block is identical to a
// freshly built one. Only the payloads and offsets are stored.
//
// The marshaled block is framed with a magic/version/upto/CRC header before it goes into the
// sidecar's columnar section, so a reload rejects a truncated, bit-rotted, or stale section (one
// built from a different segment byte length) and rebuilds instead of trusting corrupt bytes --
// the same "derived state, any doubt rebuilds" contract the attribute-index sidecar follows.
const (
	colSectionMagic = 0x434f4c58 // "COLX"
	// colSectionVersion history. v1 stored exactly one block covering the whole segment; v2 stores a
	// LIST of row-group blocks (see colGroupRows); v3 compresses the block's regions with the
	// dictionary-less base codec instead of the segment's dictionary codec (see
	// Collection.regionCodec). An older section is rejected by readColSection like any other section
	// that cannot be trusted, so the segment rebuilds its accelerator under the current rules --
	// derived state, so no migration is needed. v3 in particular MUST be a version bump rather than
	// a silent change: a v2 section's regions were compressed with a trained dictionary, so decoding
	// them with the base codec would fail or, worse, be attempted against whatever dictionary the
	// segment currently carries. v4 adds each block's per-field numeric zones.
	//
	// The zones are persisted rather than recomputed on reload because computing them costs a full
	// pass over every column -- exactly the work they exist to skip -- so a reopened table would lose
	// block pruning until something rebuilt its blocks. A missing zone is SAFE (mayMatch never rules
	// a block out without one), so this is a performance property, which is precisely the kind that
	// disappears quietly.
	//
	// v5 is one layout bump carrying two changes, because a sidecar bump forces every deployed table to
	// rebuild its accelerator and doing that twice for two halves of the same idea is wasteful. First, the
	// single uncompressed region splits in two: the per-record escape/bool bitsets, and the hot numerics
	// COLUMNAR rather than row-major. Second, a low-cardinality string field is stored as a dictionary
	// plus a columnar code column instead of a positional per-record region.
	//
	// Neither can be read as v4 and both would produce plausible values rather than an error if
	// misinterpreted, so this must be a version bump. As with every bump here the section is derived
	// state: an old one is rejected and the segment rebuilds under the current rules.
	//
	// v6 appends the GROUP SCHEMAS and their per-block selections. A v5 reader would stop at the
	// arena-offset map and silently produce a segment with no groups -- correct answers, but every
	// group column read the slow way -- so this is a bump rather than an optional trailer. It also
	// adds each block's per-field escape classes, which tell a MISSING escape from an EXCEPTIONAL
	// one without a cold-tail lookup (see colescclass.go). Both ride the same bump deliberately: a
	// section bump forces every deployed table to rebuild its accelerator, and doing that twice for
	// two changes that land together is waste.
	colSectionVersion = 7
	colSectionHdr     = 4 + 2 + 4 + 4 // magic u32 | version u16 | upto u32 | crc u32
)

// The AUTHORITATIVE copy of the same structure -- a columnarized segment's in-segment payload record
// (see colnative.go) -- is versioned separately, because the two copies follow opposite rules. The
// sidecar section is derived: a version it does not know is rejected and rebuilt. The payload is the
// only copy of every value its records were written without, so nothing can rebuild it, and a version
// this build does not know must be refused loudly rather than read as damage.
//
// A payload is
//
//	magic u32 | version u32 | body
//
// where body is appendColSegment's output. The header is 8 bytes so a body keeps the alignment it had
// relative to the record before the header existed.
//
// Payloads written before the header existed are body alone, and are read as version 0 permanently:
// every segment columnarized before this format change holds one, and its values exist nowhere else.
// They are told apart by the first four bytes. A body begins with its schema's field count as a
// little-endian u32, which readAdSchema caps at adSchemaMaxFields (1<<20), so a readable legacy
// payload's fourth byte is always zero. The magic's fourth byte is 'N'. Even an unreadable legacy
// payload cannot collide: matching would need 0x4e4c4f43 (~1.3e9) fields of at least 10 bytes each,
// and a record's payload length is a u32.
//
// The magic was also chosen for what an OLDER build does with a versioned payload: it reads the magic
// as a field count above adSchemaMaxFields and rejects the payload at its first field, rather than
// misreading it as a plausible schema.
const (
	colPayloadMagic = 0x4e4c4f43 // "COLN" on disk (little-endian)
	// colPayloadVersion history. 0: no header (legacy). 1: the header; the body is byte-identical to
	// version 0's. 2 (colPayloadVersionRemDict): version 1's body with a remnant-dictionary section
	// after the group section (see colremdict.go). A change to anything the body holds -- the schema,
	// a block, the group section -- bumps the version and teaches unmarshalColPayload the new layout,
	// keeping the old ones readable.
	//
	// 3 (colPayloadVersionLists): version 2's body, its dictionary section always present (possibly every
	// block empty), then the list section (collistmove.go), whose columns hold lists no record does.
	//
	// 4 (colPayloadVersionRaw): version 3's body. The segment's records may be stored raw (rawFlag), which
	// an older build would read as damage; the version is there only to make that build refuse the
	// segment instead.
	//
	// 5 (colPayloadVersionSortedMeta): version 4's body, then a flags word (colPayloadFlagRaw,
	// colPayloadFlagHeldBitmaps) after the list section, then whatever sections the flags announce. Every block's zone and string-dictionary records are sorted by field index, so a
	// reader binary-searches them where they lie instead of decoding and sorting a copy per block (see
	// colblockmeta.go). Whether the records may be raw, which version 4 said by being version 4, is the
	// flag.
	//
	// Up to version 4 a payload was written as the OLDEST version that could hold it, so a segment that
	// needed nothing newer stayed readable by an older build. Version 5 ends that: every payload is now
	// written as version 5, because only it promises the order, and a build that predates version 5
	// refuses every segment columnarized from here on. Versions 0-4 stay readable; each of their blocks
	// checks its own order on its first lookup.
	//
	// colPayloadVersion is also the layout of the sidecar section's body, which never holds the sections
	// a later version adds.
	colPayloadVersion           = 1
	colPayloadVersionRemDict    = 2
	colPayloadVersionLists      = 3
	colPayloadVersionRaw        = 4
	colPayloadVersionSortedMeta = 5
	colPayloadMaxVersion        = colPayloadVersionSortedMeta // the newest version this build reads
	colPayloadHdr               = 4 + 4                       // magic u32 | version u32
)

// The flags of a version 5 payload's flags word.
//
// colPayloadFlagRaw says the segment's records may be stored raw (rawFlag).
//
// colPayloadFlagHeldBitmaps says the payload carries a held section after the flags word: per schema
// field, a roaring bitmap of the records keeping it in their remnants (see colheld.go). A build that
// predates it refuses the payload with ErrUnsupportedColumnarVersion, as it refuses any flag it does
// not know -- a one-way upgrade, with no version bump. Such a build could not have misread the payload
// anyway, since it would take the section for the trailers that follow, so refusing costs nothing a
// version bump would not.
const (
	colPayloadFlagRaw         = 1
	colPayloadFlagHeldBitmaps = 2
)

// colPayloadKnownFlags is every flag this build reads. A variable only so a test can play an older
// build, which knows fewer.
var colPayloadKnownFlags uint32 = colPayloadFlagRaw | colPayloadFlagHeldBitmaps

// adSchemaMaxFields bounds a stored schema's field count. readAdSchema rejects anything larger, which
// is also what keeps a legacy payload's first four bytes clear of colPayloadMagic.
const adSchemaMaxFields = 1 << 20

// ErrUnsupportedColumnarVersion is returned (wrapped, naming the segment) by Open when a columnarized
// segment's payload carries a format version this build cannot read -- a payload written by a newer
// build. The payload is the only copy of the values its records were written without, so the
// collection is refused rather than opened with those records missing; open it with a build that
// reads that version. Fsck reports such a segment (FsckSegment.ColumnarUnsupported) and Repair leaves
// it alone.
var ErrUnsupportedColumnarVersion = errors.New("collections: columnar payload format version is not one this build reads")

// errColPayloadMalformed is a payload that carries the version header but not a parseable body or
// header. It is damage, not an unknown version: no writer produces it.
var errColPayloadMalformed = errors.New("collections: columnar payload is malformed")

// marshalColPayload serializes cs as an in-segment columnar payload: the version header, then the
// body. Returns nil for a colSegment carrying no schema, as marshalColSegment does.
func marshalColPayload(cs *colSegment, nameOf func(uint32) (string, bool)) []byte {
	hdr := make([]byte, 0, colPayloadHdr)
	hdr = appendU32(hdr, colPayloadMagic)
	v := payloadVersionFor(cs)
	hdr = appendU32(hdr, v)
	return appendColSegmentAs(hdr, cs, nameOf, v)
}

// payloadVersionFor is the version a new payload for cs is written as: always
// colPayloadVersionSortedMeta, the only one that promises sorted block metadata. It used to be the oldest
// version that could hold cs; see the colPayloadVersion history for why that ended.
func payloadVersionFor(*colSegment) uint32 {
	return colPayloadVersionSortedMeta
}

// colPayloadAdmitsRaw reports whether a payload says its segment's records may be stored raw, so the
// segment it is written into may hold them: version 4 by being version 4, version 5 by its raw flag.
// A build that cannot read raw records refuses both.
func colPayloadAdmitsRaw(blob []byte) bool {
	body, v, err := splitColPayload(blob)
	switch {
	case err != nil:
		return false
	case v == colPayloadVersionRaw:
		return true
	case v < colPayloadVersionSortedMeta:
		return false
	}
	flags, ok := colPayloadFlags(body)
	return ok && flags&colPayloadFlagRaw != 0
}

// colPayloadFlags reads a version 5 body's flags word. It sits after the variable-length sections, so
// this parses the body, with a name table of its own; ok is false for a body that does not parse.
func colPayloadFlags(body []byte) (flags uint32, ok bool) {
	var unknown uint32
	cs := unmarshalColSegmentFlags(body, identityCodec{}, fsckInterner(), colPayloadVersionSortedMeta, &unknown)
	switch {
	case unknown != 0:
		return unknown, true
	case cs == nil:
		return 0, false
	case cs.rawRecords:
		return colPayloadFlagRaw, true
	}
	return 0, true
}

// splitColPayload reads a payload's header, returning its body and version. A payload without the
// header is version 0 and is its own body. A header naming a version this build does not read returns
// ErrUnsupportedColumnarVersion with that version; a header too short to hold one returns
// errColPayloadMalformed.
func splitColPayload(blob []byte) (body []byte, version uint32, err error) {
	if len(blob) < 4 || binary.LittleEndian.Uint32(blob) != colPayloadMagic {
		return blob, 0, nil
	}
	if len(blob) < colPayloadHdr {
		return nil, 0, errColPayloadMalformed
	}
	version = binary.LittleEndian.Uint32(blob[4:])
	// 0 under a header is not legacy -- legacy has no header -- and no writer emits it. It is refused
	// with the unknown versions rather than marked damaged: a header this build did not write is not
	// evidence of corruption, and refusing costs an error where damage would cost the rows.
	if version == 0 || version > colPayloadMaxVersion {
		return nil, version, fmt.Errorf("%w: version %d, this build reads 0-%d",
			ErrUnsupportedColumnarVersion, version, colPayloadMaxVersion)
	}
	return blob[colPayloadHdr:], version, nil
}

// unmarshalColPayload parses an in-segment columnar payload of any version this build reads. The
// error is ErrUnsupportedColumnarVersion (wrapped) for a version it does not, and
// errColPayloadMalformed for bytes that do not parse. The returned segment aliases blob, as
// unmarshalColSegment's does.
func unmarshalColPayload(blob []byte, codec Codec, internName func(string) uint32) (*colSegment, error) {
	body, version, err := splitColPayload(blob)
	if err != nil {
		return nil, err
	}
	// Versions 0 and 1 share one body layout; version 2 adds the remnant-dictionary section, which it
	// must then carry, and version 3 the list section after it.
	var unknown uint32
	cs := unmarshalColSegmentFlags(body, codec, internName, version, &unknown)
	if unknown != 0 {
		// The payload verified, so a flag this build does not know was written by a newer build: refused
		// like a version it does not read, not taken for damage.
		return nil, fmt.Errorf("%w: version %d payload carries flags %#x, this build knows %#x",
			ErrUnsupportedColumnarVersion, version, unknown, colPayloadKnownFlags)
	}
	if cs == nil {
		return nil, errColPayloadMalformed
	}
	return cs, nil
}

// wrapColSection frames a marshaled columnar block for the sidecar. upto is the segment byte
// length the block was built from.
func wrapColSection(body []byte, upto int) []byte {
	b := make([]byte, 0, colSectionHdr+len(body))
	b = appendU32(b, colSectionMagic)
	b = appendU16(b, colSectionVersion)
	b = appendU32(b, uint32(upto))
	b = appendU32(b, crc32.ChecksumIEEE(body))
	return append(b, body...)
}

// readColSection validates a framed columnar section against the segment's current byte length and
// the body CRC, returning the inner marshaled block bytes, or nil if the section is
// absent/short/wrong-version/stale/corrupt (the caller then row-scans and rebuilds).
func readColSection(data []byte, upto int) []byte {
	if len(data) < colSectionHdr ||
		binary.LittleEndian.Uint32(data[0:]) != colSectionMagic ||
		binary.LittleEndian.Uint16(data[4:]) != colSectionVersion ||
		int(binary.LittleEndian.Uint32(data[6:])) != upto {
		return nil
	}
	body := data[colSectionHdr:]
	if binary.LittleEndian.Uint32(data[10:]) != crc32.ChecksumIEEE(body) {
		return nil
	}
	return body
}

// readColSectionSchemaOnly validates a framed section WITHOUT checking its version, returning the body so a
// caller can recover just the leading schema from a section whose BLOCK format it cannot read.
//
// The version check exists because block payloads change; the schema prefix has not. Rejecting the whole
// section on a version bump therefore threw away a schema that was still perfectly readable -- and since the
// derived schema is only recovered from a loaded section, that turned every format bump into "the columnar
// accelerator is off" rather than "the blocks rebuild". Magic, extent and CRC are still checked, so this
// never decodes bytes that are not a section this store wrote.
func readColSectionSchemaOnly(data []byte, upto int) []byte {
	if len(data) < colSectionHdr ||
		binary.LittleEndian.Uint32(data[0:]) != colSectionMagic ||
		int(binary.LittleEndian.Uint32(data[6:])) != upto {
		return nil
	}
	body := data[colSectionHdr:]
	if binary.LittleEndian.Uint32(data[10:]) != crc32.ChecksumIEEE(body) {
		return nil
	}
	return body
}

// unmarshalColSchemaOnly decodes just the schema and hot set from a section body, ignoring everything after.
// Returns nil on anything unexpected, so an older layout that happens to differ recovers nothing rather than
// something wrong.
func unmarshalColSchemaOnly(data []byte, internName func(string) uint32) (*adSchema, []int) {
	c := &cursor{b: data}
	s := readAdSchema(c, internName)
	if s == nil {
		return nil, nil
	}
	if nc := int(c.u32()); nc > 0 {
		if nc > 1<<20 {
			return nil, nil
		}
		for i := 0; i < nc; i++ {
			c.u32()
			c.bytes()
		}
	}
	if c.err != nil {
		return nil, nil
	}
	hn := int(c.u32())
	if hn < 0 || hn > len(s.fields) || c.err != nil {
		return nil, nil
	}
	hot := make([]int, hn)
	for i := range hot {
		hot[i] = int(c.u32())
	}
	if c.err != nil {
		return nil, nil
	}
	return s, hot
}

// marshalAdSchema writes a schema's fields as (name, kind, width, unsigned); the layout is
// re-derived on read, not stored. Fields are keyed by NAME, not by their runtime intern id: a
// persistent collection's global intern ids are assigned in first-seen order and differ across
// reopen, so a stored id would resolve to the wrong attribute on the next Open. nameOf resolves a
// field's current id to its name (c.intern.Name); readAdSchema re-resolves the name to whatever id
// the reopened table assigns.
func marshalAdSchema(dst []byte, s *adSchema, nameOf func(uint32) (string, bool)) []byte {
	dst = appendU32(dst, uint32(len(s.fields)))
	for _, f := range s.fields {
		name, _ := nameOf(f.id) // "" only if the id is unknown, which cannot happen for a schema field
		dst = appendBytes(dst, []byte(name))
		dst = appendU16(dst, uint16(f.kind))
		dst = appendU16(dst, uint16(f.width))
		u := uint16(0)
		if f.unsigned {
			u = 1
		}
		dst = appendU16(dst, u)
	}
	return dst
}

// readAdSchema reads a name-keyed schema and re-binds each field to the current intern id via
// internName (c.intern.Intern). Names are collected before any interning so a torn/corrupt read
// (c.err) is rejected without polluting the intern table with junk names.
//
// The STORED ORDER is the layout, so it is kept exactly (layoutStoredSchema) rather than re-derived
// from the ids this process happened to assign. Only the ids are rebound; where each field sits in
// the record is what the writer decided.
func readAdSchema(c *cursor, internName func(string) uint32) *adSchema {
	n := int(c.u32())
	if n < 0 || n > adSchemaMaxFields || !c.need(0) {
		return nil
	}
	type raw struct {
		name     string
		kind     adKind
		width    int
		unsigned bool
	}
	raws := make([]raw, 0, n)
	for i := 0; i < n; i++ {
		name := string(c.bytes())
		raws = append(raws, raw{name, adKind(c.u16()), int(c.u16()), c.u16() != 0})
	}
	if c.err != nil {
		return nil
	}
	fields := make([]adField, n)
	for i, r := range raws {
		fields[i] = adField{id: internName(r.name), kind: r.kind, width: r.width, unsigned: r.unsigned}
	}
	return layoutStoredSchema(fields)
}

// marshalColSegment serializes cs: the schema and hot set ONCE (every row group in a segment shares
// them, so storing them per group would multiply a ~kB blob by the group count), then each block's
// record count, byte streams and per-record offsets, then offs -- the segment-wide record->arena map
// for MVCC visibility. Returns nil for a colSegment carrying no schema, which cannot be reloaded.
//
// This is the sidecar section's body. The in-segment payload is the same body behind a version
// header; see marshalColPayload.
func marshalColSegment(cs *colSegment, nameOf func(uint32) (string, bool)) []byte {
	return appendColSegment(nil, cs, nameOf)
}

// appendColSegment is marshalColSegment appending to dst. Returns nil (not dst) for a colSegment
// carrying no schema.
func appendColSegment(dst []byte, cs *colSegment, nameOf func(uint32) (string, bool)) []byte {
	return appendColSegmentAs(dst, cs, nameOf, colPayloadVersion)
}

// appendColSegmentAs is appendColSegment laying out a body of payload version v: from version 2 the
// remnant-dictionary section follows the group section, from version 3 the list section follows it, and
// from version 5 the flags word follows that. Only marshalColPayload passes more than 1: the sidecar
// section never describes a columnarized segment's records, so it never carries any of them.
func appendColSegmentAs(dst []byte, cs *colSegment, nameOf func(uint32) (string, bool), v uint32) []byte {
	sch := cs.schema()
	if sch == nil {
		return nil
	}
	hotNum := cs.hotNum()
	dst = marshalAdSchema(dst, sch, nameOf)
	// Cold-tail keys. A dictionary-keyed payload needs nothing here: the dictionary travels with the
	// segment and names them. A globally-keyed one does -- its ids are this process's and mean nothing
	// after a restart, which read as UNDEFINED for values that were present.
	if cs.dictKeyed {
		dst = appendU32(dst, 0)
	} else {
		// Keyed by the id as the tails store it, named through the block's own translation. A block
		// reloaded from disk carries no coldIDs, only the translation its section's names were read
		// into, and its ids are the writing process's: naming them through this process's table would
		// give the wrong names, and skipping them wrote no names at all.
		cold := map[uint32]string{}
		note := func(b *columnarBlock) {
			add := func(id uint32) {
				if _, ok := cold[id]; !ok {
					cold[id], _ = nameOf(b.remap.current(id))
				}
			}
			for id := range b.x().coldIDs {
				add(id)
			}
			if b.remap != nil {
				for id := range b.remap.toCurrent {
					add(id)
				}
			}
		}
		for _, b := range cs.blocks {
			note(b)
		}
		for _, g := range cs.groups {
			for _, gb := range g.blocks {
				if gb != nil && gb.blk != nil {
					note(gb.blk)
				}
			}
		}
		ids := make([]uint32, 0, len(cold))
		for id := range cold {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		dst = appendU32(dst, uint32(len(ids)))
		for _, id := range ids {
			dst = appendU32(dst, id)
			dst = appendBytes(dst, []byte(cold[id]))
		}
	}
	dst = appendU32(dst, uint32(len(hotNum)))
	for _, i := range hotNum {
		dst = appendU32(dst, uint32(i))
	}
	dst = appendU32(dst, uint32(len(cs.blocks)))
	for _, b := range cs.blocks {
		dst = appendColBlock(dst, b)
	}
	// offsB is already packed little-endian u32: write the count then the bytes verbatim,
	// byte-identical to the old element-by-element encoding.
	dst = appendU32(dst, uint32(len(cs.offsB)/4))
	dst = append(dst, cs.offsB...)
	// Group schemas and their selections, after the base blocks so a reader that has already
	// validated the base segment can reject a bad group section on its own.
	dst = appendU32(dst, uint32(len(cs.groups)))
	for _, g := range cs.groups {
		// The schema alone: a group's membership ids ARE its schema's field ids (see
		// deriveGroupSchemas), so storing them twice could only introduce a disagreement.
		dst = marshalAdSchema(dst, g.schema, nameOf)
		dst = appendU32(dst, uint32(len(g.blocks)))
		for _, gb := range g.blocks {
			dst = appendBytes(dst, gb.members)
			dst = appendU32(dst, uint32(len(gb.exceptions)))
			for _, e := range gb.exceptions {
				dst = appendU32(dst, e)
			}
			// rank is derived from members, so recomputing it on load is cheaper than storing
			// it and cannot disagree with the bitmap it indexes.
			if gb.blk == nil {
				dst = appendU32(dst, 0)
				continue
			}
			dst = appendU32(dst, 1)
			dst = appendColBlock(dst, gb.blk)
		}
	}
	if v >= colPayloadVersionRemDict {
		dst = appendRemDictSection(dst, cs.blocks)
	}
	if v >= colPayloadVersionLists {
		dst = appendListBodySection(dst, cs.blocks)
	}
	if v >= colPayloadVersionSortedMeta {
		flags := uint32(0)
		if cs.rawRecords {
			flags |= colPayloadFlagRaw
		}
		if cs.heldBitmaps {
			flags |= colPayloadFlagHeldBitmaps
		}
		dst = appendU32(dst, flags)
		// The held section, right after the flag that announces it and before the trailers, which a
		// reader finds by what follows the body.
		if cs.heldBitmaps {
			dst = appendHeldSection(dst, cs)
		}
	}
	// The remnant-name trailer goes last, after everything an older build parses (see
	// colRemnantTrailer). Only a columnarized segment's payload carries one.
	if cs.remnants != nil {
		dst = appendRemnantTrailer(dst, cs.remnants.names)
	}
	// The computed values come after it, for the same reason (see colComputedTrailer).
	if cs.hasComputed() {
		dst = appendComputedTrailer(dst, cs.blocks)
	}
	// Then the extension trailer, which a reader skips section by section (see colExtTrailer). Its list
	// section is the copy an older body carries; a version 3 body already holds the lists.
	if v < colPayloadVersionLists && cs.hasLists() {
		dst = appendExtTrailer(dst, cs)
	}
	return dst
}

// appendColBlock serializes one block's payload. Shared by the base blocks and the group blocks so
// the two cannot drift apart -- a group block is a columnarBlock, and any field added here has to
// reach both or a reloaded group column would be silently short.
func appendColBlock(dst []byte, b *columnarBlock) []byte {
	dst = appendU32(dst, uint32(b.n))
	dst = appendBytes(dst, b.bitsBytes())
	dst = appendBytes(dst, b.hotColBytes())
	dst = appendBytes(dst, b.coldNumCompBytes())
	dst = appendBytes(dst, b.strCompBytes())
	dst = appendBytes(dst, b.coldCompBytes())
	// The offsets are already packed little-endian u32 (b.strOffB/coldOffB): write the count then the
	// bytes verbatim, byte-identical to the old int-by-int encoding.
	dst = appendU32(dst, uint32(len(b.strOffBytes())/4))
	dst = append(dst, b.strOffBytes()...)
	dst = appendU32(dst, uint32(len(b.coldOffBytes())/4))
	dst = append(dst, b.coldOffBytes()...)
	// The zone and dictionary records in idx order: a block this build encoded, or one from a payload that
	// promises it, verbatim; one from an older payload that stored them out of order, sorted. Every payload
	// from colPayloadVersionSortedMeta on promises the order, and this is where that is kept.
	zones, dict := b.metaTables()
	dst = appendU32(dst, uint32(len(zones)/zoneEntrySize))
	dst = append(dst, zones...)
	// Per-field escape classes, then the exceptional-record lists of whatever fields are mixed, in idx
	// order (encodeEscExc) so the sidecar is reproducible.
	dst = appendBytes(dst, b.escClassBytes())
	dst = appendBytes(dst, b.escAbsentBytes())
	dst = appendU32(dst, uint32(b.escExcCount()))
	dst = append(dst, b.escExcBytes()...)
	// String dictionaries: the two compressed regions, then where each field lives in them.
	dst = appendBytes(dst, b.strDictCompBytes())
	dst = appendBytes(dst, b.strCodeCompBytes())
	dst = appendU32(dst, uint32(len(dict)/strDictEntrySize))
	dst = append(dst, dict...)
	return dst
}

// readColBlock reads one block payload written by appendColBlock, returning nil on malformed data.
// The byte streams ALIAS the cursor's buffer (see unmarshalColSegment's lifetime contract).
//
// v is the payload version of the body the block is read from, which says whether its zone and dictionary
// records are promised to be in idx order.
func readColBlock(c *cursor, s *adSchema, layout *colLayout, codec Codec, v uint32) *columnarBlock {
	n := int(c.u32())
	if n < 0 || c.err != nil {
		return nil
	}
	// Every block read through this cursor shares one store over its buffer: each stream is a span of it.
	if c.colStore == nil {
		c.colStore = newSharedStore(c.b)
	}
	b := &columnarBlock{id: colBlockSeq.Add(1), schema: s, codec: codec, n: n, layout: layout, store: c.colStore}
	// All alias data (the mmap): read-only, scanned in place. The hot numerics being columnar means a
	// whole column is one contiguous span OF THE MMAP, which is what a vector load needs.
	b.setBytes(&b.bitsS, c.bytes())
	b.setBytes(&b.hotColS, c.bytes())
	b.setBytes(&b.coldNumCompS, c.bytes())
	b.setBytes(&b.strCompS, c.bytes())
	b.setBytes(&b.coldCompS, c.bytes())
	b.setBytes(&b.strOffS, c.u32SliceBytes())
	b.setBytes(&b.coldOffS, c.u32SliceBytes())
	// The per-record offsets are cumulative. Ones that run backwards make a record's length negative,
	// which every reader would have to guard against; such a block is malformed.
	if !u32sAscending(b.strOffBytes()) || !u32sAscending(b.coldOffBytes()) {
		return nil
	}
	// The zone, exception and dictionary tables alias the cursor's buffer like the streams above: they
	// are validated here, not decoded (see colblockmeta.go).
	nf := len(s.fields)
	zones, ok := readBlockMeta(c, zoneEntrySize, nf, func(r []byte) bool {
		return int(binary.LittleEndian.Uint32(r)) < nf
	})
	if !ok {
		return nil
	}
	b.setBytes(&b.zoneS, zones)
	escClass := c.bytes()
	if len(escClass) != 0 && len(escClass) != nf {
		return nil // a class per field, or none at all
	}
	b.setBytes(&b.escClassS, escClass)
	escAbsent := c.bytes()
	if len(escAbsent) != 0 && len(escAbsent) != (nf+7)/8 {
		return nil
	}
	b.setBytes(&b.escAbsentS, escAbsent)
	escExc, ok := readEscExc(c, nf, n)
	if !ok {
		return nil
	}
	b.setBytes(&b.escExcS, escExc)
	b.setBytes(&b.strDictCompS, c.bytes())
	b.setBytes(&b.strCodeCompS, c.bytes())
	strDict, ok := readBlockMeta(c, strDictEntrySize, nf, func(r []byte) bool {
		w := binary.LittleEndian.Uint32(r[8:])
		return int(binary.LittleEndian.Uint32(r)) < nf && (w == 1 || w == 2)
	})
	if !ok {
		return nil
	}
	b.setBytes(&b.strDictS, strDict)
	// A payload from colPayloadVersionSortedMeta on promises idx order. Anything older -- including every
	// sidecar section, which is read as version colPayloadVersion -- is checked block by block on first
	// lookup (metaTables), since a writer before e88e4684 stored zones in map-iteration order.
	if v >= colPayloadVersionSortedMeta {
		b.markMetaSorted()
	}
	if c.err != nil {
		return nil
	}
	return b
}

// unmarshalColSegment reconstructs a colSegment from marshalColSegment's output -- a sidecar section
// body, or a payload body once unmarshalColPayload has read its header -- attaching the segment's
// codec (for later decompression). Returns nil on malformed data.
//
// ZERO-COPY: the block's byte streams (the two uncompressed regions + the three compressed cold streams)
// ALIAS data rather than being copied -- a hot column is then one contiguous span of the mmap, and the cold
// streams decompress lazily into the bounded block cache only when touched, so a reloaded block
// adds no per-segment stream heap. This is the same lifetime contract as the mmap'd attribute
// index (mmapSegIndex): both alias the segment's <seg>.idx mapping, which is released together on
// reap and re-published together when reindex swaps the sidecar. Callers must therefore keep data
// (the mapping, or a heap buffer in tests) alive for the block's lifetime.
func unmarshalColSegment(data []byte, codec Codec, internName func(string) uint32) *colSegment {
	return unmarshalColSegmentAs(data, codec, internName, colPayloadVersion)
}

// unmarshalColSegmentAs is unmarshalColSegment for a body of payload version v (see appendColSegmentAs).
func unmarshalColSegmentAs(data []byte, codec Codec, internName func(string) uint32, v uint32) *colSegment {
	var unknown uint32
	return unmarshalColSegmentFlags(data, codec, internName, v, &unknown)
}

// unmarshalColSegmentFlags is unmarshalColSegmentAs reporting, through unknown, the flags of a version 5
// flags word this build does not know. The segment is then nil: what such a flag means cannot be guessed.
func unmarshalColSegmentFlags(data []byte, codec Codec, internName func(string) uint32, v uint32, unknown *uint32) *colSegment {
	c := &cursor{b: data}
	s := readAdSchema(c, internName)
	if s == nil {
		return nil
	}
	// The cold-tail names, present only for a payload that is not dictionary-keyed.
	var remap *idRemap
	nc := int(c.u32())
	if nc < 0 || nc > 1<<20 || c.err != nil {
		return nil
	}
	if nc > 0 {
		r := &idRemap{toStored: make(map[uint32]uint32, nc), toCurrent: make(map[uint32]uint32, nc)}
		for i := 0; i < nc; i++ {
			stored := c.u32()
			name := string(c.bytes())
			if c.err != nil {
				return nil
			}
			if name != "" {
				cur := internName(name)
				r.toStored[cur] = stored
				r.toCurrent[stored] = cur
			}
		}
		remap = r
	}
	hn := int(c.u32())
	if hn < 0 || hn > len(s.fields) {
		return nil
	}
	hotNum := make([]int, hn)
	for i := range hotNum {
		hotNum[i] = int(c.u32())
	}
	nb := int(c.u32())
	if nb < 0 || !c.need(0) {
		return nil
	}
	// One layout shared by every base block of this segment (all share s and hotNum).
	baseLayout := resolveColLayout(s, hotNum)
	blocks := make([]*columnarBlock, 0, nb)
	total := 0
	for i := 0; i < nb; i++ {
		b := readColBlock(c, s, baseLayout, codec, v)
		if b == nil {
			return nil
		}
		blocks = append(blocks, b)
		total += b.n
	}
	offsB := c.u32SliceBytes()
	if c.err != nil {
		return nil
	}
	// The blocks' record counts must sum to the offs length, or a scan would map a record to the
	// wrong arena offset and read another record's MVCC seq -- a wrong answer rather than a slow
	// one. Reject instead, and let the segment rebuild.
	if total != len(offsB)/4 {
		return nil
	}
	if remap != nil {
		// A globally-keyed payload: hand every block the translation the section's names describe.
		for _, b := range blocks {
			b.remap = remap
		}
	}
	cs := &colSegment{blocks: blocks, offsB: offsB, dictKeyed: remap == nil}
	ng := int(c.u32())
	if c.err != nil || ng < 0 {
		return nil
	}
	for i := 0; i < ng; i++ {
		g := &colGroup{}
		if g.schema = readAdSchema(c, internName); g.schema == nil {
			return nil
		}
		for _, f := range g.schema.fields {
			g.ids = append(g.ids, f.id)
		}
		sort.Slice(g.ids, func(a, b int) bool { return g.ids[a] < g.ids[b] })
		// One layout shared by all of this group's blocks (groups have no hot tier).
		glayout := resolveColLayout(g.schema, nil)
		nbl := int(c.u32())
		if nbl != len(blocks) {
			// One selection per base block, or a membership bitmap would be indexed against
			// the wrong records. Reject and rebuild rather than read the wrong values.
			return nil
		}
		for j := 0; j < nbl; j++ {
			gb := &colGroupBlock{members: c.bytes()}
			ne := int(c.u32())
			if ne < 0 || !c.need(0) {
				return nil
			}
			for e := 0; e < ne; e++ {
				idx := c.u32()
				if int(idx) >= blocks[j].n {
					return nil
				}
				gb.exceptions = append(gb.exceptions, idx)
			}
			if len(gb.members) != (blocks[j].n+7)/8 {
				return nil
			}
			if c.u32() != 0 {
				if gb.blk = readColBlock(c, g.schema, glayout, codec, v); gb.blk == nil {
					return nil
				}
			}
			gb.buildRank(blocks[j].n)
			// The bitmap's population must equal the group block's record count, or a rank
			// would address past the block's end (or short of it) and read another record's
			// values -- silently, since both are well-formed columns.
			if pop := gb.population(); pop != gb.memberCount() {
				return nil
			}
			g.blocks = append(g.blocks, gb)
		}
		if remap != nil {
			// The group blocks' cold tails are keyed by the same writer's ids as the base blocks', and
			// the section's names cover both; without the translation a group value that escaped to the
			// tail is looked up by this process's id and reads as absent, or as another attribute.
			setGroupRemap(g.blocks, remap)
		}
		cs.groups = append(cs.groups, g)
	}
	if c.err != nil {
		return nil
	}
	// A version 2 payload's dictionary section. Required, not optional like the trailers below: the
	// records hold references only it resolves, so without it the payload cannot be read at all.
	if v >= colPayloadVersionRemDict && !readRemDictSection(c, cs) {
		return nil
	}
	// A version 3 payload's list section, required for the same reason.
	if v >= colPayloadVersionLists && !readListBodySection(c, cs, internName) {
		return nil
	}
	// Version 4 says by itself that the records may be raw; from version 5 the flags word says it.
	cs.rawRecords = v == colPayloadVersionRaw
	if v >= colPayloadVersionSortedMeta {
		flags := c.u32()
		if c.err != nil {
			return nil
		}
		if u := flags &^ colPayloadKnownFlags; u != 0 {
			*unknown = u
			return nil
		}
		cs.rawRecords = flags&colPayloadFlagRaw != 0
		if flags&colPayloadFlagHeldBitmaps != 0 && !readHeldSection(c, cs) {
			return nil
		}
	}
	// Anything after the group section is the remnant-name trailer or nothing: an older payload ends
	// exactly here. A malformed trailer drops only the trailer -- the segment then reads as one that
	// predates it, which is correct, only slower.
	cs.remnants = readPayloadTrailers(c.b[c.i:], cs, internName)
	return cs
}

// readPayloadTrailers decodes what follows the group section: an optional remnant-name trailer, then an
// optional computed-value trailer (colComputedTrailer), then an optional extension trailer
// (colExtTrailer), together occupying exactly rest. It attaches the
// computed values to cs and returns the remnant set. Anything that does not parse drops both, so the
// segment reads as one that predates them -- correct, only slower.
func readPayloadTrailers(rest []byte, cs *colSegment, internName func(string) uint32) *remnantSet {
	names, tail, hasNames := splitRemnantTrailer(rest)
	if len(tail) >= 4 && binary.LittleEndian.Uint32(tail) == colComputedTrailer {
		n, ok := readComputedTrailerPrefix(tail, cs, false)
		if !ok {
			return nil
		}
		tail = tail[n:]
	}
	// The extension trailer, last. Bytes here that are not one are damage, and drop every trailer.
	if len(tail) > 0 && !readExtTrailer(tail, cs, internName) {
		cs.dropTrailerState()
		return nil
	}
	if !hasNames {
		return nil
	}
	return remnantSetOf(names, internName)
}

// colRemnantTrailer marks the remnant-name trailer of a columnarized segment's payload: the magic,
// the name count, then each name as (u32 length, bytes). It lists every top-level attribute name the
// segment's records hold once the columns have taken theirs.
//
// WHY. A column reader resolving an attribute that is not a column of this segment cannot tell from
// the payload whether a record holds it: a columnarized record's remnant is not in the block. Asking
// the record is the per-record fallback. And the global intern table is no proxy for "some record has
// it" -- a persistent store's records carry names, which are not interned at Open, so after a restart
// an attribute that lives only in remnants (an expression, which never moves into a column) is missing
// from the table while every record holds it. With this list the absence is exact per segment: not a
// column and not listed means no record of this segment has the attribute.
//
// WHY A TRAILER and not a payload version. An older build parses the payload up to the end of the
// group section and ignores what follows, so it reads a payload with a trailer exactly as before, and
// a store written by this build still opens under the previous one. A version bump would have made it
// refuse the store. The magic keeps the trailer unambiguous: a payload without one ends at the group
// section, so the bytes there are either this magic or nothing.
const colRemnantTrailer = 0x4d4e4d52 // "RMNM" on disk (little-endian)

// remnantSet is a decoded remnant-name trailer: the names as written, and their intern ids.
type remnantSet struct {
	names []string
	ids   map[uint32]struct{}
}

// has reports whether some record of the segment holds attribute id outside the columns.
func (r *remnantSet) has(id uint32) bool {
	_, ok := r.ids[id]
	return ok
}

func appendRemnantTrailer(dst []byte, names []string) []byte {
	dst = appendU32(dst, colRemnantTrailer)
	dst = appendU32(dst, uint32(len(names)))
	for _, n := range names {
		dst = appendBytes(dst, []byte(n))
	}
	return dst
}

// splitRemnantTrailer parses a remnant-name trailer at the start of rest WITHOUT interning anything,
// returning its names and the bytes after it. With no trailer there, ok is false and tail is rest; with
// one that does not parse, ok is false and tail is nil, so nothing after it is trusted either.
func splitRemnantTrailer(rest []byte) (names []string, tail []byte, ok bool) {
	c := &cursor{b: rest}
	if len(rest) < 8 || c.u32() != colRemnantTrailer {
		return nil, rest, false
	}
	n := int(c.u32())
	if n < 0 || n > 1<<20 || c.err != nil {
		return nil, nil, false
	}
	names = make([]string, 0, n)
	for range n {
		names = append(names, string(c.bytes()))
	}
	if c.err != nil {
		return nil, nil, false
	}
	return names, rest[c.i:], true
}

// remnantSetOf interns a parsed remnant-name list.
func remnantSetOf(names []string, internName func(string) uint32) *remnantSet {
	n := len(names)
	r := &remnantSet{names: names, ids: make(map[uint32]struct{}, n)}
	for _, nm := range names {
		r.ids[internName(nm)] = struct{}{}
	}
	return r
}

// u32sAscending reports whether packed little-endian u32s never decrease.
func u32sAscending(p []byte) bool {
	for i := 4; i+4 <= len(p); i += 4 {
		if binary.LittleEndian.Uint32(p[i:]) < binary.LittleEndian.Uint32(p[i-4:]) {
			return false
		}
	}
	return true
}

// packU32s encodes a uint32 slice as packed little-endian bytes -- the form colSegment.offsB and a
// columnar block's offset arrays hold, so a reopen can alias the mmap instead of materializing ints.
func packU32s(vs []uint32) []byte {
	b := make([]byte, 0, len(vs)*4)
	for _, v := range vs {
		b = binary.LittleEndian.AppendUint32(b, v)
	}
	return b
}
