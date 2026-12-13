package dbrpc

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/PelicanPlatform/classad/db"
)

// Client is one multiplexed connection to a dbrpc Server. It issues requests with
// monotonic ids and a single reader goroutine demuxes responses by id, so many calls
// (and independent transactions) proceed concurrently over the one connection with no
// head-of-line blocking. Safe for concurrent use. For many connections, see Pool.
type Client struct {
	conn    MsgConn
	nextReq atomic.Uint64

	// writeMu serializes conn.WriteMsg so concurrent callers (independent Tx / queries
	// multiplexed over the one connection) never interleave frame bytes on the wire.
	// The underlying CEDAR stream is a single-writer object -- it reuses one frame
	// buffer and advances one AES-GCM nonce per message -- so two goroutines writing at
	// once corrupt the encrypted stream and the peer drops it on an authentication
	// failure. Distinct from mu: the read loop takes mu to deliver responses, so holding
	// mu across a blocking network write would stall demux (and could deadlock). The
	// server side serializes its writes the same way (serverConn.write). Every write
	// goes through writeFrame, which takes it; nothing else calls conn.WriteMsg.
	writeMu sync.Mutex

	mu       sync.Mutex
	pending  map[uint64]*pending
	closeErr error

	// What the peer advertised about itself in the handshake, set at
	// construction by WithPeerSessionAttrs and read-only thereafter. A nil
	// peerFeatures means the peer advertised nothing, which is not the same as
	// advertising an empty set -- see Support.
	peerProtocol int
	peerFeatures map[Feature]bool
	// peerAttrsGiven records that this client was TOLD what the peer advertised, which is
	// not the same as the peer having advertised something. Both leave peerFeatures nil,
	// and until they were told apart a client built without WithPeerSessionAttrs reported
	// every newer feature as one the server lacks -- a statement about the server, made
	// from a fact about this client. See featureRefusal.
	peerAttrsGiven bool
	// noWireNames keeps wire-row streams in the inline-names form even against a server that
	// offers the name table (see wirenames.go). Set only by tests, to compare the two forms.
	noWireNames bool

	// Observer, if set before use, receives a timing breakdown for each completed unary
	// call. It lets an embedder (e.g. a collector's Prometheus metrics) localize where a
	// round-trip spends its time -- client-side write-lock contention, the socket write
	// (TCP backpressure when the server stops reading), or the server+return wait --
	// without this package depending on any metrics library. Must not block.
	Observer func(CallStats)

	// traceFn, set by WithTraceContext, reports the caller's trace context for a request.
	// sendExt is whether to call it at all: a trace function was given AND the peer
	// advertised the extension block. Both are fixed at construction.
	traceFn func(context.Context) (TraceContext, bool)
	sendExt bool

	// sendCancel is whether a stream abandoned before its end is cancelled at the server
	// (opCancel) as well as drained: the peer advertised FeatStreamCancel. Fixed at
	// construction.
	sendCancel bool
}

// CallStats is the per-call timing breakdown delivered to Client.Observer. The three
// durations partition a unary round-trip and pinpoint a stall: a large WriteWait means
// another sender held the single-writer lock; a large Send means conn.WriteMsg itself
// blocked (the socket's send buffer filled because the peer was not reading -- comms/server
// backpressure, not this client); a large Wait means the request left promptly but the
// server (or return path) was slow.
type CallStats struct {
	Op        uint8         // request op byte (see OpName)
	WriteWait time.Duration // blocked acquiring the write lock (another send ahead)
	Send      time.Duration // in conn.WriteMsg -- getting the request onto the wire
	Wait      time.Duration // from send complete to response received
}

// pending is a waiting call: a unary call's channel receives exactly one frame; a
// stream's channel receives each result frame and is closed on the stream terminator.
type pending struct {
	ch     chan []byte
	id     uint64
	stream bool
	// broken is the transport failure that closed ch, recorded by failAll before
	// the close. A stream's channel is closed BOTH by the server's stream
	// terminator and by the connection dying under it, so without this the two are
	// indistinguishable to the consumer and a truncated stream reads as a complete
	// one -- a relay forwarding the rows (the collector, the schedd's queue
	// queries) then serves a short result as if it were the whole answer. Guarded
	// by Client.mu.
	broken error
	// recv is the caller's per-request byte count (WithRecvStats), nil when none was asked for.
	recv *RecvStats
	// frames counts the frames a stream has delivered before its terminator, for checkCount.
	// Guarded by Client.mu.
	frames uint32
}

// checkCount compares a stream's terminator against what arrived. A server that counts writes
// into the terminator the number of frames it sent before it; fewer arriving means a frame was
// lost on the way, and the stream is reported as ErrStreamIncomplete instead of complete. A
// terminator with no count (an older server) is not checked. Called under Client.mu.
func (p *pending) checkCount(frame []byte) {
	if len(frame) < respHeadLen+4 || p.broken != nil {
		return
	}
	sent := binary.LittleEndian.Uint32(frame[respHeadLen:])
	if sent != p.frames {
		p.broken = fmt.Errorf("%w: the server sent %d frames before its terminator, %d arrived", ErrStreamIncomplete, sent, p.frames)
	}
}

