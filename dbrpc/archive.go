package dbrpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/PelicanPlatform/classad/collections"
	"github.com/PelicanPlatform/classad/db"
)

// Archive (history) table RPCs. Create/append are unary mutating ops (handled in handle);
// query streams newest-first results like opQuery. Private attributes are stripped for a
// non-privileged reader, as everywhere.

// streamArchiveQuery streams an archive's newest-first, limit-capped matches.
func (sc *serverConn) streamArchiveQuery(ctx context.Context, reqID uint64, r *reader, priv bool, write func([]byte), qlog func(QueryLog)) {
	start := time.Now()
	name := r.str()
	limit := int(r.i32())
	constraint := r.str()
	n := 0
	if qlog != nil {
		defer func() {
			qlog(QueryLog{Op: "ArchiveQuery", Table: name, Constraint: constraint,
				Limit: limit, Rows: n, Duration: time.Since(start)})
		}()
	}
	if r.err != nil {
		write(respBad(reqID))
		return
	}
	if refusePrivateConstraint(reqID, constraint, priv, write) {
		return
	}
	if !scoped(ctx, reqID, name, &constraint, write) {
		return
	}
	a, ok := sc.s.cat.ArchiveTable(name)
	if !ok {
		write(respErr(reqID, "no such archive: "+name))
		return
	}
	// An unprivileged session reads with no key, as on a mutable table: a sealed attribute arrives
	// undefined rather than being decrypted here and stripped by name afterwards.
	query := a.QueryLimit
	if !priv {
		query = a.QueryLimitRedacted
	}
	seq, err := query(constraint, limit) // limit pushed down (newest-first)
	if err != nil {
		write(respErr(reqID, err.Error()))
		return
	}
	for ad := range seq {
		if cancelled(ctx) {
			return // client gone
		}
		write(putStr(respHead(reqID, stStream), adString(ad, priv)))
		n++
	}
	write(respHead(reqID, stStreamEnd))
}

// streamArchiveAggregate runs a server-side GROUP BY over a history table and streams one
// frame per group, mirroring streamAggregate but against an archive. It reads the raw group
// columns and aggregate specs, resolves the archive, and reduces via db's shared aggregate
// engine so the result is identical to the same aggregate over a mutable table. Private
// attributes are refused for an unprivileged reader, as with the mutable aggregate.
func (sc *serverConn) streamArchiveAggregate(ctx context.Context, reqID uint64, r *reader, priv bool, write func([]byte), qlog func(QueryLog)) {
	sc.archiveAggregate(ctx, reqID, r, priv, write, qlog, aggSpecBase, false, false, false)
}

// streamArchiveAggregateFiltered is streamArchiveAggregate's extended form: each group
// column carries a bucket width and each spec a filter (opArchiveAggregateFiltered).
func (sc *serverConn) streamArchiveAggregateFiltered(ctx context.Context, reqID uint64, r *reader, priv bool, write func([]byte), qlog func(QueryLog)) {
	sc.archiveAggregate(ctx, reqID, r, priv, write, qlog, aggSpecFiltered, false, false, false)
}

// streamArchiveAggregateStats is streamArchiveAggregate that also streams the scan's ScanStats
// trailer for EXPLAIN ANALYZE. It carries the extended frame (a superset), so it serves any
// aggregate shape.
func (sc *serverConn) streamArchiveAggregateStats(ctx context.Context, reqID uint64, r *reader, priv bool, write func([]byte), qlog func(QueryLog)) {
	sc.archiveAggregate(ctx, reqID, r, priv, write, qlog, aggSpecFiltered, true, false, false)
}

