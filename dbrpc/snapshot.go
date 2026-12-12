package dbrpc

import (
	"context"
	"fmt"
	"io"
	"os"
)

// Chunked snapshot / restore (ADMINISTRATOR or DAEMON; a snapshot of a table that is not
// encrypted is DAEMON-only). Snapshot streams out (stStream frames, like a query); restore
// streams in as chunk frames the server spools to a temp file and then restores from.
// Neither side ever holds the whole database in memory.

// snapChunk is the target payload of a streamed snapshot/restore chunk.
const snapChunk = 64 * 1024

// --- server: snapshot streams out ---

// streamSnapshot runs on a dispatch goroutine: it writes the backup as a sequence of
// stStream frames (through the request's writer, which serializes on the connection, so
// they are ordered) then a terminator.
//
// A snapshot carries every attribute, private ones included. It is sealed exactly when the
// table is encrypted (db.DB.EncryptionEnabled); otherwise those attributes travel in the
// clear, so only a peer entitled to them -- DAEMON -- may take it. An ADMINISTRATOR peer, which
// is not served private attributes, may take only a sealed one. The table is resolved first so
// the refusal can name the level this table needs; which tables exist is no secret from a peer
// that may read.
func (sc *serverConn) streamSnapshot(ctx context.Context, reqID uint64, r *reader, write func([]byte)) {
	auth := sc.opts.authz()
	table := r.str()
	d, ok := sc.s.tableOr(reqID, opSnapshot, table, write)
	if !ok {
		return
	}
	if !d.EncryptionEnabled() {
		if err := auth.require("snapshot", needDaemon); err != nil {
			write(respErr(reqID, err.Error()+" on a table that is not encrypted: "+
				"the snapshot carries private attributes in the clear"))
			return
		}
	} else if err := auth.authorize("snapshot"); err != nil {
		write(respErr(reqID, err.Error()))
		return
	}
	w := &chunkWriter{ctx: ctx, write: write, reqID: reqID}
	if err := d.Snapshot(w); err != nil {
		write(respErr(reqID, err.Error()))
		return
	}
	w.flush()
	write(respHead(reqID, stStreamEnd))
}

// chunkWriter batches db.Snapshot's writes into stStream frames of at most snapChunk bytes.
//
// AT MOST, not "about": a single Write larger than a chunk -- a large ad's encoding, handed over
// whole -- is cut into chunks rather than appended in one piece, which would build a frame as
// large as the Write and, past the transport's message limit, a frame that cannot be sent. The
// reader concatenates the chunks, so where they are cut does not matter.
type chunkWriter struct {
	ctx   context.Context
	write func([]byte)
	reqID uint64
	buf   []byte
}

func (w *chunkWriter) Write(p []byte) (int, error) {
	// The request's context ends when the connection does or when one of its frames could
	// not be sent (see send); either way nothing more of the snapshot can be delivered, so
	// stop the dump rather than serialize the rest of the table for nobody.
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	n := len(p)
	for len(p) > 0 {
		take := min(len(p), snapChunk-len(w.buf))
		w.buf = append(w.buf, p[:take]...)
		p = p[take:]
		if len(w.buf) >= snapChunk {
			w.emit()
		}
	}
	return n, nil
}

func (w *chunkWriter) emit() {
	// putBytes copies buf into the frame, so buf is safe to reset.
	w.write(putBytes(respHead(w.reqID, stStream), w.buf))
	w.buf = w.buf[:0]
}

func (w *chunkWriter) flush() {
	if len(w.buf) > 0 {
		w.emit()
	}
}

// --- server: restore streams in, spooled to a temp file ---

// restoreUpload is a restore in progress on a connection: chunks are appended to a temp
// file, which is restored from at opRestoreEnd. Touched only by the read-loop goroutine.
type restoreUpload struct {
	reqID uint64
	table string
	f     *os.File
	path  string
	err   error // sticky spool error
}

// handleRestore processes a restore-upload frame inline in the read loop (preserving
// chunk order). At most one restore is active per connection.
func (sc *serverConn) handleRestore(reqID uint64, o op, r *reader) {
	switch o {
	case opRestore:
		sc.restoreStart(reqID, r)
	case opRestoreChunk:
		sc.restoreChunk(reqID, r)
	case opRestoreEnd:
		sc.restoreEnd(reqID)
	}
}

func (sc *serverConn) restoreStart(reqID uint64, r *reader) {
	sc.abortRestore() // discard any half-finished prior upload
	if err := sc.opts.authz().authorize("restore"); err != nil {
		sc.write(respErr(reqID, err.Error()))
		return
	}
	if sc.opts.ReadOnly {
		sc.write(respErr(reqID, "read-only connection: restore not permitted"))
		return
	}
	table := r.str()
	if r.err != nil {
		sc.write(respBad(reqID))
		return
	}
	if sc.opts.Virtual != nil {
		if _, v := virtualName(sc.opts.Virtual.Names(), table); v {
			sc.write(respTableReadOnly(reqID, table, "Restore"))
			return
		}
	}
	if _, ok := sc.s.cat.Table(table); !ok {
		sc.write(respErr(reqID, "no such table: "+table))
		return
	}
	if !sc.tableWritable(table) {
		sc.write(respTableReadOnly(reqID, table, "Restore"))
		return
	}
	f, err := os.CreateTemp("", "htcondordb-restore-*.cadb")
	if err != nil {
		sc.write(respErr(reqID, "restore spool: "+err.Error()))
		return
	}
	sc.restore = &restoreUpload{reqID: reqID, table: table, f: f, path: f.Name()}
	// No reply until opRestoreEnd.
}

