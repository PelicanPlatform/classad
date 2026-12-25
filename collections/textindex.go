package collections

import (
	"bytes"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/RoaringBitmap/roaring/v2"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections/vm"
	"github.com/PelicanPlatform/classad/collections/wire"
)

// Full-text indexes: an inverted index from token to the records holding it, one roaring bitmap
// per token per segment, kept in the segment's index sidecar beside the categorical, value and
// composite postings. It serves the textMatch and textMatchAll built-ins (classad/textsearch.go),
// whose tokenizer it shares, and like every other index it only narrows: the candidates it hands
// the scan are re-verified by evaluating the query.
//
// A text index covers either a SET of attributes or, as the GLOBAL index "*", every non-private
// attribute whose value is a string literal:
//
//   - a set index posts each token of each listed attribute's string-literal value. An attribute
//     holding anything else that might EVALUATE to a string -- an expression, a list -- puts the
//     record in the index's exception set, which is a candidate for every query;
//   - the global index posts the tokens of every string-literal attribute and has no exceptions,
//     because textMatchAll itself searches only literals (see classad.TextFieldsOf).
//
// textMatch(subject, q) over the attributes P is answered by any set indexes whose attributes
// together cover P: a token posted under an attribute outside P only widens the candidates. The
// global index answers textMatchAll only -- it says nothing about an attribute holding an
// expression, which textMatch evaluates.

// TextIndexAll is the attribute list that configures the global text index.
const TextIndexAll = "*"

// maxTextIndexAttrs bounds a set index's width, and maxSidecarTexts the text directory a sidecar
// may declare, so a corrupt length cannot make a parser allocate without limit.
const (
	maxTextIndexAttrs = 64
	maxSidecarTexts   = 256
)

// textSpec is one configured text index.
type textSpec struct {
	// key identifies the index: "*" for the global one, else the folded attribute names, sorted
	// and joined by "+". It is derived from names alone, so it is the same in every process and
	// is what a sidecar records.
	key   string
	all   bool
	names []string // the configured spelling, sorted by folded name (display, explain)
	ids   []uint32 // resolved attribute ids, parallel to names; nil for the global index
}

// TextIndexRefusal is a configured text index that could not be installed, and why.
type TextIndexRefusal struct {
	Attrs  []string
	Reason string
}

func (r TextIndexRefusal) String() string {
	return fmt.Sprintf("text index on (%s): %s", strings.Join(r.Attrs, ", "), r.Reason)
}

// normalizeTextAttrs validates one configured text index and returns its identity: the folded,
// sorted, de-duplicated names (with their configured spelling) or the global marker.
func normalizeTextAttrs(attrs []string) (key string, names []string, all bool, reason string) {
	if len(attrs) == 0 {
		return "", nil, false, "no attributes"
	}
	seen := map[string]string{}
	for _, a := range attrs {
		a = strings.TrimSpace(a)
		switch {
		case a == TextIndexAll:
			if len(attrs) != 1 {
				return "", nil, false, `"*" (every string attribute) cannot be combined with named attributes`
			}
			return TextIndexAll, nil, true, ""
		case a == "":
			return "", nil, false, "empty attribute name"
		case strings.ContainsAny(a, ".[]+* \t"):
			return "", nil, false, fmt.Sprintf("%q is not a plain attribute name", a)
		}
		f := strings.ToLower(a)
		if _, dup := seen[f]; !dup {
			seen[f] = a
		}
	}
	if len(seen) > maxTextIndexAttrs {
		return "", nil, false, fmt.Sprintf("more than %d attributes", maxTextIndexAttrs)
	}
	folded := make([]string, 0, len(seen))
	for f := range seen {
		folded = append(folded, f)
	}
	sort.Strings(folded)
	for _, f := range folded {
		names = append(names, seen[f])
	}
	return strings.Join(folded, "+"), names, false, ""
}

