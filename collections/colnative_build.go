package collections

import (
	"slices"
	"sort"
	"strings"
	"sync/atomic"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections/wire"
)

// Building a columnarized segment.
//
// Modelled on the interning reseal, which already rewrites a sealed segment in place: a new file is
// built holding every record re-encoded, sized exactly to its contents, and swapped in under the
// shard lock with seq, key and time markers carried across so watch cursors stay valid. The only
// new part is what "re-encoded" means -- each record loses the attributes the schema covers, and
// one columnar record at the end gains them.
//
// A record's remnant is what the schema does NOT carry. That is deliberately the SAME split the
// columnar block already makes: the block's fixed slots and string region hold the schema'd values,
// its cold tail holds the rest. Today the cold tail duplicates the remnant; here the remnant IS the
// cold tail's content and the block stops carrying it.

// columnarizeSegment rewrites one sealed segment into columnar form and returns the replacement, or
// nil if it cannot be built (in which case the caller keeps the original -- this is an optimization,
// never a correctness dependency).
//
// The source must be sealed (immutable), so it is read without the shard lock; the returned segment
// is staged on disk and not yet part of the shard -- see columnarizeSealedSegment.
// plan is the delta disposition for src, computed by the caller because only the caller knows
// whether it already holds the shard lock -- planDeltasLocked reads shard state and must not
// acquire it itself. nil means "no delta records", which is every segment of a collection that
// never enabled them.
func (c *Collection) columnarizeSegment(sh *shard, src *segment, s *adSchema, hot []int, plan *deltaPlan) (*segment, []uint32, []uint32) {
	if src == nil || src.used == 0 || s == nil || len(s.fields) == 0 {
		return nil, nil, nil
	}
	// recol re-columnarizes a segment that ALREADY holds a columnar payload, to bring its group set
	// current after the committed groups changed (see refreshGroupSchemas). Its records are remnants,
	// so its full ads are reconstructed (remnant spliced with the existing columns) before being
	// re-split under the new group set. A colDamaged segment cannot be reconstructed -- its records
	// are short of every attribute the unreadable payload held -- so it is refused rather than rewritten
	// into ads missing half their content.
	recol := src.columnarized()
	if src.colDamaged.Load() || !verifyForRewrite(src) {
		return nil, nil, nil
	}
	// DELTA records do not belong in a columnarized segment, and this is where they leave.
	//
	// A delta holds the attributes one write CHANGED -- two or three of forty-five -- so giving it
	// a columnar row means a row whose schema fields are almost entirely absent. Measured over a
	// delta-shaped workload (TestColumnarDensityWithDeltas), 77% of the rows in a columnarized
	// segment were delta records and the sealed arena was 13% larger for them. They are also pure
	// garbage by this point: sealing collapses every open chain, so each one has been superseded
	// by the whole record the collapse wrote.
	//
	// Dropping is possible at all because the rewrite below carries forward exactly the records
	// these offsets name -- one excluded here is simply not in the new segment. Nothing points at
	// it: appendRawRecordFlags writes no chain link, and the key index is rebuilt over the new offsets.
	if plan != nil && plan.unresolved {
		// A delta that has to survive but whose chain will not resolve. There is nothing to write
		// in its place, so leave the segment alone: an uncolumnarized segment costs an
		// accelerator, a wrong one costs attributes. Counted (colDeltaUnresolved).
		return nil, nil, nil
	}
	skipDelta := plan.skipper()

	// A segment holding delta records is fed through the WIRES path rather than read straight from
	// the arena, because a materialized delta's content is not in the arena -- it is the merge of a
	// chain. The path already exists for re-columnarization and treats both identically; sharing it
	// keeps one record walk rather than two that must agree.
	fromWires := recol || !plan.empty()
	var recolOffs []uint32
	var recolFulls [][]byte
	if fromWires {
		var ok bool
		recolOffs, recolFulls, ok = c.reconstructFullRecords(src, skipDelta, plan)
		if !ok || len(recolOffs) == 0 {
			return nil, nil, nil
		}
	}

	d := src.dict.Load()

	// Whether the schema carries an attribute, by whichever key the record uses. Built once:
	// resolving a name through the intern table per attribute per record would dominate.
	byName := make(map[string]struct{}, len(s.fields))
	for _, f := range s.fields {
		if n, ok := c.intern.Name(f.id); ok {
			byName[strings.ToLower(n)] = struct{}{}
		}
	}
	// Everything the block can store moves into it, whether or not the segment is interned.
	//
	// This was restricted to interned segments while a cold tail could only be keyed durably by a
	// segment dictionary -- doing it without one lost 1125 of 3000 records after a restart, because
	// global intern ids are renumbered at every Open. A payload with no dictionary now carries a NAME
	// for each cold-tail id in its section, so both shapes survive a restart and the restriction is
	// gone. Removing that naming fails five tests, which is what keeps this honest.

	// The GROUP schemas take part too, and they have to: they are built into the same payload, and a
	// rewrite that left them out silently retired the group accelerator for every segment it touched
	// (measured: 0 of 9). Their attributes are not base schema fields, so without them the group
	// columns simply do not exist and every group attribute stays in the record.
	groups := c.groupsFor(s)

	// An attribute the sealing policy names never moves into a column, on either side of the split.
	//
	// The two halves read different forms of the same record: the block builder reads the record
	// canonicalized (recordToInternedDict), while the remnant pass below reads the stored bytes. For a
	// record written before the policy was widened (SetEncryptedAttrs) to cover an attribute, the
	// stored value is a literal in the clear, and asking storableInColumn of each form separately went
	// wrong both ways:
	//   - an interned segment's records are canonicalized by a decode that RE-SEALS the value, so the
	//     block left it out while the remnant pass stripped the clear literal as "in the column" -- the
	//     attribute was in neither, and every record of the segment lost it from every read path;
	//   - an inline segment's records are canonicalized by a transcode that copies the value as stored,
	//     so the clear literal went into a freshly written column -- a new plaintext copy on disk of a
	//     value the policy says is secret, with every read still correct.
	// Deciding by NAME, the same way on both sides, keeps the value in the record exactly as written
	// and out of any column, until a migration seals it.
	//
	// The policy is read once, so a widen landing mid-build cannot split the two halves either.
	polHolder := c.encAttrs.Load()
	policy := c.encryptedAttrs()
	if colBuildPolicyHook != nil {
		colBuildPolicyHook(c)
	}
	sealedName := func(name string) bool {
		return classad.IsPrivateAttribute(name) || (policy != nil && foldedHas(policy, name))
	}
	// keyName resolves a record attribute key to its name: inline records carry it, an interned
	// record keys it by its segment dictionary's id, and a canonicalized one by the global intern id.
	keyName := func(id uint32, name string, global bool) string {
		if name != "" {
			return name
		}
		if !global && d != nil {
			if nm := d.name(id); nm != nil {
				return string(nm)
			}
			return ""
		}
		nm, _ := c.intern.Name(id)
		return nm
	}
	// A record's group-owned attributes, captured while the block builder walks the records so the
	// remnant pass strips exactly what the columns took. groupSkipSet admits only WHOLE membership --
	// a record holding part of a group is not in that group's column, so its values must stay in the
	// record, which is where the exception path already looks for them.
	skips := make([]map[uint32]struct{}, 0, 512)
	// Each record's computed cells, captured the same way and for the same reason: the builder sees only
	// the literal half of the record, and an expression's value needs the whole of it (colcomputed.go).
	var cc *cellComputer
	if colComputeCells {
		cc = newCellComputer(c)
	}
	cellRows := make([][]computedCell, 0, 512)
	// Each record's list values and attribute ids, captured the same way, for the block's list columns
	// (collist.go). Released as each block seals.
	var listRows []listRow
	captureLists := colListColumns
	idHint := 64 // the previous record's attribute count, to size the next one's id list

	// The block sees only what the schema carries, and the remnant only what it does not. Without
	// that split the block's COLD TAIL would hold the non-schema attributes -- which is precisely
	// what the remnant holds -- and every such attribute would be stored twice again, which is the
	// duplication this format exists to remove. What legitimately stays in the block's cold tail is
	// a SCHEMA field whose value did not fit its slot.
	toInterned := func(dst, w []byte) ([]byte, bool) {
		iw, ok := c.recordToInternedDict(d, dst, w)
		if !ok {
			return nil, false
		}
		skip := groupSkipSet(groups, iw)
		skips = append(skips, skip)
		cellRows = append(cellRows, cc.cells(iw, s))
		if captureLists {
			r := captureListRow(iw, idHint)
			idHint = len(r.ids)
			listRows = append(listRows, r)
		}
		// EVERYTHING the block can store, not just the schema's fields. An attribute the schema does
		// not carry lands in the block's COLD TAIL, which is one compressed region per ROW GROUP -- and
		// that is the whole point of moving it: those attributes are the majority of a segment, and a
		// record's own bytes cannot see the record before them. Measured on real OSPool ads, the same
		// leftover bytes cost 17.7% of what per-record compression needs at a 128 KiB row group.
		//
		// Group-owned attributes come along too, so the builder can put them in their group's column;
		// it leaves those out of the base cold tail itself (groupSkipSet), so nothing is stored twice.
		only, ok := keepAttrs(iw, func(id uint32, name string, node []byte) bool {
			return storableInColumn(node) && !sealedName(keyName(id, name, true))
		})
		return only, ok
	}

	// Pass 1: build the columnar blocks over the segment's records, exactly as the accelerator
	// does today. This also yields the per-record arena offsets the reader maps back through. When
	// re-columnarizing, the records are fed as reconstructed full ads rather than decompressed from
	// the arena (their arena bytes are only the remnant); colBuild processes both identically.
	var blocks []*columnarBlock
	var gblocks [][]*colGroupBlock
	var offs []uint32
	// The computed cells go into the blocks as each is sealed. cellRows is appended by toInterned, once per
	// record the build keeps, so position i in it is the build's record i; a record toInterned refused
	// would misalign the two, which the length check below refuses the whole build for.
	cellsFor := func(lo, hi int) [][]computedCell {
		if cc == nil || lo < 0 || hi > len(cellRows) || lo > hi {
			return nil
		}
		return cellRows[lo:hi]
	}
	// A block's list columns are built as it seals, from the rows captured for its records, which are then
	// dropped. A field the sealing policy names is never copied (see SEALED VALUES in collist.go).
	listName := func(id uint32) (string, bool) {
		nm, ok := c.intern.Name(id)
		if !ok || c.shouldEncrypt(nm) {
			return "", false
		}
		return nm, true
	}
	var listsFor func(b *columnarBlock, lo, hi int)
	if captureLists {
		known := c.knownListFields()
		listsFor = func(b *columnarBlock, lo, hi int) {
			if lo < 0 || hi > len(listRows) || lo > hi {
				return
			}
			attachBlockLists(b, listRows[lo:hi], c.regionCodec(), listName, known)
			clear(listRows[lo:hi])
			for _, id := range b.x().listIDs {
				known[id] = struct{}{}
				c.listHint.Store(id, struct{}{})
			}
		}
	}
	if fromWires {
		blocks, gblocks, offs = buildColumnarFromWires(recolOffs, recolFulls,
			c.regionCodec(), s, hot, groups, c.colGrouping(), toInterned, c.segIDMapper(d), cellsFor, listsFor)
	} else {
		blocks, gblocks, offs = buildColumnarFromSegmentComputed(src.data, src.used, src.damaged(), src.codec,
			c.regionCodec(), s, hot, groups, c.colGrouping(), toInterned, c.segIDMapper(d), skipDelta, cellsFor, listsFor)
	}
	if len(blocks) == 0 || len(offs) == 0 {
		return nil, nil, nil
	}
	// Every data record handed to the build has to come out of it. The build passes over a record it
	// cannot read or canonicalize -- one that does not decompress, or one toInterned refuses, such as
	// an inline-keyed record in an interned segment -- and the rewrite below carries forward only the
	// records the build kept, so a record passed over would vanish from the table rather than fail to
	// read. Refuse instead: the original segment stays, and its records read as they did.
	fed := len(recolOffs)
	if !fromWires {
		fed = dataRecordCount(src, skipDelta)
	}
	if len(offs) != fed {
		return nil, nil, nil
	}
	if len(skips) != len(offs) || len(cellRows) != len(offs) || (captureLists && len(listRows) != len(offs)) {
		// The remnant pass indexes skips by record position, so the two passes must have seen the
		// same records in the same order. Refuse rather than strip by a misaligned index, which
		// would remove one record's attributes on the strength of another's membership. The computed
		// cells are indexed the same way, and misaligned they would give one record another's value.
		return nil, nil, nil
	}
	cs := &colSegment{blocks: blocks, offsB: packU32s(offs), dictKeyed: d != nil}
	// Re-key the pinned groups onto this segment's selections: the schema and members are shared, the
	// per-block bitmaps are not.
	for gi, g := range groups {
		sel := &colGroup{schema: g.schema, ids: g.ids}
		for bi := range blocks {
			// bi indexes blocks, but gblocks is NOT always the same length: a segment with no
			// encodable records still gets one synthetic block so the colSegment carries its
			// schema, and no group row is built beside it. A sealed segment of pure deltas is
			// exactly that shape -- every record skipped -- and indexing gblocks[bi] there
			// crashed a production maintenance pass seven times.
			//
			// Falling short leaves sel.blocks shorter than blocks, so the coverage test below
			// drops the group, which is the right answer: a segment with no encodable records
			// has no group coverage to record.
			if bi < len(gblocks) && gi < len(gblocks[bi]) {
				sel.blocks = append(sel.blocks, gblocks[bi][gi])
			}
		}
		if len(sel.blocks) == len(blocks) {
			cs.groups = append(cs.groups, sel)
		}
	}
	blob := marshalColPayload(cs, func(id uint32) (string, bool) { return c.intern.Name(id) })
	if blob == nil {
		return nil, nil, nil
	}

	// Pass 2: the remnants. Each record keeps only what the schema does not cover.
	type remnant struct {
		off  uint32
		body []byte
	}
	rems := make([]remnant, 0, len(offs))
	var buf []byte
	total := 0
	// When re-columnarizing, the arena holds only each record's remnant; its full ad was
	// reconstructed for pass 1 and is reused here so the new remnant is split from the same content.
	var fullByOff map[uint32][]byte
	if fromWires {
		fullByOff = make(map[uint32][]byte, len(recolOffs))
		for i, o := range recolOffs {
			fullByOff[o] = recolFulls[i]
		}
	}
	// Every top-level attribute name the remnants keep, for the payload's remnant-name trailer (see
	// colRemnantTrailer). Folded to one entry per name, since names compare case-insensitively.
	remNames := map[string]string{}
	remNamed := colWriteRemnantList
	for _, o := range offs {
		var raw []byte
		if fromWires {
			raw = fullByOff[o]
			if raw == nil {
				return nil, nil, nil
			}
		} else {
			body, codec := recBody(src.data, o, src.codec)
			r, err := codec.Decompress(buf[:0], body)
			if err != nil {
				return nil, nil, nil
			}
			buf = r
			raw = r
		}
		// What the columns could not take: expressions, and nothing else. An expression node carries
		// attribute references as ids in the RECORD's space, and the block's nodes are re-encoded into
		// the global one, so moving an expression rewrites which attribute it points at -- measured,
		// `RequestMemory = ProcId * 512 + 7` came back as `Slack * 512 + 7`. So a record is now usually
		// just a header and a key.
		body, ok := stripSchemaAttrs(raw, func(id uint32, name string, node []byte) bool {
			return storableInColumn(node) && !sealedName(keyName(id, name, false))
		})
		if !ok {
			return nil, nil, nil
		}
		if remNamed {
			wire.Ad(body).ForEachRaw(func(id uint32, name string, _ []byte) bool {
				if name == "" {
					// An interned record keys the attribute by the segment dictionary's id.
					var nm []byte
					if d != nil {
						nm = d.name(id)
					}
					if nm == nil {
						remNamed = false // cannot name it: write no list rather than an incomplete one
						return false
					}
					name = string(nm)
				}
				if f := strings.ToLower(name); remNames[f] == "" {
					remNames[f] = name
				}
				return true
			})
		}
		rems = append(rems, remnant{off: o, body: body})
	}
	// Which schema-field cells each record keeps, recorded in the payload so no reader has to learn it
	// by reading every remnant (colheld.go). Taken from the bodies before lists move out of them and the
	// remnant dictionary turns nodes into references, neither of which a walk can step over; both keep
	// every key, so the set is the one a reader expanding the stored remnant would find.
	heldBodies := make([][]byte, len(rems))
	for i := range rems {
		heldBodies[i] = rems[i].body
	}
	heldAdded := c.attachHeldSections(cs, heldBodies, d)
	// The list cells the list columns hold, moved out of the records (collistmove.go). After the name list
	// read the bodies -- a moved list keeps its key, so its name is listed either way -- and before the
	// remnant dictionary, which then sees each moved cell as the placeholder it now is.
	listsMoved := false
	if captureLists && c.writeListMoves() {
		bodies := make([][]byte, len(rems))
		for i := range rems {
			bodies[i] = rems[i].body
		}
		c.moveBlockLists(blocks, bodies, d, c.regionCodec())
		for i := range rems {
			rems[i].body = bodies[i]
		}
		listsMoved = cs.hasMovedLists()
	}
	// The repeated non-literal values, stored once per block and referenced in place (colremdict.go).
	// Built over the bodies exactly as they will be stored, after the name list read them, and before
	// they are compressed -- the references are what makes each one smaller.
	remDict := false
	if c.writeRemnantDict() {
		bodies := make([][]byte, len(rems))
		for i := range rems {
			bodies[i] = rems[i].body
		}
		attachRemnantDicts(blocks, bodies, c.regionCodec())
		for i := range rems {
			rems[i].body = bodies[i]
		}
		remDict = cs.hasRemnantDict()
	}
	remFlags := make([]uint32, len(rems))
	for i := range rems {
		enc, f := storeBody(src.codec, nil, rems[i].body, c.rawRemnants())
		rems[i].body, remFlags[i] = enc, f
		cs.rawRecords = cs.rawRecords || f != 0
		total += recordLen(len(recKey(src.data, rems[i].off)), len(enc))
	}
	if (remDict || listsMoved || cs.rawRecords || heldAdded) && !remNamed {
		// Re-marshaled so the payload carries the dictionaries, moved lists and held section, and the
		// flag raw remnants need, and the size below includes them.
		if blob = marshalColPayload(cs, func(id uint32) (string, bool) { return c.intern.Name(id) }); blob == nil {
			return nil, nil, nil
		}
	}
	if remNamed {
		names := make([]string, 0, len(remNames))
		for _, n := range remNames {
			names = append(names, n)
		}
		sort.Strings(names)
		cs.remnants = &remnantSet{names: names}
		// Re-marshaled so the size below includes the trailer.
		if blob = marshalColPayload(cs, func(id uint32) (string, bool) { return c.intern.Name(id) }); blob == nil {
			return nil, nil, nil
		}
	}
	total += recordLen(0, len(blob)) + recHeaderSize
	if b := segDictBlob(src); b != nil {
		total += recordLen(0, len(b))
	}
	// Room for the markers carried below. A delete marker is the only durable evidence that a
	// key went away, so a rewrite that dropped it would leave a resuming watcher unable to
	// learn of the delete at all.
	forEachCarriedMarker(src, func(_ uint64, body []byte) { total += recordLen(0, len(body)) })

	// Reading the policy once is not enough on its own: canonicalizing a record (recordToInternedDict)
	// and computing its cells consult the LIVE policy, and an interned record's canonical form re-seals
	// what the policy names. A widen landing during pass 1 therefore had the block leave a newly named
	// attribute out (its canonical node was sealed, so not storable) while the remnant pass, deciding by
	// the snapshot, stripped its clear literal as "in the column": the attribute was in neither, and
	// every record of the segment lost it on disk. Measured: the seal-time worker columnarizing a
	// segment sealed just before SetEncryptedAttrs dropped Salary from up to 90 records. Any change to
	// the set since the snapshot refuses the build; the segment stays in row form for a later pass.
	if c.encAttrs.Load() != polHolder {
		colBuildPolicyChanged.Add(1)
		return nil, nil, nil
	}
	// Staged under the prefix recovery ignores: until commitSegmentRewrite renames it, a crash
	// must leave the original segment as the one the directory names. An in-memory shard gets a
	// RAM arena instead and has nothing to stage against -- see shard.allocRewrite.
	dst := sh.allocRewrite(src.id, total, src.codec, mergeTmpPrefix)
	if dst == nil {
		return nil, nil, nil
	}
	// Records first, in order, carrying their original seq/superseded/key so nothing about
	// visibility, ordering or watch changes.
	newOffs := make([]uint32, 0, len(rems))
	srcOffs := make([]uint32, 0, len(rems))
	for i, r := range rems {
		srcOffs = append(srcOffs, r.off)
		// A materialized delta is no longer a delta: its record now holds the whole ad, so the
		// header flag must NOT come across or every reader would go hunting for a chain to merge.
		flags := srcHdrFlags(src.data, r.off)
		if plan != nil {
			if _, materialized := plan.full[r.off]; materialized {
				flags &^= deltaFlag
			}
		}
		// Mark it a remnant: its ad is being written without the attributes that move into the
		// payload, and recIsStripped is how every reader learns that from the record alone rather
		// than from the segment state, which is precisely what goes missing when this breaks.
		flags |= colFlag | remFlags[i]
		no, ok := dst.appendRawRecordFlags(src.data, r.off, r.body, flags)
		if !ok {
			dst.retire()
			dst.reapAndHook() //nolint:errcheck // best effort: the segment is already out of service, so a failed munmap or unlink leaks a file rather than corrupting one
			return nil, nil, nil
		}
		newOffs = append(newOffs, no)
	}
	// Markers come across verbatim, after the records. They are keyless and every scan skips
	// them, so their position does not matter; that they are here at all does.
	markersOK := true
	forEachCarriedMarker(src, func(seq uint64, body []byte) {
		if markersOK && !dst.appendMarkerBody(seq, body) {
			markersOK = false
		}
	})
	if !markersOK {
		dst.retire()
		dst.reapAndHook() //nolint:errcheck // best effort: the segment is already out of service, so a failed munmap or unlink leaks a file rather than corrupting one
		return nil, nil, nil
	}
	// An interned segment's records key their attributes by ids that only mean anything against
	// that segment's dictionary, and the remnants were copied verbatim -- so the dictionary has to
	// come with them. Without it the rewritten records are unreadable, which is the kind of failure
	// that shows up as every record mismatching rather than as an error.
	if d != nil {
		if dictBlob := segDictBlob(src); dictBlob != nil {
			if doff, ok := dst.appendDict(dictBlob); ok {
				dst.dict.Store(&segDictHandle{data: dst.data, base: doff + recKeyOff + 4, rec: doff})
			} else {
				dst.retire()
				dst.reapAndHook() //nolint:errcheck // best effort: the segment is already out of service, so a failed munmap or unlink leaks a file rather than corrupting one
				return nil, nil, nil
			}
		}
	}
	// The offsets moved, so the columnar payload must describe the NEW ones or a reader would map
	// a record to another record's columns.
	cs.offsB = packU32s(newOffs)
	blob = marshalColPayload(cs, func(id uint32) (string, bool) { return c.intern.Name(id) })
	if len(blob) == 0 {
		dst.retire()
		dst.reapAndHook() //nolint:errcheck // best effort: the segment is already out of service, so a failed munmap or unlink leaks a file rather than corrupting one
		return nil, nil, nil
	}
	if !dst.appendCol(blob) {
		dst.retire()
		dst.reapAndHook() //nolint:errcheck // best effort: the segment is already out of service, so a failed munmap or unlink leaks a file rather than corrupting one
		return nil, nil, nil
	}
	if err := dst.syncAll(); err != nil {
		dst.retire()
		dst.reapAndHook() //nolint:errcheck // best effort: the segment is already out of service, so a failed munmap or unlink leaks a file rather than corrupting one
		return nil, nil, nil
	}
	// The zone map is derived from the records, and the rewritten segment holds the same records
	// with the same values -- so it is carried over rather than recomputed. Dropping it would cost
	// the archive its segment pruning until the next reindex.
	dst.zones = src.zones
	// The payload was just written at the current version, so this cannot report an unsupported one;
	// any failure leaves dst unpublished, and the check below refuses it.
	perr := publishColNative(c, dst, 0, 0) // the payload was just appended; there is something to find
	// Attach dst's key index over its NEW offsets, from the same immutable bytes the deferred
	// reindex would use (buildKeyIndex over the whole segment; the dict/col records it also scans never
	// match a real key). Built here, before the swap, so columnarizeSealedSegment can PUBLISH it on dst
	// the instant dst becomes visible -- closing the window in which dst was reachable with keyIdx==nil,
	// where lookupSealed missed a record a scan could still see (put/del could not supersede it -> a
	// duplicate live version, and DeleteWhere never converged). dst is not yet visible, so storing it now
	// is safe; the publish/evict under the swap lock is what makes it authoritative.
	ki, kerr := parseKeyIndex(c.segKeyIndex(dst))
	if perr != nil || !dst.columnarized() || kerr != nil {
		dst.retire()
		dst.reapAndHook()    //nolint:errcheck // best effort: the segment is already out of service, so a failed munmap or unlink leaks a file rather than corrupting one
		return nil, nil, nil // the payload did not read back (or its key index would not parse): refuse
	}
	dst.keyIdx.Store(ki)
	return dst, srcOffs, newOffs
}

