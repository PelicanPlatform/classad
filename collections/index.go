package collections

import (
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/RoaringBitmap/roaring/v2"

	"github.com/PelicanPlatform/classad/collections/wire"
)

// Value/categorical indexing is per SEGMENT. Segments are append-only and
// immutable once written, so a segment's index is built by scanning its records
// once (extracting each configured attribute's value and recording the record's
// offset in a roaring bitmap keyed by value) and then never mutated. Supersession
// and scan-exactly-once fall out of the existing MVCC visibility check
// (seq <= S0 < supersededBySeq): an update writes a new record (indexed in a
// newer segment) and the stale version is filtered out at query time, so the
// index needs no per-update maintenance.
//
// An index need not cover every record: it covers offsets [0, upto). A query
// consults the index for [0, upto) and full-scans the remaining tail, so a stale
// or partial index is always correct, just less selective. Indexes are (re)built
// on a schedule the caller controls (Reindex), independently of writes and
// compaction. Between reindexes an indexed read extends the index of a writable
// segment whose uncovered tail has grown (catchUpIndexes, index_extend.go) rather
// than walking every record written since.

// indexSpec is the collection's configured indexes: interned attribute ids
// partitioned into categorical (string) and value (numeric). It is immutable once
// built and published via Collection.spec (an atomic.Pointer); AddIndex/DropIndex
// swap in a new spec with an incremented gen. A segIndex records the gen it was
// built under, so Reindex can tell a stale index (built before an add/drop) from a
// current one. Shared read-only across shards and segments.
type indexSpec struct {
	// gen identifies the index CONFIGURATION, so a segment's stored index can be told apart
	// from one built under a different one. It is a signature over the indexed (id, kind)
	// set rather than a counter: a counter lives only in memory and restarts at zero, which
	// made a segment indexed under one configuration look current under an unrelated one --
	// and made every restart after a configuration change re-index the whole store, because
	// the reset counter matched nothing on disk.
	gen    uint64
	catIDs []uint32
	valIDs []uint32
	cat    map[uint32]struct{}
	val    map[uint32]struct{}

	// Inline (persistent) collections have no intern table, so attribute ids are
	// assigned synthetically here and records' values are looked up by name. In
	// interned mode these are zero/nil and id == the global intern id. Indexes on a
	// persistent collection are in-memory only and rebuilt on recovery.
	inline   bool
	names    map[uint32]string // id -> attribute name (inline only)
	nameToID map[string]uint32 // folded name -> id (inline only)

	// auto marks indexes created by the auto-tuner (AutoTune) rather than by a human
	// (Options at New, or an explicit AddIndex). The memory-budget trimmer only ever
	// drops auto indexes, so a human-created index is never removed automatically.
	auto map[uint32]struct{}

	// comps are the configured composite (multi-column) indexes, ordered by tuple identity
	// so a build is deterministic.
	comps []compositeSpec

	// compOnly are the attributes that exist in this spec ONLY to be composite components:
	// id -> the component's kind (true categorical, false value). They carry no postings of
	// their own -- nothing is in cat or val for them, no catPostings/valPostings is built,
	// and no sidecar attribute directory entry is written -- so every single-attribute index
	// path must read them as NOT INDEXED and fall back to the scan. Only the composite path
	// may use one.
	//
	// That is the whole of what this map buys, and it buys two things the composite cannot
	// do without. The component's KIND has to be fixed at configuration time, because the
	// record side and the probe side must encode a component identically and a kind inferred
	// from observed values would make them disagree; with no index of its own there is
	// nowhere else for the kind to come from. And probe planning resolves an attribute only
	// if the spec knows it, so without an entry here `ProcId == 3` never becomes a probe at
	// all and the composite is never even offered the conjunction.
	//
	// A single-attribute path that read the ABSENT postings of one of these as "no record
	// holds that value" would silently drop rows, so the paths that could -- coversProbe,
	// statsFor, bloomAbsent, probeOffsets, the skip and estimate logic -- each refuse a
	// component-only probe explicitly rather than relying on a missing map entry.
	compOnly map[uint32]bool
	// compOnlyIDs is compOnly's keys in configuration order, so the signature is stable.
	compOnlyIDs []uint32

	// paths holds, for the ids that index a NESTED PATH, the components of that path.
	//
	// KEY REPRESENTATION. A path index is configured by writing the path as the query writes
	// it -- ValueAttrs: ["Res.Mem"] -- and is keyed by the id the WHOLE dotted string resolves
	// to, exactly as a top-level attribute is keyed by the id of its name: interned for an
	// interned collection, hashed for an inline one. Nothing about the id space, the sidecar
	// format, the spec signature or the segment index changes; a path is just another key.
	//
	// The alternative was a structural key -- hashing the components with a separator no
	// attribute name can hold -- which would make a path id unmistakable on its own. It is not
	// available here: in interned mode an id IS an intern-table id, a small sequence number,
	// and a hashed key would collide with a real attribute's id rather than stand apart from
	// one. So the id cannot carry the distinction, and this map does.
	//
	// What the map buys is a SHAPE CHECK on every resolution. An ad may carry an attribute
	// literally named "Res.Mem" -- the ClassAd language does not forbid it and the Go API does
	// not either -- and that attribute's id is this path's id. Answering a path probe from that
	// attribute's postings, or a probe on that attribute from the path's, would return a
	// candidate set missing records that match. So an entry here means "this id is the path,
	// not the attribute": a flat index on a name that already means a path is refused, a path
	// whose id already means an attribute is refused, and at query time a probe whose shape
	// disagrees with the spec declines to a scan. A collision costs selectivity, never rows.
	paths map[uint32]attrPath

	// texts are the configured full-text indexes, ordered by key (see textindex.go).
	texts []textSpec
}

