package dbrpc

import (
	"context"
	"encoding/binary"
	"sync"
	"time"

	"github.com/PelicanPlatform/classad/collections"
)

// Request extensions: per-request metadata that rides after a request's body.
//
// Bit 7 of the op byte marks a request carrying an extension block, so opcodes are
// limited to 0x00-0x7f. The block is a trailer:
//
//	[reqID u64][op|0x80 u8][body ...][entry]...[entry][extLen u16 LE]
//	entry = [type u8][len u8][value]
//
// where extLen counts the entry bytes and not itself. A trailer rather than a prefix to
// the body means the client appends to a frame its builder already produced, and the
// server hands each handler a body identical to the unflagged form.
//
// Every entry type is ADVISORY: it may change how the server records or schedules a
// request, never what the request returns. That is what makes it safe for the server to
// skip a type it does not know. Anything that changes results is an opcode or a request
// flag, which a server refuses when it does not know them.
//
// Only requests carry extensions; response frames are unchanged.

// opExtFlag is the op-byte bit marking a request with an extension block.
const opExtFlag = 0x80

// Extension entry types. The values are protocol: a released number never changes
// meaning.
const (
	// extTraceContext is a W3C trace context in binary form: trace ID (16 bytes), span
	// ID (8), trace flags (1).
	extTraceContext = 1

	// 2 is reserved for a request deadline (i64 nanoseconds remaining, relative to
	// receipt), so the server can stop work whose caller has already given up.
)

const traceContextLen = 16 + 8 + 1

// maxExtendedFrame is the largest request frame the client will extend. The CEDAR stream
// refuses a message over its MaxMessageSize (1 MiB), and an extension is advisory, so it
// must never be what pushes a request over. A frame this size or smaller has at least 4 KiB
// of room left, the same margin bulk writes keep (maxBatchFrameBytes); a larger one is sent
// without its extension.
const maxExtendedFrame = maxBatchFrameBytes

// TraceContext is a W3C trace context in binary form: the identity of the caller's span,
// carried with a request so the server's work can be recorded as its child.
//
// The fields are laid out as OpenTelemetry's trace.TraceID, trace.SpanID and
// trace.TraceFlags are, so converting in either direction copies arrays and allocates
// nothing. dbrpc does not import a tracing library; the embedder converts at the edge.
type TraceContext struct {
	TraceID [16]byte
	SpanID  [8]byte
	Flags   byte // W3C trace-flags; bit 0 is "sampled"
}

// IsValid reports whether t identifies a span: W3C treats an all-zero trace ID or span
// ID as absent.
func (t TraceContext) IsValid() bool {
	return t.TraceID != [16]byte{} && t.SpanID != [8]byte{}
}

// Sampled reports whether the caller chose to record this trace.
func (t TraceContext) Sampled() bool { return t.Flags&0x01 != 0 }

type traceContextKey struct{}

// ContextWithTraceContext returns ctx carrying t, as the server does for each request that
// arrives with a trace context.
func ContextWithTraceContext(ctx context.Context, t TraceContext) context.Context {
	return context.WithValue(ctx, traceContextKey{}, t)
}

// TraceContextFromContext returns the trace context carried by ctx, if any.
//
// On a server it reports what the request arrived with. Its signature matches
// WithTraceContext's argument, so a process that both serves and calls dbrpc can forward
// an incoming request's trace to its own calls with
// WithTraceContext(TraceContextFromContext) and no tracing library.
func TraceContextFromContext(ctx context.Context) (TraceContext, bool) {
	t, ok := ctx.Value(traceContextKey{}).(TraceContext)
	return t, ok
}

// WithTraceContext makes the client attach the caller's trace context to each request.
//
// fn is called once per request with the context the caller passed. The client attaches
// what it returns only when the context is valid and SAMPLED, and only when the server
// advertises FeatFrameExt; otherwise the request is sent exactly as it would be without
// this option. Sending only sampled contexts is enforced here rather than left to fn, so
// that an unsampled request costs no bytes and no allocation whatever fn does.
//
// fn runs on the caller's goroutine before the request is written, and must not block.
func WithTraceContext(fn func(context.Context) (TraceContext, bool)) ClientOption {
	return func(c *Client) { c.traceFn = fn }
}

// appendTraceExt flags frame as extended and appends a block holding t. frame must be a
// complete request frame without an extension block.
func appendTraceExt(frame []byte, t TraceContext) []byte {
	frame[8] |= opExtFlag
	frame = append(frame, extTraceContext, traceContextLen)
	frame = append(frame, t.TraceID[:]...)
	frame = append(frame, t.SpanID[:]...)
	frame = append(frame, t.Flags)
	return binary.LittleEndian.AppendUint16(frame, 2+traceContextLen)
}

// frameExt is what a request's extension block said. The zero value is a request with no
// block.
type frameExt struct {
	trace    TraceContext
	hasTrace bool

	// malformed is a flagged request whose trailer does not fit the frame. Its body
	// boundary is unknown, so it is answered as a bad request rather than served.
	malformed bool

	// acting is the user an opAs request runs as (see acting.go). It is not an extension
	// entry: the read loop sets it when it unwraps the request.
	acting string
}