// dataRecordCount counts the records buildColumnarFromSegmentGrouped is handed from src: every record
// outside a damaged span that is not a marker and that skip does not exclude.
func dataRecordCount(src *segment, skip func(uint32) bool) int {
	n := 0
	dm := src.damaged()
	for off := 0; off < src.used; {
		o := uint32(off)
		if end, ok := dm.skip(o); ok {
			off = int(end)
			continue
		}
		total := recTotalLen(src.data, o)
		if total == 0 {
			break
		}
		if !recIsMarker(src.data, o) && (skip == nil || !skip(o)) {
			n++
		}
		off += int(total)
	}
	return n
}

// colWriteRemnantList is a test seam: false writes payloads without the remnant-name trailer, the
// shape every segment columnarized before it existed has, so a test can build the mixed store an
// upgraded table holds. Production leaves it true.
var colWriteRemnantList = true

// colComputeCells is a test seam: false columnarizes without computed values (colcomputed.go), the shape
// every segment columnarized before them has, so a test can compare the two over the same schema.
// Production leaves it true.
var colComputeCells = true

// reconstructFullRecords rebuilds every live data record of an already-columnarized segment into its
// FULL wire ad (remnant spliced with the segment's columnar values), in arena order, returning each
// record's arena offset alongside its ad. It is what lets a columnarized segment be re-columnarized
// under a new group set: the source records are remnants, so they must be made whole before being
// re-split. Reads immutable sealed bytes off the shard lock, like the rest of the build. ok=false on
// any reconstruction error, so the caller keeps the original segment rather than rewriting it into
// short ads.
func (c *Collection) reconstructFullRecords(src *segment, skip func(uint32) bool, plan *deltaPlan) ([]uint32, [][]byte, bool) {
	var offs []uint32
	var fulls [][]byte
	var buf []byte
	for off := 0; off < src.used; {
		o := uint32(off)
		if end, ok := src.damaged().skip(o); ok {
			off = int(end)
			continue
		}
		total := recTotalLen(src.data, o)
		if total == 0 {
			break
		}
		if !recIsMarker(src.data, o) && (skip == nil || !skip(o)) {
			// A delta the plan materialized contributes the MERGED ad, not its own fragment.
			if plan != nil {
				if m, ok := plan.full[o]; ok {
					offs = append(offs, o)
					fulls = append(fulls, m)
					off += int(total)
					continue
				}
			}
			full, err := c.recordWireIn(src, src.data, o, buf[:0])
			if err != nil {
				return nil, nil, false
			}
			offs = append(offs, o)
			fulls = append(fulls, append([]byte(nil), full...))
			buf = full[:0]
		}
		off += int(total)
	}
	return offs, fulls, true
}