// NewClient runs the mux over conn. Close (or a transport error) fails all in-flight
// and future calls.
func NewClient(conn MsgConn, opts ...ClientOption) *Client {
	c := &Client{conn: conn, pending: make(map[uint64]*pending)}
	for _, opt := range opts {
		opt(c)
	}
	c.sendExt = c.traceFn != nil && c.SupportsNewer(FeatFrameExt)
	c.sendCancel = c.SupportsNewer(FeatStreamCancel)
	go c.readLoop()
	return c
}

// OpName maps a CallStats.Op byte to a short stable label for the write-path ops a
// collector times (begin/commit/batch); anything else returns "op<N>". Used to label the
// per-call timing metrics without exposing the op constants.
func OpName(op uint8) string {
	switch op {
	case 1:
		return "begin"
	case 2:
		return "commit"
	case 44:
		return "batch"
	default:
		return fmt.Sprintf("op%d", op)
	}
}

func (c *Client) readLoop() {
	for {
		frame, err := c.conn.ReadMsg()
		if err != nil {
			c.failAll(err)
			return
		}
		id, ok := frameReqID(frame)
		if !ok {
			continue
		}
		c.mu.Lock()
		p := c.pending[id]
		end := p != nil && p.stream && frameStatus(frame) == stStreamEnd
		if p != nil && (!p.stream || end) {
			delete(c.pending, id) // unary call, or the stream's terminator
		}
		if p != nil && p.stream {
			if end {
				p.checkCount(frame)
			} else {
				p.frames++
			}
		}
		c.mu.Unlock()
		if p == nil {
			continue
		}
		p.recv.add(len(frame))
		if end {
			close(p.ch)
			continue
		}
		p.ch <- frame // buffered; a slow stream consumer is the only backpressure
	}
}

func (c *Client) failAll(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closeErr == nil {
		// Wrap the transport cause as ErrConnClosed so callers classify with
		// errors.Is (reconnect-and-replay), and wrap the cause too, so errors.Is and
		// errors.As also reach the specific I/O error.
		c.closeErr = fmt.Errorf("%w: %w", ErrConnClosed, err)
	}
	for id, p := range c.pending {
		p.broken = c.closeErr
		close(p.ch)
		delete(c.pending, id)
	}
}

// Close closes the underlying connection; pending and future calls fail.
func (c *Client) Close() error { return c.conn.Close() }

// callCtx sends one request (built by build with the assigned id) and waits for its
// response under ctx, returning the status and a reader positioned at the response
// payload. If ctx ends first it unregisters the pending call (so the eventual
// response is discarded, not delivered to a since-departed caller) and returns
// ctx.Err(); the shared read loop keeps serving every other in-flight call. There
// is no implicit timeout -- the deadline is exactly whatever ctx carries.
func (c *Client) callCtx(ctx context.Context, build func(reqID uint64) []byte) (int32, *reader, error) {
	id := c.nextReq.Add(1)
	p, st, err := c.sendIDTimed(ctx, id, build, false)
	if err != nil {
		return 0, nil, err
	}
	ch := p.ch
	sentAt := time.Now()
	select {
	case <-ctx.Done():
		c.cancelPending(id)
		return 0, nil, ctx.Err()
	case frame, ok := <-ch:
		if obs := c.Observer; obs != nil {
			st.Wait = time.Since(sentAt)
			obs(st)
		}
		if !ok {
			return 0, nil, c.closeErr
		}
		_, status, body, ok := respHeader(frame)
		if !ok {
			return 0, nil, errShort
		}
		return status, body, nil
	}
}

// cancelPending unregisters a unary call's pending entry so a late response frame is
// discarded by the read loop. The response channel is buffered (size 1), so the read
// loop never blocks delivering to an abandoned call.
func (c *Client) cancelPending(id uint64) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

// callStream issues a streaming request; the returned channel yields each result
// frame and is closed at the stream's end (or on connection failure). The reqID is
// returned so the caller can cancel a long-lived stream (opWatchStop).
//
// The pending entry returned is the one sendIDTimed registered, not a lookup in c.pending
// after the send. By then the read loop may already have reaped it -- a server that drops the
// connection as soon as it reads the request (a refusal, a shutdown) makes failAll close the
// channel and delete the entry first -- and a nil entry made streamEnd report the closed
// channel as the stream's terminator: 0 rows and no error.
func (c *Client) callStream(ctx context.Context, build func(reqID uint64) []byte) (uint64, <-chan []byte, *pending, error) {
	id := c.nextReq.Add(1)
	p, _, err := c.sendIDTimed(ctx, id, build, true)
	if err != nil {
		return 0, nil, nil, err
	}
	return id, p.ch, p, nil
}