// streamArchiveAggregateNamed is streamArchiveAggregateFiltered whose specs also carry the
// NAME of a user-defined aggregate (opArchiveAggregateNamed). It ends in a byte saying whether
// the client wants the ScanStats trailer, so one opcode serves the EXPLAIN ANALYZE variant too
// rather than spending a second on the same frame.
func (sc *serverConn) streamArchiveAggregateNamed(ctx context.Context, reqID uint64, r *reader, priv bool, write func([]byte), qlog func(QueryLog)) {
	sc.archiveAggregate(ctx, reqID, r, priv, write, qlog, aggSpecNamed, false, false, false)
}

// streamArchiveAggregateTyped is streamArchiveAggregateNamed whose reply carries the group
// cells as values (opArchiveAggregateTyped). The request frame is the Named one.
func (sc *serverConn) streamArchiveAggregateTyped(ctx context.Context, reqID uint64, r *reader, priv bool, write func([]byte), qlog func(QueryLog)) {
	sc.archiveAggregate(ctx, reqID, r, priv, write, qlog, aggSpecNamed, false, true, false)
}

// streamArchiveAggregateGroupExpr is streamArchiveAggregateTyped whose group entries also
// carry an expression (opArchiveAggregateGroupExpr).
func (sc *serverConn) streamArchiveAggregateGroupExpr(ctx context.Context, reqID uint64, r *reader, priv bool, write func([]byte), qlog func(QueryLog)) {
	sc.archiveAggregate(ctx, reqID, r, priv, write, qlog, aggSpecNamed, false, true, true)
}

// archiveAggregate is the body shared by the archive aggregate opcodes. form says how wide the
// frame is -- whether each group column is followed by a bucket width, and each aggregate spec
// by a filter expression and an aggregate name -- rather than the base opcode's narrow one.
// wantStats asks for the ScanStats trailer; the named frame carries that request itself, in a
// trailing byte read below.
// streamArchiveAggregateExpr is streamArchiveAggregateGroupExpr whose specs also carry an
// argument expression (opArchiveAggregateExpr).
func (sc *serverConn) streamArchiveAggregateExpr(ctx context.Context, reqID uint64, r *reader, priv bool, write func([]byte), qlog func(QueryLog)) {
	sc.archiveAggregate(ctx, reqID, r, priv, write, qlog, aggSpecExpr, false, true, true)
}

