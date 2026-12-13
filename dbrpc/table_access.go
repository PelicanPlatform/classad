package dbrpc

import (
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strconv"
	"strings"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/db"
)

// Per-table privileges: ServeOptions.TableAccess and ServeOptions.Virtual.
//
// TableAccess narrows what a connection may do on each table, on top of everything else that
// decides it (ReadOnly, TableWritable, the authorization levels). It never widens: a write
// still needs a connection that is not ReadOnly, an admin action still needs its level. The
// one thing it can grant beyond IncludePrivate is DECRYPT -- private attributes served on that
// table alone.
//
// Every request is classified by the opcode inventory below: the tables it reads
// (tableReadTargets), the table it modifies (tableModifyTarget), the two ops whose handlers
// check for themselves (gatedInHandler), or none (namesNoTable). TestTableAccessInventory fails
// when an opcode is in none of them, so a new opcode cannot reach a table ungated.

// TableAccess is one connection's decision for one table.
type TableAccess struct {
	Select  bool // read opcodes on the table
	Insert  bool // a key that does not exist is written; ArchiveAppend; INSERT ... SELECT / InsertRows rows
	Update  bool // an existing key is replaced or changed (NewClassAd over an existing key, SetAttribute, DeleteAttribute)
	Delete  bool // DestroyClassAd, DeleteWhere
	Decrypt bool // private attributes visible on this table although ServeOptions.IncludePrivate is false
	// Version changes whenever the decision for this table may have changed. A watch records it
	// when it opens and ends when it differs.
	Version uint64
	// Rows, when non-nil, holds this connection to row-level security on the table: the
	// policies that apply to it, bound to its identity (see RowSecurity). Nil reads and writes
	// every row its privileges allow.
	Rows *RowSecurity
}

// VirtualTables serves read-only catalog tables computed on each read.
type VirtualTables interface {
	// Names lists the virtual tables this connection may see (they appear in ListTables).
	Names() []string
	// Rows returns the current rows of the named table keyed by row key, and ok=false when name is
	// not a virtual table for this connection. Called once per read request naming it.
	Rows(name string) (rows map[string]*classad.ClassAd, ok bool)
}

// notReadableTablePrefix opens the message of every per-table read refusal. The client maps it
// to ErrTableNotReadable. It is an stErr, so a client that predates that error still sees a
// deterministic *ServerError.
const notReadableTablePrefix = "not readable table "

func notReadableMsg(table, what string) string {
	return notReadableTablePrefix + strconv.Quote(table) + ": " + what + " not permitted"
}

func respTableNotReadable(reqID uint64, table, what string) []byte {
	return respErr(reqID, notReadableMsg(table, what))
}

// accessChangedMsg ends a watch, or refuses a read through a transaction, after the table's
// TableAccess decision changed under it. The client re-opens under the new decision.
func accessChangedMsg(table string) string {
	return "access to table " + strconv.Quote(table) + " changed"
}

// readAccess decides a read of tables, none of them virtual, under opts: refused names the
// first table opts may not read ("" when it may read them all), and priv says whether private
// attributes are served -- IncludePrivate, or DECRYPT on every table read.
//
// The one implementation of both rules: the framed gate and LocalSession call it.
func readAccess(opts *ServeOptions, tables []string) (priv bool, refused string) {
	if opts.TableAccess == nil {
		return opts.IncludePrivate, ""
	}
	decrypt := len(tables) > 0 // reading no table decrypts nothing
	for _, t := range tables {
		a := opts.TableAccess(t)
		if !a.Select {
			return false, t
		}
		decrypt = decrypt && a.Decrypt
	}
	return opts.IncludePrivate || decrypt, ""
}

// withViewBases returns tables with the base table of each view among them added, so a read
// through a view is decided against the table it reads as well as against the view, as a
// PostgreSQL view declared security_invoker is. A view's base is always a table, so one level is
// all there is. tables itself is not modified.
func withViewBases(cat Catalog, tables []string) []string {
	vo, ok := cat.(viewOwner)
	if !ok {
		return tables
	}
	out := tables
	for _, t := range tables {
		v, ok := vo.View(t)
		if !ok {
			continue
		}
		base := v.Spec().BaseTable
		if base == "" || slices.Contains(out, base) {
			continue
		}
		if len(out) == len(tables) {
			out = slices.Clone(tables)
		}
		out = append(out, base)
	}
	return out
}

