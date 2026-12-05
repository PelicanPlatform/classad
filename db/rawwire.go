package db

import (
	"errors"
	"fmt"
	"iter"
	"strings"

	"github.com/PelicanPlatform/classad/collections"
	"github.com/PelicanPlatform/classad/collections/vm"
)

// ErrRawWireUnsupported reports that a table cannot serve the wire-form relay scan --
// today, that it is in-memory rather than persistent. Callers fall back to a text row
// stream, which every table can serve.
var ErrRawWireUnsupported = errors.New("classad-db: table does not support wire-form rows")

// UpdateOld ingests an ad from old-ClassAd wire text under key, skipping the AST
// build -- the wire-native ingest path (as collections.UpdateOld). It writes
// through the same shard storage, change log, and watch feed as a committed Put,
// but bypasses the optimistic-concurrency layer (last-writer-wins), which suits
// high-rate single-key upserts where per-key write-write races do not occur (a
// collector re-advertising its own ad).
//
// An encrypted store no longer takes the AST path wholesale. The wire-native encoder cannot seal, so the
// ingest defers to the sealing path for an ad that HAS something to seal and streams the rest (see
// collections.encodeOld) -- for job and history ads, nearly all of them.
func (db *DB) UpdateOld(key, text string) error {
	// The DB-wide lock held shared, exactly as Commit does, so a direct write is
	// atomic against an exclusive Truncate/Restore.
	db.snapMu.RLock()
	defer db.snapMu.RUnlock()
	return db.c.UpdateOld([]collections.OldAdUpdate{{Key: []byte(key), Text: text}})
}

// OldAdText is one keyed ad in old-ClassAd wire text, for UpdateOldBatch.
type OldAdText struct {
	Key  string
	Text string
}

// UpdateOldBatch ingests many ads (key + old-ClassAd text) in one shard-commit
// batch -- the wire-native bulk ingest, so a burst of upserts costs one commit
// instead of one per ad. Bypasses the optimistic-concurrency layer
// (last-writer-wins) like UpdateOld. An encrypted store keeps the batch: sealing is decided per ad inside
// the ingest (see UpdateOld), so one commit still covers the whole batch.
func (db *DB) UpdateOldBatch(items []OldAdText) error {
	if len(items) == 0 {
		return nil
	}
	batch := make([]collections.OldAdUpdate, len(items))
	for i, it := range items {
		batch[i] = collections.OldAdUpdate{Key: []byte(it.Key), Text: it.Text}
	}
	db.snapMu.RLock()
	defer db.snapMu.RUnlock()
	return db.c.UpdateOld(batch)
}

// QueryRaw yields each matching ad as a collections.RawAd -- the wire-form
// attribute strings decoded straight from the stored representation with no AST,
// for a persistent (inline) store as well as an in-memory one -- so a whole-ad
// result set can be relayed without materializing and re-encoding each ad. Errors
// only on a malformed constraint.
func (db *DB) QueryRaw(constraint string) (iter.Seq[collections.RawAd], error) {
	if s := strings.TrimSpace(constraint); s == "" || strings.EqualFold(s, "true") {
		return gated(db, db.c.ScanRaw()), nil // match-all: full raw scan
	}
	q, err := vm.Parse(constraint)
	if err != nil {
		return nil, fmt.Errorf("classad-db: bad constraint %q: %w", constraint, err)
	}
	return gated(db, db.c.QueryRaw(q)), nil
}

// QueryRawRedacted is QueryRaw with private (secret) attributes stripped inside
// the collection's decode walk -- an unprivileged consumer's whole-ad query pays
// no per-attribute re-classification and never renders a private value (see
// collections.ScanRawRedacted).
func (db *DB) QueryRawRedacted(constraint string) (iter.Seq[collections.RawAd], error) {
	if s := strings.TrimSpace(constraint); s == "" || strings.EqualFold(s, "true") {
		return gated(db, db.c.ScanRawRedacted()), nil
	}
	q, err := vm.Parse(constraint)
	if err != nil {
		return nil, fmt.Errorf("classad-db: bad constraint %q: %w", constraint, err)
	}
	return gated(db, db.c.QueryRawRedacted(q)), nil
}