func (sc *serverConn) archiveAggregate(ctx context.Context, reqID uint64, r *reader, priv bool, write func([]byte), qlog func(QueryLog), form aggSpecForm, wantStats, typed, groupExpr bool) {
	start := time.Now()
	ph := queryPhases(ctx)
	beginPhases(ph, start)
	name := r.str()
	constraint := r.str()
	nGroup := int(r.i32())
	if nGroup < 0 || nGroup > 1024 {
		write(respBad(reqID))
		return
	}
	groupCols := make([]GroupCol, nGroup)
	for i := range groupCols {
		groupCols[i] = GroupCol{Attr: r.str()}
		if form >= aggSpecFiltered {
			groupCols[i].BucketWidth = int64(r.u64())
		}
		if groupExpr {
			groupCols[i].Expr = r.str()
		}
	}
	aggs, ok := readAggSpecs(r, reqID, write, form)
	if !ok {
		return
	}
	if form >= aggSpecNamed {
		// The stats request rides the frame rather than the opcode. A short frame here is a
		// malformed request, not an older client: this opcode has carried the byte since it
		// existed, so nothing that predates it can reach this line.
		wantStats = r.u8() != 0
		if r.err != nil {
			write(respBad(reqID))
			return
		}
	}
	// Recorded under the same name the mutable handler gives an archive it resolved, so
	// one history aggregate is one shape however the client reached it: through the
	// archive opcodes or by naming the table.
	obs := QueryLog{Op: "ArchiveAggregate", Table: name, Constraint: constraint, Groups: groupCols, Aggs: aggs}
	if qlog != nil {
		defer func() {
			obs.Duration = time.Since(start)
			obs.Phases = logPhases(ph)
			qlog(obs)
		}()
	}
	if !priv {
		if refusePrivateConstraintTimed(ph, reqID, constraint, priv, write) {
			return
		}
		if refusePrivateGroups(reqID, groupCols, write) {
			return
		}
		if refusePrivateAggExprs(reqID, aggs, write) {
			return
		}
		for _, a := range aggs {
			if a.Arg != "*" && a.Expr == "" && privateName(a.Arg) {
				write(respErr(reqID, "cannot aggregate private attribute "+a.Arg))
				return
			}
			// The authorization walker, not AggFilterAttrs: that one is ReadAttrs-based and reports
			// nothing for a SCOPED reference, so a filter of `MY.ClaimId == "x"` passed the gate.
			if ref, dynamic := db.PrivateConstraintRef(a.Filter); ref != "" {
				write(respErr(reqID, "cannot filter on private attribute "+ref))
				return
			} else if dynamic {
				write(respErr(reqID, "cannot use a dynamic attribute reference in a filter"))
				return
			}
		}
	}
	if !scoped(ctx, reqID, name, &constraint, write) {
		return
	}
	a, ok := sc.s.cat.ArchiveTable(name)
	if !ok {
		write(respErr(reqID, "no such archive: "+name))
		return
	}
	// The scan breakdown is computed when the client asked for it (EXPLAIN ANALYZE) and
	// ALSO whenever the server is aggregating queries, so the shape report can say which
	// tier answered instead of leaving its most diagnostic column blank.
	stats := collections.ScanStats{Phases: ph}
	var rows []db.AggRow
	var err error
	// An unprivileged session aggregates with no key, so a sealed value is undefined to the WHERE
	// clause, the groups, the aggregates and their filters rather than evaluated.
	aggregate := a.AggregateColsStatsStop
	if !priv {
		aggregate = a.AggregateColsStatsRedactedStop
	}
	// The stop callback abandons a reduce whose client has gone away, leaving the groups it
	// had so far; those are not the answer, so nothing is sent once it has fired.
	stop := func() bool { return cancelled(ctx) }
	if wantStats || sc.s.queryStatsOn() || ph != nil {
		rows, err = aggregate(constraint, groupCols, aggs, &stats, stop)
		obs.Scan = logScan(&stats)
	} else {
		rows, err = aggregate(constraint, groupCols, aggs, nil, stop)
	}
	if err != nil {
		write(respErr(reqID, aggErrMsg(err)))
		return
	}
	if cancelled(ctx) {
		return
	}
	obs.Rows = len(rows) // after the check: a stopped reduce streamed nothing
	// One buffer across rows; see writeAggRows for why that is safe here. Timed as one
	// PhaseEncode interval, net of the writes it encloses.
	m := ph.Mark()
	frame := respHead(reqID, stStream)
	head := len(frame)
	for _, row := range rows {
		if cancelled(ctx) {
			return // client gone
		}
		frame = appendAggRow(frame[:head], row, typed)
		write(frame)
	}
	ph.Record(collections.PhaseEncode, m)
	if wantStats {
		write(putScanStats(respHead(reqID, stStreamStats), policedScanStats(ctx, name, stats)))
	}
	write(respHead(reqID, stStreamEnd))
}

// --- client ---

// CreateArchiveTable creates (or no-ops if present) an append-only history table. cfg
// configures indexes / zone maps / retention on first creation.
func (c *Client) CreateArchiveTable(ctx context.Context, name string, cfg db.ArchiveConfig) error {
	data, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	status, body, err := c.callCtx(ctx, func(id uint64) []byte {
		return putBytes(putStr(req(id, opArchiveCreate), name), data)
	})
	if err != nil {
		return err
	}
	if status != stOK {
		return statusErr(status, body)
	}
	return nil
}

// ArchiveAppend appends an ad (old-ClassAd text) to the named history table.
func (c *Client) ArchiveAppend(ctx context.Context, name, adText string) error {
	status, body, err := c.callCtx(ctx, func(id uint64) []byte {
		return putStr(putStr(req(id, opArchiveAppend), name), adText)
	})
	if err != nil {
		return err
	}
	if status != stOK {
		return statusErr(status, body)
	}
	return nil
}

