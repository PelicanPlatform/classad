package dbrpc

import (
	"context"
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
	// failed is set, under the connection's outMu, once a frame of this request could not be
	// written. Atomic so the request's trace can read it afterwards without the lock.
	failed atomic.Bool
}

func (rw *reqWriter) write(b []byte) { rw.sc.send(b, rw) }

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
	if rw != nil && rw.failed.Load() {
		return
	}
	if h := writeHook.Load(); h != nil {
		(*h)(b)
	}
	err := sc.conn.WriteMsg(b)
	if err == nil {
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
		werr := sc.conn.WriteMsg(respErr(reqID, msg))
		if werr == nil {
			werr = sc.conn.WriteMsg(respHead(reqID, stStreamEnd))
		}
		if werr == nil {
			return
		}
		err = werr
	}
	sc.s.logger().Debug("dbrpc: reply write failed; closing the connection",
		"req", reqID, "bytes", len(b), "peer", sc.opts.Peer, "err", err)
	_ = sc.conn.Close() //nolint:errcheck // closing is the report; the read loop ends on it
}
