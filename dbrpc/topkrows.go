package dbrpc

import (
	"context"
	"encoding/binary"
	"errors"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections"
	"github.com/PelicanPlatform/classad/db"
)

// THE K BEST ROWS OF EACH GROUP, RANKED AT THE STORE.
//
// This is the pushdown for a ranking window -- ROW_NUMBER() OVER (PARTITION BY Owner ORDER BY
// QDate DESC) with a QUALIFY. Without it a client fetches every matching row and ranks them,
// which is the term that scales with the network rather than with the scan: 100 owners holding
// a thousand jobs each is 100,000 rows crossing to keep 500.
//
// The rows cross in WIRE FORM, so neither side builds a value it is only going to re-encode.

// ErrTopKRowsUnsupported reports that the server does not implement opTopKRows -- it is older
// than the opcode. It is always delivered BEFORE any group, so a caller can fall back to
// fetching every matching row and ranking them itself, which is what it did before this
// existed. An empty answer would be indistinguishable from a query that matched nothing.
var ErrTopKRowsUnsupported = errors.New("dbrpc: server does not support top-k rows per group")

// TopKRowsSpec, TopKOrderTerm and GroupCol re-export db's, so a caller writes one spec and
// hands it to either the embedded rung or this one.
type (
	TopKRowsSpec  = db.TopKRowsSpec
	TopKOrderTerm = db.TopKOrderTerm
)

// TopKWireGroup is one group's answer: the group columns' values, and its best rows in wire
// form, ordered best first.
//
// Rows are self-contained wire ads, owned by the caller -- decode one with
// wire.DecodeInline, or relay it. They are NOT decoded here, because a caller that is going
// to re-render them (a REPL printing a table, a relay forwarding them) would pay for a
// decode it throws away.
type TopKWireGroup struct {
	Values []classad.Value
	Rows   [][]byte
}

// TopKRowsPerGroup asks the server for the K best rows of each group over the default table.
func (c *Client) TopKRowsPerGroup(ctx context.Context, constraint string, spec TopKRowsSpec) ([]TopKWireGroup, error) {
	return c.TopKRowsPerGroupTable(ctx, DefaultTable, constraint, spec)
}

// TopKRowsPerGroupTable is TopKRowsPerGroup against a named table, history included.
//
// Against a server without FeatTopKRows it returns ErrTopKRowsUnsupported before any group, so
// a caller falls back to fetching and ranking itself rather than seeing an empty answer and
// believing nothing matched.
func (c *Client) TopKRowsPerGroupTable(ctx context.Context, table, constraint string, spec TopKRowsSpec) ([]TopKWireGroup, error) {
	if c.Supports(FeatTopKRows) == SupportNo {
		return nil, ErrTopKRowsUnsupported
	}
	var names *wireNameDec
	if c.wireNamesWanted() {
		names = newWireNameDec(spec.Attrs)
	}
	// pending are this frame's rows on a names stream: aliases of the frame, re-inlined into
	// owned copies once the frame's trailer has been read.
	type pendingRow struct{ group, row int }
	var pending []pendingRow
	build := func(id uint64) []byte {
		b := putStr(req(id, opTopKRows), table)
		b = putStr(b, constraint)
		b = append(b, 0) // redact: the server forces it on for an unprivileged session
		b = putI32(b, int32(len(spec.GroupCols)))
		for _, g := range spec.GroupCols {
			b = putStr(b, g.Attr)
		}
		b = putI32(b, int32(len(spec.OrderBy)))
		for _, t := range spec.OrderBy {
			b = putStr(b, t.Attr)
			d := byte(0)
			if t.Desc {
				d = 1
			}
			b = append(b, d)
		}
		b = putI32(b, int32(spec.K))
		b = putI32(b, int32(len(spec.Attrs)))
		for _, a := range spec.Attrs {
			b = putStr(b, a)
		}
		if names != nil {
			b = putU8(b, byte(wireFlagNames))
		}
		return b
	}
	_, ch, strm, err := c.callStream(ctx, build)
	if err != nil {
		return nil, err
	}
	var out []TopKWireGroup
	for {
		select {
		case <-ctx.Done():
			c.abandon(strm, ch)
			return nil, ctx.Err()
		case frame, ok := <-ch:
			if !ok {
				if serr := c.streamEnd(strm); serr != nil {
					return nil, serr
				}
				return out, nil
			}
			_, status, body, ok := respHeader(frame)
			if !ok {
				return nil, errShort
			}
			switch status {
			case stStream:
				n := int(body.i32())
				pending = pending[:0]
				for i := 0; i < n; i++ {
					switch body.u8() {
					case topKItemGroup:
						nv := int(body.i32())
						if body.err != nil || nv < 0 || nv > maxTopKGroupCols {
							c.abandon(strm, ch)
							return nil, errShort
						}
						g := TopKWireGroup{Values: make([]classad.Value, nv)}
						for j := 0; j < nv; j++ {
							v, nonScalar, vok := readExcValue(body)
							if !vok {
								c.abandon(strm, ch)
								return nil, errShort
							}
							if nonScalar {
								// The cell holds the group's TEXT, for a list or a
								// nested ad the value codec has no scalar form for.
								// Reading it back is exact: a group's text is a
								// ClassAd literal. Same rule as readAggRow.
								text, _ := v.StringValue() //nolint:errcheck // excExpr decodes to a string value
								v = db.ParseGroupValue(text)
							}
							g.Values[j] = v
						}
						out = append(out, g)
					case topKItemRow:
						row := body.bytesRef()
						if body.err != nil || len(out) == 0 {
							// A row before any group header is a frame this build
							// cannot place. Refuse rather than invent a group.
							c.abandon(strm, ch)
							return nil, errShort
						}
						// bytesRef aliases the frame, which is reused; a kept row is
						// copied. There are at most K per group, which is the point.
						// A names stream's row is copied when it is re-inlined, below.
						g := &out[len(out)-1]
						if names != nil {
							pending = append(pending, pendingRow{len(out) - 1, len(g.Rows)})
							g.Rows = append(g.Rows, row)
							continue
						}
						g.Rows = append(g.Rows, append([]byte(nil), row...))
					default:
						c.abandon(strm, ch)
						return nil, errShort
					}
				}
				if body.err != nil {
					return nil, errShort
				}
				if names != nil {
					if err := names.readNames(body); err != nil {
						c.abandon(strm, ch)
						return nil, err
					}
					for _, p := range pending {
						row, err := names.row(out[p.group].Rows[p.row])
						if err != nil {
							c.abandon(strm, ch)
							return nil, err
						}
						out[p.group].Rows[p.row] = append([]byte(nil), row...)
					}
				}
			case stStreamEnd:
				return out, c.streamEnd(strm)
			default:
				c.abandon(strm, ch)
				return nil, statusErr(status, body)
			}
		}
	}
}