// splitExt separates a flagged request's payload (everything after the op byte) into its
// body and its extension entries, and parses the entries. ok is false when the trailer
// does not fit: the frame is malformed, and the body boundary cannot be known.
//
// Entries of an unknown type are skipped, and an entry of a known type with the wrong
// length is ignored; both are advisory, so neither fails the request. A repeated type
// takes the last value.
func splitExt(payload []byte) (body []byte, ext frameExt, ok bool) {
	if len(payload) < 2 {
		return nil, frameExt{}, false
	}
	n := int(binary.LittleEndian.Uint16(payload[len(payload)-2:]))
	end := len(payload) - 2
	if n > end {
		return nil, frameExt{}, false
	}
	body, entries := payload[:end-n], payload[end-n:end]
	for len(entries) > 0 {
		if len(entries) < 2 {
			return nil, frameExt{}, false
		}
		typ, l := entries[0], int(entries[1])
		entries = entries[2:]
		if l > len(entries) {
			return nil, frameExt{}, false
		}
		val := entries[:l]
		entries = entries[l:]
		if typ == extTraceContext && l == traceContextLen {
			var t TraceContext
			copy(t.TraceID[:], val[:16])
			copy(t.SpanID[:], val[16:24])
			t.Flags = val[24]
			if t.IsValid() {
				ext.trace, ext.hasTrace = t, true
			} else {
				ext.trace, ext.hasTrace = TraceContext{}, false
			}
		}
	}
	return body, ext, true
}

// TracedRequest describes a request that arrived with a trace context, for
// ServeOptions.TraceRequest.
//
// It names the operation and the peer and nothing about the request's arguments: a
// constraint can name private attributes and their values, and a span is exported to
// wherever traces go. QueryLog carries the arguments for operators who opt in to it.
type TracedRequest struct {
	Op    string       // the opcode's name, as in QueryLog.Op
	Peer  string       // ServeOptions.Peer
	Trace TraceContext // the caller's span
}

// TraceStatus is a traced request's outcome as its client saw it.
type TraceStatus uint8

const (
	// TraceOK is a request answered without an error frame.
	TraceOK TraceStatus = iota
	// TraceError is a request that failed, including one whose handler panicked.
	TraceError
	// TraceBadRequest is a request the server could not parse, or an opcode it does not
	// implement.
	TraceBadRequest
	// TraceMissing is a lookup whose key or attribute does not exist: an answer, not a
	// failure.
	TraceMissing
	// TraceConflict is a commit refused for write-write conflicts.
	TraceConflict
	// TraceCancelled is a stream its client stopped reading and cancelled (opCancel) before
	// it ended. Not a failure: the client asked for it, and the request wrote no error.
	TraceCancelled
)

func (s TraceStatus) String() string {
	switch s {
	case TraceOK:
		return "ok"
	case TraceError:
		return "error"
	case TraceBadRequest:
		return "bad_request"
	case TraceMissing:
		return "missing"
	case TraceConflict:
		return "conflict"
	case TraceCancelled:
		return "cancelled"
	}
	return "unknown"
}

// traceStatusOf maps a response frame's status to a TraceStatus. Every non-negative status
// is a reply or a stream frame, so only the negative ones change the outcome.
func traceStatusOf(st int32) TraceStatus {
	switch st {
	case stBadReq:
		return TraceBadRequest
	case stMissing:
		return TraceMissing
	case stConflict:
		return TraceConflict
	}
	if st < 0 {
		return TraceError
	}
	return TraceOK
}

// TraceResult is what a traced request did, passed to the function ServeOptions.TraceRequest
// returned once the request's last frame is written.
type TraceResult struct {
	// Status is the outcome: the first error frame the request wrote; TraceCancelled when it
	// wrote none and its client cancelled it; or TraceOK.
	Status TraceStatus

	// Frames and Bytes count the response frames that reached the transport for the request.
	// For a cancelled request they are what it sent before the cancel took effect: the end
	// frame the cancel wrote on its behalf is not counted.
	Frames int
	Bytes  int64

	// Dropped counts the frames the handler produced that were not written: those after its
	// client's cancel took effect, or after the request lost a frame. For a cancelled request
	// it measures how long the handler took to notice.
	Dropped int

	// WriteBlocked is the time spent handing those frames to the connection: waiting for
	// its writer, then writing. When it is most of the request's time, the client's reading
	// set the pace, not the store.
	WriteBlocked time.Duration

	// HasQuery reports that Query is filled: the request was one of the reads, aggregates
	// and joins that report to ServeOptions.QueryLog.
	HasQuery bool
	Query    TracedQuery
}

