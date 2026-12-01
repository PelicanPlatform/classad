package collections

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/klauspost/compress/zstd"
)

// Codec compresses and decompresses encoded ad bytes. It is a seam so the store
// can run with no compression (identityCodec, the default) in tests and
// benchmarks, and with ZSTD — optionally with a pre-trained shared dictionary —
// in production.
//
// A codec's dictionary is fixed for the life of a collection: stored records are
// opaque compressed bytes that compaction copies verbatim, so every record must
// be decodable by the same codec. Re-training the dictionary between compactions
// (which requires versioning dictionaries per record and recompressing) is a
// future extension; a dictionary trained once from a representative sample (see
// TrainDict) already captures the cross-ad redundancy that dominates a pool of
// similar ClassAds.
type Codec interface {
	// Compress appends the compressed form of src to dst and returns it.
	Compress(dst, src []byte) []byte
	// Decompress appends the decompressed form of src to dst and returns it.
	Decompress(dst, src []byte) ([]byte, error)
	// Name identifies the codec (for diagnostics).
	Name() string
}

// identityCodec stores ad bytes verbatim (the default).
type identityCodec struct{}

func (identityCodec) Compress(dst, src []byte) []byte { return append(dst, src...) }

func (identityCodec) Decompress(dst, src []byte) ([]byte, error) { return append(dst, src...), nil }

func (identityCodec) Name() string { return "identity" }

// rawCodec decodes the body of a record stored raw (rawFlag): the stored bytes are the wire bytes.
// recBody hands it out for such a record in place of the segment's codec, so every reader decodes a
// raw body the way it decodes any other, without knowing the flag exists.
//
// It is a type of its own rather than identityCodec so that a (body, codec) pair still says how the
// body is stored: a copy carrying the bytes across verbatim sets rawFlag on its copy from the codec
// (bodyFlags), and an identity-codec segment's records, which are not flagged, are not confused with
// raw ones.
type rawCodec struct{}

func (rawCodec) Compress(dst, src []byte) []byte { return append(dst, src...) }

func (rawCodec) Decompress(dst, src []byte) ([]byte, error) { return append(dst, src...), nil }

func (rawCodec) Name() string { return "raw" }

// bodyFlags is the header flag a record must carry for a body that decodes under codec: rawFlag for
// rawCodec, nothing otherwise. It is what a verbatim copy ORs into its record's flags, so that the
// flag travels with the bytes it describes.
func bodyFlags(codec Codec) uint32 {
	if _, ok := codec.(rawCodec); ok {
		return rawFlag
	}
	return 0
}

// rawBodyBelow is the body length under which a zstd frame is never smaller than the body, so
// storeBody does not try. Measured with this package's encoder settings (content checksum on):
// under 16 bytes the encoder emits a raw block, 13 bytes of frame around the body; from 16 the
// best case any content has -- a run of one byte value, an RLE block -- comes out at 14 bytes with
// no dictionary and 18 with a stamped one. TestRawBodyBelowNeverWins pins it.
const rawBodyBelow = 16

// storeBody returns w as it is to be stored under codec -- appended to dst, as Codec.Compress
// appends -- and the header flag that records how: 0 for the codec's output, rawFlag for w itself
// when the codec does not make it smaller. allowRaw false always stores the codec's output, which
// is what a build without rawFlag can read.
//
// An identity codec's output IS w, so it never sets the flag: flagging those records would change
// nothing but which builds can read them.
func storeBody(codec Codec, dst, w []byte, allowRaw bool) ([]byte, uint32) {
	if !allowRaw {
		return codec.Compress(dst, w), 0
	}
	switch codec.(type) {
	case identityCodec, rawCodec:
		return codec.Compress(dst, w), 0
	case *zstdCodec:
		if len(w) < rawBodyBelow {
			// A frame cannot win here, and trying costs an encoder reset against the dictionary.
			return append(dst, w...), rawFlag
		}
	}
	out := codec.Compress(dst, w)
	if len(out)-len(dst) >= len(w) {
		return append(out[:len(dst)], w...), rawFlag
	}
	return out, 0
}

// rawWhole reports whether a record other than a columnarized remnant may be stored raw
// (Options.RawRecords positive).
func (c *Collection) rawWhole() bool { return c != nil && c.rawRecs > 0 }

// rawRemnants reports whether a columnarized segment's remnants may be stored raw (Options.RawRecords
// not negative).
func (c *Collection) rawRemnants() bool { return c != nil && c.rawRecs >= 0 }

