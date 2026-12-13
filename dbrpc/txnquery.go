package dbrpc

import (
	"context"
	"errors"
	"time"
)

// ErrTxnReadUnsupported is returned by the Tx read methods against a server too old to
// implement the transaction-scoped read opcodes (it rejects the request). A caller falls
// back to the connection-level Query/QueryKeys, which read the committed store and so do
// not see the transaction's own uncommitted writes.
var ErrTxnReadUnsupported = errors.New("dbrpc: server does not support transaction-scoped reads")

// Query returns the ads matching the constraint as this transaction sees them: the
// committed rows with the transaction's own uncommitted writes overlaid. Client.Query
// reads the committed store and cannot see them, which is the whole reason this exists --
// a caller that has staged writes and wants to read them back must come through here.
//
// Reads are snapshot-isolated: the committed rows are read at the transaction's own
// snapshot, so a concurrent commit is invisible for the transaction's lifetime.
//
// The transaction's table is implied (opBegin bound it), so unlike QueryTable there is no
// table argument. A limit <= 0 returns every match. Against a server without the opcode it
// returns ErrTxnReadUnsupported.
func (t *Tx) Query(ctx context.Context, constraint string, limit int) ([]string, error) {
	rows, err := t.c.streamCtx(ctx, func(id uint64) []byte {
		return putStr(putI32(putU64(req(id, opTxnQuery), t.id), int32(limit)), constraint)
	})
	return rows, txnReadErr(err)
}

// QueryStream is Query delivering each ad's text to yield as it arrives, rather than
// collecting the whole result. yield returns false to stop early.
func (t *Tx) QueryStream(ctx context.Context, constraint string, limit int, yield func(row string) bool) error {
	return txnReadErr(t.c.streamEach(ctx, func(id uint64) []byte {
		return putStr(putI32(putU64(req(id, opTxnQuery), t.id), int32(limit)), constraint)
	}, yield))
}

// KeysWhere returns the storage keys of the rows matching the constraint as this
// transaction sees them. It is what lets a caller address rows -- for a subsequent
// SetAttribute or DestroyClassAd in the same transaction -- including rows the
// transaction itself created, which Client.QueryKeysTable cannot see.
//
// Against a server without the opcode it returns ErrTxnReadUnsupported.
func (t *Tx) KeysWhere(ctx context.Context, constraint string) ([]string, error) {
	keys, err := t.c.streamCtx(ctx, func(id uint64) []byte {
		return putStr(putU64(req(id, opTxnQueryKeys), t.id), constraint)
	})
	return keys, txnReadErr(err)
}

// txnReadErr maps the server's rejection of an unknown opcode to ErrTxnReadUnsupported,
// so a caller can tell "this server is too old" from "this query was wrong" without
// matching on message text.
func txnReadErr(err error) error {
	if errors.Is(err, ErrBadRequest) {
		return ErrTxnReadUnsupported
	}
	return err
}

// streamTxnQuery is the server side of opTxnQuery: the transaction's own view of a
// constraint query, streamed like opQuery.
func (sc *serverConn) streamTxnQuery(ctx context.Context, reqID uint64, r *reader, includePrivate bool, write func([]byte), qlog func(QueryLog)) {
	start := time.Now()
	id := r.u64()
	limit := int(r.i32())
	constraint := r.str()
	if r.err != nil {
		write(respBad(reqID))
		return
	}
	if refusePrivateConstraint(reqID, constraint, includePrivate, write) {
		return
	}
	sc.withTxnStream(reqID, opTxnQuery, id, write, func(st *serverTxn) {
		// Logged like the connection-level query it mirrors, and under the transaction's
		// own table -- a scan is a scan whether or not a transaction's write buffer is
		// overlaid on it, and a writer that reads its staged rows back with an expensive
		// constraint is exactly as worth seeing as the same query outside one.
		n := 0
		if qlog != nil {
			defer func() {
				qlog(QueryLog{Op: "TxnQuery", Table: st.table, Constraint: constraint,
					Limit: limit, Rows: n, Duration: time.Since(start)})
			}()
		}
		if !scoped(ctx, reqID, st.table, &constraint, write) {
			return
		}
		seq, err := st.tx.Query(constraint)
		if err != nil {
			write(respErr(reqID, err.Error()))
			return
		}
		for ad := range seq {
			if cancelled(ctx) {
				return // client gone: stop the scan
			}
			write(putStr(respHead(reqID, stStream), adString(ad, includePrivate)))
			n++
			if limit > 0 && n >= limit {
				break
			}
		}
		write(respHead(reqID, stStreamEnd))
	})
}

// streamTxnQueryKeys is the server side of opTxnQueryKeys.
func (sc *serverConn) streamTxnQueryKeys(ctx context.Context, reqID uint64, r *reader, includePrivate bool, write func([]byte), qlog func(QueryLog)) {
	start := time.Now()
	id := r.u64()
	constraint := r.str()
	if r.err != nil {
		write(respBad(reqID))
		return
	}
	if refusePrivateConstraint(reqID, constraint, includePrivate, write) {
		return
	}
	sc.withTxnStream(reqID, opTxnQueryKeys, id, write, func(st *serverTxn) {
		n := 0
		if qlog != nil {
			defer func() {
				qlog(QueryLog{Op: "TxnQueryKeys", Table: st.table, Constraint: constraint,
					Rows: n, Duration: time.Since(start)})
			}()
		}
		if !scoped(ctx, reqID, st.table, &constraint, write) {
			return
		}
		seq, err := st.tx.KeysWhere(constraint)
		if err != nil {
			write(respErr(reqID, err.Error()))
			return
		}
		for key := range seq {
			if cancelled(ctx) {
				return
			}
			write(putStr(respHead(reqID, stStream), key))
			n++
		}
		write(respHead(reqID, stStreamEnd))
	})
}

// withTxnStream resolves a transaction id and runs a streaming read under its lock.
//
// It is withTxn's shape for a streamer: withTxn returns one response frame, while these
// ops write many. The lock is held for the whole stream because db.Txn is not safe for
// concurrent use -- a write op pipelined onto the same transaction mid-scan would race
// the scan's read of the write buffer.
func (sc *serverConn) withTxnStream(reqID uint64, o op, id uint64, write func([]byte), fn func(*serverTxn)) {
	st, ok := sc.loadTxn(id)
	if !ok {
		write(respErr(reqID, "no such transaction"))
		return
	}
	st.lastTouch.Store(nowNano())
	st.mu.Lock()
	defer st.mu.Unlock()
	if refused := sc.txnAccessRefusal(reqID, o, st); refused != nil {
		write(refused)
		return
	}
	fn(st)
}
