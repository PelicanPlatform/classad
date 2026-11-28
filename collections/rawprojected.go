package collections

import (
	"iter"
	"slices"
	"strings"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections/vm"
	"github.com/PelicanPlatform/classad/collections/wire"
)

// ScanRawProjected is ScanRaw restricted to the projected attribute names,
// applied INSIDE the wire walk: the projection is resolved to interned ids once
// per scan, and each ad is walked as raw (id, node) pairs -- a non-projected
// attribute costs one id comparison and a TLV length hop, and is never name-
// resolved or rendered. For a typical monitoring projection (10-20 attributes of
// a several-hundred-attribute ad) this skips the overwhelming majority of the
// per-ad decode work that a decode-everything-then-filter projection pays.
//
// chaseRefs additionally resolves each emitted expression's attribute
// references against the same ad (transitively, per ad -- an "elevator" of
// linear passes that repeats only while new references surface), so a projected
// ad evaluates self-contained. HTCondor's query protocol sends exactly the
// requested attributes, so a protocol-compatible server passes false.
//
// It applies to both representations: an interned collection resolves references
// by id, a persistent (inline-name) one by name.
//
// redact strips private attributes exactly as ScanRawRedacted does. An empty
// projection means no attribute filter (the whole ad, matching QueryRawProject
// semantics upstream). Inline-name collections yield nothing, as with ScanRaw.
func (c *Collection) ScanRawProjected(projection []string, chaseRefs, redact bool) iter.Seq[RawAd] {
	return c.ScanRawProjectedStats(projection, chaseRefs, redact, nil)
}

// ScanRawProjectedStats is ScanRawProjected that also fills stats (may be nil) with the scan's
// work breakdown and, when stats.Phases is set, its phase timings.
func (c *Collection) ScanRawProjectedStats(projection []string, chaseRefs, redact bool, stats *ScanStats) iter.Seq[RawAd] {
	return func(yield func(RawAd) bool) {
		ph := stats.phases()
		m := ph.Mark()
		p := c.newRawProjector(projection, chaseRefs, redact)
		emit := c.yieldRawProjected(yield, p)
		// No query, so every record is a candidate for the columnar projection (see rawProjPlan).
		q := queryPlan{proj: c.rawProjPlan(projection, chaseRefs), sealed: sealedUseFor(redact), stats: stats, ph: ph}
		ph.Record(PhasePlan, m)
		for _, sh := range c.shards {
			if !c.scanShard(sh, q, emit) {
				return
			}
		}
	}
}

// QueryRawProjected is QueryRaw with the same in-walk projection as
// ScanRawProjected (see there for chaseRefs/redact).
func (c *Collection) QueryRawProjected(q *vm.Query, projection []string, chaseRefs, redact bool) iter.Seq[RawAd] {
	return c.QueryRawProjectedStats(q, projection, chaseRefs, redact, nil)
}

// QueryRawProjectedStats is QueryRawProjected that also fills stats (may be nil) with the
// per-scan work breakdown, for EXPLAIN ANALYZE. Iterate the returned sequence to completion (or
// stop early) before reading stats; a partial iteration leaves partial counts.
func (c *Collection) QueryRawProjectedStats(q *vm.Query, projection []string, chaseRefs, redact bool, stats *ScanStats) iter.Seq[RawAd] {
	return func(yield func(RawAd) bool) {
		ph := stats.phases()
		m := ph.Mark()
		p := c.newRawProjector(projection, chaseRefs, redact)
		proj := c.rawProjPlan(projection, chaseRefs)
		ph.Record(PhasePlan, m)
		c.scanQuery(c.newQueryPlan(q, proj, stats, redact), c.yieldRawProjected(yield, p))
	}
}

