package dbrpc

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/PelicanPlatform/classad/collections/wire"
)

// WIRE ROWS WITHOUT REPEATED NAMES.
//
// A wire row is an inline-names ad: every entry is length, name, value. On a projected history
// read the names are about half the bytes, and they are the same few dozen names on every row.
// With FeatWireNames the server sends each row in the INTERNED wire form instead -- each name a
// small id -- and the ids index a table both ends build for the stream:
//
//   - ids 0..n-1 are the request's own projection list, in order, exact duplicates dropped. The
//     client sent that list, so those names cost nothing on the wire.
//   - every other name (one the reference closure added, MyType and TargetType, a nested
//     record's member, a function name in an expression) gets the next id the first time a row
//     uses it, and is sent ONCE PER STREAM, in a trailer on the frame that first needs it.
//
// The table is per stream rather than per frame. Per frame would make each frame decodable on
// its own, but nothing needs that: a frame lost from a stream already fails the request, and
// the frames arrive in order. What per frame costs is the whole name list again on every 64 KiB
// frame -- about 1% on a 35-attribute projection, and several percent on whole-ad or closure
// reads, whose rows carry more distinct names. Per stream, a name costs its bytes once.
//
// A batch frame on a names stream is the plain batch with a trailer:
//
//	[nRows i32]{[len u32][row]}[nNames i32]{[len u32][name]}
//
// The trailer's names take the next ids in order, and the client reads it before the rows. A
// row may still arrive in the inline form, and the row's own header says which form it is in, so
// nothing else marks it. The server sends a row inline when the transcode declines it, when it
// would take the table past its bound, and when it travels alone in a frame and its interned form
// with its new names would be no smaller than inline.
//
// The table bytes count against WireBatchBudget: a frame is the same size as before and carries
// more rows. Names are matched EXACTLY, not case-folded, so a row re-inlined at the client is
// spelled as the stored ad was.
//
// THE TABLE IS BOUNDED ON BOTH ENDS, and the bounds are related. The names a stream adds beyond
// its projection come from the data -- a job attribute named per process, a projected expression
// referencing a different attribute in every record -- so the server stops adding names at
// maxStreamNames or maxStreamNameBytes and sends the rows that would need more inline. The client
// refuses a stream past maxClientStreamNames or maxClientStreamNameBytes, which are 16 times the
// server's: a server of this build never comes near them, and they exist only so a broken or
// hostile peer cannot grow a client's table without limit. A server built with a larger bound
// must not exceed the client's.

// wireFlagNames asks for the interned row form with the stream's name table. A request flag on
// every wire-row stream op, and sent only to a server advertising FeatWireNames.
const wireFlagNames uint32 = 1 << 1

// wireNamesWanted reports whether to ask this server for the name-table form.
func (c *Client) wireNamesWanted() bool {
	return !c.noWireNames && c.SupportsNewer(FeatWireNames)
}

// The server's bound on the names one stream adds beyond its projection.
const (
	maxStreamNames     = 1 << 16
	maxStreamNameBytes = 4 << 20
)

// The client's bound on the same, 16 times the server's (see above).
const (
	maxClientStreamNames     = 16 * maxStreamNames
	maxClientStreamNameBytes = 16 * maxStreamNameBytes
)

// wireNameEnc is the server's per-stream state. A nil encoder is the plain stream: rows pass
// through and no trailer is written, so the batching loops carry one code path.
//
// The table is a plain map and slice. It is used by one goroutine for one stream, so it needs no
// lock, and nothing holds a snapshot of it, so it grows by ordinary append -- and a row's new names
// are undone by truncation when the row goes out inline after all.
type wireNameEnc struct {
	ids   map[string]uint32
	names []string
	// names[:seed] are the projection; nameBytes is the size of names[seed:].
	seed, nameBytes int
	// Ids below sent are known to the client. Ids in [sent, accepted) belong to rows already in
	// the current frame and go out in its trailer, which costs pending bytes. Ids at or past
	// accepted were interned by the row being encoded.
	sent, accepted, pending int
	scratch                 []byte
	// pred is the ids of the previous row's names in the order the transcode asked for them, and
	// pos is how far into the current row it has got. Rows of one stream mostly carry the same
	// names in the same order, so checking the name at the same position of the last row answers
	// most lookups with one string compare instead of a hash of the name.
	pred []uint32
	pos  int
	// full is set the first time a name is refused for the bound. From then on no new name is
	// interned, so a row that needs one goes inline at its first new name.
	full bool
}

