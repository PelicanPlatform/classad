package collections

import (
	"math"
	"strings"

	"github.com/PelicanPlatform/classad/collections/wire"
)

// Zone maps: a sealed segment records the numeric [min,max] span of each configured
// ZoneAttr across its records, so a query with a range/equality constraint on such an
// attribute can skip whole segments whose span cannot contain a match (the archive's
// per-segment pruning, expressed as a Collection rule). The zoneRange type and the
// zonePrune/zoneMayMatch predicates are shared with the archive (archive.go /
// archive_query.go).
//
// A missing entry means "nothing known" to every reader: no pruning, no age retention, no
// wholesale attribution. That is how an attribute some record holds an expression for is
// represented, since the expression's value is unknown until the record is evaluated.
//
// Only sealed segments carry zones; the active (still-appended) segment has nil zones
// and is always scanned, so an in-flight record is never pruned away. Zones are
// computed once when a segment stops being active (seal) and, on reopen, for every
// non-active segment (loadShard).
//
// WHY A MUTABLE COLLECTION HAS THEM TOO. These were append-only for a long time, and the
// reason was never soundness -- it is that a zone bounds the values a segment HOLDS, and
// what makes that a bound a query may prune on is that a sealed segment's values never
// change. A mutable collection satisfies that for the same reason an append log does: an
// update does not rewrite a record, it appends the new version and marks the old one
// superseded (shard.put), so a sealed segment only ever LOSES records. A zone computed at
// seal therefore stays a superset of what the segment still holds, and a superset is
// exactly what pruning needs -- too wide only costs a segment read, where too narrow would
// drop a real match.
//
// Compaction is the one path that fills a segment that is sealed from birth, and it needs
// nothing special here: its output starts with no zone map, which every reader takes as
// "nothing known" and so prunes nothing, and the Reindex compaction already runs rezones
// those segments (rezoneSealed). An explicit pass over the output was written first and
// then removed -- with it and without it the pruning measured identical on every shape
// that could be built, and a branch whose removal nothing detects is worse than none.

// computeSegZones computes a sealed segment's zone map. See computeSegZonesProfiled for the
// variant that also accumulates the retention profile on the same walk.
func computeSegZones(c *Collection, seg *segment, upto int, attrs []zoneAttr, inline bool, sealed func(string) bool) map[uint32]zoneRange {
	return computeSegZonesProfiled(c, seg, upto, attrs, inline, sealed, nil)
}

// lookupZoneNode resolves a zone attribute's value node in one record, in whichever encoding
// the segment uses: a segment-local dictionary id, an inline name, or the collection's
// interned id.
func lookupZoneNode(ad wire.Ad, za zoneAttr, dict *segDictHandle, inline bool) ([]byte, bool) {
	switch {
	case dict != nil:
		if id, has := dict.segIDOf(za.name); has {
			return ad.Lookup(uint32(id)) //idspace:translate a dictionary-keyed record is keyed by the segID
		}
		return nil, false
	case inline:
		return ad.LookupByName(za.name)
	default:
		return ad.Lookup(za.id)
	}
}

// zoneAttr is one zone-mapped attribute: its (folded) name for inline-encoded records
// and its interned id for id-encoded records. The computed zone map is keyed by id
// regardless of encoding, since zone pruning (zonePrune) and age retention resolve a
// query/config attribute name to the same interned id via the shared intern table.
type zoneAttr struct {
	name string
	id   uint32
}

// zoneCell is what one record's value for a zone attribute means to the zone map.
type zoneCell uint8

const (
	// zoneNumber: a number, which the range must contain.
	zoneNumber zoneCell = iota
	// zoneNever: a value no numeric comparison can be true of. Ordering and equality against a
	// number give UNDEFINED for undefined and ERROR for an error, a string, a list or a nested ad;
	// every comparison with NaN is false. The range can leave these out and still prune soundly.
	zoneNever
	// zoneOpaque: a value only evaluating the record can give -- an expression, or an encrypted
	// value. The range cannot bound it, so the attribute gets no zone in this segment.
	zoneOpaque
)

// zoneValue classifies a record's value node for a zone map, returning the number for a
// zoneNumber. A boolean is a number here (1 or 0), as it is to the comparison operators. A
// negative constant written before the encoder folded one into a signed literal is stored as
// unary minus over a literal, and counts as the number it is either way; a list or nested ad is
// opaque only because it is not worth decoding to prove otherwise.
func zoneValue(node []byte) (float64, zoneCell) {
	lit, ok := scalarValue(node)
	if !ok {
		return 0, zoneOpaque
	}
	switch lit.Kind {
	case wire.LitInt:
		return float64(lit.Int), zoneNumber
	case wire.LitReal:
		if math.IsNaN(lit.Real) {
			return 0, zoneNever
		}
		return lit.Real, zoneNumber
	case wire.LitBool:
		if lit.Bool {
			return 1, zoneNumber
		}
		return 0, zoneNumber
	}
	return 0, zoneNever // string, undefined, error
}

