package dbrpc

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync/atomic"
)

// Writing a reply frame, and what happens when one cannot be written.
//
// A reply that loses a frame must not end cleanly. Every streamed reply ends with stStreamEnd,
// and a client reads that terminator as "this is the whole answer"; a frame dropped on the way
// leaves a reply that is short and says it is complete. That is how a value read that packed a
// batch over the transport's message limit returned 64,316 of 76,604 rows with no error: CEDAR
// refused the frame, the write's error was discarded, and the stream went on to its terminator.
//
// So a failed write is never ignored. It takes one of two exits, chosen by what the failure
// says about the connection:
//
//   - The transport REFUSED the frame for its size (an error wrapping ErrFrameTooLarge). Nothing
//     was written and the connection is intact, so only this request has a problem: it gets an
//     error frame and a terminator, the error tagged so the client maps it to ErrFrameTooLarge,
//     and every later frame of the request is dropped -- its own terminator included -- so the
//     client sees exactly one answer for it, the error. The request's context is cancelled, so
//     its loops stop at their next check. Every other request on the connection carries on.
//
//   - Anything else. The connection is dead, or a frame went out partly and the framing after
//     it cannot be trusted. The connection is closed, which ends the read loop and shows the
//     peer a dropped connection, and a client fails every call still in flight on it with
//     ErrConnClosed. A dead connection's write fails again here and the close is harmless.
//
// Why here and not in the handlers: there are dozens of streaming handlers, each written against
// a write that returns nothing, and every one of them would have to check, stop and report --
// and the next one written would forget. The connection writer sees every frame, so it is the
// one place where "this request lost a frame" can be made to fail the request whatever the
// handler does next. What it needs is to know which request a frame belongs to and to remember
// that request failed; a dispatched request's writer (reqWriter) carries both, and the state
// lives exactly as long as the request.
//
// The suppression check, the write, and the marking all happen under the connection's write
// lock. A request whose frames come from more than one goroutine therefore cannot slip a frame
// out between another of its frames failing and the request being marked failed.

// reqWriter is the writer a dispatched request's frames go through.
type reqWriter struct {
	sc     *serverConn
	reqID  uint64
	cancel context.CancelFunc
	// stream marks a request whose reply is a stream ended by stStreamEnd (op.cancellable).
	// Its terminator carries the count of frames written before it (see endFrame), and a
	// handler that returns without one is ended by finish.
	stream bool
	// failed is set, under the connection's outMu, once a frame of this request could not be
	// written. Atomic so the request's trace can read it afterwards without the lock.
	failed atomic.Bool

	// The rest is guarded by the connection's outMu.
	//
	// ended is set once a stStreamEnd for this request has been written, by anyone: after it,
	// the request has answered and a cancel has nothing to end. cancelled is set when a
	// client's cancel took effect (see cancelByClient); every frame the request writes after
	// it is dropped, because the cancel already wrote the request's one terminator.
	ended     bool
	cancelled bool
	// What reached the transport for this request, for its trace: frames and bytes written,
	// the first error status among them (0 for none), and the frames dropped instead of
	// written -- after a cancel, or after the request lost a frame.
	frames   int
	bytes    int64
	firstErr int32
	dropped  int
}

func (rw *reqWriter) write(b []byte) { rw.sc.send(b, rw) }

// respHeadLen is the size of a response header with no payload: [reqID u64][status i32].
const respHeadLen = 12

// endFrame is the terminator b as it goes on the wire for this request. A stream's terminator
// carries the number of frames the request wrote before it, so the client can tell a stream
// that lost a frame on the way from one that is complete (see Client.readLoop); anything else
// is returned unchanged. A client that predates the count reads only the header and ignores it.
// Called under outMu.
func (rw *reqWriter) endFrame(b []byte) []byte {
	if rw == nil || !rw.stream || len(b) != respHeadLen || frameStatus(b) != stStreamEnd {
		return b
	}
	return binary.LittleEndian.AppendUint32(append(make([]byte, 0, respHeadLen+4), b...), uint32(rw.frames))
}

// streamIncompletePrefix opens the message of the error finish sends; the client maps it to
// ErrStreamIncomplete.
const streamIncompletePrefix = "stream incomplete: "

// finish ends a stream whose handler has returned without writing its terminator. Without it
// the client either waits for a terminator that never comes or, once the connection goes,
// sees a dropped connection instead of an answer. A handler returns that way when its context
// was cancelled -- the server closing, the connection going -- or after writing an error frame
// and nothing else, which leaves the client's stream entry registered for good.
//
// A request that already reported an error gets only the terminator. One that did not gets an
// error first: its handler stopped before its answer was complete, and a bare terminator would
// pass the rows it did send as the whole answer.
func (rw *reqWriter) finish(ctx context.Context) {
	sc := rw.sc
	sc.outMu.Lock()
	done := rw.ended || rw.cancelled || rw.failed.Load()
	errored := rw.firstErr != 0
	sc.outMu.Unlock()
	if done {
		return
	}
	if !errored {
		why := "the server ended the stream before its last frame"
		if ctx.Err() != nil {
			why = "the server stopped the stream before its last frame (shutting down or closing the connection)"
		}
		sc.send(respErr(rw.reqID, streamIncompletePrefix+why), rw)
	}
	sc.send(respHead(rw.reqID, stStreamEnd), rw)
}