// ArchiveQuery returns up to limit (<= 0 = all) newest-first matches (old-ClassAd texts)
// from the named history table -- the condor_history "last K" pattern.
func (c *Client) ArchiveQuery(ctx context.Context, name, constraint string, limit int) ([]string, error) {
	return c.streamCtx(ctx, func(id uint64) []byte {
		return putStr(putI32(putStr(req(id, opArchiveQuery), name), int32(limit)), constraint)
	})
}

// ErrArchiveAggregateUnsupported is returned by ArchiveAggregate against a server too old
// to implement the opcode (it rejects the request as a bad op), so a caller can fall back to
// client-side aggregation (ArchiveQuery + reduce locally).
var ErrArchiveAggregateUnsupported = errors.New("dbrpc: server does not support archive aggregation")

// ArchiveAggregate runs a server-side GROUP BY over the named history table: the server
// applies the constraint (with zone-map pruning), groups by groupBy, and reduces each group
// with the COUNT/SUM/AVG/MIN/MAX aggs, returning one AggRow per group. With no group columns
// it returns a single row over the whole match. Only the (small) grouped result crosses the
// wire, not every matched ad -- the point of pushing a COUNT over ~200k history rows to the
// server. Against a server that does not implement the opcode it returns an error wrapping
// ErrArchiveAggregateUnsupported so the caller can fall back to client-side aggregation.
//
// A spec may name a user-defined aggregate the SERVER registered, on the same terms as
// (*Client).Aggregate -- including that the fallback above does not apply to one, because
// reducing the rows here would need the aggregate here.
func (c *Client) ArchiveAggregate(ctx context.Context, name, constraint string, groupBy []string, aggs []AggSpec) ([]AggRow, error) {
	groups := make([]GroupCol, len(groupBy))
	for i, g := range groupBy {
		groups[i] = GroupCol{Attr: g}
	}
	return c.ArchiveAggregateBucketed(ctx, name, constraint, groups, aggs)
}