// computeSegZones scans a sealed segment's records and returns the per-attribute numeric
// min/max for the given zone attributes. An attribute any record holds an expression for gets no
// entry: the zone could not bound that record, and pruning on it would drop the record whenever
// the expression evaluates into the queried range. Values no numeric comparison can be true of
// (absent, string, undefined) are left out of the range and clear Full (see zoneRange).
// Returns nil when no zone attributes are configured, or when a record cannot be read: a record
// the zone never saw could hold anything.
//
// inline selects name-based vs id-based attribute lookup, matching how the collection
// encodes records (persistent collections store inline names; in-memory ones store
// interned ids). Caller holds the shard write lock (seal) or runs single-threaded during
// Open (reopen).
//
// computeSegZones takes the SEGMENT rather than its bytes for the same reason buildSegIndex does: a
// zone map built from a columnarized segment's stored bytes would cover only the attributes its
// schema does not cover, and a zone map that under-reports a range makes the scan SKIP segments that
// contain matches. That is the worst shape of wrong answer here -- silent, and faster than the
// correct one.
// computeSegZonesProfiled is computeSegZones plus, when prof is non-nil, the byte-weighted
// value profile of prof.attr accumulated on the SAME walk. The walk decompresses every
// record, which is the whole cost here, so the profile rides along for an extra attribute
// lookup rather than a second pass over the segment.
//
// The profile's lookup is deliberately independent of the zone accumulators above it. A
// zone stops looking at an attribute once some record holds an expression for it (the
// range can no longer bound it), and the profile must keep going: those records are what
// its unknown-byte count exists to record.
//
// prof is left untouched -- so the caller sees no profile at all -- when the attribute is
// not among the zone attributes after the sealing filter, since then there is nothing to
// read it from.
func computeSegZonesProfiled(c *Collection, seg *segment, upto int, attrs []zoneAttr, inline bool, sealed func(string) bool, prof *profileAcc) map[uint32]zoneRange {
	data, dict := seg.data, seg.dict.Load()
	if sealed != nil {
		// No zone for an attribute the sealing policy names. A sealed value already leaves its
		// attribute without one (it is not a number, so the zone could not bound it), but a record
		// written before the attribute was sealed still holds the value in the clear, and a range
		// derived from it would carry that value into the sidecar and into every pruning decision.
		kept := attrs[:0:0]
		for _, za := range attrs {
			if !sealed(za.name) {
				kept = append(kept, za)
			}
		}
		attrs = kept
	}
	// c is nil only from the seal path, whose subject is the ACTIVE segment -- never columnarized,
	// since only a sealed segment is rewritten. Refuse rather than assume if that ever changes: no
	// zone map means no pruning, which is slow, while a partial one means wrong answers.
	if c == nil && seg.columnarized() {
		return nil
	}
	if len(attrs) == 0 {
		return nil
	}
	type zoneAcc struct {
		z      zoneRange
		seen   bool // some record held a number
		sparse bool // some record held no number
		opaque bool // some record held an expression
	}
	accs := make([]zoneAcc, len(attrs))
	// The profile reads the attribute itself, so it needs that attribute's identity in this
	// segment's encoding; without it there is nothing to profile.
	profIdx := -1
	if prof != nil {
		for i, za := range attrs {
			if strings.EqualFold(za.name, prof.attr) {
				profIdx = i
				break
			}
		}
		if profIdx < 0 {
			prof = nil
		}
	}
	var buf []byte
	dm := seg.damaged()
	walked := 0
	if c != nil {
		defer func() { c.recWalked.Add(int64(walked)) }()
	}
	for off := 0; off < upto; {
		o := uint32(off)
		if end, ok := dm.skip(o); ok {
			off = int(end)
			continue
		}
		total := recTotalLen(data, o)
		if total == 0 {
			break
		}
		if recIsMarker(data, o) {
			off += int(total)
			continue
		}
		w, err := c.recordWireIn(seg, data, o, buf)
		if err != nil {
			return nil
		}
		buf = w
		ad := wire.Ad(w)
		// A delta record holds only what its write changed; every other attribute it has is
		// inherited from its base, in this segment or another. Its own bytes cannot bound those,
		// so an attribute a delta does not carry gets no zone here -- leaving it out as absent
		// would prune the segment for any read that sees the delta as its key's version (a read
		// at a snapshot from before the seal's collapse superseded it).
		delta := recIsDelta(data, o)
		if prof != nil {
			v, ok := 0.0, false
			if node, has := lookupZoneNode(ad, attrs[profIdx], dict, inline); has {
				if f, cell := zoneValue(node); cell == zoneNumber {
					v, ok = f, true
				}
			}
			prof.add(v, int64(total), ok)
		}
		for i, za := range attrs {
			a := &accs[i]
			if a.opaque {
				continue
			}
			var node []byte
			var ok bool
			switch {
			case dict != nil: // interned segment: resolve the zone attr's segment-local id
				if id, has := dict.segIDOf(za.name); has {
					node, ok = ad.Lookup(uint32(id)) //idspace:translate a dictionary-keyed record is keyed by the segID
				}
			case inline:
				node, ok = ad.LookupByName(za.name)
			default:
				node, ok = ad.Lookup(za.id)
			}
			if !ok {
				if delta {
					a.opaque = true
				} else {
					a.sparse = true
				}
				continue
			}
			f, cell := zoneValue(node)
			switch cell {
			case zoneOpaque:
				a.opaque = true
			case zoneNever:
				a.sparse = true
			default:
				if !a.seen {
					a.z, a.seen = zoneRange{Min: f, Max: f}, true
				} else if f < a.z.Min {
					a.z.Min = f
				} else if f > a.z.Max {
					a.z.Max = f
				}
			}
		}
		walked++
		off += int(total)
	}
	zones := make(map[uint32]zoneRange, len(attrs))
	for i, za := range attrs {
		a := accs[i]
		if a.opaque || !a.seen {
			continue
		}
		a.z.Full = !a.sparse
		zones[za.id] = a.z
	}
	return zones
}

