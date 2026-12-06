package collections

import (
	"encoding/binary"
	"math"
	"sync/atomic"
	"unsafe"

	"github.com/PelicanPlatform/classad/ast"
	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections/vm"
)

// Evaluating a query directly against columnar storage.
//
// The hand-written column scans serve `Attr OP literal` conjunctions on numeric fields, which is the
// common case and is 10-500x. Everything else -- a string comparison, an attribute-to-attribute
// comparison, arithmetic between attributes, a disjunction -- reached no columnar path at all and
// decoded whole ads, even though all of it compiles to NATIVE instructions:
//
//	Owner == "user3"                        native, not served
//	Owner == "user3" && RequestMemory > 4096 native, not served
//	RequestMemory > RequestCpus * 512        native, not served
//	ProcId >= 5 && ClusterId != ProcId       native, not served
//	RequestMemory > 4096 || RequestCpus >= 4 native, not served
//
// Those are four different shapes, and extending the narrowing scan to each would be four special
// cases -- disjunction does not fit a narrowing design at all. One resolver covers them, because the
// evaluator is already backing-agnostic: vm.Matcher.EvalResolved takes a resolver and materializes no
// ClassAd, and wireScope is the same idea over an ad's WIRE bytes. colScope is that resolver over a
// block.
//
// It is the LAST tier, not the first. Per-record interpreter dispatch costs roughly an order of
// magnitude more than a strided column read, so the hand-written paths run ahead of it and this
// catches what they decline.

// colScope resolves attribute references for record k of a columnar block.
//
// Reused across a scan (single-threaded): set k and clear fellBack before each evaluation, exactly as
// wireScope is reused across a row scan.
type colScope struct {
	blk *columnarBlock
	k   int
	bc  *blockCache
	c   *Collection
	// fellBack means this record needs the ordinary evaluator: an attribute's stored value is an
	// EXPRESSION, whose value depends on the rest of the ad. The caller re-evaluates that one record
	// rather than abandoning the query.
	fellBack bool
	// schemaOnly mirrors colSegment.schemaOnly for the segment being scanned: the cold tail holds
	// only escaped SCHEMA fields, so a miss there means the attribute is in the record rather than
	// absent, and the record has to be read.
	schemaOnly bool
	// remnants is the current segment's remnant-name list (colRemnantTrailer), nil when its payload
	// predates the list or it is not columnarized. namesInterned says every attribute name any record
	// of the current segment holds is in the intern table, so a name the table lacks is in none of
	// them. Both are set per segment by setGroups.
	remnants      *remnantSet
	namesInterned bool

	// bind caches name -> schema field index for the schema in bindFor: -1 means "not a schema field"
	// (it lives in the cold tail), -2 means the table has never seen the name. A query's references
	// are fixed, so resolving them per RECORD would pay InternTable.LookupID's mutex and possible
	// case-fold on every value.
	bind    map[string]int
	bindFor *adSchema

	strScratch []byte
	// numScratch is strScratch's twin for the cold NUMERIC region. Without it every cold
	// numeric slot read went to the block cache, which is a per-RECORD lookup for a region
	// that changes per BLOCK -- and the lookup is not free: most of its cost is ristretto's
	// access-tracking ring buffer, paid on a hit. Dropped by setBlock, like the others.
	numScratch []byte

	// Group schemas for the current segment, and their selections for the current base block
	// (index-aligned with groups). bindG caches name -> (group, field) as bind does for the base
	// schema; gscope holds one reusable sub-scope per group, bound to that group's block.
	groups  []*colGroup
	gblocks []*colGroupBlock
	bindG   map[string]groupBind
	// bindGFor is the group list bindG was resolved against (see bindGroupField).
	bindGFor []*colGroup
	gscope   []*colScope

	// dictEnt caches parsed dictionary entries PER FIELD for the current block, dropped by setBlock.
	//
	// colScope evaluates per record, so parsing a dictionary inside slotString would parse it once per
	// RECORD -- cardinality uvarint reads each time, which is worse than the positional walk it replaced.
	// The parse belongs once per block, which is what this makes it.
	dictEnt map[int][][]byte // decompressed string region, cached per block by the block cache
}

const (
	bindColdTail = -1 // not a schema field: look in the cold tail
	bindUnknown  = -2 // the table has never interned this name (see resolveAttr for what that proves)
)