func (sc *serverConn) restoreChunk(reqID uint64, r *reader) {
	ru := sc.restore
	if ru == nil || ru.reqID != reqID {
		return // stray chunk (rejected start, or wrong id): ignore
	}
	chunk := r.bytesRef()
	if r.err != nil {
		ru.err = fmt.Errorf("malformed restore chunk")
		return
	}
	if ru.err == nil {
		if _, err := ru.f.Write(chunk); err != nil {
			ru.err = err
		}
	}
}

func (sc *serverConn) restoreEnd(reqID uint64) {
	ru := sc.restore
	if ru == nil || ru.reqID != reqID {
		sc.write(respErr(reqID, "no restore in progress"))
		return
	}
	sc.restore = nil
	defer os.Remove(ru.path)
	if cerr := ru.f.Close(); cerr != nil && ru.err == nil {
		ru.err = cerr
	}
	if ru.err != nil {
		sc.write(respErr(reqID, "restore spool: "+ru.err.Error()))
		return
	}
	d, ok := sc.s.cat.Table(ru.table)
	if !ok {
		sc.write(respErr(reqID, "no such table: "+ru.table))
		return
	}
	// Re-checked: TableWritable may have stopped admitting the table during the upload.
	if !sc.tableWritable(ru.table) {
		sc.write(respTableReadOnly(reqID, ru.table, "Restore"))
		return
	}
	f, err := os.Open(ru.path)
	if err != nil {
		sc.write(respErr(reqID, err.Error()))
		return
	}
	defer f.Close()
	if err := d.Restore(f); err != nil {
		sc.write(respErr(reqID, err.Error()))
		return
	}
	sc.write(resp(reqID, stOK))
}

// abortRestore discards an in-progress upload (connection closed, or a new one started).
func (sc *serverConn) abortRestore() {
	if sc.restore != nil {
		_ = sc.restore.f.Close()
		_ = os.Remove(sc.restore.path)
		sc.restore = nil
	}
}

// --- client ---

// SnapshotTable streams a consistent backup of the named table to w. It requires
// ADMINISTRATOR or DAEMON authorization; a snapshot carries every attribute, including
// private ones, so a table that is not encrypted (whose snapshot is not sealed) requires
// DAEMON. The server streams it in chunks, so neither side buffers the whole database.
func (c *Client) SnapshotTable(ctx context.Context, table string, w io.Writer) error {
	_, ch, strm, err := c.callStream(ctx, func(id uint64) []byte {
		return putStr(req(id, opSnapshot), table)
	})
	if err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			drain(ch)
			return ctx.Err()
		case frame, ok := <-ch:
			if !ok {
				return c.streamEnd(strm)
			}
			_, status, body, ok := respHeader(frame)
			if !ok {
				drain(ch)
				return errShort
			}
			switch status {
			case stStream:
				if _, err := w.Write(body.bytesRef()); err != nil {
					drain(ch) // let the read loop finish delivering so the channel closes
					return err
				}
			case stErr:
				return statusErr(status, body)
			}
		}
	}
}

// RestoreTable replaces the named table with the snapshot read from r. It requires
// ADMINISTRATOR or DAEMON authorization and is destructive: the server spools the upload
// and restores under the DB-wide lock. The upload streams in chunks, so the client does not
// buffer the whole snapshot.
func (c *Client) RestoreTable(ctx context.Context, table string, r io.Reader) error {
	id := c.nextReq.Add(1)
	ch, err := c.sendID(ctx, id, func(reqID uint64) []byte {
		return putStr(req(reqID, opRestore), table)
	}, false)
	if err != nil {
		return err
	}
	buf := make([]byte, snapChunk)
	for {
		if err := ctx.Err(); err != nil {
			c.cancelPending(id)
			return err
		}
		n, rerr := r.Read(buf)
		if n > 0 {
			if _, _, werr := c.writeFrame(putBytes(req(id, opRestoreChunk), buf[:n])); werr != nil {
				return werr
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return rerr
		}
	}
	if _, _, werr := c.writeFrame(req(id, opRestoreEnd)); werr != nil {
		return werr
	}
	select {
	case <-ctx.Done():
		c.cancelPending(id)
		return ctx.Err()
	case frame, ok := <-ch:
		if !ok {
			return c.closeErr
		}
		_, status, body, ok := respHeader(frame)
		if !ok {
			return errShort
		}
		if status != stOK {
			return statusErr(status, body)
		}
		return nil
	}
}

// Snapshot / Restore operate on the default table.
func (c *Client) Snapshot(ctx context.Context, w io.Writer) error {
	return c.SnapshotTable(ctx, DefaultTable, w)
}
func (c *Client) Restore(ctx context.Context, r io.Reader) error {
	return c.RestoreTable(ctx, DefaultTable, r)
}

// drain discards any remaining frames until the stream channel closes, so the client's
// read loop is never blocked writing to a channel no one is reading.
func drain(ch <-chan []byte) {
	go func() {
		for range ch {
		}
	}()
}
