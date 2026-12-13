package dbrpc

import (
	"context"
	"encoding/binary"
	"errors"
	"iter"
	"math"
	"math/bits"
	"strings"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections"
)

// TYPED VALUE BATCHES: a read that ships EVALUATED values instead of ClassAd source text.
//
// Every other read op relays the stored form. The text projections render each record to
// `Owner = "u3"\nClusterId = 9\n` for the consumer to parse straight back, and the wire-row ops
// ship the stored nodes for the consumer to decode and evaluate. Both put the work of turning
// storage into values on the far side of the connection, and for a consumer that wants COLUMNS
// -- an Arrow encoder, a dataframe, a chart -- the relay is pure overhead: rendering a record to
// text and parsing it back is the large majority of what such a read costs, and neither half is
// work anyone asked for.
//
// This op evaluates server-side, where the record's own reference closure and a columnarized
// segment's precomputed values are both to hand, and ships the results column-major. The
// consumer appends them; it never parses.
//
// WHY A BITMAP AND AN EXCEPTIONS LIST, rather than one tagged value per cell. A column of job
// ads is overwhelmingly one kind -- every ClusterId an integer, every Owner a string -- so the
// common case should cost one byte of kind and one bit of presence per cell, with the values
// dense and in order. But ClassAd attributes are not uniform by construction: a cell can be
// UNDEFINED (the attribute is absent, which is a legitimate answer and not a failure), ERROR, a
// different scalar kind, or a list or nested ad that has no column form at all. Collapsing those
// to a null would lose distinctions the text path preserved -- UNDEFINED and ERROR are different
// answers, and a Requirements expression's TEXT is the only useful form of it.
//
// So a column names its kind, marks which rows hold a value OF THAT KIND, packs those densely,
// and carries everything else as an exceptions list keyed by row. A uniform column has an empty
// exceptions list and an all-ones bitmap, which is the shape an Arrow buffer wants. A column with
// no codable kind at all degrades to KindNone, where every cell is an exception -- slower, and
// still exactly right.
//
// WHAT THIS OP DOES NOT DECIDE is the column's declared TYPE. It reports what each batch holds.
// A consumer that must publish one type per column across a whole stream (an Arrow schema) still
// derives that separately and coerces; this op exists so that derivation is handed values rather
// than text.

// ValueKind is the kind a value column packs densely. A cell of any other kind, and a cell that
// is undefined or error, is carried in the column's exceptions list instead.
type ValueKind uint8

const (
	// KindNone is a column with no densely-codable kind: every cell is an exception. It is the
	// honest answer for a column of lists, nested ads or a free mix, not a failure.
	KindNone ValueKind = 0
	// KindInt, KindReal, KindBool and KindString are the scalar kinds a column packs.
	KindInt    ValueKind = 1
	KindReal   ValueKind = 2
	KindBool   ValueKind = 3
	KindString ValueKind = 4
	// KindStringDict is a string column shipped as a DICTIONARY plus one code per cell,
	// for a column whose values repeat. It carries the same values KindString would and
	// decodes to the same per-cell strings; what changes is how many of them exist.
	//
	// A pool's Owner, a job's status text, a site name: storage already holds these as a
	// per-block dictionary, and KindString expanded them to one string per ROW -- 20000
	// allocations on the sending side and 20000 more on the receiving side to carry 64
	// distinct values. Here the receiver allocates the dictionary and the per-cell slice
	// holds references into it, so the count follows the column's CARDINALITY rather than
	// its length.
	//
	// Gated on the client asking (valueFlagDict), because an older decoder refuses a kind
	// it does not know -- which is the right thing for it to do and the reason this cannot
	// simply be switched on.
	KindStringDict ValueKind = 5
)

func (k ValueKind) String() string {
	switch k {
	case KindInt:
		return "int"
	case KindReal:
		return "real"
	case KindBool:
		return "bool"
	case KindString:
		return "string"
	case KindStringDict:
		return "string-dict"
	}
	return "none"
}

// Exception tags. They are a superset of ValueKind on purpose: an exception may be a scalar of a
// kind other than the column's, and the two sets are read in different places, so sharing the
// numbering would couple them for no gain.
const (
	excUndefined uint8 = 0
	excError     uint8 = 1
	excInt       uint8 = 2
	excReal      uint8 = 3
	excBool      uint8 = 4
	excString    uint8 = 5
	// excExpr carries a value with no scalar form -- a list or a nested ad -- as the text the
	// reference unparser produces. The text IS the useful form of such a value, so it is kept
	// rather than reported as a null.
	excExpr uint8 = 6
)

// ValueException is one cell that a column could not pack: its row within the batch, and its
// value. Exceptions are in ascending Row order.
type ValueException struct {
	Row int
	// Value is the cell. For a value with NO scalar form -- a list, a nested ad -- it is the
	// unparser's text of that value held as a string, and NonScalar says so.
	//
	// The flag is not decoration. Without it a list arrives indistinguishable from a string
	// that happens to look like one, and a consumer has no way back to the difference. Text is
	// the right carrier -- it is the only form such a value is useful in, and it is what a
	// schema's text tail column wants -- but it has to be labelled as a rendering rather than
	// as the value itself.
	Value     classad.Value
	NonScalar bool
}

// ValueColumn is one attribute's values across a batch.
//
// Valid is a bitmap over the batch's rows, LSB-first within each byte: a set bit means that row
// holds a value of Kind, and its value is the next one in the dense slice for that kind. A clear
// bit means the row is in Exceptions. Exactly one of Ints/Reals/Bools/Strs is populated,
// according to Kind, and each holds popcount(Valid) entries -- not one per row.
type ValueColumn struct {
	Kind  ValueKind
	Valid []byte
	Ints  []int64
	Reals []float64
	Bools []bool
	Strs  []string

	Exceptions []ValueException
}

