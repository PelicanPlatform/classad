package collections

import (
	"encoding/binary"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/PelicanPlatform/classad/ast"
	"github.com/PelicanPlatform/classad/collections/vm"
	"github.com/PelicanPlatform/classad/collections/wire"
)

// Vectorized evaluation of an arbitrary constraint over columnar blocks.
//
// colScope made any native expression columnar, but per RECORD: one interpreter dispatch per operator
// per record, each producing a boxed value. The hand-written scans (colmulti/colstatsmulti) are ~10x
// that, and the reason is not that they are hand-written -- it is that they work a COLUMN at a time, so
// dispatch is amortized over a block and the inner loops are contiguous. vm's vector executor
// generalizes that to any expression it can lower; this file is the bridge that feeds it columns.
//
// The two pieces divide as: vm.VecEval knows the expression and nothing about storage, blockVecSource
// knows the storage and nothing about the expression. So the column reads here are the only place that
// touches block layout, and they reduce to loadIntBatch -- the width-typed batch load -- plus the
// escape flag.
//
// NO FLOAT MATERIALIZATION. A real's slot already holds math.Float64bits and vm.Vec stores a real as
// those same bits, so loading a real column is a copy, not a conversion. That was the spike's specific
// recommendation and it is why LoadColumn hands loadIntBatch the vector's payload slice directly.
//
// DECLINING IS PER BLOCK, not per query. A block whose schema lacks the attribute, or holds it as a
// string, or has an escaped value that is an expression, falls back to colScope for THAT BLOCK; every
// other block still vectorizes. A schema change or a handful of odd records therefore costs a slope
// rather than a cliff.

// vecSplit records how the last VectorEvalCount divided its work: blocks served as vectors, blocks that
// declined to colScope, and windows with no block at all.
//
// Tests and benchmarks assert against it because a scan that silently declined every block would look
// exactly like a correct vectorized scan that is mysteriously no faster -- which is how three earlier
// measurements in this package produced plausible and wrong conclusions.
type vecSplit struct {
	vecBlocks    int
	scopeBlocks  int // the executor declined: a string column, an expression in the cold tail, Elvis
	churnBlocks  int // mostly-superseded: colScope is cheaper than evaluating records nobody can see
	prunedBlocks int // a zone ruled the block out; no records were examined at all
	emptyBlocks  int // nothing in the block was visible to this snapshot
	rowWindows   int
	prunedSegs   int // the segment zone map ruled the whole window out
}

// vecScratchPool reuses the vector stack across queries. Without it each call allocated its own stack
// -- about as much as colScope allocates in total, which at a millisecond per query is real GC pressure
// on a busy table.
var vecScratchPool = sync.Pool{New: func() any { return new(vm.VecScratch) }}

// minLiveNum/minLiveDen is the visible fraction below which a block goes to colScope instead. The vector
// executor evaluates EVERY record in a block, including superseded ones, while colScope evaluates only
// the visible ones -- so on a heavily updated table the vectorized scan can do mostly wasted work. It is
// worth roughly 8x per record, so it stays ahead while more than an eighth of a block is visible; the
// guard trips at a quarter, leaving margin rather than sitting on the crossover.
const (
	minLiveNum = 1
	minLiveDen = 4
)

var lastVecSplit atomic.Pointer[vecSplit]

// lastGroupSplit is lastVecSplit for the GROUPED scan. Separate so a grouped query does not overwrite
// the accounting a count test is about to read, and so a grouped test can assert its own tiers.
var lastGroupSplit atomic.Pointer[vecSplit]

