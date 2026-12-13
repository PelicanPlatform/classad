package dbrpc

import (
	"errors"
	"fmt"
	"strings"

	"github.com/PelicanPlatform/classad/db"
)

// The error taxonomy a caller needs to drive reconnection policy. A dbrpc call
// fails in one of a few distinct ways, and the right response differs for each:
//
//   - *db.ConflictError (from Commit): an optimistic write-write conflict. The
//     connection is healthy; retry the transaction on the SAME connection.
//   - ErrConnClosed: the transport failed or the Client was closed. Every in-flight
//     and future call fails with it (wrapping the underlying cause). Redial, and --
//     if the unit of work is idempotent -- replay it on the fresh connection.
//   - *ServerError: the server rejected the request (bad constraint, unknown table,
//     malformed op). Deterministic; a replay fails identically, so surface it.
//   - ErrTableReadOnly (a *ServerError): the table belongs to another writer on the
//     server, so this connection may read it but not modify it. Deterministic; do not
//     retry.
//   - ErrTableNotReadable (a *ServerError): this connection may not read the table
//     (ServeOptions.TableAccess). Deterministic; do not retry.
//   - ErrSystemKey (a *ServerError): a write named a system key (db.SystemKey), which only
//     the server writes (CommitIdempotent's marker among them). Deterministic; do not retry.
//   - ErrInternal (a *ServerError): serving the request panicked -- a server bug. The
//     server failed only that request and keeps serving; a replay most likely fails
//     the same way, so surface it.
//   - ErrTooDeep (a *ServerError): a write was refused because a value nests too deeply
//     to store. Permanent: nothing of the write was applied and replaying it is refused
//     identically, so drop the value (or the ad) and carry on. Never retry it.
//   - db.ErrNoSuchAggregate (a *ServerError): the request named a user-defined aggregate
//     the SERVER has no registration for. Registering it in the client's own process does
//     not help -- the reduction runs where the data is. Deterministic; surface it rather
//     than retry, and do not read it as the aggregate being unsupported by the protocol,
//     which is ErrNamedAggregateUnsupported and a different fix.
//   - ErrFrameTooLarge: one frame of the request or of its reply was larger than the
//     transport carries, so the request failed instead of answering short. The connection
//     is healthy. Deterministic for the same data; narrow the request (fewer attributes, a
//     smaller value) rather than retry it.
//   - ErrStreamIncomplete: a streamed reply did not arrive whole -- the server stopped it
//     before its last frame (closing, or its handler ended early), or the client received
//     fewer frames than the server counted into the terminator. The rows already yielded are
//     a prefix of the answer, not the answer. Transient: replay an idempotent read, on a
//     fresh connection if the connection has also failed.
//   - context.Canceled / context.DeadlineExceeded: the caller's context ended while
//     waiting. Surface it; do not retry against the caller's wishes.
//
// Callers classify with errors.Is / errors.As rather than matching message text.

// ErrConnClosed reports that the dbrpc connection is no longer usable. The error a
// call returns wraps both it and the underlying transport cause, so
// errors.Is(err, ErrConnClosed) identifies the class while errors.Is and errors.As
// also reach the specific I/O error.
var ErrConnClosed = errors.New("dbrpc: connection closed")

// ErrStreamIncomplete reports a streamed reply that ended short of its answer: the server
// ended the stream with an error saying it stopped before its last frame, or the stream's
// terminator counted more frames than arrived. Either way the rows a caller has seen are not
// the whole result and must not be presented as one.
var ErrStreamIncomplete = errors.New("dbrpc: stream ended before its last frame")

// ErrServerClosed is returned by ServeConn/ServeConnOpts when the Server has been closed:
// either the connection was handed to a server that was already closing, or a frame
// arrived on it after Close began. The server takes no new work once Close starts, so the
// requests it waits for cannot grow while it waits. Not retryable on this Server.
var ErrServerClosed = errors.New("dbrpc: server closed")

// ServerError is a logical error the server returned for a request (wire status
// stErr): a bad constraint, an unknown table, a malformed op. It is deterministic
// -- replaying the request fails the same way -- so callers should surface it
// rather than retry.
type ServerError struct{ Msg string }

func (e *ServerError) Error() string { return "dbrpc: " + e.Msg }

// Is matches the prefix-tagged refusals -- a per-table write refusal and an
// op-does-not-serve-an-archive refusal -- so errors.Is tells each apart from other server
// errors while errors.As still yields the *ServerError.
func (e *ServerError) Is(target error) bool {
	switch target {
	case ErrTableReadOnly:
		return strings.HasPrefix(e.Msg, readOnlyTablePrefix)
	case ErrActingUserRefused:
		return isActingRefusedMsg(e.Msg)
	case ErrRowPolicy:
		return isRowPolicyMsg(e.Msg)
	case ErrTableNotReadable:
		return strings.HasPrefix(e.Msg, notReadableTablePrefix)
	case ErrArchiveTable:
		return strings.HasPrefix(e.Msg, archiveTablePrefix)
	case ErrCursorExpired:
		return strings.HasPrefix(e.Msg, cursorExpiredPrefix)
	case ErrSystemKey:
		return strings.HasPrefix(e.Msg, systemKeyPrefix)
	case ErrWireWritesUnsupported:
		return strings.HasPrefix(e.Msg, wireWritesRefusedPrefix)
	case ErrInternal:
		return strings.HasPrefix(e.Msg, internalErrorPrefix)
	case ErrTooDeep:
		return strings.HasPrefix(e.Msg, tooDeepPrefix)
	case ErrFrameTooLarge:
		return strings.HasPrefix(e.Msg, frameTooLargePrefix)
	case ErrStreamIncomplete:
		return strings.HasPrefix(e.Msg, streamIncompletePrefix)
	case db.ErrNoSuchAggregate:
		return strings.HasPrefix(e.Msg, noSuchAggregatePrefix)
	}
	return false
}