// maxTopKGroupCols bounds a reply's group arity so a malformed frame cannot make the client
// allocate from a length it was handed. The request's own arity is bounded on the server.
const maxTopKGroupCols = 1024

// streamTopKRows serves opTopKRows.
func (s *Server) streamTopKRows(ctx context.Context, reqID uint64, r *reader, includePrivate bool, write func([]byte), qlog func(QueryLog)) {
	start := time.Now()
	table := r.str()
	constraint := r.str()
	redact := r.u8() != 0 || !includePrivate
	nGroup := int(r.i32())
	if nGroup < 0 || nGroup > maxTopKGroupCols {
		write(respBad(reqID))
		return
	}
	groups := make([]db.GroupCol, nGroup)
	for i := range groups {
		groups[i] = db.GroupCol{Attr: r.str()}
	}
	nOrder := int(r.i32())
	if nOrder <= 0 || nOrder > maxTopKGroupCols {
		write(respBad(reqID))
		return
	}
	order := make([]TopKOrderTerm, nOrder)
	for i := range order {
		order[i] = TopKOrderTerm{Attr: r.str(), Desc: r.u8() != 0}
	}
	k := int(r.i32())
	nAttrs := int(r.i32())
	if nAttrs < 0 || nAttrs > maxTopKGroupCols {
		write(respBad(reqID))
		return
	}
	attrs := make([]string, nAttrs)
	for i := range attrs {
		attrs[i] = r.str()
	}
	// The wire-row flags trail the request, optional; unknown bits are refused.
	flags, _ := r.optU8()
	if r.err != nil || uint32(flags)&^wireFlagNames != 0 {
		write(respBad(reqID))
		return
	}
	spec := TopKRowsSpec{GroupCols: groups, OrderBy: order, K: k, Attrs: attrs}

	ph := queryPhases(ctx)
	beginPhases(ph, start)
	stats := tracedScan(s.queryStatsOn(), ph)
	obs := QueryLog{Op: "TopKRows", Table: table, Constraint: constraint, Groups: groups,
		Limit: k, Projection: len(attrs)}
	if qlog != nil {
		defer func() {
			obs.Scan = logScan(stats)
			obs.Duration = time.Since(start)
			obs.Phases = logPhases(ph)
			qlog(obs)
		}()
	}

	// The private-attribute gates the aggregate path applies, for the same reasons. Note
	// they are NOT what keeps private attributes out of the ROWS -- the rows are stored
	// bytes and carry attributes nobody named, so redaction below does that. These refuse
	// the request outright when it ASKS for a private attribute, which is the clearer
	// answer than returning it as undefined.
	if !includePrivate {
		if refusePrivateConstraintTimed(ph, reqID, constraint, includePrivate, write) {
			return
		}
		for _, g := range groups {
			if classad.IsPrivateAttribute(g.Attr) {
				write(respErr(reqID, "cannot group by private attribute "+g.Attr))
				return
			}
		}
		for _, t := range order {
			if classad.IsPrivateAttribute(t.Attr) {
				write(respErr(reqID, "cannot order by private attribute "+t.Attr))
				return
			}
		}
	}
	if !scoped(ctx, reqID, table, &constraint, write) {
		return
	}

	ref := s.resolveTable(table)
	var rows []db.TopKRowsWireGroup
	var err error
	switch ref.kind {
	case kindTable, kindView:
		if redact {
			rows, err = ref.db.TopKRowsPerGroupWireRedactedStats(constraint, spec, stats)
		} else {
			rows, err = ref.db.TopKRowsPerGroupWireStats(constraint, spec, stats)
		}
	case kindArchive:
		obs.Op = "ArchiveTopKRows"
		if redact {
			rows, err = ref.arch.TopKRowsPerGroupWireRedactedStats(constraint, spec, stats)
		} else {
			rows, err = ref.arch.TopKRowsPerGroupWireStats(constraint, spec, stats)
		}
	default:
		write(respErr(reqID, "no such table: "+table))
		return
	}
	if err != nil {
		write(respErr(reqID, err.Error()))
		return
	}
	obs.Rows = len(rows)
	if cancelled(ctx) {
		return
	}
	var names *wireNameEnc
	if uint32(flags)&wireFlagNames != 0 {
		names = newWireNameEnc(attrs)
	}
	m := ph.Mark()
	writeTopKRows(reqID, rows, write, names)
	ph.Record(collections.PhaseEncode, m)
}