// blockVecSource feeds one columnar block's columns to the vector executor.
type blockVecSource struct {
	c   *Collection
	blk *columnarBlock
	bc  *blockCache

	// dicts holds one resolver PER FIELD, reused across blocks, each owning its own parsed entry list.
	//
	// One shared resolver is wrong and was: two dictionary-encoded columns in the same expression both
	// pointed at it, so loading the second overwrote the first's entries while the first's vector still
	// referenced them, and `Owner =?= Iwd` resolved both sides through Iwd's dictionary -- 19842 matches
	// instead of 0. Per-field is also what keeps the parse amortized: allocating an entry list per block
	// turned a 512-entry dictionary into ~12 KB of garbage per block.
	dicts map[int]*blockDict

	// Group schemas for the current segment and their selections for the current block, so a group
	// column can be loaded (see loadGroupColumn).
	groups  []*colGroup
	gblocks []*colGroupBlock
	// gsrc holds one reusable sub-source per group, bound to that group's block, so a group column
	// is loaded by exactly the same code that loads a base column.
	gsrc []*blockVecSource

	// dictBuf is the parse buffer for PRUNING, which reads a dictionary and does not retain it.
	dictBuf [][]byte

	// refs memoizes attribute-name resolution across the blocks of one scan (see resolveRef).
	refs []colRef

	// listBuf is the string dictionary buffer for a list column (see LoadListColumn), reused across
	// blocks; a list column is consumed by its call before the next one loads.
	listBuf []string

	// tailOK opts this source into loading attributes outside the block's schema from the cold
	// tail record by record, with the records whose value a vector cannot hold recorded in exc
	// (nExc of them) rather than declining the block. Only EvalExprRows sets it; it repairs the
	// exceptions afterwards (see colexprrows.go). Every other reader keeps the decline.
	tailOK bool
	// tailWant names every attribute the evaluation may load from the tail, so the held bitmaps
	// they need are built together (colSegment.heldAttrBits).
	tailWant []uint32
	exc      []uint64
	nExc     int
	// The current segment's cold-tail facts, as colScope keeps them (setSegment).
	schemaOnly    bool
	remnants      *remnantSet
	namesInterned bool
}

// colRef is one attribute name's resolution, held across blocks.
//
// The name is interned once for the whole scan; the field index is recomputed when the schema under
// it changes, which is once per segment rather than once per block.
type colRef struct {
	name   string
	id     uint32
	known  bool      // name is interned at all; a name that is not cannot be any schema's field
	schema *adSchema // the schema idx was computed against
	idx    int       // index into schema.fields, or -1 when the schema does not carry the field
}

// LoadColumn resolves an attribute to a field of this block's schema and loads it as a vector.
//
// ok=false declines the block. An attribute the schema does not carry lives in the cold tail, which is
// a per-record read with a decompression behind it -- exactly what a vector load is meant to avoid --
// so it declines rather than pretending to be fast.
func (s *blockVecSource) LoadColumn(name string, scope ast.AttributeScope, dst *vm.Vec) bool {
	if scope != ast.NoScope && scope != ast.MyScope {
		return false
	}
	dst.Dict, dst.Raw = nil, nil // a slot reused from the stack must not carry a previous block's column
	id, idx, known := s.resolveRef(name)
	if !known {
		if s.tailOK {
			return s.loadUnknown(dst)
		}
		return false
	}
	if idx < 0 {
		// Not a base field. A group schema may carry it, in which case the column is presented at
		// full length with non-members undefined (see loadGroupColumn).
		if loaded, handled := s.loadGroupColumn(name, dst); handled {
			return loaded
		}
		if s.tailOK {
			return s.loadTail(id, dst)
		}
		return false
	}
	f := s.blk.schema.fields[idx]
	switch {
	case f.kind == akBool:
		return s.loadBool(idx, f, id, dst)
	case f.kind == akString:
		return s.loadStr(idx, id, dst)
	case numericKind(f.kind):
		return s.loadNum(idx, f, id, dst)
	}
	return false
}