// deltaPlan says what to do with each delta record in a segment being columnarized. A columnarized
// segment must hold none of them, so there are exactly two dispositions and no third:
//
//	drop        -- superseded at or below the retain floor. Garbage: nothing can read it.
//	materialize -- everything else. The whole ad the fragment resolves to, written in its place.
//
// There is no "keep it as a delta" case, and no "give up on the segment" case either. Refusing to
// columnarize a segment because it held a delta was self-defeating: the segment then KEEPS the
// delta, which is the state this exists to prevent.
type deltaPlan struct {
	// retain is the retain floor the plan was made against: every dropped delta was
	// superseded at or below it, so committing the plan raises the shard's gcFloor to it.
	retain uint64
	drop   map[uint32]struct{}
	full   map[uint32][]byte // materialized whole ad, by source offset
	// unresolved marks a segment holding a delta that must survive but whose chain would not
	// merge. Carried on the plan rather than returned separately so a caller cannot compute a
	// plan and forget to check it.
	unresolved bool
}

func (p *deltaPlan) empty() bool { return p == nil || (len(p.drop) == 0 && len(p.full) == 0) }

// skipper returns the predicate excluding dropped records from the build, or nil.
func (p *deltaPlan) skipper() func(uint32) bool {
	if p == nil || len(p.drop) == 0 {
		return nil
	}
	return func(o uint32) bool { _, ok := p.drop[o]; return ok }
}