// QueryRawStats is QueryRaw (redact: QueryRawRedacted) that also fills stats (may be nil) with
// the scan's work breakdown and, when stats.Phases is set, its phase timings.
func (db *DB) QueryRawStats(constraint string, redact bool, stats *collections.ScanStats) (iter.Seq[collections.RawAd], error) {
	if s := strings.TrimSpace(constraint); s == "" || strings.EqualFold(s, "true") {
		return gated(db, db.c.ScanRawStats(redact, stats)), nil
	}
	q, err := parseTimed(constraint, stats)
	if err != nil {
		return nil, fmt.Errorf("classad-db: bad constraint %q: %w", constraint, err)
	}
	return gated(db, db.c.QueryRawStats(q, redact, stats)), nil
}

// QueryRawProjected is QueryRaw restricted to the projected attribute names,
// applied inside the collection's decode walk: a non-projected attribute is
// skipped before any name resolution or value rendering, and a hot-header-
// covered projection is served from the hot header alone (see
// collections.ScanRawProjected). redact additionally strips private attributes.
// An empty projection means no attribute filter.
func (db *DB) QueryRawProjected(constraint string, projection []string, redact bool) (iter.Seq[collections.RawAd], error) {
	if s := strings.TrimSpace(constraint); s == "" || strings.EqualFold(s, "true") {
		return gated(db, db.c.ScanRawProjected(projection, false, redact)), nil
	}
	q, err := vm.Parse(constraint)
	if err != nil {
		return nil, fmt.Errorf("classad-db: bad constraint %q: %w", constraint, err)
	}
	return gated(db, db.c.QueryRawProjected(q, projection, false, redact)), nil
}

// QueryRawProjectedStats is QueryRawProjected that also fills stats (may be nil) with the
// per-scan work breakdown -- the mutable-table counterpart of ArchiveTable.QueryRawProjectedStats.
// An empty/true constraint takes the no-WHERE scan path and leaves stats zero.
func (db *DB) QueryRawProjectedStats(constraint string, projection []string, redact bool, stats *collections.ScanStats) (iter.Seq[collections.RawAd], error) {
	if s := strings.TrimSpace(constraint); s == "" || strings.EqualFold(s, "true") {
		return gated(db, db.c.ScanRawProjectedStats(projection, false, redact, phasesOnly(stats))), nil
	}
	q, err := parseTimed(constraint, stats)
	if err != nil {
		return nil, fmt.Errorf("classad-db: bad constraint %q: %w", constraint, err)
	}
	return gated(db, db.c.QueryRawProjectedStats(q, projection, false, redact, stats)), nil
}

// QueryRawProjectedRefs is QueryRawProjected that also carries the attributes the
// projected expressions reference, transitively, so each yielded ad EVALUATES
// self-contained (collections chaseRefs).
//
// The distinction matters whenever a projected attribute holds an expression rather than
// a literal, which is the norm for HTCondor data -- Requirements, Rank and friends are
// expressions over sibling attributes. Projecting to exactly the requested names drops
// those siblings, so the expression evaluates to undefined at the far end: asking for
// Requirements alone answers undefined where asking for the whole ad answers true.
//
// QueryRawProjected remains the right call for a relay that must reproduce HTCondor's
// query protocol, which specifies exactly the requested attributes and nothing more. Use
// this one when the recipient is going to EVALUATE what it receives.
func (db *DB) QueryRawProjectedRefs(constraint string, projection []string, redact bool) (iter.Seq[collections.RawAd], error) {
	if s := strings.TrimSpace(constraint); s == "" || strings.EqualFold(s, "true") {
		return gated(db, db.c.ScanRawProjected(projection, true, redact)), nil
	}
	q, err := vm.Parse(constraint)
	if err != nil {
		return nil, fmt.Errorf("classad-db: bad constraint %q: %w", constraint, err)
	}
	return gated(db, db.c.QueryRawProjected(q, projection, true, redact)), nil
}