// attrPath is a nested attribute path an index is keyed on: `Res.Mem` is {"Res","Mem"}.
type attrPath struct {
	// comps are the components as configured. Attribute names are case-insensitive, so they
	// are compared folded; they are kept as written for the name a lookup by dictionary needs.
	comps []string
	// ids are comps interned in the collection's global table, for reading an id-keyed record.
	// Nil for an inline (persistent) spec, which has no such table and reads records by name.
	ids []uint32
}

// splitAttrPath splits a configured index name into path components, or returns nil when the
// name is a plain top-level attribute. A dot is what makes it a path -- the same thing that
// makes `Res.Mem` a select in a query -- so an attribute whose NAME contains a dot cannot be
// indexed as itself. That is the cost of configuring paths in the syntax queries use, and it
// is paid by a name nothing in HTCondor produces; the alternative, a second option list, puts
// the same ambiguity in front of every caller instead of behind this one line.
func splitAttrPath(name string) []string {
	if !strings.Contains(name, ".") {
		return nil
	}
	comps := strings.Split(name, ".")
	for _, c := range comps {
		if c == "" {
			return nil // ".x", "x.", "a..b": not a path anyone can mean
		}
	}
	return comps
}

// setShape records what id means in this spec -- a top-level attribute (p nil) or a nested
// path -- and reports whether that agrees with what it already meant. It is false only when
// one id would have to mean both, which happens when an ad carries an attribute literally
// named like a configured path. The caller then leaves that index out, as inlineID does for a
// hash collision: the attribute reads as unindexed and its queries scan.
//
// No configuration reaches the conflict today -- a dotted name always configures a path, so
// nothing asks for the plain attribute of that name -- but this is where the invariant
// probeAttrID relies on is established, and it is cheaper to hold here than to re-derive at
// every resolution.
func (s *indexSpec) setShape(id uint32, p *attrPath) bool {
	have, isPath := s.paths[id]
	if p == nil {
		return !isPath
	}
	if isPath {
		return samePath(have.comps, p.comps)
	}
	if s.catHas(id) || s.valHas(id) {
		return false // already indexed as a top-level attribute of that name
	}
	if s.paths == nil {
		s.paths = map[uint32]attrPath{}
	}
	s.paths[id] = *p
	return true
}

// samePath compares two paths component by component, case-insensitively as attribute names
// compare.
func samePath(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !strings.EqualFold(a[i], b[i]) {
			return false
		}
	}
	return true
}

// indexID resolves a configured index name to its key id, recording its shape. intern is nil
// for an inline spec, which derives ids from the name itself. ok is false when the name
// cannot be indexed in this spec -- an id collision, in either of its two forms.
func (s *indexSpec) indexID(intern *wire.InternTable, name string) (uint32, bool) {
	var id uint32
	if intern == nil {
		var ok bool
		if id, ok = s.inlineID(name); !ok {
			return 0, false
		}
	} else {
		id = intern.Intern(name)
	}
	comps := splitAttrPath(name)
	if comps == nil {
		return id, s.setShape(id, nil)
	}
	p := attrPath{comps: comps}
	if intern != nil {
		// The components are interned too: inside an id-keyed ad a nested record's members are
		// keyed the way the enclosing ad's attributes are, so descending the path means looking
		// up each component's interned id.
		p.ids = make([]uint32, len(comps))
		for i, c := range comps {
			p.ids[i] = intern.Intern(c)
		}
	}
	return id, s.setShape(id, &p)
}

// compositeFor returns the configured composite with this tuple identity.
func (s *indexSpec) compositeFor(key string) (compositeSpec, bool) {
	for _, cs := range s.comps {
		if cs.key == key {
			return cs, true
		}
	}
	return compositeSpec{}, false
}

// isAuto reports whether the index on id was created by the auto-tuner.
func (s *indexSpec) isAuto(id uint32) bool {
	if s == nil || s.auto == nil {
		return false
	}
	_, ok := s.auto[id]
	return ok
}

func (s *indexSpec) catHas(id uint32) bool { _, ok := s.cat[id]; return ok }
func (s *indexSpec) valHas(id uint32) bool { _, ok := s.val[id]; return ok }

// compOnlyHas reports whether id is a component-only attribute and, if so, its kind.
func (s *indexSpec) compOnlyHas(id uint32) (cat, ok bool) {
	if s == nil || s.compOnly == nil {
		return false, false
	}
	cat, ok = s.compOnly[id]
	return cat, ok
}

// componentKind is the kind a composite must encode id with, from whichever registration
// gives id a kind: its own index, or its component-only declaration. An index of its own
// wins, so promoting a component-only attribute to a real index (AddIndex) re-kinds the
// composite rather than leaving two answers in play -- addIndex drops the component-only
// entry for exactly that reason.
func (s *indexSpec) componentKind(id uint32) (cat, ok bool) {
	if s.catHas(id) {
		return true, true
	}
	if s.valHas(id) {
		return false, true
	}
	return s.compOnlyHas(id)
}

// addCompOnly registers id as a component-only attribute of kind cat. An attribute already
// indexed in its own right is left alone: its index already fixes its kind, and shadowing it
// here would give componentKind two answers.
func (s *indexSpec) addCompOnly(id uint32, cat bool) {
	if s.catHas(id) || s.valHas(id) {
		return
	}
	if _, dup := s.compOnly[id]; dup {
		return
	}
	if s.compOnly == nil {
		s.compOnly = map[uint32]bool{}
	}
	s.compOnly[id] = cat
	s.compOnlyIDs = append(s.compOnlyIDs, id)
}

// dropCompOnly removes id's component-only registration, if it has one.
func (s *indexSpec) dropCompOnly(id uint32) {
	if _, ok := s.compOnly[id]; !ok {
		return
	}
	delete(s.compOnly, id)
	out := s.compOnlyIDs[:0]
	for _, x := range s.compOnlyIDs {
		if x != id {
			out = append(out, x)
		}
	}
	s.compOnlyIDs = out
}