func newWireNameEnc(seed []string) *wireNameEnc {
	e := &wireNameEnc{ids: make(map[string]uint32, len(seed)+64), scratch: make([]byte, 0, 4096)}
	for _, a := range seed {
		if _, dup := e.ids[a]; !dup {
			e.ids[a] = uint32(len(e.names))
			e.names = append(e.names, a)
		}
	}
	e.seed = len(e.names)
	e.sent, e.accepted = e.seed, e.seed
	return e
}

// InternName is the transcode's id source (wire.NameInterner). It refuses a new name that would
// take the stream past its bound, which refuses the row.
func (e *wireNameEnc) InternName(name []byte) (uint32, bool) {
	if e.pos < len(e.pred) {
		if id := e.pred[e.pos]; int(id) < len(e.names) && e.names[id] == string(name) {
			e.pos++
			return id, true
		}
	}
	id, ok := e.lookup(name)
	if ok {
		if e.pos < len(e.pred) {
			e.pred[e.pos] = id
		} else {
			e.pred = append(e.pred, id)
		}
		e.pos++
	}
	return id, ok
}

// lookup is InternName without the prediction.
func (e *wireNameEnc) lookup(name []byte) (uint32, bool) {
	if id, ok := e.ids[string(name)]; ok {
		return id, true
	}
	if e.full {
		return 0, false
	}
	if len(e.names)-e.seed >= maxStreamNames || e.nameBytes+len(name) > maxStreamNameBytes {
		// Sticky: a table this close to its bound would otherwise let every later row intern up
		// to the gap, be refused, and be rolled back -- paying for names it never keeps.
		e.full = true
		return 0, false
	}
	s := string(name)
	id := uint32(len(e.names))
	e.ids[s] = id
	e.names = append(e.names, s)
	e.nameBytes += len(s)
	return id, true
}

// rollback forgets the names the row being encoded added.
func (e *wireNameEnc) rollback() {
	for i := e.accepted; i < len(e.names); i++ {
		delete(e.ids, e.names[i])
		e.nameBytes -= len(e.names[i])
		e.names[i] = ""
	}
	e.names = e.names[:e.accepted]
}

// wireTrailerEmpty is the trailer of a frame that introduces no name: its count.
const wireTrailerEmpty = 4

// What a batch frame spends on one row besides the row's bytes: its length, and on opTopKRows
// its item kind as well.
const (
	wireRowFraming = 4
	topKRowFraming = 1 + wireRowFraming
)

// encode rewrites row into the interned form and returns it with the trailer bytes the current
// frame needs if the row joins it. The returned row aliases scratch and is valid until the next
// call.
//
// The row is returned as it came, inline, when the transcode declines it, when its names would
// take the table past its bound, and when it is too big to share a frame of budget and its
// interned form with its new names is no smaller than inline -- the case in which the interned
// frame could be refused as too large where the inline one was not. framing is what the caller's
// frame spends on a row besides its bytes (wireRowFraming, or topKRowFraming), so "too big to
// share a frame" is decided against the frame the row will actually be in.
func (e *wireNameEnc) encode(row []byte, budget, framing int) ([]byte, int) {
	if e == nil {
		return row, 0
	}
	e.pos = 0
	out, ok := wire.AppendInternedFromInlineWith(e.scratch[:0], row, e)
	if !ok {
		e.rollback()
		return row, e.trailerBytes()
	}
	e.scratch = out
	added := e.newBytes()
	if framing+len(out)+wireTrailerEmpty+added > budget && len(out)+added >= len(row) {
		e.rollback()
		return row, e.trailerBytes()
	}
	return out, e.trailerBytes() + added
}

// newBytes is the trailer cost of the names the row being encoded added.
func (e *wireNameEnc) newBytes() int {
	n := 0
	for _, name := range e.names[e.accepted:] {
		n += 4 + len(name)
	}
	return n
}

// trailerBytes is the size of the trailer the current frame needs as it stands: 0 for the
// plain stream.
func (e *wireNameEnc) trailerBytes() int {
	if e == nil {
		return 0
	}
	return wireTrailerEmpty + e.pending
}

// accept records that the last encoded row went into the current frame.
func (e *wireNameEnc) accept() {
	if e == nil {
		return
	}
	e.pending += e.newBytes()
	e.accepted = len(e.names)
}

// appendTrailer writes the current frame's names and marks them sent.
func (e *wireNameEnc) appendTrailer(frame []byte) []byte {
	if e == nil {
		return frame
	}
	frame = putI32(frame, int32(e.accepted-e.sent))
	for _, name := range e.names[e.sent:e.accepted] {
		frame = putStr(frame, name)
	}
	e.sent, e.pending = e.accepted, 0
	return frame
}