// streamEnd reports why a stream's channel closed: nil when the server sent the
// stream terminator, and the transport failure when the connection died under the
// stream. p may be nil only for a caller that holds no entry; every stream opened by
// callStream holds its own.
func (c *Client) streamEnd(p *pending) error {
	if p == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return p.broken
}

func (c *Client) sendID(ctx context.Context, id uint64, build func(reqID uint64) []byte, stream bool) (chan []byte, error) {
	p, _, err := c.sendIDTimed(ctx, id, build, stream)
	if err != nil {
		return nil, err
	}
	return p.ch, nil
}

// sendIDTimed is sendID with a timing breakdown (write-lock wait + socket write) filled
// into the returned CallStats. callCtx completes it with the response wait and hands it to
// the Observer; other callers ignore it. The timing reads are unconditional but trivial
// (two time.Now calls), so there is no fast path to branch on.
//
// ctx is the caller's: it is consulted only for the trace context to attach (see
// WithTraceContext), never for cancellation, which the callers handle.
func (c *Client) sendIDTimed(ctx context.Context, id uint64, build func(reqID uint64) []byte, stream bool) (*pending, CallStats, error) {
	bufSize := 1
	if stream {
		bufSize = 256
	}
	ch := make(chan []byte, bufSize)
	p := &pending{ch: ch, id: id, stream: stream, recv: recvStatsFrom(ctx)}
	c.mu.Lock()
	if c.closeErr != nil {
		err := c.closeErr
		c.mu.Unlock()
		return nil, CallStats{}, err
	}
	c.pending[id] = p
	c.mu.Unlock()
	frame, aerr := c.actingFrame(ctx, build(id))
	if aerr != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, CallStats{}, aerr
	}
	if c.sendExt {
		frame = c.attachExt(ctx, frame)
	}
	var st CallStats
	if o, ok := frameOp(frame); ok {
		st.Op = uint8(o)
	}
	var err error
	st.WriteWait, st.Send, err = c.writeFrame(frame)
	if err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		if !errors.Is(err, ErrFrameTooLarge) {
			// Only a size refusal promises that nothing was written. Any other write error may
			// have left part of a message on the stream, and the next request's frames would be
			// read as its continuation: close, and the read loop fails every pending call.
			_ = c.conn.Close() //nolint:errcheck // the write error is the report
		}
		return nil, st, err
	}
	return p, st, nil
}

// writeFrame puts one frame on the wire under writeMu. Every client-side write goes
// through here: the transport is single-writer (see writeMu), and a write that skips the
// lock can interleave with another call's and corrupt the CEDAR stream. The lock is held
// for this one frame only, so a multi-frame request (a restore upload) lets other calls'
// frames in between its own; the server demultiplexes them by request id.
//
// wait is how long it blocked acquiring the lock, send how long WriteMsg took: the
// WriteWait and Send of CallStats.
func (c *Client) writeFrame(frame []byte) (wait, send time.Duration, err error) {
	t0 := time.Now()
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	t1 := time.Now()
	err = c.conn.WriteMsg(frame)
	return t1.Sub(t0), time.Since(t1), err
}

// attachExt appends the request's extension block to frame, when there is anything to
// put in one. Today that is the caller's trace context, sent only when it is valid and
// sampled, so an unsampled request leaves here unchanged.
//
// Some requests are never extended (see untracedOp), and neither is a frame too close to the
// transport's message limit (see maxExtendedFrame).
func (c *Client) attachExt(ctx context.Context, frame []byte) []byte {
	o, ok := frameOp(frame)
	if !ok || untracedOp(o) || len(frame) > maxExtendedFrame {
		return frame
	}
	t, ok := c.traceFn(ctx)
	if !ok || !t.IsValid() || !t.Sampled() {
		return frame
	}
	return appendTraceExt(frame, t)
}

// untracedOp reports the requests a client never attaches a trace context to. Restore
// uploads are handled inline in the server's read loop, outside the dispatch path where a
// trace context is used. A watch lasts as long as its subscription, which can be the life
// of the process, so a span for it would stay open, and held in the tracer, that long.
func untracedOp(o op) bool {
	return isRestoreOp(o) || o == opWatch || o == opWatchWire
}

// ErrBadRequest is the server's stBadReq: the request was malformed -- which is also how
// it answers an opcode it does not implement, so a newer client can tell "this server is
// too old for this op" from a genuine failure without matching on message text.
var ErrBadRequest = errors.New("dbrpc: bad request")

func statusErr(status int32, body *reader) error {
	switch status {
	case stErr:
		return &ServerError{Msg: body.str()}
	case stBadReq:
		return ErrBadRequest
	}
	return fmt.Errorf("dbrpc: status %d", status)
}

// Tx is a client-side handle to a server transaction. Its operations are issued in
// order over the client (the transaction is server-side state); different Tx (even on
// one Client) proceed concurrently.
type Tx struct {
	c  *Client
	id uint64
}

// Begin starts a new independent transaction on the default table ("ads").
func (c *Client) Begin(ctx context.Context) (*Tx, error) { return c.BeginTable(ctx, DefaultTable) }