// bindField resolves name against the current block's schema, caching the answer.
func (cs *colScope) bindField(name string) int {
	if cs.bindFor != cs.blk.schema {
		cs.bind, cs.bindFor = make(map[string]int, 8), cs.blk.schema
	}
	if v, ok := cs.bind[name]; ok {
		return v
	}
	v := bindColdTail
	id, ok := cs.c.intern.LookupID(name)
	if !ok {
		v = bindUnknown
	} else if i, ok := cs.blk.schema.byID[id]; ok {
		v = i
	}
	cs.bind[name] = v
	return v
}

// resolve is the attribute resolver handed to vm.Matcher.EvalResolved.
func (cs *colScope) resolve(name string, scope ast.AttributeScope) classad.Value {
	v := cs.resolveAttr(name, scope)
	if v.IsUndefined() && classad.IsCurrentTimeName(name) && (scope == ast.NoScope || scope == ast.MyScope) &&
		cs.bindField(name) != bindUnknown {
		// The evaluator reads an undefined CurrentTime from the resolver as one the record
		// lacks and substitutes the time. The table holds CurrentTime somewhere, so this
		// record may define it as undefined: leave that to the ordinary evaluator.
		cs.fallBack()
	}
	return v
}

// resolveAttr resolves a reference from the record's columns (see resolve).
func (cs *colScope) resolveAttr(name string, scope ast.AttributeScope) classad.Value {
	if scope != ast.NoScope && scope != ast.MyScope {
		// TARGET/PARENT: a collection scan has no match target, and a chained parent lives in another
		// record. wireScope returns undefined for TARGET; do the same rather than fall back, since
		// falling back would not find one either.
		return classad.NewUndefinedValue()
	}
	idx := cs.bindField(name)
	if idx == bindUnknown {
		if cs.c.inline && !cs.namesInterned {
			// Not proof of absence for this segment. A persistent store's records carry attribute
			// NAMES, and the intern table is rebuilt at every Open from what recovery resolves, so a
			// columnarized segment written without a remnant-name list can hold an attribute -- one
			// living only in its remnants, such as an expression -- that was never interned after a
			// restart. Answering undefined dropped every such record: `MemoryUsage > 1` counted 46 of
			// 4050 after a reopen.
			cs.fallBack()
			return classad.NewUndefinedValue()
		}
		// Every name this segment's records hold is interned (see setGroups), so one the table lacks
		// is in no record here. Exact, no fallback.
		return classad.NewUndefinedValue()
	}
	if idx == bindColdTail {
		// Not a base-schema field. A group schema may carry it, in which case the membership bit
		// answers -- often without reading anything at all.
		if v, handled := cs.resolveGroup(name); handled {
			return v
		}
		id, ok := cs.c.intern.LookupID(name)
		if !ok {
			return classad.NewUndefinedValue()
		}
		return cs.fromColdTail(id)
	}
	if testBit(cs.blk.escapeAt(cs.k), idx) {
		// An expression the record keeps, whose value was computed when the segment was columnarized and
		// written into the slot (colcomputed.go) -- or, in an older segment, kept beside the column.
		if cb := cs.blk.computedBits(idx); cb != nil && testBit(cb, cs.k) {
			return cs.slotValue(idx)
		}
		if v, ok := cs.blk.computedValue(cs.k, idx, cs.bc); ok {
			return v
		}
		// Held uncomputed -- an expression the builder could not compute, or whose value did not fit the
		// column: this one record may be evaluated alone where that is exactly the scan's answer, as the
		// other column readers do (see heldValueNode), rather than handing the record back.
		if id := cs.blk.schema.fields[idx].id; cs.blk.heldAt(cs.k, id) {
			if node, ok := cs.blk.heldValueNode(cs.k, id, cs.bc); ok {
				if lit, ok := scalarValue(node); ok {
					return litToValue(lit)
				}
			}
		}
		// Escaped: missing, or present but not storable in its slot. Both live in the cold tail.
		return cs.fromColdTail(cs.blk.schema.fields[idx].id)
	}
	return cs.slotValue(idx)
}

