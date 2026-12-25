package collections

// A sealed segment's index is the immutable sidecar read over an mmap (mmapSegIndex), not
// the in-RAM segIndex the active segment uses. Two backings, one reader:
//
//   - persistent: the sidecar is a file beside the segment (reclaimable from disk);
//   - in-memory:  the sidecar bytes live in an anonymous mapping (off the Go heap, not
//     persisted, MADV_FREE-able).
//
// Both return an unmap closer the segment reaps with its data, so a rotation/compaction that
// drops a segment tears down its index mapping at the same pin-drained moment (no scan reads
// a torn mapping). The active segment keeps its mutable in-RAM segIndex.

// snapshotPath is where a persistent segment's sidecar lives: beside the segment file,
// sharing its name so compaction/rotation drops it with the segment (reap unlinks it). "" for
// a RAM segment (in-memory collection), which has no on-disk sidecar.
func snapshotPath(seg *segment) string {
	if seg.path == "" {
		return ""
	}
	return seg.path + ".idx"
}

// publishSidecar maps a just-written or existing container file at path and publishes
// its sections into the segment: keyIdx always (the primary-key sidecar, phase 1 of
// the pageable index), and msidx when a valid attribute-index section covering the
// segment is present. One mapping backs both, released by a single reap hook. The index
// configuration the section was built under is deliberately NOT matched here -- see the
// comment on the attribute section below for why, and for what is checked instead.
// Returns false (unmapping) on any mismatch; the sidecar is derived, so any doubt is left
// unpublished and rebuilt later.
func (c *Collection) publishSidecar(seg *segment, path string) bool {
	r := readSidecar(path, seg.used)
	return c.publishSidecarRead(seg, &r)
}

// sidecarPrep is the half of publishing a sidecar that reads only the file: the mapping, its parsed
// container, and the sections that verified against the segment's extent. It depends on nothing in
// the collection, so Open prepares many in parallel and publishes them in order
// (publishSidecarRead), which is where the collection's state is touched.
type sidecarPrep struct {
	closer func() error // nil when the file could not be mapped or its container did not parse
	sc     sidecarSections
	ki     *mmapKeyIndex // nil when the key index is invalid or does not cover the segment
	mm     *mmapSegIndex // the attribute index, when it verifies and covers the segment
	col    []byte        // the columnar section's body, when it verifies and covers the segment
}

// readSidecar maps the sidecar at path and verifies its sections against a segment whose extent is
// used. Every check here reads only the file's bytes: the container framing, the key index's CRC and
// coverage, the attribute index's CRC and coverage, and the columnar section's CRC and coverage.
// Those checksums are what touch every page of the sidecar, which is why this is the half run in
// parallel.
func readSidecar(path string, used int) (p sidecarPrep) {
	data, closer, err := mapFile(path)
	if err != nil {
		return p
	}
	sc := parseSidecar(data)
	if !sc.ok {
		_ = closer() //nolint:errcheck // best effort: unmapping a sidecar this call is done with
		return p
	}
	p.closer, p.sc = closer, sc
	ki, err := parseKeyIndex(sc.key)
	if err != nil || int(ki.upto) != used {
		return p
	}
	p.ki = ki
	if len(sc.attr) > 0 && sidecarCRCValid(sc.attr) {
		// Publish the sidecar whatever configuration it was built under, provided it covers
		// the whole segment. Which probes it can actually answer is decided per probe by
		// coversProbe, which looks the attribute up in the categorical or value directory
		// according to the probe's kind -- so an attribute the sidecar does not hold, or
		// holds under the other kind, simply reads as uncovered and that segment is scanned.
		//
		// Requiring the configuration to MATCH instead threw away a whole segment's index
		// over a single unrelated attribute being added elsewhere, and made it impossible for
		// segments to sit on different index configurations at once -- which is what bounding
		// index backfill to recent data needs. The upto check stays: an index that stops
		// short of the segment's records would silently hide the ones past it.
		if m, e := parseMmapSidecar(sc.attr); e == nil && m != nil && int(m.upto) == used {
			p.mm = m
		}
	}
	p.col = readColSection(sc.col, used) // rejects truncated/corrupt/stale -> row-scan
	return p
}