// BeginTable starts a new independent transaction on the named table.
func (c *Client) BeginTable(ctx context.Context, table string) (*Tx, error) {
	status, body, err := c.callCtx(ctx, func(id uint64) []byte { return putStr(req(id, opBegin), table) })
	if err != nil {
		return nil, err
	}
	if status != stOK {
		return nil, statusErr(status, body)
	}
	return &Tx{c: c, id: body.u64()}, nil
}

// Commit applies the transaction, returning *db.ConflictError with the conflicted
// keys if any lost a write-write race (the rest committed), or nil.
func (t *Tx) Commit(ctx context.Context) error {
	status, body, err := t.c.callCtx(ctx, func(id uint64) []byte { return putU64(req(id, opCommit), t.id) })
	if err != nil {
		return err
	}
	switch status {
	case stOK:
		return nil
	case stConflict:
		var keys []string
		for body.err == nil && len(body.b) > 0 {
			keys = append(keys, body.str())
		}
		return &db.ConflictError{Keys: keys}
	default:
		return statusErr(status, body)
	}
}

// CommitIdempotent is Commit with exactly-once semantics across retries: the server
// records a durable marker under idemKey, committed atomically with this
// transaction's writes, so replaying the SAME unit of work (same idemKey) after an
// ambiguous failure -- a reconnect where the original commit's fate is unknown --
// applies it at most once. The caller must generate idemKey ONCE per unit of work
// and reuse it verbatim on every replay. Use this for non-idempotent transactions
// (e.g. relative updates, appends); an already-idempotent-by-key workload can use
// the cheaper plain Commit. Returns the same results as Commit (nil, or
// *db.ConflictError on a genuine write-write conflict).
func (t *Tx) CommitIdempotent(ctx context.Context, idemKey string) error {
	status, body, err := t.c.callCtx(ctx, func(id uint64) []byte {
		return putStr(putU64(req(id, opCommitIdem), t.id), idemKey)
	})
	if err != nil {
		return err
	}
	switch status {
	case stOK:
		return nil
	case stConflict:
		var keys []string
		for body.err == nil && len(body.b) > 0 {
			keys = append(keys, body.str())
		}
		return &db.ConflictError{Keys: keys}
	default:
		return statusErr(status, body)
	}
}

// Abort discards the transaction.
func (t *Tx) Abort(ctx context.Context) error {
	_, _, err := t.c.callCtx(ctx, func(id uint64) []byte { return putU64(req(id, opAbort), t.id) })
	return err
}

func (t *Tx) simple(ctx context.Context, o op, fields ...string) error {
	status, body, err := t.c.callCtx(ctx, func(id uint64) []byte {
		b := putU64(req(id, o), t.id)
		for _, f := range fields {
			b = putStr(b, f)
		}
		return b
	})
	if err != nil {
		return err
	}
	if status != stOK {
		return statusErr(status, body)
	}
	return nil
}

// NewClassAd stores the ad (old-ClassAd text) under key.
func (t *Tx) NewClassAd(ctx context.Context, key, adText string) error {
	return t.simple(ctx, opNewAd, key, adText)
}

// AdKV is one keyed ad for the batch writers.
type AdKV struct {
	Key string
	Ad  string // old-ClassAd text
}

// AdReject reports an ad a batch writer could not apply (unparseable text), by its index
// in the items slice, with the server's error. The other ads were applied; the caller
// typically logs the rejects and carries on.
type AdReject struct {
	Index int
	Err   string
}

// Cause is the reject as an error, the *ServerError the same ad would have drawn from NewClassAd,
// so a caller can classify it with errors.Is -- errors.Is(r.Cause(), ErrTooDeep) for an ad refused
// because a value nests too deeply to store.
func (r AdReject) Cause() error { return &ServerError{Msg: r.Err} }

const (
	// maxBatchFrameBytes bounds one opNewAdBatch frame so it stays under the CEDAR stream's
	// MaxMessageSize (1 MiB); the margin covers the frame header, per-message framing, and
	// safety. A batch chunk is cut before a frame would exceed this, so a run of large ads
	// can never build an over-size frame (which the stream rejects as "message too large",
	// failing the whole write and -- after retries replay the same too-big frame -- dropping
	// the ads).
	maxBatchFrameBytes = (1 << 20) - 4096
	// adBatchFrameOverhead is the fixed opNewAdBatch header: reqID(8) + op(1) + txnID(8) +
	// count(4). adBatchItemOverhead is the two length prefixes putStr writes per item
	// (key + ad), 4 bytes each.
	adBatchFrameOverhead = 8 + 1 + 8 + 4
	adBatchItemOverhead  = 4 + 4
)

// newAdBatchFrame builds one opNewAdBatch request over items[base:end].
func (t *Tx) newAdBatchFrame(id uint64, items []AdKV) []byte {
	b := putI32(putU64(req(id, opNewAdBatch), t.id), int32(len(items)))
	for _, it := range items {
		b = putStr(putStr(b, it.Key), it.Ad)
	}
	return b
}