// resolveRef resolves an attribute name to its interned id and this block's field index, memoized
// across the blocks of a scan.
//
// known=false means the name is not interned at all, so no schema can carry it. idx=-1 means it is
// interned but not a base field of this block's schema, which is the group-column case.
//
// WHY A MEMO AND NOT THE TWO LOOKUPS. A scan rebinds this source once per block, and the vector
// executor asks for each column it has not cached once per block as well, so both lookups ran on
// every block of every segment. Neither answer changes that often: the intern id does not change at
// all within a scan, and the field index changes only when the schema does, which is once per
// segment. On the OSPool scan fixture the interning alone was 11% of the single-term scan, three
// quarters of it hashing the same attribute name 1759 times, the rest taking the table's read lock
// to do it.
//
// A LINEAR SCAN, not a map: a query names a handful of attributes, and the executor hands back the
// same string value every time, so the comparison settles on identical string headers rather than
// on a hash and a memcmp.
func (s *blockVecSource) resolveRef(name string) (id uint32, idx int, known bool) {
	for i := range s.refs {
		r := &s.refs[i]
		if r.name != name {
			continue
		}
		if !r.known {
			return 0, -1, false
		}
		if r.schema != s.blk.schema {
			r.schema, r.idx = s.blk.schema, -1
			if j, ok := s.blk.schema.byID[r.id]; ok {
				r.idx = j
			}
		}
		return r.id, r.idx, true
	}
	r := colRef{name: name, idx: -1}
	r.id, r.known = s.c.intern.LookupID(name)
	if r.known {
		r.schema = s.blk.schema
		if j, ok := s.blk.schema.byID[r.id]; ok {
			r.idx = j
		}
	}
	s.refs = append(s.refs, r)
	return r.id, r.idx, r.known
}

// loadStr loads a string column, aliasing rather than copying -- copying is what a string predicate cannot
// afford, since one allocation per record made a string comparison slower here than in the row path.
//
// Two paths. With a DICTIONARY the column is a fixed-width code column plus a shared entry list, so a
// record's value is one indexed read; the dictionary parse and the code region are paid once per block.
// Without one the string region is POSITIONAL -- uvarint(len)+bytes per non-escaped string field in schema
// order -- so reaching a field means walking the fields before it, once per record. That walk measured 55%
// of a string scan and is why the dictionary exists.
func (s *blockVecSource) loadStr(idx int, id uint32, dst *vm.Vec) bool {
	b := s.blk
	dst.Mask = false
	// The dictionary path, when this field has one: the parse and the code column are read ONCE for the
	// block, then each record is a fixed-width code.
	if entries, ok := b.dictEntries(idx, s.bc, s.dictBufFor(idx)); ok {
		if codes, w, ok := b.dictCodes(idx, s.bc); ok {
			info, _ := b.strDictOf(idx)
			// CODES, not strings, when every record has one. Then a comparison against a literal is an
			// integer range test in the executor and no string is materialized at all. With escapes present
			// the column is mixed -- an escaped value comes from the cold tail as a real string, and a code
			// cannot represent it -- so those blocks deliver strings, which is also exactly the condition
			// noEscape already records for pruning. A computed cell is coded like a literal (colcomputed.go),
			// so a block whose only escapes are computed cells is all codes too.
			cb := b.computedBits(idx)
			if info.noEscape || b.valueEscapeFree(idx) {
				d := s.dictFor(idx)
				d.entries = entries
				dst.Dict = d
				for k := 0; k < b.n; k++ {
					c := dictCodeAt(codes, w, k)
					if c >= len(entries) {
						return false
					}
					dst.St[k], dst.I[k] = vm.VsDictCode, int64(c)
				}
				return true
			}
			ev := b.escapes()
			for k := 0; k < b.n; k++ {
				if testBit(ev.at(k), idx) && (cb == nil || !testBit(cb, k)) {
					dst.St[k] = vm.VsUndef // repaired from the cold tail below
					continue
				}
				c := dictCodeAt(codes, w, k)
				if c >= len(entries) {
					return false
				}
				dst.SetString(k, bytesToStr(entries[c]))
			}
			return s.fixEscapes(idx, id, dst)
		}
	}
	region, err := s.bc.stream(b, kindStr)
	if err != nil {
		return false
	}
	escFree := b.escapeFree(idx)
	ev, owned := b.escapes(), b.metaDict()
	for k := 0; k < b.n; k++ {
		esc := ev.at(k)
		if !escFree && testBit(esc, idx) {
			dst.St[k] = vm.VsUndef // repaired from the cold tail below
			continue
		}
		rec := region[b.strOffAt(k):b.strOffAt(k+1)]
		found := false
		for i := range b.schema.fields {
			// A field the dictionary owns is NOT in this region, so walking past it would misalign every
			// field after it.
			if b.schema.fields[i].kind != akString || testBit(esc, i) || dictOwnsIn(owned, i) {
				continue
			}
			l, n := binary.Uvarint(rec)
			if n <= 0 || int(l)+n > len(rec) {
				return false
			}
			if i == idx {
				if l == 0 {
					dst.SetString(k, "")
				} else {
					dst.SetString(k, unsafe.String(&rec[n], int(l)))
				}
				found = true
				break
			}
			rec = rec[n+int(l):]
		}
		if !found {
			return false
		}
	}
	if escFree {
		return true
	}
	return s.fixEscapes(idx, id, dst)
}