// QueryRawProjectedRefsStats is QueryRawProjectedRefs that also fills stats (may be nil) with the
// per-scan work breakdown, for EXPLAIN ANALYZE. An empty/true constraint takes the no-WHERE scan
// path and leaves stats zero.
func (db *DB) QueryRawProjectedRefsStats(constraint string, projection []string, redact bool, stats *collections.ScanStats) (iter.Seq[collections.RawAd], error) {
	if s := strings.TrimSpace(constraint); s == "" || strings.EqualFold(s, "true") {
		return gated(db, db.c.ScanRawProjectedStats(projection, true, redact, phasesOnly(stats))), nil
	}
	q, err := parseTimed(constraint, stats)
	if err != nil {
		return nil, fmt.Errorf("classad-db: bad constraint %q: %w", constraint, err)
	}
	return gated(db, db.c.QueryRawProjectedStats(q, projection, true, redact, stats)), nil
}

// Persistent reports whether the table is backed by a directory (collections.Persistent).
// Both storage forms serve every query API; this is for a caller that needs to know which
// one it has -- a test asserting its own fixture, or a tool reporting the table's mode.
func (db *DB) Persistent() bool { return db.c.Persistent() }

// QueryRawWire yields each matching ad as a self-contained WIRE-FORM ROW (an
// inline-names subset ad assembled by slice copies -- see
// collections.ScanRawWire): the relay form for shipping ads to a remote
// consumer with the old-ClassAd render deferred to that consumer's client edge.
// projection restricts the entries (empty = whole ad); redact strips private
// attributes at the source. At-rest-encrypted values are opened during assembly
// (the consumer holds no data key).
//
// Both storage forms serve wire rows: a persistent table's records already carry inline
// names, and an in-memory table's interned keys are rewritten to names as the row is
// assembled. ErrRawWireUnsupported is still returned, before any row, by a table that cannot
// produce self-contained rows at all -- a relay scan that yields nothing is indistinguishable
// from a query that matched nothing, so such a table must refuse rather than come back empty.
func (db *DB) QueryRawWire(constraint string, projection []string, redact bool) (iter.Seq[[]byte], error) {
	if !db.c.SupportsRawWire() {
		return nil, ErrRawWireUnsupported
	}
	if s := strings.TrimSpace(constraint); s == "" || strings.EqualFold(s, "true") {
		return gated(db, db.c.ScanRawWire(projection, redact)), nil
	}
	q, err := vm.Parse(constraint)
	if err != nil {
		return nil, fmt.Errorf("classad-db: bad constraint %q: %w", constraint, err)
	}
	return gated(db, db.c.QueryRawWire(q, projection, redact)), nil
}

// QueryRawWireStats is QueryRawWire that also fills stats (may be nil) with the per-scan
// work breakdown. An empty/true constraint takes the no-WHERE scan path and leaves stats
// zero.
func (db *DB) QueryRawWireStats(constraint string, projection []string, redact bool, stats *collections.ScanStats) (iter.Seq[[]byte], error) {
	if !db.c.SupportsRawWire() {
		return nil, ErrRawWireUnsupported
	}
	if s := strings.TrimSpace(constraint); s == "" || strings.EqualFold(s, "true") {
		return gated(db, db.c.ScanRawWireStats(projection, redact, phasesOnly(stats))), nil
	}
	q, err := parseTimed(constraint, stats)
	if err != nil {
		return nil, fmt.Errorf("classad-db: bad constraint %q: %w", constraint, err)
	}
	return gated(db, db.c.QueryRawWireStats(q, projection, redact, stats)), nil
}

// QueryRawWireRefs is QueryRawWire whose projection also carries the attributes the
// projected expressions reference, transitively, so each yielded ROW evaluates
// self-contained -- the wire-row twin of QueryRawProjectedRefs, and it returns the same
// attribute set that call does for the same projection.
//
// Which of the two a caller wants is decided the same way: QueryRawWire reproduces
// HTCondor's projection protocol (exactly the requested attributes), and this one serves a
// consumer that will EVALUATE what it receives, for which the references are not optional.
// The closure is computed per record, inside the scan, because whether a projected attribute
// holds an expression is a property of the stored ad rather than of the query.
func (db *DB) QueryRawWireRefs(constraint string, projection []string, redact bool) (iter.Seq[[]byte], error) {
	return db.QueryRawWireRefsStats(constraint, projection, redact, nil)
}