// ArchiveAggregateBucketed is ArchiveAggregate where a group column may carry a bucket
// width, flooring a numeric dimension into fixed-width buckets on the server -- "jobs per
// group per day" without the matched rows crossing the wire. Bucket widths and per-aggregate
// filters compose: both ride the same extended opcode.
//
// Against a server that does not implement that opcode it returns an error wrapping
// ErrFilteredAggregateUnsupported when a filter was requested (which must not be retried
// without its filters) and ErrArchiveAggregateUnsupported otherwise, so the caller can fall
// back to client-side reduction.
func (c *Client) ArchiveAggregateBucketed(ctx context.Context, name, constraint string, groups []GroupCol, aggs []AggSpec) ([]AggRow, error) {
	// The base opcode's frame has room for neither bucket widths nor filters, and only the
	// named opcode's has room for an aggregate's NAME, so anything carrying one of those must
	// use the wider frame. Sending the narrow one instead would drop them silently and return
	// the wrong numbers as success.
	// form describes what the SPECS need, and is what an old server's refusal is read
	// against: a width-only request may honestly fall back to client-side bucketing, where a
	// filtered or named one may not.
	aggExpr := hasAggExpr(aggs)
	groupExpr := hasGroupExpr(groups) || aggExpr
	if err := c.refuseUnservableGroupExpr(groups); err != nil {
		return nil, err
	}
	if err := c.refuseUnservableAggExpr(aggs); err != nil {
		return nil, err
	}
	form := aggSpecFormFor(aggs)
	if err := c.refuseUnservableAggregate(aggs, form); err != nil {
		return nil, err
	}
	if aggExpr {
		form = aggSpecExpr
	}
	// extended describes what the FRAME needs, which a bucket width alone is enough to widen.
	extended := form >= aggSpecFiltered
	for _, g := range groups {
		if g.BucketWidth != 0 {
			extended = true
			break
		}
	}
	// A frame carrying widths carries filters too -- the extended opcode's spec tail has a
	// filter field whether or not anything fills it -- so the tail written is the wider of
	// what the specs need and what the frame does.
	wire := form
	if extended && wire < aggSpecFiltered {
		wire = aggSpecFiltered
	}
	// A server that can type the group cells is asked to. The typed opcode carries the named
	// frame, so the request widens to it: widths on every group column and the trailing stats
	// byte below.
	typed := groupExpr || c.SupportsNewer(FeatTypedGroups)
	if typed {
		wire, extended = aggSpecNamed, true
	}
	if aggExpr {
		wire = aggSpecExpr
	}
	build := func(id uint64) []byte {
		o := opArchiveAggregate
		switch {
		case aggExpr:
			o = opArchiveAggregateExpr
		case groupExpr:
			o = opArchiveAggregateGroupExpr
		case typed:
			o = opArchiveAggregateTyped
		case wire >= aggSpecNamed:
			o = opArchiveAggregateNamed
		case extended:
			o = opArchiveAggregateFiltered
		}
		b := putStr(putStr(req(id, o), name), constraint)
		b = putI32(b, int32(len(groups)))
		for _, g := range groups {
			b = putStr(b, g.Attr)
			if extended {
				b = putU64(b, uint64(g.BucketWidth))
			}
			if groupExpr {
				b = putStr(b, g.Expr)
			}
		}
		b = putAggSpecs(b, aggs, wire)
		if wire >= aggSpecNamed {
			b = putU8(b, 0) // no ScanStats trailer wanted
		}
		return b
	}
	return c.archiveAggregate(ctx, build, len(groups), len(aggs), form, typed, groupExpr, nil)
}

// ArchiveAggregateStats is ArchiveAggregateBucketed that also fills stats (may be nil) with the
// scan's work breakdown for EXPLAIN ANALYZE -- notably a large RecordsReassembled when the
// aggregate fell to the per-record scan (an attribute the columnar accelerator does not cover) --
// and with stats.Tier, which NAMES the strategy that answered rather than leaving it to be
// inferred from the counts. A server too old to send a tier leaves it TierUnreported; the rest of
// the trailer is unaffected, because the tier is appended to it (see putScanStats). It
// always sends the extended frame under opArchiveAggregateStats; against a server too old for the
// opcode it returns an error wrapping ErrArchiveAggregateUnsupported (or ErrExtendedAggregateUnsupported
// when a filter was requested), so the caller falls back to a plain aggregate without a breakdown.
func (c *Client) ArchiveAggregateStats(ctx context.Context, name, constraint string, groups []GroupCol, aggs []AggSpec, stats *collections.ScanStats) ([]AggRow, error) {
	// As in ArchiveAggregateBucketed: form is what the specs need and is what the refusal is
	// read against, while the frame this opcode sends is always the extended one.
	aggExpr := hasAggExpr(aggs)
	groupExpr := hasGroupExpr(groups) || aggExpr
	if err := c.refuseUnservableGroupExpr(groups); err != nil {
		return nil, err
	}
	if err := c.refuseUnservableAggExpr(aggs); err != nil {
		return nil, err
	}
	form := aggSpecFormFor(aggs)
	if err := c.refuseUnservableAggregate(aggs, form); err != nil {
		return nil, err
	}
	if aggExpr {
		form = aggSpecExpr
	}
	wire := form
	if wire < aggSpecFiltered {
		wire = aggSpecFiltered
	}
	// As in ArchiveAggregateBucketed. This path already sends the extended frame, so asking
	// for typed cells only widens it to the named one.
	typed := groupExpr || c.SupportsNewer(FeatTypedGroups)
	if typed {
		wire = aggSpecNamed
	}
	if aggExpr {
		wire = aggSpecExpr
	}
	build := func(id uint64) []byte {
		// A named aggregate asks for the trailer on the named opcode's own byte, because
		// opArchiveAggregateStats has nowhere to put the name. The two answer the same way,
		// so the reply loop below does not care which carried the request.
		o := opArchiveAggregateStats
		if wire >= aggSpecNamed {
			o = opArchiveAggregateNamed
		}
		if typed {
			o = opArchiveAggregateTyped
		}
		if groupExpr {
			o = opArchiveAggregateGroupExpr
		}
		if aggExpr {
			o = opArchiveAggregateExpr
		}
		b := putStr(putStr(req(id, o), name), constraint)
		b = putI32(b, int32(len(groups)))
		for _, g := range groups {
			b = putStr(b, g.Attr)
			b = putU64(b, uint64(g.BucketWidth))
			if groupExpr {
				b = putStr(b, g.Expr)
			}
		}
		b = putAggSpecs(b, aggs, wire)
		if wire >= aggSpecNamed {
			b = putU8(b, 1) // send the ScanStats trailer
		}
		return b
	}
	return c.archiveAggregate(ctx, build, len(groups), len(aggs), form, typed, groupExpr, stats)
}