// newTextSpecs resolves configured text indexes, refusing the malformed ones.
func (s *indexSpec) newTextSpecs(intern *wire.InternTable, lists [][]string) ([]textSpec, []TextIndexRefusal) {
	var out []textSpec
	var refused []TextIndexRefusal
	have := map[string]bool{}
	for _, l := range lists {
		key, names, all, why := normalizeTextAttrs(l)
		if why != "" {
			refused = append(refused, TextIndexRefusal{Attrs: append([]string(nil), l...), Reason: why})
			continue
		}
		if have[key] {
			continue
		}
		ts := textSpec{key: key, all: all, names: names}
		if !all {
			ts.ids = make([]uint32, len(names))
			ok := true
			for i, n := range names {
				id, idOK := s.textAttrID(intern, n)
				if !idOK {
					refused = append(refused, TextIndexRefusal{Attrs: append([]string(nil), l...),
						Reason: fmt.Sprintf("%q cannot be indexed", n)})
					ok = false
					break
				}
				ts.ids[i] = id
			}
			if !ok {
				continue
			}
		}
		have[key] = true
		out = append(out, ts)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].key < out[j].key })
	return out, refused
}

// textAttrID resolves a text-indexed attribute to the id its value is read by -- the interned id,
// or for an inline spec the synthetic one, registering the name so attrNode can read it. A name
// already configured as a nested PATH is refused: the two share an id and a text index reads the
// top-level attribute.
func (s *indexSpec) textAttrID(intern *wire.InternTable, name string) (uint32, bool) {
	var id uint32
	if intern == nil {
		var ok bool
		if id, ok = s.inlineID(name); !ok {
			return 0, false
		}
	} else {
		id = intern.Intern(name)
	}
	if _, isPath := s.paths[id]; isPath {
		return 0, false
	}
	return id, true
}

// setTexts replaces the configured text indexes and re-signs the spec.
func (s *indexSpec) setTexts(intern *wire.InternTable, lists [][]string) []TextIndexRefusal {
	var refused []TextIndexRefusal
	s.texts, refused = s.newTextSpecs(intern, lists)
	s.gen = s.signature()
	return refused
}

// textLists renders the configured text indexes as the attribute lists that configure them.
func (s *indexSpec) textLists() [][]string {
	if s == nil {
		return nil
	}
	out := make([][]string, 0, len(s.texts))
	for _, ts := range s.texts {
		if ts.all {
			out = append(out, []string{TextIndexAll})
		} else {
			out = append(out, append([]string(nil), ts.names...))
		}
	}
	return out
}

// hasText reports whether a text index with this key is configured.
func (s *indexSpec) hasText(key string) bool {
	return slices.ContainsFunc(s.texts, func(ts textSpec) bool { return ts.key == key })
}

// --- per-segment postings --------------------------------------------------------------------

// textPostings is one text index's postings in one segment: token -> records holding it. It is
// immutable once finished: extending a segment's index builds new postings.
type textPostings struct {
	spec   textSpec
	post   map[string]*roaring.Bitmap
	exc    *roaring.Bitmap // records with a listed attribute the index cannot read (set index only)
	sorted []string        // post's keys, ascending; filled by finish (prefix search)

	// blob is sorted laid end to end, and ends[i] where sorted[i] ends in it: the layout of a
	// sidecar text block, which suffix and substring requirements search (textBlobScan). Built on
	// the first such query, since most never ask one.
	blobOnce sync.Once
	blob     []byte
	ends     []uint32
}

func newTextPostings(ts textSpec) *textPostings {
	return &textPostings{spec: ts, post: map[string]*roaring.Bitmap{}, exc: roaring.New()}
}

// tokenBlob returns blob and ends, building them on first use.
func (tp *textPostings) tokenBlob() ([]byte, []uint32) {
	tp.blobOnce.Do(func() {
		n := 0
		for _, t := range tp.sorted {
			n += len(t)
		}
		tp.blob = make([]byte, 0, n)
		tp.ends = make([]uint32, len(tp.sorted))
		for i, t := range tp.sorted {
			tp.blob = append(tp.blob, t...)
			tp.ends[i] = uint32(len(tp.blob))
		}
	})
	return tp.blob, tp.ends
}

func (tp *textPostings) finish() {
	tp.sorted = make([]string, 0, len(tp.post))
	for k := range tp.post {
		tp.sorted = append(tp.sorted, k)
	}
	sort.Strings(tp.sorted)
}