// publishSidecarRead publishes a prepared sidecar into seg, taking ownership of its mapping: the
// mapping is either kept, released by the segment's reap, or unmapped here. The result is what
// publishSidecar returns.
func (c *Collection) publishSidecarRead(seg *segment, p *sidecarPrep) bool {
	if p.closer == nil {
		return false
	}
	closer, sc := p.closer, p.sc
	c.adoptPersistedZones(seg, sc.zone)
	// The profile is adopted here rather than recomputed for the same reason the zones are:
	// rebuilding it decodes every record of every segment, which is what made reopen scale
	// with the archive instead of with its segment count.
	c.adoptPersistedProfile(seg, sc.profile, c.profileAttr())
	ki := p.ki
	if ki == nil {
		_ = closer() //nolint:errcheck // best effort: unmapping a sidecar this call is done with
		return false
	}
	seg.ctAdoptKIDX(ki) // the key index covers exactly this segment's records, so its proof does
	mm := p.mm
	// Columnar accelerator block (v2 container). Derived like the attribute index: any
	// doubt (unparseable / wrong record count) leaves it unpublished, so the segment simply
	// row-scans until the block is rebuilt. The unmarshal ALIASES this mapping -- the block's
	// streams and its zone, dictionary and exception tables -- so the block must not outlive it
	// (sidecarMapped), the same contract as the mmap'd attribute index.
	var cs *colSegment
	if body := p.col; body != nil {
		cs = unmarshalColSegment(body, c.regionCodec(), c.intern.Intern)
		c.canonColSchemas(cs) // one schema object per layout, not one per segment (schemacanon.go)
		if cs != nil && !cs.bindDictRemap(c, seg.dict.Load()) {
			cs = nil // keyed by a dictionary the segment does not have: row-scan until rebuilt
		}
		if cs != nil {
			cs.sidecarMapped = true
		}
	} else {
		c.seedSchemaFromSection(sc.col, seg.used)
	}
	// keyIdx is set exactly once per seal and is the "sealed" marker; CAS so a
	// concurrent seal cannot leak a mapping.
	if !seg.keyIdx.CompareAndSwap(nil, ki) {
		_ = closer() //nolint:errcheck // best effort: unmapping a sidecar this call is done with
		return false
	}
	if cs != nil && !seg.columnarized() {
		// Never over a COLUMNARIZED segment's own block. Its payload lives in the segment and is
		// where its schema'd attributes are STORED, so a sidecar section -- which by construction it
		// should not have, since colBlobForSeg declines to write one -- must not be able to replace
		// it with an older view of the same records. The guard states the invariant rather than
		// leaving it to hold by a chain of reasoning about which sidecars can exist.
		c.installColblk(seg, cs)
	}
	if mm != nil {
		seg.msidx.Store(mm)
		seg.idx.Store(nil) // free the heap attr index; readIdx now returns msidx
	}
	seg.setOnReapKey(func() { _ = closer() }) //nolint:errcheck // best effort: unmapping a sidecar this call is done with
	return true
}

// bloom returns the segment's resident key-hash membership filter (phase 2 of the sealed-segment
// probe), building it from the segment's key index on first use.
//
// It is built HERE, and not when the index is published, because building it reads one entry per
// record: doing that for every sealed segment at open made opening a store scale with its record
// count instead of its segment count, for a filter that a store nobody looks keys up in -- an
// append-only archive, whose records are keyless -- never uses at all.
//
// Nil until the segment has a key index. Racing callers may each build one; they are equivalent,
// so whichever lands last wins and the others are garbage. Safe under the shard READ lock.
func (s *segment) bloom() *bloomFilter {
	if bf := s.keyBloom.Load(); bf != nil {
		return bf
	}
	ki := s.keyIdx.Load()
	if ki == nil {
		return nil
	}
	bf := bloomFromKeyIndex(ki)
	s.keyBloom.Store(bf)
	return bf
}

// bloomFromKeyIndex builds a membership filter over a key index's hashes. It over-
// counts multi-version keys (harmless; only slightly over-sizes the filter).
func bloomFromKeyIndex(ki *mmapKeyIndex) *bloomFilter {
	bf := newBloom(int(ki.count))
	for i := uint32(0); i < ki.count; i++ {
		bf.addHash(ki.hashAt(i))
	}
	return bf
}