// ValueBatch is one column-major batch: Rows rows, one column per requested attribute, in the
// order the attributes were requested.
type ValueBatch struct {
	Rows int
	Cols []ValueColumn
}

// Column expands one column's rows into dst in order, appending and returning the extended
// slice so a caller can reuse one buffer per column across batches.
//
// This is how a batch is meant to be read. A column is a dense slice indexed by how many valid
// rows PRECEDE a row, so the index is cheap to carry forward and expensive to recover -- which
// is exactly what ValueAt does, per call, from row zero. Reading a whole batch through ValueAt
// is therefore quadratic in the batch size, and it is the obvious way to read one: measured on
// a six-column projection it was three quarters of a read's total cost, and the read looked
// like the op was slow rather than the accessor.
//
// A row-wise consumer expands each column once and then indexes them together; that is still
// one forward pass per column, and it is what the endpoint this op was built for does.
func (b *ValueBatch) Column(col int, dst []classad.Value) []classad.Value {
	if col < 0 || col >= len(b.Cols) {
		return dst
	}
	return b.Cols[col].Values(b.Rows, dst)
}

// Values is Column without the batch, for a caller holding a ValueColumn directly. rows is the
// batch's row count, which the column itself does not carry: its dense slices hold only the
// valid rows, so nothing in the column says how many rows it spans.
func (c *ValueColumn) Values(rows int, dst []classad.Value) []classad.Value {
	dense, exc := 0, 0
	for row := 0; row < rows; row++ {
		if !bitSet(c.Valid, row) {
			// Exceptions are in ascending Row order, so this cursor only moves forward.
			for exc < len(c.Exceptions) && c.Exceptions[exc].Row < row {
				exc++
			}
			if exc < len(c.Exceptions) && c.Exceptions[exc].Row == row {
				dst = append(dst, c.Exceptions[exc].Value)
			} else {
				dst = append(dst, classad.NewUndefinedValue())
			}
			continue
		}
		dst = append(dst, c.denseAt(dense))
		dense++
	}
	return dst
}

// denseAt reads the i'th packed value, by the column's kind.
func (c *ValueColumn) denseAt(i int) classad.Value {
	switch c.Kind {
	case KindInt:
		if i < len(c.Ints) {
			return classad.NewIntValue(c.Ints[i])
		}
	case KindReal:
		if i < len(c.Reals) {
			return classad.NewRealValue(c.Reals[i])
		}
	case KindBool:
		if i < len(c.Bools) {
			return classad.NewBoolValue(c.Bools[i])
		}
	case KindString, KindStringDict:
		// The dictionary was expanded at decode, so both forms read the same slice here.
		if i < len(c.Strs) {
			return classad.NewStringValue(c.Strs[i])
		}
	}
	return classad.NewErrorValue()
}

// ValueAt reassembles ONE cell, for a caller that wants a value rather than a column -- a test
// oracle, or a consumer reading a handful of cells at known positions.
//
// It is linear in row, because a column's dense slice is indexed by how many valid rows precede
// this one and nothing records that per row. Reading a whole batch through it is therefore
// quadratic in the batch size; use Column, which carries the index forward in one pass. The
// popcount below makes this cheaper by a constant, not by an order.
func (b *ValueBatch) ValueAt(col, row int) classad.Value {
	if col < 0 || col >= len(b.Cols) || row < 0 || row >= b.Rows {
		return classad.NewErrorValue()
	}
	c := &b.Cols[col]
	if !bitSet(c.Valid, row) {
		for i := range c.Exceptions {
			if c.Exceptions[i].Row == row {
				return c.Exceptions[i].Value
			}
		}
		return classad.NewUndefinedValue()
	}
	// The dense index is how many valid rows precede this one: whole bytes by popcount, then
	// the bits of the partial byte this row sits in.
	dense, full := 0, row>>3
	if full > len(c.Valid) {
		full = len(c.Valid)
	}
	for i := 0; i < full; i++ {
		dense += bits.OnesCount8(c.Valid[i])
	}
	if full < len(c.Valid) {
		dense += bits.OnesCount8(c.Valid[full] & byte((1<<(uint(row)&7))-1))
	}
	return c.denseAt(dense)
}

func bitSet(b []byte, i int) bool {
	if i>>3 >= len(b) {
		return false
	}
	return b[i>>3]&(1<<(uint(i)&7)) != 0
}

func setBit(b []byte, i int) { b[i>>3] |= 1 << (uint(i) & 7) }

// ValueBatchRows caps how many rows one batch frame carries. It bounds the server's buffer (it
// holds one batch before writing) and the client's. It is not the only bound: a batch is also cut
// when its encoded size could pass valueFrameBudget, which wide or string-heavy rows reach long
// before the count (see valueCellBound).
var ValueBatchRows = 2048

// valueFrameBudget bounds one value batch frame in bytes, the margin bulk writes keep under the
// transport's message limit (maxBatchFrameBytes). Without it the count alone decided, and 2,048
// rows of 29 attributes made frames the CEDAR stream refused -- each one a batch the reader never
// saw. A variable only so a test can reach the bound with small data.
var valueFrameBudget = maxBatchFrameBytes