// postTokens posts record o under every token of s.
func (tp *textPostings) postTokens(o uint32, s string) {
	classad.TextTokenize(s, func(tok string) bool {
		addOffset(tp.post, tok, o)
		return true
	})
}

// indexTextRecord posts record o into one text index.
//
// An attribute sealed at rest is stored as ciphertext but evaluated as its plaintext, so the index
// can say nothing about it: a record carrying one is an exception, a candidate for every query.
// (Posting the plaintext instead would write a secret into the sidecar.)
func (si *segIndex) indexTextRecord(o uint32, ad wire.Ad, spec *indexSpec, dict *segDictHandle, c *Collection, ts textSpec) {
	tp := si.text[ts.key]
	sealed := func(name string) bool { return c.sealer != nil && c.shouldEncrypt(name) }
	if ts.all {
		forEachTextAttr(ad, dict, c.intern, func(name string, node []byte) {
			if classad.IsPrivateAttribute(name) {
				return
			}
			// Sealed by today's policy, or stored sealed under an earlier one: either way the
			// evaluator may see plaintext the index cannot.
			if sealed(name) || wire.IsEncryptedNode(node) {
				tp.exc.Add(o)
				return
			}
			if lit, ok := wire.LiteralValue(node); ok && lit.Kind == wire.LitString {
				tp.postTokens(o, lit.Str)
			}
		})
		return
	}
	for i, id := range ts.ids {
		node, ok := spec.attrNode(ad, id, dict)
		if !ok {
			continue // absent: no field, and the evaluator finds none either
		}
		if sealed(ts.names[i]) || wire.IsEncryptedNode(node) {
			tp.exc.Add(o)
			continue
		}
		lit, isLit := wire.LiteralValue(node)
		switch {
		case isLit && lit.Kind == wire.LitString:
			tp.postTokens(o, lit.Str)
		case isLit:
			// A number, boolean, undefined or error literal is not a field of textMatch: a lone
			// subject of that kind is ERROR or UNDEFINED, a list element of it is skipped.
		default:
			// An expression or a list may evaluate to text the index never saw.
			tp.exc.Add(o)
		}
	}
}

// forEachTextAttr calls fn with each attribute's name and node, for any of the three record
// encodings: inline names, interned ids, or ids local to the segment's dictionary.
func forEachTextAttr(ad wire.Ad, dict *segDictHandle, intern *wire.InternTable, fn func(name string, node []byte)) {
	if dict != nil {
		ad.ForEach(func(id uint32, node []byte) bool {
			if name, ok := dict.resolve(id); ok {
				fn(name, node)
			}
			return true
		})
		return
	}
	ad.ForEachNamed(intern, func(name string, node []byte) bool {
		fn(name, node)
		return true
	})
}

// --- planning --------------------------------------------------------------------------------

// textUsable is the planned form of a full-text probe: the text indexes whose union answers it,
// and what every match must contain.
type textUsable struct {
	keys       []string
	exact      []string
	prefixes   []string
	suffixes   []string
	substrings []string
	label      string // for explain: "textMatch(Cmd+Args)" / "textMatchAll"
}

// textProbeLabel renders a text probe for explain and reasons.
func textProbeLabel(p vm.Probe) string {
	if p.Text == nil {
		return p.Attr
	}
	if p.Text.All {
		return "textMatchAll"
	}
	return "textMatch(" + strings.Join(p.Text.Attrs, "+") + ")"
}

