package collections

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/RoaringBitmap/roaring/v2"
)

// syntheticTextIndexes builds one global text index over tokens, posting token i under the records
// posts(i), in both tiers: the in-RAM postings, and a sidecar text block laid out exactly as
// archive_index writes one, read through an mmapSegIndex.
func syntheticTextIndexes(t testing.TB, tokens []string, posts func(i int) []uint32) (*segIndex, *mmapSegIndex) {
	t.Helper()
	ts := textSpec{key: TextIndexAll, all: true}
	tp := newTextPostings(ts)
	for i, tok := range tokens {
		bm := roaring.New()
		bm.AddMany(posts(i))
		tp.post[tok] = bm
	}
	tp.finish()
	mem := &segIndex{text: map[string]*textPostings{ts.key: tp}}

	var data []byte
	emit := func(bm *roaring.Bitmap) (uint32, error) {
		p, err := bm.MarshalBinary()
		if err != nil {
			return 0, err
		}
		off := uint32(len(data))
		data = appendBytes(data, p)
		return off, nil
	}
	blks, err := emitTextBlocks(mem, emit, false)
	if err != nil {
		t.Fatal(err)
	}
	off := uint32(len(data))
	data = appendTextBlock(data, &blks[0])
	mm := &mmapSegIndex{data: data, texts: []mmapText{{key: ts.key, off: off}}}
	return mem, mm
}

// textReqAdmits reports whether the dictionary token t satisfies r, as the evaluator's matcher
// decides it: the oracle the index's lookups and scans are checked against.
func textReqAdmits(r textReq, t string) bool {
	switch r.kind {
	case textPrefix:
		return strings.HasPrefix(t, r.tok)
	case textSuffix:
		return strings.HasSuffix(t, r.tok)
	case textSubstring:
		return strings.Contains(t, r.tok)
	}
	return t == r.tok
}

// textUsableOf plans a query's requirements against the global index alone.
func textUsableOf(exact, prefixes, suffixes, substrings []string) *textUsable {
	return &textUsable{keys: []string{TextIndexAll}, exact: exact, prefixes: prefixes,
		suffixes: suffixes, substrings: substrings}
}

// TestTextDictionaryScan checks, on dictionaries built to make occurrences straddle token
// boundaries, that both tiers admit exactly the tokens the evaluator's predicate admits -- the
// in-RAM walk and the sidecar's blob search -- for every requirement kind, and that the counts
// and candidate sets built from them agree.
func TestTextDictionaryScan(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewPCG(3, 5))
	alphabets := [][]string{
		{"a", "b"},
		{"a", "b", "c", "ab"},
		{"x", "é", "ß", "9"},
	}
	word := func(alpha []string, maxLen int) string {
		var sb strings.Builder
		for n := 1 + rng.IntN(maxLen); n > 0; n-- {
			sb.WriteString(alpha[rng.IntN(len(alpha))])
		}
		return sb.String()
	}
	for round := 0; round < 60; round++ {
		alpha := alphabets[round%len(alphabets)]
		seen := map[string]bool{}
		for n, tries := 1+rng.IntN(80), 0; len(seen) < n && tries < 1000; tries++ {
			seen[word(alpha, 7)] = true
		}
		tokens := make([]string, 0, len(seen))
		for w := range seen {
			tokens = append(tokens, w)
		}
		sort.Strings(tokens)
		mem, mm := syntheticTextIndexes(t, tokens, func(i int) []uint32 { return []uint32{uint32(i)} })
		blk := mm.texts[0].off
		for probe := 0; probe < 40; probe++ {
			needle := word(alpha, 4)
			for _, kind := range []textReqKind{textExact, textPrefix, textSuffix, textSubstring} {
				r := textReq{tok: needle, kind: kind}
				var want []int
				for i, tok := range tokens {
					if textReqAdmits(r, tok) {
						want = append(want, i)
					}
				}
				var gotMM []int
				mm.textForEach(blk, r, func(i int) { gotMM = append(gotMM, i) })
				var gotMem []int
				mem.text[TextIndexAll].forEachPosting(r, func(bm *roaring.Bitmap) {
					gotMem = append(gotMem, int(bm.Minimum()))
				})
				slices.Sort(gotMem)
				if !slices.Equal(gotMM, want) || !slices.Equal(gotMem, want) {
					t.Fatalf("tokens %q, %v %q: sidecar admits %v, in-RAM %v, want %v", tokens, kind, needle, gotMM, gotMem, want)
				}
				if c := mm.textReqCount([]uint32{blk}, r); c != float64(len(want)) {
					t.Fatalf("%v %q: sidecar count %v, want %d", kind, needle, c, len(want))
				}
			}
			// Two requirements together: the candidates are the records holding both.
			other := word(alpha, 3)
			tu := textUsableOf(nil, nil, []string{other}, []string{needle})
			var want []uint32
			for i, tok := range tokens {
				if strings.Contains(tok, needle) && strings.HasSuffix(tok, other) {
					want = append(want, uint32(i))
				}
			}
			for name, got := range map[string]*roaring.Bitmap{"in-RAM": mem.textOffsets(tu), "sidecar": mm.textOffsets(tu)} {
				if g := got.ToArray(); !slices.Equal(g, want) {
					t.Fatalf("%s candidates for *%s* *%s = %v, want %v", name, needle, other, g, want)
				}
			}
		}
	}
}