// planDeltas surveys src and decides each delta's disposition, materializing the ones that have to
// survive. Reports false only when a delta that must survive CANNOT be materialized -- an
// unresolvable or damaged chain -- which is the one case where there is nothing to write and the
// segment is better left alone.
//
// A superseded delta inside a travel window is materialized AS OF ITS OWN COMMIT SEQUENCE, not as
// of now: an AS OF read landing on that version wants the ad as it stood then, which is the base
// plus the deltas up to and including this one.
// The CALLER must hold at least the shard read lock: this reads shard state (the retain floor)
// and materializeAt reads other segments' bytes. It does not take the lock itself, because
// columnarizeSegment's callers are split on whether they already hold it -- and taking a read lock
// while the same goroutine holds the write lock is a permanent self-deadlock, which is exactly
// what an earlier version of this did (TestTinyCacheColnativeUnchanged hung for 29 minutes).
func (c *Collection) planDeltasLocked(sh *shard, src *segment) *deltaPlan {
	retain := sh.retainFloorLocked()
	var plan *deltaPlan
	for off := 0; off < src.used; {
		o := uint32(off)
		if end, ok := src.damaged().skip(o); ok {
			off = int(end)
			continue
		}
		total := recTotalLen(src.data, o)
		if total == 0 {
			break
		}
		if !recIsMarker(src.data, o) && recIsDelta(src.data, o) {
			if plan == nil {
				plan = &deltaPlan{retain: retain, drop: map[uint32]struct{}{}, full: map[uint32][]byte{}}
			}
			sup := recSuperseded(src.data, o)
			if sup != seqMax && sup <= retain {
				plan.drop[o] = struct{}{}
			} else {
				// Live, or still inside the travel window. Both are resolvable, and both must
				// come out of here as whole ads.
				key := recKey(src.data, o)
				h := c.h.Hash(key)
				merged, _, ok := sh.materializeAt(c, key, h, recSeq(src.data, o), mWire|mStore, nil)
				if !ok {
					colDeltaUnresolved.Add(1)
					plan.unresolved = true
					return plan
				}
				plan.full[o] = append([]byte(nil), merged...)
			}
		}
		off += int(total)
	}
	if plan != nil {
		colDeltasDropped.Add(int64(len(plan.drop)))
		colDeltasMaterialized.Add(int64(len(plan.full)))
	}
	return plan
}