// errWireNames reports a names stream the client cannot read: a trailer that does not parse, a
// table past the client's bound, or a row naming an id the stream never sent.
var errWireNames = errors.New("dbrpc: malformed wire-row name table")

// wireNameDec is the client's per-stream state: the table, and a buffer the re-inlined row is
// built in. A nil decoder is the plain stream.
type wireNameDec struct {
	names []string
	// names[:seed] are the projection; nameBytes is the size of names[seed:].
	seed, nameBytes int
	buf             []byte
	resolve         func(uint32) (string, bool)
}

// newWireNameDec seeds the table as the server's encoder does: the projection in order, exact
// duplicates dropped.
func newWireNameDec(seed []string) *wireNameDec {
	d := &wireNameDec{names: make([]string, 0, len(seed)+8)}
	seen := make(map[string]struct{}, len(seed))
	for _, a := range seed {
		if _, dup := seen[a]; dup {
			continue
		}
		seen[a] = struct{}{}
		d.names = append(d.names, a)
	}
	d.seed = len(d.names)
	d.resolve = func(id uint32) (string, bool) {
		if int(id) >= len(d.names) {
			return "", false
		}
		return d.names[id], true
	}
	return d
}

// frameRows reads a names batch whose row count n has been read from body. It learns the
// trailer's names and returns a reader positioned at the first row; body is left past the
// trailer. A nil decoder returns body itself.
func (d *wireNameDec) frameRows(body *reader, n int) (*reader, error) {
	if d == nil {
		return body, nil
	}
	rows := &reader{b: body.b}
	for i := 0; i < n; i++ {
		body.bytesRef()
	}
	return rows, d.readNames(body)
}

// readNames appends a trailer's names to the table.
func (d *wireNameDec) readNames(body *reader) error {
	k := int(body.i32())
	if body.err != nil || k < 0 || k > len(body.b)/4 || len(d.names)-d.seed+k > maxClientStreamNames {
		return errWireNames
	}
	for i := 0; i < k; i++ {
		name := body.str()
		d.nameBytes += len(name)
		d.names = append(d.names, name)
	}
	if body.err != nil || d.nameBytes > maxClientStreamNameBytes {
		return errWireNames
	}
	return nil
}

// row returns row in the inline-names form callers have always been handed. A row already
// inline is returned as it is; an interned one is re-inlined into a buffer reused for the next
// row, so the result is valid until the next call.
func (d *wireNameDec) row(row []byte) ([]byte, error) {
	if d == nil || !wire.Ad(row).Interned() {
		return row, nil
	}
	out, ok := wire.AppendInlineFromInternedUnopened(d.buf[:0], row, d.resolve)
	if !ok {
		return nil, fmt.Errorf("%w: a row did not re-inline against the stream's %d names", errWireNames, len(d.names))
	}
	d.buf = out
	return out, nil
}

// RecvStats counts what one request read off the connection: its response frames and their
// bytes, excluding the transport's own framing. Attach one to a call's context with
// WithRecvStats; the client fills it as frames arrive, so it is read after the call returns.
//
// It is the figure to report as a call's bytes moved. Rows handed to a wire-row stream's caller
// are re-inlined from the name-table form, so summing their lengths counts the names the wire did
// not carry. Many streams share one connection, so the count is per request, not per connection.
//
// A stream the caller stopped early keeps counting the frames the server had already sent until
// its terminator arrives, so read it after that if the exact figure matters.
type RecvStats struct {
	frames, bytes atomic.Int64
}

// Frames is the number of response frames counted.
func (s *RecvStats) Frames() int64 { return s.frames.Load() }

// Bytes is the number of response bytes counted.
func (s *RecvStats) Bytes() int64 { return s.bytes.Load() }

func (s *RecvStats) add(n int) {
	if s != nil {
		s.frames.Add(1)
		s.bytes.Add(int64(n))
	}
}

type recvStatsKey struct{}

// WithRecvStats returns a context under which a dbrpc call counts its response into s. One s per
// call: two calls sharing it sum into it.
func WithRecvStats(ctx context.Context, s *RecvStats) context.Context {
	return context.WithValue(ctx, recvStatsKey{}, s)
}

func recvStatsFrom(ctx context.Context) *RecvStats {
	if ctx == nil {
		return nil
	}
	if s, ok := ctx.Value(recvStatsKey{}).(*RecvStats); ok {
		return s
	}
	return nil
}