// textUsableFor plans a full-text probe against the configured text indexes. textMatchAll needs
// the global index. textMatch over P needs, for each attribute of P, a set index holding it; the
// smallest such index is chosen per attribute, so a probe on one attribute prefers that
// attribute's own index to a wide one.
func (s *indexSpec) textUsableFor(p vm.Probe) (usableProbe, bool) {
	if p.Text == nil || len(s.texts) == 0 {
		return usableProbe{}, false
	}
	tu := &textUsable{exact: p.Text.Exact, prefixes: p.Text.Prefixes, suffixes: p.Text.Suffixes,
		substrings: p.Text.Substrings, label: textProbeLabel(p)}
	if len(textRequirements(tu)) == 0 {
		// Nothing to look up: the intersection of no requirements would admit only the
		// exceptions, not every record.
		return usableProbe{}, false
	}
	if p.Text.All {
		if !s.hasText(TextIndexAll) {
			return usableProbe{}, false
		}
		tu.keys = []string{TextIndexAll}
	} else {
		for _, a := range p.Text.Attrs {
			f := strings.ToLower(a)
			best := -1
			for i, ts := range s.texts {
				if ts.all || !slices.ContainsFunc(ts.names, func(n string) bool { return strings.EqualFold(n, f) }) {
					continue
				}
				if best < 0 || len(ts.names) < len(s.texts[best].names) {
					best = i
				}
			}
			if best < 0 {
				return usableProbe{}, false
			}
			if k := s.texts[best].key; !slices.Contains(tu.keys, k) {
				tu.keys = append(tu.keys, k)
			}
		}
		sort.Strings(tu.keys)
	}
	return usableProbe{op: vm.TextOp, text: tu}, true
}

// --- the in-RAM tier ---------------------------------------------------------------------------

func (si *segIndex) textCovers(tu *textUsable) bool {
	for _, k := range tu.keys {
		if si.text[k] == nil {
			return false
		}
	}
	return true
}

// textOffsets returns the records that may satisfy a text probe: those holding every required
// token (in any of the answering indexes), plus every index's exceptions.
func (si *segIndex) textOffsets(tu *textUsable) *roaring.Bitmap {
	tps := make([]*textPostings, 0, len(tu.keys))
	for _, k := range tu.keys {
		tp := si.text[k]
		if tp == nil {
			return si.allOffsets() // not covered: rule nothing out
		}
		tps = append(tps, tp)
	}
	acc := textIntersect(textRequirements(tu), func(r textReq) textHit {
		var bms []*roaring.Bitmap
		var card float64
		for _, tp := range tps {
			tp.forEachPosting(r, func(bm *roaring.Bitmap) {
				bms = append(bms, bm)
				card += float64(bm.GetCardinality())
			})
		}
		return textHit{n: len(bms), at: func(i int) *roaring.Bitmap { return bms[i] }, card: card}
	})
	for _, tp := range tps {
		acc.Or(tp.exc)
	}
	return acc
}

// forEachPosting calls fn with the posting of every token r admits: one token's, a prefix run's
// (a binary search of the sorted tokens), or for a suffix or substring every matching token's,
// found by searching the whole dictionary.
func (tp *textPostings) forEachPosting(r textReq, fn func(*roaring.Bitmap)) {
	switch r.kind {
	case textExact:
		if bm := tp.post[r.tok]; bm != nil {
			fn(bm)
		}
	case textPrefix:
		from, to := sortedPrefixSpan(tp.sorted, r.tok)
		for i := from; i < to; i++ {
			fn(tp.post[tp.sorted[i]])
		}
	default:
		blob, ends := tp.tokenBlob()
		textBlobScan(blob, len(ends), func(i int) int { return int(ends[i]) }, r, func(i int) {
			fn(tp.post[tp.sorted[i]])
		})
	}
}

func (si *segIndex) textReqCount(tps []*textPostings, r textReq) float64 {
	var n float64
	for _, tp := range tps {
		tp.forEachPosting(r, func(bm *roaring.Bitmap) { n += float64(bm.GetCardinality()) })
	}
	return n
}

func (si *segIndex) textEstimate(up usableProbe) float64 {
	tu := up.text
	tps := make([]*textPostings, 0, len(tu.keys))
	var exc float64
	for _, k := range tu.keys {
		tp := si.text[k]
		if tp == nil {
			return math.MaxFloat64
		}
		tps = append(tps, tp)
		exc += float64(tp.exc.GetCardinality())
	}
	return textEstimateFrom(textRequirements(tu), exc, func(r textReq) float64 { return si.textReqCount(tps, r) })
}

// --- shared --------------------------------------------------------------------------------------

// textReq is one necessary condition of a text probe: a token that must appear, or a prefix,
// suffix or substring some token must begin with, end with, or contain.
type textReq struct {
	tok  string
	kind textReqKind
}