// decryptOn reports whether opts serves private attributes of table.
func decryptOn(opts *ServeOptions, table string) bool {
	return opts.IncludePrivate || (opts.TableAccess != nil && opts.TableAccess(table).Decrypt)
}

// virtualName reports whether name is one of names, matched case-insensitively, and returns
// the spelling names gives it.
func virtualName(names []string, name string) (string, bool) {
	for _, n := range names {
		if strings.EqualFold(n, name) {
			return n, true
		}
	}
	return "", false
}

// --- the opcode inventory ---

// tableReadTargets names the tables request o reads, peeking at body without consuming it.
// reads says whether o is an op that reads a table at all; ok=false with reads means the frame
// is too short to name them or names no transaction of this connection's. The gate refuses that
// request rather than letting a read through with nothing decided about it.
//
// This switch is the inventory of table reads; a new opcode that reads a table must be added
// here (TestTableAccessInventory).
func (sc *serverConn) tableReadTargets(o op, body *reader) (tables []string, reads, ok bool) {
	r := *body
	switch o {
	case opQuery, opQueryAsOf, opQueryRaw, opQueryRawProj, opQueryRawProjSeq, opQueryRawProjRefs,
		opQueryRawProjRefsStats, opQueryRawWire, opQueryRawWireOpts, opQueryValues, opQueryKeys,
		opTopK, opTopKStats, opTopKRows, opMatchSorted, opOrdered,
		opAggregate, opAggregateFiltered, opAggregateBucketed, opAggregateNamed, opAggregateTyped,
		opAggregateGroupExpr, opAggregateExpr,
		opArchiveQuery, opArchiveAggregate, opArchiveAggregateFiltered, opArchiveAggregateStats,
		opArchiveAggregateNamed, opArchiveAggregateTyped, opArchiveAggregateGroupExpr, opArchiveAggregateExpr,
		opWatch, opWatchWire, opWatchHead, opSnapshot,
		opDiag, opExplain, opAttrTypes, opPrimaryKey:
		t := r.str()
		return []string{t}, true, r.err == nil
	case opMatchTables:
		req, res := r.str(), r.str()
		return []string{req, res}, true, r.err == nil
	case opMatchExplain:
		req := r.str()
		_ = r.str() // the selector
		res := r.str()
		return []string{req, res}, true, r.err == nil
	case opInsertSelect, opInsertSelectExpr, opInsertRows:
		// The SOURCE is read; the target is a write (tableModifyTarget).
		_ = r.str()
		src := r.str()
		return []string{src}, true, r.err == nil
	case opDeleteWhere:
		// A constraint is evaluated over the rows, and how many it removed is an answer about
		// them, so DeleteWhere with one needs SELECT, as a PostgreSQL DELETE whose WHERE reads
		// the table does. With none (the literal true) it reads nothing and needs only DELETE.
		t, c := r.str(), r.str()
		if r.err != nil {
			return nil, true, false
		}
		if unconstrained(c) {
			return nil, false, true
		}
		return []string{t}, true, true
	case opCreateView:
		// A view is a standing read of its base table: creating one needs SELECT there, as
		// reading through it does (withViewBases). The view's own name is a definition
		// (tableModifyTarget).
		_ = r.str()
		specJSON := r.bytesRef()
		var spec db.ViewSpec
		if r.err != nil || json.Unmarshal(specJSON, &spec) != nil || spec.BaseTable == "" {
			return nil, true, false
		}
		return []string{spec.BaseTable}, true, true
	case opLookupAd, opLookupAttr, opTxnQuery, opTxnQueryKeys:
		// A transaction is bound to one table, and these read it.
		st := sc.txnOf(&r)
		if st == nil {
			return nil, true, false
		}
		return []string{st.table}, true, true
	case opJoin, opJoinWire, opJoinChain, opJoinChainWire, opJoinExplain, opJoinChainExplain:
		t, ok := joinReadTargets(&r, joinOpLayout(o), true)
		return t, true, ok
	case opJoinBand, opJoinBandWire, opJoinBandExplain:
		l, ok := readJoinLayout(&r, layoutBand)
		t, ok := joinReadTargets(&r, l, ok)
		return t, true, ok
	case opJoinAgg:
		l, ok := readJoinLayout(&r, 0)
		t, ok := joinReadTargets(&r, l, ok)
		return t, true, ok
	}
	return nil, false, false
}