// fallBack marks that this record needs the ordinary evaluator, and counts it.
//
// The counter is the point. A fallback is CORRECT -- the record is read the ordinary way and the
// answer is right -- so a columnar path that has quietly stopped working looks exactly like one that
// works, only slower. That is not hypothetical: the columnar block embeds attribute ids from the
// global intern table, which is rebuilt from scratch at every Open and numbers names in first-seen
// order, so a block read after a restart can be addressing ids that no longer mean what they meant
// when it was written. Every such miss lands here and is invisible without a count.
func (cs *colScope) fallBack() {
	cs.fellBack = true
	columnarFallbacks.Add(1)
}

// slotValue reads the in-slot value of schema field idx for the current record. Split out of
// resolve so the group path (colgroupread.go) reads a group column through exactly the same
// readers, rather than a parallel copy that could diverge.
//
// idx must be a field of the CURRENT block's schema. Every caller resolves it against that schema,
// but the positions are cached across blocks and segments, and one resolved against another schema
// is the shape of a crash this path has had. So an index past the schema's end is a fallback -- the
// record answers -- rather than an out-of-range read that takes the process down.
func (cs *colScope) slotValue(idx int) classad.Value {
	if idx < 0 || idx >= len(cs.blk.schema.fields) {
		cs.fallBack()
		return classad.NewUndefinedValue()
	}
	f := cs.blk.schema.fields[idx]
	switch f.kind {
	case akInt:
		v, ok := cs.slotInt(idx, f)
		if !ok {
			cs.fallBack()
			return classad.NewUndefinedValue()
		}
		return classad.NewIntValue(v)
	case akReal:
		v, ok := cs.slotInt(idx, f)
		if !ok {
			cs.fallBack()
			return classad.NewUndefinedValue()
		}
		return classad.NewRealValue(math.Float64frombits(uint64(v)))
	case akBool:
		return classad.NewBoolValue(cs.slotBool(f))
	case akString:
		s, ok := cs.slotString(idx)
		if !ok {
			cs.fallBack()
			return classad.NewUndefinedValue()
		}
		return classad.NewStringValue(s)
	}
	cs.fallBack()
	return classad.NewUndefinedValue()
}

// fromColdTail reads an attribute the block stores in its cold tail: a non-schema attribute, or a
// schema field whose value escaped. An expression there sets fellBack, since only the ordinary
// evaluator can resolve it against the rest of the ad.
func (cs *colScope) fromColdTail(id uint32) classad.Value {
	node, found, err := cs.blk.escapedNode(cs.k, id, cs.bc)
	if err != nil {
		cs.fallBack()
		return classad.NewUndefinedValue()
	}
	if !found {
		if cs.schemaOnly {
			// Absent from the block is not absent from the ad: a columnarized record keeps what the
			// columns could not take (expressions, and in older payloads every non-schema attribute)
			// in its remnant. The remnant-name list settles it without reading the record -- an
			// attribute no remnant of this segment holds is undefined here, exactly.
			if cs.remnants != nil && !cs.remnants.has(id) {
				return classad.NewUndefinedValue()
			}
			cs.fallBack()
			return classad.NewUndefinedValue()
		}
		return classad.NewUndefinedValue() // genuinely absent from this record
	}
	lit, ok := scalarValue(node)
	if !ok {
		cs.fallBack()
		return classad.NewUndefinedValue()
	}
	return litToValue(lit)
}

// slotInt reads a numeric field's raw slot value (a real's slot holds math.Float64bits).
func (cs *colScope) slotInt(idx int, f adField) (int64, bool) {
	b := cs.blk
	if start, hot := b.hotColStart(idx); hot {
		return readIntLE(b.hotColBytes()[start+cs.k*f.width:], f.width, f.unsigned), true
	}
	start, ok := b.coldFieldStart(idx)
	if !ok {
		return 0, false
	}
	if cs.numScratch == nil {
		raw, err := cs.bc.stream(b, kindColdNum)
		if err != nil {
			return 0, false
		}
		cs.numScratch = raw
	}
	return readIntLE(cs.numScratch[start+cs.k*f.width:], f.width, f.unsigned), true
}

// slotBool reads a bit-packed boolean. The bool bitset sits immediately after the escape bitmap in
// each record's hot region, so it is an uncompressed strided read like a hot numeric.
func (cs *colScope) slotBool(f adField) bool {
	b := cs.blk
	base := cs.k*b.stride() + b.schema.escBytes
	return testBit(b.bitsBytes()[base:base+b.schema.boolBytes], f.boolBit)
}