// QueryRawWireRefsStats is QueryRawWireRefs that also fills stats (may be nil) with the
// per-scan work breakdown. An empty/true constraint takes the no-WHERE scan path and leaves
// stats zero.
func (db *DB) QueryRawWireRefsStats(constraint string, projection []string, redact bool, stats *collections.ScanStats) (iter.Seq[[]byte], error) {
	if !db.c.SupportsRawWire() {
		return nil, ErrRawWireUnsupported
	}
	if s := strings.TrimSpace(constraint); s == "" || strings.EqualFold(s, "true") {
		return gated(db, db.c.ScanRawWireRefsStats(projection, redact, phasesOnly(stats))), nil
	}
	q, err := parseTimed(constraint, stats)
	if err != nil {
		return nil, fmt.Errorf("classad-db: bad constraint %q: %w", constraint, err)
	}
	return gated(db, db.c.QueryRawWireRefsStats(q, projection, redact, stats)), nil
}

// SeqCursor and SeqPage re-export the collections types so a caller of the DB
// API does not have to import the storage layer to paginate.
type (
	SeqCursor = collections.SeqCursor
	SeqPage   = collections.SeqPage
)

// ErrSeqCursorExpired is collections.ErrSeqCursorExpired: a page's Err wraps it when the
// cursor's snapshot has been reclaimed, and the listing must restart from the zero cursor.
var ErrSeqCursorExpired = collections.ErrSeqCursorExpired

// QueryRawProjectedFromSeq is QueryRawProjected a page at a time: it yields at
// most limit matching ads after the cursor and reports where to resume.
//
// The order is the store's commit sequence, which is what makes the cursor
// stable — see collections.QueryRawFromSeq. A caller pages by handing back the
// previous page's Next until More is false. The zero cursor starts at the
// beginning. After consuming a page's rows, check its Err: a cursor whose
// snapshot has been reclaimed yields nothing and Err wraps ErrSeqCursorExpired.
//
// This is for a mutable table. An archive is already ordered newest-first with
// its limit pushed down, so a "last K" read there needs no cursor at all.
//
// It is an entitled read: private attributes are kept and sealed values opened.
// Serve anyone else with QueryRawProjectedFromSeqRedacted.
func (db *DB) QueryRawProjectedFromSeq(constraint string, projection []string, after SeqCursor, limit int) (iter.Seq[collections.RawAd], *SeqPage, error) {
	return db.queryRawProjectedFromSeq(constraint, projection, after, limit, false)
}

// QueryRawProjectedFromSeqRedacted is QueryRawProjectedFromSeq for a caller not
// entitled to secrets, redacted as QueryRawProjected with redact set: private
// attributes are dropped and sealed values render as undefined, read with no key.
func (db *DB) QueryRawProjectedFromSeqRedacted(constraint string, projection []string, after SeqCursor, limit int) (iter.Seq[collections.RawAd], *SeqPage, error) {
	return db.queryRawProjectedFromSeq(constraint, projection, after, limit, true)
}

func (db *DB) queryRawProjectedFromSeq(constraint string, projection []string, after SeqCursor, limit int, redact bool) (iter.Seq[collections.RawAd], *SeqPage, error) {
	var q *vm.Query
	if s := strings.TrimSpace(constraint); s != "" && !strings.EqualFold(s, "true") {
		parsed, err := vm.Parse(constraint)
		if err != nil {
			return nil, nil, fmt.Errorf("classad-db: bad constraint %q: %w", constraint, err)
		}
		q = parsed
	}
	var seq iter.Seq[collections.RawAd]
	var page *SeqPage
	if redact {
		seq, page = db.c.QueryRawFromSeqRedacted(q, projection, after, limit)
	} else {
		seq, page = db.c.QueryRawFromSeq(q, projection, after, limit)
	}
	return gated(db, seq), page, nil
}