type textReqKind uint8

const (
	textExact textReqKind = iota
	textPrefix
	textSuffix
	textSubstring
)

// scans reports whether r is answered by walking a segment's whole token dictionary: the sorted
// order finds a token or a prefix run by binary search, but says nothing about how a token ends.
// A walk costs time proportional to the dictionary, not to the postings it finds.
func (r textReq) scans() bool { return r.kind == textSuffix || r.kind == textSubstring }

// textBlobScan calls fn, in ascending order, with the index of every one of n tokens that ends
// with, or contains, a suffix or substring requirement's text. The tokens are laid end to end in
// blob, token i ending at end(i) and beginning where token i-1 ends.
//
// It searches the whole blob with bytes.Index rather than token by token. An occurrence belongs to
// the token it starts in, and the first occurrence at or after a token's start decides that token:
// a substring is in it exactly when that occurrence ends inside it (a later one would end later
// still), and a suffix is checked on the token directly. The search then resumes at the next
// token's start, so an occurrence that runs across a boundary never matches.
func textBlobScan(blob []byte, n int, end func(i int) int, r textReq, fn func(i int)) {
	if r.tok == "" {
		for i := range n {
			fn(i) // every token ends with, and contains, the empty string
		}
		return
	}
	pat := []byte(r.tok)
	lo := 0 // the first token not yet decided
	for pos := 0; pos < len(blob); {
		j := bytes.Index(blob[pos:], pat)
		if j < 0 {
			return
		}
		at := pos + j
		i := lo + sort.Search(n-lo, func(k int) bool { return end(lo+k) > at })
		if i >= n {
			return // a corrupt block: nothing past the last token
		}
		start, hi := 0, end(i)
		if i > 0 {
			start = end(i - 1)
		}
		var ok bool
		if r.kind == textSubstring {
			ok = at+len(pat) <= hi
		} else {
			ok = bytes.HasSuffix(blob[start:hi], pat)
		}
		if ok {
			fn(i)
		}
		pos, lo = hi, i+1
	}
}

// textRequirements lists a probe's requirements, the lookups before the dictionary scans.
func textRequirements(tu *textUsable) []textReq {
	out := make([]textReq, 0, len(tu.exact)+len(tu.prefixes)+len(tu.suffixes)+len(tu.substrings))
	for _, t := range tu.exact {
		out = append(out, textReq{tok: t})
	}
	for _, p := range tu.prefixes {
		out = append(out, textReq{tok: p, kind: textPrefix})
	}
	for _, p := range tu.suffixes {
		out = append(out, textReq{tok: p, kind: textSuffix})
	}
	for _, p := range tu.substrings {
		out = append(out, textReq{tok: p, kind: textSubstring})
	}
	return out
}

// textHit is the postings one requirement admits in a segment: n of them, the i'th read by at
// (lazily, so a requirement the intersection never reaches reads none), card records in all.
type textHit struct {
	n    int
	at   func(i int) *roaring.Bitmap
	card float64
}

// textIntersect ANDs the records each requirement admits, most selective first. postings is asked
// once per requirement, so a dictionary scan is paid once whatever the ordering, and reqs lists the
// lookups first (textRequirements), so a lookup with no posting answers before any scan is paid.
func textIntersect(reqs []textReq, postings func(textReq) textHit) *roaring.Bitmap {
	hits := make([]textHit, 0, len(reqs))
	for _, r := range reqs {
		h := postings(r)
		if h.n == 0 {
			return roaring.New() // no token satisfies it: nothing here matches
		}
		hits = append(hits, h)
	}
	slices.SortStableFunc(hits, func(a, b textHit) int { return cmpFloat64(a.card, b.card) })
	var acc *roaring.Bitmap
	for _, h := range hits {
		bm := unionPostings(h.n, h.at)
		if acc == nil {
			acc = bm
		} else {
			acc.And(bm)
		}
		if acc.IsEmpty() {
			break
		}
	}
	if acc == nil {
		acc = roaring.New()
	}
	return acc
}