// unconstrained reports whether constraint selects every row without reading any: the literal
// true, which is what a DELETE with no WHERE sends.
func unconstrained(constraint string) bool {
	return strings.EqualFold(strings.TrimSpace(constraint), "true")
}

// joinReadTargets is every arm of the join request at r.
func joinReadTargets(r *reader, layout joinLayout, ok bool) ([]string, bool) {
	if !ok {
		return nil, false
	}
	jr, ok := readJoinRequest(r, layout)
	if !ok {
		return nil, false
	}
	names := []string{jr.Spec.Left.Table}
	if jr.Spec.Right.Table != "" {
		names = append(names, jr.Spec.Right.Table)
	}
	for i := range jr.Spec.Steps {
		names = append(names, jr.Spec.Steps[i].Side.Table)
	}
	return names, true
}

// tableModifyTarget names the table request o writes, defines or administers, peeking at body
// without consuming it. Unlike tableWriteTarget it does not depend on the connection's level:
// it is the inventory of every op that changes or administers a named table, used to refuse
// all of them on a virtual table and to apply the write kinds of TableAccess. modifies says
// whether o is such an op; ok=false with modifies means the frame names no table, or no
// transaction of this connection's, and the gate refuses it.
func (sc *serverConn) tableModifyTarget(o op, body *reader) (table string, modifies, ok bool) {
	r := *body
	switch o {
	case opNewAd, opNewAdBatch, opNewAdWire, opNewAdBatchWire, opDestroyAd, opSetAttr, opDeleteAttr, opCommitIdem:
		st := sc.txnOf(&r)
		if st == nil {
			return "", true, false
		}
		return st.table, true, true
	case opSetPrimaryKey, opInsertSelect, opInsertSelectExpr, opInsertRows, opDeleteWhere,
		opArchiveAppend, opArchiveAppendWire, opArchiveRotate,
		opCreateTable, opCreateTableMem, opDropTable, opArchiveCreate, opCreateView, opDropView,
		opTableToMemory, opAdmin:
		t := r.str()
		return t, true, r.err == nil
	}
	return "", false, false
}

// gatedInHandler lists the ops that write a table but are checked where they are served,
// because what they write is not known from their frame: Commit carries whatever the
// transaction accepted (refuseCommit, refuseCommitAccess), and Restore is handled inline in the
// read loop (restoreStart).
func gatedInHandler(o op) bool {
	switch o {
	case opCommit, opRestore:
		return true
	}
	return false
}

// namesNoTable lists the ops that read or write no table's rows, so the access gate has
// nothing to decide for them.
func namesNoTable(o op) bool {
	switch o {
	case opBegin, // opens a transaction; each op through it is gated as a read or write of its table
		opAbort, opWatchStop, opCancel, opRestoreChunk, opRestoreEnd,
		opListTables, opListViews, opArchiveList, // filtered by Select instead (listedTables)
		// The exporter registry stores definitions and opaque state; a definition names no table.
		opListExporters, opCreateExporter, opDropExporter, opGetExporter, opPutExporterState, opGetExporterState,
		// The server's own query statistics, not a table's rows. Exemplars are DAEMON-only.
		opQueryStats,
		// Acting identities name a user, not a table. opAs never reaches the gate: the read
		// loop unwraps it, and its inner request is gated as itself.
		opSetRole, opAs:
		return true
	}
	return false
}

// txnOf is the live transaction named by the txnID field at r, or nil when there is none on this
// connection.
func (sc *serverConn) txnOf(r *reader) *serverTxn {
	id := r.u64()
	if r.err != nil {
		return nil
	}
	st, ok := sc.loadTxn(id)
	if !ok {
		return nil
	}
	return st
}

// isTxnRead reports whether o reads through a transaction.
func isTxnRead(o op) bool {
	switch o {
	case opLookupAd, opLookupAttr, opTxnQuery, opTxnQueryKeys:
		return true
	}
	return false
}

// isTxnWrite reports whether o writes through a transaction.
func isTxnWrite(o op) bool {
	switch o {
	case opNewAd, opNewAdBatch, opNewAdWire, opNewAdBatchWire, opDestroyAd, opSetAttr, opDeleteAttr, opCommitIdem:
		return true
	}
	return false
}