// slotString reads a string field from the record's string region.
//
// The region is POSITIONAL -- uvarint(len)+bytes for each non-escaped string field in schema order --
// so reaching field idx means walking the string fields before it; there is no fixed offset to jump
// to as there is for a numeric slot. The region itself decompresses once per block (cached), not once
// per record.
//
// The walk is not what costs. Copying was: returning string(region[...]) allocated once per record and
// made a string predicate SLOWER here (6.95ms) than in the row path (6.68ms) over 60k records.
// Aliasing the region instead brings it to 6.09ms with 111KB allocated against the row path's 3.5MB.
// A comparison never needed the copy.
func (cs *colScope) slotString(idx int) (string, bool) {
	b := cs.blk
	// The dictionary is authoritative for the fields it owns, and resolving a code is O(1) against a walk.
	if b.dictOwns(idx) {
		entries, ok := cs.dictEntriesCached(idx)
		if !ok {
			return "", false
		}
		codes, w, ok := b.dictCodes(idx, cs.bc)
		if !ok {
			return "", false
		}
		c := dictCodeAt(codes, w, cs.k)
		if c >= len(entries) {
			return "", false
		}
		return bytesToStr(entries[c]), true
	}
	if cs.strScratch == nil {
		raw, err := cs.bc.stream(b, kindStr)
		if err != nil {
			return "", false
		}
		cs.strScratch = raw
	}
	region := cs.strScratch[b.strOffAt(cs.k):b.strOffAt(cs.k+1)]
	esc, owned := b.escapeAt(cs.k), b.metaDict()
	for i := range b.schema.fields {
		// A field the dictionary owns is NOT in this region; see appendNonDictStrings. Skipping it keeps the
		// walk aligned for the fields that ARE here.
		if b.schema.fields[i].kind != akString || testBit(esc, i) || dictOwnsIn(owned, i) {
			continue
		}
		l, n := binary.Uvarint(region)
		if n <= 0 || int(l)+n > len(region) {
			return "", false
		}
		if i == idx {
			// ZERO COPY: alias the decompressed region instead of copying it. A comparison needs no
			// copy, and the copy was the cost -- one Go string allocation per record, which is what
			// made a string predicate slower here than in the row path.
			//
			// Safe unconditionally, not just for the scan's duration: the region is an immutable
			// decompressed buffer that nothing mutates, and the returned string's header keeps the
			// underlying array alive through the GC even if a caller retains the value.
			if l == 0 {
				return "", true
			}
			return unsafe.String(&region[n], int(l)), true
		}
		region = region[n+int(l):]
	}
	return "", false
}

// dictEntriesCached parses a field's dictionary at most once per block.
func (cs *colScope) dictEntriesCached(idx int) ([][]byte, bool) {
	if e, ok := cs.dictEnt[idx]; ok {
		return e, e != nil
	}
	var buf [][]byte
	e, ok := cs.blk.dictEntries(idx, cs.bc, &buf)
	if cs.dictEnt == nil {
		cs.dictEnt = map[int][][]byte{}
	}
	if !ok {
		cs.dictEnt[idx] = nil
		return nil, false
	}
	cs.dictEnt[idx] = e
	return e, true
}

// setBlock rebinds the scope to a new block, dropping per-block caches.
func (cs *colScope) setBlock(blk *columnarBlock) {
	cs.blk = blk
	cs.strScratch = nil
	cs.numScratch = nil
	// The parsed entries alias the previous block's region, so they must not survive the rebind.
	for k := range cs.dictEnt {
		delete(cs.dictEnt, k)
	}
}

// prunePlan caches the zone-prunable probe analysis, which depends only on the query and the SCHEMA.
//
// A scan visits one window per segment -- 162 of them on a 60k-record table -- and they almost always
// share a single schema OBJECT, so recomputing the analysis per window repeated identical work 161 times:
// measured at 11% of a scan's time and 44% of its allocations, for an answer that never changed. Keyed on
// pointer identity, so two equal-but-distinct schemas merely recompute rather than answer wrongly.
// zonePruneAnalyses counts how many times the probe analysis actually ran, so a test can hold the line
// that it runs once per query rather than once per segment. One atomic add per query is free; the
// alternative is a regression that only shows up as a query being mysteriously slower on a table with
// many segments, which is how this cost went unnoticed in the first place.
var zonePruneAnalyses atomic.Int64