// What columnarization did about delta records. Dropped and materialized should account for every
// one it met; unresolved should stay at zero, and a non-zero count means a segment was left
// uncolumnarized because a chain could not be resolved.
var (
	colDeltasDropped      atomic.Int64
	colDeltasMaterialized atomic.Int64
	colDeltaUnresolved    atomic.Int64
)

// ColumnarDeltasDropped reports how many delta records columnarization has dropped rather than
// carried into a rewritten segment.
func ColumnarDeltasDropped() int64 { return colDeltasDropped.Load() }

// ColumnarDeltaDisposition reports what columnarization did with the delta records it met: dropped
// as garbage, materialized into whole ads, and left alone because the chain would not resolve.
func ColumnarDeltaDisposition() (dropped, materialized, unresolved int64) {
	return colDeltasDropped.Load(), colDeltasMaterialized.Load(), colDeltaUnresolved.Load()
}

// stripSchemaAttrs returns the ad with every attribute the schema carries removed.
//
// Removed entirely, not moved to a cold tail: the columnar record holds them now, and the whole
// point is that each value is stored once.
func stripSchemaAttrs(w []byte, covered func(id uint32, name string, node []byte) bool) ([]byte, bool) {
	hdr, _, _, inline, ok := wire.Ad(w).SplitBody()
	if !ok {
		return nil, false
	}
	var entries []byte
	kept := 0
	if !wire.Ad(w).ForEachRaw(func(id uint32, name string, node []byte) bool {
		if covered(id, name, node) {
			return true // the column holds it now
		}
		entries = wire.AppendKey(entries, inline, id, name)
		entries = append(entries, node...)
		kept++
		return true
	}) {
		return nil, false // a malformed record: a remnant built from part of it would be short
	}
	return wire.BuildAd(nil, hdr, kept, entries), true
}

// keepAttrs is stripSchemaAttrs inverted: it returns the ad with ONLY the attributes the predicate
// accepts. Used to feed the columnar builder the schema's half of each record.
func keepAttrs(w []byte, keep func(id uint32, name string, node []byte) bool) ([]byte, bool) {
	hdr, _, _, inline, ok := wire.Ad(w).SplitBody()
	if !ok {
		return nil, false
	}
	var entries []byte
	n := 0
	if !wire.Ad(w).ForEachRaw(func(id uint32, name string, node []byte) bool {
		if !keep(id, name, node) {
			return true
		}
		entries = wire.AppendKey(entries, inline, id, name)
		entries = append(entries, node...)
		n++
		return true
	}) {
		return nil, false
	}
	return wire.BuildAd(nil, hdr, n, entries), true
}

// segDictBlob returns a segment's serialized attribute dictionary, or nil if it has none.
func segDictBlob(s *segment) []byte {
	for off := 0; off < s.used; {
		o := uint32(off)
		if end, ok := s.damaged().skip(o); ok {
			off = int(end)
			continue
		}
		rl := recTotalLen(s.data, o)
		if rl == 0 {
			return nil
		}
		if recIsDict(s.data, o) {
			return recPayload(s.data, o)
		}
		off += int(rl)
	}
	return nil
}

// colCommitStallHook is a test seam: called after the rewrite is BUILT and before it is committed.
// That window is the whole reason reconcile exists -- the build read the source off the shard lock,
// so a supersede landing here is recorded on the source and absent from the output. It lets a test
// delete a record at exactly that instant, which is otherwise a race a test cannot hit reliably.
// Production leaves it nil.
var colCommitStallHook func()

// colSwapHook is a test seam: called with the replacement right after the swap makes it visible and
// before its sidecar is written, the window in which queries already read it but the sidecar has not
// yet given it anything. Production leaves it nil.
var colSwapHook func(dst *segment)