// dictFor returns the reusable resolver for one field, so two dictionary-encoded columns in the same
// expression never share one.
func (s *blockVecSource) dictFor(idx int) *blockDict {
	if s.dicts == nil {
		s.dicts = map[int]*blockDict{}
	}
	d := s.dicts[idx]
	if d == nil {
		d = &blockDict{}
		s.dicts[idx] = d
	}
	return d
}

// dictBufFor returns the per-field parse buffer, which is the resolver's own entry list: parsing into it
// refreshes exactly the resolver that will be asked about this field.
func (s *blockVecSource) dictBufFor(idx int) *[][]byte { return &s.dictFor(idx).entries }

// loadNum loads a numeric column, then repairs the escaped elements from the cold tail.
func (s *blockVecSource) loadNum(idx int, f adField, id uint32, dst *vm.Vec) bool {
	dst.Mask = false
	// RAW, at the stored width, when every record has a value here. The executor compares it without widening
	// -- lanes come from width, and widening to int64 before the kernel sees it throws three quarters of them
	// away at a 2-byte column. A column WITH escapes cannot be represented this way, since an escaped value
	// comes from the cold tail, so it takes the widening path below.
	//
	// Gated on an engine existing for this width: without one the raw form only costs widening later, so the
	// production build takes the ordinary path below and is unchanged.
	//
	// The state array is deliberately NOT filled. A raw vector leaves both I and St to ensureInts, and filling
	// St here as well made every widening path write it twice -- which cost 0.81x on the arithmetic shapes,
	// where both operands widen. Vec.IsTrue and CountTrue answer from Raw directly, which is what removes the
	// stale-state hazard that filling it was guarding against.
	if vm.RawColumnUseful(f.width, f.unsigned) && s.blk.valueEscapeFree(idx) {
		if raw, ok := s.blk.rawColumn(idx, s.bc); ok {
			dst.Raw, dst.RawWidth = raw, f.width
			dst.RawUnsigned, dst.RawReal = f.unsigned, f.kind == akReal
			return true
		}
	}
	if !s.blk.loadIntBatch(idx, s.bc, dst.I) {
		return false
	}
	st := vm.VsInt
	if f.kind == akReal {
		st = vm.VsReal
	}
	for k := 0; k < s.blk.n; k++ {
		dst.St[k] = st
	}
	if s.blk.valueEscapeFree(idx) {
		return true
	}
	return s.fixEscapes(idx, id, dst)
}

// loadBool loads a bit-packed boolean column. The bool bitset sits immediately after the escape bitmap in
// each record's hot region, so this is a strided read of uncompressed memory.
//
// Where the column has no escape it is delivered as a MASK, built a word at a time: a stored bit becomes a
// result bit with no per-element state byte in between, which is the shortest path storage-to-kernel in the
// whole executor. A column WITH escapes goes to the data form instead, because an escaped value need not be
// a boolean at all -- the attribute may hold a number or a string on some records -- and a mask cannot
// represent that. Converting later, if a logical operator wants one, then applies the operand truthiness
// the reference applies.
func (s *blockVecSource) loadBool(idx int, f adField, id uint32, dst *vm.Vec) bool {
	b := s.blk
	bits, stride, eb, bb := b.bitsBytes(), b.stride(), b.schema.escBytes, b.schema.boolBytes
	if b.valueEscapeFree(idx) {
		for w := range dst.Hi {
			start := w * 64
			end := start + 64
			if end > b.n {
				end = b.n
			}
			var lo uint64
			for k := start; k < end; k++ {
				base := k*stride + eb
				if testBit(bits[base:base+bb], f.boolBit) {
					lo |= 1 << uint(k-start)
				}
			}
			dst.Hi[w], dst.Lo[w] = 0, lo
		}
		dst.Mask = true
		return true
	}
	dst.Mask = false
	for k := 0; k < b.n; k++ {
		base := k*stride + eb
		dst.SetBool(k, testBit(bits[base:base+bb], f.boolBit))
	}
	return s.fixEscapes(idx, id, dst)
}