type prunePlan struct {
	schema *adSchema
	idxs   []int
	preds  []fieldPred
	strEq  []strProbe
	valid  bool
}

// strProbe is a comparison conjunct on a STRING field, resolved against a schema. A block whose dictionary
// cannot contain a value satisfying it cannot match, so the block is skipped.
//
// Which operators are here, and why:
//
//	==       a matching record holds one of lits
//	in       Probes folds an OR-of-equalities on ONE attribute into this, so `Owner == "a" || Owner == "b"`
//	         still prunes -- only when NEITHER value is present
//	is       =?= identity, so the match must be byte-exact rather than fold-equal
//	< <= > >= the fold-ordered dictionary makes these code range checks, so a block prunes when the range
//	         boundary sits at an end: nothing in the block is below (or above) the literal
//
// "!=" and "isnt" are deliberately absent. A literal missing from a block makes every record there MATCH an
// inequality, not fail it, so pruning on one would zero out the answer.
type strProbe struct {
	fieldIdx int
	op       string
	lits     []string
}

func (p *prunePlan) tests(c *Collection, q *vm.Query, s *adSchema) ([]int, []fieldPred) {
	p.resolve(c, q, s)
	return p.idxs, p.preds
}

// stringEq returns the string comparison conjuncts, resolved against s.
func (p *prunePlan) stringEq(c *Collection, q *vm.Query, s *adSchema) []strProbe {
	p.resolve(c, q, s)
	return p.strEq
}

func (p *prunePlan) resolve(c *Collection, q *vm.Query, s *adSchema) {
	if p.valid && s == p.schema {
		return
	}
	p.idxs, p.preds = c.zonePrunableTests(q, s)
	p.strEq = c.strEqProbes(q, s)
	p.schema, p.valid = s, true
}

// strEqProbes extracts the comparison conjuncts on string fields of this schema.
//
// Probes returns index-satisfiable CONJUNCTS -- it flattens the top-level && spine and omits anything that
// is not a recognizable `Attr OP literal` -- so every probe here is a necessary condition and ruling a block
// out on one is sound. A bare disjunction yields no probes at all, which is why this cannot wrongly prune
// `Owner == "a" || RequestMemory > 8192`.
func (c *Collection) strEqProbes(q *vm.Query, s *adSchema) []strProbe {
	var out []strProbe
	for _, p := range q.Probes() {
		switch p.Op {
		case "==", "in", "is", "<", "<=", ">", ">=":
		default:
			continue // "!=" and "isnt" can never rule a block out; see strProbe
		}
		if p.Nested() {
			continue // a columnar field is one top-level attribute (see index_query.go)
		}
		id, ok := c.intern.LookupID(p.Attr)
		if !ok {
			continue
		}
		idx, ok := s.byID[id]
		if !ok || s.fields[idx].kind != akString {
			continue
		}
		lits := make([]string, 0, len(p.Vals))
		for _, v := range p.Vals {
			str, err := v.StringValue()
			if err != nil {
				lits = nil
				break // a non-string operand: not something a string dictionary can rule out
			}
			lits = append(lits, str)
		}
		if len(lits) == 0 {
			continue
		}
		if p.Op != "==" && p.Op != "in" && p.Op != "is" && len(lits) != 1 {
			continue // an ordering probe has exactly one literal
		}
		out = append(out, strProbe{fieldIdx: idx, op: p.Op, lits: lits})
	}
	return out
}

// zonePrunableTests extracts the query's probes that a block zone can reason about: scalar numeric
// comparisons and numeric set membership ("in": an OR-of-equalities or a member() call) on numeric
// fields of THIS schema, as (field index, tests).
//
// A SUBSET is sound, and Probes (not ExactProbes) is the right input here: pruning only skips a block
// when some NECESSARY condition cannot hold in it, so omitting conjuncts costs selectivity and never
// correctness. That is the opposite of answering from probes, which needs them to cover the query --
// colScope answers by evaluating the query itself, so it is exact regardless.
func (c *Collection) zonePrunableTests(q *vm.Query, s *adSchema) ([]int, []fieldPred) {
	zonePruneAnalyses.Add(1)
	var idxs []int
	var preds []fieldPred
	for _, p := range q.Probes() {
		if p.Nested() {
			continue // a columnar field is one top-level attribute (see index_query.go)
		}
		id, ok := c.intern.LookupID(p.Attr)
		if !ok {
			continue
		}
		idx, ok := s.byID[id]
		if !ok || !numericKind(s.fields[idx].kind) {
			continue
		}
		up, ok := valUsable(id, p)
		if !ok {
			continue
		}
		// A set rules a block out when none of its values falls inside the zone (zoneMayMatch), which
		// needs no per-value predicate. Every other probe must be one comparison numCmp knows.
		if up.op != "in" {
			if len(up.fvals) != 1 {
				continue
			}
			if _, ok := numCmp(up.op, up.fvals[0]); !ok {
				continue
			}
		}
		idxs = append(idxs, idx)
		preds = append(preds, fieldPred{fieldID: id, tests: []zoneTest{{op: up.op, vals: up.fvals}}})
	}
	return idxs, preds
}