// ErrFrameTooLarge reports a frame larger than the transport will carry. A MsgConn returns an
// error wrapping it from WriteMsg when it refused a frame for its size WITHOUT writing any of
// it, so the connection is still usable; cedarConn does, for a message over maxCedarMessage
// (sixteen CEDAR frames). The server answers such a refusal of one of its reply frames by failing that
// one request, and the client sees it as a *ServerError that matches ErrFrameTooLarge. A
// client's own request frame refused the same way comes back from the call wrapping it.
//
// A transport that cannot make that promise -- one that may have written part of the frame --
// must not wrap it: the server closes the connection on any other write failure, because the
// framing after a partial write cannot be trusted.
var ErrFrameTooLarge = errors.New("dbrpc: frame exceeds the transport's message limit")

// frameTooLargePrefix opens the message of a reply-frame refusal, which the client maps to
// ErrFrameTooLarge.
const frameTooLargePrefix = "frame too large: "

// ErrTooDeep is db.ErrTooDeep, the same error value, as the client sees it: the server refused a
// write because a value in it nests deeper than the store can read back. It arrives as a
// *ServerError -- from NewClassAd and SetAttribute when the write is buffered, from Commit for a
// write only Commit could judge, and from ArchiveAppend -- and in an AdReject's Cause for a batch.
// Nothing of the refused write was applied, and replaying it fails the same way: drop it and move
// on. A caller tailing a log must not rewind or retry on it.
var ErrTooDeep = db.ErrTooDeep

// tooDeepPrefix opens the message of a too-deep refusal, which the client maps to ErrTooDeep.
const tooDeepPrefix = "too deep: "

// refusalMsg is the message a write's error carries to the client: tagged with tooDeepPrefix when
// it is a too-deep refusal (the client cannot unwrap a message, only read its prefix).
func refusalMsg(err error) string {
	if errors.Is(err, ErrTooDeep) {
		return tooDeepPrefix + err.Error()
	}
	return err.Error()
}

// ErrTableReadOnly reports that the server refused to modify a table this connection may
// only read (ServeOptions.TableWritable) -- typically one an in-process writer owns, such
// as a mirror of another store. It arrives as a *ServerError and, like every ServerError,
// is deterministic: replaying the write fails the same way, so surface it, never retry.
var ErrTableReadOnly = errors.New("dbrpc: table is read-only")

// ErrTableNotReadable reports that the server refused to read a table this connection holds
// no Select on (ServeOptions.TableAccess). It arrives as a *ServerError; a client that predates
// it sees that *ServerError, which is likewise deterministic: replaying the read fails the same
// way, so surface it, never retry.
var ErrTableNotReadable = errors.New("dbrpc: table is not readable")

// ErrArchiveTable reports that the named table exists and is an append-only archive, and
// that the op the caller used does not serve one. It arrives as a *ServerError whose
// message names what to use instead, or why nothing applies. Deterministic: the call fails
// the same way on replay, so surface it rather than retry -- and do not read it as the
// table being absent, which is what "no such table" means and this does not.
var ErrArchiveTable = errors.New("dbrpc: table is an append-only archive")

// ErrCursorExpired reports that a paginated read's cursor names a snapshot the server has
// since reclaimed versions of -- its lease ran out before the listing finished, or the
// server restarted -- so the rest of that listing cannot be read. It arrives as a
// *ServerError before any row of the page. Replaying the same cursor fails the same way:
// restart the listing from the zero cursor, and surface the restart to whoever holds the
// page token rather than presenting the rows so far as the whole list.
var ErrCursorExpired = errors.New("dbrpc: pagination cursor expired")

// ErrSystemKey reports that the server refused a write naming a system key (db.SystemKey,
// a key beginning with a NUL byte). That keyspace holds the store's own bookkeeping records,
// which the server writes on a client's behalf -- CommitIdempotent's marker is one, written by
// the server inside the client's commit -- and a client may not name such a key in a write of
// its own. It arrives as a *ServerError, from NewClassAd, DestroyClassAd,
// SetAttribute and DeleteAttribute, and in an AdReject's Cause for a batch. Deterministic:
// replaying the write fails the same way.
var ErrSystemKey = errors.New("dbrpc: clients may not write system keys")

// systemKeyPrefix opens the message of a system-key refusal, which the client maps to
// ErrSystemKey.
const systemKeyPrefix = "system key: "

// systemKeyRefusal is the refusal message for a client write naming key, or "" when key is
// an ordinary key.
func systemKeyRefusal(op, key string) string {
	if !db.IsSystemKey(key) {
		return ""
	}
	return fmt.Sprintf("%s%s %q: clients may not write system keys", systemKeyPrefix, op, key)
}

// cursorExpiredPrefix opens the message of a cursor-expired refusal, which the client maps to
// ErrCursorExpired.
const cursorExpiredPrefix = "cursor expired: "