// parseAdBatchReply reads an opNewAdBatch reply, appending rejects (with indexOffset
// added so indices point into the original items slice) to out.
func parseAdBatchReply(body *reader, indexOffset int, out []AdReject) []AdReject {
	n := body.i32()
	for i := int32(0); i < n; i++ {
		idx := body.i32()
		msg := body.str()
		out = append(out, AdReject{Index: indexOffset + int(idx), Err: msg})
	}
	return out
}

// NewClassAdBatch stores many ads under one transaction in a single round-trip, instead
// of one request/ack per ad. It returns the ads the server rejected (bad text) so the
// caller can log them; the rest are applied. The whole request must fit the stream's max
// message size, so for a large batch prefer NewClassAdBatchPipelined, which chunks and
// pipelines automatically.
func (t *Tx) NewClassAdBatch(ctx context.Context, items []AdKV) ([]AdReject, error) {
	if len(items) == 0 {
		return nil, nil
	}
	status, body, err := t.c.callCtx(ctx, func(id uint64) []byte {
		return t.newAdBatchFrame(id, items)
	})
	if err != nil {
		return nil, err
	}
	if status != stOK {
		return nil, statusErr(status, body)
	}
	return parseAdBatchReply(body, 0, nil), nil
}

// NewClassAdBatchPipelined stores many ads under one transaction with the round-trips
// pipelined: it splits items into chunks of chunkSize ads and sends EVERY chunk frame
// back-to-back without waiting for any chunk's ack, then collects all the acks. So the
// chunks flow independently of the acks and the wire cost is ~one round-trip regardless
// of ad count -- not one per ad, nor one serialized round-trip per chunk -- while each
// message stays small and the server applies a whole chunk under a single transaction-
// lock acquisition (chunkSize goroutines/locks for the batch, not one per ad).
//
// It returns the ads the server rejected (unparseable), indexed into items. A whole-
// chunk failure -- a dropped connection, or the transaction gone ("no such transaction")
// -- is returned as an error so the caller aborts and replays the batch. chunkSize <= 0
// defaults to 64.
func (t *Tx) NewClassAdBatchPipelined(ctx context.Context, items []AdKV, chunkSize int) ([]AdReject, error) {
	if len(items) == 0 {
		return nil, nil
	}
	if chunkSize <= 0 {
		chunkSize = 64
	}

	// Send phase: fire every chunk frame; do not wait for any ack here. The frame writes
	// are ordered by the client's write lock but never block on a response, so all chunks
	// are in flight before we read the first ack. The mux's reader goroutine drains acks
	// into the (buffered) pending channels concurrently, so the sends never deadlock
	// against unread acks.
	type pending struct {
		ch   chan []byte
		id   uint64
		base int
	}
	var pends []pending
	for base := 0; base < len(items); {
		// Cut a chunk at whichever comes first: chunkSize ads, or the byte budget that keeps
		// the frame under the stream's max message size. Chunking by COUNT alone lets a run
		// of large ads build an over-size frame that the stream rejects ("message too
		// large"), failing the whole write; the byte guard prevents that. At least one ad
		// always goes in a chunk (a single ad larger than the budget is sent alone -- the
		// smallest possible frame -- rather than silently dropped).
		end := base
		frameBytes := adBatchFrameOverhead
		for end < len(items) {
			need := adBatchItemOverhead + len(items[end].Key) + len(items[end].Ad)
			if end > base && (end-base >= chunkSize || frameBytes+need > maxBatchFrameBytes) {
				break
			}
			frameBytes += need
			end++
		}
		chunk := items[base:end]
		chunkBase := base
		id := t.c.nextReq.Add(1)
		ch, err := t.c.sendID(ctx, id, func(id uint64) []byte {
			return t.newAdBatchFrame(id, chunk)
		}, false)
		if err != nil {
			for _, p := range pends {
				t.c.cancelPending(p.id)
			}
			return nil, err
		}
		pends = append(pends, pending{ch: ch, id: id, base: chunkBase})
		base = end
	}

	// Collect phase: await every chunk's ack. Drain all of them even after an error so no
	// pending entry leaks; return the first hard error (the caller replays the batch).
	var rejects []AdReject
	var firstErr error
	for i, p := range pends {
		select {
		case <-ctx.Done():
			for _, q := range pends[i:] {
				t.c.cancelPending(q.id)
			}
			if firstErr == nil {
				firstErr = ctx.Err()
			}
			return rejects, firstErr
		case frame, ok := <-p.ch:
			if !ok {
				if firstErr == nil {
					firstErr = t.c.closeErr
				}
				continue
			}
			_, status, body, okHdr := respHeader(frame)
			if !okHdr {
				if firstErr == nil {
					firstErr = errShort
				}
				continue
			}
			if status != stOK {
				if firstErr == nil {
					firstErr = statusErr(status, body)
				}
				continue
			}
			rejects = parseAdBatchReply(body, p.base, rejects)
		}
	}
	if firstErr != nil {
		return rejects, firstErr
	}
	return rejects, nil
}