// zstdCodec compresses with ZSTD, optionally against a fixed shared dictionary.
// EncodeAll/DecodeAll are safe for concurrent use, so a single encoder/decoder
// pair serves all shards.
//
// The encoder is built LAZILY, on the first Compress, and can be released again
// (releaseEncoder) once a codec reverts to read-only. A sealed/registered dictionary
// codec is kept resident so its segments stay decodable (dictReg.byID), but the read
// path only ever Decompresses -- the bundled encoder is warmed once (during the
// columnarize/retrain pass that wrote those segments) and then never touched again,
// while its match-finder history (fastBase.ensureHist, tens of MB per codec once warmed)
// stays live purely because it was bundled with the decoder. Splitting the encoder out
// keeps a decode-only codec at zero encoder cost; the encoder rebuilds on demand if the
// codec is ever asked to compress again.
type zstdCodec struct {
	// enc is the compressor: nil until the first Compress builds it, and nil again after
	// releaseEncoder. Loaded with a plain atomic on the Compress fast path (no per-call
	// lock); encMu serializes construction so concurrent first-Compress callers build one.
	enc     atomic.Pointer[zstd.Encoder]
	encMu   sync.Mutex     // serializes lazy encoder construction
	eopts   []zstd.EOption // encoder options, retained so the encoder can be (re)built on demand
	dec     *zstd.Decoder
	hasDict bool
	dopts   []zstd.DOption // decoder options, for pooled streaming (prefix) decoders
	spool   sync.Pool      // *streamDec, one per concurrent prefix read
	dpool   sync.Pool      // *zstd.Decoder (concurrency 1), one per concurrent whole-record read
}

// maxEncoderConcurrency is the CEILING on how many encoder states (each a resident
// multi-MB match window) a shared zstd codec preallocates. The effective value is
// min(GOMAXPROCS, this): the library default is GOMAXPROCS, so this only ever LOWERS it
// on a many-core host (where GOMAXPROCS slots hold hundreds of MB per trained dictionary)
// and never RAISES it on a small host (<=4 cores keep their GOMAXPROCS default). 4 keeps
// ample parallelism for concurrent same-table commits while bounding memory.
const maxEncoderConcurrency = 4

// encoderConcurrency returns the capped concurrency for a new codec's encoder.
func encoderConcurrency() int {
	if n := runtime.GOMAXPROCS(0); n < maxEncoderConcurrency {
		return n
	}
	return maxEncoderConcurrency
}

// NewZSTDCodec returns a ZSTD codec. If dict is non-empty it is used as a shared
// compression dictionary (see TrainDict). Pass nil for dictionary-less ZSTD.
func NewZSTDCodec(dict []byte) (Codec, error) {
	// Cap encoder concurrency to bound the encoder's resident memory. A zstd.Encoder
	// preallocates one match-finder state -- including a large history buffer
	// (fastBase.ensureHist) -- PER concurrency slot, and the default is GOMAXPROCS. This
	// codec is shared; a commit compresses each ad with it, and concurrent same-table
	// commits (collector fan-out + many advertisers) do run Compress in parallel, so a
	// couple of slots earn their keep -- but GOMAXPROCS of them, each a multi-MB window
	// that stays resident once a slot is ever used, is pure waste on a many-core host. A
	// production heap profile showed the encoder path holding 310+ MB (>80% of live heap),
	// still creeping upward as slots warmed. Capping at min(GOMAXPROCS, 4) keeps enough
	// parallelism for the write path (compresses are microseconds, so a short burst drains
	// immediately) while hard-bounding memory at N*window per codec regardless of load or
	// core count. Decoders are left at the default: DecodeAll parallelism helps the
	// read/query path and did not show up as resident in the profile.
	//
	// WithLowerEncoderMem halves each concurrency slot's resident match-finder history: at the
	// default 8MB window fastBase.ensureHist allocates window+window (~16MB) per slot with it off,
	// but window+maxCompressedBlockSize (~8MB) with it on. It changes neither the window nor the
	// compression ratio (only makes encoding marginally slower), so it is pure savings for a
	// database that compresses in bursts. A production heap profile showed the encoder history
	// (ensureHist) holding ~580MB across the codecs warmed during an archive-maintenance pass;
	// this cuts that in half at no ratio cost, on top of the concurrency cap above.
	eopts := []zstd.EOption{
		zstd.WithEncoderConcurrency(encoderConcurrency()),
		zstd.WithLowerEncoderMem(true),
	}
	var dopts []zstd.DOption
	if len(dict) > 0 {
		eopts = append(eopts, zstd.WithEncoderDict(dict))
		dopts = append(dopts, zstd.WithDecoderDicts(dict))
	}
	// Validate the encoder options now -- so a bad dictionary/option is still surfaced as
	// an error from NewZSTDCodec, exactly as before -- but do NOT retain the encoder: the
	// probe is dropped immediately and the real encoder is built lazily on the first
	// Compress (see encoder). An unused EncodeAll encoder starts no goroutines and warms
	// no history, so the probe is cheap and GC'd; only a codec that actually compresses
	// ever pays for a resident encoder.
	probe, err := zstd.NewWriter(nil, eopts...)
	if err != nil {
		return nil, err
	}
	_ = probe // dropped; not stored. Lazy (re)built in encoder().
	dec, err := zstd.NewReader(nil, dopts...)
	if err != nil {
		return nil, err
	}
	return &zstdCodec{eopts: eopts, dec: dec, hasDict: len(dict) > 0, dopts: dopts}, nil
}

