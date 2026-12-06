package dbrpc

// Cancelling a stream the client has stopped reading.
//
// A stream consumer that stops early -- a first-match search, a limit+1 truncation check, a
// caller whose context ended -- used to have no way to tell the server. The client drained the
// rest of the stream in the background, so the connection's read loop never blocked on a
// channel nobody read, and the server ran the query to its limit and shipped every frame into
// that drain. One row wanted from a read with limit 20000 cost the server 98 ms and 1,145 rows,
// and outlived the HTTP request that asked for it.
//
// opCancel names the stream by its request id. A server advertising FeatStreamCancel:
//
//   - registers each cancellable stream (cancellable, below) in the read loop, before it reads
//     the next frame, so a cancel sent right behind its request always finds it;
//   - on a cancel, ends the stream with one stStreamEnd and no error frame, drops every frame
//     the handler writes after that, and cancels the request's context so its loops stop at
//     their next check (reqWriter.cancelByClient);
//   - ignores a cancel for a request it does not know or that has already ended, and never
//     replies to one.
//
// The terminator is the writer's, not the handler's. Every streaming handler reads a cancelled
// context as the connection closing and returns without one, and patching dozens of handlers
// to tell the two apart would leave the next one written to get it wrong. The writer already
// sees every frame of the request under the connection's lock, so it is where "exactly one
// stStreamEnd" can be decided once: a cancel arriving after the handler's own terminator is
// too late and does nothing, and a terminator the handler writes after a cancel is dropped.
//
// The client side is abandon: at every place a consumer stops reading a stream before its end,
// it sends the cancel when the server advertises the feature, and keeps draining until the
// terminator arrives, which releases the pending entry. Against a server without the feature it
// only drains, as before.
//
// Watches are not covered: they have opWatchStop, which also unsubscribes. Nor are snapshot
// downloads and restore uploads, which keep their own end-of-stream handling.

// cancellable reports the streaming requests opCancel can end: every op whose reply is a
// stream terminated by stStreamEnd, except watches and snapshots (see above). A unary request
// is not cancellable, because its client reads one reply and a terminator is not one.
func (o op) cancellable() bool {
	switch o {
	case opQuery, opQueryAsOf, opQueryRaw, opQueryRawProj, opQueryRawProjSeq, opQueryRawProjRefs,
		opQueryRawProjRefsStats, opQueryRawWire, opQueryRawWireOpts, opQueryValues, opQueryKeys,
		opTopK, opTopKStats, opTopKRows, opMatchSorted, opMatchTables, opOrdered,
		opAggregate, opAggregateFiltered, opAggregateBucketed, opAggregateNamed, opAggregateTyped, opAggregateGroupExpr, opAggregateExpr,
		opArchiveQuery, opArchiveAggregate, opArchiveAggregateFiltered, opArchiveAggregateStats,
		opArchiveAggregateNamed, opArchiveAggregateTyped, opArchiveAggregateGroupExpr, opArchiveAggregateExpr,
		opJoin, opJoinWire, opJoinChain, opJoinChainWire, opJoinBand, opJoinBandWire, opJoinAgg,
		opTxnQuery, opTxnQueryKeys:
		return true
	}
	return false
}

// register records a stream so a cancel can find it. It reports false, registering nothing,
// for a request id already in flight: a client reusing one has two requests under the same
// name, and a cancel could not say which it meant.
func (sc *serverConn) register(rw *reqWriter) bool {
	sc.rmu.Lock()
	defer sc.rmu.Unlock()
	if _, dup := sc.reqs[rw.reqID]; dup {
		return false
	}
	sc.reqs[rw.reqID] = rw
	return true
}

// unregister forgets a stream once its handler has returned.
func (sc *serverConn) unregister(rw *reqWriter) {
	sc.rmu.Lock()
	defer sc.rmu.Unlock()
	if sc.reqs[rw.reqID] == rw {
		delete(sc.reqs, rw.reqID)
	}
}

// cancelTarget reads a cancel frame's body and returns the stream it names, or nil when there
// is none: a malformed body, an id never registered, or a stream whose handler has returned.
func (sc *serverConn) cancelTarget(body *reader) *reqWriter {
	target := body.u64()
	if body.err != nil {
		return nil
	}
	sc.rmu.Lock()
	defer sc.rmu.Unlock()
	return sc.reqs[target]
}

// abandon gives up on a stream the consumer stopped reading before its end. It returns at
// once; the rest happens in the background.
//
// The channel is drained until it closes, as it always was: the connection's read loop
// delivers every frame, and one parked on a channel nobody reads stalls every other call on
// the connection. When the server can cancel, it is also told to stop, so the drain ends at
// the server's next check rather than at the end of the query.
//
// p is the stream's pending entry; nil (a stream already reaped) only drains.
func (c *Client) abandon(p *pending, ch <-chan []byte) {
	drain(ch)
	if p == nil || !c.sendCancel {
		return
	}
	go c.cancelStream(p)
}

// cancelStream sends opCancel for a stream still in flight. A stream whose terminator has
// already arrived is not cancelled: its entry is gone, and the server would only ignore it.
//
// The frame is written under its own fresh request id, never registered, so whatever an older
// or confused server sends back under it is discarded by the read loop. A write that fails
// means the connection is failing, which the read loop reports to every call on it.
func (c *Client) cancelStream(p *pending) {
	c.mu.Lock()
	live := c.pending[p.id] == p
	c.mu.Unlock()
	if !live {
		return
	}
	id := c.nextReq.Add(1)
	_, _, _ = c.writeFrame(putU64(req(id, opCancel), p.id)) //nolint:errcheck // see above
}