// columnarizeSealedSegment rewrites one sealed segment into columnar form and makes the replacement
// durable, returning whether it happened.
//
// Split from columnarizeSegment because the two halves have different failure meanings: building can
// fail freely and leaves nothing behind, while committing is the point where the new file becomes
// the one recovery names and the old one goes away. The commit is the same crash-safe protocol an
// archive merge uses -- stage, marker, rename, publish, unlink -- so a crash mid-transform is
// finished or discarded by finishPendingMerges without it needing to know a columnar rewrite
// happened at all.
//
// The caller must hold maintMu, as merging and reseal do, so segment rewrites never overlap.
func (c *Collection) columnarizeSealedSegment(sh *shard, src *segment, s *adSchema, hot []int) bool {
	// The plan is computed here, under a BRIEF read lock, rather than inside columnarizeSegment:
	// the rewrite that follows is long and must not hold a shard lock, and the other caller of
	// columnarizeSegment already holds the write lock.
	sh.mu.RLock()
	plan := c.planDeltasLocked(sh, src)
	sh.mu.RUnlock()
	dst, srcOffs, newOffs := c.columnarizeSegment(sh, src, s, hot, plan)
	if dst == nil {
		return false
	}
	if colCommitStallHook != nil {
		colCommitStallHook()
	}
	// A sealed segment in a MUTABLE table can still be superseded in place, and the rewrite read the
	// source off the shard lock -- so a delete or update that landed mid-build is recorded on the
	// source and missing from the output. Copying the supersession sequences across under the lock,
	// just before the swap, is what keeps that record dead: without it a deleted ad comes back.
	//
	// Append-only tables never supersede, so this is a no-op there rather than a special case.
	reconcile := func() {
		for i, so := range srcOffs {
			sup := recSuperseded(src.data, so)
			if sup != recSuperseded(dst.data, newOffs[i]) {
				dst.supersedeRec(newOffs[i], sup)
				// dst was flushed before this ran, so the copied stamp is only in its page cache.
				// Queue it for the shard's next sync exactly as the delete that wrote it queued the
				// original -- which named src, and is dropped below.
				if sh.alloc != nil {
					sh.dirtySup = append(sh.dirtySup, supRef{dst, newOffs[i]})
				}
			}
		}
		// src leaves the shard in this critical section and is reaped once its pins drain, so a
		// later sync must not msync it: its pending appends were synced when it sealed, and its
		// pending stamps were carried to dst just above. Compaction prunes its retirees the same way.
		sh.dropDirtySeg(src)
		// The deltas the plan dropped were superseded at or below its retain floor, which is
		// reclaiming versions like compaction does: raise the floor with them, so a transaction
		// or paged read whose snapshot predates it does not trust what is gone.
		if plan != nil && len(plan.drop) > 0 && plan.retain > sh.gcFloor {
			sh.gcFloor = plan.retain
		}
	}
	// Reconcile by-key resolution to the new offsets in the SAME critical section as the swap. dst
	// already carries the key index/Bloom (columnarizeSegment attached them), so lookupSealed can find
	// dst's records the moment the swap makes it visible; here, still under the swap lock, evict every
	// directory entry whose current record lives in dst so findCurrent cannot return an old, now-stale
	// offset for one of dst's keys -- those keys then resolve through the key index instead. dst.id is
	// set by the swap that immediately precedes this, which evictSegKeys needs.
	postSwap := func() {
		sh.evictSegKeys(dst)
	}
	// The retention profile travels with the records, as it does through a reseal (rewriteProfile):
	// dst holds exactly src's records with the same values. Without it a columnarized segment was
	// never aged out by value -- and its sidecar carried no profile, so a reopen did not restore one
	// either. That was tolerable while only the budgeted backlog was columnarized; once every
	// segment is columnarized at seal it would retire value-ordered eviction altogether.
	dst.profile = c.rewriteProfile(sh, []*segment{src}, dst)
	// The CurrentTime proof travels the same way, and for the same reason. Without it dst was
	// unproven from the swap until persistColumnarizedSidecar below installed its sidecar: job ads
	// name CurrentTime in their expressions, so the dictionary cannot prove the segment, and every
	// CurrentTime query in that window walked the segment or declined its folded count path on a store
	// that had been proven a moment before. Append-only only: in a mutable table the rewrite
	// materializes deltas, which can take attributes from a base in another segment, so src's proof
	// does not cover dst's records.
	if c.appendOnly() {
		dst.ctInherit(src)
	}
	if !c.commitSegmentRewrite(sh, []*segment{src}, dst, reconcile, postSwap) {
		return false // commitSegmentRewrite already discarded the staged file
	}
	if colSwapHook != nil {
		colSwapHook(dst)
	}
	// Persist dst's sidecar (key index, and the attribute index when one is configured) now that the
	// swap has named its file. This is deliberately not left to reindexAfterCompaction: dst now carries
	// an in-RAM key index, and sealSegmentIndex/sealAndEvictShard short-circuit on a set keyIdx, so the
	// deferred path would never write the file. installSidecar STORES (not CAS) the key index, so it
	// cleanly upgrades the in-RAM index to the file-backed one; on any I/O error dst keeps its in-RAM
	// index (still correct) and is simply rebuilt on the next open. The zone map and columnar block are
	// carried over unchanged (colBlobForSeg declines for a segment that holds its own block).
	c.persistColumnarizedSidecar(sh, dst)
	columnarizedSegments.Add(1)
	columnarizedBytesSaved.Add(int64(src.used) - int64(dst.used))
	return true
}

// persistColumnarizedSidecar writes the just-swapped columnar segment's sidecar container and swaps
// the file-backed key index (plus an attribute index when the collection has a spec) in over the
// in-RAM one published at commit. Best-effort and off the shard lock (installSidecar takes it for the
// publish): on any failure dst keeps its in-RAM key index, so by-key resolution stays correct and the
// only cost is rebuilding the sidecar on the next open.
//
// Holds reindexMu, which serializes sidecar rewrites (as persistColSeg does). From the swap until
// this installs, dst is sealed with an in-RAM key index and no sidecar, which is exactly what a
// Reindex looks for (reindexSealedFile), and the seal-time worker runs this right after a seal, when
// an archive's per-seal Reindex is also running. Both write snapshotPath(dst) through the one staging
// file writeFileAtomic uses, so unserialized, one writer truncated the file the other had just
// renamed into place and mapped, and parsing that mapping faulted (SIGBUS).
func (c *Collection) persistColumnarizedSidecar(sh *shard, dst *segment) {
	path := snapshotPath(dst)
	if path == "" {
		return
	}
	var attrBlob []byte
	if c.spec.Load().any() {
		if si := buildSegIndex(c, dst, dst.used, c.spec.Load()); si != nil {
			// si is built here for this file and nothing else, so its postings may go as they are
			// written: at a few hundred thousand records they are the larger part of the rewrite's heap.
			if b, e := buildSidecarIndexReleasing(si); e == nil {
				attrBlob = b
			}
		}
	}
	// Taken after the index build, which reads only dst's immutable records, so a per-seal Reindex
	// on the append path does not wait out that build too.
	c.reindexMu.Lock()
	defer c.reindexMu.Unlock()
	container := buildSegmentSidecarProfiled(attrBlob, c.segKeyIndex(dst),
		c.colBlobForSeg(dst), buildZoneBlob(dst.zones, c.intern.Name), buildProfileBlob(dst.profile),
		dst.used, dst.dictRecOff(), dst.colRecOff(), encodeDamage(dst.damaged()))
	c.installSidecar(sh, dst, path, container)
}