// indexCanPrune reports whether any of q's probes names an INDEXED attribute, i.e. whether the
// ordinary row path could narrow to a candidate set instead of scanning everything.
//
// This gates the routing, and the gate is not theoretical: an archive's constrained COUNT(*) was
// measured 2.9x SLOWER than the scan when the scan had an index to prune with and the columnar path
// read every value. Block zones fixed that for numeric ranges, but they cannot help a string equality
// -- there are no numeric zones for a string column -- so an indexed `Owner == "x"` is still better
// served by the posting list than by evaluating 60k records.
func (c *Collection) indexCanPrune(q *vm.Query) bool {
	spec := c.spec.Load()
	if spec == nil || !spec.any() {
		return false
	}
	for _, p := range q.Probes() {
		if p.Op == vm.TextOp {
			if _, ok := spec.textUsableFor(p); ok {
				return true // a text index answers it; the columnar path would read every value
			}
			continue
		}
		id, ok := c.probeAttrID(spec, p)
		if !ok {
			continue
		}
		if spec.catHas(id) || spec.valHas(id) {
			return true
		}
	}
	return false
}

// ColumnarEvalCount counts the records matching q by evaluating q itself against each record's
// columns, for any NATIVE query.
//
// ok=false when it cannot serve the query at all: the accelerator is off, or the query is not native
// (a delegated subtree needs a real ClassAd scope). Individual records whose stored value is an
// expression are re-evaluated the ordinary way; that never fails the query.
//
// Because it evaluates the query rather than a summary of it, it is exact by construction -- the class
// of bug that required ExactProbes cannot arise here.
func (c *Collection) ColumnarEvalCount(q *vm.Query) (int, bool) {
	return c.columnarEvalCountAs(q, false)
}

func (c *Collection) columnarEvalCountAs(q *vm.Query, redact bool) (int, bool) {
	if redact {
		q = c.keylessQuery(q) // a column of a sealed attribute's clear values is not this reader's to count on
		if c.keylessComputedHides(q) {
			return 0, false
		}
	}
	st := c.schemaScan.Load()
	if st == nil || c.intern == nil || q == nil || !q.Native() {
		return 0, false
	}
	sides := c.newEvalSides(q, redact)
	cs := &colScope{bc: st.cache, c: c}
	resolver := cs.resolve // hoisted: a method value expression allocates
	count := 0
	for _, sh := range c.shards {
		s0, wins := sh.snapshot()
		for _, w := range wins {
			if sides.excludes(c, w) {
				continue
			}
			sd := sides.at(w)
			m, fallbackM := sd.m, sd.rm
			seg := w.seg.colblk.Load()
			if seg == nil || seg.schema() == nil {
				count += c.rowEvalWindow(w, s0, fallbackM)
				continue
			}
			pruneIdxs, prunePreds := sd.tests(c, seg.schema())
			base := 0
			for bi, blk := range seg.blocks {
				if len(prunePreds) > 0 && !blockMayMatch(blk, pruneIdxs, prunePreds) {
					base += blk.n
					continue
				}
				cs.setBlock(blk)
				cs.setGroups(seg, bi)
				count += c.countBlockScoped(cs, resolver, m, fallbackM, w, seg, blk, base, s0)
				base += blk.n
			}
		}
		releaseWindows(wins)
	}
	return count, true
}