// writeTopKRows streams the groups and terminates the stream.
//
// Items batch to WireBatchBudget rather than one frame per group, because a group holds up to
// K rows and K is the caller's number: one frame per group would overrun MaxMessageSize for a
// large K, and one frame per ROW would send a frame per row for a small one. Batching by bytes
// is right at both ends, and a group simply continues into the next frame.
//
// names, when not nil, rewrites each row to the interned form and trails each frame with its
// new names, inside the budget (see wirenames.go).
func writeTopKRows(reqID uint64, groups []db.TopKRowsWireGroup, write func([]byte), names *wireNameEnc) {
	head := respHead(reqID, stStream)
	countAt := len(head)
	budget := wireBatchBudget()
	frame := make([]byte, 0, budget+countAt+64)
	items := 0
	begin := func() {
		frame = append(frame[:0], head...)
		frame = putI32(frame, 0) // item count, patched by flush
		items = 0
	}
	flush := func() {
		if items == 0 {
			return
		}
		binary.LittleEndian.PutUint32(frame[countAt:countAt+4], uint32(items))
		frame = names.appendTrailer(frame)
		write(frame)
		begin()
	}
	payloadLen := func() int { return len(frame) - countAt - 4 }
	begin()
	var spill []byte
	for _, g := range groups {
		// A group header is rendered and then measured, like opJoinAgg's rows: one that took
		// the frame over the budget moves to the next frame, which is also where its rows go.
		mark := len(frame)
		frame = append(frame, topKItemGroup)
		frame = putI32(frame, int32(len(g.Values)))
		for _, v := range g.Values {
			if isScalarGroup(v) {
				frame = appendExcValue(frame, v)
			} else {
				// A list or a nested ad crosses as its group TEXT, tagged excExpr,
				// exactly as appendAggRow sends one: the value codec has no form that
				// keeps such a value whole, and the group's text is a ClassAd literal
				// the client reads back exactly.
				frame = putStr(append(frame, excExpr), db.GroupValueText(v))
			}
		}
		// The frame's name trailer is part of it: a header that leaves no room for the
		// trailer its rows already need spills too.
		if items > 0 && payloadLen()+names.trailerBytes() > budget {
			spill = append(spill[:0], frame[mark:]...)
			frame = frame[:mark]
			flush()
			frame = append(frame, spill...)
		}
		items++
		for _, row := range g.Rows {
			// A group HEADER is never split from its own frame's start, but its rows
			// may land in later frames -- the client carries the open group across.
			out, trailer := names.encode(row, budget, topKRowFraming)
			if items > 0 && payloadLen()+topKRowFraming+len(out)+trailer > budget {
				flush()
			}
			frame = append(frame, topKItemRow)
			frame = putBytes(frame, out)
			names.accept()
			items++
		}
	}
	flush()
	write(respHead(reqID, stStreamEnd))
}