// setComponentAttrs registers the attributes that are to be composite components and nothing
// else, resolving each name the way an indexed name resolves (so a dotted name is a nested
// path here too). Called before setComposites, which resolves the tuples against them.
//
// An attribute named in both lists is categorical, matching AddIndex's rule for an attribute
// given as both kinds; one that is already indexed in its own right is ignored, because its
// own index already settles its kind.
func (s *indexSpec) setComponentAttrs(intern *wire.InternTable, catNames, valNames []string) {
	for _, name := range catNames {
		if id, ok := s.indexID(intern, name); ok {
			s.addCompOnly(id, true)
		}
	}
	for _, name := range valNames {
		id, ok := s.indexID(intern, name)
		if !ok {
			continue
		}
		if c, have := s.compOnlyHas(id); have && c {
			continue // already declared categorical
		}
		s.addCompOnly(id, false)
	}
	s.gen = s.signature()
}

// isAutoName reports whether the index on the named attribute is auto-created, resolving
// the name to an id in either index mode (inline by folded name, interned by id).
func (s *indexSpec) isAutoName(c *Collection, name string) bool {
	fold := strings.ToLower(name)
	var id uint32
	var ok bool
	if s.inline {
		id, ok = s.nameToID[fold]
	} else {
		id, ok = c.intern.LookupID(fold)
	}
	return ok && s.isAuto(id)
}

// equalAuto reports whether two specs mark the same ids auto, so an add/drop that only
// touches provenance is still detected as a change.
func (s *indexSpec) equalAuto(o *indexSpec) bool {
	if len(s.auto) != len(o.auto) {
		return false
	}
	for id := range s.auto {
		if _, ok := o.auto[id]; !ok {
			return false
		}
	}
	return true
}

// inlineID returns the id for name, derived from the name itself. ok is false when the id
// collides with a different attribute already in this spec, in which case the caller must
// leave that attribute unindexed.
//
// Deriving the id from the name rather than assigning a sequence number is a correctness
// requirement, not tidiness. Ids were positional -- 0,1,2 in the order of the persisted name
// list -- so DROPPING an index shifted every later attribute's id on the next restart, while
// spec.gen (which is not persisted) reset to 0 and made stale sidecars look current again. A
// sidecar written before the drop would then be read with its id 0 meaning one attribute and
// the spec's id 0 meaning another. Candidates are re-verified against the real predicate, so
// that surfaced not as wrong rows but as MISSING ones.
//
// With the id following the name, an old sidecar's ids either mean the same attributes they
// always did or match nothing in the current spec -- in which case the attribute reads as
// uncovered and that segment is scanned. Wrong is not among the outcomes.
func (s *indexSpec) inlineID(name string) (uint32, bool) {
	fold := strings.ToLower(name)
	if id, ok := s.nameToID[fold]; ok {
		return id, true
	}
	id := inlineAttrID(fold)
	if have, taken := s.names[id]; taken && !strings.EqualFold(have, fold) {
		// Two attribute names hashing together. Astronomically unlikely, and silently
		// aliasing them would mean one attribute's index answering for the other, so
		// refuse: the attribute stays unindexed and its queries scan.
		return 0, false
	}
	s.nameToID[fold] = id
	s.names[id] = name
	return id, true
}

// inlineAttrID hashes a folded attribute name to its id (FNV-1a, 32-bit -- the width the
// sidecar stores attribute ids in).
func inlineAttrID(fold string) uint32 {
	const (
		offset32 = 2166136261
		prime32  = 16777619
	)
	h := uint32(offset32)
	for i := 0; i < len(fold); i++ {
		h ^= uint32(fold[i])
		h *= prime32
	}
	return h
}

// attrNode returns the value node for the attribute with id id in ad, reading it by
// name for an inline record or by interned id otherwise.
func (s *indexSpec) attrNode(ad wire.Ad, id uint32, dict *segDictHandle) ([]byte, bool) {
	if dict != nil {
		// Interned segment: the record carries segment-local ids. Resolve the indexed
		// attribute's name (always available -- a persistent collection uses an inline spec)
		// to this segment's local id, then read it.
		if localid, ok := dict.segIDOf(s.names[id]); ok {
			return ad.Lookup(uint32(localid)) //idspace:translate a dictionary-keyed record is keyed by the segID
		}
		return nil, false
	}
	if s.inline {
		return ad.LookupByName(s.names[id])
	}
	return ad.Lookup(id)
}

// idxNodeState says what an index found where one of its entries points.
type idxNodeState uint8

const (
	// idxAbsent: the ad holds nothing there, so the value is UNDEFINED. The record posts
	// nothing and is not an exception -- which is what lets `attr is undefined` be answered
	// as "everything but the posted records".
	idxAbsent idxNodeState = iota
	// idxValue: node holds what is stored there, to be classified as a literal or not.
	idxValue
	// idxUnknown: something is there, but the index cannot say what it evaluates to. The
	// record goes in the exception set, which every candidate set unions in.
	idxUnknown
)

// indexNode resolves what the index entry for id is about in this record: the attribute
// itself, or the nested path id is keyed on.
func (s *indexSpec) indexNode(ad wire.Ad, id uint32, dict *segDictHandle) ([]byte, idxNodeState) {
	if p, ok := s.paths[id]; ok {
		return s.pathNode(ad, p, dict)
	}
	node, ok := s.attrNode(ad, id, dict)
	if !ok {
		return nil, idxAbsent
	}
	return node, idxValue
}