// columnarizeSealed rewrites every eligible sealed segment into columnar form and returns how many
// were replaced.
//
// Modelled on internSealedLocked, which does the same thing for interning: gather candidates under
// the shard lock, build each one off-lock (the sources are sealed and immutable), commit each swap
// individually, then reindex ONCE at the end rather than per segment.
//
// The reindex is not optional. A rewritten segment arrives with no sidecar, and the sidecar carries
// the key index, the attribute indexes and the zone map -- so skipping it would trade the row copy
// for a lost index, which is a worse deal than it looks. What the rebuilt sidecar does NOT carry is
// another copy of the columns: colBlobForSeg declines for a segment that already holds its own.
//
// The caller must hold maintMu, as compaction and reseal do, so segment rewrites never overlap.
func (c *Collection) columnarizeSealed() int {
	// An encrypted collection is columnarized like any other. A sealed value is not a literal, so
	// storableInColumn already treats that CELL as an exception and leaves it in the record -- the same
	// mechanism that handles a too-wide or wrong-typed value. Nothing about a sealed cell has to change
	// the layout.
	//
	// This used to refuse the whole segment, on the reasoning that a columnar payload stores values in
	// the clear. That is true of a column, and a sealed value never becomes one. Refusing per COLLECTION
	// also stops making sense once private attributes are always sealed: every collection would then be
	// "encrypted" and none would get the format.
	//
	// Verified rather than argued -- TestColumnarNativeOverEncryptedStoresNoPlaintext columnarizes an
	// encrypted collection, reads every ad back with its sealed value intact, and scans every file on
	// disk for the plaintext.
	// Delta records and columnarization coexist, which was not obvious and is worth recording.
	//
	// Columnarization only ever rewrites SEALED segments, and the seal collapse guarantees no
	// LIVE delta exists outside the active one (TestNoLiveDeltaOutsideActiveSegment measures
	// this directly: 0 live fragments across sealed segments). The fragments that do sit in a
	// sealed segment are all superseded, and the only readers of a superseded version are
	// time-travel reads -- refused for a delta-mode collection -- and conflictSince, which looks
	// at sequence numbers and never at content.
	//
	// The remnant also keeps its flags byte regardless: SplitBody returns a[:hdrEnd], flags
	// included, and BuildAd appends it verbatim. So even a columnarized delta still reads AS a
	// delta and replays correctly; the invariant above means that path should not arise.
	//
	// This stood guarded for a while on the theory that it was unsafe, which cost a delta-mode
	// table the columnar COUNT/MIN/MAX/SUM accelerator for nothing -- and the guard made its own
	// test unfalsifiable, since ColumnarizeSealed returned 0 before doing anything.
	// TestDeltaVsColumnarization now columnarizes 28 sealed segments and checks every ad.
	st := c.schemaScan.Load()
	if st == nil || st.schema == nil || len(st.schema.fields) == 0 {
		return 0 // no schema derived yet: nothing to move into columns
	}
	budget := c.columnarBudget()
	if budget <= 0 {
		return 0 // disabled by Options.ColumnarSegmentBudget
	}
	// Published before the first segment, so a scrape taken anywhere in the pass -- including
	// while the first rewrite is still running -- names the phase and its age. The budget is the
	// honest up-front total: the pass rewrites at most that many, and setTotal narrows it once
	// the candidate list turns out to be shorter.
	mp := c.beginMaint(MaintColumnarize, budget)
	defer mp.finish()
	per := make([][]colSealItem, len(c.shards))
	cand := 0
	for i, sh := range c.shards {
		sh.mu.Lock()
		act := sh.act
		for _, seg := range sh.segs {
			// A segment the seal-time worker has queued is its, not the backlog's: it is about to
			// be rewritten anyway, and the worker is not bounded by the budget.
			if seg != nil && seg != act && seg.used > 0 && !seg.columnarized() && !seg.colPending.Load() {
				per[i] = append(per[i], colSealItem{sh: sh, seg: seg})
			}
		}
		sh.mu.Unlock()
		cand += len(per[i])
	}
	if cand < budget {
		mp.setTotal(cand) // fewer candidates than the budget: report the real backlog
	}
	total := 0
	var moved int64
	for _, it := range backlogOrder(per) {
		// Between segments, not within one: a rewrite in progress must finish, because
		// the close that follows unmaps what it is reading. Abandoning here costs
		// nothing -- each segment is rewritten at most once, so the next pass resumes
		// from the remaining backlog.
		if total >= budget || moved >= c.columnarPassBytes() || c.maintStopping() {
			break
		}
		if !it.sh.pinIfLive(it.seg) {
			continue // retired since the candidates were listed
		}
		moved += int64(it.seg.used)
		ok := c.columnarizeSealedSegment(it.sh, it.seg, st.schema, st.hot)
		it.seg.unpin()
		if ok {
			total++
			mp.step()
		}
	}
	if total > 0 {
		c.reindexAfterCompaction()
		// Columnarizing a sealed segment recompresses its remnants with that segment's own
		// (non-current) dictionary codec, warming an encoder the read path never uses again.
		// Drop those idle encoders so their match-finder history does not stay resident.
		c.releaseIdleEncoders()
	}
	return total
}

// recolumnarizeStale re-columnarizes the already-columnarized sealed segments whose payload was built
// under a different committed state -- base schema, hot tier or group set -- so a schema or group
// change is actually applied to the segments that predate it. Bounded by the columnar budget, so a
// change converges over several maintenance passes rather than stalling on one, exactly as the
// initial columnarize backlog does. Returns how many segments were rewritten.
//
// Rewriting is the only way to move such a segment: its schema'd attributes live ONLY in its payload,
// so there is no sidecar to swap. columnarizeSegment reconstructs every full ad from the old payload
// and the remnants and re-splits it under the committed state, so an attribute the new schema drops
// goes back into the records, and one it adds comes out of them.
//
// Only stale segments are touched, so a steady state costs a comparison per segment and no rewrites.
// One that cannot be brought current -- the rewrite is refused, or produces a payload that still
// differs -- is marked against this state and not retried until the state changes (see
// segment.convergeTried). Holds maintMu, as the other segment-rewriting passes do, so rewrites never
// overlap.
func (c *Collection) recolumnarizeStale() int {
	budget := c.columnarBudget()
	if budget <= 0 {
		return 0 // rewrite disabled: the committed state still applies to future/non-columnarized segments
	}
	c.maintMu.Lock()
	defer c.maintMu.Unlock()
	st := c.schemaScan.Load()
	if st == nil || st.schema == nil || len(st.schema.fields) == 0 {
		return 0
	}
	k := c.newStaleCheck(st)
	capGen := computedCapability()
	mp := c.beginMaint(MaintColumnarize, budget)
	defer mp.finish()
	per := make([][]colSealItem, len(c.shards))
	for i, sh := range c.shards {
		if c.maintStopping() {
			break
		}
		sh.mu.Lock()
		act := sh.act
		var srcs, maybe []*segment
		for _, seg := range sh.segs {
			if seg == nil || seg == act || seg.used == 0 || !seg.columnarized() {
				continue
			}
			if k.segStale(seg) {
				srcs = append(srcs, seg)
				continue
			}
			// Not stale by schema, hot tier or group set -- but possibly behind on COMPUTED CELLS,
			// which no cheap comparison can see (computedBehind). Collected here and judged below,
			// off this lock, because answering costs a read of the segment.
			if !seg.colDamaged.Load() && seg.computedChecked.Load() != capGen {
				maybe = append(maybe, seg)
			}
		}
		sh.mu.Unlock()
		// The computed-cell sweep. Bounded to a budget's worth of CHECKS per pass, separately from
		// the rewrites: a pass that found nothing would otherwise read every segment of the archive
		// to say so. Each segment that comes back current is marked against this committed state, so
		// the archive is swept once per state rather than re-read on every pass; a segment that is
		// behind is left unmarked and rewritten, here or on a later pass. Newest first, like the
		// rewrites, so the segments recent reads land on are the first brought current.
		slices.Reverse(maybe)
		for checks := 0; checks < len(maybe) && checks < budget; checks++ {
			if c.maintStopping() {
				break
			}
			seg := maybe[checks]
			if !sh.pinIfColumnarized(seg) {
				continue
			}
			cs := seg.colblk.Load()
			if cs != nil {
				if cs.computedBehind() {
					srcs = append(srcs, seg)
				} else {
					seg.computedChecked.Store(capGen)
				}
			}
			seg.unpin()
		}
		// Back into shard order (oldest first) before backlogOrder takes them newest first.
		slices.SortFunc(srcs, func(a, b *segment) int { return int(a.id) - int(b.id) })
		for _, seg := range srcs {
			per[i] = append(per[i], colSealItem{sh: sh, seg: seg})
		}
	}
	total := 0
	var moved int64
	for _, it := range backlogOrder(per) {
		// Between segments, not within one: see ColumnarizeSealed.
		if total >= budget || moved >= c.columnarPassBytes() || c.maintStopping() {
			break
		}
		sh, src := it.sh, it.seg
		if !sh.pinIfColumnarized(src) {
			continue // retired since the candidates were listed
		}
		moved += int64(src.used)
		ok := c.columnarizeSealedSegment(sh, src, st.schema, st.hot)
		src.unpin()
		if !ok {
			src.convergeTried.Store(st)
			continue
		}
		total++
		mp.step()
		// The replacement is a new segment; find it by id to mark it if it still differs.
		sh.mu.RLock()
		for _, seg := range sh.segs {
			if seg != nil && seg.id == src.id && seg != src {
				if cs := seg.colblk.Load(); cs != nil && k.payloadStale(cs) {
					seg.convergeTried.Store(st)
				}
				break
			}
		}
		sh.mu.RUnlock()
	}
	if total > 0 {
		c.reindexAfterCompaction()
		c.releaseIdleEncoders()
	}
	return total
}