// encoder returns the codec's compressor, building it on first use. The build uses the
// same options NewZSTDCodec already validated, so it cannot fail here; a build error would
// mean the options became invalid after construction, which is impossible, so it panics.
func (z *zstdCodec) encoder() *zstd.Encoder {
	if e := z.enc.Load(); e != nil {
		return e
	}
	z.encMu.Lock()
	defer z.encMu.Unlock()
	if e := z.enc.Load(); e != nil { // another Compress won the race
		return e
	}
	e, err := zstd.NewWriter(nil, z.eopts...)
	if err != nil {
		panic(fmt.Sprintf("collections: build zstd encoder from validated options: %v", err))
	}
	z.enc.Store(e)
	return e
}

// releaseEncoder drops the (possibly warmed) encoder so its multi-MB match-finder history
// can be GC'd. Safe to call while another goroutine compresses: that caller keeps its own
// encoder reference (EncodeAll is concurrency-safe) and the next Compress rebuilds one. A
// no-op if no encoder is resident.
func (z *zstdCodec) releaseEncoder() { z.enc.Store(nil) }

func (z *zstdCodec) Compress(dst, src []byte) []byte { return z.encoder().EncodeAll(src, dst) }

// Decompress decodes one whole record, through a POOLED single-concurrency decoder rather than
// the codec's shared one.
//
// zstd.Decoder.DecodeAll is safe to call concurrently, and it looks like the obvious thing to
// share: it takes a block decoder from an internal channel, decodes, and puts it back. The decode
// itself is a microsecond, so with one shared decoder a fanned-out scan spends its time in that
// channel's lock instead -- 100k records times a handful of workers is a lock convoy on a
// critical section shorter than the handoff that guards it. Measured over a 100k-record
// columnarized archive, the constrained wire read fanned across 6 workers: 65 ms with the shared
// decoder against 13 ms with this pool, where the SERIAL read is 66 ms. The fan-out bought
// nothing at all until this changed, and the mutex profile put 83% of the delay under DecodeAll.
//
// A sync.Pool is per-P, so the decoders are handed out without a shared lock and there are only
// as many as there are goroutines decompressing at once -- against the GOMAXPROCS block decoders
// the shared one preallocates whether or not anything reads. They carry the codec's dictionary
// options, and lowMem is the library default, so each is small. This is the same shape
// DecompressPrefix has always used (spool); only the whole-record path was left sharing one.
func (z *zstdCodec) Decompress(dst, src []byte) ([]byte, error) {
	d, ok := z.dpool.Get().(*zstd.Decoder)
	if !ok {
		// A decoder of its own for this goroutine. WithDecoderConcurrency(1) keeps it to a single
		// block decoder: the pool, not the decoder, is what provides the parallelism here.
		nd, err := zstd.NewReader(nil, append([]zstd.DOption{zstd.WithDecoderConcurrency(1)}, z.dopts...)...)
		if err != nil {
			return z.dec.DecodeAll(src, dst) // cannot build one: the shared decoder still decodes
		}
		d = nd
	}
	out, err := d.DecodeAll(src, dst)
	z.dpool.Put(d)
	return out, err
}

func (z *zstdCodec) Name() string {
	if z.hasDict {
		return "zstd+dict"
	}
	return "zstd"
}

// DefaultDictSize is the target size in bytes for a trained dictionary's content.
const DefaultDictSize = 112 * 1024