// sealSegmentIndex writes a sealed persistent segment's combined sidecar container --
// the key index (always) plus the attribute index (si, if any) -- maps it, and
// publishes both. Best-effort and idempotent: a no-op for a RAM segment or one already
// sealed (keyIdx set), and on any error the segment is left unsealed for a later pass.
func (c *Collection) sealSegmentIndex(seg *segment, si *segIndex) {
	path := snapshotPath(seg)
	if path == "" || seg.keyIdx.Load() != nil {
		return
	}
	var attrBlob []byte
	if si != nil {
		b, err := buildSidecarIndex(si)
		if err != nil {
			return
		}
		attrBlob = b
	}
	container := buildSegmentSidecarProfiled(attrBlob, c.segKeyIndex(seg), c.colBlobForSeg(seg),
		buildZoneBlob(seg.zones, c.intern.Name), buildProfileBlob(seg.profile),
		seg.used, seg.dictRecOff(), seg.colRecOff(), encodeDamage(seg.damaged()))
	if err := writeFileAtomic(path, container); err != nil {
		return
	}
	c.publishSidecar(seg, path)
}

// persistSegZonesUpgrade rewrites an already-sealed persistent segment's sidecar to ADD a zone-map
// section it was written without (a legacy sidecar predating zone persistence), reusing the
// existing attribute and columnar sections. It exists because sealSegmentIndex is a no-op for a
// sealed segment (keyIdx set), so such a segment is never revisited: its zone map is absent from
// disk, recomputed by decoding EVERY record on every open (measured at ~95% of a slow reopen), and
// the recomputed map -- held only in RAM -- is discarded at close. Called once, at open, right
// after the fallback computeSegZones fills seg.zones, so the NEXT open adopts the map instead of
// rebuilding it.
//
// The write is atomic (temp + rename to a fresh inode); this process's existing mapping, which
// lacks the section, stays valid for the current run because seg.zones is already set in RAM. Best
// effort: any error (or a sidecar that already carries zones) leaves the file untouched and simply
// recomputes again next time.
func (c *Collection) persistSegZonesUpgrade(seg *segment) bool {
	path := snapshotPath(seg)
	if path == "" || !seg.persistent || seg.zones == nil {
		return false
	}
	data, closer, err := mapFile(path)
	if err != nil {
		return false
	}
	sc := parseSidecar(data)
	// A zone section that is PRESENT but unreadable has to be rewritten, not skipped.
	// parseZoneBlob rejects a non-empty blob whose length does not match its count or
	// whose range is inverted, and adoption then leaves seg.zones nil -- so the caller
	// recomputes. Treating "present" as "nothing to do" meant that segment decoded every
	// record on every open, forever, with no way to tell from the outside.
	if !sc.ok {
		_ = closer() //nolint:errcheck // the container itself is unreadable; leave it for a reindex to rebuild
		return false
	}
	// A legacy section (id-keyed, or ZNM2 with ranges that skipped expressions) is well-formed
	// but cannot be trusted (see buildZoneBlob), so it is rewritten too; only a current section
	// is left alone.
	if len(sc.zone) > 0 {
		if _, st := parseZoneBlob(sc.zone, c.intern.LookupID); st == zoneBlobOK {
			_ = closer() //nolint:errcheck // a usable zone section: genuinely nothing to upgrade
			return false
		}
	}
	// The sections alias the mapping; copy them before unmapping so the rebuilt container is
	// independent of the file we are about to replace. Sections this path does not set --
	// including any a newer build wrote -- ride through the clone.
	sc = sc.clone()
	_ = closer() //nolint:errcheck // best effort: unmapping a sidecar this call is done with
	sc.key = c.segKeyIndex(seg)
	sc.zone = buildZoneBlob(seg.zones, c.intern.Name)
	sc.damage = encodeDamage(seg.damaged())
	sc.used, sc.dictRec, sc.colRec = seg.used, seg.dictRecOff(), seg.colRecOff()
	container := buildSidecar(sc)
	// Report the write. Discarding this error is how a permanently slow start stays
	// invisible: the recompute recurs every open and nothing anywhere says the repair
	// that was supposed to make it one-time never landed.
	return writeFileAtomic(path, container) == nil
}