// escapeMissingHere reports whether the block's escape classification already PROVES record k's
// escape of field idx is a missing attribute. A missing attribute is by definition not in the cold
// tail, so the tail walk that would follow can only fail, and skipping it reaches the same element
// state by the same path -- the caller's not-found branch, held value and all.
//
// It is worth asking because the walk it skips is not cheap and almost always fails: the tail is a
// list of uvarint(id)+node entries scanned from the front, so proving an attribute ABSENT means
// parsing every entry of the record's tail, and fetching that tail is a block-cache lookup per
// element. Measured on the OSPool scan fixture, every escape of a numeric column was missing --
// 776 lookups on the single-term constraint and 3104 on the seven-term chain, walking 8051 and
// 98067 tail entries respectively to find nothing each time. The classification answers all of them
// from two bits. That matches the ratio the classification was built on, where 95.7% of escaped
// record x field pairs were missing rather than out-of-slot.
//
// A block that predates the classification, or a field that genuinely mixes the two, answers false
// and takes the walk as before.
func (b *columnarBlock) escapeMissingHere(idx, k int) bool {
	missing, ok := b.escapeIsMissing(idx, k)
	return ok && missing
}

// fixEscapes overwrites the elements whose value did not fit its slot. An escape means the value is
// MISSING or UNSTORABLE: missing is UNDEFINED, and any scalar literal is read from the cold tail --
// including one of the wrong type for the column, since a number where the schema expects a string is
// exactly what escaping is for. Only a computed expression declines, because only the ordinary
// evaluator can resolve one against the rest of the ad.
//
// Reading the value as whatever type it actually is, rather than insisting it match the column, is what
// keeps a handful of odd records from declining a whole block: the kernels route a mismatched type
// through the parity hook and get the reference's answer for it.
func (s *blockVecSource) fixEscapes(idx int, id uint32, dst *vm.Vec) bool {
	// A computed cell's value is in the column the loader just read (colcomputed.go), so it is not an
	// escape here: the element already holds it.
	cb := s.blk.computedBits(idx)
	ev := s.blk.escapes()
	for k := 0; k < s.blk.n; k++ {
		if !testBit(ev.at(k), idx) || (cb != nil && testBit(cb, k)) {
			continue
		}
		// A block columnarized before computed values moved into the column keeps them beside it.
		node, found := s.blk.computedNode(k, idx, s.bc)
		var err error
		if !found && !s.blk.escapeMissingHere(idx, k) {
			node, found, err = s.blk.escapedNode(k, id, s.bc)
		}
		if err != nil {
			return false
		}
		if !found {
			if !s.blk.heldAt(k, id) {
				dst.St[k] = vm.VsUndef
				continue
			}
			// The value stayed in the record uncomputed (an expression the builder could not compute,
			// or one whose value did not fit the column): this one record may be evaluated alone where
			// that is exactly the scan's answer, as the other column readers do (see heldValueNode).
			// Anything else gives the block to the per-record resolver.
			held, ok := s.blk.heldValueNode(k, id, s.bc)
			if !ok {
				return false
			}
			node = held
		}
		lit, ok := scalarValue(node)
		if !ok {
			return false // a computed expression
		}
		switch lit.Kind {
		case wire.LitInt:
			dst.SetInt(k, lit.Int)
		case wire.LitReal:
			dst.SetReal(k, lit.Real)
		case wire.LitBool:
			dst.SetBool(k, lit.Bool)
		case wire.LitString:
			dst.SetString(k, lit.Str)
		case wire.LitUndef:
			dst.St[k] = vm.VsUndef
		default:
			dst.St[k] = vm.VsError
		}
	}
	return true
}