// pathNode walks a nested path to the node holding its value, classifying what it finds the
// way the EVALUATOR would read it -- which for a select is not the way a top-level attribute
// reads.
//
//   - The root attribute absent makes the whole select UNDEFINED (`[Other=1]` has no `Res`, so
//     `Res.Mem` is undefined), the one case that is a true absence.
//   - A root that is not a record literal is not absence: selecting a member of an integer, a
//     string or a list is an ERROR or a list, and `Res.Mem =!= undefined` is TRUE for both. A
//     record left out of the postings AND out of the exceptions would be dropped from that
//     query's candidates, so it goes in the exceptions.
//   - A member MISSING from a record that is there is the subtle one: a select chains to the
//     enclosing ad, so `[ Mem = 4096; Res = [ Other = 1 ] ]` has `Res.Mem` = 4096, not
//     undefined. What the path evaluates to is then a question about an attribute the index
//     entry is not keyed on, so the index declines to answer it and the record becomes an
//     exception. Reading it as absent would be the one unsound choice available.
//
// A root that is an unevaluated expression is an exception for the same reason a top-level
// one is: it may evaluate to anything, including the probe's value.
func (s *indexSpec) pathNode(ad wire.Ad, p attrPath, dict *segDictHandle) ([]byte, idxNodeState) {
	node, ok := s.compNode(ad, p, 0, dict)
	if !ok {
		return nil, idxAbsent
	}
	for i := 1; i < len(p.comps); i++ {
		if wire.ClassifyNode(node) != wire.ClassRecord {
			return nil, idxUnknown
		}
		m, ok := s.recordMember(node, p, i, dict)
		if !ok {
			return nil, idxUnknown // missing from the record: the select chains out of it
		}
		node = m
	}
	return node, idxValue
}

// compNode reads the path's root attribute, in whichever encoding this record carries (see
// attrNode, which does the same for a top-level index entry).
func (s *indexSpec) compNode(ad wire.Ad, p attrPath, i int, dict *segDictHandle) ([]byte, bool) {
	if dict != nil {
		localid, ok := dict.segIDOf(p.comps[i])
		if !ok {
			return nil, false // the segment's dictionary never saw the name: no record has it
		}
		return ad.Lookup(uint32(localid)) //idspace:translate a dictionary-keyed record is keyed by the segID
	}
	if s.inline {
		return ad.LookupByName(p.comps[i])
	}
	return ad.Lookup(p.ids[i])
}

// recordMember reads component i out of a nested record node, whose members are keyed the way
// the enclosing record's attributes are.
func (s *indexSpec) recordMember(node []byte, p attrPath, i int, dict *segDictHandle) ([]byte, bool) {
	if dict != nil {
		localid, ok := dict.segIDOf(p.comps[i])
		if !ok {
			return nil, false
		}
		return wire.RecordMemberID(node, uint32(localid)) //idspace:translate a dictionary-keyed record is keyed by the segID
	}
	if s.inline {
		return wire.RecordMemberName(node, p.comps[i])
	}
	return wire.RecordMemberID(node, p.ids[i])
}

// any reports whether this spec can narrow anything. A composite counts on its own: with
// every component declared component-only there is no catIDs/valIDs entry anywhere, and
// without this the planner would decline the query before the composite was ever offered it.
func (s *indexSpec) any() bool {
	return s != nil && (len(s.catIDs) > 0 || len(s.valIDs) > 0 || len(s.comps) > 0 || len(s.texts) > 0)
}

// newIndexSpec resolves configured attribute names to interned ids (gen 0). A name holding a
// dot configures an index on that nested path (see splitAttrPath).
func newIndexSpec(intern *wire.InternTable, catNames, valNames []string) *indexSpec {
	s := &indexSpec{cat: map[uint32]struct{}{}, val: map[uint32]struct{}{}}
	for _, name := range catNames {
		id, ok := s.indexID(intern, name)
		if !ok {
			continue
		}
		if _, dup := s.cat[id]; !dup {
			s.cat[id] = struct{}{}
			s.catIDs = append(s.catIDs, id)
		}
	}
	for _, name := range valNames {
		id, ok := s.indexID(intern, name)
		if !ok {
			continue
		}
		if _, dup := s.val[id]; !dup {
			s.val[id] = struct{}{}
			s.valIDs = append(s.valIDs, id)
		}
	}
	s.gen = s.signature()
	return s
}