// isRowWrite reports whether o writes rows rather than defining a table or removing its data.
// Under TableAccess these are decided by Insert, Update and Delete alone, not TableWritable.
func isRowWrite(o op) bool {
	switch o {
	case opNewAd, opNewAdBatch, opNewAdWire, opNewAdBatchWire, opSetAttr, opDeleteAttr, opDestroyAd,
		opCommitIdem, opDeleteWhere, opArchiveAppend, opArchiveAppendWire,
		opInsertSelect, opInsertSelectExpr, opInsertRows:
		return true
	}
	return false
}

func isArchiveOp(o op) bool {
	switch o {
	case opArchiveQuery, opArchiveAggregate, opArchiveAggregateFiltered, opArchiveAggregateStats,
		opArchiveAggregateNamed, opArchiveAggregateTyped, opArchiveAggregateGroupExpr, opArchiveAggregateExpr:
		return true
	}
	return false
}

func isJoinOp(o op) bool {
	switch o {
	case opJoin, opJoinWire, opJoinChain, opJoinChainWire, opJoinExplain, opJoinChainExplain,
		opJoinBand, opJoinBandWire, opJoinBandExplain, opJoinAgg:
		return true
	}
	return false
}

// --- the gate ---

// requestGate is what the access gate decided for one request.
type requestGate struct {
	// s is the server the handler runs on: the connection's, or an overlay that also serves the
	// virtual tables the request names.
	s *Server
	// priv says whether this request is served private attributes.
	priv bool
	// vc is the overlay's catalog when s is an overlay. The request releases it when it ends,
	// unless a transaction took it over (Begin on a virtual table).
	vc *virtualCatalog
	// rows is the request's row-level security (see row_security.go); nil when TableAccess is.
	rows *rowScope
}

// release frees what the request materialized.
func (g *requestGate) release() {
	if g.vc != nil && !g.vc.kept {
		g.vc.close()
	}
}