// TestTextEstimateScans checks the estimate a planner reads for the new requirement kinds: exact
// counts from a scan, and 0 -- the proof that lets a segment be skipped -- only when nothing
// matches.
func TestTextEstimateScans(t *testing.T) {
	t.Parallel()
	tokens := []string{"alice", "damorales4", "moralesx", "smorales"}
	posts := map[int][]uint32{0: {1, 2, 3}, 1: {4}, 2: {5, 6}, 3: {7}}
	mem, mm := syntheticTextIndexes(t, tokens, func(i int) []uint32 { return posts[i] })
	for _, tc := range []struct {
		tu   *textUsable
		want float64
	}{
		{textUsableOf(nil, nil, nil, []string{"morales"}), 4},
		{textUsableOf(nil, nil, []string{"morales"}, nil), 1},
		{textUsableOf(nil, nil, []string{"ice"}, []string{"morales"}), 3},
		{textUsableOf(nil, nil, nil, []string{"zzz"}), 0},
		{textUsableOf([]string{"nobody"}, nil, nil, []string{"morales"}), 0},
		{textUsableOf([]string{"alice"}, []string{"mor"}, nil, []string{"ral"}), 2},
		{textUsableOf(nil, nil, []string{""}, nil), 7}, // every token ends with ""
	} {
		up := usableProbe{text: tc.tu}
		if got := mem.textEstimate(up); got != tc.want {
			t.Errorf("in-RAM estimate %+v = %v, want %v", *tc.tu, got, tc.want)
		}
		if got := mm.textEstimate(up); got != tc.want {
			t.Errorf("sidecar estimate %+v = %v, want %v", *tc.tu, got, tc.want)
		}
	}
}

// realisticTextTokens returns n distinct tokens shaped like what a job or audit store's global
// text index holds: user names, host name parts, slot names, job ids, hashes, words.
func realisticTextTokens(n int) []string {
	rng := rand.New(rand.NewPCG(1, 2))
	first := "abcdefghijklmnopqrstuvwxyz"
	last := []string{"morales", "smith", "nguyen", "garcia", "kowalski", "chen", "patel", "okafor", "johansson", "silva"}
	words := []string{"memory", "exceeded", "transfer", "input", "output", "failed", "held", "connection", "refused", "timeout"}
	seen := make(map[string]bool, n)
	out := make([]string, 0, n)
	for len(out) < n {
		var tok string
		switch rng.IntN(6) {
		case 0:
			tok = fmt.Sprintf("%c%s%d", first[rng.IntN(26)], last[rng.IntN(len(last))], rng.IntN(1000))
		case 1:
			tok = fmt.Sprintf("e%04d", rng.IntN(100000))
		case 2:
			tok = fmt.Sprintf("slot%d", rng.IntN(100000))
		case 3:
			tok = fmt.Sprintf("%d", 1000000+rng.IntN(9000000))
		case 4:
			tok = fmt.Sprintf("%016x", rng.Uint64())
		default:
			tok = fmt.Sprintf("%s%d", words[rng.IntN(len(words))], rng.IntN(100000))
		}
		if !seen[tok] {
			seen[tok] = true
			out = append(out, tok)
		}
	}
	sort.Strings(out)
	return out
}

// BenchmarkTextDictionaryScan times one segment's text candidates for each requirement kind over
// a dictionary of realistic size, in both tiers. Exact and prefix are binary searches; suffix and
// substring walk the dictionary, which is the cost this measures.
func BenchmarkTextDictionaryScan(b *testing.B) {
	for _, n := range []int{50000, 200000} {
		tokens := realisticTextTokens(n)
		mem, mm := syntheticTextIndexes(b, tokens, func(i int) []uint32 { return []uint32{uint32(i % 65536)} })
		for _, q := range []struct {
			name string
			tu   *textUsable
		}{
			{"exact", textUsableOf([]string{tokens[n/2]}, nil, nil, nil)},
			{"prefix", textUsableOf(nil, []string{"dmorales"}, nil, nil)},
			{"suffix", textUsableOf(nil, nil, []string{"morales4"}, nil)},
			{"substring", textUsableOf(nil, nil, nil, []string{"morales"})},
			{"substring-none", textUsableOf(nil, nil, nil, []string{"zzzz"})},
		} {
			for _, tier := range []struct {
				name string
				ix   interface {
					textOffsets(*textUsable) *roaring.Bitmap
				}
			}{{"memory", mem}, {"sidecar", mm}} {
				b.Run(fmt.Sprintf("dict=%d/%s/%s", n, q.name, tier.name), func(b *testing.B) {
					var card uint64
					for b.Loop() {
						card = tier.ix.textOffsets(q.tu).GetCardinality()
					}
					b.ReportMetric(float64(card), "candidates")
				})
			}
		}
	}
}

// TestTextBlobConcurrent has concurrent readers race to build an in-RAM index's token blob on
// first use; under -race it checks the build is safe, and every reader must see the same answer.
func TestTextBlobConcurrent(t *testing.T) {
	t.Parallel()
	tokens := realisticTextTokens(5000)
	mem, _ := syntheticTextIndexes(t, tokens, func(i int) []uint32 { return []uint32{uint32(i)} })
	tu := textUsableOf(nil, nil, nil, []string{"morales"})
	var want []uint32
	for i, tok := range tokens {
		if strings.Contains(tok, "morales") {
			want = append(want, uint32(i))
		}
	}
	if len(want) == 0 {
		t.Fatal("the dictionary holds no match: the test measures nothing")
	}
	got := make([][]uint32, 8)
	var wg sync.WaitGroup
	for g := range got {
		wg.Go(func() { got[g] = mem.textOffsets(tu).ToArray() })
	}
	wg.Wait()
	for g := range got {
		if !slices.Equal(got[g], want) {
			t.Fatalf("reader %d: %d candidates, want %d", g, len(got[g]), len(want))
		}
	}
}