// segTrailerHintsStale reports whether a sealed segment knows something about its trailer records
// that its sidecar does not: an absence the sidecar does not state, or a payload record whose
// offset it does not carry. It is the guard on the upgrade, so an open over sidecars that are
// already current rewrites nothing.
func segTrailerHintsStale(seg *segment, haveColRec uint32, haveFlags uint16) bool {
	return seg.trailerAbsenceFlags()&^haveFlags != 0 || (seg.colRecOff() > 0 && haveColRec == 0)
}

// persistSegTrailerHintsUpgrade records in an already-sealed segment's sidecar what open had to
// walk the segment's records to learn: which of its two trailer records it does not carry
// (kidxNoDictRec / kidxNoColRec), and where its columnar payload record is (container v6).
// haveColRec is the offset the sidecar already records, 0 if none. Returns whether it rewrote.
//
// It exists for the same reason persistSegZonesUpgrade does, and against the same failure: open
// learns the fact by walking every record of the segment, and then throws it away at close, so
// every start walks the whole archive again to learn it again. The walk is cheap PER RECORD --
// headers only, no decode -- which is what let it go unnoticed; what it is not is bounded by the
// segment count, and on a 545 MiB archive it was the largest phase of open, twice over.
//
// Only bits the segment can currently vouch for are added, and existing ones are kept: this
// widens what the sidecar states and never narrows it. The key index is REFLAGGED rather than
// rebuilt, so the upgrade itself does not walk the records it is removing a walk over. The write
// is atomic (temp + rename); this process's mapping of the old file stays valid, since the facts
// are already in RAM for this run. Best effort -- on any error the sidecar is left alone and the
// next open walks again.
func (c *Collection) persistSegTrailerHintsUpgrade(seg *segment, haveColRec uint32) bool {
	path := snapshotPath(seg)
	if path == "" || !seg.persistent {
		return false
	}
	ki := seg.keyIdx.Load()
	if ki == nil {
		return false // not sealed to a sidecar; sealSegmentIndex writes the hints when it is
	}
	if !segTrailerHintsStale(seg, haveColRec, ki.flags) {
		return false // the sidecar already states everything this segment can vouch for
	}
	want := seg.trailerAbsenceFlags()
	data, closer, err := mapFile(path)
	if err != nil {
		return false
	}
	sc := parseSidecar(data)
	if !sc.ok {
		_ = closer() //nolint:errcheck // best effort: unmapping a sidecar this call is done with
		return false
	}
	reflagged := reflagKeyIndex(sc.key, ki.flags|want)
	if reflagged == nil {
		_ = closer() //nolint:errcheck // best effort: unmapping a sidecar this call is done with
		return false
	}
	// The sections alias the mapping; copy them before unmapping so the rebuilt container is
	// independent of the file about to be replaced.
	sc = sc.clone()
	_ = closer() //nolint:errcheck // best effort: unmapping a sidecar this call is done with
	sc.key = reflagged
	sc.damage = encodeDamage(seg.damaged())
	sc.used, sc.dictRec, sc.colRec = seg.used, seg.dictRecOff(), seg.colRecOff()
	container := buildSidecar(sc)
	return writeFileAtomic(path, container) == nil
}

// reindexSealed rebuilds a sealed segment's index sidecar in place, under the current
// index spec, WITHOUT touching the segment's data. This is what separates a re-index from
// a rewrite: the arena bytes are immutable and already correct, so only the derived index
// needs rebuilding -- an added or dropped index reaches an existing archive for the cost of
// decompressing its records once, not re-encoding and rewriting every segment.
//
// A sealed sidecar is itself immutable and may be mapped under a live scan, so it is never
// edited: a whole new mapping is built beside it, published atomically, and the displaced
// one is released once the segment's scan pins drain (segment.releaseStale) -- the same
// safety rule compaction's retire/reap already follows.
//
// Returns true if the segment now carries an index built under spec. Best-effort: on any
// error the existing sidecar is left in place and false is returned, so the segment keeps
// serving queries under its older (still correct, just less selective) index.
func (c *Collection) reindexSealed(sh *shard, seg *segment, spec *indexSpec) bool {
	si := buildSegIndex(c, seg, seg.used, spec)
	if si == nil {
		return false
	}
	c.rezoneSealed(sh, seg)
	if seg.persistent {
		return c.reindexSealedFile(sh, seg, si, true) // si is ours alone: release postings as written
	}
	return c.reindexSealedAnon(sh, seg, si)
}