// clone returns a deep copy carrying the same gen (callers bump it after mutating).
// signature derives gen from the indexed set. Stable across processes because attribute ids
// are derived from their names (see inlineAttrID), so the same configuration always yields
// the same value and a different one essentially never does.
func (s *indexSpec) signature() uint64 {
	cat := append([]uint32(nil), s.catIDs...)
	val := append([]uint32(nil), s.valIDs...)
	sort.Slice(cat, func(i, j int) bool { return cat[i] < cat[j] })
	sort.Slice(val, func(i, j int) bool { return val[i] < val[j] })
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	h := uint64(offset64)
	mix := func(v uint64) {
		for i := 0; i < 8; i++ {
			h ^= (v >> (8 * i)) & 0xff
			h *= prime64
		}
	}
	for _, id := range cat {
		mix(uint64(id))
	}
	mix(^uint64(0)) // separator, so {cat:[1],val:[]} and {cat:[],val:[1]} differ
	for _, id := range val {
		mix(uint64(id))
	}
	// Composites join the signature so that adding or dropping one marks every segment's
	// index stale, exactly as adding an attribute does -- a sealed sidecar carries its
	// composites (v11), so it has to be rebuilt when the tuple set moves on.
	//
	// A spec with NO composite contributes nothing here, so the composite set cannot move
	// the signature of a configuration that has none. That is deliberate: mixing an empty
	// tuple set in would give every such configuration a different signature from the one
	// its sidecars were written under, and every sidecar on disk would read as stale --
	// re-indexing a whole archive for a feature it does not use.
	if len(s.comps) > 0 {
		keys := make([]string, 0, len(s.comps))
		for _, cs := range s.comps {
			keys = append(keys, cs.key)
		}
		sort.Strings(keys)
		mix(^uint64(0))
		for _, k := range keys {
			for i := 0; i < len(k); i++ {
				h ^= uint64(k[i])
				h *= prime64
			}
			mix(^uint64(0))
		}
	}
	if len(s.compOnly) > 0 {
		// The component-only attributes and their kinds, under their own separator. A
		// component's kind decides how every record's value is folded into the composite
		// key, so two configurations differing only in a component's kind describe
		// different postings and must not share a generation -- the tuple ids in the
		// composite keys above do not carry the kind.
		//
		// Only when there ARE component-only attributes, for the reason the composite and
		// path sets are conditional: a configuration without them must sign exactly as it
		// did before they existed, or every sidecar on disk reads as stale.
		mix(^uint64(2))
		ids := append([]uint32(nil), s.compOnlyIDs...)
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		for _, id := range ids {
			mix(uint64(id))
			if s.compOnly[id] {
				mix(1)
			} else {
				mix(0)
			}
		}
	}
	if len(s.paths) > 0 {
		// The path ids again, under their own separator: the same id means a different index
		// depending on whether it is keyed on an attribute or on a path, and a sidecar built
		// under one must not read as current under the other.
		//
		// Only when there ARE paths, so a configuration without them signs exactly as it did
		// before path indexes existed. Mixing the separator unconditionally would change every
		// gen in the world, and every sidecar on disk would read as stale and be rebuilt on
		// the first Reindex after an upgrade -- correct, but a whole-store reindex nobody
		// asked for.
		mix(^uint64(1))
		paths := make([]uint32, 0, len(s.paths))
		for id := range s.paths {
			paths = append(paths, id)
		}
		sort.Slice(paths, func(i, j int) bool { return paths[i] < paths[j] })
		for _, id := range paths {
			mix(uint64(id))
		}
	}
	if len(s.texts) > 0 {
		// The text indexes by key, under their own separator, and only when there are any, so
		// a configuration without one signs exactly as it did before text indexes existed.
		mix(^uint64(3))
		for _, ts := range s.texts {
			for i := 0; i < len(ts.key); i++ {
				h ^= uint64(ts.key[i])
				h *= prime64
			}
			mix(^uint64(0))
		}
	}
	return h
}

func (s *indexSpec) clone() *indexSpec {
	n := &indexSpec{
		gen:    s.gen,
		catIDs: append([]uint32(nil), s.catIDs...),
		valIDs: append([]uint32(nil), s.valIDs...),
		cat:    make(map[uint32]struct{}, len(s.cat)),
		val:    make(map[uint32]struct{}, len(s.val)),
		inline: s.inline,
	}
	for id := range s.cat {
		n.cat[id] = struct{}{}
	}
	for id := range s.val {
		n.val[id] = struct{}{}
	}
	if s.auto != nil {
		n.auto = make(map[uint32]struct{}, len(s.auto))
		for id := range s.auto {
			n.auto[id] = struct{}{}
		}
	}
	n.comps = append([]compositeSpec(nil), s.comps...)
	n.texts = append([]textSpec(nil), s.texts...)
	if s.compOnly != nil {
		n.compOnly = make(map[uint32]bool, len(s.compOnly))
		for id, cat := range s.compOnly {
			n.compOnly[id] = cat
		}
		n.compOnlyIDs = append([]uint32(nil), s.compOnlyIDs...)
	}
	if s.paths != nil {
		n.paths = make(map[uint32]attrPath, len(s.paths))
		for id, p := range s.paths {
			n.paths[id] = p
		}
	}
	if s.inline {
		n.names = make(map[uint32]string, len(s.names))
		n.nameToID = make(map[string]uint32, len(s.nameToID))
		for id, name := range s.names {
			n.names[id] = name
		}
		for name, id := range s.nameToID {
			n.nameToID[name] = id
		}
	}
	return n
}

// newInlineIndexSpec builds an inline (persistent) index spec, assigning each
// distinct attribute a synthetic id and recording its name for by-name value lookup.
// Mirrors newIndexSpec's categorical/value partitioning.
func newInlineIndexSpec(catNames, valNames []string) *indexSpec {
	s := &indexSpec{
		inline:   true,
		cat:      map[uint32]struct{}{},
		val:      map[uint32]struct{}{},
		names:    map[uint32]string{},
		nameToID: map[string]uint32{},
	}
	for _, name := range catNames {
		id, ok := s.indexID(nil, name)
		if !ok {
			continue
		}
		if _, dup := s.cat[id]; !dup {
			s.cat[id] = struct{}{}
			s.catIDs = append(s.catIDs, id)
		}
	}
	for _, name := range valNames {
		id, ok := s.indexID(nil, name)
		if !ok {
			continue
		}
		if _, isCat := s.cat[id]; isCat {
			continue // an attr indexed as both: categorical wins (matches AddIndex)
		}
		if _, dup := s.val[id]; !dup {
			s.val[id] = struct{}{}
			s.valIDs = append(s.valIDs, id)
		}
	}
	s.gen = s.signature()
	return s
}

// equalIDs reports whether two specs index exactly the same attribute ids in the
// same buckets (order-insensitive), i.e. an add/drop would be a no-op.
func (s *indexSpec) equalIDs(o *indexSpec) bool {
	if len(s.cat) != len(o.cat) || len(s.val) != len(o.val) || len(s.comps) != len(o.comps) {
		return false
	}
	if len(s.texts) != len(o.texts) {
		return false
	}
	for i := range s.texts {
		if s.texts[i].key != o.texts[i].key {
			return false
		}
	}
	if len(s.compOnly) != len(o.compOnly) {
		return false
	}
	for id, cat := range s.compOnly {
		if c, ok := o.compOnly[id]; !ok || c != cat {
			return false
		}
	}
	for i, cs := range s.comps {
		if cs.key != o.comps[i].key {
			return false
		}
	}
	for id := range s.cat {
		if _, ok := o.cat[id]; !ok {
			return false
		}
	}
	for id := range s.val {
		if _, ok := o.val[id]; !ok {
			return false
		}
	}
	return true
}