// DestroyClassAd removes key.
func (t *Tx) DestroyClassAd(ctx context.Context, key string) error {
	return t.simple(ctx, opDestroyAd, key)
}

// SetAttribute sets key's attribute name to expr.
func (t *Tx) SetAttribute(ctx context.Context, key, name, expr string) error {
	return t.simple(ctx, opSetAttr, key, name, expr)
}

// DeleteAttribute removes key's attribute name.
func (t *Tx) DeleteAttribute(ctx context.Context, key, name string) error {
	return t.simple(ctx, opDeleteAttr, key, name)
}

// LookupAttr returns key's attribute name (unparsed expression) as the transaction
// sees it, or ("", false).
func (t *Tx) LookupAttr(ctx context.Context, key, name string) (string, bool, error) {
	status, body, err := t.c.callCtx(ctx, func(id uint64) []byte {
		return putStr(putStr(putU64(req(id, opLookupAttr), t.id), key), name)
	})
	if err != nil {
		return "", false, err
	}
	switch status {
	case stOK:
		return body.str(), true, nil
	case stMissing:
		return "", false, nil
	default:
		return "", false, statusErr(status, body)
	}
}

// LookupClassAd returns key's ad (old-ClassAd text) as the transaction sees it.
func (t *Tx) LookupClassAd(ctx context.Context, key string) (string, bool, error) {
	status, body, err := t.c.callCtx(ctx, func(id uint64) []byte {
		return putStr(putU64(req(id, opLookupAd), t.id), key)
	})
	if err != nil {
		return "", false, err
	}
	switch status {
	case stOK:
		return body.str(), true, nil
	case stMissing:
		return "", false, nil
	default:
		return "", false, statusErr(status, body)
	}
}

// --- streaming reads over the committed store (no transaction) ---

// streamCtx collects a finite streamed read into a slice of old-ClassAd texts,
// honoring ctx. If ctx ends first it returns ctx.Err() and hands the response
// channel to a background drain: the shared read loop must never block delivering a
// stream frame, and the pending entry is cleaned only when the server's stream
// terminator arrives, so we keep reading (discarding) rather than orphaning it.
func (c *Client) streamCtx(ctx context.Context, build func(id uint64) []byte) ([]string, error) {
	_, ch, strm, err := c.callStream(ctx, build)
	if err != nil {
		return nil, err
	}
	var out []string
	for {
		select {
		case <-ctx.Done():
			c.abandon(strm, ch) // backgrounds itself; keeps the read loop unblocked
			return out, ctx.Err()
		case frame, ok := <-ch:
			if !ok {
				return out, c.streamEnd(strm)
			}
			_, status, body, ok := respHeader(frame)
			if !ok {
				return out, errShort
			}
			switch status {
			case stStream:
				out = append(out, body.str())
			case stErr, stBadReq:
				// stBadReq is also how a server REJECTS AN OPCODE IT DOES NOT KNOW, which
				// is the fallback signal for every op introduced after a peer was built.
				// Dropping it here left the caller waiting for a stream terminator that
				// was never coming: an older server hung the client instead of being
				// detected. streamEachCursor got this right; these did not.
				return out, statusErr(status, body)
			}
		}
	}
}

// streamEach runs a streaming request and hands each result row's text to yield as it
// arrives, instead of collecting them all into a slice first (streamCtx). It lets a
// caller relay a large result set without materializing it -- the row it just received
// can be forwarded before the next arrives. yield returns false to stop early.
//
// The error contract differs from streamCtx by necessity: an error (a server stErr, or a
// transport failure) can arrive AFTER rows have already been yielded, since we no longer
// buffer the whole result before returning. A caller that must not emit a partial result
// should therefore not commit to its output until streamEach returns nil, or must treat a
// non-nil error after the first yield as a partial-result failure. The one guarantee is
// that a failure before the first row is reported before any yield -- so "surface an
// outage instead of a silently empty result" still holds for the empty case.
func (c *Client) streamEach(ctx context.Context, build func(id uint64) []byte, yield func(row string) bool) error {
	return c.streamEachStats(ctx, build, yield, nil)
}

// streamEachStats is streamEach that also delivers a scan-stats trailer (stStreamStats) to
// onStats when the op sends one (the *Stats projection op). onStats is nil for every ordinary
// stream, which then ignores such a frame if one ever arrives.
func (c *Client) streamEachStats(ctx context.Context, build func(id uint64) []byte, yield func(row string) bool, onStats func(*reader)) error {
	return c.streamEachTrailer(ctx, build, yield, stStreamStats, onStats)
}

// streamEachCursor is streamEach that also delivers a resume-cursor trailer
// (stStreamCursor) to onCursor. A paginated op sends exactly one, just before
// the end of the stream; an op that sends none leaves the caller's page zeroed,
// which reads as "no more".
func (c *Client) streamEachCursor(ctx context.Context, build func(id uint64) []byte, yield func(row string) bool, onCursor func(*reader)) error {
	return c.streamEachTrailer(ctx, build, yield, stStreamCursor, onCursor)
}