// countBlockScoped counts one block's visible matching records with the per-record resolver. Extracted
// so the vectorized scan can fall back to it for a single block it cannot serve, rather than abandoning
// the whole query.
func (c *Collection) countBlockScoped(cs *colScope, resolver func(name string, scope ast.AttributeScope) classad.Value,
	m *vm.Matcher, fallbackM *rowMatch, w segWindow, seg *colSegment, blk *columnarBlock, base int, s0 uint64) int {
	count := 0
	for k := 0; k < blk.n; k++ {
		gk := base + k
		if gk >= seg.offsLen() {
			break
		}
		o := seg.offAt(gk)
		if !w.visible(o, s0) {
			continue
		}
		cs.k, cs.fellBack = k, false
		v := m.EvalResolved(resolver)
		if cs.fellBack {
			// One record needs the ordinary evaluator; the rest of the scan is unaffected.
			if c.evalOneRecord(w, o, fallbackM) {
				count++
			}
			continue
		}
		if isTrueValue(v) {
			count++
		}
	}
	return count
}

// rowMatch evaluates a query against single arena records the way the row scan does (matchWire): the
// record's wire bytes, reassembled for a columnarized segment, evaluated wire-natively where the query
// allows and by partial or full decode where it does not. It is the per-record fallback of the column
// scans. It used to decode every record into a ClassAd and tree-walk it, which cost about twice the row
// scan the fallback stands in for.
//
// Not safe for concurrent use: it reuses its buffer and wireScope.
type rowMatch struct {
	c   *Collection
	qp  queryPlan
	buf []byte
}

// newRowMatch builds the fallback for q in the entitlement redact names (see newQueryPlan). The column
// scans need no key of their own -- a sealed value is never a column, so it reaches them only as a cell
// they cannot read -- and every such cell comes here, so this is where a column scan's entitlement is
// decided.
func (c *Collection) newRowMatch(q *vm.Query, redact bool) *rowMatch {
	return &rowMatch{c: c, qp: c.newQueryPlan(q, nil, nil, redact)}
}

// match reports whether the record at off matches, and returns its wire bytes (valid until the next
// call) for a caller that reads more from it. A record that cannot be read does not match.
func (r *rowMatch) match(w segWindow, off uint32) ([]byte, bool) {
	ww, ok := r.adAt(w, off)
	if !ok {
		return nil, false
	}
	return ww, matchWire(ww, r.qp)
}

// adAt materializes the record at off without evaluating anything, in the same buffer and under the
// same entitlement match uses -- so a caller that has ALREADY decided a record matches can read its
// bytes without deciding it again. Same lifetime: valid until the next call on this rowMatch.
func (r *rowMatch) adAt(w segWindow, off uint32) ([]byte, bool) {
	d := w.dict()
	ww, err := r.c.wire(recRef{w: w, off: off, dict: d}, r.buf, r.qp.sealed)
	if err != nil {
		return nil, false
	}
	r.buf = ww
	r.qp.ws.dict = d
	return ww, true
}

// evalOneRecord evaluates the query against a single arena record (see rowMatch).
func (c *Collection) evalOneRecord(w segWindow, off uint32, rm *rowMatch) bool {
	_, ok := rm.match(w, off)
	return ok
}

// rowEvalWindow counts matches in a window with no columnar block (the active segment, or one the
// accelerator has not reached) by evaluating each visible record the ordinary way.
func (c *Collection) rowEvalWindow(w segWindow, s0 uint64, m *rowMatch) int {
	count := 0
	for off := 0; off < w.used; {
		o := uint32(off)
		if end, ok := w.dmg.skip(o); ok {
			off = int(end)
			continue
		}
		total := recTotalLen(w.data, o)
		if total == 0 {
			break
		}
		if !recIsMarker(w.data, o) && w.visible(o, s0) {
			if c.evalOneRecord(w, o, m) {
				count++
			}
		}
		off += int(total)
	}
	return count
}

// columnarFallbacks counts records the columnar path handed to the ordinary evaluator.
var columnarFallbacks atomic.Int64

// ColumnarFallbacks reports how many records the columnar accelerator has deferred to the row path
// since the process started.
//
// It is a correctness-adjacent metric rather than a performance one. Deferring is always right, so a
// rising count is the only outward sign that the accelerator is being bypassed -- for instance
// because a block is addressing attribute ids from a previous process's intern table. A durability
// test that asserts this does not grow across a restart catches that; one that only compares query
// answers cannot, because the answers stay correct.
func ColumnarFallbacks() int64 { return columnarFallbacks.Load() }