// catPostings / valPostings map an attribute value to the bitmap of record offsets
// (within one segment) that hold it, plus an exceptions bitmap for records whose
// value is present but not the expected literal type.
type catPostings struct {
	post map[string]*roaring.Bitmap // folded (lower-cased) value -> offsets; serves ==/!=/in
	// exact / exactCase together answer =?= and =!= (case-sensitive) without doubling
	// memory in the common case. exactCase maps a folded key to its single exact-case
	// spelling for a *case-uniform* bucket (all its records share one spelling); the
	// empty string marks "spelling == folded key" (already lower-case), so post's bitmap
	// is reused directly. A folded key absent from exactCase is a multi-variant bucket,
	// and exact holds a per-exact-spelling bitmap for it. So exact is populated only for
	// the rare buckets that mix case; case-uniform buckets store just a small string.
	exact     map[string]*roaring.Bitmap
	exactCase map[string]string
	// keys is post's keys in ascending order, for the prefix probes -- the categorical
	// counterpart of valPostings.sortedKeys, but built ON FIRST USE rather than at finish.
	// Sorting them eagerly cost 0.8ms -> 3.3ms to summarize one segment's postings for an
	// attribute with a distinct value per record, on the write path, for a probe shape most
	// queries never use. post is immutable once the index is finished and published, so the
	// order can be computed later and shared; keysOnce builds it and the pointer publishes
	// it to readers that have not gone through the Once (sizeBytes).
	keys     atomic.Pointer[[]string]
	keysOnce sync.Once
	exc      *roaring.Bitmap
	posted   *roaring.Bitmap // records that posted a literal value (for presence probes)
	stats    segStats        // filled by finishStats after all records are indexed
}
type valPostings struct {
	// post's keys are the values this attribute takes, and a key must therefore be usable
	// both as a map key and as a sort key. Every float64 is except NaN: it equals nothing
	// (not even itself), so a map keyed by it can never be read back and sort.Float64s
	// cannot place it. indexRecord keeps NaN out and puts the record in exc instead, so
	// every key here is a value a lookup and a boundary search can both find.
	post map[float64]*roaring.Bitmap
	// sortedKeys is post's keys in ascending order (filled by finishStats), so a range
	// probe boundary-searches to the matching run instead of scanning every key.
	sortedKeys []float64
	exc        *roaring.Bitmap
	posted     *roaring.Bitmap // records that posted a literal value (for presence probes)
	stats      segStats        // filled by finishStats after all records are indexed
}

// segIndex is one segment's immutable index. It covers records at offsets in
// [0, upto); the query full-scans anything at or beyond upto. specGen is the
// indexSpec generation it was built under, so Reindex can rebuild it when an
// add/drop has since changed the configured attributes.
type segIndex struct {
	upto    uint32
	specGen uint64
	all     *roaring.Bitmap         // offsets of all covered records (for `!=` = all minus value)
	cat     map[uint32]*catPostings // interned attr id -> postings
	val     map[uint32]*valPostings
	comp    map[string]*compPostings // composite tuple identity -> postings (see composite.go)
	text    map[string]*textPostings // text index key -> postings (see textindex.go)
}

// buildSegIndex scans a segment's records in [0, upto) and returns its index for
// the given spec. Reads immutable segment bytes only (no lock needed); decompresses
// each record to read the indexed attributes. It has no Collection dependency, so
// both the live store (Reindex) and the Archive build indexes with it.
// buildSegIndex indexes one segment's records up to upto.
//
// It takes the SEGMENT rather than its bytes because a record's stored bytes are its whole ad only
// when the segment is not columnarized; indexing the stored bytes of a columnarized segment would
// post only the attributes its schema does not cover, and an indexed query would then miss records
// that plainly match -- a wrong answer with a fast path in front of it.
func buildSegIndex(c *Collection, seg *segment, upto int, spec *indexSpec) *segIndex {
	si := indexSegRange(c, seg, 0, upto, spec)
	// Summarize each attribute's completed postings for segment-skip and
	// selectivity ordering (see segstats.go). One pass over the distinct values.
	si.finish()
	return si
}

// finish completes a freshly indexed segIndex: it collapses the case-uniform exact buckets and
// computes each attribute's summary stats. Nothing may be added to si afterwards.
func (si *segIndex) finish() {
	for _, cp := range si.cat {
		cp.finalizeExact()
		cp.finishStats()
	}
	for _, vp := range si.val {
		vp.finishStats()
	}
	for _, cp := range si.comp {
		cp.finishStats()
	}
	for _, tp := range si.text {
		tp.finish()
	}
}