// streamEachTrailer is streamEach that also delivers ONE kind of trailer frame to onTrailer.
//
// One loop for every trailer, because there is more than one -- scan stats, a resume cursor,
// a join's execution statistics -- and they differ in nothing but which status they ride and
// who decodes them. Three copies of this loop would be three places for the early-stop and
// truncated-stream rules to drift apart, and those rules are the ones a trailer depends on:
// a trailer that arrives is reported, and a stream that ends before one carries none.
//
// onTrailer may be nil, and a trailer of any other kind is ignored, so a stream that is sent
// one it did not ask for simply drops it.
func (c *Client) streamEachTrailer(ctx context.Context, build func(id uint64) []byte, yield func(row string) bool, trailer int32, onTrailer func(*reader)) error {
	_, ch, strm, err := c.callStream(ctx, build)
	if err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			c.abandon(strm, ch)
			return ctx.Err()
		case frame, ok := <-ch:
			if !ok {
				// The channel closes on the server's stream terminator AND on a
				// transport failure, so ask which it was: reporting a truncated
				// stream as a complete one hands the caller a short answer with
				// no sign anything went wrong.
				return c.streamEnd(strm)
			}
			_, status, body, ok := respHeader(frame)
			if !ok {
				return errShort
			}
			switch status {
			case stStream:
				if !yield(body.str()) {
					c.abandon(strm, ch) // consumer stopped early; cancel and drain the rest
					return nil
				}
			case trailer:
				if onTrailer != nil {
					onTrailer(body)
				}
			case stErr, stBadReq:
				// See streamCtx: stBadReq is the unknown-opcode signal, and ignoring it
				// hangs the caller against a server that does not implement the op.
				return statusErr(status, body)
			}
		}
	}
}

// Query returns the committed ads (old-ClassAd texts) in the default table ("ads")
// matching a constraint. The server streams results; a slow scan does not block
// other calls.
func (c *Client) Query(ctx context.Context, constraint string) ([]string, error) {
	return c.QueryTable(ctx, DefaultTable, constraint, 0)
}

// QueryLimit is Query with a row cap (<= 0 = all) on the default table.
func (c *Client) QueryLimit(ctx context.Context, constraint string, limit int) ([]string, error) {
	return c.QueryTable(ctx, DefaultTable, constraint, limit)
}

// QueryTable returns the committed ads in the named table matching constraint,
// stopping after at most limit matches (<= 0 = all). The limit is pushed to the
// server, which stops the scan early.
func (c *Client) QueryTable(ctx context.Context, table, constraint string, limit int) ([]string, error) {
	return c.streamCtx(ctx, func(id uint64) []byte {
		return putStr(putI32(putStr(req(id, opQuery), table), int32(limit)), constraint)
	})
}

// QueryTableStream is QueryTable that hands each matching ad's text to yield as it
// arrives instead of collecting the whole result first (see streamEach). yield returns
// false to stop early.
func (c *Client) QueryTableStream(ctx context.Context, table, constraint string, limit int, yield func(row string) bool) error {
	return c.streamEach(ctx, func(id uint64) []byte {
		return putStr(putI32(putStr(req(id, opQuery), table), int32(limit)), constraint)
	}, yield)
}

// QueryAsOfTable is QueryTable for a point-in-time ("AS OF") query: it returns the ads
// in the named table matching constraint as they were at asOf. The server errors if
// time travel is not enabled on the table or asOf is older than the retained window.
func (c *Client) QueryAsOfTable(ctx context.Context, table, constraint string, limit int, asOf time.Time) ([]string, error) {
	return c.streamCtx(ctx, func(id uint64) []byte {
		b := putI32(putStr(req(id, opQueryAsOf), table), int32(limit))
		b = putU64(b, uint64(asOf.UnixNano()))
		return putStr(b, constraint)
	})
}

// MatchSorted returns job's matches in the default table, ranked best-first, at
// most limit (<=0 = all).
func (c *Client) MatchSorted(ctx context.Context, jobText string, limit int) ([]string, error) {
	return c.MatchSortedTable(ctx, DefaultTable, jobText, limit)
}

// MatchSortedTable returns job's ranked matches in the named table.
func (c *Client) MatchSortedTable(ctx context.Context, table, jobText string, limit int) ([]string, error) {
	return c.streamCtx(ctx, func(id uint64) []byte {
		return putStr(putI32(putStr(req(id, opMatchSorted), table), int32(limit)), jobText)
	})
}

// OrderedRow is one ad from an ordered scan (old-ClassAd text) with its cluster
// signature -- run-length-fold equal signatures into a resource-request list.
type OrderedRow struct {
	Signature uint64
	AdText    string
}

// Ordered streams one partition of the index-th configured ordered index in sort
// order (the negotiator resource-request path). One-shot: the whole partition is
// returned (the server-side resume cursor is not carried over the wire).
func (c *Client) Ordered(ctx context.Context, index int, partition string) ([]OrderedRow, error) {
	return c.OrderedTable(ctx, DefaultTable, index, partition)
}