// gateAccess applies ServeOptions.TableAccess and ServeOptions.Virtual to request o. It writes
// the refusal and returns ok=false when o is refused. dispatch calls it only when one of the two
// is set, so a connection with neither pays nothing for it. The caller releases g whether or
// not the request was refused.
func (sc *serverConn) gateAccess(reqID uint64, o op, body *reader, write func([]byte)) (g requestGate, ok bool) {
	g = requestGate{s: sc.s, priv: sc.opts.IncludePrivate}
	if gatedInHandler(o) || (namesNoTable(o) && o != opBegin) {
		return g, true // nothing here to decide; Begin still may name a virtual table
	}
	var vnames []string
	if sc.opts.Virtual != nil {
		vnames = sc.opts.Virtual.Names()
	}

	// An op through a transaction names one this connection began, or is refused here: with no
	// transaction there is no table to decide it by. A transaction over a virtual table serves its
	// reads from the rows it materialized at Begin, and nothing may be written through it.
	if isTxnRead(o) || isTxnWrite(o) {
		peek := *body
		st := sc.txnOf(&peek)
		switch {
		case peek.err != nil:
			write(respBad(reqID))
			return g, false
		case st == nil:
			write(respErr(reqID, "no such transaction"))
			return g, false
		case st.virtual && isTxnRead(o):
			return g, true
		case st.virtual:
			write(respTableReadOnly(reqID, st.table, o.String()))
			return g, false
		}
	}

	modTable, modifies, modOK := sc.tableModifyTarget(o, body)
	if modifies && !modOK {
		write(respBad(reqID))
		return g, false
	}
	if modifies {
		if _, v := virtualName(vnames, modTable); v {
			write(respTableReadOnly(reqID, modTable, o.String()))
			return g, false
		}
	}

	reads, isRead, readOK := sc.tableReadTargets(o, body)
	if isRead && !readOK {
		// A read whose tables cannot be named is not served: nothing was decided about it.
		write(respBad(reqID))
		return g, false
	}
	if o == opBegin && len(vnames) > 0 {
		// Begin names a table without reading it, but a transaction on a virtual table must
		// read its rows from somewhere: from rows materialized now, held until it ends.
		peek := *body
		if t := peek.str(); peek.err == nil {
			if _, v := virtualName(vnames, t); v {
				reads = []string{t}
			}
		}
	}
	var virt, stored []string
	for _, t := range reads {
		if canon, v := virtualName(vnames, t); v {
			virt = append(virt, canon)
		} else {
			stored = append(stored, t)
		}
	}

	if len(virt) > 0 {
		switch {
		case o == opWatch || o == opWatchWire || o == opWatchHead || o == opSnapshot:
			write(respTableReadOnly(reqID, virt[0], o.String()))
			return g, false
		case isArchiveOp(o):
			write(respErr(reqID, "no such archive: "+virt[0]))
			return g, false
		case isJoinOp(o) && len(stored) > 0:
			// A join runs inside one catalog. The virtual rows are materialized into a catalog of
			// their own, so a join of virtual tables is served and one across both is not.
			write(respErr(reqID, "a join cannot combine virtual table "+strconv.Quote(virt[0])+
				" with catalog table "+strconv.Quote(stored[0])+"; read the virtual table on its own"))
			return g, false
		}
		vc, err := newVirtualCatalog(sc.s.cat, sc.opts.Virtual, virt)
		if err != nil {
			write(respErr(reqID, err.Error()))
			return g, false
		}
		g.vc = vc
		g.s = vc.server(sc.s)
	}

	named := stored
	stored = withViewBases(sc.s.cat, stored)
	if sc.opts.OnRead != nil && len(stored) > 0 {
		if refused := sc.opts.OnRead(o.String(), stored); refused != "" {
			write(respTableNotReadable(reqID, refused, o.String()))
			return g, false
		}
	}
	if sc.opts.TableAccess == nil {
		return g, true
	}

	priv, refused := readAccess(&sc.opts, stored)
	if refused != "" {
		write(respTableNotReadable(reqID, refused, o.String()))
		return g, false
	}
	if len(virt) > 0 {
		// A virtual table holds no sealed value and has no DECRYPT of its own, so a request that
		// reads one decides private attributes as it would with no TableAccess at all.
		priv = sc.opts.IncludePrivate
	}
	if o == opDeleteWhere && modifies {
		// DeleteWhere reads no rows back, but its constraint is evaluated over the table and how
		// many rows it removed is an answer about what it read.
		priv = decryptOn(&sc.opts, modTable)
	}
	g.priv = priv
	g.rows = rowScopeFor(&sc.opts, sc.s.cat, named)
	if t, what := unscopable(o, g.rows, named); t != "" {
		write(respTableNotReadable(reqID, t, what))
		return g, false
	}

	if isTxnRead(o) && !priv {
		// A transaction opened while the table was DECRYPTed reads with the key. Once that is
		// revoked its reads would still open sealed values, so they are refused instead.
		peek := *body
		if st := sc.txnOf(&peek); st != nil && st.priv {
			write(respErr(reqID, accessChangedMsg(st.table)))
			return g, false
		}
	}

	if modifies {
		if what := sc.writeKindRefusal(o, modTable); what != "" {
			write(respTableReadOnly(reqID, modTable, what))
			return g, false
		}
	}
	return g, true
}

// txnAccessRefusal re-decides an op through transaction st once its handler holds it: a read
// needs Select on st's table (and, for a transaction that reads with the key, Decrypt still),
// a write the privilege writeKindRefusal names. The gate decided the same op on the id before
// the handler looked it up; this decides it on the transaction the handler is about to use.
func (sc *serverConn) txnAccessRefusal(reqID uint64, o op, st *serverTxn) []byte {
	if st.virtual {
		if isTxnWrite(o) {
			return respTableReadOnly(reqID, st.table, o.String())
		}
		return nil
	}
	if sc.opts.TableAccess == nil {
		return nil
	}
	if isTxnRead(o) {
		if !sc.opts.TableAccess(st.table).Select {
			return respTableNotReadable(reqID, st.table, o.String())
		}
		if st.priv && !decryptOn(&sc.opts, st.table) {
			return respErr(reqID, accessChangedMsg(st.table))
		}
		return nil
	}
	if what := sc.writeKindRefusal(o, st.table); what != "" {
		return respTableReadOnly(reqID, st.table, what)
	}
	return nil
}