// indexSegRange posts seg's records in [from, upto) into a new, UNFINISHED segIndex whose upto is
// upto: exact still holds every spelling, and no stats are computed. buildSegIndex finishes it
// as it stands; extendSegIndex merges it into an index of [0, from) first. from must be a record
// boundary (0, or an earlier index's upto).
func indexSegRange(c *Collection, seg *segment, from, upto int, spec *indexSpec) *segIndex {
	data, dict := seg.data, seg.dict.Load()
	si := &segIndex{
		upto:    uint32(upto),
		specGen: spec.gen,
		all:     roaring.New(),
		cat:     make(map[uint32]*catPostings, len(spec.catIDs)),
		val:     make(map[uint32]*valPostings, len(spec.valIDs)),
		comp:    make(map[string]*compPostings, len(spec.comps)),
		text:    make(map[string]*textPostings, len(spec.texts)),
	}
	for _, ts := range spec.texts {
		si.text[ts.key] = newTextPostings(ts)
	}
	for _, id := range spec.catIDs {
		si.cat[id] = &catPostings{
			post:   map[string]*roaring.Bitmap{},
			exact:  map[string]*roaring.Bitmap{},
			exc:    roaring.New(),
			posted: roaring.New(),
		}
	}
	for _, id := range spec.valIDs {
		si.val[id] = &valPostings{post: map[float64]*roaring.Bitmap{}, exc: roaring.New(), posted: roaring.New()}
	}
	for _, cs := range spec.comps {
		si.comp[cs.key] = &compPostings{spec: cs, post: map[string]*roaring.Bitmap{}, exc: roaring.New()}
	}
	var buf []byte
	dm := seg.damaged()
	walked := 0
	defer func() { c.recWalked.Add(int64(walked)) }()
	for off := from; off < upto; {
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
			// Not an ad: a time checkpoint, a delete marker, the segment's dictionary record or
			// its columnar payload. It must stay out of `all`, which is the universe the
			// complement probes subtract from (`absent`, `!=`, `isnt` are all-minus-posted), for
			// two reasons. It is never a candidate -- the scan drops it again on the way to the
			// visitor, so posting it only buys work. And `all` is also what the candidate
			// estimate counts, so a marker counted there reads as "a record that does not carry
			// the attribute": with time travel on, `attr is undefined` then scored in proportion
			// to how many checkpoints the clock happened to write, and once the estimate crossed
			// the pushdown gate the planner gave up the index for a query that is as selective as
			// ever.
			walked++
			off += int(total)
			continue
		}
		si.all.Add(o)
		if w, err := c.recordWireIn(seg, data, o, buf); err == nil {
			buf = w
			si.indexRecord(o, wire.Ad(w), spec, dict)
			for _, ts := range spec.texts {
				si.indexTextRecord(o, wire.Ad(w), spec, dict, c, ts)
			}
		} else {
			noteReadSkip(err) // left out of the postings: a query served by them will not find it
		}
		walked++
		off += int(total)
	}
	return si
}

// indexRecord adds record offset o to the postings for each configured attribute,
// classifying the attribute value as indexable, exceptional, or absent.
func (si *segIndex) indexRecord(o uint32, ad wire.Ad, spec *indexSpec, dict *segDictHandle) {
	for _, id := range spec.catIDs {
		cp := si.cat[id]
		node, st := spec.indexNode(ad, id, dict)
		if st == idxAbsent {
			continue
		}
		if st == idxUnknown {
			cp.exc.Add(o)
			continue
		}
		if lit, ok := wire.LiteralValue(node); ok && lit.Kind == wire.LitString {
			// ClassAd string == is case-insensitive; index under a folded key for
			// ==/!=/in, and also under the exact spelling for =?=/=!= (finalizeExact
			// later drops the exact bitmap wherever a bucket turns out case-uniform).
			addOffset(cp.post, strings.ToLower(lit.Str), o)
			addOffset(cp.exact, lit.Str, o)
			cp.posted.Add(o)
		} else if lit, ok := wire.LiteralValue(node); ok && lit.Kind == wire.LitBool {
			// Boolean capability flags (HasFileTransfer, HasSingularity, ...) are commonly
			// indexed categorically; post them under their canonical "true"/"false" key so
			// `attr == true` and truthiness-selectivity estimates resolve from the index
			// instead of falling into the (unindexed) exception set.
			s := "false"
			if lit.Bool {
				s = "true"
			}
			addOffset(cp.post, s, o)
			addOffset(cp.exact, s, o)
			cp.posted.Add(o)
		} else {
			cp.exc.Add(o)
		}
	}
	for _, id := range spec.valIDs {
		vp := si.val[id]
		node, st := spec.indexNode(ad, id, dict)
		if st == idxAbsent {
			continue
		}
		if st == idxUnknown {
			vp.exc.Add(o)
			continue
		}
		// scalarValue, not LiteralValue: a negative number written before the encoder folded it
		// into a signed literal is unary minus over a literal, and is posted as the number it is.
		// As an exception it was a candidate for every probe on the attribute and pushed every
		// selectivity estimate toward the whole segment.
		if lit, ok := scalarValue(node); ok {
			switch lit.Kind {
			case wire.LitInt:
				addOffset(vp.post, float64(lit.Int), o)
				vp.posted.Add(o)
			case wire.LitReal:
				if math.IsNaN(lit.Real) {
					// A NaN cannot be a map key and cannot be a sort key, so it cannot be a
					// posting. `NaN != NaN`, so the map inserts a FRESH entry for every NaN
					// posted and then finds none of them again -- post[NaN] is always nil, which
					// is what nil-dereferenced the stats pass -- and sort.Float64s gives a NaN no
					// position, so even a posting that survived would be unreachable to the
					// boundary search that serves ranges. A posting nothing can look up is worse
					// than no posting.
					//
					// So a NaN goes to exc, with the strings and the expressions, rather than to
					// posted: exc says "the index cannot reason about this record's value", which
					// is the whole truth about a NaN. Every candidate set unions exc in and a
					// non-zero exc forbids a segment skip, so the record stays a candidate for
					// every probe however the planner pushes it down, and the caller re-verifies
					// it. The price is that a presence probe treats it as a candidate instead of
					// deciding it -- a superset, which is re-verified too.
					//
					// +/-Inf is a totally ordered float64 that keys and sorts fine; it is NOT
					// swept in here and keeps taking the normal posting path.
					vp.exc.Add(o)
					continue
				}
				addOffset(vp.post, lit.Real, o)
				vp.posted.Add(o)
			case wire.LitBool:
				f := 0.0
				if lit.Bool {
					f = 1
				}
				addOffset(vp.post, f, o)
				vp.posted.Add(o)
			default: // string / undefined / error literal
				vp.exc.Add(o)
			}
		} else {
			vp.exc.Add(o) // list / record / computed expression
		}
	}
	for _, cs := range spec.comps {
		si.indexCompositeRecord(o, ad, spec, dict, cs)
	}
}