// OrderedTable streams one partition of an ordered index in the named table.
func (c *Client) OrderedTable(ctx context.Context, table string, index int, partition string) ([]OrderedRow, error) {
	_, frames, strm, err := c.callStream(ctx, func(id uint64) []byte {
		return putStr(putI32(putStr(req(id, opOrdered), table), int32(index)), partition)
	})
	if err != nil {
		return nil, err
	}
	var out []OrderedRow
	for {
		select {
		case <-ctx.Done():
			c.abandon(strm, frames)
			return out, ctx.Err()
		case frame, ok := <-frames:
			if !ok {
				return out, c.streamEnd(strm)
			}
			_, status, body, ok := respHeader(frame)
			if !ok {
				return out, errShort
			}
			switch status {
			case stStream:
				row := OrderedRow{Signature: body.u64()}
				row.AdText = body.str()
				out = append(out, row)
			case stErr:
				return out, statusErr(status, body)
			}
		}
	}
}

// WatchEvent is one change delivered over a Watch. AdText is the ad's old-ClassAd text
// (empty for a delete/reset). Cursor resumes the watch just after this event.
type WatchEvent struct {
	Kind   uint8 // 0 upsert, 1 delete, 2 reset (see db.WatchKind)
	Key    string
	AdText string
	Cursor []byte
}

// Watch streams changes committed after cursor (nil = from now) on the channel, which
// closes when the returned stop is called, the connection fails, or the server ends
// the stream. A full replay leads with a reset event.
func (c *Client) Watch(ctx context.Context, cursor []byte) (<-chan WatchEvent, func(), error) {
	return c.WatchTable(ctx, DefaultTable, cursor)
}

// WatchHead returns an opaque cursor at the current head of table's change log, so a
// following WatchTable(table, cursor) streams only subsequent changes (no replay of
// current contents) -- the "tail from now" path.
func (c *Client) WatchHead(ctx context.Context, table string) ([]byte, error) {
	status, body, err := c.callCtx(ctx, func(rid uint64) []byte {
		return putStr(req(rid, opWatchHead), table)
	})
	if err != nil {
		return nil, err
	}
	if status != stOK {
		return nil, statusErr(status, body)
	}
	return append([]byte(nil), body.bytesRef()...), nil
}

// watchStopWait bounds the stop handshake. opWatchStop is best effort by its own contract --
// a server that never hears it drops the watch when the connection goes -- so it must never
// be the thing that holds a shutdown open.
const watchStopWait = 5 * time.Second

// watchStop builds the cancel function a watch hands back: it tells the server to end the
// stream, once, and frees the read loop while it does so.
//
// Draining here is not tidiness, it is what keeps the connection from deadlocking. One
// goroutine delivers every frame on this connection, this stop's own response among them,
// and by the time a watcher gives up that loop may already be parked handing THIS stream a
// frame nobody will read again. Waiting for the response without draining closes a cycle:
// the response cannot arrive until the read loop moves, and the read loop cannot move until
// someone reads this stream. It is not a slow shutdown, it is a permanent one, and it takes
// every other call on the connection with it. Draining in the background breaks the cycle
// from the other side; the bounded context covers a server that has stopped answering at
// all, so the wait cannot outlive a termination grace period.
func (c *Client) watchStop(id uint64, frames <-chan []byte) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			go drain(frames)
			ctx, cancel := context.WithTimeout(context.Background(), watchStopWait)
			defer cancel()
			_, _, _ = c.callCtx(ctx, func(rid uint64) []byte { return putU64(req(rid, opWatchStop), id) }) //nolint:errcheck // best effort: see above
		})
	}
}

// WatchTable streams changes to the named table.
func (c *Client) WatchTable(ctx context.Context, table string, cursor []byte) (<-chan WatchEvent, func(), error) {
	id, frames, _, err := c.callStream(ctx, func(rid uint64) []byte {
		return putBytes(putStr(req(rid, opWatch), table), cursor)
	})
	if err != nil {
		return nil, nil, err
	}
	stop := c.watchStop(id, frames)
	events := make(chan WatchEvent, 64)
	go func() {
		defer close(events)
		for {
			select {
			case <-ctx.Done():
				stop() // tells the server to end the stream and drains it; see watchStop
				return
			case frame, ok := <-frames:
				if !ok {
					return
				}
				_, status, body, ok := respHeader(frame)
				if ok && status == stErr {
					// The server ended the watch (its table's access changed, say): the
					// stream carries nothing more, and the closed channel says so.
					stop()
					return
				}
				if !ok || status != stStream {
					continue
				}
				ev := WatchEvent{Kind: body.u8()}
				ev.Key = body.str()
				ev.AdText = body.str()
				ev.Cursor = append([]byte(nil), body.bytesRef()...)
				select {
				case events <- ev:
				case <-ctx.Done():
					stop()
					return
				}
			}
		}
	}()
	return events, stop, nil
}