// wrote records a frame of this request that reached the transport. Called under outMu.
func (rw *reqWriter) wrote(b []byte) {
	rw.frames++
	rw.bytes += int64(len(b))
	switch st := frameStatus(b); {
	case st == stStreamEnd:
		rw.ended = true
	case st < 0 && rw.firstErr == 0:
		rw.firstErr = st
	}
}

// writeStats is what the request put on the wire, read once its handler has returned.
type writeStats struct {
	frames    int
	bytes     int64
	firstErr  int32
	dropped   int
	cancelled bool
}

func (rw *reqWriter) stats() writeStats {
	rw.sc.outMu.Lock()
	defer rw.sc.outMu.Unlock()
	return writeStats{frames: rw.frames, bytes: rw.bytes, firstErr: rw.firstErr, dropped: rw.dropped, cancelled: rw.cancelled}
}

// send writes one reply frame. rw is the request it belongs to, or nil for a frame written
// outside a dispatched request -- a refusal from the read loop, an inline restore reply -- each
// a single frame with nothing after it to suppress, but still failed visibly when refused.
func (sc *serverConn) send(b []byte, rw *reqWriter) {
	var cancel context.CancelFunc
	// Registered before the unlock below, so it runs after it: cancelling wakes the request's
	// watchers, and none of that needs the write lock held.
	defer func() {
		if cancel != nil {
			cancel()
		}
	}()
	sc.outMu.Lock()
	// Deferred so a panic in the transport cannot leave the lock held: containPanic writes the
	// request's error through this same path, and every other request on the connection needs
	// it too.
	defer sc.outMu.Unlock()
	if rw != nil && (rw.failed.Load() || rw.cancelled) {
		rw.dropped++
		return
	}
	b = rw.endFrame(b)
	if h := writeHook.Load(); h != nil {
		(*h)(b)
	}
	err := sc.conn.WriteMsg(b)
	if err == nil {
		if rw != nil {
			rw.wrote(b)
		}
		return
	}
	reqID, ok := frameReqID(b)
	if rw != nil {
		reqID, ok = rw.reqID, true
		rw.failed.Store(true)
		cancel = rw.cancel
	}
	if ok && errors.Is(err, ErrFrameTooLarge) {
		sc.s.logger().Warn("dbrpc: reply frame refused by the transport; failing the request",
			"req", reqID, "bytes", len(b), "peer", sc.opts.Peer, "err", err)
		msg := fmt.Sprintf("%sa %d-byte reply frame was refused by the transport (%v); the request failed rather than answer without it",
			frameTooLargePrefix, len(b), err)
		ef := respErr(reqID, msg)
		werr := sc.conn.WriteMsg(ef)
		var end []byte
		if werr == nil {
			if rw != nil {
				rw.wrote(ef)
			}
			end = rw.endFrame(respHead(reqID, stStreamEnd))
			werr = sc.conn.WriteMsg(end)
		}
		if werr == nil {
			if rw != nil {
				rw.wrote(end)
			}
			return
		}
		err = werr
	}
	sc.s.logger().Debug("dbrpc: reply write failed; closing the connection",
		"req", reqID, "bytes", len(b), "peer", sc.opts.Peer, "err", err)
	_ = sc.conn.Close() //nolint:errcheck // closing is the report; the read loop ends on it
}

// cancelByClient ends a request whose client sent opCancel for it: it writes the request's
// stStreamEnd, marks the request so every frame it writes afterwards is dropped, and cancels
// its context so its work stops at the next check.
//
// The terminator comes from here, not from the handler, because a handler that sees its
// context cancelled returns without one -- that is how every streaming handler reads a
// connection closing, and there are dozens of them. Writing it here, before any handler could
// notice, means a cancelled stream ends the same way whichever handler was running and however
// long it takes to stop: the client's pending entry is released at once, and the frames the
// handler is still producing are dropped rather than written after its end.
//
// Exactly one terminator, decided under outMu. A request whose stStreamEnd has already been
// written answered before the cancel arrived, so the cancel is too late and does nothing; a
// request that lost a frame has already been given its error and terminator by send. Once the
// cancel has written its own, cancelled makes send drop the handler's.
//
// No error frame: the client asked for this, and it is no longer reading.
func (rw *reqWriter) cancelByClient() {
	sc := rw.sc
	var took bool
	defer func() {
		if took {
			rw.cancel()
		}
	}()
	sc.outMu.Lock()
	defer sc.outMu.Unlock()
	if rw.failed.Load() || rw.ended || rw.cancelled {
		return
	}
	rw.cancelled, took = true, true
	end := rw.endFrame(respHead(rw.reqID, stStreamEnd))
	if h := writeHook.Load(); h != nil {
		(*h)(end)
	}
	// Not counted in the request's frames: those are what it sent before the cancel took effect.
	if err := sc.conn.WriteMsg(end); err != nil {
		sc.s.logger().Debug("dbrpc: cancel's end frame failed; closing the connection",
			"req", rw.reqID, "peer", sc.opts.Peer, "err", err)
		_ = sc.conn.Close() //nolint:errcheck // closing is the report; the read loop ends on it
		return
	}
	rw.ended = true
}