// indexCompositeRecord posts record o under one composite's tuple key, classifying the
// record exactly as the components' own indexes classify it (see composite.go):
//
//   - every component a key the component's index could post -> the tuple posting;
//   - some component the index cannot classify (idxUnknown, or a value its own index would
//     make an exception: an expression, a NaN, a string where a number was expected) -> the
//     composite's exception set, because the index cannot tell whether the record matches;
//   - some component ABSENT -> neither. An equality on an attribute the ad does not carry
//     is UNDEFINED, so the conjunction cannot be TRUE, and the single-attribute equality
//     path (post | exc) leaves such a record out for the same reason.
//
// It reads each component through indexNode, so a component keyed on a nested path is
// resolved and classified exactly as its own index resolves and classifies it.
func (si *segIndex) indexCompositeRecord(o uint32, ad wire.Ad, spec *indexSpec, dict *segDictHandle, cs compositeSpec) {
	cp := si.comp[cs.key]
	if cp == nil {
		return
	}
	key := make([]byte, 0, 16*len(cs.ids))
	for i, id := range cs.ids {
		node, st := spec.indexNode(ad, id, dict)
		switch st {
		case idxAbsent:
			return // absent component
		case idxUnknown:
			cp.exc.Add(o)
			return
		}
		if cs.cats[i] {
			k, keyable := compositeCatKey(node)
			if !keyable {
				cp.exc.Add(o)
				return
			}
			key = appendCompStr(key, k)
			continue
		}
		f, keyable := compositeValKey(node)
		if !keyable {
			cp.exc.Add(o)
			return
		}
		key = appendCompFloat(key, f)
	}
	addOffset(cp.post, string(key), o)
}

// compositeCatKey folds a categorical component's value to the key its own catPostings
// would post it under: a string folded to lower case, a boolean to "true"/"false".
// Anything else is not keyable (the catPostings path puts it in exc).
func compositeCatKey(node []byte) (string, bool) {
	lit, ok := wire.LiteralValue(node)
	if !ok {
		return "", false
	}
	switch lit.Kind {
	case wire.LitString:
		return strings.ToLower(lit.Str), true
	case wire.LitBool:
		if lit.Bool {
			return "true", true
		}
		return "false", true
	}
	return "", false
}

// compositeValKey folds a value component to the float64 its own valPostings would post it
// under. A NaN is not keyable, for the reason valPostings refuses it: it is equal to
// nothing, so no lookup could find it again.
func compositeValKey(node []byte) (float64, bool) {
	lit, ok := scalarValue(node)
	if !ok {
		return 0, false
	}
	switch lit.Kind {
	case wire.LitInt:
		return float64(lit.Int), true
	case wire.LitReal:
		if math.IsNaN(lit.Real) {
			return 0, false
		}
		return lit.Real, true
	case wire.LitBool:
		if lit.Bool {
			return 1, true
		}
		return 0, true
	}
	return 0, false
}

// sortedKeys returns post's keys in ascending order, sorting them on first use. Safe to
// call from several readers at once; see the keys field.
func (cp *catPostings) sortedKeys() []string {
	cp.keysOnce.Do(func() {
		ks := make([]string, 0, len(cp.post))
		for k := range cp.post {
			ks = append(ks, k)
		}
		sort.Strings(ks)
		cp.keys.Store(&ks)
	})
	return *cp.keys.Load()
}

// finalizeExact collapses case-uniform buckets: for every folded key whose records
// all share one exact spelling, it records that spelling in exactCase (empty when it
// equals the folded key) and drops the now-redundant exact bitmap, so exact retains
// only genuinely mixed-case buckets. The common all-lower-case index ends with an
// empty exact map and a small exactCase of empty strings.
func (cp *catPostings) finalizeExact() {
	cp.exactCase = make(map[string]string, len(cp.post))
	byFold := make(map[string][]string, len(cp.exact))
	for e := range cp.exact {
		f := strings.ToLower(e)
		byFold[f] = append(byFold[f], e)
	}
	for f, es := range byFold {
		if len(es) != 1 {
			continue // mixed case: keep per-spelling bitmaps in exact
		}
		e := es[0]
		if e == f {
			cp.exactCase[f] = "" // already lower-case: reuse post[f]
		} else {
			cp.exactCase[f] = e
		}
		delete(cp.exact, e)
	}
}

// exactBitmap returns the offsets of records whose categorical value is exactly key
// (case-sensitive), or nil if none. It reuses the folded bitmap for case-uniform
// buckets and consults exact only for mixed-case ones.
func (cp *catPostings) exactBitmap(key string) *roaring.Bitmap {
	f := strings.ToLower(key)
	fb := cp.post[f]
	if fb == nil {
		return nil // no record has this value under any casing
	}
	if ec, ok := cp.exactCase[f]; ok {
		canon := f
		if ec != "" {
			canon = ec
		}
		if canon == key {
			return fb
		}
		return nil // records exist, but spelled with a different case
	}
	return cp.exact[key] // mixed-case bucket; nil if this exact spelling is absent
}

func addOffset[K comparable](m map[K]*roaring.Bitmap, k K, o uint32) {
	bm := m[k]
	if bm == nil {
		bm = roaring.New()
		m[k] = bm
	}
	bm.Add(o)
}