// rawProjPlan is the projection plan a raw projected scan hands the scan, so a record whose
// match did not need the whole ad (the query is constant, or the columns decided it) is built
// from the named columns instead of reassembled. nil for an empty projection, which means the
// whole ad.
//
// The plan names MyType and TargetType too: the projector lifts them into the RawAd from
// whatever ad it is handed, and an ad built from columns without them would come back typeless.
//
// Without chaseRefs the projector only renders the entries it keeps, and the narrowed ad holds
// every projected attribute the record has, so the narrowing cannot change a row. Under
// chaseRefs it resolves each emitted expression's references AGAINST THE AD IT IS GIVEN, and a
// narrowed ad lacks exactly the attributes the projection did not name. So the plan is marked
// as a closure plan: the scan keeps the columnar ad only when every reference its projected
// expressions reach is in it or is a projected attribute the record lacks (adClosed), and
// reassembles the rest. When the narrowed ad is closed, the closure over it is the closure over
// the whole record -- every attribute the walk can reach is in it, with the same bytes.
func (c *Collection) rawProjPlan(projection []string, chaseRefs bool) *projPlan {
	if len(projection) == 0 {
		return nil
	}
	proj := c.newProjPlan(append(slices.Clip(projection), rawTypeFieldNames...))
	if proj != nil {
		proj.closure = chaseRefs
	}
	return proj
}

// rawTypeFieldNames are the type fields every raw response lifts into RawAd;
// recorded as read demand so the hot set learns to front-load them.
var rawTypeFieldNames = []string{"MyType", "TargetType"}

// rawProjector is one projected scan's state: the base wanted-id set (resolved
// from the projection once) plus per-ad scratch recycled across every ad of the
// scan. Per-ad membership uses a generation counter (gen bumps each ad; slot ==
// gen means "this ad") so nothing is cleared between ads.
type rawProjector struct {
	c         *Collection
	chaseRefs bool
	redact    bool

	wantAll   bool   // empty projection: no attribute filter (redaction still applies)
	want      []bool // base wanted set, indexed by intern id; immutable during the scan
	wantCount int    // number of distinct resolved wanted ids (the hot fast path's target)

	// Inline (persistent) collections store attribute names in the ad body, not
	// interned ids, so their wanted set is name-based: the projected names (deduped
	// case-insensitively, private ones pre-dropped under redact) with precomputed
	// fold hashes -- matched hash-first against entries and hot pairs, then
	// verified with a case-insensitive byte compare (hashes can collide).
	inline   bool
	inNames  []string
	inHashes []uint32
	inDone   []uint32 // gen-marked per projected name (see gen)
	// Reference-closure additions for the CURRENT inline ad, the name-based twin of
	// wantGen: names surfaced by chaseRefs that were not in the projection. Reset per ad
	// (see renderInline) rather than gen-marked, because the set is keyed by name rather
	// than by a dense id that could index a slot.
	inRefNames  []string
	inRefHashes []uint32
	inRefDone   []bool
	refNames    [][]byte // per-node reference-name scratch

	haveMyType, haveTargetType bool
	myTypeID, targetTypeID     uint32

	gen        uint32
	wantGen    []uint32 // ref-closure additions for the current ad (slot == gen)
	doneGen    []uint32 // ids already emitted for the current ad (slot == gen)
	refs       []uint32 // per-node reference-id scratch
	hotScratch []uint32 // hot-header pair scratch (ForEachHotBuf), reused across ads

	buf   []byte
	offs  []int
	exprs [][]byte
}

func (c *Collection) newRawProjector(projection []string, chaseRefs, redact bool) *rawProjector {
	p := &rawProjector{c: c, chaseRefs: chaseRefs, redact: redact, inline: c.inline}
	if p.inline {
		p.wantAll = len(projection) == 0
		seen := make(map[string]struct{}, len(projection))
		for _, name := range projection {
			fold := strings.ToLower(name)
			if _, dup := seen[fold]; dup {
				continue
			}
			seen[fold] = struct{}{}
			// Private names never leave a redacted response; dropping them from the
			// wanted set here makes redaction free per ad.
			if redact && classad.IsPrivateAttribute(name) {
				continue
			}
			p.inNames = append(p.inNames, name)
			p.inHashes = append(p.inHashes, wire.NameHash32(name))
		}
		p.inDone = make([]uint32, len(p.inNames))
		if len(projection) > 0 {
			c.demand.recordReads(projection)
			c.demand.recordReads(rawTypeFieldNames)
		}
		return p
	}
	n := c.intern.Len()
	p.want = make([]bool, n)
	// No filter: want everything (QueryRawProject treats an empty projection as
	// "whole ad"; a flag rather than a filled slice, so attributes interned after
	// this point are still emitted). Redaction still applies below.
	p.wantAll = len(projection) == 0
	for _, name := range projection {
		// A name that was never interned exists in no stored ad; there is nothing
		// to project for it.
		if id, ok := c.intern.LookupID(name); ok && int(id) < n && !p.want[id] {
			p.want[id] = true
			p.wantCount++
		}
	}
	if len(projection) > 0 {
		// Register projection demand: RefreshHotSet ranks attributes by how often
		// queries read them, so the attributes monitoring keeps projecting (plus the
		// type fields every raw response lifts) migrate into the hot set and future
		// writes front-load them -- which is what lets the hot fast path in render
		// satisfy the whole projection without walking the ad.
		c.demand.recordReads(projection)
		c.demand.recordReads(rawTypeFieldNames)
	}
	// MyType/TargetType travel as RawAd fields (trailing type info on the wire),
	// not as projected expressions; they are lifted whenever present.
	if id, ok := c.intern.LookupID("MyType"); ok {
		p.myTypeID, p.haveMyType = id, true
	}
	if id, ok := c.intern.LookupID("TargetType"); ok {
		p.targetTypeID, p.haveTargetType = id, true
	}
	p.wantGen = make([]uint32, n)
	p.doneGen = make([]uint32, n)
	return p
}

