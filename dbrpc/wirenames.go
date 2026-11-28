package dbrpc

import (
	"errors"
	"fmt"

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
// row may still arrive in the inline form -- the transcode declines a row it cannot rewrite --
// and the row's own header says which form it is in, so nothing else marks it.
//
// The table bytes count against WireBatchBudget: a frame is the same size as before and carries
// more rows. Names are matched EXACTLY, not case-folded, so a row re-inlined at the client is
// spelled as the stored ad was.

// wireFlagNames asks for the interned row form with the stream's name table. A request flag on
// every wire-row stream op, and sent only to a server advertising FeatWireNames.
const wireFlagNames uint32 = 1 << 1

// wireNamesWanted reports whether to ask this server for the name-table form.
func (c *Client) wireNamesWanted() bool {
	return !c.noWireNames && c.SupportsNewer(FeatWireNames)
}

// maxWireNames bounds a client's per-stream table, so a server cannot make it grow without
// limit. A real stream names a few hundred attributes.
const maxWireNames = 1 << 20

// wireNameEnc is the server's per-stream state. A nil encoder is the plain stream: rows pass
// through and no trailer is written, so the batching loops carry one code path.
type wireNameEnc struct {
	t *wire.InternTable
	// Ids below sent are known to the client. Ids in [sent, accepted) belong to rows already in
	// the current frame and go out in its trailer, which costs pending bytes. Ids at or past
	// accepted were interned by a row not yet placed in a frame.
	sent, accepted, pending int
	scratch                 []byte
}

func newWireNameEnc(seed []string) *wireNameEnc {
	t := wire.NewInternTableExact()
	for _, a := range seed {
		t.Intern(a)
	}
	n := t.Len()
	return &wireNameEnc{t: t, sent: n, accepted: n, scratch: make([]byte, 0, 4096)}
}

// wireTrailerEmpty is the trailer of a frame that introduces no name: its count.
const wireTrailerEmpty = 4

// encode rewrites row into the interned form and returns it with the trailer bytes the current
// frame needs if the row joins it. The returned row aliases scratch and is valid until the next
// call. A row the transcode declines is returned as it came, inline.
func (e *wireNameEnc) encode(row []byte) ([]byte, int) {
	if e == nil {
		return row, 0
	}
	out, ok := wire.AppendInternedFromInline(e.scratch[:0], row, e.t, nil)
	if ok {
		e.scratch = out
	} else {
		// Names the transcode interned before it declined still hold ids, and the client's
		// table has to stay in step: they go out with this row's frame like any other.
		out = row
	}
	return out, wireTrailerEmpty + e.pending + e.newBytes()
}

// newBytes is the trailer cost of the ids the last encoded row interned.
func (e *wireNameEnc) newBytes() int {
	n := 0
	for id := e.accepted; id < e.t.Len(); id++ {
		name, _ := e.t.Name(uint32(id))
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
	e.accepted = e.t.Len()
}

// appendTrailer writes the current frame's names and marks them sent.
func (e *wireNameEnc) appendTrailer(frame []byte) []byte {
	if e == nil {
		return frame
	}
	frame = putI32(frame, int32(e.accepted-e.sent))
	for id := e.sent; id < e.accepted; id++ {
		name, _ := e.t.Name(uint32(id))
		frame = putStr(frame, name)
	}
	e.sent, e.pending = e.accepted, 0
	return frame
}

// errWireNames reports a names stream the client cannot read: a trailer that does not parse, or
// a row naming an id the stream never sent.
var errWireNames = errors.New("dbrpc: malformed wire-row name table")

// wireNameDec is the client's per-stream state: the table, and a buffer the re-inlined row is
// built in. A nil decoder is the plain stream.
type wireNameDec struct {
	names   []string
	buf     []byte
	resolve func(uint32) (string, bool)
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
	if body.err != nil || k < 0 || k > len(body.b)/4 || len(d.names)+k > maxWireNames {
		return errWireNames
	}
	for i := 0; i < k; i++ {
		d.names = append(d.names, body.str())
	}
	if body.err != nil {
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