// rezoneSealed recomputes a sealed segment's zone map against the shard's CURRENT zone
// attributes, so an attribute zoned after the segment was sealed (a runtime value index --
// see Collection.addZoneAttrs) gains whole-segment pruning on the same pass that rebuilds
// its postings. The records are being decompressed for the index anyway, so this costs
// little beyond the extra lookups.
//
// The new map REPLACES the old rather than mutating it: a scan window captured the old map
// by reference under the read lock and reads it without further synchronization.
func (c *Collection) rezoneSealed(sh *shard, seg *segment) {
	sh.mu.RLock()
	attrs, inline, appendOnly := sh.zoneAttrs, sh.zoneInline, sh.appendOnly
	sh.mu.RUnlock()
	if !appendOnly || len(attrs) == 0 {
		return
	}
	zones := computeSegZones(c, seg, seg.used, attrs, inline, sh.sealsName)
	sh.mu.Lock()
	seg.zones = zones
	sh.mu.Unlock()
}

// reindexSealedFile rebuilds a persistent segment's combined sidecar (attribute index +
// key index) and swaps the whole mapping. The key index is rebuilt from the same immutable
// bytes, so it is byte-identical to the one being replaced -- it is regenerated rather than
// copied out of the live mapping so the new container is self-contained.
//
// release says si belongs to this call alone (see buildSidecarIndexReleasing); a caller that keeps
// si as the segment's in-RAM index when the rewrite fails passes false.
func (c *Collection) reindexSealedFile(sh *shard, seg *segment, si *segIndex, release bool) bool {
	path := snapshotPath(seg)
	if path == "" {
		return false
	}
	attrBlob, err := buildSidecarIndexMode(si, release)
	if err != nil {
		return false
	}
	container := buildSegmentSidecarProfiled(attrBlob, c.segKeyIndex(seg), c.colBlobPreserve(seg),
		buildZoneBlob(c.zonesForSeg(sh, seg), c.intern.Name), buildProfileBlob(seg.profile),
		seg.used, seg.dictRecOff(), seg.colRecOff(), encodeDamage(seg.damaged()))
	return c.installSidecar(sh, seg, path, container)
}