// The frame's encoded size is not known until its batch is complete -- a column's kind is decided
// over the whole batch -- so the encoder carries an UPPER BOUND as rows arrive and cuts the batch
// before the bound would pass the budget.
//
// Each cell is counted at the cost of its most expensive form, the exception: a 4-byte row index
// and a tag before the value. Every dense form is cheaper -- an int 8 bytes against 13, a string
// 4+len against 9+len, a bool one bit against 6 bytes -- and a dictionary column is chosen only
// when it encodes smaller than the plain one (see buildStringDict). On top of the cells, each row
// costs a validity bit per column, and each column a fixed header.
const (
	// valueFrameFixed: the response head (12), the row count and the column count.
	valueFrameFixed = 12 + 4 + 4
	// valueColumnFixed: the kind byte and four u32 fields (the validity length, the dense count,
	// the dictionary or bool-bits length, the exception count), plus a byte for the validity
	// bitmap's rounding and slack.
	valueColumnFixed = 1 + 4*4 + 8
	// valueExcFixed: an exception cell's row index and tag.
	valueExcFixed = 4 + 1
)

// valueRowBudget is what a frame of ncols columns leaves for its rows.
func valueRowBudget(ncols int) int {
	return valueFrameBudget - valueFrameFixed - ncols*valueColumnFixed
}

// valueRowFixed is what a row costs before its cells: one validity bit per column, rounded up.
func valueRowFixed(ncols int) int { return (ncols + 7) / 8 }

// valueCellBound is the most v can add to a frame. A list or a nested ad crosses as its text,
// which is measured by rendering it; those are the uncommon cells, and appendExcValue renders
// them again.
func valueCellBound(v classad.Value) int {
	switch v.Type() {
	case classad.UndefinedValue, classad.ErrorValue:
		return valueExcFixed
	case classad.IntegerValue, classad.RealValue:
		return valueExcFixed + 8
	case classad.BooleanValue:
		return valueExcFixed + 1
	case classad.StringValue:
		str, _ := v.StringValue() //nolint:errcheck // the case label established the type
		return valueExcFixed + 4 + len(str)
	}
	text, ok := v.Unparse()
	if !ok {
		text = v.String()
	}
	return valueExcFixed + 4 + len(text)
}

// ErrValuesUnsupported reports that the typed value stream is not available for this request:
// a server too old to know the opcode, or a flag it does not understand. Delivered before any
// batch, so a caller that has already read one can treat it as a hard failure.
//
// The fallback is the text projection, which every server and every table serves.
var ErrValuesUnsupported = errors.New("dbrpc: typed value batches unavailable for this request")

// valueFlagsKnown is the set of request flag bits this server understands. It is currently
// empty: the word is reserved so the first option does not cost an opcode. A request carrying
// an unknown bit is REFUSED rather than served without the option, for the same reason the
// wire-row ops refuse one -- a stream that silently lacks what was asked for is the dangerous
// shape, not the loud failure.
// valueFlagDict says the client understands KindStringDict and would like string columns
// shipped as a dictionary where that pays. A client that does not set it gets KindString, which
// every decoder has always understood.
const valueFlagDict uint32 = 1 << 0

const valueFlagsKnown uint32 = valueFlagDict

// QueryValuesStream streams matching records as typed, EVALUATED value batches, column-major and
// aligned with attrs. Each batch is handed to yield and is valid only until yield returns: its
// slices alias the decode buffer.
//
// redact requests source-side redaction even on a privileged connection; an unprivileged
// connection is redacted whatever it asks.
//
// Returns ErrValuesUnsupported, before any batch, when the stream is unavailable.
func (c *Client) QueryValuesStream(ctx context.Context, table, constraint string, attrs []string, limit int, redact bool, yield func(*ValueBatch) bool) error {
	return c.QueryValuesStreamOpts(ctx, table, constraint, attrs, limit, redact, ValueStreamOptions{}, yield)
}

// ValueStreamOptions are the opt-in parts of the value stream.
type ValueStreamOptions struct {
	// Dictionary asks for string columns as a DICTIONARY plus one code per cell where that
	// pays (KindStringDict). The decoder expands it into the same ValueColumn.Strs slice the
	// plain form fills, so a caller reading values through ValueAt or Strs needs no change --
	// only one that SWITCHES ON Kind has to learn the new one, which is the whole reason this
	// is opt-in rather than always on.
	//
	// Ignored against a server that does not advertise FeatValueDict: an older one refuses a
	// flag it does not know, and getting an error back for asking would be a poor trade for
	// an optimization.
	Dictionary bool
}

// QueryValuesStreamOpts is QueryValuesStream with the opt-in parts of the stream (see
// ValueStreamOptions).
func (c *Client) QueryValuesStreamOpts(ctx context.Context, table, constraint string, attrs []string,
	limit int, redact bool, opts ValueStreamOptions, yield func(*ValueBatch) bool) error {
	if len(attrs) == 0 {
		// A projection of nothing has no columns to return, and "every attribute" is not a
		// shape this op can give: it packs one column per REQUESTED name, and a record's
		// attribute set varies row to row. Refused here rather than at the server, so the
		// message names the caller's mistake.
		return errors.New("dbrpc: QueryValues needs at least one attribute")
	}
	build := func(id uint64) []byte {
		b := putStr(req(id, opQueryValues), table)
		b = putI32(b, int32(limit))
		flags := uint32(0)
		if opts.Dictionary && c.SupportsNewer(FeatValueDict) {
			flags |= valueFlagDict
		}
		b = putI32(b, int32(flags))
		r := byte(0)
		if redact {
			r = 1
		}
		b = append(b, r)
		b = putStr(b, constraint)
		b = putI32(b, int32(len(attrs)))
		for _, a := range attrs {
			b = putStr(b, a)
		}
		return b
	}
	_, ch, strm, err := c.callStream(ctx, build)
	if err != nil {
		return err
	}
	var batch ValueBatch
	for {
		select {
		case <-ctx.Done():
			c.abandon(strm, ch)
			return ctx.Err()
		case frame, ok := <-ch:
			if !ok {
				return c.streamEnd(strm)
			}
			_, status, body, ok := respHeader(frame)
			if !ok {
				return errShort
			}
			switch status {
			case stStream:
				if !decodeValueBatch(body, &batch) {
					return errShort
				}
				if !yield(&batch) {
					c.abandon(strm, ch)
					return nil
				}
			case stBadReq:
				return ErrValuesUnsupported
			default:
				return statusErr(status, body)
			}
		}
	}
}