// writeKindRefusal is what write privilege o lacks on table, or "" when it has what it needs.
// It answers from the op alone; a transaction's ad writes are decided exactly, per key, at
// Commit (refuseCommitAccess), and only refused here when no privilege could make them land.
func (sc *serverConn) writeKindRefusal(o op, table string) string {
	a := sc.opts.TableAccess(table)
	switch o {
	case opNewAd, opNewAdBatch, opNewAdWire, opNewAdBatchWire, opSetAttr, opDeleteAttr:
		if !a.Insert && !a.Update {
			return "insert or update"
		}
	case opDestroyAd, opDeleteWhere:
		if !a.Delete {
			return "delete"
		}
	case opArchiveAppend, opArchiveAppendWire:
		if !a.Insert {
			return "insert"
		}
	case opArchiveRotate:
		if a.Rows != nil {
			// Rotating removes the oldest segments, rows the session may not see among them, and
			// answers how many it removed.
			return "rotate under row-level security"
		}
	case opInsertSelect, opInsertSelectExpr, opInsertRows:
		if !a.Insert {
			return "insert"
		}
		// Every row is written under the key the target's PRIMARY KEY derives, so a row whose key
		// is already there replaces it. Deciding that per row would mean reading the target for
		// every key; the copy is refused instead unless it may also update.
		if d, ok := sc.s.cat.Table(table); ok && len(d.PrimaryKey()) > 0 && !a.Update {
			return "update"
		}
	}
	return ""
}

// touch flags record, per key, what a transaction did to it, so Commit can decide the write
// kinds exactly.
const (
	touchWrite   uint8 = 1 << iota // NewClassAd, SetAttribute, DeleteAttribute
	touchDestroy                   // DestroyClassAd
)

// touch records a write to key, when the transaction tracks them (TableAccess was set on the
// connection that began it).
func (st *serverTxn) touch(key string, kind WriteKind) {
	if st.touched == nil {
		return
	}
	if kind == WriteDestroyClassAd {
		st.touched[key] |= touchDestroy
	} else {
		st.touched[key] |= touchWrite
	}
}