func (c *Collection) yieldRawProjected(yield func(RawAd) bool, p *rawProjector) scanEmit {
	return func(w []byte, dict *segDictHandle) bool {
		// A redacted projection holds no key, so an interned segment's sealed values become undefined
		// as it is de-interned; a privileged one keeps them sealed here and the renderer below opens
		// them with the key.
		var ok bool
		if p.redact {
			w, ok = c.wireToInlineNoKey(dict, w)
		} else {
			w, ok = c.wireToInline(dict, w)
		}
		if !ok {
			return true // undecodable against its dict: skip, keep scanning
		}
		ra, ok := p.render(w)
		if !ok {
			return true // inline-name or undecodable record: skip, keep scanning
		}
		return yield(ra)
	}
}

// render emits one ad's projected (and, with chaseRefs, transitively
// referenced) attributes as "Name = Value" expression slices.
//
// Fast path: the whole projection is satisfied from the HOT HEADER alone --
// O(hotCount) with direct node offsets, never touching the ad's other
// attributes. It applies when every resolved projected id (and both type
// fields) was found hot; the projection demand recorded at construction steers
// RefreshHotSet toward exactly that state. Anything short of full satisfaction
// (an attribute that is cold, or absent from the ad) falls back to the linear
// walk, which skips already-emitted ids via doneGen.
//
// The walk repeats only when chaseRefs surfaced references to ids not yet
// wanted for this ad (an earlier entry may hold a newly wanted attribute).
// Passes are bounded: each repeat strictly grows the per-ad wanted set, which
// is capped by the ad's own attribute count.
func (p *rawProjector) render(w []byte) (RawAd, bool) {
	if p.inline {
		return p.renderInline(w)
	}
	p.gen++
	gen := p.gen
	p.buf = p.buf[:0]
	p.offs = append(p.offs[:0], 0)
	var myType, targetType string
	var mtDone, ttDone bool
	ad := wire.Ad(w)
	intern := p.c.intern

	good := true
	again := false
	// handle processes one (id, node) entry -- shared by the hot fast path and
	// the linear walk. Returns false only on a render error (good is cleared).
	handle := func(id uint32, node []byte) bool {
		if !mtDone && p.haveMyType && id == p.myTypeID {
			if lit, ok := wire.LiteralValue(node); ok && lit.Kind == wire.LitString {
				myType = lit.Str
				mtDone = true
				return true
			}
		}
		if !ttDone && p.haveTargetType && id == p.targetTypeID {
			if lit, ok := wire.LiteralValue(node); ok && lit.Kind == wire.LitString {
				targetType = lit.Str
				ttDone = true
				return true
			}
		}
		wanted := p.wantAll || (int(id) < len(p.want) && p.want[id]) ||
			(int(id) < len(p.wantGen) && p.wantGen[id] == gen)
		if !wanted || (int(id) < len(p.doneGen) && p.doneGen[id] == gen) {
			return true
		}
		if p.redact && intern.IsPrivate(id) {
			return true
		}
		name, ok := intern.Name(id)
		if !ok {
			return true // unresolved id: skip (matches ForEachNamed)
		}
		p.buf = append(p.buf, name...)
		p.buf = append(p.buf, ' ', '=', ' ')
		var aerr error
		p.buf, aerr = appendWireValueEnc(p.buf, node, intern, p.c.renderKey(p.redact), p.redact)
		if aerr != nil {
			good = false
			return false
		}
		p.offs = append(p.offs, len(p.buf))
		if int(id) < len(p.doneGen) {
			p.doneGen[id] = gen
		}
		if p.chaseRefs {
			p.refs = wire.AppendNodeRefIDs(node, p.refs[:0])
			for _, rid := range p.refs {
				if int(rid) < len(p.wantGen) && !p.want[rid] && p.wantGen[rid] != gen {
					p.wantGen[rid] = gen
					again = true
				}
			}
		}
		return true
	}

	// Hot fast path (real projections only -- wantAll must walk everything).
	if !p.wantAll {
		needed := p.wantCount
		if p.haveMyType {
			needed++
		}
		if p.haveTargetType {
			needed++
		}
		before := len(p.offs)
		var hotOK bool
		p.hotScratch, hotOK = ad.ForEachHotBuf(p.hotScratch, handle)
		if !good {
			return RawAd{}, false
		}
		satisfied := (len(p.offs) - before) + boolInt(mtDone) + boolInt(ttDone)
		if hotOK && satisfied == needed && !again {
			p.exprs = p.exprs[:0]
			for i := 0; i+1 < len(p.offs); i++ {
				p.exprs = append(p.exprs, p.buf[p.offs[i]:p.offs[i+1]])
			}
			return RawAd{Exprs: p.exprs, MyType: myType, TargetType: targetType}, true
		}
		// Fall through: something projected was cold or absent (or references are
		// pending); the walk fills in the rest, doneGen skipping what hot emitted.
	}

	for {
		again = false
		walked := ad.ForEachIDNode(handle)
		if !walked || !good {
			return RawAd{}, false
		}
		if !again {
			break
		}
		// A new reference id may name an attribute stored EARLIER in the ad than
		// where it was discovered; restart the linear walk. doneGen keeps already-
		// emitted ids from duplicating.
	}

	p.exprs = p.exprs[:0]
	for i := 0; i+1 < len(p.offs); i++ {
		p.exprs = append(p.exprs, p.buf[p.offs[i]:p.offs[i+1]])
	}
	return RawAd{Exprs: p.exprs, MyType: myType, TargetType: targetType}, true
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// noteInlineRef adds a referenced name to the current ad's wanted set, reporting whether
// it was new. A name already in the projection is not added: it is either emitted or will
// be reached by the walk on its own.
func (p *rawProjector) noteInlineRef(name []byte) bool {
	h := wire.NameHash32Bytes(name)
	for i, wh := range p.inHashes {
		if wh == h && wire.FoldEqualBytes(name, p.inNames[i]) {
			return false // in the projection already
		}
	}
	for i, rh := range p.inRefHashes {
		if rh == h && wire.FoldEqualBytes(name, p.inRefNames[i]) {
			return false // already noted for this ad
		}
	}
	if p.redact && isPrivateNameBytes(name) {
		return false // a private attribute never leaves a redacted response, reference or not
	}
	p.inRefNames = append(p.inRefNames, string(name))
	p.inRefHashes = append(p.inRefHashes, h)
	p.inRefDone = append(p.inRefDone, false)
	return true
}

// renderInline is render for a persistent (inline-names) collection: entries
// carry their names in the ad body, so the wanted test is hash-first (the same
// folded hash the inline hot header uses) verified by a case-insensitive byte
// compare. The hot fast path resolves (hash, entry-offset) pairs and early-exits
// when the whole projection plus both type fields were found hot.
//
// chaseRefs resolves references by inline NAME here, mirroring the id-based closure in
// render: an emitted expression's unscoped/MY. references are added to a per-ad wanted
// set and the walk repeats while new ones surface. The hot fast path cannot early-exit
// once a reference is pending, since the referenced attribute may be cold.
func (p *rawProjector) renderInline(w []byte) (RawAd, bool) {
	p.gen++
	gen := p.gen
	p.buf = p.buf[:0]
	p.offs = append(p.offs[:0], 0)
	p.inRefNames = p.inRefNames[:0]
	p.inRefHashes = p.inRefHashes[:0]
	p.inRefDone = p.inRefDone[:0]
	var myType, targetType string
	var mtDone, ttDone bool
	ad := wire.Ad(w)

	good := true
	again := false
	handle := func(name, node []byte) bool {
		if !mtDone && wire.FoldEqualBytes(name, "MyType") {
			if lit, ok := wire.LiteralValue(node); ok && lit.Kind == wire.LitString {
				myType = lit.Str
				mtDone = true
				return true
			}
		}
		if !ttDone && wire.FoldEqualBytes(name, "TargetType") {
			if lit, ok := wire.LiteralValue(node); ok && lit.Kind == wire.LitString {
				targetType = lit.Str
				ttDone = true
				return true
			}
		}
		if p.wantAll {
			if p.redact && isPrivateNameBytes(name) {
				return true
			}
		} else {
			h := wire.NameHash32Bytes(name)
			hit := false
			for i, wh := range p.inHashes {
				if wh == h && p.inDone[i] != gen && wire.FoldEqualBytes(name, p.inNames[i]) {
					p.inDone[i] = gen
					hit = true
					break
				}
			}
			// Not in the projection: it may still be wanted as a reference an already
			// emitted expression made, which is what keeps a projected expression
			// evaluable at the far end.
			if !hit {
				for i, rh := range p.inRefHashes {
					if rh == h && !p.inRefDone[i] && wire.FoldEqualBytes(name, p.inRefNames[i]) {
						p.inRefDone[i] = true
						hit = true
						break
					}
				}
			}
			if !hit {
				return true
			}
		}
		if p.redact && p.c.keylessHidesBytes(name) {
			// Sealed by policy but possibly stored in the clear (see hidesClearSealed): rendered as a
			// sealed value is to this reader, and nothing it might reference is chased.
			node = undefinedNode
		}
		p.buf = append(p.buf, name...)
		p.buf = append(p.buf, ' ', '=', ' ')
		var aerr error
		p.buf, aerr = wire.AppendNodeTextInlineOldEnc(p.buf, node, p.c.renderKey(p.redact), p.redact)
		if aerr != nil {
			good = false
			return false
		}
		p.offs = append(p.offs, len(p.buf))
		if p.chaseRefs && !p.wantAll {
			p.refNames = wire.AppendNodeRefNames(node, p.refNames[:0])
			for _, rn := range p.refNames {
				if p.noteInlineRef(rn) {
					again = true
				}
			}
		}
		return true
	}

	// Hot fast path (real projections only): the projection was pre-pruned of
	// private names, so redaction costs nothing here either.
	if !p.wantAll {
		needed := len(p.inNames) + 2 // + MyType and TargetType, lifted by name
		var hotOK bool
		p.hotScratch, hotOK = ad.ForEachHotInlineBuf(p.hotScratch, func(_ uint32, name, node []byte) bool {
			return handle(name, node)
		})
		if !good {
			return RawAd{}, false
		}
		satisfied := (len(p.offs) - 1) + boolInt(mtDone) + boolInt(ttDone)
		if hotOK && satisfied == needed && !again {
			p.exprs = p.exprs[:0]
			for i := 0; i+1 < len(p.offs); i++ {
				p.exprs = append(p.exprs, p.buf[p.offs[i]:p.offs[i+1]])
			}
			return RawAd{Exprs: p.exprs, MyType: myType, TargetType: targetType}, true
		}
	}

	// Repeat while chaseRefs surfaced names not yet emitted: an earlier entry in the walk
	// may hold one. Bounded -- each pass strictly grows the wanted set, capped by the ad's
	// own attribute count -- exactly as the id-based closure is.
	for {
		again = false
		if !ad.ForEachNameNode(handle) || !good {
			return RawAd{}, false
		}
		if !again {
			break
		}
	}
	p.exprs = p.exprs[:0]
	for i := 0; i+1 < len(p.offs); i++ {
		p.exprs = append(p.exprs, p.buf[p.offs[i]:p.offs[i+1]])
	}
	return RawAd{Exprs: p.exprs, MyType: myType, TargetType: targetType}, true
}

// isPrivateNameBytes is classad.IsPrivateAttribute for raw name bytes, gated so
// the string conversion (an allocation) happens only for the few names that
// could possibly be private (V1 names start with c/t; V2 with '_').
func isPrivateNameBytes(nm []byte) bool {
	if len(nm) == 0 {
		return false
	}
	switch nm[0] {
	case 'c', 'C', 't', 'T', '_':
		return classad.IsPrivateAttribute(string(nm))
	}
	return false
}