// TrainDict builds a ZSTD compression dictionary from sample records (the
// wire-encoded bytes of a representative set of ads; see CollectSamples). The
// resulting dictionary can be handed to NewZSTDCodec. It uses DefaultDictSize.
func TrainDict(samples [][]byte) ([]byte, error) {
	return TrainDictSize(samples, DefaultDictSize)
}

// TrainDictSize is TrainDict with an explicit dictionary content size.
//
// The pure-Go zstd.BuildDict does not perform ZDICT-style content *selection*
// (the cover algorithm); the dictionary content is whatever we supply as the
// builder's History. We therefore assemble the content ourselves by
// concatenating distinct samples up to dictSize — for a pool of similar ClassAds,
// this captures the shared attribute names and values that later ads back-
// reference. BuildDict then trains the entropy tables from the full sample set.
func TrainDictSize(samples [][]byte, dictSize int) (dict []byte, err error) {
	if len(samples) == 0 {
		return nil, errors.New("no samples")
	}
	// zstd.BuildDict can panic (integer divide by zero in its Huffman-table training)
	// on some degenerate sample distributions. Contain it so a public API
	// (RetrainDict) surfaces an error and keeps the current dictionary rather than
	// crashing the process.
	defer func() {
		if r := recover(); r != nil {
			dict, err = nil, fmt.Errorf("zstd BuildDict failed: %v", r)
		}
	}()
	// Assemble dictionary content from distinct samples, most-recent-first order
	// not being meaningful here; dedup exact duplicates to avoid wasting content
	// space on tiled/identical ads.
	seen := make(map[string]struct{}, len(samples))
	content := make([]byte, 0, dictSize)
	for _, s := range samples {
		if len(content) >= dictSize {
			break
		}
		if len(s) == 0 {
			continue
		}
		key := string(s)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		content = append(content, s...)
	}
	if len(content) > dictSize {
		content = content[:dictSize]
	}
	if len(content) < 8 {
		return nil, fmt.Errorf("insufficient distinct sample data (%d bytes)", len(content))
	}
	return zstd.BuildDict(zstd.BuildDictOptions{
		// A placeholder. dictReg.register stamps the id it assigns over this one before
		// the codec is built, so the dictionary and every frame compressed under it name
		// the slot the dictionary is stored in. BuildDict needs a non-zero id here; see
		// legacyDictID.
		ID:       legacyDictID,
		Contents: samples,
		History:  content,
		// Standard zstd default recent-offset repcodes; {0,0,0} yields an invalid
		// dictionary ("invalid offset in dictionary").
		Offsets: [3]int{1, 4, 8},
	})
}

// PrefixDecompressor is an optional Codec capability: decompress only
// (approximately) the first want bytes of a record. With the hot region encoded
// as a physical prefix (see wire.EncodeInlineWithHotEnc), a hot-covered
// projected read decompresses a couple of KB instead of the whole record. The
// result may be shorter than want (the record ends first -- then it is the
// complete record) and is otherwise a TRUNCATED record: the caller must be
// prepared for parses to run off the end and fall back to a full Decompress.
type PrefixDecompressor interface {
	DecompressPrefix(dst, src []byte, want int) ([]byte, error)
}

// streamDec is one pooled streaming decoder (Reset-per-record) plus its reader.
// zstd's DecodeAll is concurrency-safe but streaming decode is not, so each
// concurrent prefix read takes its own decoder from the pool.
type streamDec struct {
	dec *zstd.Decoder
	br  *bytes.Reader
}

func (z *zstdCodec) DecompressPrefix(dst, src []byte, want int) ([]byte, error) {
	v := z.spool.Get()
	var sd *streamDec
	if v == nil {
		dopts := append([]zstd.DOption{zstd.WithDecoderConcurrency(1)}, z.dopts...)
		dec, err := zstd.NewReader(nil, dopts...)
		if err != nil {
			return dst, err
		}
		sd = &streamDec{dec: dec, br: new(bytes.Reader)}
	} else {
		sd = v.(*streamDec) //nolint:errcheck // this pool only ever holds *streamDec
	}
	sd.br.Reset(src)
	if err := sd.dec.Reset(sd.br); err != nil {
		z.spool.Put(sd)
		return dst, err
	}
	off := len(dst)
	if cap(dst)-off < want {
		dst = append(dst, make([]byte, want)...)
	} else {
		dst = dst[:off+want]
	}
	n, err := io.ReadFull(sd.dec, dst[off:])
	dst = dst[:off+n]
	z.spool.Put(sd)
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		err = nil // the whole record was shorter than want: dst holds all of it
	}
	return dst, err
}