// refuseCommitAccess returns the refusal for committing st when a write in it needs a privilege
// this connection lacks on st's table, aborting st; nil means the commit may proceed.
//
// The decision is per key, against the key's committed state now: a key absent from the table
// that the transaction leaves present is an INSERT, one present that it writes is an UPDATE,
// and one it destroys a DELETE. For a local commit this is exact. The store commits
// optimistically, so a key another writer created or removed since this transaction first
// touched it conflicts and is not applied -- the state read here is the state the write lands
// on, or the write does not land.
//
// Under a propose hook (consistent HA) the replicated log, not this transaction, applies the
// writes, and it does not conflict on a key another writer changed in between. There a key read
// here as absent can be created by another writer before the proposal applies, and this
// transaction's write then replaces it without UPDATE. Closing that window needs the decision in
// the log's apply, which the hook owns.
func (sc *serverConn) refuseCommitAccess(reqID uint64, st *serverTxn) []byte {
	ta := sc.opts.TableAccess
	if ta == nil {
		return nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.wrote {
		return nil
	}
	a := ta(st.table)
	if a.Insert && a.Update && a.Delete {
		return nil
	}
	what := ""
	switch {
	case st.virtual:
		what = opCommit.String()
	case st.touched == nil:
		// Begun on a connection with no TableAccess, so nothing recorded which keys it wrote.
		what = "commit of writes not recorded per key"
	default:
		d, ok := sc.s.cat.Table(st.table)
		if !ok {
			return nil // the commit fails on its own
		}
		what = commitKindRefusal(a, st, d)
	}
	if what == "" {
		return nil
	}
	st.tx.Abort()
	return respTableReadOnly(reqID, st.table, what)
}

// commitKindRefusal is the first per-key write in st that a lacks, or "". Keys are checked in
// sorted order so the refusal names the same key every time.
func commitKindRefusal(a TableAccess, st *serverTxn, d *db.DB) string {
	keys := make([]string, 0, len(st.touched))
	for k := range st.touched {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	probe := d.BeginRedacted() // presence only: it never reads a record
	defer probe.Abort()
	for _, key := range keys {
		t := st.touched[key]
		if t&touchDestroy != 0 && !a.Delete {
			return "delete of key " + strconv.Quote(key)
		}
		if !st.tx.Has(key) {
			continue // the transaction leaves it absent: nothing inserted or updated
		}
		existed := probe.Has(key)
		if !existed && !a.Insert {
			return "insert of key " + strconv.Quote(key)
		}
		if existed && t&touchWrite != 0 && !a.Update {
			return "update of key " + strconv.Quote(key)
		}
	}
	return ""
}

// listedTables filters a listing of table names to what this connection may read. Virtual
// tables are not listed: a listing is what a replica or exporter copies table by table, and a
// virtual table can be neither watched nor snapshotted, so a client names one to read it. A
// catalog table a virtual name shadows is not listed either, since that name reads the virtual
// one.
func (sc *serverConn) listedTables(names []string) []string {
	if sc.opts.TableAccess == nil && sc.opts.Virtual == nil {
		return names
	}
	var vnames []string
	if sc.opts.Virtual != nil {
		vnames = sc.opts.Virtual.Names()
	}
	out := make([]string, 0, len(names))
	for _, n := range names {
		if _, v := virtualName(vnames, n); v {
			continue
		}
		if sc.opts.TableAccess != nil && !sc.opts.TableAccess(n).Select {
			continue
		}
		out = append(out, n)
	}
	return out
}

// listedViews is listedTables for views, which are listed only when their base table may be
// read too, as reading through one needs.
func (sc *serverConn) listedViews(names []string) []string {
	names = sc.listedTables(names)
	if sc.opts.TableAccess == nil {
		return names
	}
	return slices.DeleteFunc(names, func(v string) bool {
		_, refused := readAccess(&sc.opts, withViewBases(sc.s.cat, []string{v}))
		return refused != ""
	})
}

// --- virtual tables ---

// virtualCatalog is the catalog a request naming virtual tables is served from: the virtual
// tables, materialized into a throwaway in-memory catalog of their own, over the real catalog
// for every other name.
//
// It is an overlay rather than a second code path so every read handler serves a virtual table
// exactly as it serves any table. What it cannot do is join a virtual table with a catalog one,
// since a join runs inside one catalog; gateAccess refuses that.
type virtualCatalog struct {
	Catalog             // every name that is not virtual
	cat     *db.Catalog // the materialized virtual tables
	byName  map[string]string
	// kept is set when a transaction takes the overlay over (Begin on a virtual table), which
	// then releases it when it ends.
	kept bool
}

func newVirtualCatalog(base Catalog, vt VirtualTables, names []string) (*virtualCatalog, error) {
	cat, err := db.OpenCatalog("") // in memory
	if err != nil {
		return nil, err
	}
	vc := &virtualCatalog{Catalog: base, cat: cat, byName: make(map[string]string, len(names))}
	for _, n := range names {
		lower := strings.ToLower(n)
		if _, dup := vc.byName[lower]; dup {
			continue
		}
		if err := vc.materialize(vt, n); err != nil {
			vc.close()
			return nil, err
		}
		vc.byName[lower] = n
	}
	return vc, nil
}

func (vc *virtualCatalog) materialize(vt VirtualTables, name string) error {
	rows, ok := vt.Rows(name)
	if !ok {
		return errors.New("no such table: " + name)
	}
	d, err := vc.cat.CreateTableInMemory(name)
	if err != nil {
		return fmt.Errorf("virtual table %q: %w", name, err)
	}
	tx := d.Begin()
	for k, ad := range rows {
		tx.NewClassAd(k, ad)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("virtual table %q: %w", name, err)
	}
	return nil
}

func (vc *virtualCatalog) close() { _ = vc.cat.Close() } //nolint:errcheck // an in-memory catalog has nothing to flush

// server is an overlay Server for one request: s's configuration over this catalog. It holds no
// transactions or connections of its own; Begin registers its transaction with the real server.
func (vc *virtualCatalog) server(s *Server) *Server {
	return &Server{cat: vc, Logger: s.Logger, CloseGrace: s.CloseGrace, maintainOpts: s.maintainOpts}
}

func (vc *virtualCatalog) virtual(name string) (string, bool) {
	c, ok := vc.byName[strings.ToLower(name)]
	return c, ok
}

func (vc *virtualCatalog) Table(name string) (*db.DB, bool) {
	if c, ok := vc.virtual(name); ok {
		return vc.cat.Table(c)
	}
	return vc.Catalog.Table(name)
}

func (vc *virtualCatalog) ViewBacking(name string) (*db.DB, bool) {
	if _, ok := vc.virtual(name); ok {
		return nil, false
	}
	return vc.Catalog.ViewBacking(name)
}

func (vc *virtualCatalog) ArchiveTable(name string) (*db.ArchiveTable, bool) {
	if _, ok := vc.virtual(name); ok {
		return nil, false
	}
	return vc.Catalog.ArchiveTable(name)
}

// View and ViewSealed pass a real view through, so a request that reads a virtual table and a
// view (MatchTables, an INSERT ... SELECT) still reads both halves of the view.
func (vc *virtualCatalog) View(name string) (*db.View, bool) {
	if _, ok := vc.virtual(name); ok {
		return nil, false
	}
	if vo, ok := vc.Catalog.(viewOwner); ok {
		return vo.View(name)
	}
	return nil, false
}

func (vc *virtualCatalog) ViewSealed(name, constraint string) (iter.Seq[*classad.ClassAd], bool, error) {
	if _, ok := vc.virtual(name); ok {
		return nil, false, nil
	}
	if vs, ok := vc.Catalog.(viewSealer); ok {
		return vs.ViewSealed(name, constraint)
	}
	return nil, false, nil
}

// The join capabilities serve a join whose every arm is virtual (gateAccess refuses a mixed
// one), against the materialized catalog under the names it was given.

func (vc *virtualCatalog) joinSpec(spec db.JoinSpec) (db.JoinSpec, error) {
	rename := func(s *db.JoinSide) error {
		if s.Table == "" {
			return nil
		}
		c, ok := vc.virtual(s.Table)
		if !ok {
			return errors.New("a join cannot combine virtual and catalog tables: " + s.Table)
		}
		s.Table = c
		return nil
	}
	spec.Steps = slices.Clone(spec.Steps)
	if err := rename(&spec.Left); err != nil {
		return spec, err
	}
	if err := rename(&spec.Right); err != nil {
		return spec, err
	}
	for i := range spec.Steps {
		if err := rename(&spec.Steps[i].Side); err != nil {
			return spec, err
		}
	}
	return spec, nil
}

func (vc *virtualCatalog) Join(spec db.JoinSpec, want db.JoinLimits, stats *db.JoinStats) (iter.Seq[*classad.ClassAd], error) {
	spec, err := vc.joinSpec(spec)
	if err != nil {
		return nil, err
	}
	return vc.cat.Join(spec, want, stats)
}

func (vc *virtualCatalog) JoinWire(spec db.JoinSpec, want db.JoinLimits, redact bool, stats *db.JoinStats) (iter.Seq[[]byte], error) {
	spec, err := vc.joinSpec(spec)
	if err != nil {
		return nil, err
	}
	return vc.cat.JoinWire(spec, want, redact, stats)
}

func (vc *virtualCatalog) ExplainJoin(spec db.JoinSpec, want db.JoinLimits) (db.JoinExplain, error) {
	spec, err := vc.joinSpec(spec)
	if err != nil {
		return db.JoinExplain{}, err
	}
	return vc.cat.ExplainJoin(spec, want)
}

func (vc *virtualCatalog) JoinAggregate(spec db.JoinAggSpec, want db.JoinLimits, stats *db.JoinStats, stop func() bool) ([]db.AggRow, error) {
	js, err := vc.joinSpec(spec.Join)
	if err != nil {
		return nil, err
	}
	spec.Join = js
	return vc.cat.JoinAggregate(spec, want, stats, stop)
}

func (vc *virtualCatalog) JoinsChains() bool { return vc.cat.JoinsChains() }
func (vc *virtualCatalog) JoinsBands() bool  { return vc.cat.JoinsBands() }

// finish releases what the transaction held beyond its store transaction: the materialized rows
// of a virtual table. Called once it has been taken out of the server's map, whoever ended it.
func (st *serverTxn) finish() {
	if st.release != nil {
		st.release()
	}
}

// scopeQueryStats narrows a query-statistics report to what this connection may see. The shapes
// are aggregated across every session, DAEMON's included, so below DAEMON a shape is kept only
// when the connection may SELECT every table it names and is held to row-level security on none
// of them (its rows and segment counts are over the whole table), and the report's totals across
// all tables are not given.
func (sc *serverConn) scopeQueryStats(rep *QueryStatsReport) {
	access := sc.opts.TableAccess
	if access == nil {
		return
	}
	kept := rep.Shapes[:0:0]
	for i := range rep.Shapes {
		sh := &rep.Shapes[i]
		ok := true
		for _, t := range strings.Split(sh.Table, ",") {
			t = strings.TrimSpace(t)
			if t == "" {
				continue
			}
			a := access(t)
			if !a.Select || a.Rows != nil {
				ok = false
				break
			}
		}
		if ok {
			kept = append(kept, *sh)
		}
	}
	rep.Shapes = kept
	rep.Recorded, rep.Evicted, rep.Tracked = 0, 0, len(kept)
}