// QueryValues collects QueryValuesStream into whole batches the caller owns, for a caller that
// does not want to think about buffer lifetime. It copies, which is the cost of owning them.
func (c *Client) QueryValues(ctx context.Context, table, constraint string, attrs []string, limit int, redact bool) ([]ValueBatch, error) {
	var out []ValueBatch
	err := c.QueryValuesStream(ctx, table, constraint, attrs, limit, redact, func(b *ValueBatch) bool {
		out = append(out, b.clone())
		return true
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (b *ValueBatch) clone() ValueBatch {
	out := ValueBatch{Rows: b.Rows, Cols: make([]ValueColumn, len(b.Cols))}
	for i := range b.Cols {
		c := &b.Cols[i]
		out.Cols[i] = ValueColumn{
			Kind:       c.Kind,
			Valid:      append([]byte(nil), c.Valid...),
			Ints:       append([]int64(nil), c.Ints...),
			Reals:      append([]float64(nil), c.Reals...),
			Bools:      append([]bool(nil), c.Bools...),
			Strs:       append([]string(nil), c.Strs...),
			Exceptions: append([]ValueException(nil), c.Exceptions...),
		}
	}
	return out
}

// ---------------------------------------------------------------- server side

func (s *Server) streamQueryValues(ctx context.Context, reqID uint64, r *reader, includePrivate bool, write func([]byte), qlog func(QueryLog)) {
	start := time.Now()
	ph := queryPhases(ctx)
	beginPhases(ph, start)
	table := r.str()
	limit := int(r.i32())
	flags := uint32(r.i32())
	redact := r.u8() != 0 || !includePrivate
	constraint := r.str()
	nattrs := int(r.i32())
	attrs := make([]string, 0, nattrs)
	for i := 0; i < nattrs; i++ {
		attrs = append(attrs, r.str())
	}
	n := 0
	stats := tracedScan(s.queryStatsOn(), ph)
	colStats := collections.ColumnScanStats{Phases: ph}
	if qlog != nil {
		defer func() {
			q := QueryLog{Op: "QueryValues", Table: table, Constraint: constraint, Limit: limit,
				Rows: n, Projection: len(attrs), Duration: time.Since(start), Scan: logScan(stats), Phases: logPhases(ph)}
			q.Columns = colStats
			q.Columns.Phases = nil
			qlog(q)
		}()
	}
	if r.err != nil || len(attrs) == 0 {
		write(respBad(reqID))
		return
	}
	if flags&^valueFlagsKnown != 0 {
		write(respBad(reqID))
		return
	}
	if refusePrivateConstraintTimed(ph, reqID, constraint, includePrivate, write) {
		return
	}
	if !scoped(ctx, reqID, table, &constraint, write) {
		return
	}

	ref := s.resolveTable(table)
	if ref.seals() {
		// A continuous aggregate that has sealed holds half its rows in its backing table and
		// half in an archive, and this op reads one source. It declines the way the wire-row
		// ops decline, sending the client to the text projection, where both halves are read.
		write(respBad(reqID))
		return
	}
	var seq iter.Seq[[]classad.Value]
	var err error
	switch ref.kind {
	case kindTable, kindView:
		if redact {
			seq, err = ref.db.QueryProjectStatsRedacted(constraint, attrs, stats)
		} else {
			seq, err = ref.db.QueryProjectStats(constraint, attrs, stats)
		}
	case kindArchive:
		// Served, not refused. An archive is the table whose readers most need this -- history
		// is what gets scanned in bulk -- and the projected scan underneath reads it the same
		// way it reads a mutable table.
		if redact {
			seq, err = ref.arch.QueryProjectStatsRedacted(constraint, attrs, stats)
		} else {
			seq, err = ref.arch.QueryProjectStats(constraint, attrs, stats)
		}
	default:
		write(respErr(reqID, "no such table: "+table))
		return
	}
	if err != nil {
		write(respErr(reqID, err.Error()))
		return
	}

	enc := newValueEncoder(len(attrs))
	enc.dict = flags&valueFlagDict != 0
	flush := func() {
		if enc.rows == 0 {
			return
		}
		// Into the encoder's own buffer, which keeps the capacity the last batch reached.
		// write is synchronous and may not retain the frame, so by the time the next batch
		// overwrites it this one has gone out.
		m := ph.Mark()
		enc.frame = enc.encode(appendRespHead(enc.frame[:0], reqID, stStream))
		ph.Record(collections.PhaseEncode, m)
		write(enc.frame)
		enc.reset()
	}

	// THE COLUMN SOURCE, where the table can serve one. This op's reply is already a batch of
	// typed columns; what it reads to fill them is a stream of RECORDS, each materialized from
	// the columns it was stored in and then taken apart again. Reading the columns directly is
	// about twenty times cheaper over the attributes a table's schema carries, and changes
	// nothing a client sees -- the same values, packed the same way, in the same frames.
	//
	// ONLY FOR AN UNLIMITED READ. A column scan walks records block by block rather than as
	// stored, which this op never promised to do either way -- but under a LIMIT the order
	// decides WHICH rows come back, and silently returning a different subset is more than a
	// reordering. A limited read also stops early, so it is the one case with nothing to win.
	// The column path writes a frame per batch chunk, straight from the producer's columns;
	// flush above is the row-at-a-time path's, which the record scan below still uses.
	emit := func(b *collections.Batch, lo, hi int) {
		m := ph.Mark()
		enc.frame = enc.encodeBatchFrame(appendRespHead(enc.frame[:0], reqID, stStream), b, lo, hi)
		ph.Record(collections.PhaseEncode, m)
		write(enc.frame)
	}
	// The accumulated columns are the same shape as a batch's, so the one frame writer serves
	// both; see accumulate.
	emitAcc := func() {
		if enc.accRows == 0 {
			return
		}
		emit(&collections.Batch{N: enc.accRows, Cols: enc.acc}, 0, enc.accRows)
		enc.accReset()
	}
	if limit <= 0 && columnSource(ref, constraint, attrs, redact, ctx, enc, emit, emitAcc, &n, &colStats) {
		write(respHead(reqID, stStreamEnd))
		return
	}

	for vals := range seq {
		if cancelled(ctx) {
			return
		}
		// Cut the batch BEFORE a row that could take it past the byte budget. A row that is
		// over the budget on its own still goes out, alone: it may yet fit the transport, and
		// if it does not, the refusal fails this request visibly (see send).
		rb := enc.rowBound(vals)
		if enc.rows > 0 && enc.bytes+rb > enc.budget {
			flush()
		}
		// The scan reuses the slice it yields, so the encoder copies each value in.
		enc.append(vals)
		enc.bytes += rb
		n++
		if enc.rows >= ValueBatchRows {
			flush()
		}
		if limit > 0 && n >= limit {
			break
		}
	}
	flush()
	write(respHead(reqID, stStreamEnd))
}

// columnSource fills the encoder from the column relay, returning false -- having written
// nothing -- when this table cannot serve one, so the caller falls through to the record scan.
//
// The decision is made before the first batch (see db.ErrColumnsUnsupported), which is what lets
// this be a clean fall-through rather than a half-sent reply.
func columnSource(ref tableRef, constraint string, attrs []string, redact bool, ctx context.Context,
	enc *valueEncoder, emit func(b *collections.Batch, lo, hi int), emitAcc func(), n *int,
	colStats *collections.ColumnScanStats) bool {
	ph := queryPhases(ctx)
	var seq iter.Seq[*collections.Batch]
	var err error
	switch ref.kind {
	case kindTable, kindView:
		seq, err = ref.db.QueryColumnsStats(constraint, attrs, redact, colStats)
	case kindArchive:
		seq, err = ref.arch.QueryColumnsStats(constraint, attrs, redact, colStats)
	default:
		return false
	}
	if err != nil {
		return false
	}
	for b := range seq {
		if cancelled(ctx) {
			// Abandoning the stream without the end frame, exactly as the record path does:
			// a truncated reply must not read as a complete one.
			return true
		}
		// Straight from the producer's columns, never through classad.Value. A batch that
		// completes a frame on its own is written from the BORROWED columns, with nothing
		// copied; what is left over is accumulated for the next frame.
		//
		// Per batch, the whole of this is the consumer: PhaseEncode, net of the frames emit
		// encodes and writes, which it records itself.
		m := ph.Mark()
		for lo := 0; lo < b.N; {
			hi, bytes := enc.batchTake(b, lo)
			if hi == lo {
				// The rows already accumulated leave no room for the next one.
				emitAcc()
				continue
			}
			// The frame is full when the take stopped short of the batch's end (at the row cap
			// or the byte budget) or reached the cap exactly; otherwise the next batch may
			// still add to it.
			full := hi < b.N || enc.accRows+hi-lo >= ValueBatchRows
			if enc.accRows == 0 && full {
				emit(b, lo, hi) // a whole frame, borrowed
			} else {
				enc.accumulate(b, lo, hi)
				enc.accBytes = bytes
				if full {
					emitAcc()
				}
			}
			*n += hi - lo
			lo = hi
		}
		ph.Record(collections.PhaseEncode, m)
	}
	emitAcc()
	return true
}

// valueEncoder accumulates one batch column by column. Values are held as classad.Value until
// the batch is complete, because a column's kind is a property of the whole batch: deciding it
// from the first row would let one odd row at the front demote a column that is otherwise
// uniform.
type valueEncoder struct {
	rows int
	cols [][]classad.Value
	// dict says the client asked for dictionary string columns (valueFlagDict).
	dict bool
	// owned maps an owned string to itself, so a repeated value is copied ONCE per scan
	// rather than once per cell.
	//
	// Keyed by the OWNED copy, never by the borrowed one. A map retains its keys, so
	// interning under the borrowed string would pin the very block the copy exists to
	// release. A lookup with a borrowed string is fine: it hashes and compares without
	// retaining.
	owned map[string]string

	// Per-column scratch, reused across columns and across batches. None of it escapes: each is
	// consumed into the frame before the next column touches it, and the frame holds bytes, not
	// these slices. Encoding used to allocate the whole set per COLUMN -- 474 times over a
	// six-column read of 160k rows -- which was 41% of the read's allocated bytes.
	valid    []byte
	ints     []int64
	reals    []float64
	strs     []string
	boolBits []byte
	excs     []valueExc
	// excRows is the direct path's exception list: row indexes only, since the cell is read
	// back out of the batch column rather than carried.
	excRows []int
	// acc accumulates the producer's columns across batches; see accumulate.
	acc     []collections.Column
	accRows int
	// budget is the byte bound on a frame's rows (valueRowBudget); bytes and accBytes are the
	// upper bound on what the rows held so far encode to -- bytes for the row-at-a-time path's
	// batch, accBytes for the accumulator's.
	budget   int
	bytes    int
	accBytes int
	// Dictionary scratch, same reasoning; see buildStringDict.
	dictIndex map[string]int32
	dictCodes []int32
	dictStrs  []string

	// frame is the one buffer every batch of a scan is encoded into, reused rather than
	// allocated per batch. A frame used to start at respHead's 16 bytes and reach ~100 KB by
	// append, reallocating and copying about a dozen times on the way.
	//
	// Safe because MsgConn.WriteMsg may not retain what it is given (see conn.go) and the mux
	// serializes writers, so the previous frame has gone out before this one is built.
	frame []byte
}

// appendBatch appends row r of a column batch, boxing each cell as the encoder holds them.
//
// STRINGS ARE COPIED. The encoder holds its values until a flush that may be several batches
// away, and a batch's string is an unsafe.String over the block's decompressed region rather than
// a copy of it -- so retaining one pins that whole region until the batch is encoded and sent.
//
// It is a RETENTION fix rather than a correctness one, and worth saying so: a probe that retained
// 20000 of them, under a block cache far too small to hold the table, read back every value
// correctly. What it was holding to do that is the point.
func (e *valueEncoder) appendBatch(b *collections.Batch, row int) {
	for i := range e.cols {
		v := classad.NewUndefinedValue()
		if i < len(b.Cols) {
			col := &b.Cols[i]
			switch col.Kind[row] {
			case collections.ValueInt:
				v = classad.NewIntValue(col.Int(row))
			case collections.ValueReal:
				v = classad.NewRealValue(col.Float(row))
			case collections.ValueBool:
				v = classad.NewBoolValue(col.Bool(row))
			case collections.ValueString:
				v = classad.NewStringValue(e.intern(col.Text(row)))
			case collections.ValueUndefined:
			default:
				v = classad.NewErrorValue()
			}
		}
		e.cols[i] = append(e.cols[i], v)
	}
	e.rows++
}

// valueExc is one cell that did not pack into its column's dense form. At package level rather
// than declared inside encode so the encoder can hold the slice across calls.
type valueExc struct {
	row int
	v   classad.Value
}

// ownedStringCap bounds the intern table. A column whose values are nearly all distinct -- a
// job id, a path -- would otherwise grow it for the whole scan to save nothing, so past the cap
// a value is simply copied as before.
const ownedStringCap = 4096

func newValueEncoder(ncols int) *valueEncoder {
	e := &valueEncoder{cols: make([][]classad.Value, ncols), budget: valueRowBudget(ncols)}
	return e
}

// rowBound is the most one row of vals can add to the encoder's frame.
func (e *valueEncoder) rowBound(vals []classad.Value) int {
	n := valueRowFixed(len(e.cols))
	for i := range e.cols {
		if i < len(vals) {
			n += valueCellBound(vals[i])
		} else {
			n += valueExcFixed // padded with undefined, as append does
		}
	}
	return n
}

// intern returns an owned copy of a borrowed string, reusing one it has already made.
func (e *valueEncoder) intern(s string) string {
	if e.owned == nil {
		e.owned = make(map[string]string, 64)
	}
	if got, ok := e.owned[s]; ok {
		return got
	}
	c := strings.Clone(s)
	if len(e.owned) < ownedStringCap {
		e.owned[c] = c
	}
	return c
}

func (e *valueEncoder) reset() {
	e.rows = 0
	e.bytes = 0
	for i := range e.cols {
		e.cols[i] = e.cols[i][:0]
	}
}

func (e *valueEncoder) append(vals []classad.Value) {
	for i := range e.cols {
		if i < len(vals) {
			e.cols[i] = append(e.cols[i], vals[i])
		} else {
			e.cols[i] = append(e.cols[i], classad.NewUndefinedValue())
		}
	}
	e.rows++
}

// chooseKind picks the kind a column packs: the most common scalar kind among its cells, or
// KindNone when no cell has one. Most common rather than first-seen so a single odd row cannot
// push a uniform column onto the exceptions path.
func chooseKind(vals []classad.Value) ValueKind {
	var counts [5]int
	for _, v := range vals {
		switch v.Type() {
		case classad.IntegerValue:
			counts[KindInt]++
		case classad.RealValue:
			counts[KindReal]++
		case classad.BooleanValue:
			counts[KindBool]++
		case classad.StringValue:
			counts[KindString]++
		}
	}
	best, bestN := KindNone, 0
	for k := KindInt; k <= KindString; k++ {
		if counts[k] > bestN {
			best, bestN = k, counts[k]
		}
	}
	return best
}

func (e *valueEncoder) encode(b []byte) []byte {
	b = putI32(b, int32(e.rows))
	b = putI32(b, int32(len(e.cols)))
	validBytes := (e.rows + 7) / 8
	for _, vals := range e.cols {
		kind := chooseKind(vals)
		var codes []int32
		var dictStrs []string
		if kind == KindString && e.dict {
			if codes, dictStrs = e.buildStringDict(vals); dictStrs != nil {
				kind = KindStringDict
			}
		}
		b = append(b, byte(kind))
		// Reused, so it has to be CLEARED: setBit only ever sets, and a stale bit would mark a
		// cell valid that this column never packed.
		valid := grow(e.valid, validBytes)
		clear(valid)
		e.valid = valid
		ints, reals := e.ints[:0], e.reals[:0]
		strs, boolBits := e.strs[:0], e.boolBits[:0]
		excs := e.excs[:0]
		nbool := 0
		for i, v := range vals {
			packed := false
			switch kind {
			case KindInt:
				if v.Type() == classad.IntegerValue {
					n, _ := v.IntValue() //nolint:errcheck // the case above established the type
					ints = append(ints, n)
					packed = true
				}
			case KindReal:
				if v.Type() == classad.RealValue {
					f, _ := v.RealValue() //nolint:errcheck // the case above established the type
					reals = append(reals, f)
					packed = true
				}
			case KindBool:
				if v.Type() == classad.BooleanValue {
					t, _ := v.BoolValue() //nolint:errcheck // the case above established the type
					if nbool%8 == 0 {
						boolBits = append(boolBits, 0)
					}
					if t {
						boolBits[nbool>>3] |= 1 << (uint(nbool) & 7)
					}
					nbool++
					packed = true
				}
			case KindString:
				if v.Type() == classad.StringValue {
					s, _ := v.StringValue() //nolint:errcheck // the case above established the type
					strs = append(strs, s)
					packed = true
				}
			case KindStringDict:
				// buildStringDict already decided which cells pack, and it used the same
				// test -- a string cell packs, anything else is an exception -- so the
				// codes it produced line up with the cells counted here.
				packed = v.Type() == classad.StringValue
			}
			if packed {
				setBit(valid, i)
			} else {
				excs = append(excs, valueExc{row: i, v: v})
			}
		}
		b = putBytes(b, valid)
		// The dense count is written for EVERY kind, KindNone included, so the decoder reads
		// one fixed-shape header per column and never has to know which kinds carry a count.
		switch kind {
		case KindInt:
			b = putI32(b, int32(len(ints)))
			for _, n := range ints {
				b = putU64(b, uint64(n))
			}
		case KindReal:
			b = putI32(b, int32(len(reals)))
			for _, f := range reals {
				b = putU64(b, math.Float64bits(f))
			}
		case KindBool:
			b = putI32(b, int32(nbool))
			b = putBytes(b, boolBits)
		case KindString:
			b = putI32(b, int32(len(strs)))
			for _, s := range strs {
				b = putStr(b, s)
			}
		case KindStringDict:
			// The dense count first, as every other kind writes it, so the decoder reads one
			// fixed-shape header per column; then the dictionary, then one code per packed
			// cell.
			b = putI32(b, int32(len(codes)))
			b = putI32(b, int32(len(dictStrs)))
			for _, s := range dictStrs {
				b = putStr(b, s)
			}
			for _, c := range codes {
				b = binary.AppendUvarint(b, uint64(c))
			}
		default:
			b = putI32(b, 0)
		}
		b = putI32(b, int32(len(excs)))
		for _, x := range excs {
			b = putI32(b, int32(x.row))
			b = appendExcValue(b, x.v)
		}
		// Keep whatever capacity the appends won, for the next column and the next batch. The
		// strings and values held here are the batch's own and are dropped by reset(); nothing
		// outside has a reference, because the frame took bytes.
		e.ints, e.reals, e.strs, e.boolBits, e.excs = ints, reals, strs, boolBits, excs
	}
	return b
}

// grow returns s re-sliced to n, allocating only when it does not already have the room.
func grow(s []byte, n int) []byte {
	if cap(s) >= n {
		return s[:n]
	}
	return make([]byte, n)
}

// buildStringDict builds the dictionary and per-cell codes for a string column, or returns a nil
// dictionary when shipping one would not pay.
//
// IT HAS TO PAY IN BYTES AS WELL AS ALLOCATIONS, and the codes are VARINTS because of it. Fixed
// 4-byte codes lose on the columns this exists for: a pool's Owner is a handful of short names,
// and four bytes to avoid writing "u3" is more wire than the string. A varint code for a small
// dictionary is one byte, so the form wins on both axes or declines on both.
//
// The test is the honest one -- the dictionary form must be SMALLER -- so a column of long,
// nearly-distinct values ships plainly rather than paying for a dictionary and a code per row to
// save allocations the receiver was going to make anyway.
func (e *valueEncoder) buildStringDict(vals []classad.Value) ([]int32, []string) {
	// Reused across columns and batches. The map must be CLEARED -- a code left from another
	// column would be read as this dictionary's index and ship the wrong string.
	if e.dictIndex == nil {
		e.dictIndex = make(map[string]int32, 16)
	} else {
		clear(e.dictIndex)
	}
	index := e.dictIndex
	dict := e.dictStrs[:0]
	codes := e.dictCodes[:0]
	plain, dictBytes, codeBytes := 0, 0, 0
	for _, v := range vals {
		if v.Type() != classad.StringValue {
			continue // an exception; it ships in the exception list either way
		}
		str, _ := v.StringValue() //nolint:errcheck // the guard above established the type
		plain += len(str) + 2     // the string plus its length prefix, near enough
		c, ok := index[str]
		if !ok {
			c = int32(len(dict))
			index[str] = c
			dict = append(dict, str)
			dictBytes += len(str) + 2
		}
		codes = append(codes, c)
		codeBytes += uvarintLen(uint64(c))
	}
	// Keep the capacity whichever way the payoff test goes: a column that declines the form
	// still built these, and the next column should not have to allocate them again.
	e.dictCodes, e.dictStrs = codes, dict
	if len(codes) == 0 {
		return nil, nil
	}
	if dictBytes+codeBytes >= plain {
		return nil, nil
	}
	return codes, dict
}

// uvarintLen is how many bytes binary.AppendUvarint will write for x.
func uvarintLen(x uint64) int {
	n := 1
	for x >= 0x80 {
		x >>= 7
		n++
	}
	return n
}

func appendExcValue(b []byte, v classad.Value) []byte {
	switch v.Type() {
	case classad.UndefinedValue:
		return append(b, excUndefined)
	case classad.ErrorValue:
		return append(b, excError)
	case classad.IntegerValue:
		n, _ := v.IntValue() //nolint:errcheck // the case label established the type
		return putU64(append(b, excInt), uint64(n))
	case classad.RealValue:
		f, _ := v.RealValue() //nolint:errcheck // the case label established the type
		return putU64(append(b, excReal), math.Float64bits(f))
	case classad.BooleanValue:
		t, _ := v.BoolValue() //nolint:errcheck // the case label established the type
		x := byte(0)
		if t {
			x = 1
		}
		return append(append(b, excBool), x)
	case classad.StringValue:
		s, _ := v.StringValue() //nolint:errcheck // the case label established the type
		return putStr(append(b, excString), s)
	}
	// A list or a nested ad: its text is the only form that keeps it whole.
	s, ok := v.Unparse()
	if !ok {
		s = v.String()
	}
	return putStr(append(b, excExpr), s)
}

// ---------------------------------------------------------------- client decode

func decodeValueBatch(r *reader, out *ValueBatch) bool {
	rows := int(r.i32())
	ncols := int(r.i32())
	if r.err != nil || rows < 0 || ncols < 0 {
		return false
	}
	out.Rows = rows
	if cap(out.Cols) >= ncols {
		out.Cols = out.Cols[:ncols]
	} else {
		out.Cols = make([]ValueColumn, ncols)
	}
	for i := 0; i < ncols; i++ {
		c := &out.Cols[i]
		*c = ValueColumn{
			Kind:       ValueKind(r.u8()),
			Valid:      r.bytesRef(),
			Ints:       c.Ints[:0],
			Reals:      c.Reals[:0],
			Bools:      c.Bools[:0],
			Strs:       c.Strs[:0],
			Exceptions: c.Exceptions[:0],
		}
		m := int(r.i32())
		if r.err != nil || m < 0 {
			return false
		}
		switch c.Kind {
		case KindInt:
			for k := 0; k < m; k++ {
				c.Ints = append(c.Ints, int64(r.u64()))
			}
		case KindReal:
			for k := 0; k < m; k++ {
				c.Reals = append(c.Reals, math.Float64frombits(r.u64()))
			}
		case KindBool:
			packed := r.bytesRef()
			for k := 0; k < m; k++ {
				c.Bools = append(c.Bools, bitSet(packed, k))
			}
		case KindString:
			for k := 0; k < m; k++ {
				c.Strs = append(c.Strs, r.str())
			}
		case KindStringDict:
			// Expanded into the SAME Strs slice the plain form fills, so nothing above this
			// has to know which form arrived. The expansion copies string HEADERS, not
			// bytes: only the dictionary is allocated, and the per-cell slice points into
			// it. That is the whole saving -- one allocation per distinct value instead of
			// one per row.
			ndict := int(r.i32())
			if r.err != nil || ndict < 0 {
				return false
			}
			dict := make([]string, 0, ndict)
			for k := 0; k < ndict; k++ {
				dict = append(dict, r.str())
			}
			if r.err != nil {
				return false
			}
			for k := 0; k < m; k++ {
				code := int(r.uvarint())
				if r.err != nil || code < 0 || code >= len(dict) {
					// A code with no entry is a corrupt or truncated frame. Refusing the
					// batch is the only honest answer: substituting a blank would put a
					// value in the result that no record ever held.
					return false
				}
				c.Strs = append(c.Strs, dict[code])
			}
		case KindNone:
			// m is the count field, written as 0; nothing dense follows.
			if m != 0 {
				return false
			}
		default:
			return false
		}
		nexc := int(r.i32())
		if r.err != nil || nexc < 0 {
			return false
		}
		for k := 0; k < nexc; k++ {
			row := int(r.i32())
			v, nonScalar, ok := readExcValue(r)
			if !ok {
				return false
			}
			c.Exceptions = append(c.Exceptions, ValueException{Row: row, Value: v, NonScalar: nonScalar})
		}
		if r.err != nil {
			return false
		}
	}
	return r.err == nil
}

func readExcValue(r *reader) (v classad.Value, nonScalar, ok bool) {
	switch r.u8() {
	case excUndefined:
		return classad.NewUndefinedValue(), false, true
	case excError:
		return classad.NewErrorValue(), false, true
	case excInt:
		return classad.NewIntValue(int64(r.u64())), false, true
	case excReal:
		return classad.NewRealValue(math.Float64frombits(r.u64())), false, true
	case excBool:
		return classad.NewBoolValue(r.u8() != 0), false, true
	case excString:
		return classad.NewStringValue(r.str()), false, true
	case excExpr:
		// Kept as its text, and flagged. A consumer that wants the structure parses it; one
		// that wants to show it -- the common case for Requirements -- already has what it
		// needs, and neither has to guess which it was handed.
		return classad.NewStringValue(r.str()), true, true
	}
	return classad.NewErrorValue(), false, false
}