// TracedQuery is the part of a QueryLog record a trace can carry. The constraint and the
// peer are left out: a constraint can name private attributes and their values, and a
// trace is exported off the host. Groups and Aggs are left out to keep the result free
// of allocation.
type TracedQuery struct {
	Op         string
	Table      string
	Limit      int
	Rows       int
	Projection int
	Duration   time.Duration
	Scan       collections.ScanStats
	Columns    collections.ColumnScanStats

	// OrderAttr and Desc are a top-K's ORDER BY (see QueryLog.OrderAttr): an attribute name,
	// never a value.
	OrderAttr string
	Desc      bool

	// Phases is where Duration went, phase by phase (see collections.QueryPhases): measured
	// for traced requests only, on the ops that thread it through the store, and zero on the
	// rest. Its Start is when the handler began, the zero Duration is measured from. Scan and
	// Columns never carry a phase pointer here.
	Phases collections.QueryPhases
}

// phasesKey is the context key under which a traced request's handler finds its phase sink.
type phasesKey struct{}

// queryPhases is the phase sink of a traced request (see requestTrace), nil for any other: the
// switch that decides whether a query is timed at all. A request nobody traces pays this lookup
// and nothing else.
func queryPhases(ctx context.Context) *collections.QueryPhases {
	if p, ok := ctx.Value(phasesKey{}).(*collections.QueryPhases); ok {
		return p
	}
	return nil
}

// beginPhases starts a handler's phase sink at start, the instant its QueryLog.Duration is
// measured from. Nil-safe.
func beginPhases(ph *collections.QueryPhases, start time.Time) {
	if ph != nil {
		ph.Start = start
	}
}

// tracedScan is the ScanStats a handler hands the store: one when the client or the server's
// aggregation wants the counts (want), or when the request is traced (ph non-nil) and so wants
// both the counts and the phases. nil otherwise, which is the untraced, unaggregated path the store
// runs with no stats at all.
func tracedScan(want bool, ph *collections.QueryPhases) *collections.ScanStats {
	if !want && ph == nil {
		return nil
	}
	return &collections.ScanStats{Phases: ph}
}

// logScan is stats as a QueryLog carries it: the counts, without the phase pointer, which belongs
// to the request and is reported by value in QueryLog.Phases.
func logScan(stats *collections.ScanStats) collections.ScanStats {
	if stats == nil {
		return collections.ScanStats{}
	}
	s := *stats
	s.Phases = nil
	return s
}

// logPhases is ph by value for QueryLog.Phases, zero when the request was not traced.
func logPhases(ph *collections.QueryPhases) collections.QueryPhases {
	if ph == nil {
		return collections.QueryPhases{}
	}
	return *ph
}

// requestTrace collects a traced request's TraceResult as its handler writes frames and
// reports its query. It exists only for a request carrying a trace context to a server
// with a TraceRequest hook.
type requestTrace struct {
	// rw is the request's writer. What reached the transport is counted there, under the
	// connection's lock, because some of a request's frames never pass through here -- the
	// error and terminator send writes for a refused frame -- and some that pass through here
	// are never written: those dropped after the request was cancelled or lost a frame.
	rw     *reqWriter
	qlog   func(QueryLog)
	finish func(TraceResult)

	// phases is the handler's phase sink (queryPhases). It is written by the handler's goroutine
	// alone -- the store records into it while walking, and writeFrame below, which that same
	// goroutine calls from inside the walk, records each write -- so it takes no lock.
	phases collections.QueryPhases

	mu  sync.Mutex
	res TraceResult
}

// writeFrame is the request's writer: it writes the frame through the request's own and
// records the time that took. The write is also a phase, so a store walk that called it is
// reported net of it. A frame the writer drops (after a cancel or a lost frame) still passes
// through here, so WriteBlocked and the write phase both cover every write the handler made,
// while Frames, Bytes and Dropped, counted in the writer, say which of them reached the wire.
func (rt *requestTrace) writeFrame(b []byte) {
	start := time.Now()
	rt.rw.write(b)
	end := time.Now()
	blocked := end.Sub(start)
	rt.phases.Add(collections.PhaseWrite, start, end)
	rt.mu.Lock()
	rt.res.WriteBlocked += blocked
	rt.mu.Unlock()
}

// logQuery is the request's query observer: it keeps what a trace may carry, then passes
// the record to the connection's.
func (rt *requestTrace) logQuery(q QueryLog) {
	rt.mu.Lock()
	rt.res.HasQuery = true
	rt.res.Query = TracedQuery{
		Op: q.Op, Table: q.Table, Limit: q.Limit, Rows: q.Rows, Projection: q.Projection,
		Duration: q.Duration, OrderAttr: q.OrderAttr, Desc: q.Desc, Scan: q.Scan, Columns: q.Columns,
		Phases: q.Phases,
	}
	rt.mu.Unlock()
	if rt.qlog != nil {
		rt.qlog(q)
	}
}

func (rt *requestTrace) done() {
	rt.mu.Lock()
	res := rt.res
	rt.mu.Unlock()
	st := rt.rw.stats()
	res.Frames, res.Bytes, res.Dropped = st.frames, st.bytes, st.dropped
	res.Status = traceStatusOf(st.firstErr)
	if res.Status == TraceOK {
		switch {
		case rt.rw.failed.Load():
			// A refused frame always draws an error frame, unless writing that failed too.
			res.Status = TraceError
		case st.cancelled:
			res.Status = TraceCancelled
		}
	}
	rt.finish(res)
}