// backlogOrder is the order a budgeted rewrite pass works through its candidates: newest first within
// each shard, and round-robin across shards. per holds each shard's candidates in shard order (oldest
// first, as sh.segs lists them).
//
// Newest first because the newest segments are the ones a time-bounded read lands on, and because the
// oldest are the next to be evicted by retention -- rewriting a segment shortly before it is dropped
// is work with no reader. Round-robin because the budget is collection-wide: walking the shards in
// order let shard 0's backlog consume all of it, pass after pass, while every other shard waited.
func backlogOrder(per [][]colSealItem) []colSealItem {
	n := 0
	for _, p := range per {
		n += len(p)
	}
	out := make([]colSealItem, 0, n)
	for depth := 0; len(out) < n; depth++ {
		for _, p := range per {
			if depth < len(p) {
				out = append(out, p[len(p)-1-depth])
			}
		}
	}
	return out
}

// defaultColumnarBudget is how many sealed segments one maintenance pass rewrites into columnar
// form when the caller has not said.
//
// Bounded because enabling this over an existing archive means rewriting every sealed segment once,
// and a single pass doing that at history scale is hours of I/O -- the failure a retrain caused when
// it resealed a whole archive. 64 segments is a few hundred MiB of rewrite per pass at typical
// segment sizes, which converges over a handful of maintenance intervals without a stall long enough
// to notice. Each segment is rewritten at most once, so the backlog only ever shrinks.
const defaultColumnarBudget = 64

// columnarPassBytes bounds the source bytes one columnarize or re-columnarize pass rewrites, beside
// the segment budget. The segment count alone stopped bounding the work once merging produced
// segments sixteen times the seal size: 64 merged segments are 8 GiB, a stall the budget was meant to
// rule out. Checked between segments, so a pass always gets at least one.
const defaultColumnarPassBytes = 2 << 30

// columnarPassBytes resolves the per-pass byte bound: Collection.colPassBytes when a test set it,
// else defaultColumnarPassBytes.
func (c *Collection) columnarPassBytes() int64 {
	if c.colPassBytes > 0 {
		return c.colPassBytes
	}
	return defaultColumnarPassBytes
}

// columnarBudget resolves Options.ColumnarSegmentBudget: 0 takes the default, negative disables.
//
// Negative rather than 0 for "off" for the same reason GroupSchemaCount uses it: 0 is what a caller
// who never heard of the option passes, and that caller should get the default behaviour.
func (c *Collection) columnarBudget() int {
	if c.colBudget == 0 {
		return defaultColumnarBudget
	}
	return c.colBudget
}

// ColumnarizeSealed rewrites sealed segments into columnar-native form as a maintenance pass: each
// attribute the schema carries is stored once, in the segment's own columnar payload, and removed
// from the records. Returns how many segments were rewritten.
//
// Idempotent and bounded. An already-columnarized segment is skipped and the active write target is
// never touched, so re-calling is cheap; one pass rewrites at most ColumnarSegmentBudget segments,
// so a large existing archive converges over several passes instead of stalling on one.
//
// Requires a derived schema, which BuildAndEnableSchemaScan produces and also calls this from -- so
// a caller on the ordinary schema-review interval gets this without asking for it. Holds maintMu, so
// it serializes against Compact/RetrainDict/Rotate/Rewrite and against a merge.
func (c *Collection) ColumnarizeSealed() int {
	c.maintMu.Lock()
	defer c.maintMu.Unlock()
	return c.columnarizeSealed()
}

// storableInColumn reports whether a value may be moved out of its record into a column.
//
// Only LITERALS may. An expression node contains attribute references, and those references are ids
// in the same space as the record that holds them -- a segment-local dictionary id for an interned
// segment. The columnar payload is built from records whose ids have been resolved to the GLOBAL
// intern space, so moving an expression into it and splicing it back writes a global id into a
// locally-keyed record, where it resolves to whatever attribute happens to hold that local id.
//
// It is not a hypothetical. `RequestMemory = ProcId * 512 + 7` came back as `Slack * 512 + 7`: the
// reassembled ad was structurally perfect, every literal correct, and queries reading that attribute
// returned the wrong rows. Nothing errored, and a test comparing ads while rendering expressions as
// "<expr>" called the two forms equal.
//
// Keeping expressions in the record costs almost nothing -- they are a small minority of values, and
// a schema field holding one already ESCAPES, so the block marks it absent and reconstruct skips it
// rather than carrying a second copy. Translating ids inside arbitrary expression nodes would be the
// alternative, and it would have to be exactly right for every node shape forever.
//
// A number spelled as a sign over a numeric literal (see scalarValue) holds no reference, so it moves
// like a literal. It cannot take an int or real slot (nodeKind), and so lands in the cold tail with its
// bytes as written; left in the record it read as an expression, and one such cell made every column
// aggregate over its attribute decline.
func storableInColumn(node []byte) bool {
	_, ok := scalarValue(node)
	return ok
}

// globalIDOf resolves a record attribute key -- a segment-local dictionary id, or an inline name --
// into the global intern id the schema and group schemas are keyed by.
func (c *Collection) globalIDOf(d *segDictHandle, id uint32, name string) (uint32, bool) {
	if name == "" {
		if d == nil {
			return id, true // not interned: the record already carries global ids
		}
		nm := d.name(id)
		if nm == nil {
			return 0, false
		}
		name = string(nm)
	}
	return c.intern.LookupID(name)
}

// colBuildPolicyHook is a test seam run just after columnarizeSegment reads the sealing policy, where a
// concurrent SetEncryptedAttrs splits the build. Production leaves it nil.
var colBuildPolicyHook func(*Collection)

// colBuildPolicyChanged counts columnar builds refused because the sealing policy changed while they ran.
var colBuildPolicyChanged atomic.Int64