// installSidecar atomically rewrites seg's sidecar to container, remaps it, and publishes the key
// index (always), the attribute index (when the container carries a valid one), and the columnar
// block (when present) -- all aliasing the ONE new mapping, swapped in under the shard lock and
// reaped together with the displaced mapping once scan pins drain. Shared by the reindex rewrite
// and the enable-time columnar persist. Best-effort: on any malformed remap it drops the new
// mapping and leaves the old sidecar in place. It never reaps the old mapping while leaving the
// segment's live attribute index dangling: if the segment has an msidx but the new container has
// no valid one, it aborts.
func (c *Collection) installSidecar(sh *shard, seg *segment, path string, container []byte) bool {
	// Rename over the live file: the existing mapping is unaffected (it holds the old inode), so
	// readers keep working until they are swapped over below.
	if err := writeFileAtomic(path, container); err != nil {
		return false
	}
	data, closer, err := mapFile(path)
	if err != nil {
		return false
	}
	sc := parseSidecar(data)
	if !sc.ok {
		_ = closer() //nolint:errcheck // best effort: unmapping a sidecar this call is done with
		return false
	}
	attr, key, col, zone := sc.attr, sc.key, sc.col, sc.zone
	c.adoptPersistedZones(seg, zone)
	// The profile is adopted here rather than recomputed for the same reason the zones are:
	// rebuilding it decodes every record of every segment, which is what made reopen scale
	// with the archive instead of with its segment count.
	c.adoptPersistedProfile(seg, sc.profile, c.profileAttr())
	ki, err := parseKeyIndex(key)
	if err != nil || int(ki.upto) != seg.used {
		_ = closer() //nolint:errcheck // best effort: unmapping a sidecar this call is done with
		return false
	}
	seg.ctAdoptKIDX(ki) // the key index covers exactly this segment's records, so its proof does
	var mm *mmapSegIndex
	if len(attr) > 0 && sidecarCRCValid(attr) {
		if m, e := parseMmapSidecar(attr); e == nil && m != nil && int(m.upto) == seg.used {
			mm = m
		}
	}
	if mm == nil && seg.msidx.Load() != nil {
		_ = closer() //nolint:errcheck // would drop the segment's live attribute index: abort, keep the old sidecar
		return false
	}
	// The columnar block, if present, ALIASES this new mapping (zero-copy) like msidx, so it is
	// published on the same swap; the displaced mapping (which backed the old block) is reaped
	// together by swapSidecarHook + releaseStale once scan pins drain.
	var cs *colSegment
	if body := readColSection(col, seg.used); body != nil {
		cs = unmarshalColSegment(body, c.regionCodec(), c.intern.Intern)
		c.canonColSchemas(cs) // one schema object per layout, not one per segment (schemacanon.go)
		if cs != nil && !cs.bindDictRemap(c, seg.dict.Load()) {
			cs = nil // keyed by a dictionary the segment does not have: row-scan until rebuilt
		}
		if cs != nil {
			cs.sidecarMapped = true
		}
	} else {
		c.seedSchemaFromSection(col, seg.used)
	}
	// Publish under the shard write lock: the readers that touch a sidecar without a scan pin
	// (SidecarSizes, IndexSizes) hold the read lock while they do; pinned scan readers are handled
	// by the pin drain instead.
	sh.mu.Lock()
	// An eviction done under the index being replaced still holds: the segment's records, and so
	// its keys and offsets, are the same ones, and anything that could have put a directory entry
	// back into this segment since (a splice, a directory rebuild) clears keysEvicted. Carrying it
	// over is what keeps a columnarized segment -- evicted under its in-RAM index at the swap, then
	// given this file-backed one -- from being walked a second time by the next eviction pass.
	evicted := false
	if prev := seg.keyIdx.Load(); prev != nil && seg.keysEvicted.Load() == prev && prev.count == ki.count {
		evicted = true
	}
	seg.keyIdx.Store(ki)
	if evicted {
		seg.keysEvicted.Store(ki)
	}
	// The durable index supersedes any provisional one built at seal time; drop it so the heap
	// copy is not retained for the life of the segment.
	seg.keyIdxMem.Store(nil)
	seg.keyBloom.Store(nil) // rebuilt from this index on the first key probe (segment.bloom)
	if mm != nil {
		seg.msidx.Store(mm)
		seg.idx.Store(nil) // the heap copy stays dropped; msidx serves queries
	}
	if !seg.columnarized() {
		// Never over a COLUMNARIZED segment's own block. Its payload lives in the segment and is
		// where its schema'd attributes are STORED, so a sidecar section -- which by construction it
		// should not have, since colBlobForSeg declines to write one -- must not be able to replace
		// it with an older view of the same records. The guard states the invariant rather than
		// leaving it to hold by a chain of reasoning about which sidecars can exist.
		//
		// With no block from the new section (cs nil), a block read from the PREVIOUS sidecar goes
		// too: it aliases the mapping displaced here, which is unmapped once no scan pins the
		// segment, and left published the next columnar read of this segment faulted. The segment
		// row-scans until a block is built again. A freshly built block holds its own bytes and
		// stays.
		if cs != nil {
			c.installColblk(seg, cs)
		} else if old := seg.colblk.Load(); old != nil && old.sidecarMapped {
			seg.colblk.clearIf(old)
		}
	}
	seg.swapSidecarHook(func() { _ = closer() }, true) //nolint:errcheck // best effort: unmapping a sidecar this call is done with
	sh.mu.Unlock()
	seg.releaseStale() // free the displaced mapping now if no scan is reading it
	return true
}

// reindexSealedAnon is reindexSealedFile for an in-memory collection's sealed RAM segment,
// whose sidecar is an anonymous mapping holding only the attribute index (there is no key
// sidecar to rebuild).
func (c *Collection) reindexSealedAnon(sh *shard, seg *segment, si *segIndex) bool {
	mm, closer, err := sealedIndexAnon(si)
	if err != nil {
		return false
	}
	sh.mu.Lock()
	seg.msidx.Store(mm)
	seg.idx.Store(nil)
	seg.swapSidecarHook(func() { _ = closer() }, false) //nolint:errcheck // best effort: unmapping a sidecar this call is done with
	sh.mu.Unlock()
	seg.releaseStale()
	return true
}