// textEstimateFrom estimates a text probe's candidates as its most selective requirement's
// posting count plus the exceptions. It is 0 -- which lets a segment be skipped -- only when some
// requirement has no posting at all and no record is exceptional, which is a proof, not a guess.
//
// A suffix or substring requirement is counted by scanning the dictionary (textReq.scans), so the
// lookups are counted first and the scans are skipped once a lookup has proved the segment empty.
func textEstimateFrom(reqs []textReq, exc float64, count func(textReq) float64) float64 {
	best := math.MaxFloat64
	for _, scans := range []bool{false, true} {
		for _, r := range reqs {
			if r.scans() != scans || best == 0 {
				continue
			}
			if n := count(r); n < best {
				best = n
			}
		}
	}
	if best == math.MaxFloat64 {
		return math.MaxFloat64
	}
	return best + exc
}

// sortedPrefixSpan returns the run [from, to) of sorted keys beginning with p.
func sortedPrefixSpan(sorted []string, p string) (from, to int) {
	from = sort.SearchStrings(sorted, p)
	to = from
	for to < len(sorted) && strings.HasPrefix(sorted[to], p) {
		to++
	}
	return from, to
}

func cmpFloat64(a, b float64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// --- sidecar ---------------------------------------------------------------------------------
//
// v13 appends a text directory after the composite directory: textN u32, then per index
// { keyLen u32; key bytes; blockOff u32 }. A text block is:
//
//	excOff u32; n u32; keyOff [n+1] u32 (delimit the sorted tokens in blob); bmOff [n] u32;
//	cnt [n] u32 (each posting's cardinality, so estimates page in no bitmap); blob
//
// A v12 or older sidecar has no text directory, so its segment is uncovered for every text probe
// and is scanned until the backfill rebuilds it (coversSpec).

type textBlk struct {
	key    string
	excOff uint32
	toks   []string
	bmOffs []uint32
	cnts   []uint32
}

// emitTextBlocks writes each text index's postings into the bitmaps region via emit.
func emitTextBlocks(si *segIndex, emit func(*roaring.Bitmap) (uint32, error), release bool) ([]textBlk, error) {
	blks := make([]textBlk, 0, len(si.text))
	for key, tp := range si.text {
		toks := tp.sorted
		if toks == nil {
			tp.finish()
			toks = tp.sorted
		}
		blk := textBlk{key: key, toks: toks, bmOffs: make([]uint32, len(toks)), cnts: make([]uint32, len(toks))}
		for i, t := range toks {
			bm := tp.post[t]
			var err error
			if blk.bmOffs[i], err = emit(bm); err != nil {
				return nil, err
			}
			blk.cnts[i] = uint32(bm.GetCardinality())
			if release {
				tp.post[t] = nil // written; see buildSidecarIndexReleasing
			}
		}
		var err error
		if blk.excOff, err = emit(tp.exc); err != nil {
			return nil, err
		}
		blks = append(blks, blk)
	}
	sort.Slice(blks, func(i, j int) bool { return blks[i].key < blks[j].key })
	return blks, nil
}

// appendTextDirectory writes the text directory, returning the positions of the block-offset
// placeholders to backpatch.
func appendTextDirectory(b []byte, blks []textBlk) ([]byte, []int) {
	b = appendU32(b, uint32(len(blks)))
	slots := make([]int, len(blks))
	for i := range blks {
		b = appendBytes(b, []byte(blks[i].key))
		slots[i] = len(b)
		b = appendU32(b, 0)
	}
	return b, slots
}

// appendTextBlock writes one text block.
func appendTextBlock(b []byte, blk *textBlk) []byte {
	b = appendU32(b, blk.excOff)
	b = appendU32(b, uint32(len(blk.toks)))
	var blob []byte
	offs := make([]uint32, len(blk.toks)+1)
	for i, t := range blk.toks {
		offs[i] = uint32(len(blob))
		blob = append(blob, t...)
	}
	offs[len(blk.toks)] = uint32(len(blob))
	for _, o := range offs {
		b = appendU32(b, o)
	}
	for _, o := range blk.bmOffs {
		b = appendU32(b, o)
	}
	for _, c := range blk.cnts {
		b = appendU32(b, c)
	}
	return append(b, blob...)
}

// mmapText is one text index's sidecar directory entry.
type mmapText struct {
	key string
	off uint32
}

// parseTextDirectory reads the v13 text directory.
func parseTextDirectory(m *cursor) ([]mmapText, error) {
	n := m.u32()
	if n > maxSidecarTexts {
		return nil, fmt.Errorf("archive: corrupt sidecar: %d text indexes", n)
	}
	out := make([]mmapText, 0, n)
	for i := uint32(0); i < n; i++ {
		key := string(m.bytes())
		out = append(out, mmapText{key: key, off: m.u32()})
	}
	return out, m.err
}

func (si *mmapSegIndex) textBlock(key string) (uint32, bool) {
	for _, t := range si.texts {
		if t.key == key {
			return t.off, true
		}
	}
	return 0, false
}

func (si *mmapSegIndex) textCovers(tu *textUsable) bool {
	for _, k := range tu.keys {
		if _, ok := si.textBlock(k); !ok {
			return false
		}
	}
	return true
}

// textBases returns a text block's token count and the offsets of its arrays.
func (si *mmapSegIndex) textBases(blk uint32) (n, keyOffBase, bmOffBase, cntBase, blobBase uint32) {
	n = le32(si.data, blk+4)
	keyOffBase = blk + 8
	bmOffBase = keyOffBase + 4*(n+1)
	cntBase = bmOffBase + 4*n
	blobBase = cntBase + 4*n
	return
}

func (si *mmapSegIndex) textTok(blk uint32, i int) []byte {
	_, keyOffBase, _, _, blobBase := si.textBases(blk)
	lo := le32(si.data, keyOffBase+4*uint32(i))
	hi := le32(si.data, keyOffBase+4*uint32(i+1))
	return si.data[blobBase+lo : blobBase+hi]
}

// textLowerBound is the first token index >= t.
func (si *mmapSegIndex) textLowerBound(blk uint32, t string) int {
	n, _, _, _, _ := si.textBases(blk)
	return sort.Search(int(n), func(i int) bool { return cmpStrBytes(t, si.textTok(blk, i)) <= 0 })
}

// textSpan returns the token run [from, to) an exact or prefix requirement matches: one token, or a
// prefix run.
func (si *mmapSegIndex) textSpan(blk uint32, r textReq) (from, to int) {
	n, _, _, _, _ := si.textBases(blk)
	from = si.textLowerBound(blk, r.tok)
	if r.kind != textPrefix {
		if from < int(n) && cmpStrBytes(r.tok, si.textTok(blk, from)) == 0 {
			return from, from + 1
		}
		return from, from
	}
	to = from
	for to < int(n) && strings.HasPrefix(string(si.textTok(blk, to)), r.tok) {
		to++
	}
	return from, to
}

// textForEach calls fn with the index of every token of block blk that r admits.
func (si *mmapSegIndex) textForEach(blk uint32, r textReq, fn func(i int)) {
	if r.scans() {
		si.textScan(blk, r, fn)
		return
	}
	from, to := si.textSpan(blk, r)
	for i := from; i < to; i++ {
		fn(i)
	}
}

// textScan calls fn with the index of every token of block blk that a suffix or substring
// requirement admits, searching the block's blob in place (textBlobScan).
func (si *mmapSegIndex) textScan(blk uint32, r textReq, fn func(i int)) {
	n, keyOffBase, _, _, blobBase := si.textBases(blk)
	if n == 0 {
		return
	}
	end := func(i int) int { return int(le32(si.data, keyOffBase+4*uint32(i+1))) }
	textBlobScan(si.data[blobBase:blobBase+le32(si.data, keyOffBase+4*n)], int(n), end, r, fn)
}

func (si *mmapSegIndex) textReqCount(blks []uint32, r textReq) float64 {
	var c float64
	for _, blk := range blks {
		_, _, _, cntBase, _ := si.textBases(blk)
		si.textForEach(blk, r, func(i int) { c += float64(le32(si.data, cntBase+4*uint32(i))) })
	}
	return c
}

func (si *mmapSegIndex) textBlocks(tu *textUsable) ([]uint32, bool) {
	blks := make([]uint32, 0, len(tu.keys))
	for _, k := range tu.keys {
		blk, ok := si.textBlock(k)
		if !ok {
			return nil, false
		}
		blks = append(blks, blk)
	}
	return blks, true
}

func (si *mmapSegIndex) textOffsets(tu *textUsable) *roaring.Bitmap {
	blks, ok := si.textBlocks(tu)
	if !ok {
		return si.allOffsets()
	}
	acc := textIntersect(textRequirements(tu), func(r textReq) textHit {
		var offs []uint32 // each admitted token's bitmap offset
		var card float64
		for _, blk := range blks {
			_, _, bmOffBase, cntBase, _ := si.textBases(blk)
			si.textForEach(blk, r, func(i int) {
				offs = append(offs, le32(si.data, bmOffBase+4*uint32(i)))
				card += float64(le32(si.data, cntBase+4*uint32(i)))
			})
		}
		return textHit{n: len(offs), at: func(i int) *roaring.Bitmap { return si.bitmapAt(offs[i]) }, card: card}
	})
	for _, blk := range blks {
		acc.Or(si.bitmapAt(le32(si.data, blk)))
	}
	return acc
}

func (si *mmapSegIndex) textEstimate(up usableProbe) float64 {
	blks, ok := si.textBlocks(up.text)
	if !ok {
		return math.MaxFloat64
	}
	var exc float64
	for _, blk := range blks {
		exc += float64(si.bitmapAt(le32(si.data, blk)).GetCardinality())
	}
	return textEstimateFrom(textRequirements(up.text), exc, func(r textReq) float64 { return si.textReqCount(blks, r) })
}

// coversTexts reports whether the sidecar carries every configured text index.
func (si *mmapSegIndex) coversTexts(spec *indexSpec) bool {
	for _, ts := range spec.texts {
		if _, ok := si.textBlock(ts.key); !ok {
			return false
		}
	}
	return true
}

// --- configuration ---------------------------------------------------------------------------

// TextIndexes returns the configured full-text indexes, each as the attribute list that configures
// it ({"*"} for the global one), in key order.
func (c *Collection) TextIndexes() [][]string { return c.spec.Load().textLists() }

// TextIndexRefusals returns the configured text indexes this collection could not install, and
// why. Fixed at construction, like CompositeRefusals.
func (c *Collection) TextIndexRefusals() []TextIndexRefusal {
	return append([]TextIndexRefusal(nil), c.textRefused...)
}

// AddTextIndex adds a full-text index over attrs -- one attribute, several searched together, or
// {"*"} for every non-private string attribute -- and reports whether the configuration changed.
// Like AddIndex it changes only the configuration: existing segments gain postings at the next
// Reindex, and until then a text query scans them.
func (c *Collection) AddTextIndex(attrs []string) (bool, error) {
	key, _, _, why := normalizeTextAttrs(attrs)
	if why != "" {
		return false, fmt.Errorf("text index: %s", why)
	}
	for {
		cur := c.spec.Load()
		if cur.hasText(key) {
			return false, nil
		}
		next := cur.clone()
		var intern *wire.InternTable
		if !next.inline {
			intern = c.intern
		}
		lists := append(next.textLists(), attrs)
		if refused := next.setTexts(intern, lists); len(refused) > 0 {
			return false, fmt.Errorf("%s", refused[0].String())
		}
		if c.spec.CompareAndSwap(cur, next) {
			return true, nil
		}
	}
}

// DropTextIndex removes the full-text index over attrs (matched as a set, case-insensitively) and
// reports whether one was removed. Its postings are reclaimed at the next Reindex.
func (c *Collection) DropTextIndex(attrs []string) bool {
	key, _, _, why := normalizeTextAttrs(attrs)
	if why != "" {
		return false
	}
	for {
		cur := c.spec.Load()
		if !cur.hasText(key) {
			return false
		}
		next := cur.clone()
		next.texts = slices.DeleteFunc(next.texts, func(ts textSpec) bool { return ts.key == key })
		next.gen = next.signature()
		if c.spec.CompareAndSwap(cur, next) {
			return true
		}
	}
}