// archiveAggregate runs a built archive-aggregate request and collects its streamed rows. form
// selects which "unsupported" error an old server's refusal maps to; stats (may be nil) receives a
// ScanStats trailer if the server sends one (opArchiveAggregateStats, or opArchiveAggregateNamed
// asked for one).
func (c *Client) archiveAggregate(ctx context.Context, build func(uint64) []byte, nGroup, nAgg int, form aggSpecForm, typed, groupExpr bool, stats *collections.ScanStats) ([]AggRow, error) {
	_, frames, strm, err := c.callStream(ctx, build)
	if err != nil {
		return nil, err
	}
	var out []AggRow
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
				out = append(out, readAggRow(body, nGroup, nAgg, typed))
			case stStreamStats:
				if stats != nil {
					*stats = readScanStats(body)
				}
			case stErr:
				return out, statusErr(status, body)
			case stBadReq:
				// A server too old to know the opcode rejects it as a bad request. A plain
				// archive aggregate can fall back to a client-side scan; a FILTERED one must
				// not be retried without its filters, nor a NAMED one without its name.
				if form >= aggSpecExpr {
					return nil, ErrAggExprUnsupported
				}
				if groupExpr {
					return nil, ErrGroupExprUnsupported
				}
				if form >= aggSpecNamed {
					return nil, ErrNamedAggregateUnsupported
				}
				if form >= aggSpecFiltered {
					return nil, ErrExtendedAggregateUnsupported
				}
				return nil, ErrArchiveAggregateUnsupported
			default:
				return out, fmt.Errorf("dbrpc: unexpected archive aggregate status %d", status)
			}
		}
	}
}

// ArchiveRotate enforces the named archive's retention policy now (using the server's
// clock for age-based rules), returning how many sealed segments were dropped.
func (c *Client) ArchiveRotate(ctx context.Context, name string) (int, error) {
	status, body, err := c.callCtx(ctx, func(id uint64) []byte {
		return putStr(req(id, opArchiveRotate), name)
	})
	if err != nil {
		return 0, err
	}
	if status != stOK {
		return 0, statusErr(status, body)
	}
	return int(body.i32()), nil
}

// ArchiveTables lists the history table names.
func (c *Client) ArchiveTables(ctx context.Context) ([]string, error) {
	status, body, err := c.callCtx(ctx, func(id uint64) []byte { return req(id, opArchiveList) })
	if err != nil {
		return nil, err
	}
	if status != stOK {
		return nil, statusErr(status, body)
	}
	n := int(body.i32())
	out := make([]string, 0, n)
	for i := 0; i < n && body.err == nil; i++ {
		out = append(out, body.str())
	}
	return out, nil
}