// ZoneAttrs returns the attributes this collection keeps per-segment [min,max] zone maps
// on, in configuration order (explicit ZoneAttrs first, then the value-indexed attributes
// that are zoned automatically). Empty when none are configured. Diagnostic only -- it is how `.indexes` on an archive can show which range queries prune
// whole segments rather than only postings.
func (c *Collection) ZoneAttrs() []string {
	if !c.hasZones.Load() || len(c.shards) == 0 {
		return nil
	}
	sh := c.shards[0] // every shard carries the same zone-attribute list
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	names := make([]string, 0, len(sh.zoneAttrs))
	for _, za := range sh.zoneAttrs {
		names = append(names, za.name)
	}
	return names
}

// topLevelNames drops the nested paths from a list of configured index names. A zone map
// holds one [min,max] per top-level attribute of a segment, so a path has nothing to put in
// one -- and zonePrune declines a nested probe for the same reason.
func topLevelNames(names []string) []string {
	out := names[:0:0]
	for _, n := range names {
		if splitAttrPath(n) == nil {
			out = append(out, n)
		}
	}
	return out
}

// addZoneAttrs extends the zone-mapped attribute set of an append-only collection with
// names not already covered, so a value index added at RUNTIME gets whole-segment pruning
// too (construction wires ZoneAttrs + ValueAttrs together; see New). Segments already
// sealed keep the zone map they were sealed with -- a nil entry simply never prunes -- so
// the new attribute starts pruning from the next segment sealed, or across the whole
// archive after a Rewrite. No-op unless the collection is append-only.
func (c *Collection) addZoneAttrs(names []string) {
	if len(names) == 0 {
		return
	}
	for _, sh := range c.shards {
		sh.mu.Lock()
		seen := make(map[uint32]struct{}, len(sh.zoneAttrs))
		for _, za := range sh.zoneAttrs {
			seen[za.id] = struct{}{}
		}
		for _, n := range names {
			id := c.intern.Intern(n)
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			sh.zoneAttrs = append(sh.zoneAttrs, zoneAttr{name: n, id: id})
		}
		sh.mu.Unlock()
	}
	c.hasZones.Store(true)
}

// sealZones computes and installs zones for a segment that has just stopped being the
// active append target. No-op unless zone attributes are configured. Caller holds the
// shard write lock.
func (sh *shard) sealZones(seg *segment) {
	if seg == nil || len(sh.zoneAttrs) == 0 || seg.zones != nil {
		return
	}
	// nil collection: the segment being sealed is the active append target, which is whole-record by
	// construction (only sealed segments are columnarized), so no reassembly can be needed here.
	var prof *profileAcc
	if attr := sh.profileAttr(); attr != "" {
		prof = &profileAcc{attr: attr}
	}
	seg.zones = computeSegZonesProfiled(nil, seg, seg.used, sh.zoneAttrs, sh.zoneInline, sh.sealsName, prof)
	// recvMin/recvMax: the segment is sealed now, and an append-only segment is written over
	// a window ending now. Both ends are stamped with the seal instant rather than the
	// window's -- the store keeps no clock of its own on the append path, and the value is
	// read only to tell a source stamping ITS OWN clock from one deriving from the record.
	if prof != nil {
		now := int64(nowMillis() / 1000)
		seg.profile = prof.finish(sh.profileBucketBytes(), now, now)
	}
}