// VectorEvalCount counts records satisfying q, evaluating it a column at a time.
//
// ok=false only when there is no columnar state at all; individual blocks that cannot be vectorized
// are served by colScope, and segments without a block by a row walk, so the answer is always complete.
func (c *Collection) VectorEvalCount(q *vm.Query) (int, bool) {
	return c.vectorEvalCountAs(q, false)
}

func (c *Collection) vectorEvalCountAs(q *vm.Query, redact bool) (int, bool) {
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
	resolver := cs.resolve
	src := &blockVecSource{c: c, bc: st.cache}
	scratch := vecScratchPool.Get().(*vm.VecScratch) //nolint:errcheck // the pool's New returns exactly this type
	defer func() {
		scratch.Release()
		vecScratchPool.Put(scratch)
	}()
	var live []uint64
	var split vecSplit
	defer func() { lastVecSplit.Store(&split) }()
	count := 0
	for _, sh := range c.shards {
		s0, wins := sh.snapshot()
		for _, w := range wins {
			if sides.excludes(c, w) {
				split.prunedSegs++
				continue
			}
			// The CurrentTime-folded form where the window is proven free of CurrentTime.
			sd := sides.at(w)
			q, m, fallbackM := sd.q, sd.m, sd.rm
			seg := w.seg.colblk.Load()
			if seg == nil || seg.schema() == nil {
				split.rowWindows++
				count += c.rowEvalWindow(w, s0, fallbackM)
				continue
			}
			pruneIdxs, prunePreds := sd.tests(c, seg.schema())
			strEq := sd.stringEq(c, seg.schema())
			base := 0
			for bi, blk := range seg.blocks {
				if len(prunePreds) > 0 && !blockMayMatch(blk, pruneIdxs, prunePreds) {
					split.prunedBlocks++
					base += blk.n
					continue
				}
				// The string analogue of a zone: a value no dictionary entry folds equal to cannot be in
				// this block, so skip it without reading a single code.
				if len(strEq) > 0 && blk.dictPrunes(strEq, st.cache, &src.dictBuf) {
					split.prunedBlocks++
					base += blk.n
					continue
				}
				// Visibility first, once. The vectorized path needs the mask anyway to count, and
				// knowing how much of the block is live is what decides whether vectorizing it is
				// worth doing at all.
				// Visibility as a BITMAP, so counting the survivors is a popcount per 64 records
				// rather than a branch per record, and so the result mask can be ANDed with it
				// directly instead of consulted element by element.
				words := vm.MaskWords(blk.n)
				if cap(live) < words {
					live = make([]uint64, words)
				}
				live = live[:words]
				for i := range live {
					live[i] = 0
				}
				nLive := 0
				for k := 0; k < blk.n; k++ {
					gk := base + k
					if gk >= seg.offsLen() {
						break
					}
					o := seg.offAt(gk)
					if w.visible(o, s0) {
						live[k/64] |= 1 << uint(k%64)
						nLive++
					}
				}
				if nLive == 0 {
					split.emptyBlocks++
					base += blk.n
					continue
				}
				if nLive*minLiveDen < blk.n*minLiveNum {
					split.churnBlocks++
					cs.setBlock(blk)
					cs.setGroups(seg, bi)
					count += c.countBlockScoped(cs, resolver, m, fallbackM, w, seg, blk, base, s0)
					base += blk.n
					continue
				}
				src.blk = blk
				src.setGroups(seg, bi)
				vec, ok := q.VecEval(src, blk.n, scratch)
				if !ok {
					// This block only. Every other block still vectorizes.
					split.scopeBlocks++
					cs.setBlock(blk)
					cs.setGroups(seg, bi)
					count += c.countBlockScoped(cs, resolver, m, fallbackM, w, seg, blk, base, s0)
					base += blk.n
					continue
				}
				split.vecBlocks++
				count += vec.CountTrue(live)
				base += blk.n
			}
		}
		releaseWindows(wins)
	}
	return count, true
}