// sealAndEvictShard realizes the pageable-directory RAM win (phase 3) during operation,
// not only at reopen: for every sealed (non-active) persistent segment it ensures a key
// sidecar exists, then evicts that segment's keys from the resident directory so they are
// served by the sealed probe instead. Without it, a long-running process keeps the full
// directory resident until its next Close/reopen; with it, compaction and periodic Reindex
// bring the directory back down to O(active-segment). A no-op for RAM collections, and
// idempotent (an already-sealed/-evicted segment is skipped).
//
// Safe alongside concurrent writes: the active segment is never touched, and a write that
// supersedes an evicted key's sealed record and re-appends it to the active segment moves
// its directory entry off the segment being evicted, so the phase-C check declines to drop
// it (dir[h].seg != seg.id). Reads/writes of an evicted key already go dir-then-probe.
func (c *Collection) sealAndEvictShard(sh *shard) {
	if c.dir == "" {
		return // RAM collection: no file sidecars, the directory stays resident
	}
	// Phase A: snapshot the sealed persistent segments, PINNED. The active segment is skipped
	// (still appended to); its keys stay resident. The pin matters because Phase B reads each
	// segment's bytes off the shard lock to build its key index, and a concurrent compaction would
	// otherwise munmap them mid-build; it is released only after Phase C, since unpin is what
	// performs a deferred reap and Phase C still touches the segments.
	segs := sh.pinSealed(nil)
	defer unpinAll(segs)

	// Phase B: build any missing key sidecars off-lock (file I/O). sealSegmentIndex is
	// idempotent and folds in the attribute index if one is already built for the segment,
	// so a segment Reindex already sealed is left untouched here.
	for _, seg := range segs {
		if seg.keyIdx.Load() == nil {
			c.sealSegmentIndex(seg, seg.idx.Load())
		}
	}

	// Phase C: evict, under the write lock, every segment now carrying a key index. A
	// segment whose sidecar failed to build keeps its keys resident (still correct).
	sh.mu.Lock()
	for _, seg := range segs {
		if ki := seg.keyIdx.Load(); ki != nil && seg.keysEvicted.Load() != ki {
			sh.evictSegKeys(seg)
		}
	}
	sh.mu.Unlock()
}

// sidecarRead is one sealed segment's sidecar as Open's pool read it: whether the file exists (for
// OpenIndexDiag) and the prepared sections, which publishSidecarRead then publishes.
type sidecarRead struct {
	exists bool
	prep   sidecarPrep
}

// readSidecarAt reads a sealed persistent segment's sidecar container on Open, for
// publishSidecarRead to publish its key index (always) and, when valid, its attribute index. A miss
// leaves the segment unsealed so the reopen rebuilds it. It reads only the segment's extent and the
// file, so Open runs it in parallel across segments.
func readSidecarAt(seg *segment) (r sidecarRead) {
	path := snapshotPath(seg)
	if path == "" {
		return r
	}
	r.exists = sidecarFileExists(seg)
	r.prep = readSidecar(path, seg.used)
	return r
}

// sealSegmentIndexAnon is the in-memory analogue of sealSegmentIndex: it converts a sealed
// RAM segment's in-RAM index (si) to an anonymous mmap sidecar (off the Go heap, GC-invisible,
// MADV_FREE-able), publishes it as msidx via CAS, registers its unmap with reap (onReap), and
// drops the heap copy. Best-effort -- on any error the in-RAM index stays. No-op for a segment
// already sealed. The mapping is process-lifetime (no file); it is released when the segment is
// reaped (compaction) or on Close. The segment must be pin/reap-eligible (pinReap set at
// creation) so a concurrent scan reading the mapping keeps it alive until the scan's unpin.
func (c *Collection) sealSegmentIndexAnon(seg *segment, si *segIndex) {
	if si == nil || seg.msidx.Load() != nil {
		return
	}
	mm, closer, err := sealedIndexAnon(si)
	if err != nil {
		return
	}
	if !seg.msidx.CompareAndSwap(nil, mm) {
		_ = closer() //nolint:errcheck // lost the race to a concurrent conversion; unmap our own and bail
		return
	}
	seg.setOnReap(func() { _ = closer() }) //nolint:errcheck // best effort: unmapping a sidecar this call is done with
	seg.idx.Store(nil)
}

// sealedIndexAnon builds si's sidecar bytes into an anonymous mapping and returns the view
// plus an unmap closer (in-memory sealed segment).
func sealedIndexAnon(si *segIndex) (*mmapSegIndex, func() error, error) {
	b, err := buildSidecarIndex(si)
	if err != nil {
		return nil, nil, err
	}
	data, closer, err := mapAnon(b)
	if err != nil {
		return nil, nil, err
	}
	mm, err := parseMmapSidecar(data)
	if err != nil {
		_ = closer() //nolint:errcheck // best effort: unmapping a sidecar this call is done with
		return nil, nil, err
	}
	return mm, closer, nil
}

// zonesForSeg returns the zone map to persist alongside a sealed segment's index: the one it
// already carries, or a freshly computed one if it has none yet. Computing here is not extra
// work overall -- it is the same computation reopen would otherwise redo on every start.
func (c *Collection) zonesForSeg(sh *shard, seg *segment) map[uint32]zoneRange {
	if seg.zones != nil {
		return seg.zones
	}
	sh.mu.RLock()
	attrs, inline, appendOnly := sh.zoneAttrs, sh.zoneInline, sh.appendOnly
	sh.mu.RUnlock()
	if !appendOnly || len(attrs) == 0 {
		return nil
	}
	return computeSegZones(c, seg, seg.used, attrs, inline, sh.sealsName)
}

// adoptPersistedZones restores a sealed segment's zone map from its sidecar, so recovery does
// not have to rebuild it by decoding every record -- which was ~95% of reopen time and made
// startup scale with the archive rather than with its segment count.
//
// A segment that already has zones keeps them, and an absent or malformed section is simply
// ignored: the caller's existing recompute path then fills it in. Being wrong here is worse
// than being slow, since a too-narrow range would prune segments that hold matches.
//
// Only a current section is adopted, its names bound to this process's ids; a legacy one
// (id-keyed, or ZNM2) is ignored, so the segment's zones are recomputed and the section
// rewritten (persist.go).
func (c *Collection) adoptPersistedZones(seg *segment, zone []byte) {
	if seg == nil || seg.zones != nil || len(zone) == 0 {
		return
	}
	if z, st := parseZoneBlob(zone, c.intern.LookupID); st == zoneBlobOK {
		seg.zones = z
	}
}

// adoptPersistedProfile restores a sealed segment's retention profile from its sidecar, for the
// same reason zones are restored: rebuilding it means decoding every record of every segment.
//
// want is the attribute eviction currently orders by. A profile over a DIFFERENT attribute is
// not adopted -- its values are in another space entirely -- so changing the eviction axis
// leaves older segments unprofiled rather than wrongly profiled, and a size-driven pass treats
// them as not orderable by value instead of as holding nothing.
func (c *Collection) adoptPersistedProfile(seg *segment, profile []byte, want string) {
	if seg == nil || seg.profile != nil || len(profile) == 0 || want == "" {
		return
	}
	if p := parseProfileBlob(profile, want); p != nil {
		seg.profile = p
	}
}

// seedSchemaFromSection recovers just the schema from a section this build cannot read as blocks, so a
// columnar-format bump costs a block rebuild rather than the accelerator itself.
//
// A rejected section used to mean no schema at all, because the schema is only recovered from a section that
// loaded -- so v5 turned `.schema` into "off, no derived schema" on every table until something re-derived
// one. First seed wins; any segment's schema is a valid seed, which is the same rule adopt uses.
func (c *Collection) seedSchemaFromSection(col []byte, upto int) {
	if c.schemaSeed.Load() != nil {
		return
	}
	body := readColSectionSchemaOnly(col, upto)
	if body == nil {
		return
	}
	schema, hot := unmarshalColSchemaOnly(body, c.intern.Intern)
	if schema == nil {
		return
	}
	schema = c.canonSchema(schema)
	c.schemaSeed.CompareAndSwap(nil, &schemaSeedState{schema: schema, hot: hot})
}
